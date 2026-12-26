//go:build envtest

package composition

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The promise behind the CRD label krateo.io/reports-readiness (plumbing conditions.LabelReportsReadiness),
// which core-provider stamps on every composition CRD it generates: this controller EVENTUALLY writes
// status.observedGeneration or a Ready condition on EVERY composition, including one it rejects. A reader
// that waits on a labelled kind (the Helm 4 waiter) treats an object with neither as "not yet reconciled",
// so a path that leaves neither makes an install hang until its timeout.
//
// Each case runs the REAL unstructured-runtime controller with the REAL handler against a real
// apiserver, on a composition that this controller rejects or fails on, and reads the STORED object.
// Synced alone does not count: it is not Ready and not observedGeneration.

// chartWithFiles serves a chart tarball carrying the given files (Chart.yaml is added).
func chartWithFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	files["Chart.yaml"] = "apiVersion: v2\nname: p636\nversion: 0.1.0\n"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "p636/" + name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	tgz := buf.Bytes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tgz) }))
	t.Cleanup(srv.Close)
	return chartURL(srv, tgz, "p636-0.1.0.tgz")
}

func condStr(c *metav1.Condition) string {
	if c == nil {
		return "absent"
	}
	return string(c.Status) + "/" + c.Reason
}

// reportsReadiness is the promise, read off a stored object.
func reportsReadiness(u *unstructured.Unstructured) (observedGeneration int64, ready *metav1.Condition) {
	og, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	return og, condOf(u, "Ready")
}

