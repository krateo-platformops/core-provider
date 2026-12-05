package compositiondefinitions

import (
	"context"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The Unavailable split: a controller that lost availability after a completed rollout reads
// Ready=False/Unavailable (transient) first and Ready=False/ControllerNotRunning (a failure) after 3
// CONSECUTIVE passes AND 2 minutes since the first. The run is durable: status.controllerAvailability.

type availabilityHarness struct {
	t   *testing.T
	kc  client.Client
	now time.Time
	cd  *compositiondefinitionsv1alpha1.CompositionDefinition
	dep *appsv1.Deployment
}

func lostDeployment() *appsv1.Deployment {
	d := rolledOut(1)
	d.Status.AvailableReplicas = 0
	setCond(d, appsv1.DeploymentAvailable, corev1.ConditionFalse, "MinimumReplicasUnavailable", "Deployment does not have minimum availability.")
	return d
}

func newAvailabilityHarness(t *testing.T, dep *appsv1.Deployment) *availabilityHarness {
	cd := cdWithStatusGVK("composition.krateo.io/v1-0-0", "FireworksApp", "fireworksapps")
	sc := scheme(t)
	_ = appsv1.AddToScheme(sc)
	_ = corev1.AddToScheme(sc)
	kc := clientfake.NewClientBuilder().WithScheme(sc).WithObjects(cd, dep).WithStatusSubresource(cd).Build()
	return &availabilityHarness{t: t, kc: kc, cd: cd, dep: dep, now: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}
}

// pass is one Observe's controller read on a FRESH controller over the STORED definition (a restart
// between every pass): it reads the Deployment, applies the verdict and persists the status the way the
// runtime does after the pass. It returns Ready's status/reason.
func (h *availabilityHarness) pass(after time.Duration) string {
	h.t.Helper()
	h.now = h.now.Add(after)
	stored := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := h.kc.Get(context.Background(), client.ObjectKeyFromObject(h.cd), stored); err != nil {
		h.t.Fatal(err)
	}
	e := &external{kube: h.kc, requeue: &memberRequeue{}, clock: func() time.Time { return h.now }}
	placement := compositiondefinitionsv1alpha1.ControllerStatus{
		Mode: compositiondefinitionsv1alpha1.ControllerModeDedicated, Namespace: h.dep.Namespace, Deployment: h.dep.Name,
	}
	ready, active, ok, err := e.controllerConditions(context.Background(), stored, placement,
		schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "fireworksapps"})
	if err != nil || !ok {
		h.t.Fatalf("controllerConditions: ok=%v err=%v", ok, err)
	}
	stored.SetConditions(ready, active)
	if err := h.kc.Status().Update(context.Background(), stored); err != nil {
		h.t.Fatal(err)
	}
	return string(ready.Status) + "/" + string(ready.Reason)
}

func (h *availabilityHarness) stored() *compositiondefinitionsv1alpha1.ControllerAvailabilityStatus {
	h.t.Helper()
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := h.kc.Get(context.Background(), client.ObjectKeyFromObject(h.cd), cd); err != nil {
		h.t.Fatal(err)
	}
	return cd.Status.ControllerAvailability
}

func (h *availabilityHarness) setDeployment(d *appsv1.Deployment) {
	h.t.Helper()
	cur := &appsv1.Deployment{}
	if err := h.kc.Get(context.Background(), client.ObjectKeyFromObject(h.dep), cur); err != nil {
		h.t.Fatal(err)
	}
	cur.Status = d.Status
	if err := h.kc.Status().Update(context.Background(), cur); err != nil {
		h.t.Fatal(err)
	}
}

