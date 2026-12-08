package compositiondefinitions

import (
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// #872: Observe refuses a remote definition's cluster-local chart URL at the bump site WITHOUT asking the
// owner decision, because a remote definition never follows (controllerowner.go: "Remote definitions are out
// of this"), so whoever is refused there is a definition that seeds itself in Create and Update. This pins
// that invariant: if remote followers are ever introduced this fails, and the bump site (the
// remoteSeedRefusal call before planServedVersionAdd) must then ask controllerOwner.
func TestRemoteDefinitionNeverFollows(t *testing.T) {
	mk := func(name string, age time.Duration, remote bool) compositiondefinitionsv1alpha1.CompositionDefinition {
		cd := compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "ns", CreationTimestamp: metav1.NewTime(time.Now().Add(-age))}}
		if remote {
			cd.Spec.Deploy = &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: "spoke"}}
		}
		return cd
	}
	// The definition under test is the YOUNGEST, with an older local sibling and an older remote one: every
	// arrangement that would make a local definition a follower.
	older := mk("older", 3*time.Hour, false)
	olderRemote := mk("older-remote", 2*time.Hour, true)
	self := mk("self", time.Hour, true)
	if o := electControllerOwner(&self, []compositiondefinitionsv1alpha1.CompositionDefinition{older, olderRemote, self}); o != nil {
		t.Fatalf("a remote definition follows %s/%s: the #872 bump-site refusal must now ask controllerOwner", o.Namespace, o.Name)
	}
	// CONTROL: the same arrangement makes a LOCAL definition a follower, so a nil above is the remote rule's.
	local := mk("self", time.Hour, false)
	if o := electControllerOwner(&local, []compositiondefinitionsv1alpha1.CompositionDefinition{older, olderRemote, local}); o == nil {
		t.Fatal("control: the older local sibling must own for a local definition, or the arrangement proves nothing")
	}
	if !remoteChartRefused(&self, "http://127.0.0.1/c-1.0.0.tgz") || remoteChartRefused(&local, "http://127.0.0.1/c-1.0.0.tgz") ||
		remoteChartRefused(&self, "https://charts.public.test/c-1.0.0.tgz") {
		t.Error("the refusal is for a remote definition and a cluster-local URL only")
	}
}
