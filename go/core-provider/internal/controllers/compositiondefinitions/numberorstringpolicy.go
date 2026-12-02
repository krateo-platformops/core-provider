package compositiondefinitions

import (
	"context"
	"fmt"
	"strings"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	crdclient "github.com/krateo-platformops/core-provider/internal/tools/crd"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"github.com/krateo-platformops/core-provider/internal/tools/policy"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// policyAPIUnavailable reports whether err says the ValidatingAdmissionPolicy API cannot be used from
// here: core-provider is not allowed to (an older chart's ClusterRole, or a remote target's RBAC), or
// the cluster does not serve it. The policy is a separate enforcement layer: that must never stop a
// definition from being generated, deployed or Ready, so it is reported (the condition, a log line)
// and not returned as a reconcile failure.
func policyAPIUnavailable(err error) bool {
	return apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || apierrors.IsNotFound(err) || meta.IsNoMatchError(err)
}

// policyAPINeeds names the permission, the way an operator reads it.
const policyAPINeeds = "get, list, watch, create, update and delete on validatingadmissionpolicies and validatingadmissionpolicybindings in admissionregistration.k8s.io"

// unreachableMessage is the NotChecked message when the policy API cannot be read.
func unreachableMessage(err error, spec policy.NumberOrStringSpec, fields int) string {
	if fields == 0 {
		return fmt.Sprintf("the schema has no number|string field, but core-provider could not check for a stale admission policy %s (it needs %s): %v",
			policy.NumberOrStringPolicyName(spec.CRDName, spec.Version), policyAPINeeds, err)
	}
	return fmt.Sprintf("core-provider cannot use the ValidatingAdmissionPolicy API (it needs %s), so the admission policy for the %d number|string field(s) of %s is not checked and those fields accept any value until it can: %v",
		policyAPINeeds, fields, spec.Version, err)
}

// The ValidatingAdmissionPolicy of a CRD version's number|string fields (#776), and what the
// CompositionDefinition says about it. The mechanism is internal/tools/policy/numberorstring.go.

// numberOrStringSpec is what the policy of gvr's version must be for specSchema, the chart's
// authored spec schema. The paths come from crdutils.NumberOrStringPaths, the walk that goes with the
// one that untypes the fields.
func numberOrStringSpec(specSchema []byte, gvr schema.GroupVersionResource) (policy.NumberOrStringSpec, []string, error) {
	actions, err := policy.ActionsFromEnv()
	if err != nil {
		return policy.NumberOrStringSpec{}, nil, err
	}
	paths, skipped := crdutils.NumberOrStringPaths(specSchema)
	return policy.NumberOrStringSpec{
		CRDName:  gvr.Resource + "." + gvr.Group,
		Group:    gvr.Group,
		Version:  gvr.Version,
		Resource: gvr.Resource,
		Paths:    paths,
		Actions:  actions,
	}, skipped, nil
}

// skippedNote says which number|string fields are untyped and not policed because the policy cannot name
// where they are (inside a oneOf, a not, patternProperties ...), "" when there are none. Never silent: it goes into the condition's message and
// the log.
func skippedNote(skipped []string) string {
	if len(skipped) == 0 {
		return ""
	}
	return fmt.Sprintf("%d field(s) accept any value because the policy cannot name where they are: %s",
		len(skipped), strings.Join(skipped, ", "))
}

// ensureNumberOrStringPolicy creates, replaces or removes the policy of gvr's version, then removes
// the policies of versions the live CRD no longer carries. It runs after the CRD is applied, in the
// cluster the compositions live in (e.kube).
func (e *external) ensureNumberOrStringPolicy(ctx context.Context, specSchema []byte, gvr schema.GroupVersionResource) error {
	spec, skipped, err := numberOrStringSpec(specSchema, gvr)
	if err != nil {
		return err
	}
	if note := skippedNote(skipped); note != "" {
		e.log.Info("Some number|string fields are not policed", "crd", spec.CRDName, "version", spec.Version, "detail", note)
	}
	if err := policy.EnsureNumberOrString(ctx, e.kube, spec); err != nil {
		// The policy is a separate layer from the CRD. A policy API this core-provider may not use
		// (an older chart's ClusterRole) or the cluster does not serve must not fail a definition that
		// has no number|string field, nor one that has: the next Observe says so on its condition.
		if policyAPIUnavailable(err) {
			e.log.Info("The number|string admission policy was not written", "crd", spec.CRDName, "version", spec.Version,
				"needs", policyAPINeeds, "error", err.Error())
			return nil
		}
		if len(spec.Paths) == 0 {
			// Only a stale-policy cleanup failed: retried on the next pass, never fatal.
			e.log.Info("The stale number|string admission policy was not removed", "crd", spec.CRDName, "version", spec.Version, "error", err.Error())
			return nil
		}
		return fmt.Errorf("number|string admission policy: %w", err)
	}
	live, err := crdclient.Get(ctx, e.kube, gvr.GroupResource())
	if err != nil || live == nil {
		return nil // a CRD that cannot be read is not evidence that its versions are gone
	}
	keep := map[string]bool{}
	for _, v := range live.Spec.Versions {
		keep[v.Name] = true
	}
	if err := policy.SweepNumberOrString(ctx, e.kube, spec.CRDName, keep); err != nil {
		// Best effort, retried on every Update: a leftover policy of a version that is gone matches nothing.
		e.log.Info("The number|string admission policy sweep failed", "crd", spec.CRDName, "error", err.Error())
	}
	return nil
}

// removeNumberOrStringPolicies deletes every policy of gvr's CRD, for a definition whose delete
// removed the CRD.
func (e *external) removeNumberOrStringPolicies(ctx context.Context, gvr schema.GroupVersionResource) error {
	err := policy.DeleteNumberOrStringCRD(ctx, e.kube, gvr.Resource+"."+gvr.Group)
	if err != nil && policyAPIUnavailable(err) {
		// An older chart's ClusterRole (no verbs on the policy API) must not make a definition undeletable.
		e.log.Info("The number|string admission policies were not removed", "crd", gvr.Resource+"."+gvr.Group,
			"needs", policyAPINeeds, "error", err.Error())
		return nil
	}
	return err
}

// observeNumberOrStringPolicy sets the NumberOrStringPolicyChecked condition and reports whether the
// policy needs writing. The condition is absent for a definition that never had such a field.
func (e *external) observeNumberOrStringPolicy(ctx context.Context, cr *v1alpha1.CompositionDefinition, specSchema []byte, gvr schema.GroupVersionResource) (needsWrite bool, err error) {
	spec, skipped, err := numberOrStringSpec(specSchema, gvr)
	if err != nil {
		return false, err
	}
	note := skippedNote(skipped)
	had := cr.GetCondition(cdreason.TypeNumberOrStringPolicyChecked).Reason != ""
	inSync, err := policy.NumberOrStringInSync(ctx, e.kube, spec)
	if err != nil {
		// NEVER an Observe failure: the policy is a separate enforcement layer and Ready is governed by the
		// CRD. A definition with no number|string field says nothing unless it already carries the
		// condition or has fields it cannot police; one with fields says what is missing, on its
		// condition, and asks for no write it could not make.
		e.log.Info("Could not read the number|string admission policy", "crd", spec.CRDName, "version", spec.Version,
			"fields", len(spec.Paths), "needs", policyAPINeeds, "error", err.Error())
		if len(spec.Paths) > 0 || had || note != "" {
			cr.SetConditions(cdreason.NumberOrStringPolicyNotChecked.WithMessage(unreachableMessage(err, spec, len(spec.Paths))))
		}
		return false, nil
	}
	if len(spec.Paths) == 0 {
		switch {
		case note != "":
			cr.SetConditions(cdreason.NumberOrStringPolicyChecked.WithMessage("no number|string field is policed; " + note))
		case had:
			cr.SetConditions(cdreason.NumberOrStringPolicyChecked.WithMessage("the schema has no number|string field"))
		}
		return !inSync, nil
	}
	cr.SetConditions(numberOrStringPolicyCondition(ctx, e, spec, inSync, note))
	return !inSync, nil
}

func numberOrStringPolicyCondition(ctx context.Context, e *external, spec policy.NumberOrStringSpec, inSync bool, note string) rtv1.Condition {
	if !inSync {
		return cdreason.NumberOrStringPolicyNotChecked.WithMessage(fmt.Sprintf(
			"the admission policy %s is missing or out of date for the %d number|string field(s) of %s; it is written on the next Update",
			policy.NumberOrStringPolicyName(spec.CRDName, spec.Version), len(spec.Paths), spec.Version))
	}
	warnings, err := policy.TypeCheckWarnings(ctx, e.kube, spec.CRDName, spec.Version)
	if err != nil {
		return cdreason.NumberOrStringPolicyNotChecked.WithMessage("the policy's type-check status could not be read: " + err.Error())
	}
	if len(warnings) > 0 {
		return cdreason.NumberOrStringPolicyTypeCheckFailed.WithMessage(fmt.Sprintf(
			"the apiserver's type check of %s reported: %s",
			policy.NumberOrStringPolicyName(spec.CRDName, spec.Version), strings.Join(warnings, "; ")))
	}
	msg := fmt.Sprintf("%s checks %d number|string field(s) of %s (validationActions %s)",
		policy.NumberOrStringPolicyName(spec.CRDName, spec.Version), len(spec.Paths), spec.Version, strings.Join(spec.Actions, ","))
	if note != "" {
		msg += "; " + note
	}
	return cdreason.NumberOrStringPolicyChecked.WithMessage(msg)
}