func TestEnvtest_ReportsReadiness_EveryRejectionLeavesObservedGenerationOrReady(t *testing.T) {
	t.Attr("okf-feature", "composition-observed-generation")
	const valuesSchema = `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"k":{"type":"string","maxLength":2}}}`
	cases := []struct {
		name  string
		setup func(t *testing.T, a *arm636)
		spec  map[string]any
		ann   map[string]string
		// judged: the stored object carries observedGeneration (#831), because the Ready it carries describes this
		// generation. Not judged: a chart-inspector that gave no answer, a repository that refused the package, a pause.
		judged bool
		// oneWrite: the case runs through Create's recordJudgedGeneration (a refused first create), the one site
		// that persists the stamp outside the runtime's own write. The first state carrying the stamp must carry
		// its Ready.
		oneWrite bool
	}{
		{
			name: "chart-inspector accepts, then helm's own render rejects the values (values.schema.json)",
			setup: func(t *testing.T, a *arm636) {
				a.getter(func(g *getter636) {
					g.url = chartWithFiles(t, map[string]string{"values.schema.json": valuesSchema, "templates/cm.yaml": chart636["app.yaml"]})
				})
			},
			spec: map[string]any{"k": "far-too-long", "hookns": "x"}, judged: true,
		},
		{
			name: "chart-inspector accepts, then helm's own render fails (a fail in a template)",
			setup: func(t *testing.T, a *arm636) {
				a.getter(func(g *getter636) {
					g.url = chartWithFiles(t, map[string]string{"templates/cm.yaml": "{{ fail \"cannot render\" }}\n"})
				})
			},
			spec: map[string]any{"k": "v1", "hookns": "x"}, judged: true,
		},
		{
			name: "chart-inspector refuses: values violate the schema (400 ValuesSchemaViolation)",
			setup: func(t *testing.T, a *arm636) {
				a.inspector646(&failure646{http.StatusBadRequest, schemaViolationBody(t, "chart \"p636\": - at '/k': maxLength: got 12, want 2")})
			},
			spec: map[string]any{"k": "far-too-long", "hookns": "x"}, judged: true,
		},
		{
			name: "chart-inspector refuses: a template fail (400 TemplateRefused)",
			setup: func(t *testing.T, a *arm636) {
				a.inspector646(&failure646{http.StatusBadRequest, templateRefusedBody(t, "execution error at (p636/templates/cm.yaml:1:3): cannot render")})
			},
			spec: map[string]any{"k": "v1", "hookns": "x"}, judged: true,
		},
		{
			name: "a create refused: chart-inspector refuses the render (CreateNotCommitted)",
			setup: func(t *testing.T, a *arm636) {
				a.inspector646(refused646(t))
			},
			spec: map[string]any{"k": "v1", "hookns": "x"}, judged: true, oneWrite: true,
		},
		{
			name: "chart-inspector is unreachable",
			setup: func(t *testing.T, a *arm636) {
				a.h.chartInspectorUrl = "http://127.0.0.1:1"
			},
			spec: map[string]any{"k": "v1", "hookns": "x"},
		},
		{
			name: "the chart repository refuses the package (a 4xx, Observe fails before any create)",
			setup: func(t *testing.T, a *arm636) {
				a.h.packageInfoGetter = refusedGetter{}
			},
			spec: map[string]any{"k": "v1", "hookns": "x"},
		},
		{
			name: "a graceful-paused composition, never reconciled",
			setup: func(t *testing.T, a *arm636) {
				a.getter(func(g *getter636) { g.url = "http://127.0.0.1:1/never.tgz" }) // a paused one must not even fetch
			},
			spec: map[string]any{"k": "v1", "hookns": "x"},
			ann: map[string]string{
				compositionMeta.AnnotationKeyReconciliationGracefullyPaused:     "true",
				compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime: "2026-10-29T23:08:23Z",
			},
			judged: true, // #831: generation 1 waits behind the pause: Ready=Unknown/ReconcileGracefullyPaused, with the stamp
		},
	}
	for i, tc := range cases {
		tc := tc
		ns := "rr-" + string(rune('a'+i))
		t.Run(tc.name, func(t *testing.T) {
			e := start636(t)
			a := e.arm(t, ns, getter636{ann: map[string]string{}})
			tc.setup(t, a)
			meta := map[string]any{"name": "fw", "namespace": ns}
			if tc.ann != nil {
				m := map[string]any{}
				for k, v := range tc.ann {
					m[k] = v
				}
				meta["annotations"] = m
			}
			if _, err := e.dyn.Resource(gvr636).Namespace(ns).Create(e.ctx, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": gvr636.GroupVersion().String(), "kind": "Firework", "metadata": meta, "spec": tc.spec,
			}}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			stopWatch := a.watchWrites831()
			stop := a.run636()
			// Wait for the controller to have written anything, then for several more passes.
			deadline := time.Now().Add(30 * time.Second)
			for time.Now().Before(deadline) {
				u := a.get()
				og, ready := reportsReadiness(u)
				if og != 0 || ready != nil || condOf(u, "Synced") != nil {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			time.Sleep(4 * time.Second)
			stop()
			writes := stopWatch()
			u := a.get()
			og, ready := reportsReadiness(u)
			t.Logf("SAMPLE generation=%d observedGeneration=%d Ready=%s ChartRenderable=%s conditions=%s", u.GetGeneration(), og, condStr(ready), condStr(condOf(u, "ChartRenderable")), a.conds646())
			if og == 0 && ready == nil {
				t.Errorf("PROMISE BROKEN: the stored object has neither status.observedGeneration nor a Ready condition; conditions=%s", a.conds646())
			}
			// #831: a refusal of the spec is a judgment on it, so it carries the generation; a write that did not judge
			// the spec (no answer from chart-inspector, a repository that refused, a pause) leaves it 0 here.
			if tc.judged && og != u.GetGeneration() {
				t.Errorf("#831: observedGeneration = %d, want %d: the Ready this rejection carries describes the current spec", og, u.GetGeneration())
			}
			if tc.oneWrite {
				want := condStr(ready)
				seenStamp := false
				for _, w := range writes {
					if w.obsGen == u.GetGeneration() {
						seenStamp = true
						if w.ready != want {
							t.Errorf("#831 one write: the first state carrying observedGeneration %d has Ready %q, want %q: recordJudgedGeneration persisted the stamp apart from its Ready (%v)", w.obsGen, w.ready, want, writes)
						}
						break
					}
				}
				if !seenStamp {
					t.Errorf("#831 one write: no observed state carried observedGeneration %d (%v): the watch saw nothing", u.GetGeneration(), writes)
				}
			}
			if !tc.judged && og != 0 {
				t.Errorf("#831: observedGeneration = %d, want 0: nothing here judged the spec", og)
			}
		})
	}
}
