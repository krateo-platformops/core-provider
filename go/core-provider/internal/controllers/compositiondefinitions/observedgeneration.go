package compositiondefinitions

import (
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
)

// markSpecJudged records, for this pass, that the Ready Observe just decided was determined from cr's
// current spec (core-provider#644, #855).
//
// WHO WRITES status.observedGeneration. provider-runtime, alone, since v1.34.0 (this type implements
// resource.GenerationObserver): it records the generation the pass read in the same write as Ready, under
// its own rule (Ready is not True, or Observe reported the resource up to date, or Ready is
// UpdateWithheldByPolicy), on a pass whose Observe returned without error or with an error wrapped in
// ReadyAssessed. This package no longer writes the field. What it still owns is the one thing only
// Observe knows: whether the verdict describes the spec. It says so through
// ExternalObservation.GenerationNotObserved, which Observe's single deferred function sets (see
// generationNotObserved).
//
// WHAT IT MEANS. status.observedGeneration is the generation the Ready beside it was determined from.
// A reader compares it with metadata.generation to tell a verdict about the current spec from one
// about an earlier spec, whatever the reason the pass that would renew it has not: not run, failing
// before a verdict, paused, withheld by policy, or an update in progress.
//
// WHERE IT IS CALLED. At each place Observe itself DECIDES Ready, and where the remote seed refuses the
// chart (#649), which Update runs too: it decides Ready there, from the spec of the object it is
// called on. Never where Observe KEEPS an earlier one (markUpdatePending, #395): during a chart bump the
// definition keeps Ready=True about the old version, and while the add of the new version waits out a
// prune grace it keeps it with Synced=True for minutes (#484), and a drift verdict with no earlier Ready
// says Ready=False/Creating, which is not a judgment of the spec either. A pass that never marks it
// reports GenerationNotObserved, so a place that forgets to call it only leaves the field behind, which
// reads as "not determined yet", never ahead.
func (e *external) markSpecJudged() {
	e.specJudged = true
}

// generationNotObserved is ExternalObservation.GenerationNotObserved for the pass that ends now: true
// when the verdict does not describe cr's spec. Three cases, and the first two are the exceptions the
// field has always had:
//   - a definition being deleted: its deletion moved metadata.generation, and its teardown determines
//     Deleting, not whether the spec works. The field stays as it was.
//   - a pass whose clients were built for another target. Connect reads the cached spec, Observe the
//     live one; when spec.deploy.targetRef changed in between, what was observed is the OLD cluster.
//   - a pass that never reached a place that judges the spec (markSpecJudged).
func (e *external) generationNotObserved(cr *compositiondefinitionsv1alpha1.CompositionDefinition) bool {
	return meta.WasDeleted(cr) || targetNameOf(cr.Spec.Deploy) != e.connectedTarget || !e.specJudged
}

// targetNameOf is the KubernetesTarget a spec names, "" for a local definition.
func targetNameOf(d *compositiondefinitionsv1alpha1.DeploymentTarget) string {
	if !clusterkube.IsRemote(d) {
		return ""
	}
	return d.TargetRef.Name
}
