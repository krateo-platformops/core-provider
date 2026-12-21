package compositiondefinitions

import (
	"context"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// #846 followers (Diego, 2026-12-07: refuse, do not stop), and ControllerActive in every digest state.

const otherDigest = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

func pinnedOwnerCD(digest string) *compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := cdWithStatusGVK("composition.krateo.io/v1-0-0", "FireworksApp", "fireworksapps")
	cd.Name = "owner-cd"
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://x/demo", Version: "1.0.0", Digest: digest}
	return cd
}

// followerRig: the rig's definition is the FOLLOWER (named follower-cd) of owner-cd, over the owner's controller.
func followerRig(t *testing.T, followerDigest string, onDeploymentUpdate *int) *cycleRig {
	t.Helper()
	r := newCycleRig(t, gateOldImage, func(f *interceptor.Funcs) {
		f.Update = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok && onDeploymentUpdate != nil {
				*onDeploymentUpdate++
			}
			return c.Update(ctx, obj, opts...)
		}
	})
	r.cd.Name = "follower-cd"
	r.cd.Spec.Chart.Digest = followerDigest
	return r
}

func (r *cycleRig) followerObserve(owner *compositiondefinitionsv1alpha1.CompositionDefinition) (ready, msg string) {
	r.t.Helper()
	if err := r.e.applyFollowerConditions(context.Background(), r.cd, owner, gateGVR, r.pcmt); err != nil {
		r.t.Fatal(err)
	}
	c := r.cd.GetCondition("Ready")
	return string(c.Status) + "/" + string(c.Reason), c.Message
}

func (r *cycleRig) activeCond() (string, string) {
	c := r.cd.GetCondition(rtv1.ConditionType("ControllerActive"))
	return string(c.Status) + "/" + string(c.Reason), c.Message
}

func TestFollowerDigest_States(t *testing.T) {
	t.Attr("okf-feature", "chart-digest-pin")
	const refused = "False/ChartDigestNotEnforceable"
	for _, c := range []struct {
		name           string
		followerDigest string
		ownerDigest    string
		setup          func(*cycleRig) // the shared controller's state
		want           string
		msgHas         []string
	}{
		{name: "follower unpinned: unaffected, whatever the owner pins and the controller does",
			followerDigest: "", ownerDigest: gateDigest, setup: func(r *cycleRig) {}, want: "True/Available", msgHas: []string{followerMarker}},
		{name: "follower pinned, owner unpinned: refused, naming the owner and no digest",
			followerDigest: gateDigest, ownerDigest: "", setup: func(r *cycleRig) { r.announce(gateOldImage, "2.13.171", "chart-digest") },
			want: refused, msgHas: []string{"krateo-system/owner-cd", "pins no digest", "no digest", gateDigest, followerMarker}},
		{name: "both pinned, digests differ: refused, naming the owner's digest",
			followerDigest: gateDigest, ownerDigest: otherDigest, setup: func(r *cycleRig) { r.announce(gateOldImage, "2.13.171", "chart-digest") },
			want: refused, msgHas: []string{"krateo-system/owner-cd", "digest " + otherDigest, followerMarker}},
		{name: "equal pins, shared controller announced: the owner's verdict, Available",
			followerDigest: gateDigest, ownerDigest: gateDigest, setup: func(r *cycleRig) { r.announce(gateOldImage, "2.13.171", "chart-digest") },
			want: "True/Available", msgHas: []string{followerMarker}},
		{name: "equal pins, shared controller has not announced past the grace: the owner's verdict, same reason and cause",
			followerDigest: gateDigest, ownerDigest: gateDigest, setup: func(r *cycleRig) {},
			want: refused, msgHas: []string{"absent", "being stopped", followerMarker}},
	} {
		t.Run(c.name, func(t *testing.T) {
			updates := 0
			r := followerRig(t, c.followerDigest, &updates)
			c.setup(r)
			ready, msg := r.followerObserve(pinnedOwnerCD(c.ownerDigest))
			if ready != c.want {
				t.Fatalf("Ready = %s (%s), want %s", ready, msg, c.want)
			}
			for _, h := range c.msgHas {
				if !strings.Contains(msg, h) {
					t.Errorf("message %q lacks %q", msg, h)
				}
			}
			if updates != 0 {
				t.Errorf("%d Deployment writes: a follower never stops (or writes) the shared controller", updates)
			}
			if n := replicasOf(r.deployment()); n != chartReplicasForTest {
				t.Errorf("the shared controller is at %d replicas", n)
			}
		})
	}
}

// Equal pins report the owner's verdict whatever it is: converging, and held (with the stopped ControllerActive).
func TestFollowerDigest_EqualPinsInheritTheOwnersVerdict(t *testing.T) {
	r := followerRig(t, gateDigest, nil)
	owner := pinnedOwnerCD(gateDigest)
	r.rollTo(gateOldImage) // rolled out now, nothing announced: inside the grace
	if ready, _ := r.followerObserve(owner); ready != "False/Creating" {
		t.Errorf("converging: %s", ready)
	}
	// The owner's Update holds the controller; the follower now reads the owner's held state.
	r.now = r.now.Add(announcementGrace)
	if err := r.e.reconcileDigestHold(context.Background(), owner, gateGVR, r.pcmt); err != nil {
		t.Fatal(err)
	}
	ready, msg := r.followerObserve(owner)
	if ready != "False/ChartDigestNotEnforceable" || !strings.Contains(msg, "stopped") || !strings.Contains(msg, "krateo-system/owner-cd") {
		t.Errorf("held: %s (%s)", ready, msg)
	}
	if a, am := r.activeCond(); a != "False/ChartDigestNotEnforceable" || !strings.Contains(am, "stopped by core-provider") {
		t.Errorf("held follower ControllerActive = %s (%s)", a, am)
	}
}

