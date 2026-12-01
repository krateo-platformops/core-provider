package compositionmirror

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	discoveryfake "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// status.placement (docs/design/placement-status.md). Fakes as in compositionmirror_test.go.

var placementT0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// fakeClock is a placementWriter whose clock the test moves.
func fakeClock(t0 time.Time) (*placementWriter, *time.Time) {
	now := t0
	w := newPlacementWriter(logging.NewNopLogger())
	w.now = func() time.Time { return now }
	return w, &now
}

// servedBy returns a servedChecker backed by a fake discovery that serves exactly the given resources.
func servedBy(resources ...string) servedChecker {
	return func(_ context.Context, _ string, gvr schema.GroupVersionResource) (bool, error) {
		disc := &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{}}
		if len(resources) > 0 {
			list := &metav1.APIResourceList{GroupVersion: gvr.GroupVersion().String()}
			for _, r := range resources {
				list.APIResources = append(list.APIResources, metav1.APIResource{Name: r})
			}
			disc.Resources = []*metav1.APIResourceList{list}
		}
		return spokeServes(disc, gvr)
	}
}

var _ discovery.DiscoveryInterface = &discoveryfake.FakeDiscovery{}

func hubWithGeneration(name string, gen int64, status map[string]interface{}) *unstructured.Unstructured {
	u := portal(name, map[string]interface{}{"replicas": int64(1)}, false)
	u.SetGeneration(gen)
	if status != nil {
		_ = unstructured.SetNestedMap(u.Object, status, "status")
	}
	return u
}

func hubPlacement(t *testing.T, hub *dynamicfake.FakeDynamicClient, name string) map[string]interface{} {
	t.Helper()
	o, err := hub.Resource(testGVR).Namespace(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("hub get %s: %v", name, err)
	}
	p, _, _ := unstructured.NestedMap(o.Object, "status", "placement")
	return p
}

func pstr(p map[string]interface{}, k string) string { s, _ := p[k].(string); return s }

type hubWriteCounts struct{ patches, statusUpdates int }

func countHubWrites(hub *dynamicfake.FakeDynamicClient) *hubWriteCounts {
	c := &hubWriteCounts{}
	hub.PrependReactor("*", "portals", func(a clienttesting.Action) (bool, runtime.Object, error) {
		switch a.GetVerb() {
		case "patch":
			c.patches++
		case "update":
			if a.GetSubresource() == "status" {
				c.statusUpdates++
			}
		}
		return false, nil, nil
	})
	return c
}

func pass(t *testing.T, hub *dynamicfake.FakeDynamicClient, resolve spokeResolver, w *placementWriter, served servedChecker) error {
	t.Helper()
	return reflectInstances(context.Background(), reflectParams{
		hub: hub, resolveSpoke: resolve, defaultTarget: "spoke", gvr: testGVR,
		apiVersion: testAPIVersion, kind: testKind, namespace: testNamespace,
		log: logging.NewNopLogger(), placement: w, served: served,
	})
}

func TestPlacement_PlacedWritesEveryField(t *testing.T) {
	hub := newFakeDyn(hubWithGeneration("portal-a", 3, nil))
	spoke := newFakeDyn(withStatus(portal("portal-a", map[string]interface{}{"replicas": int64(1)}, true), map[string]interface{}{"ready": true}))
	w, _ := fakeClock(placementT0)

	if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err != nil {
		t.Fatalf("pass: %v", err)
	}
	p := hubPlacement(t, hub, "portal-a")
	if p == nil {
		t.Fatal("no status.placement written")
	}
	if pstr(p, "mode") != "Remote" || pstr(p, "target") != "spoke" || pstr(p, "state") != "Placed" {
		t.Errorf("placement = %v, want mode Remote, target spoke, state Placed", p)
	}
	if pstr(p, "lastMirroredAt") != placementT0.Format(time.RFC3339) {
		t.Errorf("lastMirroredAt = %q, want %s", pstr(p, "lastMirroredAt"), placementT0.Format(time.RFC3339))
	}
	if g, _ := p["observedGeneration"].(int64); g != 3 {
		t.Errorf("observedGeneration = %v (%T), want 3", p["observedGeneration"], p["observedGeneration"])
	}
	if _, has := p["message"]; has {
		t.Errorf("Placed must carry no message, got %q", pstr(p, "message"))
	}
	// The spoke status was copied up alongside, not replaced by the placement.
	o, _ := hub.Resource(testGVR).Namespace(testNamespace).Get(context.Background(), "portal-a", metav1.GetOptions{})
	if ready, _, _ := unstructured.NestedBool(o.Object, "status", "ready"); !ready {
		t.Errorf("spoke status was not copied up: %v", o.Object["status"])
	}
}

