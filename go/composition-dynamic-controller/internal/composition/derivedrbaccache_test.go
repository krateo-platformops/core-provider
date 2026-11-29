package composition

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// #697. The cache of chart-inspector's answer, against a chart-inspector double that COUNTS calls.

// inspectorDouble answers /resources and counts how many times it was asked.
type inspectorDouble struct {
	srv    *httptest.Server
	calls  atomic.Int32 // /resources
	probes atomic.Int32 // /healthz
	fail   atomic.Bool
	body   atomic.Value // string
	// version is sent as X-Chart-Inspector-Version on every response; "" sends no header, as an
	// inspector that predates the header does.
	version atomic.Value // string
}

const resourcesBodyA = `[{"group":"","version":"v1","resource":"configmaps","verbs":["*"]},` +
	`{"group":"","version":"v1","resource":"secrets","namespace":"ns1","name":"s","verbs":["*"]}]`
const resourcesBodyB = `[{"group":"apps","version":"v1","resource":"deployments","verbs":["*"]}]`

func newInspectorDouble(t *testing.T) *inspectorDouble {
	t.Helper()
	d := &inspectorDouble{}
	d.body.Store(resourcesBodyA)
	d.version.Store("")
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := d.version.Load().(string); v != "" {
			w.Header().Set("X-Chart-Inspector-Version", v)
		}
		if r.URL.Path == "/healthz" {
			d.probes.Add(1)
			return
		}
		d.calls.Add(1)
		if d.fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"boom","code":500}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(d.body.Load().(string)))
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func rbacFake() *dynamicfake.FakeDynamicClient {
	g := func(r string) schema.GroupVersionResource {
		return schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: r}
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		g("clusterroles"):                       "ClusterRoleList",
		g("clusterrolebindings"):                "ClusterRoleBindingList",
		g("roles"):                              "RoleList",
		g("rolebindings"):                       "RoleBindingList",
		{Version: "v1", Resource: "namespaces"}: "NamespaceList",
	})
}

type rbacPass struct {
	t        *testing.T
	h        *handler
	dyn      *dynamicfake.FakeDynamicClient
	mg       *unstructured.Unstructured
	pkg      *archive.Info
	revision int
	release  string
	// lookupVersions: chart versions whose templates call `lookup`, as the scanner reports them.
	lookupVersions map[string]bool
	// tplVersions: chart versions whose templates call `tpl`.
	tplVersions map[string]bool
	scans       atomic.Int32
}

func newRBACPass(t *testing.T, d *inspectorDouble) *rbacPass {
	t.Helper()
	mg := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"replicas": int64(1)},
	}}
	mg.SetName("fw")
	mg.SetNamespace("krateo-system")
	mg.SetUID(types.UID("uid-1"))
	mg.SetGroupVersionKind(schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "Firework"})
	p := &rbacPass{
		t: t,
		h: &handler{
			pluralizer: stubPluralizerForRBAC{}, chartInspectorUrl: d.srv.URL, saName: "cdc", saNamespace: "krateo-system",
		},
		dyn: rbacFake(),
		mg:  mg,
		pkg: &archive.Info{
			URL: "oci://example/fw", Version: "1.0.0", DefinitionVersion: "1.0.0", Repo: "fw",
			Auth: &archive.Auth{Username: "u", Password: "p"},
			CompositionDefinitionInfo: &archive.CompositionDefinitionInfo{
				Name: "fireworksapp", Namespace: "krateo-system", Generation: 3, UID: "cd-uid",
				GVR: schema.GroupVersionResource{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions"},
			},
		},
		revision:       1,
		release:        "fw-abcdefgh",
		lookupVersions: map[string]bool{},
		tplVersions:    map[string]bool{},
	}
	p.h.derivedRBAC = p.newCache(true)
	return p
}

// newCache is a cache wired as production is, except that the scanner reads lookupVersions instead of
// fetching a chart, and the inspector's version is asked for on every pass.
func (p *rbacPass) newCache(enabled bool) *derivedRBACCache {
	c := newDerivedRBACCache(enabled)
	c.versions = &inspectorVersions{every: 0}
	c.lookups = &chartLookupScanner{memo: map[chartIdent]chartFacts{}, scan: func(_ context.Context, id chartIdent, _ *archive.Auth, _ bool) (chartFacts, error) {
		p.scans.Add(1)
		return chartFacts{Lookup: p.lookupVersions[id.Version], Tpl: p.tplVersions[id.Version]}, nil
	}}
	return c
}

