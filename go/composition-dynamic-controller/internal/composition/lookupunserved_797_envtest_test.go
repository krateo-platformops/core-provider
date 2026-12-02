//go:build envtest

package composition

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
)

// core-provider#797 through a real apiserver and the handler's own Observe: a chart's lookup at a
// composition version that a CRD prune has just stopped serving.

const lookupChart797 = "{{- $x := lookup \"composition.krateo.io/v0-6-0\" \"Ghost\" \"\" \"\" }}\n"

var gvrGhost797 = schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v0-6-0", Resource: "ghosts"}

func (e *env636) createGhostCRD797(t *testing.T) {
	t.Helper()
	preserve := true
	if _, err := apiextclient.NewForConfigOrDie(e.cfg).ApiextensionsV1().CustomResourceDefinitions().Create(e.ctx, &apixv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: gvrGhost797.Resource + "." + gvrGhost797.Group},
		Spec: apixv1.CustomResourceDefinitionSpec{
			Group: gvrGhost797.Group, Scope: apixv1.NamespaceScoped,
			Names: apixv1.CustomResourceDefinitionNames{Plural: "ghosts", Singular: "ghost", Kind: "Ghost", ListKind: "GhostList"},
			Versions: []apixv1.CustomResourceDefinitionVersion{{
				Name: gvrGhost797.Version, Served: true, Storage: true,
				Schema: &apixv1.CustomResourceValidation{OpenAPIV3Schema: &apixv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}},
			}},
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := waitServed(e.cfg, gvrGhost797); err != nil {
		t.Fatal(err)
	}
}