func TestPlacement_TargetNotFound(t *testing.T) {
	hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
	w, _ := fakeClock(placementT0)
	resolve := func(context.Context, string) (dynamic.Interface, error) {
		return nil, fmt.Errorf("reading KubernetesTarget %s/%s: %w", testNamespace, "spoke", apierrors.NewNotFound(schema.GroupResource{Group: "core.krateo.io", Resource: "kubernetestargets"}, "spoke"))
	}
	if err := pass(t, hub, resolve, w, servedBy("portals")); err == nil {
		t.Fatal("the pass must still return the error so backoff applies")
	}
	p := hubPlacement(t, hub, "portal-a")
	if pstr(p, "state") != "TargetNotFound" || !strings.Contains(pstr(p, "message"), "kubernetestargets") {
		t.Errorf("placement = %v, want TargetNotFound naming the target", p)
	}
	if _, has := p["lastMirroredAt"]; has {
		t.Errorf("never mirrored: lastMirroredAt must be absent, got %v", p["lastMirroredAt"])
	}
}

func TestPlacement_TargetUnreachable(t *testing.T) {
	hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
	w, _ := fakeClock(placementT0)
	resolve := func(context.Context, string) (dynamic.Interface, error) {
		return nil, errors.New("building rest config: no server")
	}
	_ = pass(t, hub, resolve, w, servedBy("portals"))
	p := hubPlacement(t, hub, "portal-a")
	if pstr(p, "state") != "TargetUnreachable" || !strings.Contains(pstr(p, "message"), "no server") {
		t.Errorf("placement = %v, want TargetUnreachable with the error", p)
	}
}

func TestPlacement_SpokeOperationClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"forbidden is refused, not unreachable", apierrors.NewForbidden(schema.GroupResource{Resource: "portals"}, "portal-a", errors.New("no")), "MirrorFailing"},
		{"invalid is refused", apierrors.NewBadRequest("spec rejected"), "MirrorFailing"},
		{"503 does not answer", apierrors.NewServiceUnavailable("overloaded"), "TargetUnreachable"},
		{"timeout", fmt.Errorf("x: %w", context.DeadlineExceeded), "TargetUnreachable"},
		{"network", &url.Error{Op: "Get", URL: "https://spoke", Err: errors.New("connection refused")}, "TargetUnreachable"},
		{"plain error", errors.New("boom"), "MirrorFailing"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, msg := classify(context.Background(), c.err, "spoke", testGVR, servedBy("portals"))
			if string(got) != c.want {
				t.Errorf("state = %s (%q), want %s", got, msg, c.want)
			}
			if msg == "" {
				t.Error("a non-Placed state must carry a message")
			}
		})
	}
}

// createNotFound makes the spoke answer 404 to every create, as it does for a Kind it does not serve
// AND (here, deliberately) for nothing else: the Get is a 404 too, so mirrorDown reaches the create.
func createNotFound(spoke *dynamicfake.FakeDynamicClient) {
	spoke.PrependReactor("create", "portals", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: testGVR.Group, Resource: "portals"}, "")
	})
}

