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

// The arms of generationNotObserved, each alone and none: a pass that judged the spec, of a definition
// that is not being deleted, is the only one that is observed. (A third arm, "the clients were built for
// another target than the live spec names", was removed with #855: it was reachable only through
// Observe's copy of the live spec over the cached one, which Observe no longer makes: it returns a
// Conflict when the live resourceVersion is not the pass-start one, so Connect and Observe see one spec.)
func TestGenerationNotObservedArms(t *testing.T) {
	t.Attr("okf-feature", "definition-ready-reasons")
	now := metav1.Now()
	for _, tc := range []struct {
		name     string
		deleting bool
		judged   bool
		want     bool
	}{
		{"a judged pass", false, true, false},
		{"deleting", true, true, true},
		{"no place judged the spec", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
			if tc.deleting {
				cd.DeletionTimestamp = &now
			}
			e := &external{}
			if tc.judged {
				e.markSpecJudged()
			}
			if got := e.generationNotObserved(cd); got != tc.want {
				t.Errorf("generationNotObserved = %v, want %v", got, tc.want)
			}
		})
	}
}