// observe is Observe's call: the cache is in play.
func (p *rbacPass) observe() error {
	p.t.Helper()
	_, err := p.h.applyDerivedRBACWith(context.Background(), p.mg, p.pkg, p.dyn, p.release, &rbacCacheUse{revision: p.revision})
	return err
}

func (p *rbacPass) mustObserve() {
	p.t.Helper()
	if err := p.observe(); err != nil {
		p.t.Fatalf("pass failed: %v", err)
	}
}

var (
	clusterRoleGVR = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
	roleGVR        = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
)

func (p *rbacPass) exists(gvr schema.GroupVersionResource, ns string) bool {
	p.t.Helper()
	_, err := p.dyn.Resource(gvr).Namespace(ns).Get(context.Background(), p.release+"-krateo-rbac", metav1.GetOptions{})
	return err == nil
}

func (p *rbacPass) clusterRoleResources() string {
	p.t.Helper()
	u, err := p.dyn.Resource(clusterRoleGVR).Get(context.Background(), p.release+"-krateo-rbac", metav1.GetOptions{})
	if err != nil {
		return "<absent>"
	}
	rules, _, _ := unstructured.NestedSlice(u.Object, "rules")
	var out []string
	for _, r := range rules {
		res, _, _ := unstructured.NestedStringSlice(r.(map[string]any), "resources")
		out = append(out, strings.Join(res, ","))
	}
	return strings.Join(out, ";")
}

func TestDerivedRBACCache_TwoIdenticalPassesAskChartInspectorOnce(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)

	p.mustObserve()
	p.mustObserve()
	p.mustObserve()

	if got := d.calls.Load(); got != 1 {
		t.Fatalf("chart-inspector was asked %d times over three identical passes, want 1", got)
	}
	if !p.exists(clusterRoleGVR, "") || !p.exists(roleGVR, "ns1") {
		t.Fatal("the derived ClusterRole/Role were not applied: the skipped passes must still apply")
	}
}

// Each input of the key, changed ALONE, must cost a call: a key too narrow grants the wrong RBAC.
func TestDerivedRBACCache_EachKeyInputChangedAloneAsksAgain(t *testing.T) {
	cases := []struct {
		name   string
		change func(p *rbacPass)
	}{
		{"chart version (what this controller renders)", func(p *rbacPass) { p.pkg.Version = "1.0.1" }},
		{"definition's current chart version", func(p *rbacPass) { p.pkg.DefinitionVersion = "1.0.1" }},
		{"chart url", func(p *rbacPass) { p.pkg.URL = "oci://example/other" }},
		{"chart repo", func(p *rbacPass) { p.pkg.Repo = "other" }},
		{"TLS verification", func(p *rbacPass) { p.pkg.InsecureSkipTLSverify = true }},
		{"values (a spec field)", func(p *rbacPass) { _ = unstructured.SetNestedField(p.mg.Object, int64(2), "spec", "replicas") }},
		{"values (a new spec field)", func(p *rbacPass) { _ = unstructured.SetNestedField(p.mg.Object, "x", "spec", "extra") }},
		{"values (the paused annotation, which InjectGlobalValues renders)", func(p *rbacPass) {
			p.mg.SetAnnotations(map[string]string{"krateo.io/gracefully-paused": "true"})
		}},
		{"helm release revision", func(p *rbacPass) { p.revision = 2 }},
		{"release name", func(p *rbacPass) { p.release = "fw-other" }},
		{"definition generation", func(p *rbacPass) { p.pkg.CompositionDefinitionInfo.Generation = 4 }},
		{"definition UID (recreated definition)", func(p *rbacPass) { p.pkg.CompositionDefinitionInfo.UID = "cd-uid-2" }},
		{"definition identity", func(p *rbacPass) { p.pkg.CompositionDefinitionInfo.Name = "other" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newInspectorDouble(t)
			p := newRBACPass(t, d)
			p.mustObserve()
			p.mustObserve()
			if got := d.calls.Load(); got != 1 {
				t.Fatalf("control: %d calls over two identical passes, want 1", got)
			}
			tc.change(p)
			p.mustObserve()
			if got := d.calls.Load(); got != 2 {
				t.Fatalf("after changing %s alone: %d calls in all, want 2 (the change must be asked about)", tc.name, got)
			}
			p.mustObserve()
			if got := d.calls.Load(); got != 2 {
				t.Fatalf("the pass after the change: %d calls in all, want 2 (the new answer is cached under the new key)", got)
			}
		})
	}
}

