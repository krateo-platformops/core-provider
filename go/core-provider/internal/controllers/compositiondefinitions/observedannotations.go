package compositiondefinitions

import (
	"github.com/krateo-platformops/plumbing/conditions"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
)

// core-provider#843: status.observedAnnotationsDigest, plumbing's judged-annotations stamp
// (conditions.JudgedAnnotationsDigest). See the field's doc in the CompositionDefinition types.
//
// WHERE THE READY IS WRITTEN. provider-runtime writes the status (one Status().Update at the end of each
// path) of the object the pass holds, and sets some Readys itself on the way (Creating after Create,
// Deleting, NotObserved after an Observe error, CreateWithheldByPolicy). So there is no chokepoint in this
// repository like the cdc's updateStatus. The four ExternalClient methods are the boundary: each one's last
// act is to apply the rules to the object the runtime is about to write.
//
// THE RULES (plumbing/conditions/judged.go, 2d):
//   - Observe stamps the digest of the annotations it was handed when it DECIDED Ready (the places that call
//     recordObservedGeneration: that call is the verdict marker, the same notion #644 uses);
//   - a pass that sets Ready WITHOUT having decided it removes the field: an Observe error the runtime
//     answers with Ready=NotObserved (or Deleting), Create (the runtime follows with Creating), Delete
//     (Deleting), and an Update that changed Ready;
//   - a pass that does not set Ready leaves the field (Update and a kept Ready, markUpdatePending).
//
// THE ANNOTATIONS are the ones Observe was handed, never a later read. A listed key the runtime writes
// afterwards (krateo.io/external-create-*) is not in the digest, so the stamp differs from the live one
// until the next Observe re-stamps: the fail-safe direction.
type digestPass struct {
	annotations map[string]string
	startReady  string
	verdict     bool
}

func readyKeyOf(cr *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	c := cr.GetCondition(rtv1.TypeReady)
	if c.Type == "" {
		return "absent"
	}
	return string(c.Status) + "\x00" + string(c.Reason) + "\x00" + c.Message
}

func beginDigestPass(cr *compositiondefinitionsv1alpha1.CompositionDefinition) *digestPass {
	ann := make(map[string]string, len(cr.GetAnnotations()))
	for k, v := range cr.GetAnnotations() {
		ann[k] = v
	}
	return &digestPass{annotations: ann, startReady: readyKeyOf(cr)}
}

// markVerdict is called where Observe decides Ready (recordObservedGeneration).
func (p *digestPass) markVerdict() {
	if p != nil {
		p.verdict = true
	}
}

// finishObserve applies the rules after Observe returned (obsErr is what it returned).
func (p *digestPass) finishObserve(cr *compositiondefinitionsv1alpha1.CompositionDefinition, obsErr error) {
	if p == nil {
		return
	}
	now := readyKeyOf(cr)
	switch {
	case obsErr != nil && !reconciler.IsReadyAssessed(obsErr):
		// The runtime sets Ready=NotObserved (or Deleting) on this error: a Ready set without a verdict.
		removeObservedAnnotationsDigest(cr)
	case p.verdict && now != "absent":
		cr.Status.ObservedAnnotationsDigest = conditions.JudgedAnnotationsDigest(p.annotations)
	case now != p.startReady:
		removeObservedAnnotationsDigest(cr)
	}
}

// finishUpdate: an Update decides no verdict; it removes the stamp only if it changed Ready.
func (p *digestPass) finishUpdate(cr *compositiondefinitionsv1alpha1.CompositionDefinition) {
	if p != nil && readyKeyOf(cr) != p.startReady {
		removeObservedAnnotationsDigest(cr)
	}
}

func removeObservedAnnotationsDigest(cr *compositiondefinitionsv1alpha1.CompositionDefinition) {
	cr.Status.ObservedAnnotationsDigest = ""
}

// beginUpdateDigest starts Update's pass and returns the func that finishes it (deferred by Update).
func (e *external) beginUpdateDigest(cr *compositiondefinitionsv1alpha1.CompositionDefinition) func() {
	p := beginDigestPass(cr)
	prev := e.digest
	e.digest = p
	return func() {
		p.finishUpdate(cr)
		e.digest = prev
	}
}
