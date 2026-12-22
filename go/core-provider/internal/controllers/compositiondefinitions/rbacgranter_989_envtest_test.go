//go:build envtest

// #989: a composition must get its grant marker without waiting for the granter's long look-again timers.
//
// Three claims, each against a real apiserver, the real manager and watch, and a fake chart-inspector:
//
//   - LateReleaseLabel: the granter sees a composition BEFORE the composition controller has written
//     krateo.io/release-name. That first pass writes nothing. The label is a metadata update that does not move
//     metadata.generation, so the watch used to enqueue nothing and the next look was rbacGranterLiveAbsentRetry (5 minutes)
//     away. Now a label that appears or changes enqueues the composition.
//   - DefinitionAfterComposition: the composition is seen while no definition serves its Kind (a definition
//     replaced, or not yet reporting its GVK); the definition arrives later. The pass said "no_definition" and looked again in 30 minutes, and the
//     definition's own event enqueued nobody. Now the definition event enqueues the compositions that are waiting for one.
//   - SwitchOver: the granter is switched on (mode write) on a platform whose compositions already exist:
//     every one gets a marker within a stated time.
//   - SteadyPlatformNoExtraPasses: a platform that is settled is not looked at again by the new triggers, and the
//     granter's own writes (roles, markers, the Lease) do not wake the composition watch.
//
// Measuring mode: GRANTER_989_MEASURE=1 lets the first two tests wait as long as the old timers (6 and 32 minutes) so the
// gap is MEASURED, not inferred. Without it each waits 20 seconds, which is far longer than any pass takes here.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path -i) \
//	go test -tags envtest ./internal/controllers/compositiondefinitions/ -run RBACGranter989 -v
package compositiondefinitions

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/krateo-platformops/plumbing/labels"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func measuring989() bool { return os.Getenv("GRANTER_989_MEASURE") == "1" }

// budget989 is how long a test waits for something that should happen at once: 20 seconds, or the old timer
// plus a minute when the gap is being measured.
func budget989(old time.Duration) time.Duration {
	if measuring989() {
		return old + time.Minute
	}
	return 20 * time.Second
}

var nodesGLW989 = []rbacgrant.Resource{{Group: "", Resource: "nodes", Verbs: verbsGLW}}

// totalPasses is every pass the granter finished, whatever its result: the shadow counter has one data point per
// result, and every pass counts exactly one.
func totalPasses(t *testing.T, rd *sdkmetric.ManualReader) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := rd.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != MetricRBACGranterShadow {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				sum += dp.Value
			}
		}
	}
	return sum
}

func passesFor(t *testing.T, rd *sdkmetric.ManualReader, result string) int64 {
	return counterValue(t, rd, MetricRBACGranterShadow, "result", result)
}

// plainComposition creates a FireworksApp with exactly the given labels (no release label unless given).
func plainComposition(t *testing.T, e *stzEnv, gvk schema.GroupVersionKind, name string, lbl map[string]string) {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace("default")
	u.SetName(name)
	u.SetLabels(lbl)
	if err := e.kube.Create(context.Background(), u); err != nil {
		t.Fatal(err)
	}
}

// patchMeta merges a metadata patch (labels, annotations) into a composition.
func patchMeta(t *testing.T, e *stzEnv, gvk schema.GroupVersionKind, name, patch string) {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace("default")
	u.SetName(name)
	if err := e.kube.Patch(context.Background(), u, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		t.Fatal(err)
	}
}

// bumpSpec moves metadata.generation: the one change the watch has always passed.
func bumpSpec(t *testing.T, e *stzEnv, gvk schema.GroupVersionKind, name, v string) {
	t.Helper()
	patchMeta(t, e, gvk, name, `{"spec":{"bump":"`+v+`"}}`)
}

func markerName(name string) string { return granterRelease + name + rbacgrant.MarkerClusterRoleSuffix }