// A changed key takes the NEW answer, not the cached one.
func TestDerivedRBACCache_ChangedKeyAppliesTheNewAnswer(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.mustObserve()
	if got := p.clusterRoleResources(); got != "configmaps" {
		t.Fatalf("first answer applied as %q", got)
	}
	d.body.Store(resourcesBodyB)
	p.mustObserve() // key unchanged: still the cached answer
	if got := p.clusterRoleResources(); got != "configmaps" {
		t.Fatalf("an unchanged key must keep applying the cached answer, got %q", got)
	}
	p.pkg.Version = "2.0.0"
	p.mustObserve()
	if got := p.clusterRoleResources(); !strings.Contains(got, "deployments") {
		t.Fatalf("a changed key must apply the new answer, got %q", got)
	}
}

// The point of re-applying the cached rules: a grant someone deleted comes back with no call.
func TestDerivedRBACCache_DeletedGrantIsRestoredWithoutACall(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.mustObserve()

	name := p.release + "-krateo-rbac"
	if err := p.dyn.Resource(clusterRoleGVR).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := p.dyn.Resource(roleGVR).Namespace("ns1").Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if p.exists(clusterRoleGVR, "") || p.exists(roleGVR, "ns1") {
		t.Fatal("setup: the grants are still there")
	}

	p.mustObserve()
	if !p.exists(clusterRoleGVR, "") {
		t.Error("a deleted ClusterRole was not restored on the next pass")
	}
	if !p.exists(roleGVR, "ns1") {
		t.Error("a deleted Role was not restored on the next pass")
	}
	if got := d.calls.Load(); got != 1 {
		t.Errorf("restoring cost a chart-inspector call: %d calls in all, want 1", got)
	}
}

func TestDerivedRBACCache_FreshHandlerAsksAgain(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.mustObserve()
	p.mustObserve()
	// A restart: same inputs, nothing remembered.
	p.h.derivedRBAC = p.newCache(true)
	p.mustObserve()
	p.mustObserve()
	if got := d.calls.Load(); got != 2 {
		t.Fatalf("%d calls across a restart, want 2 (one per process)", got)
	}
}

// chart-inspector failing after a key change is today's behaviour: the error comes back, nothing stale
// is applied, and what was remembered is dropped.
func TestDerivedRBACCache_FailureAfterAKeyChangeIsTodaysBehaviour(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.mustObserve()
	before := p.clusterRoleResources()

	d.fail.Store(true)
	p.revision = 2
	err := p.observe()
	if err == nil {
		t.Fatal("a changed key with chart-inspector failing returned nil: the cached rules were applied for a key they were not computed under")
	}
	if !strings.Contains(err.Error(), "generating RBAC using chart-inspector") {
		t.Errorf("error %q is not the one applyDerivedRBAC has always returned", err)
	}
	if got := p.clusterRoleResources(); got != before {
		t.Errorf("the failed pass changed the applied rules: %q -> %q", before, got)
	}
	if got := d.calls.Load(); got != 2 {
		t.Fatalf("%d calls, want 2", got)
	}

	// The old key is not honoured again after the failure: what was kept was dropped.
	d.fail.Store(false)
	p.revision = 1
	p.mustObserve()
	if got := d.calls.Load(); got != 3 {
		t.Errorf("%d calls after returning to the first key, want 3: the entry survived a failed recomputation", got)
	}
}

// With the key unchanged there is no call, so a chart-inspector outage costs nothing.
func TestDerivedRBACCache_UnchangedKeyNeedsNoChartInspector(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.mustObserve()
	d.fail.Store(true)
	p.mustObserve()
	if got := d.calls.Load(); got != 1 {
		t.Fatalf("%d calls, want 1", got)
	}
}

