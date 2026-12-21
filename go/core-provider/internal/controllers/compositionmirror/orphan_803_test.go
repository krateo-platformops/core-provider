package compositionmirror

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// core-provider#803: a remote CompositionDefinition annotated krateo.io/deletion-policy: orphan is
// released by the runtime without a Delete, but the mirror's own finalizer still garbage-collected the
// definition's spoke mirrors (whose Helm releases the spoke cdc then finalized) and deleted its hub
// compositions. The mirror must apply the same decision and release with nothing deleted.

type orphanHarness struct {
	r          *Reconciler
	hub        client.Client
	hubDyn     dynamic.Interface
	spokes     map[string]dynamic.Interface // keyed by the mirror's name, which is also its spoke
	spokeCalls int
	events     *record.FakeRecorder
	sink       *audittest.Recorder
	hubUIDs    map[string]types.UID
	spokeUIDs  map[string]types.UID
}

// newOrphanHarness builds a deleting remote definition "orph" (annotated as given) owning two hub
// compositions (comp-1 on its default spoke-a, comp-2 annotated onto spoke-b), each mirrored on its
// spoke. Every spoke resolution and every discovery call is counted; with spokeUnreachable the
// resolver also fails.
func newOrphanHarness(t *testing.T, annotations map[string]string, spokeUnreachable bool) *orphanHarness {
	t.Helper()
	ktB := &compositiondefinitionsv1alpha1.KubernetesTarget{ObjectMeta: metav1.ObjectMeta{Name: "spoke-b", Namespace: sharedNS}}
	cd := definition("orph", "spoke-a")
	cd.Annotations = annotations
	cd.UID = types.UID("uid-orph-cd")
	cd.SetFinalizers([]string{cdFinalizer})

	scheme := runtime.NewScheme()
	if err := compositiondefinitionsv1alpha1.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	hub := fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(cd, ktB).Build()
	if err := hub.Delete(context.Background(), cd); err != nil {
		t.Fatal(err)
	}

	hubDyn := newFakeDyn(
		withUID(ownedBy(portal("comp-1", nil, false), "orph", "v1-0-0")),
		withUID(withTarget(ownedBy(portal("comp-2", nil, false), "orph", "v1-0-0"), "spoke-b")),
	)
	spokeByTarget := map[string]dynamic.Interface{
		"spoke-a": newFakeDyn(mirrorOf("comp-1", "orph", "")),
		"spoke-b": newFakeDyn(mirrorOf("comp-2", "orph", "")),
	}

	sink := audittest.NewRecorder(t)
	em := audit.New(sink.Logger(auditrec.Scope), audit.WithWriter(audit.WriterController),
		audit.WithActor("system:serviceaccount:krateo-system:core-provider", audit.ClassController))
	rec, err := auditrec.NewRecorder(em, metricnoop.NewMeterProvider(), func(context.Context, string) (map[string]string, error) { return map[string]string{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	events := record.NewFakeRecorder(10)
	h := &orphanHarness{
		hub: hub, hubDyn: hubDyn, events: events, sink: sink,
		spokes:  map[string]dynamic.Interface{"comp-1": spokeByTarget["spoke-a"], "comp-2": spokeByTarget["spoke-b"]},
		hubUIDs: map[string]types.UID{}, spokeUIDs: map[string]types.UID{},
	}
	h.r = &Reconciler{
		hub: hub, hubDynamic: hubDyn, log: logging.NewNopLogger(), rec: events, audit: rec,
		newSpoke: func(_ context.Context, _ client.Client, _, target string) (dynamic.Interface, error) {
			h.spokeCalls++
			if spokeUnreachable {
				return nil, errors.New("dial tcp: i/o timeout")
			}
			return spokeByTarget[target], nil
		},
		newDiscovery: func(context.Context, client.Client, string, string) (discovery.DiscoveryInterface, error) {
			h.spokeCalls++
			return nil, errors.New("discovery must not be reached")
		},
	}
	for _, n := range []string{"comp-1", "comp-2"} {
		u, ok := uidOf(t, hubDyn.Resource(testGVR).Namespace(sharedNS), n)
		if !ok {
			t.Fatalf("setup: hub %s missing", n)
		}
		h.hubUIDs[n] = u
		u, ok = uidOf(t, h.spokes[n].Resource(testGVR).Namespace(sharedNS), n)
		if !ok {
			t.Fatalf("setup: spoke mirror %s missing", n)
		}
		h.spokeUIDs[n] = u
	}
	return h
}

// finalizerHeld reports whether the definition still carries the mirror's finalizer (false once gone).
func (h *orphanHarness) finalizerHeld(t *testing.T) bool {
	t.Helper()
	got := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	err := h.hub.Get(context.Background(), types.NamespacedName{Name: "orph", Namespace: sharedNS}, got)
	if err != nil {
		// The fake client removes an object whose last finalizer is released.
		return false
	}
	for _, f := range got.Finalizers {
		if f == cdFinalizer {
			return true
		}
	}
	return false
}

func (h *orphanHarness) reconcile(t *testing.T) {
	t.Helper()
	if _, err := h.r.Reconcile(context.Background(), reconcileReq("orph", sharedNS)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

// survived asserts every hub composition and every spoke mirror is still there under the same UID.
func (h *orphanHarness) assertAllSurvive(t *testing.T) {
	t.Helper()
	for n, want := range h.hubUIDs {
		got, ok := uidOf(t, h.hubDyn.Resource(testGVR).Namespace(sharedNS), n)
		if !ok || got != want {
			t.Errorf("hub composition %s must survive unchanged: present=%v uid=%q want %q", n, ok, got, want)
		}
	}
	for n, want := range h.spokeUIDs {
		got, ok := uidOf(t, h.spokes[n].Resource(testGVR).Namespace(sharedNS), n)
		if !ok || got != want {
			t.Errorf("spoke mirror %s must survive unchanged: present=%v uid=%q want %q", n, ok, got, want)
		}
	}
}

func (h *orphanHarness) assertAllDeleted(t *testing.T) {
	t.Helper()
	for n := range h.hubUIDs {
		if _, ok := uidOf(t, h.hubDyn.Resource(testGVR).Namespace(sharedNS), n); ok {
			t.Errorf("hub composition %s should have been deleted by the delete teardown", n)
		}
		if _, ok := uidOf(t, h.spokes[n].Resource(testGVR).Namespace(sharedNS), n); ok {
			t.Errorf("spoke mirror %s should have been garbage-collected by the delete teardown", n)
		}
	}
}

func (h *orphanHarness) assertOrphanRecorded(t *testing.T) {
	t.Helper()
	select {
	case ev := <-h.events.Events:
		for _, want := range []string{"Normal", reasonTeardownOrphaned, "kept 2 hub composition(s)", "2 spoke target(s)"} {
			if !strings.Contains(ev, want) {
				t.Errorf("event %q lacks %q", ev, want)
			}
		}
	default:
		t.Errorf("no Event recorded for the orphaned release")
	}
	recs := h.sink.Records()
	if len(recs) != 1 {
		t.Fatalf("%d audit records, want 1", len(recs))
	}
	got := map[string]string{}
	for _, kv := range audittest.Attributes(recs[0]) {
		got[string(kv.Key)] = kv.Value.Emit()
	}
	for k, v := range map[string]string{
		"krateo.action":                auditrec.ActionRemoteOrphan,
		"krateo.audit.verb":            "update",
		"krateo.audit.outcome":         audit.OutcomeSuccess,
		"krateo.audit.object_ref.kind": "CompositionDefinition",
		"krateo.audit.object_ref.name": "orph",
		"krateo.audit.object_ref.uid":  "uid-orph-cd",
	} {
		if got[k] != v {
			t.Errorf("audit attribute %s = %q, want %q", k, got[k], v)
		}
	}
	audittest.AssertConformant(t, audit.WriterController, recs[0])
}

// 1. orphan: released, nothing deleted anywhere, no spoke contacted, recorded.
func TestReconcileDelete_Orphan_ReleasesAndDeletesNothing_803(t *testing.T) {
	t.Attr("okf-feature", "remote-orphan-delete")
	h := newOrphanHarness(t, map[string]string{managementpolicy.DeletionAnnotationKey: "orphan"}, false)
	h.reconcile(t)
	if h.finalizerHeld(t) {
		t.Error("the mirror's finalizer must be released for an orphaned definition")
	}
	h.assertAllSurvive(t)
	if h.spokeCalls != 0 {
		t.Errorf("%d spoke resolutions/discovery calls: an orphaned release never contacts a spoke", h.spokeCalls)
	}
	h.assertOrphanRecorded(t)
}

// 2. a deletion-policy value that is neither delete nor orphan keeps, exactly as the runtime does.
func TestReconcileDelete_InvalidPolicyKeeps_803(t *testing.T) {
	for _, v := range []string{"orphaned", "Orphan", "keep", "garbage"} {
		t.Run(v, func(t *testing.T) {
			h := newOrphanHarness(t, map[string]string{managementpolicy.DeletionAnnotationKey: v}, false)
			if d := meta.ManagementDecision(h.cd()); d.May(managementpolicy.Delete) || d.DeletionInvalid == "" {
				t.Fatalf("premise: %q must not allow delete and must be flagged invalid: %+v", v, d)
			}
			h.reconcile(t)
			if h.finalizerHeld(t) {
				t.Error("finalizer must be released")
			}
			h.assertAllSurvive(t)
			if h.spokeCalls != 0 {
				t.Errorf("%d spoke calls", h.spokeCalls)
			}
			h.assertOrphanRecorded(t)
		})
	}
}

func (h *orphanHarness) cd() *compositiondefinitionsv1alpha1.CompositionDefinition {
	got := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := h.hub.Get(context.Background(), types.NamespacedName{Name: "orph", Namespace: sharedNS}, got); err != nil {
		panic(err)
	}
	return got
}

// 3. the control: delete, an empty value and no annotation run today's teardown. The same instrument
// sees deletion, so the survivals above are not an artefact of it.
func TestReconcileDelete_DeleteOrUnsetPolicyStillTearsDown_803(t *testing.T) {
	for name, ann := range map[string]map[string]string{
		"delete":       {managementpolicy.DeletionAnnotationKey: "delete"},
		"empty":        {managementpolicy.DeletionAnnotationKey: ""},
		"unannotated":  nil,
		"whitespace":   {managementpolicy.DeletionAnnotationKey: " delete "},
		"other-policy": {"unrelated": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newOrphanHarness(t, ann, false)
			if !meta.ManagementDecision(h.cd()).May(managementpolicy.Delete) {
				t.Fatal("premise: this annotation set must allow delete")
			}
			h.reconcile(t)
			if h.finalizerHeld(t) {
				t.Error("finalizer must be released after the teardown")
			}
			h.assertAllDeleted(t)
			if h.spokeCalls == 0 {
				t.Error("the delete teardown reaches its spokes; the instrument saw no spoke call")
			}
			deletes := 0
			for _, rec := range h.sink.Records() {
				for _, kv := range audittest.Attributes(rec) {
					switch {
					case string(kv.Key) == "krateo.action" && kv.Value.Emit() == auditrec.ActionRemoteOrphan:
						t.Error("an orphan audit record on a real delete")
					case string(kv.Key) == "krateo.audit.verb" && kv.Value.Emit() == "delete":
						deletes++
					}
				}
			}
			if deletes == 0 {
				t.Error("the delete teardown recorded no delete: the audit instrument saw no deletion")
			}
			select {
			case ev := <-h.events.Events:
				t.Errorf("unexpected Event %q on a delete teardown", ev)
			default:
			}
		})
	}
}

// 4. orphan with every spoke unreachable: released at once, not held, and not even tried.
func TestReconcileDelete_OrphanWithUnreachableSpokeIsReleasedAtOnce_803(t *testing.T) {
	t.Attr("okf-feature", "remote-orphan-delete")
	h := newOrphanHarness(t, map[string]string{managementpolicy.DeletionAnnotationKey: "orphan"}, true)
	h.reconcile(t)
	if h.finalizerHeld(t) {
		t.Error("an unreachable spoke must not hold an orphaned definition")
	}
	h.assertAllSurvive(t)
	if h.spokeCalls != 0 {
		t.Errorf("%d spoke calls: the orphan decision comes before any spoke resolution", h.spokeCalls)
	}
	// The control: the same unreachable spoke holds a definition that is being deleted for real.
	d := newOrphanHarness(t, nil, true)
	if _, err := d.r.Reconcile(context.Background(), reconcileReq("orph", sharedNS)); err == nil {
		t.Error("control: an unreachable spoke must hold a real delete teardown")
	}
	if !d.finalizerHeld(t) {
		t.Error("control: the finalizer must be held while the spoke is unreachable")
	}
}

// The management policy alone can forbid delete too (the runtime's decision covers both annotations).
func TestReconcileDelete_ManagementPolicyWithoutDeleteKeeps_803(t *testing.T) {
	h := newOrphanHarness(t, map[string]string{managementpolicy.AnnotationKey: "observe,create,update"}, false)
	if meta.ManagementDecision(h.cd()).May(managementpolicy.Delete) {
		t.Fatal("premise: a management policy without delete must forbid delete")
	}
	h.reconcile(t)
	if h.finalizerHeld(t) {
		t.Error("finalizer must be released")
	}
	h.assertAllSurvive(t)
}
