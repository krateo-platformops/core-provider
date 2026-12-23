package getters

import (
	"context"
	"testing"
	"time"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"github.com/krateo-platformops/core-provider/internal/tools/retry"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// #1014, through the migration itself: what a 409 becomes in the audit trail depends on whether a write
// followed it, not on whether another attempt began.
func TestMigrationConflictInTheAuditTrail(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	t.Cleanup(func() { retryWait = retry.Wait })
	retryWait = func(context.Context, time.Duration) error { return nil }
	gr := schema.GroupResource{Group: "composition.krateo.io", Resource: "fireworksapps"}
	for _, tc := range []struct {
		name      string
		readFails bool
		failures  int
	}{{"repeated and written", false, 0}, {"the next read is refused", true, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			dyn := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				{Group: "composition.krateo.io", Version: "v0-3-0", Resource: "fireworksapps"}: "TheCompositionsList",
			}, newTestComposition("test-composition", "default", "v0-3-0"))
			updates := 0
			dyn.PrependReactor("update", "fireworksapps", func(clienttesting.Action) (bool, runtime.Object, error) {
				updates++
				return updates == 1, nil, apierrors.NewConflict(gr, "test-composition", nil)
			})
			dyn.PrependReactor("get", "fireworksapps", func(clienttesting.Action) (bool, runtime.Object, error) {
				return tc.readFails && updates > 0, nil, apierrors.NewForbidden(gr, "test-composition", nil)
			})
			rec := audittest.NewRecorder(t)
			mp := sdkmetric.NewMeterProvider()
			t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
			r, err := auditrec.NewRecorder(audit.New(rec.Logger(auditrec.Scope), audit.WithWriter(audit.WriterController),
				audit.WithActor("system:serviceaccount:krateo-system:core-provider", audit.ClassController), audit.WithMeterProvider(mp)), mp, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx := auditrec.WithScope(context.Background(), r, audit.CauseRef{Resource: "compositiondefinitions", Name: "cd", UID: "u"})
			_, err = UpdateCompositionsVersion(ctx, dyn, testCompositionGVR(), "v0-3-0", "v2", DefinitionRef{}, MigrationOptions{})
			if (err != nil) != tc.readFails {
				t.Fatalf("control: the migration returned %v", err)
			}
			failures := 0
			for _, x := range rec.Records() {
				for _, kv := range audittest.Attributes(x) {
					if string(kv.Key) == audit.KeyOutcome && kv.Value.Emit() == audit.OutcomeFailure {
						failures++
					}
				}
			}
			if failures != tc.failures || updates == 0 {
				t.Errorf("%d failure records after %d updates, want %d", failures, updates, tc.failures)
			}
		})
	}
}