func TestDerivedRBACCache_CompositionsNeverShareAnEntry(t *testing.T) {
	d := newInspectorDouble(t)
	a := newRBACPass(t, d)
	b := newRBACPass(t, d)
	b.h = a.h // one process, one cache, two compositions

	// identical inputs but another UID
	b.mg.SetUID("uid-2")
	// identical inputs but another kind (a pooled process)
	c := newRBACPass(t, d)
	c.h = a.h
	c.mg.SetGroupVersionKind(schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "Sparkler"})
	c.mg.SetUID("uid-3")

	a.mustObserve()
	b.mustObserve()
	c.mustObserve()
	if got := d.calls.Load(); got != 3 {
		t.Fatalf("%d calls for three compositions, want 3: one answered for another", got)
	}
	a.mustObserve()
	b.mustObserve()
	c.mustObserve()
	if got := d.calls.Load(); got != 3 {
		t.Fatalf("%d calls after a second round, want 3: each has its own entry", got)
	}
	if a.h.derivedRBAC.size() != 3 {
		t.Errorf("%d entries, want 3", a.h.derivedRBAC.size())
	}
	// same UID, but another kind: not a hit either (the UID alone does not identify the answer)
	d2 := newRBACPass(t, d)
	d2.h = a.h
	d2.mg.SetGroupVersionKind(schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "Sparkler"})
	d2.mg.SetUID("uid-1")
	d2.mustObserve()
	if got := d.calls.Load(); got != 4 {
		t.Errorf("%d calls, want 4: a composition of another kind with a known UID read that UID's entry", got)
	}
}

func TestDerivedRBACCache_DeleteForgetsTheComposition(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.mustObserve()
	if p.h.derivedRBAC.size() != 1 {
		t.Fatal("nothing cached")
	}
	p.h.derivedRBAC.forget(p.mg.GetUID())
	if p.h.derivedRBAC.size() != 0 {
		t.Fatal("forget kept the entry")
	}
	p.mustObserve()
	if got := d.calls.Load(); got != 2 {
		t.Errorf("%d calls, want 2", got)
	}
}

func TestDerivedRBACCache_OffMeansEveryPassAsks(t *testing.T) {
	for name, mk := range map[string]func(p *rbacPass) *derivedRBACCache{
		"nil":      func(*rbacPass) *derivedRBACCache { return nil },
		"disabled": func(p *rbacPass) *derivedRBACCache { return p.newCache(false) },
	} {
		t.Run(name, func(t *testing.T) {
			d := newInspectorDouble(t)
			p := newRBACPass(t, d)
			p.h.derivedRBAC = mk(p)
			p.mustObserve()
			p.mustObserve()
			if got := d.calls.Load(); got != 2 {
				t.Fatalf("%d calls with the cache off, want 2", got)
			}
		})
	}
}

// Create and the pre-teardown refresh call applyDerivedRBAC, which never uses the cache.
func TestDerivedRBACCache_OnlyObserveUsesIt(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	for i := 0; i < 2; i++ {
		if _, err := p.h.applyDerivedRBAC(context.Background(), p.mg, p.pkg, p.dyn, p.release); err != nil {
			t.Fatal(err)
		}
	}
	if got := d.calls.Load(); got != 2 {
		t.Fatalf("%d calls from applyDerivedRBAC, want 2", got)
	}
	if p.h.derivedRBAC.size() != 0 {
		t.Fatal("applyDerivedRBAC stored an entry")
	}
}

// Cached rules are handed out as a copy, so an apply cannot corrupt what the next pass applies.
func TestDerivedRBACCache_LookupReturnsACopy(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.mustObserve()
	key, reason := p.h.derivedRBACKeyFor(context.Background(), p.mg, p.pkg, p.release, p.revision)
	if reason != "" {
		t.Fatalf("no key: %s", reason)
	}
	r1, hit := p.h.derivedRBAC.lookup(p.mg.GetUID(), key)
	if !hit {
		t.Fatal("miss")
	}
	r1.ClusterRole.Rules = nil
	r1.ClusterRole.Labels["x"] = "y"
	r2, _ := p.h.derivedRBAC.lookup(p.mg.GetUID(), key)
	if len(r2.ClusterRole.Rules) == 0 || r2.ClusterRole.Labels["x"] != "" {
		t.Fatal("mutating one lookup's result changed the cached rules")
	}
}

// ---- #697, the two inputs that are exact rather than bounded ----

// The chart calls `lookup`: cluster state nothing in the key covers, so every pass asks.
func TestDerivedRBACCache_ALookupChartIsNeverCached(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.lookupVersions["1.0.0"] = true
	for i := 0; i < 3; i++ {
		p.mustObserve()
	}
	if got := d.calls.Load(); got != 3 {
		t.Fatalf("%d calls over three passes of a chart that calls lookup, want 3", got)
	}
	if p.h.derivedRBAC.size() != 0 {
		t.Fatal("an entry was stored for a chart that calls lookup")
	}
}

