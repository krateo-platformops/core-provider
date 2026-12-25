package compositionmirror

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/audit/audittest"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// core-provider#1077: core.krateo.io/abandon-remote-seed released core-provider's own finalizer and not
// the mirror's, so a remote definition whose target was gone for good stayed in deletion.

var namespacesGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

var errDown = errors.New("dial tcp: i/o timeout")

// abandonHarness is the orphan harness (comp-1 on spoke-a, comp-2 on spoke-b) with spokes that answer
// the identifying read, except those named in down.
func abandonHarness(t *testing.T, annotations map[string]string, down ...string) *orphanHarness {
	t.Helper()
	h := newOrphanHarness(t, annotations, false)
	build := h.r.newSpoke
	for _, mirror := range []string{"comp-1", "comp-2"} {
		ns := &unstructured.Unstructured{}
		ns.SetAPIVersion("v1")
		ns.SetKind("Namespace")
		ns.SetName("kube-system")
		ns.SetUID("uid-cluster")
		if _, err := h.spokes[mirror].Resource(namespacesGVR).Create(context.Background(), ns, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	h.r.newSpoke = func(ctx context.Context, c client.Client, ns, target string) (dynamic.Interface, error) {
		for _, d := range down {
			if d == target {
				return unreachableSpoke(), nil
			}
		}
		return build(ctx, c, ns, target)
	}
	return h
}

// unreachableSpoke is a client that is built without an error and fails every request, as a real one for
// a cluster that is gone does.
func unreachableSpoke() dynamic.Interface {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{testGVR: "PortalList"})
	dyn.PrependReactor("*", "*", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errDown })
	return dyn
}

func (h *orphanHarness) tryReconcile() error {
	_, err := h.r.Reconcile(context.Background(), reconcileReq("orph", sharedNS))
	return err
}

func (h *orphanHarness) assertHub(t *testing.T, name string, want bool) {
	t.Helper()
	if _, ok := uidOf(t, h.hubDyn.Resource(testGVR).Namespace(sharedNS), name); ok != want {
		t.Errorf("hub composition %s present=%v, want %v", name, ok, want)
	}
}

func (h *orphanHarness) assertMirror(t *testing.T, name string, want bool) {
	t.Helper()
	if _, ok := uidOf(t, h.spokes[name].Resource(testGVR).Namespace(sharedNS), name); ok != want {
		t.Errorf("mirror %s present=%v, want %v", name, ok, want)
	}
}

func (h *orphanHarness) abandonEvents() []string {
	var out []string
	for {
		select {
		case ev := <-h.events.Events:
			if strings.Contains(ev, reasonMirrorsAbandoned) {
				out = append(out, ev)
			}
		default:
			return out
		}
	}
}

func abandonedFor(reason string) map[string]string {
	return map[string]string{cdreason.AbandonRemoteSeedAnnotation: reason}
}

