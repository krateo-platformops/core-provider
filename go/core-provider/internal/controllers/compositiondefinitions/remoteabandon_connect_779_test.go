package compositiondefinitions

import (
	"context"
	"strings"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	"github.com/krateo-platformops/core-provider/apis"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	record "k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #779: a target whose kubeconfig Secret cannot be read fails in Connect, before Observe. For a
// definition being deleted that must not become the runtime's Deleting for ever with no override:
// Connect hands Observe the cause and remoteDeleteGate holds or releases it.

func connectorForUnreadableKubeconfig(t *testing.T) (*connector, *record.FakeRecorder, *audittest.Recorder) {
	t.Helper()
	sc := runtime.NewScheme()
	if err := apis.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	// The KubernetesTarget exists; the Secret its kubeconfigRef names does not.
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "spoke"},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Namespace: "team", Name: "spoke-kubeconfig"}, Key: "kubeconfig"},
		},
	}
	kube := fake.NewClientBuilder().WithScheme(sc).WithObjects(kt).Build()

	sink := audittest.NewRecorder(t)
	em := audit.New(sink.Logger(auditrec.Scope), audit.WithWriter(audit.WriterController),
		audit.WithActor("system:serviceaccount:krateo-system:core-provider", audit.ClassController))
	rec, err := auditrec.NewRecorder(em, metricnoop.NewMeterProvider(), func(context.Context, string) (map[string]string, error) { return map[string]string{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	events := record.NewFakeRecorder(10)
	return &connector{kube: kube, log: logging.NewNopLogger(), recorder: events, audit: rec}, events, sink
}

func TestConnectObserve_UnreadableKubeconfigDuringDelete_HoldsWithTeardownAwaitingDecision_779(t *testing.T) {
	c, events, sink := connectorForUnreadableKubeconfig(t)
	cd := deletedRemoteCD(nil)

	ext, err := c.Connect(context.Background(), cd)
	if err != nil {
		t.Fatalf("Connect returned %v: the runtime would report Deleting for ever with no override", err)
	}
	_, err = ext.Observe(context.Background(), cd)
	if err == nil || !reconciler.IsReadyAssessed(err) {
		t.Fatalf("Observe error = %v, want a ReadyAssessed error holding the finalizer", err)
	}
	ready := cd.GetCondition(rtv1.TypeReady)
	if ready.Status != metav1.ConditionFalse || string(ready.Reason) != cdreason.ReasonTeardownAwaitingDecision {
		t.Fatalf("Ready = %s/%s (%q), want False/TeardownAwaitingDecision", ready.Status, ready.Reason, ready.Message)
	}
	for _, want := range []string{"kubeconfig secret team/spoke-kubeconfig", cdreason.AbandonRemoteSeedAnnotation} {
		if !strings.Contains(ready.Message, want) {
			t.Errorf("message %q does not contain %q", ready.Message, want)
		}
	}
	if len(events.Events) != 0 || len(sink.Records()) != 0 {
		t.Error("an Event or audit record was emitted without the annotation")
	}
}

func TestConnectObserve_UnreadableKubeconfigDuringDelete_AbandonedWithAReason_Releases_779(t *testing.T) {
	t.Attr("okf-feature", "remote-orphan-delete")
	c, events, sink := connectorForUnreadableKubeconfig(t)
	cd := deletedRemoteCD(map[string]string{cdreason.AbandonRemoteSeedAnnotation: "kubeconfig revoked"})

	ext, err := c.Connect(context.Background(), cd)
	if err != nil {
		t.Fatal(err)
	}
	obs, err := ext.Observe(context.Background(), cd)
	if err != nil || obs.ResourceExists {
		t.Fatalf("Observe = %+v, %v; want ResourceExists=false and no error, so the runtime releases the finalizer", obs, err)
	}
	select {
	case ev := <-events.Events:
		if !strings.Contains(ev, reasonRemoteSeedAbandoned) || !strings.Contains(ev, "kubeconfig revoked") {
			t.Errorf("Event %q does not name the reason", ev)
		}
	default:
		t.Fatal("no Event emitted")
	}
	if n := len(sink.Records()); n != 1 {
		t.Fatalf("%d audit records, want 1", n)
	}
	audittest.AssertConformant(t, audit.WriterController, sink.Records()[0])
}

// A definition that is not being deleted keeps the old behaviour: Connect fails.
func TestConnect_UnreadableKubeconfigWhenNotDeleting_StillFails_779(t *testing.T) {
	c, _, _ := connectorForUnreadableKubeconfig(t)
	cd := deletedRemoteCD(nil)
	cd.DeletionTimestamp = nil
	if _, err := c.Connect(context.Background(), cd); err == nil {
		t.Fatal("Connect succeeded for a live definition whose kubeconfig cannot be read")
	}
}