// The definition's current chart is the one chart-inspector renders; if it differs from the one this
// controller renders and calls lookup, the answer depends on cluster state too.
func TestDerivedRBACCache_LookupInTheDefinitionsCurrentChartCounts(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.pkg.Version = "1.0.0"
	p.pkg.DefinitionVersion = "2.0.0"
	p.lookupVersions["2.0.0"] = true
	p.mustObserve()
	p.mustObserve()
	if got := d.calls.Load(); got != 2 {
		t.Fatalf("%d calls, want 2", got)
	}
}

// A chart's scan is once per chart identity, not per pass.
func TestDerivedRBACCache_TheChartIsScannedOncePerIdentity(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	for i := 0; i < 4; i++ {
		p.mustObserve()
	}
	if got := p.scans.Load(); got != 1 {
		t.Fatalf("%d scans over four passes of one chart, want 1", got)
	}
	p.pkg.Version = "1.0.1"
	p.pkg.DefinitionVersion = "1.0.1"
	p.mustObserve()
	if got := p.scans.Load(); got != 2 {
		t.Fatalf("%d scans after a new chart version, want 2", got)
	}
}

// A chart that cannot be scanned is not assumed free of lookup.
func TestDerivedRBACCache_AnUnscannableChartIsAsked(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.h.derivedRBAC.lookups.scan = func(context.Context, chartIdent, *archive.Auth, bool) (chartFacts, error) {
		return chartFacts{}, errors.New("registry unreachable")
	}
	p.mustObserve()
	p.mustObserve()
	if got := d.calls.Load(); got != 2 {
		t.Fatalf("%d calls with an unscannable chart, want 2", got)
	}
	p.h.derivedRBAC.lookups = nil
	p.mustObserve()
	if got := d.calls.Load(); got != 3 {
		t.Fatalf("%d calls with no scanner, want 3", got)
	}
}

// A `lookup` written into the composition's own spec reaches a template through tpl: it is a call only
// for a chart that calls `tpl`, and only when the value holds template text.
func TestDerivedRBACCache_LookupInTheCompositionsValuesIsNeverCached(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.tplVersions["1.0.0"] = true
	_ = unstructured.SetNestedField(p.mg.Object, `{{ lookup "v1" "Secret" "ns" "n" }}`, "spec", "tpl")
	p.mustObserve()
	p.mustObserve()
	if got := d.calls.Load(); got != 2 {
		t.Fatalf("%d calls, want 2", got)
	}
	if _, reason := p.h.derivedRBACKeyFor(context.Background(), p.mg, p.pkg, p.release, p.revision); reason != rbacDecisionLookup {
		t.Fatalf("reason %q, want %q", reason, rbacDecisionLookup)
	}
}

// The plain word in a value is data, and template text in a value is inert for a chart that never calls tpl.
func TestDerivedRBACCache_TheWordInAValueIsNotACall(t *testing.T) {
	for name, tc := range map[string]struct {
		tpl   bool
		value string
	}{
		"tpl chart, the word":              {true, "lookup table for the lookup page"},
		"tpl chart, a comment in template": {true, `{{/* lookup */}}x`},
		"no tpl, template text":            {false, `{{ lookup "v1" "Secret" "ns" "n" }}`},
	} {
		t.Run(name, func(t *testing.T) {
			d := newInspectorDouble(t)
			p := newRBACPass(t, d)
			p.tplVersions["1.0.0"] = tc.tpl
			_ = unstructured.SetNestedField(p.mg.Object, tc.value, "spec", "note")
			p.mustObserve()
			p.mustObserve()
			if got := d.calls.Load(); got != 1 {
				t.Fatalf("%d calls, want 1 (second pass cached)", got)
			}
		})
	}
}

// A chart that mentions lookup only in comments is cached through the real scan: the second pass is a
// hit and chart-inspector is not asked again.
func TestDerivedRBACCache_ACommentOnlyChartIsCachedThroughTheRealScan(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	chartTgz := chartArchive(t, "c", map[string]string{
		"Chart.yaml":        chartYAML("c"),
		"templates/cm.yaml": "{{/* lookup the live Secret */}}\n{{- /* and lookup again */ -}}\n# lookup\nkind: ConfigMap\n",
		"templates/_h.tpl":  `{{ define "h" }}{{ tpl .Values.x . }}{{ end }}`,
		"values.yaml":       "x: 'the lookup word'\n# lookup\n",
	}, nil)
	p.h.derivedRBAC.lookups.scan = func(context.Context, chartIdent, *archive.Auth, bool) (chartFacts, error) {
		p.scans.Add(1)
		return archiveFacts(bytes.NewReader(chartTgz))
	}
	p.mustObserve()
	p.mustObserve()
	p.mustObserve()
	if got := d.calls.Load(); got != 1 {
		t.Fatalf("%d chart-inspector calls over three passes of a comment-only chart, want 1", got)
	}
	if _, reason := p.h.derivedRBACKeyFor(context.Background(), p.mg, p.pkg, p.release, p.revision); reason != "" {
		t.Fatalf("reason %q, want a cacheable key", reason)
	}
	if got := p.scans.Load(); got != 1 {
		t.Fatalf("%d scans, want 1", got)
	}
}

