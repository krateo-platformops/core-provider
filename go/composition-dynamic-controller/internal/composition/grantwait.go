package composition

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/rbacgrant"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// THE WAIT-FOR-GRANT PATH (core-provider#812 stage 2, PR 4). Behind COMPOSITION_CONTROLLER_RBAC_GRANT=wait,
// default off: with it off, handler.grant is nil and none of this runs.
//
// With it on the controller creates and updates NO RBAC object. Before every install or upgrade it reads
// the commit marker core-provider's granter writes on ClusterRole "<release>-krateo-rbac" (one GET per
// pass) and proceeds only when the marker is Granted for exactly the inputs this pass computed. It is the
// only code in this module that emits GrantPending, GrantRefused and GrantorUnavailable
// (TestNoGrantEmitterYet pins that), and the files that name the contract are this one and the rbacgrant
// package.

// grantGate is the wait path's configuration; nil on the handler is the flag off.
type grantGate struct {
	// now is the clock the pending window and the heartbeat are read against; tests inject it.
	now func() time.Time
	// leaseNamespace is core-provider's namespace, where the granter's heartbeat Lease lives.
	leaseNamespace string
}

func newGrantGate() *grantGate {
	return &grantGate{now: time.Now, leaseNamespace: krateoNamespace}
}

var (
	grantClusterRoleGVR = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
	grantLeaseGVR       = schema.GroupVersionResource{Group: "coordination.k8s.io", Version: "v1", Resource: "leases"}
)

const (
	// grantPendingRecheck is how soon a pending grant is looked at again: the granter writes within seconds.
	grantPendingRecheck = 5 * time.Second
	// grantUnavailableRecheck is how soon a pass with no live granter looks again.
	grantUnavailableRecheck = 30 * time.Second
)

// grantVerdict is what one pass learned about the grant.
type grantVerdict struct {
	outcome rbacgrant.Outcome
	// rbac is the RBACComplete condition for the outcome.
	rbac metav1.Condition
	// ready is the Ready to record with it, where the outcome writes one: Creating while waiting (unless an
	// already-Ready composition is inside its grace), Unavailable when refused. nil: Ready is left as it is.
	ready *metav1.Condition
	// chart is the ChartRenderable=Unknown/GrantNotSettled to record while the grant is not in place; nil when
	// the grant is in place or ChartRenderable is a False the grant says nothing about.
	chart *metav1.Condition
	// recheck is when to look again; zero for Proceed and Refused.
	recheck time.Duration
	message string
}

// conditions are what the pass reports.
func (v *grantVerdict) conditions() []metav1.Condition {
	out := []metav1.Condition{v.rbac}
	if v.ready != nil {
		out = append(out, *v.ready)
	}
	if v.chart != nil {
		out = append(out, *v.chart)
	}
	return out
}

// grantWaiting is the error a Create that must wait ends with. CreateWithResult turns it into "nothing was
// requested, look again soon", with the conditions; it is never an install failure.
type grantWaiting struct {
	verdict *grantVerdict
}

func (w *grantWaiting) Error() string {
	return "not installing until core-provider grants the RBAC the chart needs: " + w.verdict.message
}

// grantInputs are what the digest is computed from this pass: the eight inputs of the contract page, each
// read from the object it names. The chart is the one this controller renders, which for the controller of the
// definition's current version is spec.chart.
func (h *handler) grantInputs(mg *unstructured.Unstructured, pkg *archive.Info, releaseName string) rbacgrant.Inputs {
	in := rbacgrant.Inputs{
		CompositionUID:        string(mg.GetUID()),
		CompositionGeneration: mg.GetGeneration(),
		ReleaseName:           releaseName,
	}
	if pkg != nil {
		in.ChartURL, in.ChartVersion, in.ChartDigest = pkg.URL, pkg.Version, pkg.ChartDigest
		if pkg.CompositionDefinitionInfo != nil {
			in.DefinitionUID = string(pkg.CompositionDefinitionInfo.UID)
			in.DefinitionGeneration = pkg.CompositionDefinitionInfo.Generation
		}
	}
	return in
}