// awaitMarker polls for the Granted marker of composition name and returns how long it took, or false when the
// budget ran out.
func awaitMarker(h *granterHarness, t *testing.T, name string, budget time.Duration) (time.Duration, bool) {
	t.Helper()
	start := time.Now()
	for time.Since(start) < budget {
		if h.markerState(t, markerName(name)) == rbacgrant.GrantStateGranted {
			return time.Since(start), true
		}
		time.Sleep(250 * time.Millisecond)
	}
	return time.Since(start), false
}

func TestRBACGranter989LateReleaseLabel(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	for _, mode := range []rbacgrant.Mode{rbacgrant.ModeWrite} {
		t.Run(string(mode), func(t *testing.T) {
			e := startStzEnv(t)
			h := startGranter(t, e, mode, "")
			h.insp.answers = map[string][]rbacgrant.Resource{"late": nodesGLW989}
			h.definition(t, "d", false)

			// The cdc has not written krateo.io/release-name yet.
			plainComposition(t, e, stzGVK, "late", nil)
			waitFor(t, "the first pass (no release name)", func() bool { return passesFor(t, h.rd, granterResultNoRelease) >= 1 })
			before := totalPasses(t, h.rd)
			if h.insp.total() != 0 {
				t.Fatalf("chart-inspector was called %d times for a composition without a release name", h.insp.total())
			}

			// The cdc writes the label (a metadata update: generation does not move).
			patchMeta(t, e, stzGVK, "late", `{"metadata":{"labels":{"`+ReleaseNameLabel+`":"`+granterRelease+`late"}}}`)
			took, ok := awaitMarker(h, t, "late", budget989(5*time.Minute))
			t.Logf("MEASURED late-label: marker %v after the release-name label was written (granted=%v), passes before the label=%d after=%d, inspector calls=%d",
				took.Round(100*time.Millisecond), ok, before, totalPasses(t, h.rd), h.insp.total())
			if !ok {
				// The control: the instrument sees a pass when generation moves.
				bumpSpec(t, e, stzGVK, "late", "1")
				ctook, cok := awaitMarker(h, t, "late", 30*time.Second)
				t.Logf("CONTROL: a spec change (generation) granted it in %v (granted=%v)", ctook.Round(100*time.Millisecond), cok)
				t.Fatalf("no marker %v after krateo.io/release-name was written: the label write enqueued no pass (passes %d -> %d); the next look is the 5-minute timer",
					took.Round(time.Second), before, totalPasses(t, h.rd))
			}
			if took > 15*time.Second {
				t.Errorf("the marker took %v after the label; want seconds, not a timer", took)
			}
			if got := h.insp.callsFor("late"); got != 1 {
				t.Errorf("chart-inspector calls for the composition = %d, want exactly 1 (one extra pass, the one that grants)", got)
			}
		})
	}
}

