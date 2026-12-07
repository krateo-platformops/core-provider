package compositiondefinitions

import (
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// #872: the remote seed's refusal is made for a definition that would itself seed, by the owner decision
// Create and Update use (controllerOwner -> electControllerOwner). A remote definition is never a follower
// (it runs a controller of its own on the spoke), so a remote definition with an older local sibling on the
// same Kind and version is an owner and is refused; a local definition is never refused, follower or owner.
func TestRemoteSeedRefusalFollowsTheOwnerDecision(t *testing.T) {
	const local = "http://127.0.0.1/c-1.0.0.tgz"
	mk := func(name string, age time.Duration, remote bool) *compositiondefinitionsv1alpha1.CompositionDefinition {
		cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "ns", CreationTimestamp: metav1.NewTime(time.Now().Add(-age))}}
		if remote {
			cd.Spec.Deploy = &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: "spoke"}}
		}
		return cd
	}
	older := mk("older", 2*time.Hour, false)
	remote := mk("remote", time.Hour, true)
	localFollower := mk("follower", time.Hour, false)

	if o := electControllerOwner(remote, []compositiondefinitionsv1alpha1.CompositionDefinition{*older, *remote}); o != nil {
		t.Fatalf("a remote definition is an owner whatever older local siblings exist, got follower of %s", o.Name)
	}
	if !remoteChartRefused(remote, local) {
		t.Error("a remote owner with a cluster-local chart URL is refused")
	}
	if o := electControllerOwner(localFollower, []compositiondefinitionsv1alpha1.CompositionDefinition{*older, *localFollower}); o == nil {
		t.Fatal("premise: the older local sibling owns, so this one follows")
	}
	if remoteChartRefused(localFollower, local) {
		t.Error("a local follower is never refused for a remote seed")
	}
	if remoteChartRefused(remote, "https://charts.public.test/c-1.0.0.tgz") {
		t.Error("a reachable URL is not refused")
	}
}
