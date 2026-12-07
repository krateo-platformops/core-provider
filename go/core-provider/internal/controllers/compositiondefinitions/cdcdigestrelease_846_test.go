package compositiondefinitions

import (
	"context"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