func TestRBACGranter989DefinitionAfterComposition(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	for _, mode := range []rbacgrant.Mode{rbacgrant.ModeWrite, rbacgrant.ModeShadow} {
		t.Run(string(mode), func(t *testing.T) {
			e := startStzEnv(t)
			h := startGranter(t, e, mode, "")
			h.insp.answers = map[string][]rbacgrant.Resource{"probe": nodesGLW989, "orphan": nodesGLW989, "other": nodesGLW989}
			d1 := h.definition(t, "d1", false)

			// A first composition proves the Kind's watch is live.
			h.composition(t, "probe", "")
			waitFor(t, "the watch to deliver the first composition", func() bool { return h.insp.callsFor("probe") >= 1 })

			// The definition goes (replaced by a newer release of the platform's definitions, say).
			if err := e.kube.Delete(context.Background(), d1); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the cache to forget the definition", func() bool {
				var cd compositiondefinitionsv1alpha1.CompositionDefinition
				return apierrors.IsNotFound(h.mgr.GetClient().Get(context.Background(), client.ObjectKeyFromObject(d1), &cd))
			})
			h.composition(t, "orphan", "")
			waitFor(t, "the pass that finds no definition", func() bool { return passesFor(t, h.rd, granterResultNoDefinition) >= 1 })
			if n := h.insp.callsFor("orphan"); n != 0 {
				t.Fatalf("chart-inspector was asked about a composition that has no definition (%d calls)", n)
			}

			// The replacement definition reports its GVK.
			h.definition(t, "d2", false)
			start := time.Now()
			budget := budget989(30 * time.Minute)
			var woken bool
			for time.Since(start) < budget {
				if h.insp.callsFor("orphan") >= 1 {
					woken = true
					break
				}
				time.Sleep(250 * time.Millisecond)
			}
			took := time.Since(start)
			t.Logf("MEASURED definition-after-composition (%s): the waiting composition was looked at again %v after its definition appeared (woken=%v)",
				mode, took.Round(100*time.Millisecond), woken)
			if !woken {
				bumpSpec(t, e, stzGVK, "orphan", "1")
				waitFor(t, "the control pass", func() bool { return h.insp.callsFor("orphan") >= 1 })
				t.Logf("CONTROL: a spec change enqueued it at once")
				t.Fatalf("the composition was not looked at again %v after a definition for its Kind appeared; it waits for the 30-minute timer", took.Round(time.Second))
			}
			if mode == rbacgrant.ModeWrite {
				if _, ok := awaitMarker(h, t, "orphan", 20*time.Second); !ok {
					t.Errorf("the woken composition got no marker")
				}
			}
		})
	}
}

// ---- switch-over ------------------------------------------------------------------------------------------

var gadgetV0 = schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "Gadget"}
var gadgetV1 = schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-1", Kind: "Gadget"}

func gadgetCRD() *apiextensionsv1.CustomResourceDefinition {
	sch := &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
		Type: "object", XPreserveUnknownFields: ptr.To(true)}}
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "gadgets.composition.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "composition.krateo.io", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "gadgets", Singular: "gadget", Kind: "Gadget", ListKind: "GadgetList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1-0-0", Served: true, Storage: false, Schema: sch},
				{Name: "v1-0-1", Served: true, Storage: true, Schema: sch},
			},
		},
	}
}

// definitionAt creates a local definition whose status reports gvk.
func definitionAt(t *testing.T, e *stzEnv, name string, gvk schema.GroupVersionKind, resource string) *compositiondefinitionsv1alpha1.CompositionDefinition {
	t.Helper()
	ctx := context.Background()
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example/charts/" + name, Version: "1.0.0"}
	if err := e.kube.Create(ctx, cd); err != nil {
		t.Fatal(err)
	}
	cd.Status.ApiVersion, cd.Status.Kind, cd.Status.Resource = gvk.GroupVersion().String(), gvk.Kind, resource
	if err := e.kube.Status().Update(ctx, cd); err != nil {
		t.Fatal(err)
	}
	return cd
}

