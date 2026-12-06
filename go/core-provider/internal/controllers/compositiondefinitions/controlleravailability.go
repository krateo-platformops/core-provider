package compositiondefinitions

import (
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The Unavailable split: a controller that lost availability after a completed rollout reads
// Ready=False/Unavailable (transient) first, and Ready=False/ControllerNotRunning (a failure) once the
// loss has lasted controllerLossMinPasses CONSECUTIVE Observe passes AND controllerLossMinAge since the
// first. Both bounds must hold: three passes can come within seconds of each other (a Deployment event
// triggers one), and a node drain or a pod restart is over in a minute.
//
// The run is on status.controllerAvailability, modelled on status.chartFetch (#773): in memory the count
// would restart with every restart of core-provider, and a controller that stays down would read
// transient for ever on a core-provider that restarts more often than every 2 minutes.
const (
	controllerLossMinPasses = 3
	controllerLossMinAge    = 2 * time.Minute
)

// trackControllerAvailability advances or ends the run for this pass and returns the Ready to write.
// lost says this pass found the controller Deployment unavailable after a completed rollout (the
// rolloutLost state); ready is controllerReadiness's verdict, Unavailable when lost.
//
// A pass that is not lost ends the run: the Deployment is available, rolling out, gave up (its own
// reason, ControllerRolloutFailed) or absent, and the loss that follows later is a new one. The count is
// capped at controllerLossMinPasses so a controller that stays down does not rewrite the status on every
// pass for ever.
func trackControllerAvailability(cr *compositiondefinitionsv1alpha1.CompositionDefinition, lost bool, ready rtv1.Condition, now time.Time) rtv1.Condition {
	if !lost {
		cr.Status.ControllerAvailability = nil
		return ready
	}
	run := cr.Status.ControllerAvailability
	if run == nil {
		run = &compositiondefinitionsv1alpha1.ControllerAvailabilityStatus{FirstAt: metav1.NewTime(now)}
	}
	if run.Count < controllerLossMinPasses {
		run.Count++
	}
	cr.Status.ControllerAvailability = run
	if run.Count >= controllerLossMinPasses && now.Sub(run.FirstAt.Time) >= controllerLossMinAge {
		return cdreason.ReadyControllerNotRunning.WithMessage(ready.Message)
	}
	return ready
}

// controllerLost reports whether dep is in the lost-after-a-completed-rollout state: the one
// controllerReadiness writes Unavailable for.
func controllerLost(dep *appsv1.Deployment) bool {
	if dep == nil {
		return false
	}
	replicas := int32(1)
	if dep.Spec.Replicas != nil {
		replicas = *dep.Spec.Replicas
	}
	if replicas == 0 {
		return false
	}
	state, _ := controllerRollout(dep, replicas)
	return state == rolloutLost
}
