package compositiondefinitions

import (
	"fmt"

	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	chartpkg "github.com/krateo-platformops/core-provider/internal/tools/chart"
)

// pinRefusal maps a chart fetch error on a definition that pins its chart (spec.chart.digest) to the
// reason that says what was refused (#846): ChartDigestMismatch when what the registry returned is not
// what the digest names, ChartVersionMismatch when it is but Chart.yaml declares another version than
// spec.chart.version. handled is false for every other error, which keeps the unreadable-chart path;
// that includes a pin the getter refuses outright (a malformed digest, a url that is not oci://): it is
// refused, not read by version, and reads as ChartUnreadable.
//
// Like valuesSchemaMissing it answers with a ReadyAssessed error: nothing is generated or applied, a
// definition that worked before keeps what it has, and the runtime keeps this Ready.
func pinRefusal(cr *compositiondefinitionsv1alpha1.CompositionDefinition, err error) (obs reconciler.ExternalObservation, rerr error, handled bool) {
	if cr.Spec.Chart == nil || cr.Spec.Chart.Digest == "" {
		return reconciler.ExternalObservation{}, nil, false
	}
	if m, ok := chartpkg.IsDigestMismatch(err); ok {
		msg := fmt.Sprintf("spec.chart.digest is %s, and what the registry returned for it does not match: %v", m.Want, m.Err)
		cr.SetConditions(cdreason.ChartDigestMismatch.WithMessage(msg))
		return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(fmt.Errorf("%s", msg)), true
	}
	if m, ok := chartpkg.IsVersionMismatch(err); ok {
		msg := m.Error()
		cr.SetConditions(cdreason.ChartVersionMismatch.WithMessage(msg))
		return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(fmt.Errorf("%s", msg)), true
	}
	return reconciler.ExternalObservation{}, nil, false
}

// refusePin is pinRefusal for Observe: a pin refusal is a judgment of THIS spec (its chart is not the
// pinned one), so the pass is marked judged (#644/#855) and the runtime records the generation beside the
// ChartDigestMismatch / ChartVersionMismatch it keeps. An error that is not a pin refusal judges nothing here.
func (e *external) refusePin(cr *compositiondefinitionsv1alpha1.CompositionDefinition, err error) (reconciler.ExternalObservation, error, bool) {
	obs, rerr, handled := pinRefusal(cr, err)
	if handled {
		e.markSpecJudged()
	}
	return obs, rerr, handled
}
