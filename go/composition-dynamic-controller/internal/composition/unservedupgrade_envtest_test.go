//go:build envtest

package composition

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/restmapper"
)

// What the cdc does when a DEPLOYED composition's helm upgrade renders a child at an apiVersion the
// cluster no longer serves (cdc 2.13.179, plumbing v1.142.0, helm v3.20.2), through the handler's own
// Observe and Update and the real runtime.

var (
	gvrWidgetA = schema.GroupVersionResource{Group: "example.test", Version: "v1alpha1", Resource: "widgets"}
	gvrWidgetB = schema.GroupVersionResource{Group: "example.test", Version: "v1beta1", Resource: "widgets"}
)

func unservedWidgetTpl(version string) string {
	return "apiVersion: example.test/" + version + "\nkind: Widget\nmetadata:\n  name: w1\n  namespace: {{ .Release.Namespace }}\nspec:\n  k: {{ .Values.k | quote }}\n"
}

func unservedWidgetCRD(aServed, bStorage bool) *apixv1.CustomResourceDefinition {
	preserve := true
	sch := &apixv1.CustomResourceValidation{OpenAPIV3Schema: &apixv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}}
	return &apixv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.example.test"},
		Spec: apixv1.CustomResourceDefinitionSpec{
			Group: "example.test", Scope: apixv1.NamespaceScoped,
			Names: apixv1.CustomResourceDefinitionNames{Plural: "widgets", Singular: "widget", Kind: "Widget", ListKind: "WidgetList"},
			Versions: []apixv1.CustomResourceDefinitionVersion{
				{Name: "v1alpha1", Served: aServed, Storage: !bStorage, Schema: sch},
				{Name: "v1beta1", Served: true, Storage: bStorage, Schema: sch},
			},
		},
	}
}

type unservedSnap struct {
	UID, RV     string
	Labels, Ann map[string]string
	Spec        any
}

func unservedSnapOf(u *unstructured.Unstructured) unservedSnap {
	s, _, _ := unstructured.NestedFieldCopy(u.Object, "spec")
	return unservedSnap{string(u.GetUID()), u.GetResourceVersion(), u.GetLabels(), u.GetAnnotations(), s}
}

type unservedSecSnap struct{ RV, UID string }

func (a *arm636) releaseSecrets() map[string]unservedSecSnap {
	a.t.Helper()
	l, err := a.e.kube.CoreV1().Secrets(a.ns).List(a.e.ctx, metav1.ListOptions{FieldSelector: "type=helm.sh/release.v1"})
	if err != nil {
		a.t.Fatal(err)
	}
	out := map[string]unservedSecSnap{}
	for _, s := range l.Items {
		out[s.Name] = unservedSecSnap{s.ResourceVersion, string(s.UID)}
	}
	return out
}

func (a *arm636) lastRelease() (int, string, string, string) {
	a.t.Helper()
	r, err := a.storage().Last(a.relName())
	if err != nil {
		a.t.Fatal(err)
	}
	return r.Version, string(r.Info.Status), r.Manifest, r.Chart.Metadata.Version
}

func (a *arm636) widget(gvr schema.GroupVersionResource) *unstructured.Unstructured {
	a.t.Helper()
	u, err := a.e.dyn.Resource(gvr).Namespace(a.ns).Get(a.e.ctx, "w1", metav1.GetOptions{})
	if err != nil {
		a.t.Fatal(err)
	}
	return u
}

func unservedLines(s string) []string { return strings.Split(s, "\n") }

