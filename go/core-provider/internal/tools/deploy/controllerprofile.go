package deploy

import (
	"strconv"

	definitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
)

// THE CONTROLLER PROFILE AS RENDERED (#901). DeployOptions.Profile is the settings of the ControllerProfile
// a definition references (the profile's own values, or the last ones applied when the profile is missing
// or invalid: the caller decides which). This file decides what of them reaches the controller:
//
//   - precedence: a field set on the definition (spec.controller.resyncInterval) beats the profile, which
//     beats the chart's value (the template's own default, rendered when the value here is unset);
//   - a pool member is rendered only the PER-MEMBER fields. helm.timeout and helm.maxHistory are read once
//     per process from its environment (composition.go helmMaxHistory, helmOperationTimeout) and
//     runtime.goMemLimit is the process's GOMEMLIMIT, so a member, which shares its process with the
//     rest of its pool, cannot differ in them. The caller reports them (NotApplicableInPool); this
//     function is what guarantees they are not applied.

// profileResync is the resync interval the controller is rendered with, "" (unset) when neither the
// definition nor the profile sets one: the chart's cdc.resyncInterval, if any, then applies in the template.
func profileResync(o DeployOptions) string {
	if c := o.Controller; c != nil && c.ResyncInterval != nil {
		return *c.ResyncInterval
	}
	if o.Profile != nil {
		return o.Profile.ResyncInterval
	}
	return ""
}

// processWide is the profile's process-wide settings, or none for a pool member.
func processWide(o DeployOptions) definitionsv1alpha1.ControllerProfileApplied {
	if o.Profile == nil || o.poolMember() {
		return definitionsv1alpha1.ControllerProfileApplied{}
	}
	return *o.Profile
}

// profileGoMemLimit is the value the Deployment template reads as .goMemLimit: request, limit or a
// literal, "" (unset) when the profile sets none or the controller is a pool member's.
func profileGoMemLimit(o DeployOptions) string {
	p := processWide(o)
	if p.GoMemLimitFrom != "" {
		return p.GoMemLimitFrom
	}
	return p.GoMemLimitSize
}

// profileHelmTimeout is the env ConfigMap's .helmTimeout, "" (unset) for the chart's cdc.helmTimeout.
func profileHelmTimeout(o DeployOptions) string { return processWide(o).HelmTimeout }

// profileHelmMaxHistory is the env ConfigMap's .helmMaxHistory, "" (unset) for the chart's HELM_MAX_HISTORY
// (cdc.env), or the controller's own default when the chart sets none.
func profileHelmMaxHistory(o DeployOptions) string {
	if n := processWide(o).HelmMaxHistory; n > 0 {
		return strconv.Itoa(int(n))
	}
	return unset
}