// When the owner is deleted and the follower becomes the owner, it is judged as an owner, on its own pin.
func TestFollowerDigest_HandOverJudgesTheFollowerAsOwner(t *testing.T) {
	r := followerRig(t, gateDigest, nil)
	// follower of an UNPINNED owner: refused, and the shared controller untouched
	if ready, _ := r.followerObserve(pinnedOwnerCD("")); ready != "False/ChartDigestNotEnforceable" {
		t.Fatalf("as follower: %s", ready)
	}
	// the owner is gone: the same definition now owns the controller and is judged on its own pin
	r.announce(gateOldImage, "2.13.171", "chart-digest")
	w, err := r.e.applyControllerVerdict(context.Background(), r.cd, gateGVR, r.pcmt)
	if err != nil || w {
		t.Fatal(err, w)
	}
	if c := r.cd.GetCondition("Ready"); c.Reason != "Available" {
		t.Errorf("as owner, announced: %s (%s)", c.Reason, c.Message)
	}
	r.deleteLease()
	if w, err = r.e.applyControllerVerdict(context.Background(), r.cd, gateGVR, r.pcmt); err != nil || !w {
		t.Fatalf("as owner, not announced: write=%v err=%v: it must be stopped like any owner", w, err)
	}
	if c := r.cd.GetCondition("Ready"); c.Reason != "ChartDigestNotEnforceable" {
		t.Errorf("as owner, not announced: %s", c.Reason)
	}
}

// ControllerActive in every digest state, from applyControllerVerdict (cdcannouncement.go, the override that
// stoppedActive makes) and controllerReadiness (scaletozero.go). Held and releasing read the EXISTING
// False/Unavailable with a message that points at Ready, never at "has not opted into scale-to-zero".
func TestChartDigestStop_ControllerActivePerState(t *testing.T) {
	type step struct {
		name   string
		build  func(*cycleRig)
		ready  string
		active string
		msgHas string
	}
	cases := []step{
		{"capable, announced", func(r *cycleRig) { r.announce(gateOldImage, "2.13.171", "chart-digest") }, "True/Available", "True/Running", "controller running"},
		{"converging: rolled out, inside the grace", func(r *cycleRig) { r.rollTo(gateOldImage) }, "False/Creating", "True/Running", "controller running"},
		{"refused, still running (about to be stopped)", func(r *cycleRig) {}, "False/ChartDigestNotEnforceable", "True/Running", "controller running"},
		{"held", func(r *cycleRig) { r.update() }, "False/ChartDigestNotEnforceable", "False/ChartDigestNotEnforceable", "stopped by core-provider (0 replicas)"},
		{"held, definition opted into scale-to-zero (not the idle message)", func(r *cycleRig) {
			r.update()
			r.cd.Spec.Controller = &compositiondefinitionsv1alpha1.ControllerConfig{ScaleToZero: ptr.To(true)}
		}, "False/ChartDigestNotEnforceable", "False/ChartDigestNotEnforceable", "stopped by core-provider"},
		{"releasing (a hold for an image the template no longer has)", func(r *cycleRig) {
			r.update()
			d := r.deployment()
			d.Spec.Template.Spec.Containers[0].Image = capableImage
			if err := r.kc.Update(context.Background(), &d); err != nil {
				r.t.Fatal(err)
			}
		}, "False/Creating", "False/Unavailable", "being released by core-provider"},
		{"control: scale-to-zero idle, no hold, keeps its own ControllerActive", func(r *cycleRig) {
			d := r.deployment()
			d.Spec.Replicas = ptr.To(int32(0))
			if err := r.kc.Update(context.Background(), &d); err != nil {
				r.t.Fatal(err)
			}
			r.cd.Spec.Controller = &compositiondefinitionsv1alpha1.ControllerConfig{ScaleToZero: ptr.To(true)}
		}, "True/ScaledToZero", "False/ScaledToZero", "idle: no instances"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newCycleRig(t, gateOldImage)
			c.build(r)
			ready, _, _ := r.observe()
			active, msg := r.activeCond()
			t.Logf("Ready=%s ControllerActive=%s %q", ready, active, msg)
			if ready != c.ready || active != c.active || !strings.Contains(msg, c.msgHas) {
				t.Errorf("Ready=%s ControllerActive=%s (%s); want %s / %s containing %q", ready, active, msg, c.ready, c.active, c.msgHas)
			}
			if strings.Contains(msg, "has not opted into scale-to-zero") || (c.name != "control: scale-to-zero idle, no hold, keeps its own ControllerActive" && strings.Contains(msg, "wakes on the first")) {
				t.Errorf("ControllerActive carries a second, false cause: %q", msg)
			}
		})
	}
}
