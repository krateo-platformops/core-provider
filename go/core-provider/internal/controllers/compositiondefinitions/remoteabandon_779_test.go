package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	record "k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// #779. A remote definition being deleted whose target cannot be identified: the teardown cannot tell
// what on the target is safe to delete, so it deletes nothing and says so on Ready
// (TeardownAwaitingDecision) until the target is back or an admin annotates the definition with a
// reason. Every case goes through Observe, where the gate runs, with a fake spoke whose recorded
// actions say whether anything reached the target.

func newAbandonExternal(t *testing.T, targetErr error) (*external, *record.FakeRecorder, *audittest.Recorder, *dynamicfake.FakeDynamicClient, *int) {
	t.Helper()
	spoke := wiringFake()
	probes := 0
	hooks := wiringHooks()
	hooks.targetID = func(context.Context, dynamic.Interface) (string, error) {
		probes++
		if targetErr != nil {
			return "", targetErr
		}
		return "target-uid", nil
	}
	sink := audittest.NewRecorder(t)
	em := audit.New(sink.Logger(auditrec.Scope), audit.WithWriter(audit.WriterController),
		audit.WithActor("system:serviceaccount:krateo-system:core-provider", audit.ClassController))
	rec, err := auditrec.NewRecorder(em, metricnoop.NewMeterProvider(), func(context.Context, string) (map[string]string, error) { return map[string]string{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	events := record.NewFakeRecorder(10)
	e := &external{
		dynamic: spoke, mgmtDynamic: wiringFake(), client: kubefake.NewSimpleClientset(), remote: true,
		log: logging.NewNopLogger(), rec: events, audit: rec, remoteHooks: hooks,
	}
	return e, events, sink, spoke, &probes
}

func deletedRemoteCD(annotations map[string]string) *compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := wiringCD(true, false)
	cd.UID = types.UID("00000000-0000-4000-8000-0000000000cd")
	now := metav1.Now()
	cd.DeletionTimestamp = &now
	cd.Finalizers = []string{reconciler.QualifiedFinalizerName}
	cd.Annotations = annotations
	return cd
}

func spokeActions(spoke *dynamicfake.FakeDynamicClient) int { return len(spoke.Actions()) }

var errUnreachable = errors.New("reading the target's kube-system Namespace to identify the target: dial tcp 10.0.0.1:6443: i/o timeout")

func TestObserve_RemoteDeleteWithUnreachableTarget_HoldsWithTeardownAwaitingDecision_779(t *testing.T) {
	t.Attr("okf-feature", "remote-orphan-delete")
	e, events, sink, spoke, _ := newAbandonExternal(t, errUnreachable)
	cd := deletedRemoteCD(nil)

	obs, err := e.Observe(context.Background(), cd)
	if err == nil {
		t.Fatalf("Observe returned no error (obs %+v): the runtime would go on to Delete or release the finalizer", obs)
	}
	if !reconciler.IsReadyAssessed(err) {
		t.Fatalf("the error is not marked ReadyAssessed, so the runtime replaces Ready with Deleting: %v", err)
	}
	ready := cd.GetCondition(rtv1.TypeReady)
	if ready.Status != metav1.ConditionFalse || string(ready.Reason) != cdreason.ReasonTeardownAwaitingDecision {
		t.Fatalf("Ready = %s/%s (%q), want False/TeardownAwaitingDecision", ready.Status, ready.Reason, ready.Message)
	}
	for _, want := range []string{cdreason.AbandonRemoteSeedAnnotation, "i/o timeout", "finalizer is held"} {
		if !strings.Contains(ready.Message, want) {
			t.Errorf("message %q does not contain %q", ready.Message, want)
		}
	}
	if n := spokeActions(spoke); n != 0 {
		t.Errorf("%d calls reached the target", n)
	}
	if len(sink.Records()) != 0 || len(events.Events) != 0 {
		t.Errorf("an audit record or Event was emitted without the annotation: %d records, %d events", len(sink.Records()), len(events.Events))
	}
}

func TestObserve_RemoteDeleteAbandonedWithAReason_ReleasesAndRecords_779(t *testing.T) {
	t.Attr("okf-feature", "remote-orphan-delete")
	e, events, sink, spoke, _ := newAbandonExternal(t, errUnreachable)
	cd := deletedRemoteCD(map[string]string{cdreason.AbandonRemoteSeedAnnotation: "  cluster decommissioned  "})

	obs, err := e.Observe(context.Background(), cd)
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if obs.ResourceExists {
		t.Fatal("ResourceExists = true: the runtime would call Delete instead of releasing the finalizer")
	}
	if n := spokeActions(spoke); n != 0 {
		t.Fatalf("%d calls reached the target: abandoning deletes nothing there", n)
	}

	select {
	case ev := <-events.Events:
		if !strings.Contains(ev, "Warning") || !strings.Contains(ev, reasonRemoteSeedAbandoned) || !strings.Contains(ev, "cluster decommissioned") {
			t.Errorf("Event %q does not name the reason", ev)
		}
	default:
		t.Fatal("no Event was emitted")
	}

	recs := sink.Records()
	if len(recs) != 1 {
		t.Fatalf("%d audit records, want 1", len(recs))
	}
	got := map[string]string{}
	for _, kv := range audittest.Attributes(recs[0]) {
		got[string(kv.Key)] = kv.Value.Emit()
	}
	want := map[string]string{
		"krateo.action":                auditrec.ActionRemoteSeedAbandon,
		"krateo.audit.verb":            "update",
		"krateo.audit.outcome":         audit.OutcomeSuccess,
		"krateo.audit.object_ref.kind": "CompositionDefinition",
		"krateo.audit.object_ref.name": "app",
		"krateo.audit.object_ref.uid":  string(cd.UID),
		"krateo.audit.cause_ref.uid":   string(cd.UID),
		"k8s.namespace.name":           "team",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("audit attribute %s = %q, want %q", k, got[k], v)
		}
	}
	audittest.AssertConformant(t, audit.WriterController, recs[0])
}

func TestObserve_RemoteDeleteWithEmptyAnnotation_StillHeld_779(t *testing.T) {
	for _, v := range []string{"", "   "} {
		e, events, sink, spoke, _ := newAbandonExternal(t, errUnreachable)
		cd := deletedRemoteCD(map[string]string{cdreason.AbandonRemoteSeedAnnotation: v})

		obs, err := e.Observe(context.Background(), cd)
		if err == nil || obs.ResourceExists {
			t.Fatalf("value %q: Observe = %+v, %v; want an error holding the finalizer", v, obs, err)
		}
		ready := cd.GetCondition(rtv1.TypeReady)
		if string(ready.Reason) != cdreason.ReasonTeardownAwaitingDecision {
			t.Fatalf("value %q: Ready reason %q, want TeardownAwaitingDecision", v, ready.Reason)
		}
		if !strings.Contains(ready.Message, "non-empty reason is required") {
			t.Errorf("value %q: message %q does not say a reason is required", v, ready.Message)
		}
		if spokeActions(spoke) != 0 || len(sink.Records()) != 0 || len(events.Events) != 0 {
			t.Errorf("value %q: something was written or recorded", v)
		}
	}
}

// The annotation skips only the wait. A target that can be identified is torn down as without it:
// Observe does not take the abandon path (no Event, no record), and goes on to the chart and the
// ownership-checked teardown, which is the step that still runs.
func TestObserve_RemoteDeleteAnnotatedButTargetReachable_GateDoesNotAbandon_779(t *testing.T) {
	e, events, sink, spoke, probes := newAbandonExternal(t, nil)
	cd := deletedRemoteCD(map[string]string{cdreason.AbandonRemoteSeedAnnotation: "cluster decommissioned"})

	proceed, obs, err := e.remoteDeleteGate(context.Background(), cd)
	if !proceed || err != nil || obs.ResourceExists {
		t.Fatalf("gate = proceed %v, obs %+v, err %v; want proceed with nothing decided", proceed, obs, err)
	}
	if *probes != 1 {
		t.Errorf("target identified %d times, want 1", *probes)
	}
	if len(sink.Records()) != 0 || len(events.Events) != 0 || spokeActions(spoke) != 0 {
		t.Errorf("the annotation had an effect on a reachable target: %d records, %d events", len(sink.Records()), len(events.Events))
	}
	if r := cd.GetCondition(rtv1.TypeReady); string(r.Reason) == cdreason.ReasonTeardownAwaitingDecision {
		t.Errorf("Ready = %s on a reachable target", r.Reason)
	}

	// And the teardown step that follows is the ownership-checked one, called as it is without the annotation.
	called := false
	e.remoteHooks.teardownSeed = func(context.Context, client.Client, dynamic.Interface, string, string) error {
		called = true
		return nil
	}
	if err := e.teardownRemoteSeedIfNeeded(context.Background(), cd); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Error("the ownership-checked teardown did not run for an annotated definition whose target is reachable")
	}
}

// Not gated: a local definition, and a remote one that is not being deleted, never read the target.
func TestRemoteDeleteGate_OnlyARemoteDefinitionBeingDeleted_779(t *testing.T) {
	for name, cd := range map[string]*compositiondefinitionsv1alpha1.CompositionDefinition{
		"local, being deleted": func() *compositiondefinitionsv1alpha1.CompositionDefinition {
			c := deletedRemoteCD(nil)
			c.Spec.Deploy = nil
			return c
		}(),
		"remote, not being deleted": func() *compositiondefinitionsv1alpha1.CompositionDefinition {
			c := deletedRemoteCD(nil)
			c.DeletionTimestamp = nil
			return c
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			e, _, _, _, probes := newAbandonExternal(t, errUnreachable)
			proceed, _, err := e.remoteDeleteGate(context.Background(), cd)
			if !proceed || err != nil || *probes != 0 {
				t.Fatalf("proceed %v err %v probes %d, want proceed, no error, no probe", proceed, err, *probes)
			}
		})
	}
}
