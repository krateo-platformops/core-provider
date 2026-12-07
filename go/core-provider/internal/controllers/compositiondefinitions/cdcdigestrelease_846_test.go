package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The release is ONE pass: the pass that sees a stale hold reads ControllerActive=False/Unavailable
// (releasing); Update then declares the chart's replicas and the next Observe reads True/Running.
func TestChartDigestStop_ReleaseIsOnePass(t *testing.T) {
	r := newCycleRig(t, gateOldImage)
	r.update()
	d := r.deployment()
	d.Spec.Template.Spec.Containers[0].Image = capableImage
	if err := r.kc.Update(context.Background(), &d); err != nil {
		t.Fatal(err)
	}
	passes := 0
	for ; passes < 5; passes++ {
		r.observe()
		if active, _ := r.activeCond(); active != "False/Unavailable" {
			break
		}
		r.update()
	}
	if passes != 1 {
		t.Errorf("ControllerActive stayed False/Unavailable for %d pass(es); want exactly 1", passes)
	}
	if active, msg := r.activeCond(); active != "True/Running" {
		t.Errorf("after the release: %s (%s)", active, msg)
	}
}

func addOlderDeployment(t *testing.T, r *cycleRig) *appsv1.Deployment {
	t.Helper()
	old := rolledOut(1)
	old.Name = "fireworksapps-v0-9-0-controller"
	old.Spec.Template.Spec.Containers = []corev1.Container{{Name: "c", Image: gateOldImage}}
	old.Status.Conditions[0].LastUpdateTime = metav1.NewTime(r.now.Add(-time.Hour))
	if err := r.kc.Create(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	return old
}

// A definition whose current pin was removed still has an older served version recorded with a digest:
// its controller is judged (and held) all the same.
func TestChartDigestStop_OlderPinnedVersionIsJudgedWithoutACurrentPin(t *testing.T) {
	r := newCycleRig(t, capableImage)
	r.cd.Spec.Chart.Digest = "" // the current pin is gone
	r.cd.Status.Managed.VersionInfo = []compositiondefinitionsv1alpha1.VersionDetail{
		{Version: "v0-9-0", Chart: &compositiondefinitionsv1alpha1.ChartInfoProps{Digest: gateDigest}},
	}
	old := addOlderDeployment(t, r)
	ready, msg, write := r.observe()
	if ready != "False/ChartDigestNotEnforceable" || !write || !strings.Contains(msg, "v0-9-0") {
		t.Fatalf("%s (%s) write=%v", ready, msg, write)
	}
	r.update()
	var od appsv1.Deployment
	_ = r.kc.Get(context.Background(), client.ObjectKeyFromObject(old), &od)
	if replicasOf(od) != 0 || od.Annotations[deploy.DigestHoldAnnotation] != gateOldImage {
		t.Errorf("the older version's controller: replicas %d annotation %q", replicasOf(od), od.Annotations[deploy.DigestHoldAnnotation])
	}
	if n := replicasOf(r.deployment()); n != chartReplicasForTest {
		t.Errorf("the current (unpinned) version's controller was stopped (replicas %d)", n)
	}
}

// Control: no digest anywhere (not on the spec, not on any recorded version), the same older Deployment is
// not judged and the definition reads no Lease.
func TestChartDigestStop_NoDigestAnywhereIsNotJudged(t *testing.T) {
	r := newCycleRig(t, capableImage)
	r.cd.Spec.Chart.Digest = ""
	r.cd.Status.Managed.VersionInfo = []compositiondefinitionsv1alpha1.VersionDetail{
		{Version: "v0-9-0", Chart: &compositiondefinitionsv1alpha1.ChartInfoProps{}},
	}
	addOlderDeployment(t, r)
	if ready, _, write := r.observe(); ready != "True/Available" || write {
		t.Errorf("no digest anywhere: %s write=%v", ready, write)
	}
}

// Observe's last step (observeController), against provider-runtime's observedGeneration rule (#644/#855):
// a digest refusal, a converging pass inside the grace and a capable controller are all judgments of this
// spec (the generation is recorded beside Ready); a pass that cannot read the announcement returns the
// error and judges nothing. Update's stop is asked for (ResourceUpToDate=false) only by the refusal.
func TestChartDigestObserve_JudgedPasses(t *testing.T) {
	for _, tc := range []struct {
		name       string
		build      func(*cycleRig)
		judged     bool
		upToDate   bool
		wantReady  string
		wantFailed bool
	}{
		{"refused (past the grace)", func(r *cycleRig) {}, true, false, "False/ChartDigestNotEnforceable", false},
		{"converging (inside the grace)", func(r *cycleRig) { r.rollTo(gateOldImage) }, true, true, "False/Creating", false},
		{"capable, announced", func(r *cycleRig) { r.announce(gateOldImage, "2.13.171", "chart-digest") }, true, true, "True/Available", false},
		{"announcement unreadable (403)", func(r *cycleRig) {
			r.dyn.PrependReactor("get", "leases", func(a clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "leases"}, "x", errors.New("denied"))
			})
		}, false, false, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCycleRig(t, gateOldImage)
			tc.build(r)
			obs, err := r.e.observeController(context.Background(), r.cd, gateGVR, r.pcmt)
			if (err != nil) != tc.wantFailed {
				t.Fatalf("err = %v, want failure %v", err, tc.wantFailed)
			}
			if got := !r.e.generationNotObserved(r.cd); got != tc.judged {
				t.Errorf("judged = %v, want %v", got, tc.judged)
			}
			if err != nil {
				return
			}
			c := r.cd.GetCondition("Ready")
			if got := string(c.Status) + "/" + string(c.Reason); got != tc.wantReady {
				t.Errorf("Ready = %s, want %s", got, tc.wantReady)
			}
			if obs.ResourceUpToDate != tc.upToDate {
				t.Errorf("ResourceUpToDate = %v, want %v", obs.ResourceUpToDate, tc.upToDate)
			}
		})
	}
}

// A pin refusal is a judged pass (the runtime records the generation beside ChartDigestMismatch); an error
// that is not a pin refusal, or any error of an unpinned definition, judges nothing.
func TestChartDigestObserve_PinRefusalIsJudged(t *testing.T) {
	r := newCycleRig(t, gateOldImage)
	mismatch := chartDigestMismatchForTest()
	if _, rerr, handled := r.e.refusePin(r.cd, mismatch); !handled || rerr == nil {
		t.Fatalf("a digest mismatch: handled=%v err=%v", handled, rerr)
	}
	if r.e.generationNotObserved(r.cd) {
		t.Error("a digest refusal was not marked judged")
	}
	if c := r.cd.GetCondition("Ready"); string(c.Reason) != "ChartDigestMismatch" {
		t.Errorf("Ready = %s/%s", c.Status, c.Reason)
	}
	r2 := newCycleRig(t, gateOldImage)
	if _, _, handled := r2.e.refusePin(r2.cd, errors.New("registry unreachable")); handled || !r2.e.generationNotObserved(r2.cd) {
		t.Errorf("an unrelated error was handled (%v) or marked judged", handled)
	}
}