// pruneGhostCRD797 removes the CRD, which stops serving its only version: what the installer's prune
// of a superseded composition version does to a kind the umbrella's templates still look up.
func (e *env636) pruneGhostCRD797(t *testing.T) {
	t.Helper()
	if err := apiextclient.NewForConfigOrDie(e.cfg).ApiextensionsV1().CustomResourceDefinitions().Delete(e.ctx, gvrGhost797.Resource+"."+gvrGhost797.Group, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	dc := discovery.NewDiscoveryClientForConfigOrDie(e.cfg)
	waitUntil(t, "the pruned version to stop being served", 60*time.Second, func() bool {
		_, err := dc.ServerResourcesForGroupVersion(gvrGhost797.GroupVersion().String())
		return apierrors.IsNotFound(err)
	})
}

// armWithChart797 is a composition whose first install succeeded and whose next render is chart.
func armWithChart797(t *testing.T, e *env636, ns string, chart map[string]string) *arm636 {
	t.Helper()
	a := e.arm(t, ns, getter636{ann: map[string]string{}})
	a.firstInstall(false)
	if _, err := a.h.Observe(a.e.ctx, a.get()); err != nil {
		t.Fatalf("control: the first Observe must succeed: %v", err)
	}
	a.getter(func(g *getter636) {
		g.url = serveChart636(t, "0.1.1", chart)
		g.version, g.definitionVersion = "0.1.1", "0.1.1"
	})
	return a
}

func TestEnvtest_797_LookupOnAJustPrunedVersionIsTransient(t *testing.T) {
	e := start636(t)
	e.createGhostCRD797(t)
	a := armWithChart797(t, e, "prune797", map[string]string{"lk.yaml": lookupChart797})

	// CONTROL, the differential: while the version is served the very same render succeeds, so the
	// failure below is the prune and nothing else.
	if _, err := a.h.Observe(a.e.ctx, a.get()); err != nil {
		t.Fatalf("control: the lookup of a served kind must render: %v", err)
	}
	readyBefore := a.ready()
	if readyBefore != "True/Available" {
		t.Fatalf("control: Ready before the prune is %s", readyBefore)
	}
	before := a.get().Object["status"]

	e.pruneGhostCRD797(t)
	obs, err := a.h.Observe(a.e.ctx, a.get())
	after, requeued := controller.IsRequeueAfter(err)
	if !requeued {
		t.Fatalf("a lookup on a just-pruned version must come back as controller.RequeueAfter, got obs=%+v err=%v", obs, err)
	}
	if after != lookupUnservedRecheck {
		t.Errorf("requeue after %s, want %s", after, lookupUnservedRecheck)
	}
	if obs.ResourceUpToDate || obs.ResourceExists {
		t.Errorf("the observation must claim nothing: %+v", obs)
	}
	if !apierrors.IsNotFound(err) || !strings.Contains(err.Error(), "Kind=Ghost") {
		t.Errorf("the render error must stay reachable through the requeue: %v", err)
	}
	if got := a.ready(); got != readyBefore {
		t.Errorf("Ready moved to %s: the pass must leave it alone", got)
	}
	if got := a.get().Object["status"]; !equalStatus797(before, got) {
		t.Errorf("status changed across a deferred pass:\nbefore %v\nafter  %v", before, got)
	}

	// The next render, once the chart no longer needs the pruned kind, succeeds and clears the grace.
	a.getter(func(g *getter636) {
		g.url = serveChart636(t, "0.1.2", nil)
		g.version, g.definitionVersion = "0.1.2", "0.1.2"
	})
	if _, err := a.h.Observe(a.e.ctx, a.get()); err != nil {
		t.Fatalf("the render after the settle must succeed: %v", err)
	}
	a.h.lookupGrace.mu.Lock()
	left := len(a.h.lookupGrace.first)
	a.h.lookupGrace.mu.Unlock()
	if left != 0 {
		t.Errorf("%d grace entries survive a successful render", left)
	}
}

// Past the bound the same failure is today's: Ready=False/Unavailable carrying the real message.
func TestEnvtest_797_PastTheBoundTheFailureIsReported(t *testing.T) {
	e := start636(t)
	a := armWithChart797(t, e, "bound797", map[string]string{"lk.yaml": lookupChart797}) // the kind was never served
	clock := time.Now()
	a.h.lookupGrace.now = func() time.Time { return clock }

	if _, err := a.h.Observe(a.e.ctx, a.get()); !isRequeue797(err) {
		t.Fatalf("inside the bound: want a requeue, got %v", err)
	}
	if a.ready() != "True/Available" {
		t.Fatalf("inside the bound Ready must not move, got %s", a.ready())
	}
	clock = clock.Add(lookupUnservedBound + time.Second)
	_, err := a.h.Observe(a.e.ctx, a.get())
	if err == nil || isRequeue797(err) {
		t.Fatalf("past the bound: want today's failure, got %v", err)
	}
	if got := a.ready(); got != "False/Unavailable" {
		t.Errorf("past the bound Ready is %s, want False/Unavailable", got)
	}
	if !strings.Contains(readyOf636(a.get()).Message, "Kind=Ghost") {
		t.Errorf("the message must carry the real error: %q", readyOf636(a.get()).Message)
	}
}

// Controls: failures that are not a lookup of an unserved kind take today's path at once.
func TestEnvtest_797_OtherRenderFailuresAreNotTransient(t *testing.T) {
	e := start636(t)
	for _, tc := range []struct{ name, tpl string }{
		{"a template fail", "{{ fail \"boom\" }}\n"},
		{"an ExecError that is not NotFound", "{{ .Values.absent.deeper }}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := armWithChart797(t, e, "ctl797-"+strings.ToLower(strings.Fields(tc.name)[1]), map[string]string{"x.yaml": tc.tpl})
			_, err := a.h.Observe(a.e.ctx, a.get())
			if err == nil || isRequeue797(err) {
				t.Fatalf("want today's failure, got %v", err)
			}
			if got := a.ready(); got != "False/Unavailable" {
				t.Errorf("Ready is %s, want False/Unavailable", got)
			}
		})
	}
}

func isRequeue797(err error) bool { _, ok := controller.IsRequeueAfter(err); return ok }

func equalStatus797(a, b any) bool {
	am, ok1 := a.(map[string]any)
	bm, ok2 := b.(map[string]any)
	if !ok1 || !ok2 {
		return false
	}
	for _, k := range []string{"conditions", "digest"} {
		if !reflect.DeepEqual(am[k], bm[k]) {
			return false
		}
	}
	return true
}