// TestRBACGranter989SwitchOver: compositions already exist, with the granter off; the manager then starts with
// mode write. Every one gets a marker. Cases: a chart whose own namespace does not exist yet (the cdc creates it a
// few seconds in), a parent and a child of another Kind, and a Kind served by two definitions at two versions.
func TestRBACGranter989SwitchOver(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	e := startStzEnv(t)
	if _, err := envtest.InstallCRDs(e.cfg.Config, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{gadgetCRD()}}); err != nil {
		t.Fatal(err)
	}
	h := newGranterHarness(t, e, rbacgrant.ModeWrite, "")
	cm := []rbacgrant.Resource{{Group: "", Resource: "configmaps", Namespace: "chartns", Verbs: verbsGLW}}
	h.insp.answers = map[string][]rbacgrant.Resource{
		"plain": nodesGLW989, "ownns": cm, "parent": nodesGLW989, "child-old": nodesGLW989, "child-new": nodesGLW989,
	}
	dFire := definitionAt(t, e, "fire", stzGVK, stzGVR.Resource)
	dOld := definitionAt(t, e, "gadget-old", gadgetV0, "gadgets")
	dNew := definitionAt(t, e, "gadget-new", gadgetV1, "gadgets")
	defLabels := func(cd *compositiondefinitionsv1alpha1.CompositionDefinition, name string) map[string]string {
		return map[string]string{ReleaseNameLabel: granterRelease + name,
			labels.CompositionDefinitionNameLabel: cd.Name, labels.CompositionDefinitionNamespaceLabel: cd.Namespace}
	}
	plainComposition(t, e, stzGVK, "plain", defLabels(dFire, "plain"))
	plainComposition(t, e, stzGVK, "ownns", defLabels(dFire, "ownns"))
	plainComposition(t, e, stzGVK, "parent", defLabels(dFire, "parent"))
	plainComposition(t, e, gadgetV0, "child-old", defLabels(dOld, "child-old"))
	plainComposition(t, e, gadgetV1, "child-new", defLabels(dNew, "child-new"))

	h.start(t)
	start := time.Now()
	// The cdc of the "ownns" release creates its namespace a few seconds after the first pass looked.
	time.Sleep(4 * time.Second)
	if err := e.kube.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "chartns"}}); err != nil {
		t.Fatal(err)
	}
	var worst time.Duration
	for _, n := range []string{"plain", "ownns", "parent", "child-old", "child-new"} {
		remaining := 90*time.Second - time.Since(start)
		if remaining < time.Second {
			remaining = time.Second
		}
		if _, ok := awaitMarker(h, t, n, remaining); !ok {
			if n == "plain" {
				// Nothing was looked at: did the manager stop? A controller that cannot start its sources says so after
				// its cache-sync timeout (2 minutes).
				select {
				case err := <-h.startErr:
					t.Logf("DIAGNOSIS: the manager stopped: %v", err)
				case <-time.After(3 * time.Minute):
					t.Logf("DIAGNOSIS: the manager is still running after 3 more minutes")
				}
			}
			t.Errorf("composition %q has no Granted marker %v after the granter started in write mode", n, time.Since(start).Round(time.Second))
			continue
		}
		at := time.Since(start)
		t.Logf("MEASURED switch-over: %-10s Granted at %v", n, at.Round(100*time.Millisecond))
		if at > worst {
			worst = at
		}
	}
	t.Logf("MEASURED switch-over: all markers within %v of the manager starting; chart-inspector calls=%d, passes=%d", worst.Round(100*time.Millisecond), h.insp.total(), totalPasses(t, h.rd))
	if worst > 60*time.Second {
		t.Errorf("the switch-over took %v; the stated bound is 60s (one namespace_pending retry of 30s plus slack)", worst)
	}
}

// ---- a settled platform is left alone ---------------------------------------------------------------------

// steadyPlatform989 starts the granter in write mode with n compositions that carry their release label from the
// start, and returns once all are Granted and the passes have stopped.
func steadyPlatform989(t *testing.T, n int) (*stzEnv, *granterHarness, []string) {
	t.Helper()
	e := startStzEnv(t)
	h := startGranter(t, e, rbacgrant.ModeWrite, "")
	h.definition(t, "d", false)
	var names []string
	h.insp.answers = map[string][]rbacgrant.Resource{}
	for i := 0; i < n; i++ {
		name := "steady" + string(rune('a'+i))
		names = append(names, name)
		h.insp.answers[name] = nodesGLW989
		h.composition(t, name, "")
	}
	for _, name := range names {
		if _, ok := awaitMarker(h, t, name, 60*time.Second); !ok {
			t.Fatalf("setup: %s was not granted", name)
		}
	}
	// Quiet: no pass for 3 seconds.
	last := totalPasses(t, h.rd)
	for quiet := time.Now(); time.Since(quiet) < 3*time.Second; time.Sleep(250 * time.Millisecond) {
		if now := totalPasses(t, h.rd); now != last {
			last, quiet = now, time.Now()
		}
	}
	return e, h, names
}

