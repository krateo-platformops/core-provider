package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// #713: a definition that never reconciled (no GVK on status) and whose chart cannot be read is refused
// from Observe, Ready=False/Unavailable with the error marked ReadyAssessed, so the runtime never calls
// Create (whose failure it writes as Creating, converging for ever). Every other input state with an
// unreadable chart keeps answering from status, so the runtime's unresolved-create recovery (#235) and
// the delete path (#719) still run.
//
// The states, and the answer for each (ResourceExists, error, Ready reason):
//
//	a  never reconciled, nothing in flight         absent->REFUSED (was: absent, nil)   Unavailable (was: Creating)
//	b  never reconciled, chart readable            not here: Observe never calls observeWithoutChart
//	c  create pending / half-created               absent, nil (unchanged)              Unavailable, then the runtime's guard
//	d  reconciled before (GVK on status)           answered from the CRD (unchanged)    Unavailable
//	e  being deleted                               absent, nil (unchanged)              the runtime's Deleting
//	f  Create withheld by policy                   absent, nil (unchanged)              the runtime's CreateWithheldByPolicy
func TestObserveWithoutChart_713_InputStates(t *testing.T) {
	cause := errors.New("pull oci://registry.invalid/chart: no such host")
	now := metav1.NewTime(time.Now())
	never := func(edit func(*compositiondefinitionsv1alpha1.CompositionDefinition)) *compositiondefinitionsv1alpha1.CompositionDefinition {
		cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
		cd.SetName("never-reconciled")
		cd.SetNamespace("krateo-system")
		if edit != nil {
			edit(cd)
		}
		return cd
	}
	pendingAt := func(ts time.Time) func(*compositiondefinitionsv1alpha1.CompositionDefinition) {
		return func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) { meta.SetExternalCreatePending(cd, ts) }
	}

	for _, tc := range []struct {
		name        string
		cd          *compositiondefinitionsv1alpha1.CompositionDefinition
		wantRefused bool
		wantExists  bool
	}{
		{name: "a: never reconciled, nothing in flight", cd: never(nil), wantRefused: true},
		{name: "a: never reconciled, a failed earlier create (failed is the newest marker)", cd: never(func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
			meta.SetExternalCreatePending(cd, time.Now().Add(-time.Minute))
			meta.SetExternalCreateFailed(cd, time.Now())
		}), wantRefused: true},
		{name: "c: create pending", cd: never(pendingAt(time.Now()))},
		{name: "c: create pending long ago, past the runtime's grace", cd: never(pendingAt(time.Now().Add(-24 * time.Hour)))},
		{name: "d: reconciled before, CRD present", cd: cdWithStatusGVK("composition.krateo.io/v1-0-0", "FireworksApp", "fireworksapps"), wantExists: true},
		{name: "e: being deleted", cd: never(func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
			cd.DeletionTimestamp = &now
			cd.Finalizers = []string{reconciler.QualifiedFinalizerName}
		})},
		{name: "f: Create withheld by policy", cd: never(func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
			cd.SetAnnotations(map[string]string{"krateo.io/management-policy": "observe,update"})
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := clientfake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(generatedCRD("fireworksapps", "composition.krateo.io", "v1-0-0")).Build()
			e := &external{kube: cli}
			obs, err := e.observeWithoutChart(context.Background(), tc.cd, cause, logging.NewNopLogger())

			if got := tc.cd.GetCondition("Ready"); got.Reason != "ChartUnreadable" || got.Status != metav1.ConditionFalse || !strings.Contains(got.Message, "registry.invalid") {
				t.Errorf("Ready = %s/%s (%q), want False/ChartUnreadable naming the cause", got.Status, got.Reason, got.Message)
			}
			if tc.wantRefused {
				if err == nil || !reconciler.IsReadyAssessed(err) {
					t.Fatalf("err = %v (assessed %v); want a ReadyAssessed error, which keeps Ready and stops Create", err, reconciler.IsReadyAssessed(err))
				}
				if !errors.Is(err, cause) {
					t.Errorf("err = %v does not wrap the chart error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v; want an answer, so the runtime's guard and delete path run", err)
			}
			if obs.ResourceExists != tc.wantExists {
				t.Errorf("ResourceExists = %v, want %v", obs.ResourceExists, tc.wantExists)
			}
		})
	}
}

// The refusal logs the "definition refused" line (docs/internals/engine-log-lines.md) through the
// production wrapper, once, with reason Unavailable and verdict failed; and the answered states log none.
func TestObserveWithoutChart_713_RefusalLine(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pending   bool
		wantLines int
	}{
		{name: "never reconciled: one line", wantLines: 1},
		{name: "create pending: an answer, no line", pending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf, engine, _ := recordingLoggers()
			cd := refusalCD()
			if tc.pending {
				meta.SetExternalCreatePending(cd, time.Now())
			}
			e := &external{kube: clientfake.NewClientBuilder().WithScheme(scheme(t)).Build()}
			ext := &stubExternal{observe: func(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (reconciler.ExternalObservation, error) {
				return e.observeWithoutChart(ctx, cr, errors.New("chart gone"), logging.NewNopLogger())
			}}
			kc := clientfake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(cd).WithStatusSubresource(cd).Build()
			rec := newRefusalReconciler(t, kc, stubConnector{ext}, engine)
			_, _ = rec.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cd)})

			lines := buf.lines(t, RefusalMessage)
			if len(lines) != tc.wantLines {
				t.Fatalf("%d %q lines, want %d: %v", len(lines), RefusalMessage, tc.wantLines, buf.raw())
			}
			if tc.wantLines == 1 {
				if lines[0]["reason"] != "ChartUnreadable" || lines[0]["verdict"] != "failed" {
					t.Errorf("line = %v, want reason %s verdict failed", lines[0], "ChartUnreadable")
				}
			}
		})
	}
}