// readMarker is the ONE uncached GET of a pass: the ClusterRole "<release>-krateo-rbac". An error that is
// not NotFound is returned, never read as "absent": a marker that could not be read is not a missing grant.
func readMarker(ctx context.Context, dyn dynamic.Interface, releaseName string) (rbacgrant.Marker, error) {
	cr, err := dyn.Resource(grantClusterRoleGVR).Get(ctx, releaseName+rbacgrant.MarkerClusterRoleSuffix, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return rbacgrant.Marker{}, nil
	}
	if err != nil {
		return rbacgrant.Marker{}, fmt.Errorf("reading the grant marker on ClusterRole %s%s: %w", releaseName, rbacgrant.MarkerClusterRoleSuffix, err)
	}
	ann := cr.GetAnnotations()
	return rbacgrant.Marker{
		Found:   true,
		State:   ann[rbacgrant.AnnotationGrantState],
		Digest:  ann[rbacgrant.AnnotationGrantDigest],
		Message: ann[rbacgrant.AnnotationGrantMessage],
	}, nil
}

// readHeartbeat reads the granter's Lease. NotFound is a granter that never ran; any other error is returned,
// because a heartbeat that could not be read says nothing about the granter.
func readHeartbeat(ctx context.Context, dyn dynamic.Interface, namespace string) (rbacgrant.Heartbeat, error) {
	l, err := dyn.Resource(grantLeaseGVR).Namespace(namespace).Get(ctx, rbacgrant.HeartbeatLeaseName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return rbacgrant.Heartbeat{}, nil
	}
	if err != nil {
		return rbacgrant.Heartbeat{}, fmt.Errorf("reading the granter's heartbeat Lease %s/%s: %w", namespace, rbacgrant.HeartbeatLeaseName, err)
	}
	hb := rbacgrant.Heartbeat{Found: true}
	if s, _, _ := unstructured.NestedString(l.Object, "spec", "renewTime"); s != "" {
		if t, perr := time.Parse(time.RFC3339Nano, s); perr == nil {
			hb.RenewTime = t
		}
	}
	if d, found, _ := unstructured.NestedInt64(l.Object, "spec", "leaseDurationSeconds"); found && d > 0 {
		hb.Duration = time.Duration(d) * time.Second
	}
	return hb, nil
}

// grantPendingSince is when this composition was first not granted: the transition of the stored
// RBACComplete=Unknown condition while it reads GrantPending or GrantorUnavailable. The anchor is on the
// object, so a controller restart does not restart the window. Zero: there is none (the first such pass).
func grantPendingSince(mg *unstructured.Unstructured) time.Time {
	for _, c := range conditionsOn(mg, ConditionTypeRBACComplete) {
		if c.Status == metav1.ConditionUnknown &&
			(c.Reason == conditionreason.ReasonRBACGrantPending || c.Reason == conditionreason.ReasonRBACGrantorUnavailable) {
			return c.LastTransitionTime.Time
		}
	}
	return time.Time{}
}

// keepReadyWhileGrantorAway is the #577 grace, applied to a grant that is not there: a composition that is
// already Ready (a stored Ready=True) keeps it for inspectorUnreachableGrace from when the grant first went
// missing, because the grants in place still work. It is keepReadyWithin, the same rule and the same
// constant as keepReadyWhileInspectorUnreachable, with the grant's own anchor.
func keepReadyWhileGrantorAway(mg *unstructured.Unstructured, anchor, now time.Time) bool {
	ready := conditionsOn(mg, condition.TypeReady)
	if len(ready) != 1 || ready[0].Status != metav1.ConditionTrue {
		return false
	}
	keep, _ := keepReadyWithin(mg, anchor, now)
	return keep
}