func TestRBACGranter989SteadyPlatformGetsNoExtraPasses(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	e, h, names := steadyPlatform989(t, 4)
	p0, i0, w0 := totalPasses(t, h.rd), h.insp.total(), len(h.wire.rbacWrites())

	// Everything that is NOT a spec change or a new release name: another label, an annotation, a definition touched.
	for _, n := range names {
		patchMeta(t, e, stzGVK, n, `{"metadata":{"labels":{"team":"a"},"annotations":{"note":"x"}}}`)
	}
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := e.kube.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "d"}, cd); err != nil {
		t.Fatal(err)
	}
	cd.Annotations = map[string]string{"touched": "1"}
	if err := e.kube.Update(context.Background(), cd); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Second)

	p1, i1, w1 := totalPasses(t, h.rd), h.insp.total(), len(h.wire.rbacWrites())
	t.Logf("MEASURED steady platform (4 granted compositions, 10s after 4 label+annotation changes and a definition touch): passes %d -> %d, chart-inspector calls %d -> %d, rbac writes %d -> %d",
		p0, p1, i0, i1, w0, w1)
	if p1 != p0 || i1 != i0 {
		t.Errorf("a settled platform was looked at again: passes %d -> %d, inspector calls %d -> %d", p0, p1, i0, i1)
	}
	if w1 != w0 {
		t.Errorf("rbac writes moved on a settled platform: %d -> %d", w0, w1)
	}
	// The instrument fires: a spec change is one pass.
	bumpSpec(t, e, stzGVK, names[0], "1")
	waitFor(t, "the control pass", func() bool { return totalPasses(t, h.rd) == p1+1 })
}

func TestRBACGranter989OnlyTheReleaseNameLabelWakesAndItDoesNotLoop(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	e, h, names := steadyPlatform989(t, 2)
	n := names[0]

	// The label's removal enqueues nothing.
	p0 := totalPasses(t, h.rd)
	patchMeta(t, e, stzGVK, n, `{"metadata":{"labels":{"`+ReleaseNameLabel+`":null}}}`)
	time.Sleep(5 * time.Second)
	if p := totalPasses(t, h.rd); p != p0 {
		t.Fatalf("removing the release-name label enqueued %d pass(es)", p-p0)
	}

	// Writing it back (appearing again) is one pass, and the pass's own writes enqueue nothing further.
	patchMeta(t, e, stzGVK, n, `{"metadata":{"labels":{"`+ReleaseNameLabel+`":"`+granterRelease+n+`"}}}`)
	waitFor(t, "the pass for the returned label", func() bool { return totalPasses(t, h.rd) > p0 })
	w := len(h.wire.rbacWrites())
	time.Sleep(8 * time.Second)
	if p := totalPasses(t, h.rd); p != p0+1 {
		t.Errorf("the label write caused %d passes, want exactly 1 (a wake loop between the granter's writes and its watch?)", p-p0)
	}
	t.Logf("MEASURED label trigger: 1 pass for the label, %d rbac writes in that pass window, passes flat for 8s after", len(h.wire.rbacWrites())-w)

	// A change of its value is one more.
	p1 := totalPasses(t, h.rd)
	patchMeta(t, e, stzGVK, n, `{"metadata":{"labels":{"`+ReleaseNameLabel+`":"`+granterRelease+n+`-2"}}}`)
	waitFor(t, "the pass for the changed label", func() bool { return totalPasses(t, h.rd) > p1 })
	time.Sleep(5 * time.Second)
	if p := totalPasses(t, h.rd); p != p1+1 {
		t.Errorf("a changed release name caused %d passes, want 1", p-p1)
	}
}