// chart-inspector upgraded and nothing else changed: the next pass asks.
func TestDerivedRBACCache_InspectorVersionChangingAloneAsksAgain(t *testing.T) {
	d := newInspectorDouble(t)
	d.version.Store("2.13.130")
	p := newRBACPass(t, d)
	p.mustObserve()
	p.mustObserve()
	if got := d.calls.Load(); got != 1 {
		t.Fatalf("control: %d calls, want 1", got)
	}
	d.version.Store("2.13.131")
	p.mustObserve()
	if got := d.calls.Load(); got != 2 {
		t.Fatalf("%d calls after the inspector's version changed alone, want 2", got)
	}
	p.mustObserve()
	if got := d.calls.Load(); got != 2 {
		t.Fatalf("%d calls on the pass after, want 2: the answer is keyed by the version that gave it", got)
	}
}

// An inspector that sends no header keys as "", and the upgrade to one that does costs one call.
func TestDerivedRBACCache_AnOlderInspectorKeysAsEmptyThenOneCallOnUpgrade(t *testing.T) {
	d := newInspectorDouble(t) // sends no header
	p := newRBACPass(t, d)
	p.mustObserve()
	p.mustObserve()
	if got := d.calls.Load(); got != 1 {
		t.Fatalf("%d calls against an inspector without the header, want 1", got)
	}
	key, _ := p.h.derivedRBACKeyFor(context.Background(), p.mg, p.pkg, p.release, p.revision)
	if key.InspectorVersion != "" {
		t.Fatalf("version %q for an inspector without the header, want \"\"", key.InspectorVersion)
	}
	d.version.Store("2.13.131")
	p.mustObserve()
	p.mustObserve()
	if got := d.calls.Load(); got != 2 {
		t.Fatalf("%d calls after the inspector began sending the header, want 2", got)
	}
}

// A render's own response teaches the version too, without a probe.
func TestDerivedRBACCache_ARenderResponseTeachesTheVersion(t *testing.T) {
	d := newInspectorDouble(t)
	d.version.Store("2.13.131")
	p := newRBACPass(t, d)
	p.h.derivedRBAC.versions = &inspectorVersions{every: time.Hour}
	p.h.derivedRBAC.versions.probed = time.Now() // as if probed just now, and learned nothing
	p.mustObserve()
	if got := p.h.derivedRBAC.versions.version; got != "2.13.131" {
		t.Fatalf("version %q after a render, want 2.13.131", got)
	}
	if d.probes.Load() != 0 {
		t.Fatal("probed although a probe was fresh")
	}
}