func TestEnvtest_UnservedChildVersionOnUpgrade(t *testing.T) {
	e := start636(t)
	crds := apiextclient.NewForConfigOrDie(e.cfg).ApiextensionsV1().CustomResourceDefinitions()
	if _, err := crds.Create(e.ctx, unservedWidgetCRD(true, false), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := waitServed(e.cfg, gvrWidgetA); err != nil {
		t.Fatal(err)
	}
	if err := waitServed(e.cfg, gvrWidgetB); err != nil {
		t.Fatal(err)
	}
	// A chart-inspector that lists the widget kind as well.
	insp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"group":"","version":"v1","resource":"configmaps","verbs":["*"]},{"group":"","version":"v1","resource":"persistentvolumeclaims","verbs":["*"]},{"group":"batch","version":"v1","resource":"jobs","verbs":["*"]},{"group":"example.test","version":"v1alpha1","resource":"widgets","verbs":["*"]},{"group":"example.test","version":"v1beta1","resource":"widgets","verbs":["*"]}]`))
	}))
	t.Cleanup(insp.Close)

	a := e.arm(t, "unserved-up", getter636{ann: map[string]string{}})
	a.h.chartInspectorUrl = insp.URL
	gr, err := restmapper.GetAPIGroupResources(discovery.NewDiscoveryClientForConfigOrDie(e.cfg))
	if err != nil {
		t.Fatal(err)
	}
	a.h.mapper = restmapper.NewDiscoveryRESTMapper(gr)
	a.getter(func(g *getter636) {
		g.url = serveChart636(t, "0.1.0", map[string]string{"widget.yaml": unservedWidgetTpl("v1alpha1")})
		g.version, g.definitionVersion = "0.1.0", "0.1.0"
	})

	// Every event on widgets, read at B, from before the install: a DELETED shows up here.
	var evMu sync.Mutex
	var events []string
	wctx, wcancel := context.WithCancel(e.ctx)
	t.Cleanup(wcancel)
	startWatch := func(tag string) {
		wi, err := e.dyn.Resource(gvrWidgetB).Namespace(a.ns).Watch(wctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for ev := range wi.ResultChan() {
				if u, ok := ev.Object.(*unstructured.Unstructured); ok {
					evMu.Lock()
					events = append(events, fmt.Sprintf("%s %s uid=%s rv=%s", tag, ev.Type, u.GetUID(), u.GetResourceVersion()))
					evMu.Unlock()
				}
			}
			evMu.Lock()
			events = append(events, tag+" watch closed")
			evMu.Unlock()
		}()
	}
	startWatch("w1")
	eventsNow := func() []string { evMu.Lock(); defer evMu.Unlock(); return append([]string(nil), events...) }

	// 1. Deploy at revision 1.
	a.firstInstall(false)
	if got := a.history(); got != "1:deployed" {
		t.Fatalf("history %q", got)
	}
	if _, err := a.h.Observe(e.ctx, a.get()); err != nil {
		t.Fatalf("control: first Observe: %v", err)
	}
	if a.ready() != "True/Available" {
		t.Fatalf("control: Ready %s", a.ready())
	}
	w0 := unservedSnapOf(a.widget(gvrWidgetA))
	cm0 := a.cmGet("app")
	secs0 := a.releaseSecrets()
	_, _, man0, _ := a.lastRelease()
	t.Logf("STEP1 widget %+v", w0)
	t.Logf("STEP1 release secrets %v; manifest:\n%s", secs0, man0)
	if w0.Ann["meta.helm.sh/release-name"] == "" || w0.Ann["meta.helm.sh/release-namespace"] != a.ns {
		t.Fatalf("premise: the widget carries no helm ownership annotations: %v", w0.Ann)
	}
	if !strings.Contains(man0, "example.test/v1alpha1") {
		t.Fatalf("premise: stored manifest has no version-A child")
	}

	// 2. A stops being served; the stored object stays, readable at B.
	crd, err := crds.Get(e.ctx, "widgets.example.test", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	crd.Spec.Versions = unservedWidgetCRD(false, true).Spec.Versions
	if _, err := crds.Update(e.ctx, crd, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	dc := discovery.NewDiscoveryClientForConfigOrDie(e.cfg)
	waitUntil(t, "v1alpha1 to stop being served", 60*time.Second, func() bool {
		_, err := dc.ServerResourcesForGroupVersion("example.test/v1alpha1")
		return apierrors.IsNotFound(err)
	})
	if _, err := e.dyn.Resource(gvrWidgetA).Namespace(a.ns).Get(e.ctx, "w1", metav1.GetOptions{}); err == nil {
		t.Fatal("premise: A is still served")
	}
	startWatch("w2") // the CRD update may have closed the first watch
	wB := unservedSnapOf(a.widget(gvrWidgetB))
	if wB.UID != w0.UID || wB.RV != w0.RV {
		t.Fatalf("premise: the CRD update changed the object: %+v vs %+v", wB, w0)
	}

	// 3. The chart still renders A; the spec changes.
	a.edit(func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, "v2", "spec", "k") })
	var passErrs []string
	for i := 0; i < 3; i++ {
		obs, err := a.h.Observe(e.ctx, a.get())
		passErrs = append(passErrs, fmt.Sprintf("Observe#%d obs=%+v err=%v", i, obs, err))
		if err == nil && !obs.ResourceUpToDate {
			err = a.h.Update(e.ctx, a.get())
			passErrs = append(passErrs, fmt.Sprintf("Update#%d err=%v", i, err))
		}
	}
	for _, p := range passErrs {
		t.Logf("PASS %s", p)
	}
	stop := a.run636() // the real runtime, for Synced
	waitUntil(t, "Synced to report a failure", 60*time.Second, func() bool { return a.has646("Synced", "False/ReconcileError") })
	time.Sleep(3 * time.Second) // more passes
	stop()

	// 4. Assertions.
	rev, status, man1, _ := a.lastRelease()
	t.Logf("(a) last release rev %d status %s; history [%s]", rev, status, a.history())
	if rev != 1 || status != "deployed" || a.history() != "1:deployed" {
		t.Errorf("(a) want only 1:deployed, got [%s]", a.history())
	}
	secs1 := a.releaseSecrets()
	t.Logf("(a) release secrets: before %v after %v", secs0, secs1)
	if len(secs1) != 1 {
		t.Errorf("(a) %d release Secrets, want 1", len(secs1))
	}
	w1 := unservedSnapOf(a.widget(gvrWidgetB))
	t.Logf("(b) widget before %+v\n after  %+v", w0, w1)
	if w1.UID != w0.UID || w1.RV != w0.RV || !reflect.DeepEqual(w1.Labels, w0.Labels) || !reflect.DeepEqual(w1.Ann, w0.Ann) || !reflect.DeepEqual(w1.Spec, w0.Spec) {
		t.Errorf("(b) the child changed")
	}
	cm1 := a.cmGet("app")
	t.Logf("(c) app ConfigMap before uid=%s rv=%s data=%v; after uid=%s rv=%s data=%v", cm0.UID, cm0.ResourceVersion, cm0.Data, cm1.UID, cm1.ResourceVersion, cm1.Data)
	if cm1.UID != cm0.UID || cm1.ResourceVersion != cm0.ResourceVersion || !reflect.DeepEqual(cm1.Data, cm0.Data) {
		t.Errorf("(c) the ConfigMap changed")
	}
	evs := eventsNow()
	t.Logf("(d) widget watch events: %v", evs)
	for _, ev := range evs {
		if strings.Contains(ev, " DELETED ") {
			t.Errorf("(d) a DELETE: %s", ev)
		}
	}
	t.Logf("(e) manifest AFTER:\n%s", man1)
	t.Logf("(e) release Secret: before %v after %v", secs0, secs1)
	if strings.Contains(man1, "example.test/v1alpha1") {
		t.Errorf("(e) the version-A child entry is still in the stored manifest")
	}
	before, after := map[string]bool{}, map[string]bool{}
	for _, l := range unservedLines(man0) {
		before[l] = true
	}
	for _, l := range unservedLines(man1) {
		after[l] = true
	}
	var rm, add []string
	for l := range before {
		if !after[l] {
			rm = append(rm, l)
		}
	}
	for l := range after {
		if !before[l] {
			add = append(add, l)
		}
	}
	sort.Strings(rm)
	sort.Strings(add)
	t.Logf("(e) manifest lines removed: %q\n added: %q", rm, add)
	for _, typ := range []string{"Ready", "Synced"} {
		c := condOf(a.get(), typ)
		t.Logf("(f) %s: %+v", typ, c)
	}
	if !a.has646("Synced", "False/ReconcileError") {
		t.Errorf("(f) Synced is %+v", condOf(a.get(), "Synced"))
	}
	if r := a.ready(); r == "True/Available" {
		t.Errorf("(f) Ready is still %s", r)
	}
	if t.Failed() {
		t.Fatal("stopping before the control")
	}

	// 5. CONTROL: the chart renders B.
	wBeforeCtl := unservedSnapOf(a.widget(gvrWidgetB))
	cmBeforeCtl := a.cmGet("app")
	a.getter(func(g *getter636) {
		g.url = serveChart636(t, "0.1.1", map[string]string{"widget.yaml": unservedWidgetTpl("v1beta1")})
		g.version, g.definitionVersion = "0.1.1", "0.1.1"
	})
	var ctlErrs []string
	for i := 0; i < 6; i++ {
		err := a.observe()
		ctlErrs = append(ctlErrs, fmt.Sprintf("pass %d err=%v history [%s] Ready %s", i, err, a.history(), a.ready()))
	}
	for _, p := range ctlErrs {
		t.Logf("CONTROL %s", p)
	}
	stop = a.run636()
	waitUntil(t, "Synced True", 60*time.Second, func() bool { return a.has646("Synced", "True/ReconcileSuccess") })
	stop()
	t.Logf("CONTROL history [%s] Ready %s", a.history(), a.ready())
	// Observe's own reconcile applies the upgrade (revision 2) and reports it not up to date; the Update the
	// runtime dispatches then runs another (revision 3). Both are recorded as observed, not assumed.
	if rev, status, _, _ := a.lastRelease(); rev < 2 || status != "deployed" || !strings.HasPrefix(a.history(), "1:superseded 2:") {
		t.Errorf("control: history %q", a.history())
	}
	if a.ready() != "True/Available" {
		t.Errorf("control: Ready %s: %+v", a.ready(), condOf(a.get(), "Ready"))
	}
	w2 := a.widget(gvrWidgetB)
	s2 := unservedSnapOf(w2)
	t.Logf("CONTROL widget before %+v\n after %+v", wBeforeCtl, s2)
	t.Logf("uids: before failure %s, after failed passes %s, after recovery %s", w0.UID, w1.UID, s2.UID)
	if s2.UID != w0.UID || s2.UID != w1.UID {
		t.Errorf("control: the child's uid changed")
	}
	l, err := e.dyn.Resource(gvrWidgetB).Namespace(a.ns).List(e.ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("CONTROL widgets in namespace: %d", len(l.Items))
	if len(l.Items) != 1 {
		t.Errorf("control: %d widgets, want 1", len(l.Items))
	}
	if w2.GetDeletionTimestamp() != nil {
		t.Errorf("control: deletionTimestamp set")
	}
	if unservedRVLess(s2.RV, wBeforeCtl.RV) {
		t.Errorf("control: resourceVersion went back %s -> %s", wBeforeCtl.RV, s2.RV)
	}
	for _, ev := range eventsNow() {
		if strings.Contains(ev, " DELETED ") {
			t.Errorf("control: a DELETE: %s", ev)
		}
	}
	t.Logf("all widget events: %v", eventsNow())
	cm2 := a.cmGet("app")
	t.Logf("CONTROL app ConfigMap uid before %s after %s; rv %s -> %s", cmBeforeCtl.UID, cm2.UID, cmBeforeCtl.ResourceVersion, cm2.ResourceVersion)
	if cm2.UID != cm0.UID {
		t.Errorf("control: ConfigMap uid changed")
	}
	_, _, man2, cv := a.lastRelease()
	t.Logf("CONTROL release chart %s manifest:\n%s", cv, man2)
	if !strings.Contains(man2, "example.test/v1beta1") || strings.Contains(man2, "example.test/v1alpha1") || !strings.Contains(man2, "kind: Widget") {
		t.Errorf("control: stored manifest does not carry the child at B")
	}
	if got := s2.Ann["meta.helm.sh/release-name"]; got != w0.Ann["meta.helm.sh/release-name"] {
		t.Errorf("control: release-name annotation %q", got)
	}
	b, _ := json.Marshal(s2.Spec)
	t.Logf("CONTROL widget spec %s", b)
}

func unservedRVLess(a, b string) bool {
	var x, y int64
	fmt.Sscan(a, &x)
	fmt.Sscan(b, &y)
	return x < y
}

var _ watch.Interface
