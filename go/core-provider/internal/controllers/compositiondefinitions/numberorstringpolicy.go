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
	"k8s.io/apimachinery/pkg/runtime/schema"
)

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
		return fmt.Errorf("number|string admission policy: %w", err)
	}
	live, err := crdclient.Get(ctx, e.kube, gvr.GroupResource())
	if err != nil || live == nil {
		return err // a CRD that cannot be read is not evidence that its versions are gone
	}
	keep := map[string]bool{}
	for _, v := range live.Spec.Versions {
		keep[v.Name] = true
	}
	if err := policy.SweepNumberOrString(ctx, e.kube, spec.CRDName, keep); err != nil {
		return fmt.Errorf("number|string admission policy sweep: %w", err)
	}
	return nil
}

// removeNumberOrStringPolicies deletes every policy of gvr's CRD, for a definition whose delete
// removed the CRD.
func (e *external) removeNumberOrStringPolicies(ctx context.Context, gvr schema.GroupVersionResource) error {
	return policy.DeleteNumberOrStringCRD(ctx, e.kube, gvr.Resource+"."+gvr.Group)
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
	if len(spec.Paths) == 0 {
		inSync, err := policy.NumberOrStringInSync(ctx, e.kube, spec)
		if err != nil {
			return false, err
		}
		switch {
		case note != "":
			cr.SetConditions(cdreason.NumberOrStringPolicyChecked.WithMessage("no number|string field is policed; " + note))
		case had:
			cr.SetConditions(cdreason.NumberOrStringPolicyChecked.WithMessage("the schema has no number|string field"))
		}
		return !inSync, nil
	}
	inSync, err := policy.NumberOrStringInSync(ctx, e.kube, spec)
	if err != nil {
		return false, err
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
