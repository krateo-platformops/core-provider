package compositiondefinitions

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// CONTROLLER PROFILES (#901). A definition names a cluster-scoped ControllerProfile in
// spec.controller.profile; its settings reach the definition's controller through deploy.DeployOptions.Profile.
//
// A profile that is MISSING or INVALID holds: the controller is not re-rendered, it keeps the settings it
// was last rendered with (status.appliedControllerProfile, written with status.digest), and the
// ControllerProfileResolved condition says why. Rendering the chart's values instead would roll a running
// controller (and, on a Kind tuned for a large chart, drop its memory limit) because of a typo or a
// deletion elsewhere.
//
// FIRST DEPLOY. A definition whose profile is missing the first time its controller is rendered has no
// settings to hold, so the controller is deployed with the chart's values and the condition reports
// NotFound. The alternative, holding the deploy back until the profile exists, would leave the Kind with
// no controller at all, so none of its compositions would reconcile, for a setting that tunes a running
// controller. The condition is the report, and the profile appearing later rolls the controller to it with
// no edit of the definition (the profile watch).

// profileResolution is what one pass found for the definition's profile.
type profileResolution struct {
	// referenced is whether spec.controller.profile is set. When not, there is no condition.
	referenced bool
	// settings is what the controller is rendered with: the profile's, or the held ones, or nil.
	settings *compositiondefinitionsv1alpha1.ControllerProfileApplied
	// condition is ControllerProfileResolved, set only when referenced.
	condition *cdreason.Reason
	message   string
}

func profileName(cr *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if cr.Spec.Controller == nil || cr.Spec.Controller.Profile == nil {
		return ""
	}
	return *cr.Spec.Controller.Profile
}

// resolveControllerProfile reads the definition's profile. A read error other than NotFound is returned:
// "could not read" is not "does not exist", and answering NotFound would be a claim about the cluster.
func resolveControllerProfile(ctx context.Context, rd client.Reader, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (profileResolution, error) {
	name := profileName(cr)
	if name == "" {
		return profileResolution{}, nil
	}
	held := cr.Status.AppliedControllerProfile.DeepCopy()
	heldNote := "the controller keeps its last settings"
	if held == nil {
		heldNote = "no settings were applied yet, so the controller runs with the chart's values"
	}
	var cp compositiondefinitionsv1alpha1.ControllerProfile
	if err := rd.Get(ctx, types.NamespacedName{Name: name}, &cp); err != nil {
		if !apierrors.IsNotFound(err) {
			return profileResolution{}, fmt.Errorf("reading ControllerProfile %s: %w", name, err)
		}
		r := cdreason.ControllerProfileNotFound
		return profileResolution{referenced: true, settings: held, condition: &r,
			message: fmt.Sprintf("no ControllerProfile named %s exists; %s", name, heldNote)}, nil
	}
	if err := cp.Spec.Validate(); err != nil {
		r := cdreason.ControllerProfileInvalid
		return profileResolution{referenced: true, settings: held, condition: &r,
			message: fmt.Sprintf("ControllerProfile %s is invalid: %v; %s", name, err, heldNote)}, nil
	}
	applied := cp.Spec.Applied(name)
	if pool := poolOf(cr); pool != "" {
		if fields := cp.Spec.ProcessWideFields(); len(fields) > 0 {
			r := cdreason.ControllerProfileNotApplicableInPool
			return profileResolution{referenced: true, settings: applied, condition: &r,
				message: fmt.Sprintf("ControllerProfile %s sets %s, which are process-wide and cannot differ per member of pool %s; they are not applied (size the pool in cdc.pool.overrides); reconcile.resyncInterval, a per-member field, still is", name, strings.Join(fields, ", "), pool)}, nil
		}
	}
	r := cdreason.ControllerProfileResolved
	return profileResolution{referenced: true, settings: applied, condition: &r,
		message: fmt.Sprintf("ControllerProfile %s is applied", name)}, nil
}

// recordControllerProfile sets, or removes, the ControllerProfileResolved condition. It is called on every
// Observe, so the condition follows the profile and the definition, not only their changes.
func recordControllerProfile(cr *compositiondefinitionsv1alpha1.CompositionDefinition, res profileResolution) {
	if !res.referenced {
		removeCondition(cr, cdreason.TypeControllerProfileResolved)
		return
	}
	cr.SetConditions(res.condition.WithMessage(res.message))
}

// recordAppliedControllerProfile stores the settings the controller has just been rendered with, so a
// missing or invalid profile can hold them. Not referencing a profile clears it. A held resolution
// stores what it holds, which leaves the record as it was.
func recordAppliedControllerProfile(cr *compositiondefinitionsv1alpha1.CompositionDefinition, res profileResolution) {
	if !res.referenced {
		cr.Status.AppliedControllerProfile = nil
		return
	}
	if !reflect.DeepEqual(cr.Status.AppliedControllerProfile, res.settings) {
		cr.Status.AppliedControllerProfile = res.settings.DeepCopy()
	}
}

// controllerProfileFor resolves the definition's profile for a pass that renders the controller (Create,
// Update): the settings only. The condition is Observe's.
func (e *external) controllerProfileFor(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (profileResolution, error) {
	return resolveControllerProfile(ctx, e.kube, cr)
}

// enqueueForControllerProfile maps a ControllerProfile event to every definition that references it: a
// profile change rolls their controllers, and a profile created after its definition clears NotFound
// without the definition being touched.
func enqueueForControllerProfile(cli client.Reader) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		var list compositiondefinitionsv1alpha1.CompositionDefinitionList
		if err := cli.List(ctx, &list, client.MatchingFields{ControllerProfileIndex: obj.GetName()}); err != nil {
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
		return reqs
	}
}

// ControllerProfileIndex is the cache index on spec.controller.profile.
const ControllerProfileIndex = "spec.controller.profile"

// controllerProfileIndexFunc indexes a definition under the profile it references; none, none.
func controllerProfileIndexFunc(obj client.Object) []string {
	cd, ok := obj.(*compositiondefinitionsv1alpha1.CompositionDefinition)
	if !ok {
		return nil
	}
	if name := profileName(cd); name != "" {
		return []string{name}
	}
	return nil
}