func TestChartUsesLookup(t *testing.T) {
	cy := chartYAML("c")
	setX := "x: '{{ lookup \"v1\" \"Secret\" \"\" \"\" }}'\n"
	cases := []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{"none", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "kind: ConfigMap\n"}, false},
		{"comment only", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "{{/* never call lookup here */}}\n{{- /* lookup\n lookup */ -}}\n# lookup\nkind: ConfigMap\n"}, false},
		{"comment first, then a real call, same file", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "{{/* lookup the Secret */}}\n{{ $x := lookup \"v1\" \"Secret\" \"ns\" \"n\" }}\n"}, true},
		{"real call first, then a comment, same file", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "{{ $x := lookup \"v1\" \"Secret\" \"ns\" \"n\" }}\n{{/* lookup the Secret */}}\n"}, true},
		{"comment first, no real call, same file", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "{{/* lookup the Secret */}}\n{{ $x := .Values.a }}\nkind: ConfigMap\n"}, false},
		{"yaml comment only", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "# lookup the thing\nkind: ConfigMap\n"}, false},
		{"a field named lookup", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "{{ .Values.lookup }}{{ $lookup := 1 }}"}, false},
		{"in a template", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": `{{ $x := lookup "v1" "ConfigMap" "ns" "n" }}`}, true},
		{"in a helper of the chart", map[string]string{"Chart.yaml": cy, "templates/_helpers.tpl": `{{- define "h" }}{{ lookup "v1" "Secret" "" "" }}{{ end }}`}, true},
		{"inside range", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": `{{ range .Values.l }}{{ $x := lookup "v1" "Secret" . "n" }}{{ end }}`}, true},
		{"inside with", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": `{{ with .Values.a }}{{ lookup "v1" "Secret" . "n" }}{{ end }}`}, true},
		{"inside if/else", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": `{{ if .Values.a }}x{{ else }}{{ lookup "v1" "Secret" "a" "n" }}{{ end }}`}, true},
		{"as an argument", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": `{{ include "x" (lookup "v1" "Secret" .Release.Namespace "n") }}`}, true},
		{"in a pipeline", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": `{{ (lookup "v1" "Secret" "a" "n").data | toYaml }}`}, true},
		{"in NOTES.txt", map[string]string{"Chart.yaml": cy, "templates/NOTES.txt": `{{ lookup "v1" "Secret" "a" "n" }}`}, true},
		{"unparseable template", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": `{{ if }}{{ lookup`}, true},
		{"unparseable, no word", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": `{{ end }}`}, true},
		{"default value with template text, no tpl", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "kind: ConfigMap\n", "values.yaml": setX}, false},
		{"default value with template text, tpl", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "{{ tpl .Values.x . }}", "values.yaml": setX}, true},
		{"default value with the word, tpl", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "{{ tpl .Values.x . }}", "values.yaml": "x: 'lookup'\n# lookup\n"}, false},
		{"default value with bad template text, tpl", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "{{ tpl .Values.x . }}", "values.yaml": "x: '{{ lookup'\n"}, true},
		{"nested default value, tpl", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "{{ tpl .Values.x . }}", "values.yaml": "x:\n  - a: '{{ lookup \"v1\" \"Secret\" \"\" \"\" }}'\n"}, true},
		{"file rendered by tpl, tpl", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": `{{ tpl (.Files.Get "c.tmpl") . }}`, "c.tmpl": `{{ lookup "v1" "Secret" "" "" }}`}, true},
		{"file with the word, tpl", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": `{{ tpl (.Files.Get "c.tmpl") . }}`, "c.tmpl": `lookup {{ .Release.Name }}`}, false},
		{"a word that only contains it", map[string]string{"Chart.yaml": cy, "templates/cm.yaml": "name: lookups-table\n"}, false},
		{"README only", map[string]string{"Chart.yaml": cy, "README.md": "uses {{ lookup }}"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := archiveFacts(bytes.NewReader(chartArchive(t, "c", tc.files, nil)))
			if err != nil {
				t.Fatal(err)
			}
			if got.Lookup != tc.want {
				t.Errorf("uses lookup = %v, want %v", got.Lookup, tc.want)
			}
		})
	}

	t.Run("in a subchart's helper, two levels down", func(t *testing.T) {
		grand := chartArchive(t, "grand", map[string]string{"Chart.yaml": chartYAML("grand"), "templates/_h.tpl": `{{ lookup "v1" "Namespace" "" "x" }}`}, nil)
		sub := chartArchive(t, "sub", map[string]string{"Chart.yaml": chartYAML("sub"), "templates/cm.yaml": "kind: ConfigMap\n"}, map[string][]byte{"grand": grand})
		parent := chartArchive(t, "c", map[string]string{"Chart.yaml": chartYAML("c"), "templates/cm.yaml": "kind: ConfigMap\n"}, map[string][]byte{"sub": sub})
		got, err := archiveFacts(bytes.NewReader(parent))
		if err != nil || !got.Lookup {
			t.Fatalf("got %v, %v: a lookup in a subchart's helper was not found", got, err)
		}
	})
	t.Run("a subchart's tpl renders the parent's default value", func(t *testing.T) {
		sub := chartArchive(t, "sub", map[string]string{"Chart.yaml": chartYAML("sub"), "templates/cm.yaml": "{{ tpl .Values.x . }}"}, nil)
		parent := chartArchive(t, "c", map[string]string{"Chart.yaml": chartYAML("c"), "values.yaml": "sub:\n  x: '{{ lookup \"v1\" \"Secret\" \"\" \"\" }}'\n"}, map[string][]byte{"sub": sub})
		got, err := archiveFacts(bytes.NewReader(parent))
		if err != nil || !got.Lookup || !got.Tpl {
			t.Fatalf("got %+v, %v, want Lookup and Tpl", got, err)
		}
	})
	t.Run("the same chart without it", func(t *testing.T) {
		grand := chartArchive(t, "grand", map[string]string{"Chart.yaml": chartYAML("grand"), "templates/_h.tpl": `{{ define "x" }}ok{{ end }}{{/* lookup */}}`}, nil)
		sub := chartArchive(t, "sub", map[string]string{"Chart.yaml": chartYAML("sub"), "templates/cm.yaml": "kind: ConfigMap\n"}, map[string][]byte{"grand": grand})
		parent := chartArchive(t, "c", map[string]string{"Chart.yaml": chartYAML("c"), "templates/cm.yaml": "kind: ConfigMap\n"}, map[string][]byte{"sub": sub})
		got, err := archiveFacts(bytes.NewReader(parent))
		if err != nil || got.Lookup {
			t.Fatalf("got %v, %v, want false", got, err)
		}
	})
}

func TestValuesCallLookup(t *testing.T) {
	for name, tc := range map[string]struct {
		raw  string
		want bool
	}{
		"the word":         {`{"a":"lookup"}`, false},
		"a comment":        {`{"a":"{{/* lookup */}}"}`, false},
		"a call":           {`{"a":{"b":["x","{{ lookup \"v1\" \"Secret\" \"\" \"\" }}"]}}`, true},
		"broken text":      {`{"a":"{{ lookup"}`, true},
		"undecodable":      {`{{`, true},
		"template no call": {`{"a":"{{ .Release.Name }}"}`, false},
	} {
		if got := valuesCallLookup([]byte(tc.raw)); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The real scanner, through the real fetch: a chart served over HTTP is scanned once and memoised.
func TestChartLookupScanner_FetchesAndScansAChart(t *testing.T) {
	sub := chartArchive(t, "sub", map[string]string{"Chart.yaml": chartYAML("sub"), "templates/_h.tpl": `{{ lookup "v1" "Secret" "" "" }}`}, nil)
	withLookup := chartArchive(t, "c", map[string]string{"Chart.yaml": chartYAML("c")}, map[string][]byte{"sub": sub})
	without := chartArchive(t, "c", map[string]string{"Chart.yaml": chartYAML("c"), "templates/cm.yaml": "kind: ConfigMap\n"}, nil)
	var fetched atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetched.Add(1)
		if strings.Contains(r.URL.Path, "with") {
			_, _ = w.Write(withLookup)
			return
		}
		_, _ = w.Write(without)
	}))
	defer srv.Close()
	t.Setenv("TMPDIR", t.TempDir()) // the disk cache lives under os.TempDir()

	s := newChartLookupScanner()
	for url, want := range map[string]bool{srv.URL + "/with-1.0.0.tgz": true, srv.URL + "/plain-1.0.0.tgz": false} {
		pkg := &archive.Info{URL: url, Version: "1.0.0", Repo: "c"}
		got, err := s.usesLookup(context.Background(), pkg, nil)
		if err != nil {
			t.Skipf("cannot fetch from a loopback server here (%v); the archive scan is covered by TestChartUsesLookup", err)
		}
		if got != want {
			t.Errorf("%s: uses lookup = %v, want %v", url, got, want)
		}
		before := fetched.Load()
		_, _ = s.usesLookup(context.Background(), pkg, nil)
		if fetched.Load() != before {
			t.Errorf("%s: scanned again on the second ask", url)
		}
	}
}

func chartYAML(name string) string {
	return "apiVersion: v2\nname: " + name + "\nversion: 1.0.0\n"
}

// chartArchive builds a chart .tgz; subcharts are written under charts/<name>-1.0.0.tgz.
func chartArchive(t *testing.T, name string, files map[string]string, subcharts map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(path string, data []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name + "/" + path, Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	for path, data := range files {
		add(path, []byte(data))
	}
	for sn, data := range subcharts {
		add("charts/"+sn+"-1.0.0.tgz", data)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Registry credentials grant access to the chart; they do not decide what it renders. Rotating them
// must cost no call, and no function of them is held.
func TestDerivedRBACCache_ACredentialChangeAloneCostsNoCall(t *testing.T) {
	d := newInspectorDouble(t)
	p := newRBACPass(t, d)
	p.mustObserve()
	p.pkg.Auth.Password = "rotated"
	p.pkg.Auth.Username = "someone-else"
	p.mustObserve()
	p.pkg.Auth = nil
	p.mustObserve()
	if got := d.calls.Load(); got != 1 {
		t.Fatalf("%d calls after the credentials changed alone, want 1", got)
	}
}