// A definition's event enqueues the waiting compositions of ITS Kind, and no others.
func TestRBACGranter989DefinitionEventWakesOnlyItsKind(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	e := startStzEnv(t)
	if _, err := envtest.InstallCRDs(e.cfg.Config, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{gadgetCRD()}}); err != nil {
		t.Fatal(err)
	}
	h := startGranter(t, e, rbacgrant.ModeWrite, "")
	h.insp.answers = map[string][]rbacgrant.Resource{"probe-fire": nodesGLW989, "probe-gadget": nodesGLW989,
		"orphan-fire": nodesGLW989, "orphan-gadget": nodesGLW989}
	rel := func(n string) map[string]string { return map[string]string{ReleaseNameLabel: granterRelease + n} }
	dFire := definitionAt(t, e, "fire", stzGVK, stzGVR.Resource)
	dGadget := definitionAt(t, e, "gadget", gadgetV1, "gadgets")
	plainComposition(t, e, stzGVK, "probe-fire", rel("probe-fire"))
	plainComposition(t, e, gadgetV1, "probe-gadget", rel("probe-gadget"))
	waitFor(t, "both watches to deliver", func() bool { return h.insp.callsFor("probe-fire") >= 1 && h.insp.callsFor("probe-gadget") >= 1 })

	for _, cd := range []*compositiondefinitionsv1alpha1.CompositionDefinition{dFire, dGadget} {
		if err := e.kube.Delete(context.Background(), cd); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the cache to forget both definitions", func() bool {
		var l compositiondefinitionsv1alpha1.CompositionDefinitionList
		return h.mgr.GetClient().List(context.Background(), &l) == nil && len(l.Items) == 0
	})
	plainComposition(t, e, stzGVK, "orphan-fire", rel("orphan-fire"))
	plainComposition(t, e, gadgetV1, "orphan-gadget", rel("orphan-gadget"))
	waitFor(t, "both to find no definition", func() bool { return passesFor(t, h.rd, granterResultNoDefinition) >= 2 })

	// A woken composition with no definition looks again and says no_definition once more, which is how a wake shows when
	// nothing serves it: the Gadget composition must not be looked at when the definition is FireworksApp's.
	noDef := passesFor(t, h.rd, granterResultNoDefinition)
	definitionAt(t, e, "fire2", stzGVK, stzGVR.Resource)
	waitFor(t, "the FireworksApp composition to be woken", func() bool { return h.insp.callsFor("orphan-fire") >= 1 })
	time.Sleep(5 * time.Second)
	if n := h.insp.callsFor("orphan-gadget"); n != 0 {
		t.Fatalf("a definition of another Kind woke the Gadget composition (%d inspector calls)", n)
	}
	if now := passesFor(t, h.rd, granterResultNoDefinition); now != noDef {
		t.Fatalf("a definition of another Kind made the Gadget composition look again (no_definition passes %d -> %d)", noDef, now)
	}
	// Control: the Gadget composition IS woken by its own definition, below.
	definitionAt(t, e, "gadget2", gadgetV1, "gadgets")
	waitFor(t, "the Gadget composition to be woken by its own definition", func() bool { return h.insp.callsFor("orphan-gadget") >= 1 })
	if _, ok := awaitMarker(h, t, "orphan-gadget", 20*time.Second); !ok {
		t.Errorf("the woken Gadget composition got no marker")
	}
	// Once served, a further definition event wakes nobody.
	p := totalPasses(t, h.rd)
	cd2 := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := e.kube.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "fire2"}, cd2); err != nil {
		t.Fatal(err)
	}
	cd2.Annotations = map[string]string{"touched": "1"}
	if err := e.kube.Update(context.Background(), cd2); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second)
	if now := totalPasses(t, h.rd); now != p {
		t.Errorf("a definition touched after its compositions were served caused %d passes", now-p)
	}
}

// ---- the manager starts with a definition already deployed ------------------------------------------------

func shortSyncTimeout989(t *testing.T) {
	t.Helper()
	old := harnessCacheSyncTimeout
	harnessCacheSyncTimeout = 5 * time.Second
	t.Cleanup(func() { harnessCacheSyncTimeout = old })
}