// The pair the design asks for: both are a 404 on the spoke, and they must classify differently. A
// missing OBJECT is the normal create path (Placed); a missing KIND is TargetNotSeeded; a 404 on a
// create when the Kind IS served is neither, it is MirrorFailing.
func TestPlacement_MissingKindIsNotMissingObject(t *testing.T) {
	t.Run("missing object: created, Placed", func(t *testing.T) {
		hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
		spoke := newFakeDyn() // no portal-a: Get is a 404, Create succeeds
		w, _ := fakeClock(placementT0)
		if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err != nil {
			t.Fatal(err)
		}
		if got := pstr(hubPlacement(t, hub, "portal-a"), "state"); got != "Placed" {
			t.Errorf("state = %q, want Placed", got)
		}
	})
	t.Run("missing kind: TargetNotSeeded", func(t *testing.T) {
		hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
		spoke := newFakeDyn()
		createNotFound(spoke)
		w, _ := fakeClock(placementT0)
		if err := pass(t, hub, staticResolver(spoke), w, servedBy( /* serves nothing */ )); err == nil {
			t.Fatal("the pass must return the error")
		}
		p := hubPlacement(t, hub, "portal-a")
		if pstr(p, "state") != "TargetNotSeeded" || !strings.Contains(pstr(p, "message"), "portals") {
			t.Errorf("placement = %v, want TargetNotSeeded naming the resource", p)
		}
	})
	t.Run("kind served but the create 404s anyway: MirrorFailing", func(t *testing.T) {
		hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
		spoke := newFakeDyn()
		createNotFound(spoke)
		w, _ := fakeClock(placementT0)
		_ = pass(t, hub, staticResolver(spoke), w, servedBy("portals"))
		if got := pstr(hubPlacement(t, hub, "portal-a"), "state"); got != "MirrorFailing" {
			t.Errorf("state = %q, want MirrorFailing", got)
		}
	})
	t.Run("kind not served but discovery unreachable: TargetUnreachable", func(t *testing.T) {
		hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
		spoke := newFakeDyn()
		createNotFound(spoke)
		w, _ := fakeClock(placementT0)
		down := func(context.Context, string, schema.GroupVersionResource) (bool, error) {
			return false, &url.Error{Op: "Get", URL: "https://spoke/apis", Err: errors.New("i/o timeout")}
		}
		_ = pass(t, hub, staticResolver(spoke), w, down)
		if got := pstr(hubPlacement(t, hub, "portal-a"), "state"); got != "TargetUnreachable" {
			t.Errorf("state = %q, want TargetUnreachable", got)
		}
	})
}

// A status readback failure used to be a Debug line. It is MirrorFailing now, with the error in the
// message, and it still does not fail the pass.
func TestPlacement_StatusReadbackFailureIsMirrorFailing(t *testing.T) {
	hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
	spoke := newFakeDyn(withStatus(portal("portal-a", map[string]interface{}{"replicas": int64(1)}, true), map[string]interface{}{"ready": true}))
	gets := 0
	spoke.PrependReactor("get", "portals", func(clienttesting.Action) (bool, runtime.Object, error) {
		gets++
		if gets == 2 { // mirrorDown's Get is the first; mirrorStatusUp's is the second
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "portals"}, "portal-a", errors.New("no get"))
		}
		return false, nil, nil
	})
	w, _ := fakeClock(placementT0)
	if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err != nil {
		t.Fatalf("a readback failure must not fail the pass: %v", err)
	}
	p := hubPlacement(t, hub, "portal-a")
	if pstr(p, "state") != "MirrorFailing" || !strings.Contains(pstr(p, "message"), "reading back the spoke status") || !strings.Contains(pstr(p, "message"), "no get") {
		t.Errorf("placement = %v, want MirrorFailing naming the readback error", p)
	}
}

// One failing instance among healthy ones: each gets its own placement.
func TestPlacement_PerInstance(t *testing.T) {
	hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil), hubWithGeneration("portal-bad", 1, nil), hubWithGeneration("portal-c", 1, nil))
	spoke := newFakeDyn()
	rejectWrites(spoke, "portal-bad")
	w, _ := fakeClock(placementT0)
	if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err == nil {
		t.Fatal("the pass must return the error")
	}
	for name, want := range map[string]string{"portal-a": "Placed", "portal-bad": "MirrorFailing", "portal-c": "Placed"} {
		if got := pstr(hubPlacement(t, hub, name), "state"); got != want {
			t.Errorf("%s state = %q, want %s", name, got, want)
		}
	}
}

func TestPlacement_MessageIsCappedAndLastMirroredAtSurvivesAFailure(t *testing.T) {
	hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
	spoke := newFakeDyn()
	w, now := fakeClock(placementT0)
	if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err != nil {
		t.Fatal(err)
	}
	*now = placementT0.Add(time.Minute)
	long := func(context.Context, string) (dynamic.Interface, error) {
		return nil, errors.New(strings.Repeat("x", 2000))
	}
	_ = pass(t, hub, long, w, servedBy("portals"))
	p := hubPlacement(t, hub, "portal-a")
	if pstr(p, "state") != "TargetUnreachable" {
		t.Fatalf("state = %v", p)
	}
	if n := len(pstr(p, "message")); n != 512 {
		t.Errorf("message length = %d, want 512", n)
	}
	if pstr(p, "lastMirroredAt") != placementT0.Format(time.RFC3339) {
		t.Errorf("lastMirroredAt = %q, want the last success %s kept across the failure", pstr(p, "lastMirroredAt"), placementT0.Format(time.RFC3339))
	}
	// Recovery clears the message and moves lastMirroredAt.
	*now = placementT0.Add(2 * time.Minute)
	if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err != nil {
		t.Fatal(err)
	}
	p = hubPlacement(t, hub, "portal-a")
	if pstr(p, "state") != "Placed" || p["message"] != nil || pstr(p, "lastMirroredAt") != now.Format(time.RFC3339) {
		t.Errorf("after recovery placement = %v, want Placed, no message, lastMirroredAt now", p)
	}
}

