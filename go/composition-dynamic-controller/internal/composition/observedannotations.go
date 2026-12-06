package composition

import (
	"context"
	"sync"

	"github.com/krateo-platformops/plumbing/conditions"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #843: status.observedAnnotationsDigest, plumbing's judged-annotations stamp (conditions.JudgedAnnotationsDigest).
//
// An annotation edit bumps no metadata.generation, so observedGeneration cannot prove a Ready postdates a
// change to krateo.io/gracefully-paused, krateo.io/hooks-unverified, krateo.io/management-policy, ... The
// stamp is the digest of the listed annotations the pass judged, written WITH the Ready it describes, so a
// reader that compares it with the digest of the live annotations knows the verdict is not yet re-judged.
//
// THE RULES, applied at the one chokepoint every status write goes through (updateStatus ->
// applyObservedAnnotationsDigest), never at the write sites:
//
//   - a write that sets a Ready the pass reached as a VERDICT (markVerdict: the rollup, a pause behind a
//     pending spec change, a policy refusal) sets the digest of the annotations the pass judged;
//   - a write that sets any other Ready (an error, a wait, a retry, the resume reset) REMOVES the field,
//     in the same write: a stamp from an earlier verdict must not outlive the Ready it described;
//   - a write that does not set Ready (its Ready is the one the pass read, or the one its last write left)
//     leaves the field as it is.
//
// WHICH annotations: the ones of the object the pass was handed, with the pass's OWN writes of a listed key
// applied (notePassAnnotation), never the object a write returned: tools.Update and the merge patch answer
// with the stored object, which can carry a person's edit made after the judgement. A stamp older than the
// verdict fails safe (stamp != live reads InProgress until the next pass); a stamp newer never does.
//
// A pass that returns a Ready to the runtime instead of writing it (the annotation pause, a withheld
// create) hands it passDigest as ExternalObservation.ObservedAnnotationsDigest, and the runtime writes it
// in the same patch.

// digestState is one pass's record. A pass is sequential; the mutex is for the race detector's sake.
type digestState struct {
	mu          sync.Mutex
	annotations map[string]string
	// ref is the Ready (readyKey) as of the pass's start, then as of its last successful write: what a
	// write is compared with to tell "sets Ready" from "re-sends the Ready it read".
	ref string
	// verdictKey is the Ready a verdict was reached for; hasVerdict says markVerdict ran.
	verdictKey string
	hasVerdict bool
	// decision is what the last successful write did to the field this pass: none, set, or removed. A later
	// write of the pass that sets no Ready re-applies it to its object, so a stale in-memory copy cannot
	// undo it through a full status update.
	decision   digestDecision
	lastDigest string
}

type digestDecision int

const (
	decisionNone digestDecision = iota
	decisionSet
	decisionRemoved
)

type digestStateKey struct{}

// readyKey identifies a Ready for comparison: status, reason and message, or "absent".
func readyKey(mg *unstructured.Unstructured) string {
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type == condition.TypeReady {
			return string(c.Status) + "\x00" + c.Reason + "\x00" + c.Message
		}
	}
	return "absent"
}

// withPassDigest starts a pass's record from the object the pass is handed.
func withPassDigest(ctx context.Context, mg *unstructured.Unstructured) context.Context {
	ann := make(map[string]string, len(mg.GetAnnotations()))
	for k, v := range mg.GetAnnotations() {
		ann[k] = v
	}
	return context.WithValue(ctx, digestStateKey{}, &digestState{annotations: ann, ref: readyKey(mg)})
}

func digestStateOf(ctx context.Context) *digestState {
	st, _ := ctx.Value(digestStateKey{}).(*digestState)
	return st
}

// notePassAnnotation records the pass's own write of key: mg's value for it now (present or absent).
func notePassAnnotation(ctx context.Context, mg *unstructured.Unstructured, key string) {
	st := digestStateOf(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if v, ok := mg.GetAnnotations()[key]; ok {
		st.annotations[key] = v
	} else {
		delete(st.annotations, key)
	}
}

// notePassAnnotationValue is notePassAnnotation for a write whose result is a known value (nil: removed).
func notePassAnnotationValue(ctx context.Context, key string, value *string) {
	st := digestStateOf(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if value != nil {
		st.annotations[key] = *value
	} else {
		delete(st.annotations, key)
	}
}

// markVerdict says that the Ready mg carries now is a verdict the pass reached with its annotations in
// view. It is tied to THAT Ready: a write that later sets another one is not stamped by it.
func markVerdict(ctx context.Context, mg *unstructured.Unstructured) {
	st := digestStateOf(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.verdictKey, st.hasVerdict = readyKey(mg), true
}

// passDigest is the digest of the annotations the pass judged; "" when ctx has no pass.
func passDigest(ctx context.Context) string {
	st := digestStateOf(ctx)
	if st == nil {
		return ""
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return conditions.JudgedAnnotationsDigest(st.annotations)
}

// applyObservedAnnotationsDigest applies the rules to mg, in memory, just before its status is written.
// The returned func records the outcome and is called once the write SUCCEEDED; a failed write leaves the
// pass's record as it was.
func applyObservedAnnotationsDigest(ctx context.Context, mg *unstructured.Unstructured) (commit func()) {
	st := digestStateOf(ctx)
	if st == nil {
		return func() {}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := readyKey(mg)
	next, digest := st.decision, st.lastDigest
	switch {
	case now == "absent":
		// no Ready on the object: nothing to describe, nothing to change
	case st.hasVerdict && now == st.verdictKey:
		next, digest = decisionSet, conditions.JudgedAnnotationsDigest(st.annotations)
	case now != st.ref:
		next = decisionRemoved
	}
	switch next {
	case decisionSet:
		_ = unstructured.SetNestedField(mg.Object, digest, "status", conditions.StatusFieldObservedAnnotationsDigest)
	case decisionRemoved:
		unstructured.RemoveNestedField(mg.Object, "status", conditions.StatusFieldObservedAnnotationsDigest)
	}
	return func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.ref, st.decision, st.lastDigest = now, next, digest
	}
}