// stillRunning reports an error if the manager stopped within d.
func stillRunning(h *granterHarness, d time.Duration) error {
	select {
	case err := <-h.startErr:
		return fmt.Errorf("mgr.Start returned: %v", err)
	case <-time.After(d):
		return nil
	}
}

// A restart on a platform that has a deployed definition. The definition's event handler used to start the Kind's
// watch itself, and Controller.Watch needs the lock that Controller.Start holds while it waits for the handler to
// see its initial events: Start returned an error after the cache-sync timeout and the manager (so core-provider)
// stopped, in shadow mode as in write mode. A short timeout makes that a few seconds. The control is the same manager
// with no definition: it keeps running either way, so what ends it is the definition.
func TestRBACGranter989ManagerStartsWithADeployedDefinition(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	for _, mode := range []rbacgrant.Mode{rbacgrant.ModeShadow, rbacgrant.ModeWrite} {
		t.Run(string(mode)+"/with a definition", func(t *testing.T) {
			shortSyncTimeout989(t)
			e := startStzEnv(t)
			h := newGranterHarness(t, e, mode, "")
			h.insp.answers = map[string][]rbacgrant.Resource{"existing": nodesGLW989}
			(&granterHarness{e: e}).definition(t, "d", false)
			plainComposition(t, e, stzGVK, "existing", map[string]string{ReleaseNameLabel: granterRelease + "existing"})
			h.start(t)
			if err := stillRunning(h, 20*time.Second); err != nil {
				t.Fatalf("the manager stopped with a deployed definition already there: %v", err)
			}
			// The Kind's watch was started by the worker: the composition that existed before is looked at.
			waitFor(t, "the composition that existed before the start to be looked at", func() bool { return h.insp.callsFor("existing") >= 1 })
		})
		t.Run(string(mode)+"/control: no definition", func(t *testing.T) {
			shortSyncTimeout989(t)
			e := startStzEnv(t)
			h := newGranterHarness(t, e, mode, "")
			h.start(t)
			if err := stillRunning(h, 20*time.Second); err != nil {
				t.Fatalf("control: the manager stopped with no definition at all: %v", err)
			}
		})
	}
}

// The guard: no Setup in this package may stop its manager, or leave its watch unstarted, when a deployed definition
// exists at start. Every Setup that has an event handler or a map function is registered on one manager with a short
// cache-sync timeout. (An event handler that reaches Controller.Watch deadlocks Start; a source-level check could only
// find the mention, so this checks the behaviour.)
func TestEverySetupSurvivesADeployedDefinitionAtStart(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	shortSyncTimeout989(t)
	e := startStzEnv(t)
	h := newGranterHarness(t, e, rbacgrant.ModeWrite, "")
	if err := SetupScaleToZero(h.mgr, e.kube, logging.NewNopLogger(), "", compositiondefinitionsv1alpha1.WrittenBy{}); err != nil {
		t.Fatal(err)
	}
	if err := SetupApiRefRoles(h.mgr, h.dyn, logging.NewNopLogger()); err != nil {
		t.Fatal(err)
	}
	yes := true
	e.definition(t, "d", &yes, "10m", nil) // deployed, Ready, opted in to scale-to-zero (an opted-out definition starts no wake watch)
	h.insp.answers = map[string][]rbacgrant.Resource{"existing": nodesGLW989}
	plainComposition(t, e, stzGVK, "existing", map[string]string{ReleaseNameLabel: granterRelease + "existing"})
	h.start(t)
	if err := stillRunning(h, 20*time.Second); err != nil {
		t.Fatalf("a manager with the granter, scale-to-zero and the apiRef Roles stopped with a deployed definition at start: %v", err)
	}
	waitFor(t, "the granter's watch", func() bool { return h.insp.callsFor("existing") >= 1 })
	waitFor(t, "scale-to-zero's wake watch", func() bool {
		return watchesFor(h.mgr.GetCache()).Registered(stzGVK, watchSubscriberScaleToZero)
	})
}