// mirrorStatusUp copies the spoke status up and keeps the hub's placement; a spoke that carries a
// placement of its own cannot overwrite it.
func TestMirrorStatusUp_PreservesPlacement(t *testing.T) {
	hubPlace := map[string]interface{}{"mode": "Remote", "target": "spoke", "state": "Placed"}
	hub := newFakeDyn(hubWithGeneration("portal-a", 1, map[string]interface{}{"old": true, "placement": hubPlace}))
	spokeStatus := map[string]interface{}{"ready": true, "placement": map[string]interface{}{"state": "Pending", "mode": "Local"}}
	spoke := newFakeDyn(withStatus(portal("portal-a", nil, true), spokeStatus))

	if err := mirrorStatusUp(context.Background(), hub.Resource(testGVR).Namespace(testNamespace), spoke.Resource(testGVR).Namespace(testNamespace), "portal-a"); err != nil {
		t.Fatal(err)
	}
	o, _ := hub.Resource(testGVR).Namespace(testNamespace).Get(context.Background(), "portal-a", metav1.GetOptions{})
	st, _, _ := unstructured.NestedMap(o.Object, "status")
	if ready, _ := st["ready"].(bool); !ready {
		t.Errorf("the spoke key was not copied up: %v", st)
	}
	if _, stale := st["old"]; stale {
		t.Errorf("the hub's own old key must be replaced by the spoke's status: %v", st)
	}
	p, _ := st["placement"].(map[string]interface{})
	if pstr(p, "state") != "Placed" || pstr(p, "mode") != "Remote" || pstr(p, "target") != "spoke" {
		t.Errorf("hub placement = %v, want it preserved and not overwritten by the spoke's", p)
	}
}

// Two consecutive passes over an unchanged spoke status: the first writes the status and the
// placement, the second writes NOTHING. If the equality guard compared placement, the hub status would
// differ from the spoke's forever and every pass would issue an UpdateStatus.
func TestPlacement_SecondPassIssuesZeroWrites(t *testing.T) {
	hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
	spoke := newFakeDyn(withStatus(portal("portal-a", map[string]interface{}{"replicas": int64(1)}, true), map[string]interface{}{"ready": true}))
	w, _ := fakeClock(placementT0)
	c := countHubWrites(hub)

	if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err != nil {
		t.Fatal(err)
	}
	if c.statusUpdates != 1 || c.patches != 1 {
		t.Fatalf("first pass: %d status updates, %d patches; want 1 and 1 (the denominator for the next assertion)", c.statusUpdates, c.patches)
	}
	*c = hubWriteCounts{}
	if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err != nil {
		t.Fatal(err)
	}
	if c.statusUpdates != 0 || c.patches != 0 {
		t.Errorf("second pass over an unchanged spoke: %d status updates, %d patches; want 0 and 0", c.statusUpdates, c.patches)
	}
}

func TestPlacement_Heartbeat(t *testing.T) {
	hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
	spoke := newFakeDyn(withStatus(portal("portal-a", map[string]interface{}{"replicas": int64(1)}, true), map[string]interface{}{"ready": true}))
	w, now := fakeClock(placementT0)
	c := countHubWrites(hub)
	run := func() {
		t.Helper()
		if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err != nil {
			t.Fatal(err)
		}
	}

	run()
	if c.patches != 1 {
		t.Fatalf("first pass patches = %d, want 1", c.patches)
	}
	*now = placementT0.Add(placementHeartbeat - time.Second)
	run()
	if c.patches != 1 {
		t.Errorf("4m59s later with nothing changed: patches = %d, want still 1", c.patches)
	}
	*now = placementT0.Add(placementHeartbeat)
	run()
	if c.patches != 2 {
		t.Fatalf("at 5m: patches = %d, want 2", c.patches)
	}
	if got := pstr(hubPlacement(t, hub, "portal-a"), "lastMirroredAt"); got != now.Format(time.RFC3339) {
		t.Errorf("lastMirroredAt = %q, want it moved to %s", got, now.Format(time.RFC3339))
	}
}

