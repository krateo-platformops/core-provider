package compositiondefinitions

import (
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// core-provider#855: CompositionDefinition opts into provider-runtime's observedGeneration and
// observedAnnotationsDigest. The runtime is the single writer; Observe only says, through
// ExternalObservation.GenerationNotObserved, when its verdict does not describe the spec.
var _ resource.AnnotationsDigestObserver = (*compositiondefinitionsv1alpha1.CompositionDefinition)(nil)

func TestCompositionDefinitionImplementsTheStatusSetters(t *testing.T) {
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	cd.SetObservedGeneration(7)
	cd.SetObservedAnnotationsDigest("abc")
	if cd.Status.ObservedGeneration != 7 || cd.GetObservedGeneration() != 7 {
		t.Errorf("observedGeneration: status %d, getter %d, want 7", cd.Status.ObservedGeneration, cd.GetObservedGeneration())
	}
	if cd.Status.ObservedAnnotationsDigest != "abc" || cd.GetObservedAnnotationsDigest() != "abc" {
		t.Errorf("observedAnnotationsDigest: status %q, getter %q, want abc", cd.Status.ObservedAnnotationsDigest, cd.GetObservedAnnotationsDigest())
	}
}

// The three arms of generationNotObserved, each alone and none: a pass that judged the spec on the
// target the spec names, of a definition that is not being deleted, is the only one that is observed.
func TestGenerationNotObservedArms(t *testing.T) {
	remote := &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: "spoke"}}
	now := metav1.Now()
	for _, tc := range []struct {
		name      string
		deleting  bool
		deploy    *compositiondefinitionsv1alpha1.DeploymentTarget
		connected string
		judged    bool
		want      bool
	}{
		{"a judged pass on the named target", false, nil, "", true, false},
		{"a judged pass on a remote target the spec names", false, remote, "spoke", true, false},
		{"deleting", true, nil, "", true, true},
		{"connected to another target than the spec names", false, remote, "", true, true},
		{"connected to a target the spec no longer names", false, nil, "spoke", true, true},
		{"no place judged the spec", false, nil, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
			cd.Spec.Deploy = tc.deploy
			if tc.deleting {
				cd.DeletionTimestamp = &now
			}
			e := &external{connectedTarget: tc.connected}
			if tc.judged {
				e.markSpecJudged()
			}
			if got := e.generationNotObserved(cd); got != tc.want {
				t.Errorf("generationNotObserved = %v, want %v", got, tc.want)
			}
		})
	}
}
