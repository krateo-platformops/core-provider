//go:build envtest

package composition

import (
	"net/http"
	"testing"
	"time"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #831: status.observedGeneration is the generation the stored conditions DESCRIBE. A write whose Ready was
// judged against the current spec stamps it, refusals included; a write that did not judge the spec leaves it.
//
// Each case runs the REAL unstructured-runtime controller with the REAL handler against a real apiserver:
// generation 1 is installed and reads Ready=True with observedGeneration 1; then the spec is edited
// (generation 2) under the condition of the case, and the STORED object is read by GET. The chart-inspector
// stand-in answers as production does: a 400 carrying the TemplateRefused / ValuesSchemaViolation body
// (schemaViolationBody, templateRefusedBody), or no answer at all. It is not the default stand-in that
// accepts every chart.

func (a *arm636) obsGen831() int64 {
	og, _, _ := unstructured.NestedInt64(a.get().Object, "status", "observedGeneration")
	return og
}

func TestEnvtest_831_ObservedGenerationIsTheGenerationTheConditionsDescribe(t *testing.T) {
	const valuesSchema = `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"k":{"type":"string","maxLength":2}}}`
	cases := []struct {
		name string
		// arm changes what the second pass meets; the runtime is stopped while it runs.
		arm func(t *testing.T, a *arm636)
		// spec is generation 2's spec.
		spec  map[string]any
		ready string // the Ready reason the case waits for ("" : wait for waitFor)
		// waitFor, when set, is what the case waits for instead of a Ready reason.
		waitFor func(a *arm636) bool
		// judged: the write described generation 2, so observedGeneration is 2; otherwise it stays 1.
		judged bool
	}{
		{
			name: "chart-inspector refuses (400 TemplateRefused)",
			arm: func(t *testing.T, a *arm636) {
				a.inspector646(&failure646{http.StatusBadRequest, templateRefusedBody(t, "execution error at (p636/templates/cm.yaml:1:3): cannot render")})
			},
			spec: map[string]any{"k": "v2", "hookns": "x"}, ready: "Unavailable", judged: true,
		},
		{
			name: "chart-inspector refuses (400 ValuesSchemaViolation)",
			arm: func(t *testing.T, a *arm636) {
				a.inspector646(&failure646{http.StatusBadRequest, schemaViolationBody(t, "chart \"p636\": - at '/k': maxLength: got 12, want 2")})
			},
			spec: map[string]any{"k": "far-too-long", "hookns": "x"}, ready: "Unavailable", judged: true,
		},
		{
			name: "values the chart's values.schema.json rejects, chart-inspector having accepted them",
			arm: func(t *testing.T, a *arm636) {
				a.getter(func(g *getter636) {
					g.url = chartWithFiles(t, map[string]string{"values.schema.json": valuesSchema, "templates/cm.yaml": chart636["app.yaml"]})
				})
			},
			spec: map[string]any{"k": "far-too-long", "hookns": "x"}, ready: "Unavailable", judged: true,
		},
		{
			name: "helm's own render fails (a fail in a template), chart-inspector having accepted it",
			arm: func(t *testing.T, a *arm636) {
				a.getter(func(g *getter636) {
					g.url = chartWithFiles(t, map[string]string{"templates/cm.yaml": "{{ fail \"cannot render\" }}\n"})
				})
			},
			spec: map[string]any{"k": "v2", "hookns": "x"}, ready: "Unavailable", judged: true,
		},
		{
			name: "the management policy withholds the update (UpdateWithheldByPolicy)",
			arm: func(t *testing.T, a *arm636) {
				a.setAnnotation("krateo.io/management-policy", "observe")
			},
			spec: map[string]any{"k": "v2", "hookns": "x"}, ready: "UpdateWithheldByPolicy", judged: true,
		},
		{
			name: "chart-inspector gives no answer (inside the grace Ready is kept: nothing was judged)",
			arm: func(t *testing.T, a *arm636) {
				a.h.chartInspectorUrl = "http://127.0.0.1:1"
			},
			spec: map[string]any{"k": "v2", "hookns": "x"},
			waitFor: func(a *arm636) bool {
				c := condOf(a.get(), "ChartRenderable")
				return c != nil && c.Status == "False"
			},
		},
		{
			name: "the chart repository refuses the package (Observe fails before it reads the spec)",
			arm: func(t *testing.T, a *arm636) {
				a.h.packageInfoGetter = refusedGetter{}
			},
			spec: map[string]any{"k": "v2", "hookns": "x"},
			waitFor: func(a *arm636) bool {
				c := condOf(a.get(), "Synced")
				return c != nil && c.Status == "False" && c.Reason == "ReconcileError"
			},
		},
		{
			name: "a graceful pause in effect (ReconcileGracefullyPaused)",
			arm: func(t *testing.T, a *arm636) {
				a.setAnnotation(compositionMeta.AnnotationKeyReconciliationGracefullyPaused, "true")
				a.setAnnotation(compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime, "2026-10-29T23:08:23Z")
			},
			spec: map[string]any{"k": "v2", "hookns": "x"}, ready: "ReconcileGracefullyPaused",
		},
	}
	for i, tc := range cases {
		tc := tc
		ns := "og-" + string(rune('a'+i))
		t.Run(tc.name, func(t *testing.T) {
			e := start636(t)
			a := e.arm(t, ns, getter636{ann: map[string]string{}})
			a.create646(nil)

			// Generation 1 is judged and succeeds.
			stop := a.run636()
			waitUntil(t, "generation 1 Ready=True with observedGeneration 1", 120*time.Second, func() bool {
				u := a.get()
				og, ready := reportsReadiness(u)
				return ready != nil && ready.Status == "True" && og == u.GetGeneration() && og >= 1
			})
			stop()
			g1 := a.get().GetGeneration()
			if og := a.obsGen831(); og != g1 {
				t.Fatalf("control: after the install observedGeneration %d, generation %d", og, g1)
			}

			// Generation 2, under the case's condition.
			tc.arm(t, a)
			a.edit(func(u *unstructured.Unstructured) { u.Object["spec"] = tc.spec })
			g2 := a.get().GetGeneration()
			if g2 <= g1 {
				t.Fatalf("control: the edit did not advance generation: %d -> %d", g1, g2)
			}
			stop = a.run636()
			waitUntil(t, "the second pass's own write", 90*time.Second, func() bool {
				if tc.waitFor != nil {
					return tc.waitFor(a)
				}
				c := condOf(a.get(), "Ready")
				return c != nil && c.Reason == tc.ready
			})
			time.Sleep(3 * time.Second) // several passes: none may move it either way
			stop()

			u := a.get()
			og, ready := reportsReadiness(u)
			t.Logf("SAMPLE generation=%d observedGeneration=%d Ready=%s conditions=%s", u.GetGeneration(), og, condStr(ready), a.conds646())
			want := g1
			if tc.judged {
				want = g2
			}
			if og != want {
				t.Errorf("observedGeneration = %d, want %d (generation %d; the write %s the spec)", og, want, u.GetGeneration(),
					map[bool]string{true: "judged", false: "did not judge"}[tc.judged])
			}
			if tc.judged && (ready == nil || ready.Reason != tc.ready) {
				t.Errorf("Ready = %s, want reason %s", condStr(ready), tc.ready)
			}
		})
	}
}