// Every target is gone and a reason is recorded: the definition is released, its hub compositions are
// deleted, and those of another definition of the same Kind stay.
func TestReconcileDelete_AbandonReleasesWhenTheTargetsAreGone_1077(t *testing.T) {
	t.Attr("okf-feature", "remote-orphan-delete")
	h := abandonHarness(t, abandonedFor("cluster decommissioned"), "spoke-a", "spoke-b")
	if err := h.hub.Create(context.Background(), definition("sibling", "spoke-a")); err != nil {
		t.Fatal(err)
	}
	other := withUID(ownedBy(portal("comp-sibling", nil, false), "sibling", "v1-0-0"))
	if _, err := h.hubDyn.Resource(testGVR).Namespace(sharedNS).Create(context.Background(), other, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := h.tryReconcile(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if h.finalizerHeld(t) {
		t.Error("the mirror's finalizer must be released")
	}
	h.assertHub(t, "comp-1", false)
	h.assertHub(t, "comp-2", false)
	h.assertHub(t, "comp-sibling", true)
	h.assertMirror(t, "comp-1", true)
	h.assertMirror(t, "comp-2", true)

	evs := h.abandonEvents()
	if len(evs) != 2 {
		t.Fatalf("%d abandon events, want one per target: %q", len(evs), evs)
	}
	for i, target := range []string{"spoke-a", "spoke-b"} {
		for _, want := range []string{"Warning", target, "cluster decommissioned", errDown.Error()} {
			if !strings.Contains(evs[i], want) {
				t.Errorf("event %q lacks %q", evs[i], want)
			}
		}
	}
	abandons := 0
	for _, rec := range h.sink.Records() {
		for _, kv := range audittest.Attributes(rec) {
			if string(kv.Key) == "krateo.action" && kv.Value.Emit() == auditrec.ActionRemoteSeedAbandon {
				abandons++
			}
		}
	}
	if abandons != 1 {
		t.Errorf("%d abandon audit records, want 1", abandons)
	}
}

// Without a reason nothing changes: the finalizer is held and nothing is deleted.
func TestReconcileDelete_NoReasonHoldsWhenTheTargetsAreGone_1077(t *testing.T) {
	for name, ann := range map[string]map[string]string{"unannotated": nil, "empty": abandonedFor(""), "blank": abandonedFor("  ")} {
		t.Run(name, func(t *testing.T) {
			h := abandonHarness(t, ann, "spoke-a", "spoke-b")
			if err := h.tryReconcile(); err == nil {
				t.Error("an unreachable target without a recorded reason must fail the pass")
			}
			if !h.finalizerHeld(t) {
				t.Error("the finalizer must be held")
			}
			h.assertAllSurvive(t)
			if evs := h.abandonEvents(); len(evs) != 0 {
				t.Errorf("unexpected events %q", evs)
			}
		})
	}
}

// The annotation skips only what cannot be reached: the target that answers is cleaned.
func TestReconcileDelete_AbandonCleansTheTargetThatAnswers_1077(t *testing.T) {
	h := abandonHarness(t, abandonedFor("cluster decommissioned"), "spoke-a")
	if err := h.tryReconcile(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if h.finalizerHeld(t) {
		t.Error("the mirror's finalizer must be released")
	}
	h.assertMirror(t, "comp-1", true)
	h.assertMirror(t, "comp-2", false)
	if evs := h.abandonEvents(); len(evs) != 1 || !strings.Contains(evs[0], "spoke-a") {
		t.Errorf("events %q, want one naming spoke-a", evs)
	}
}

// With every target reachable the annotation has no effect: the ordinary teardown.
func TestReconcileDelete_AbandonHasNoEffectOnReachableTargets_1077(t *testing.T) {
	h := abandonHarness(t, abandonedFor("cluster decommissioned"))
	if err := h.tryReconcile(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if h.finalizerHeld(t) {
		t.Error("the mirror's finalizer must be released")
	}
	h.assertAllDeleted(t)
	if evs := h.abandonEvents(); len(evs) != 0 {
		t.Errorf("unexpected events %q", evs)
	}
}

// A target that answers the identifying read and then refuses the clean-up is not gone: it holds the
// finalizer, with the annotation too.
func TestReconcileDelete_AbandonHoldsOnAFailedCleanUp_1077(t *testing.T) {
	h := abandonHarness(t, abandonedFor("cluster decommissioned"))
	h.spokes["comp-1"].(*dynamicfake.FakeDynamicClient).PrependReactor("list", "portals",
		func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("portals is forbidden")
		})
	if err := h.tryReconcile(); err == nil {
		t.Error("a failed clean-up on a target that can be reached must fail the pass")
	}
	if !h.finalizerHeld(t) {
		t.Error("the finalizer must be held")
	}
	h.assertHub(t, "comp-1", true)
	h.assertHub(t, "comp-2", true)
}

// Each target gets its own time: one that hangs until its limit does not take the time of the next. And a
// pass that is cut short says nothing about any target.
func TestUnreachableTargets_TimeIsPerTarget_1077(t *testing.T) {
	healthy := abandonHarness(t, nil).spokes["comp-2"]
	var left time.Duration
	resolve := func(ctx context.Context, target string) (dynamic.Interface, error) {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Fatal("an identifying read without a limit")
		}
		if target == "gone" {
			return nil, context.DeadlineExceeded
		}
		left = time.Until(dl)
		return healthy, nil
	}
	got, err := unreachableTargets(context.Background(), resolve, []string{"gone", "healthy"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["gone"] == nil {
		t.Errorf("unreachable = %v, want only the one that is gone", got)
	}
	if left < identifyTimeout-time.Second {
		t.Errorf("the second target had %s left, want its own %s", left, identifyTimeout)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := unreachableTargets(ctx, resolve, []string{"gone", "healthy"}); err == nil {
		t.Errorf("a cancelled pass returned %v without an error", got)
	}
}
