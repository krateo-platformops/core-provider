//go:build envtest

package compositiondefinitions

import (
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/provider-runtime/pkg/meta"
)

// core-provider#713 through provider-runtime's reconciler and the real connector. A NEW definition whose
// chart cannot be read answered "absent", so the runtime called Create, Create failed on the same chart,
// and the runtime wrote Ready=False/Creating over the Unavailable Observe had set: a converging reason
// with no deadline, for a definition that is stuck. The refusal is served as Unavailable, and Create is
// never called, so no create handshake starts.
func TestEnvtest_713_NewDefinitionWithAnUnreadableChart(t *testing.T) {
	e := start644(t)

	t.Run("never reconciled: Unavailable, no Create, and it recovers when the chart appears", func(t *testing.T) {
		d := e.define(t, "never713", "never713", nil) // no chart is served: a 404
		for i := 0; i < 3; i++ {
			if _, err := d.pass(); err == nil {
				t.Fatalf("pass %d: no error; a refusal is requeued with backoff so it is retried", i)
			}
			if got := d.cond("Ready"); got != "False/ChartUnreadable" {
				t.Fatalf("pass %d: Ready = %s (%q), want False/ChartUnreadable; the runtime's Create path writes Creating", i, got, d.message("Ready"))
			}
		}
		if m := d.message("Ready"); !strings.Contains(m, "chart could not be read") {
			t.Errorf("Ready message %q does not say the chart could not be read", m)
		}
		if d.cond("Synced") != "False/ReconcileError" {
			t.Errorf("Synced = %s, want False/ReconcileError", d.cond("Synced"))
		}
		cd := d.cd()
		for _, k := range []string{meta.AnnotationKeyExternalCreatePending, meta.AnnotationKeyExternalCreateFailed} {
			if _, ok := cd.GetAnnotations()[k]; ok {
				t.Errorf("annotation %s is set: Create was called", k)
			}
		}
		if cd.Status.ObservedGeneration != cd.Generation {
			t.Errorf("observedGeneration %d, generation %d: Unavailable is about this spec's chart", cd.Status.ObservedGeneration, cd.Generation)
		}
		// The chart appears: state (b).
		e.charts.add(t, "never713", "1.0.0", `{"type":"object"}`)
		d.rest(8)
		d.want("chart published", 1, 1, "True/Available")
	})

	t.Run("create pending: Observe still answers absent, so the runtime's recovery is reached", func(t *testing.T) {
		d := e.define(t, "pending713", "pending713", nil)
		d.annotate(map[string]string{meta.AnnotationKeyExternalCreatePending: time.Now().UTC().Format(meta.MarkerTimeLayout)})
		for i := 0; i < 2; i++ { // the first adds the finalizer
			_, _ = d.pass()
		}
		// The guard writes Creating and the error on Synced, and returns nil: it waits out its grace.
		if m := d.message("Synced"); !strings.Contains(m, "cannot determine creation result") {
			t.Fatalf("Synced = %s (%q); the runtime's unresolved-create guard was not reached (Observe errored instead of answering)", d.cond("Synced"), m)
		}
	})
}
