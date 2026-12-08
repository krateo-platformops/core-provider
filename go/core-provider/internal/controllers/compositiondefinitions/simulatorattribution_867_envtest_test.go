//go:build envtest

package compositiondefinitions

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// #867 CI (run 47875319838, shard 3/4): the stand-in Deployment controller (markAvailable) PUTs
// Deployment status every 200 ms. Built on the recording client, its PUTs landed in takeAll windows and
// were attributed to the controller under test ("external writes of the paused pass = [PUT .../status]"),
// so TestEnvtest_642_WithheldDefinitionWritesNothing failed by timing. The simulator is the test's own
// writer: it goes through the unrecorded client.
//
// The window here is far longer than the simulator's period (3 s against 200 ms, and the recording
// client's default 5 QPS leaves room for several PUTs), so the answer does not depend on timing: a
// simulator on the recording client puts at least one PUT in it, always. The control arm is that very
// arrangement, so a silent first arm cannot be an instrument that records nothing.
func TestEnvtest_642_TheAvailabilitySimulatorIsNotAttributed(t *testing.T) {
	c := start642(t)
	one := int32(1)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "sim", Namespace: self642NS},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "sim"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "sim"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "example.invalid/sim:1"}}},
			},
		},
	}
	if err := c.rawCl.Create(context.Background(), dep); err != nil {
		t.Fatal(err)
	}

	// The test's simulator: nothing attributed.
	stop := make(chan struct{})
	c.takeAll()
	c.simulateAvailability(self642NS, stop)
	time.Sleep(3 * time.Second)
	close(stop)
	time.Sleep(time.Second) // a PUT already in flight when stop closed
	if w := c.takeAll(); len(w) != 0 {
		t.Errorf("the availability simulator's writes were attributed to the controller under test: %v", w)
	}

	// Control: the same simulator on the recording client is seen, so the silence above is not an
	// instrument that records nothing.
	stop2 := make(chan struct{})
	go markAvailable(context.Background(), c.cl, self642NS, stop2)
	time.Sleep(3 * time.Second)
	close(stop2)
	time.Sleep(time.Second)
	if w := c.takeAll(); len(w) == 0 {
		t.Fatal("control: a simulator on the recording client was not recorded, so the first arm proved nothing")
	}
}
