package deploy

import (
	"context"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"go.opentelemetry.io/otel/attribute"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #779 (audit nit of #767): the rbac.delete record of a chart-inspector object removed from a target
// carries the UID of the object that proved ownership and was deleted (live), not of the name-only
// object the call was made with, which has none.
func TestDeleteProjectedChartInspector_AuditRecordCarriesTheLiveUID_779(t *testing.T) {
	const liveUID = types.UID("11111111-2222-4333-8444-555555555555")
	coords := ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"}
	kube := fake.NewClientBuilder().WithScheme(seedScheme(t)).WithObjects(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system", UID: liveUID,
			Labels: map[string]string{SeededByHubLabel: ownHub}}},
	).Build()

	sink := audittest.NewRecorder(t)
	e := audit.New(sink.Logger(auditrec.Scope), audit.WithWriter(audit.WriterController),
		audit.WithActor("system:serviceaccount:krateo-system:core-provider", audit.ClassController))
	r, err := auditrec.NewRecorder(e, metricnoop.NewMeterProvider(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cause := audit.CauseRef{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions",
		Namespace: "team", Name: "app", UID: "00000000-0000-4000-8000-0000000000cd", Generation: 1}
	ctx := auditrec.WithScope(context.Background(), r, cause)

	if err := DeleteProjectedChartInspector(ctx, kube, coords, ownHub); err != nil {
		t.Fatal(err)
	}
	var uids []string
	for _, rec := range sink.Records() {
		var kind, uid string
		for _, kv := range audittest.Attributes(rec) {
			switch kv.Key {
			case attribute.Key("krateo.audit.object_ref.kind"):
				kind = kv.Value.Emit()
			case attribute.Key("krateo.audit.object_ref.uid"):
				uid = kv.Value.Emit()
			}
		}
		if kind == "ServiceAccount" {
			uids = append(uids, uid)
		}
	}
	if len(uids) != 1 || uids[0] != string(liveUID) {
		t.Fatalf("ServiceAccount delete records carry uids %q, want exactly [%s]", uids, liveUID)
	}
}