// checkGrant reads the marker (and, only when it is not decisive, the heartbeat) and says what this pass does.
// The returned error is a marker or heartbeat that could not be read: the pass must fail, not install.
func (h *handler) checkGrant(ctx context.Context, mg *unstructured.Unstructured, pkg *archive.Info, dyn dynamic.Interface, releaseName string) (*grantVerdict, error) {
	expected := rbacgrant.Digest(h.grantInputs(mg, pkg, releaseName))
	marker, err := readMarker(ctx, dyn, releaseName)
	if err != nil {
		return nil, err
	}
	now := h.grant.now()
	since := grantPendingSince(mg)
	d := rbacgrant.Decide(marker, rbacgrant.Heartbeat{}, expected, now, since)
	if d.Outcome != rbacgrant.Proceed && d.Outcome != rbacgrant.Refused {
		hb, herr := readHeartbeat(ctx, dyn, h.grant.leaseNamespace)
		if herr != nil {
			return nil, herr
		}
		d = rbacgrant.Decide(marker, hb, expected, now, since)
	}
	anchor := since
	if anchor.IsZero() {
		anchor = now
	}
	v := &grantVerdict{outcome: d.Outcome, message: d.Message}
	switch d.Outcome {
	case rbacgrant.Proceed:
		v.rbac = conditionreason.RBACApplied.WithMessage(d.Message)
	case rbacgrant.Refused:
		v.rbac = conditionreason.RBACGrantRefused.WithMessage(d.Message)
		u := conditionreason.Unavailable.WithMessage(d.Message)
		v.ready = &u
	case rbacgrant.Pending, rbacgrant.Unavailable:
		v.recheck = grantPendingRecheck
		v.rbac = conditionreason.RBACGrantPending.WithMessage(d.Message)
		if d.Outcome == rbacgrant.Unavailable {
			v.recheck = grantUnavailableRecheck
			v.rbac = conditionreason.RBACGrantorUnavailable.WithMessage(d.Message)
		}
		if !keepReadyWhileGrantorAway(mg, anchor, now) {
			// A composition that was Ready is running: Unknown/GrantNotSettled, not "setting up".
			// One that never was stays Creating.
			c := conditionreason.Creating.WithMessage(d.Message)
			if hasReadyTrue(mg) {
				c = conditionreason.GrantNotSettled.WithMessage(fmt.Sprintf("%s (not settled since %s)", d.Message, anchor.UTC().Format(time.RFC3339)))
			}
			v.ready = &c
		}
	}
	if v.outcome != rbacgrant.Proceed && !chartRenderableIsFalse(mg) {
		c := conditionreason.ChartGrantNotSettled.WithMessage("the chart is rendered by core-provider's granter and no matching grant is in place: " + d.Message)
		v.chart = &c
	}
	return v, nil
}

// hasReadyTrue reports a stored Ready=True: the composition was Ready.
func hasReadyTrue(mg *unstructured.Unstructured) bool {
	ready := conditionsOn(mg, condition.TypeReady)
	return len(ready) == 1 && ready[0].Status == metav1.ConditionTrue
}

// readyBeforePass reports whether the composition was Ready before this pass: the stored Ready is
// True, or False with reason Degraded (so a Degraded composition stays Degraded across passes). Take
// it at the TOP of a phase: later in the pass Ready may already have been rewritten (for example
// HelmOperationInProgress before an upgrade), and a once-Ready composition would read as never Ready.
func readyBeforePass(mg *unstructured.Unstructured) bool {
	ready := conditionsOn(mg, condition.TypeReady)
	if len(ready) != 1 {
		return false
	}
	return ready[0].Status == metav1.ConditionTrue ||
		(ready[0].Status == metav1.ConditionFalse && ready[0].Reason == conditionreason.ReasonDegraded)
}

// chartRenderableIsFalse reports a stored ChartRenderable=False: a finding about the chart, kept.
func chartRenderableIsFalse(mg *unstructured.Unstructured) bool {
	for _, c := range conditionsOn(mg, ConditionTypeChartRenderable) {
		if c.Status == metav1.ConditionFalse {
			return true
		}
	}
	return false
}

// settleOnGrant is the wait path's replacement for applyDerivedRBAC: it checks the grant, records the
// RBACComplete the outcome reads as on mg, and returns the verdict. It writes no RBAC object.
func (h *handler) settleOnGrant(ctx context.Context, mg *unstructured.Unstructured, pkg *archive.Info, dyn dynamic.Interface, releaseName string) (*grantVerdict, error) {
	v, err := h.checkGrant(ctx, mg, pkg, dyn, releaseName)
	if err != nil {
		return nil, err
	}
	setRBACCompleteCondition(ctx, mg, v.rbac)
	if v.outcome == rbacgrant.Proceed {
		// ChartRenderable is written where chart-inspector is asked (generateDerivedRBAC), and in wait mode
		// the controller does not ask: the grantor does. A matching Granted marker means the grantor
		// rendered this chart and derived its RBAC, so the controller reports the render as succeeded, as
		// the self-grant path does. Without this the condition would never be written with the flag on.
		// A refusal or a wait says nothing about renderability; the grantor's message reaches the user
		// through RBACComplete (GrantRefused).
		markChartRenderable(ctx, mg)
	} else if v.chart != nil {
		_ = unstructuredtools.SetConditions(mg, *v.chart) // best-effort, like markChartRenderable: a report
	}
	return v, nil
}

