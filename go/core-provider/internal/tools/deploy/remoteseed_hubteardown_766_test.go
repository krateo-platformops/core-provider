package deploy

import (
	"context"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// #766. The target is the hub, and everything on it that the seed would own carries the hub's own id:
// the state an operator produces by running the adoption step (kubectl label ... seeded-by-hub=<UID>)
// on the hub. The ownership checks alone would delete all of it; the hub guard in the teardown stops it.
func TestTeardown_TargetThatIsTheHubDeletesNothingEvenWhenLabelledWithTheHubsOwnID_766(t *testing.T) {
	mine := map[string]any{SeededByHubLabel: ownHub}
	hubCRD := embeddedCRD(t, mine)
	typed := append(inspectorObjects(map[string]string{SeededByHubLabel: ownHub}),
		toTyped(t, hubCRD, &apiextensionsv1.CustomResourceDefinition{}))
	// The target's kube-system UID is the hub's: this IS the hub. No CompositionDefinition is left.
	dyn, kube := spokeOf(t, typed, []runtime.Object{kubeSystem(ownHub), hubCRD}...)

	if err := TeardownRemoteSeed(context.Background(), kube, dyn, teardownOpts()); err != nil {
		t.Fatal(err)
	}
	if w := targetWrites(dyn); len(w) != 0 {
		t.Fatalf("teardown wrote to the hub: %v", w)
	}
	if !typedCRDExists(t, kube) {
		t.Fatal("teardown deleted the hub's compositiondefinitions CRD")
	}
	if got := survivors(t, kube); got != 4 {
		t.Fatalf("%d of the 4 chart-inspector objects survive on the hub, want 4", got)
	}

	// control: the same labelled objects on a target that is NOT the hub are deleted, so the guard,
	// not the fixture, is what kept them.
	dyn2, kube2 := spokeOf(t, append(inspectorObjects(map[string]string{SeededByHubLabel: ownHub}),
		toTyped(t, hubCRD, &apiextensionsv1.CustomResourceDefinition{})), []runtime.Object{kubeSystem("target-uid"), hubCRD}...)
	if err := TeardownRemoteSeed(context.Background(), kube2, dyn2, teardownOpts()); err != nil {
		t.Fatal(err)
	}
	if typedCRDExists(t, kube2) || survivors(t, kube2) != 0 {
		t.Fatal("control: a distinct target's owned objects were not deleted")
	}
}