// A spec edit moves metadata.generation: that is a change, so it writes at once, inside the heartbeat.
func TestPlacement_GenerationChangeWritesInsideTheHeartbeat(t *testing.T) {
	hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
	spoke := newFakeDyn()
	w, _ := fakeClock(placementT0)
	c := countHubWrites(hub)
	if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err != nil {
		t.Fatal(err)
	}
	o, _ := hub.Resource(testGVR).Namespace(testNamespace).Get(context.Background(), "portal-a", metav1.GetOptions{})
	o.SetGeneration(2)
	if _, err := hub.Resource(testGVR).Namespace(testNamespace).Update(context.Background(), o, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	before := c.patches
	if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err != nil {
		t.Fatal(err)
	}
	if c.patches != before+1 {
		t.Errorf("generation 1 -> 2: patches %d -> %d, want one more", before, c.patches)
	}
	if g, _ := hubPlacement(t, hub, "portal-a")["observedGeneration"].(int64); g != 2 {
		t.Errorf("observedGeneration = %d, want 2", g)
	}
}

// An old CRD prunes status.placement. The response lacks it; the writer must not retry every resync,
// and must try again after a heartbeat (by then the definition's reconcile has refreshed the schema).
func TestPlacement_PrunedByAnOldCRDIsNotRetriedEveryPass(t *testing.T) {
	hub := newFakeDyn(hubWithGeneration("portal-a", 1, nil))
	spoke := newFakeDyn()
	w, now := fakeClock(placementT0)
	patches := 0
	hub.PrependReactor("patch", "portals", func(a clienttesting.Action) (bool, runtime.Object, error) {
		patches++
		// What the apiserver does with a field the CRD does not declare: succeeds, stores nothing.
		return true, hubWithGeneration("portal-a", 1, nil), nil
	})
	run := func() {
		t.Helper()
		if err := pass(t, hub, staticResolver(spoke), w, servedBy("portals")); err != nil {
			t.Fatal(err)
		}
	}
	run()
	run()
	run()
	if patches != 1 {
		t.Errorf("3 passes against a pruning CRD: patches = %d, want 1", patches)
	}
	*now = placementT0.Add(placementHeartbeat)
	run()
	if patches != 2 {
		t.Errorf("after a heartbeat: patches = %d, want 2 (retry once the schema may have landed)", patches)
	}
}

func TestSpokeServes(t *testing.T) {
	served, err := func() (bool, error) {
		return servedBy("portals")(context.Background(), "t", testGVR)
	}()
	if err != nil || !served {
		t.Errorf("served resource: %v, %v; want true", served, err)
	}
	// Same group-version, other resource: the group is served, this Kind is not.
	if ok, err := servedBy("other")(context.Background(), "t", testGVR); err != nil || ok {
		t.Errorf("group served without the resource: %v, %v; want false, nil", ok, err)
	}
	// No such group-version at all.
	if ok, err := servedBy()(context.Background(), "t", testGVR); err != nil || ok {
		t.Errorf("group-version absent: %v, %v; want false, nil", ok, err)
	}
}

// A spoke that carries a placement must not plant one on a hub that has none (the hub's placement is
// core-provider's alone), and must not make the copy look different on every pass.
func TestMirrorStatusUp_SpokePlacementIsNeverCopiedUp(t *testing.T) {
	hub := newFakeDyn(hubWithGeneration("portal-a", 1, map[string]interface{}{"ready": true}))
	spoke := newFakeDyn(withStatus(portal("portal-a", nil, true), map[string]interface{}{"ready": true, "placement": map[string]interface{}{"state": "Placed", "mode": "Local"}}))
	c := countHubWrites(hub)
	hubRes, spokeRes := hub.Resource(testGVR).Namespace(testNamespace), spoke.Resource(testGVR).Namespace(testNamespace)

	if err := mirrorStatusUp(context.Background(), hubRes, spokeRes, "portal-a"); err != nil {
		t.Fatal(err)
	}
	if p := hubPlacement(t, hub, "portal-a"); p != nil {
		t.Errorf("hub gained the spoke's placement: %v", p)
	}
	if c.statusUpdates != 0 {
		t.Errorf("status updates = %d, want 0: the only difference is the spoke's placement, which is not copied", c.statusUpdates)
	}
}