// Three passes within the two minutes stay Unavailable (the AND, not the OR); the pass that makes it
// three AND two minutes escalates. Each pass runs on a fresh controller, so the count is read from
// status, which is what makes it survive a restart.
func TestControllerAvailability_ThreePassesAndTwoMinutes(t *testing.T) {
	t.Run("three passes in under two minutes do not escalate", func(t *testing.T) {
		h := newAvailabilityHarness(t, lostDeployment())
		for i, after := range []time.Duration{0, 20 * time.Second, 20 * time.Second, 20 * time.Second, 20 * time.Second} {
			if got := h.pass(after); got != "False/Unavailable" {
				t.Fatalf("pass %d: Ready = %s, want False/Unavailable (3+ passes but under 2 minutes)", i+1, got)
			}
		}
		if run := h.stored(); run == nil || run.Count != 3 {
			t.Errorf("status.controllerAvailability = %+v, want the count held at 3", run)
		}
	})
	t.Run("two minutes with only two passes do not escalate", func(t *testing.T) {
		h := newAvailabilityHarness(t, lostDeployment())
		h.pass(0)
		if got := h.pass(3 * time.Minute); got != "False/Unavailable" {
			t.Fatalf("2 passes over 3 minutes: Ready = %s, want False/Unavailable", got)
		}
	})
	t.Run("three passes over two minutes escalate to ControllerNotRunning", func(t *testing.T) {
		h := newAvailabilityHarness(t, lostDeployment())
		want := []string{"False/Unavailable", "False/Unavailable", "False/ControllerNotRunning"}
		for i, after := range []time.Duration{0, 65 * time.Second, 65 * time.Second} {
			if got := h.pass(after); got != want[i] {
				t.Fatalf("pass %d: Ready = %s, want %s", i+1, got, want[i])
			}
		}
		// It stays a failure while the loss lasts, and the message names the Deployment's reason.
		if got := h.pass(80 * time.Second); got != "False/ControllerNotRunning" {
			t.Errorf("a later pass: Ready = %s, want False/ControllerNotRunning", got)
		}
		cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
		_ = h.kc.Get(context.Background(), client.ObjectKeyFromObject(h.cd), cd)
		if msg := cd.GetCondition("Ready").Message; !strings.Contains(msg, "MinimumReplicasUnavailable") {
			t.Errorf("message %q does not name the Deployment's reason", msg)
		}
		if run := h.stored(); run == nil || run.Count != 3 {
			t.Errorf("status.controllerAvailability = %+v, want the count capped at 3", run)
		}
	})
}

// An available Deployment ends the run, so a later loss counts from one again (the count is of
// CONSECUTIVE passes). A run that has already escalated clears with the Deployment.
func TestControllerAvailability_ResetsWhenAvailable(t *testing.T) {
	h := newAvailabilityHarness(t, lostDeployment())
	h.pass(0)
	h.pass(30 * time.Second)
	if run := h.stored(); run == nil || run.Count != 2 {
		t.Fatalf("status.controllerAvailability = %+v, want count 2", run)
	}
	h.setDeployment(rolledOut(1))
	if got := h.pass(30 * time.Second); got != "True/Available" {
		t.Fatalf("Ready = %s, want True/Available", got)
	}
	if run := h.stored(); run != nil {
		t.Fatalf("status.controllerAvailability = %+v after the Deployment became available, want absent", run)
	}
	h.setDeployment(lostDeployment())
	// A second loss two minutes later is a NEW run: pass 1 of 3, not an escalation on the old count.
	if got := h.pass(3 * time.Minute); got != "False/Unavailable" {
		t.Fatalf("first pass of a new loss: Ready = %s, want False/Unavailable", got)
	}
	if run := h.stored(); run == nil || run.Count != 1 || !run.FirstAt.Time.Equal(h.now) {
		t.Fatalf("status.controllerAvailability = %+v, want a new run at count 1 starting now", run)
	}
}

// A rollout that gave up is its own failed reason and is not a loss: it ends a run, and is never
// counted towards ControllerNotRunning.
func TestControllerAvailability_RolloutFailedIsNotCounted(t *testing.T) {
	dep := rolledOut(1)
	dep.Status.AvailableReplicas = 0
	setCond(dep, appsv1.DeploymentProgressing, corev1.ConditionFalse, "ProgressDeadlineExceeded", "timed out")
	h := newAvailabilityHarness(t, dep)
	for i := 0; i < 4; i++ {
		if got := h.pass(time.Minute); got != "False/ControllerRolloutFailed" {
			t.Fatalf("pass %d: Ready = %s, want False/ControllerRolloutFailed", i+1, got)
		}
	}
	if run := h.stored(); run != nil {
		t.Errorf("status.controllerAvailability = %+v for a rollout that gave up, want absent", run)
	}
}