// persistAdoptedReleaseName writes the release-name label an ADOPTED release resolved to (#303). The CR has
// no label, so core-provider's granter, which computes the grant from the stored object, could not name
// the release and the controller would wait for a grant nobody can compute. Only here: Create persists the
// label itself, and a labelled CR never reaches this. It is a deliberate exception to "Observe is a pure
// read", taken only with the wait path on (with it off nothing waits on the label, and Observe writes
// exactly what it did).
func persistAdoptedReleaseName(ctx context.Context, mg *unstructured.Unstructured, opts tools.UpdateOptions) (*unstructured.Unstructured, error) {
	updated, err := tools.Update(ctx, mg, opts)
	if err != nil {
		return nil, fmt.Errorf("persisting the adopted release name %q so core-provider can compute the grant: %w", compositionMeta.GetReleaseName(mg), err)
	}
	return updated, nil
}

// observeOnGrant is Observe's wait gate, run once the release is known to exist and before anything is
// applied. done=true: the pass ends here, with obs and err; done=false: the grant is in place, go on.
//
// Pending and GrantorUnavailable end the pass as an ExternalObservation (up to date, so the runtime makes
// no Update call and no helm runs) with the conditions and RecheckAfter, NOT as controller.RequeueAfter:
// RequeueAfter writes no condition at all, and what this pass has to say is the condition. Refused is a
// finding, recorded as the existing derived-RBAC refusals are (failObserveWithCondition).
func (h *handler) observeOnGrant(ctx context.Context, mg *unstructured.Unstructured, pkg *archive.Info, dyn dynamic.Interface, releaseName string, adopted bool, opts tools.UpdateOptions) (_ *unstructured.Unstructured, obs controller.ExternalObservation, done bool, err error) {
	if adopted {
		updated, uerr := persistAdoptedReleaseName(ctx, mg, opts)
		if uerr != nil {
			return mg, controller.ExternalObservation{}, true, uerr
		}
		mg = updated // the stored object: a later status write must carry its resourceVersion
	}
	v, err := h.settleOnGrant(ctx, mg, pkg, dyn, releaseName)
	if err != nil {
		return mg, controller.ExternalObservation{}, true, err
	}
	switch v.outcome {
	case rbacgrant.Proceed:
		return mg, controller.ExternalObservation{}, false, nil
	case rbacgrant.Refused:
		cause := errors.New(v.message)
		return mg, controller.ExternalObservation{}, true, failObserveWithCondition(ctx, mg, *v.ready, cause, opts)
	}
	return mg, controller.ExternalObservation{
		ResourceExists:   true,
		ResourceUpToDate: true,
		RecheckAfter:     v.recheck,
		Conditions:       v.conditions(),
	}, true, nil
}

// createOnGrant is Create's wait gate: nil when the grant is in place, else the error Create returns.
func (h *handler) createOnGrant(ctx context.Context, mg *unstructured.Unstructured, pkg *archive.Info, dyn dynamic.Interface, releaseName string) error {
	v, err := h.settleOnGrant(ctx, mg, pkg, dyn, releaseName)
	if err != nil {
		return err
	}
	switch v.outcome {
	case rbacgrant.Proceed:
		return nil
	case rbacgrant.Refused:
		return &createFailed{err: errors.New(v.message), conds: v.conditions()}
	}
	return &grantWaiting{verdict: v}
}

// waitingCreateResult is CreateWithResult's answer for a Create that is waiting: nothing was requested.
func waitingCreateResult(err error) (controller.CreateResult, bool) {
	var w *grantWaiting
	if !errors.As(err, &w) {
		return controller.CreateResult{}, false
	}
	return controller.CreateResult{
		Requested:    false,
		Reason:       w.Error(),
		RecheckAfter: w.verdict.recheck,
		Conditions:   w.verdict.conditions(),
	}, true
}

// grantGateFor is the gate for the flag: nil when off.
func grantGateFor(wait bool) *grantGate {
	if !wait {
		return nil
	}
	return newGrantGate()
}
