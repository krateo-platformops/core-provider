package v1alpha1

import (
	"fmt"
	"regexp"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ControllerProfileList is a list of ControllerProfile.
// +kubebuilder:object:root=true
type ControllerProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []ControllerProfile `json:"items"`
}

// A named set of controller settings that definitions can share: helm timeout and history, memory limit and resync interval. A definition uses one by naming it in spec.controller.profile. Every field is optional and what you leave out is inherited: a value set on the definition beats the profile, and the profile beats the installation's default. Changing a profile restarts every controller that uses it.
// ---
// ControllerProfile is a named, cluster-scoped set of composition-controller settings that a
// CompositionDefinition references by name (spec.controller.profile, #901). It carries the settings that
// are chart-wide values today (cdc.helmTimeout, cdc.goMemLimit, cdc.env HELM_MAX_HISTORY, cdc.resyncInterval),
// so one Kind can differ from the rest without a chart edit.
//
// Every field is optional and there are NO defaults: an unset field inherits, so a definition's own
// spec.controller field beats the profile and the profile beats the chart. The shape is closed (a
// misspelt key is refused at admission): there is no env map. A change rolls every controller that
// references it. core-provider reads profiles in the management cluster, also for a remote target.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,categories={krateo,defs,core}
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type ControllerProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The settings this profile applies. Every group and field is optional.
	Spec ControllerProfileSpec `json:"spec,omitempty"`
}

// ControllerProfileSpec is the settings a profile carries. Every group and field is optional.
type ControllerProfileSpec struct {
	// How helm behaves in the controller. These settings apply to the whole controller process, so a definition in a controller pool cannot use them.
	// ---
	// Helm holds the helm settings of the controller.
	// +optional
	Helm *ControllerProfileHelm `json:"helm,omitempty"`

	// Settings of the controller's Go process. They apply to the whole process, so a definition in a controller pool cannot use them.
	// ---
	// Runtime holds the Go runtime settings of the controller's process.
	// +optional
	Runtime *ControllerProfileRuntime `json:"runtime,omitempty"`

	// How the controller reconciles the compositions of the blueprint.
	// ---
	// Reconcile holds how the controller reconciles the Kind's instances.
	// +optional
	Reconcile *ControllerProfileReconcile `json:"reconcile,omitempty"`
}

// ControllerProfileHelm is the profile's helm settings. Both are PROCESS-WIDE in the controller (read
// once from its environment), so a definition in a controller pool is refused them (NotApplicableInPool).
type ControllerProfileHelm struct {
	// How long helm waits for each hook and each resource during an install, upgrade, rollback or uninstall (not for the whole operation), as a duration such as 15m. It must be positive. Default: the installation's value (15m in the chart as shipped).
	// ---
	// Timeout bounds every helm install, upgrade, rollback and uninstall the controller runs, as a Go
	// duration (the chart's cdc.helmTimeout, COMPOSITION_CONTROLLER_HELM_TIMEOUT). helm applies it to each
	// hook and each resource wait, not to the whole operation. Positive.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="timeout must be a positive Go duration such as 15m"
	Timeout *string `json:"timeout,omitempty"`

	// How many helm release revisions the controller keeps, at least 2 because retrying a failed install needs room for the revision it replaces. Default: the installation's value.
	// ---
	// MaxHistory is how many helm release revisions the controller keeps (HELM_MAX_HISTORY). At least 2: a
	// retry of a failed install needs room for the revision it replaces (the controller's retryMaxHistory).
	// +optional
	// +kubebuilder:validation:Minimum=2
	MaxHistory *int32 `json:"maxHistory,omitempty"`
}

// ControllerProfileRuntime is the profile's Go runtime settings. PROCESS-WIDE: refused for a pool member.
type ControllerProfileRuntime struct {
	// The soft memory limit of the controller process (GOMEMLIMIT). Set exactly one of from and size.
	// ---
	// GoMemLimit is the controller's GOMEMLIMIT: exactly one of from and size.
	// +optional
	GoMemLimit *GoMemLimit `json:"goMemLimit,omitempty"`
}

// GoMemLimitFrom names the container resource field GOMEMLIMIT tracks.
// +kubebuilder:validation:Enum=request;limit
type GoMemLimitFrom string

const (
	// GoMemLimitFromRequest tracks the container's memory request.
	GoMemLimitFromRequest GoMemLimitFrom = "request"
	// GoMemLimitFromLimit tracks the container's memory limit.
	GoMemLimitFromLimit GoMemLimitFrom = "limit"
)

// GoMemLimitSizePattern is the Go syntax of a GOMEMLIMIT size: a positive integer and a unit. NOT a
// Kubernetes quantity: 128Mi is refused, because Go's unit is MiB and a mismatch is silently ignored.
const GoMemLimitSizePattern = `^[1-9][0-9]*(B|KiB|MiB|GiB|TiB)$`

var goMemLimitSize = regexp.MustCompile(GoMemLimitSizePattern)

// GoMemLimit is one of from and size, never both and never neither.
// +kubebuilder:validation:XValidation:rule="(has(self.from) ? 1 : 0) + (has(self.size) ? 1 : 0) == 1",message="goMemLimit sets exactly one of from and size"
type GoMemLimit struct {
	// Follow the container's own memory setting, request or limit, so the limit cannot drift from spec.controller.resources. Set this or size, not both.
	// ---
	// From tracks the container's own memory field, so the limit cannot drift from the resources
	// (spec.controller.resources included). Divisor 1, in bytes.
	// +optional
	From *GoMemLimitFrom `json:"from,omitempty"`

	// A fixed limit in Go's own units, such as 384MiB (B, KiB, MiB, GiB or TiB). Kubernetes units such as 128Mi are refused. Set this or from, not both.
	// ---
	// Size is a literal in Go's syntax, such as 384MiB (units B, KiB, MiB, GiB, TiB).
	// +optional
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]*(B|KiB|MiB|GiB|TiB)$`
	Size *string `json:"size,omitempty"`
}

// ControllerProfileReconcile is the profile's reconcile settings.
type ControllerProfileReconcile struct {
	// How often the controller re-checks every composition to correct drift, as a positive duration such as 30m. The same as spec.controller.resyncInterval on a definition, which beats the profile. It applies to pool members too.
	// ---
	// ResyncInterval is how often the controller re-lists and re-observes every instance, as a Go
	// duration: the same field and rules as spec.controller.resyncInterval, which beats it. Per member in a
	// controller pool, so it applies there too.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="resyncInterval must be a positive Go duration such as 30m or 1h"
	ResyncInterval *string `json:"resyncInterval,omitempty"`
}

// ControllerProfileApplied records the profile settings the definition's controller was last rendered
// with (status.appliedControllerProfile). It is what a missing or invalid profile HOLDS: the controller
// keeps these, it is not re-rendered with the chart's values. The profile's own values, before the
// definition's fields are applied over them and before a pool drops the process-wide ones.
type ControllerProfileApplied struct {
	// Name of the profile the settings came from.
	// ---
	// Name of the profile the settings came from.
	Name string `json:"name"`

	// The profile's helm.timeout, if it set one.
	// ---
	// HelmTimeout is the profile's helm.timeout, when it set one.
	// +optional
	HelmTimeout string `json:"helmTimeout,omitempty"`
	// The profile's helm.maxHistory, if it set one.
	// ---
	// HelmMaxHistory is the profile's helm.maxHistory, when it set one.
	// +optional
	HelmMaxHistory int32 `json:"helmMaxHistory,omitempty"`
	// The profile's runtime.goMemLimit.from, if it set one.
	// ---
	// GoMemLimitFrom is the profile's runtime.goMemLimit.from, when it set one.
	// +optional
	GoMemLimitFrom string `json:"goMemLimitFrom,omitempty"`
	// The profile's runtime.goMemLimit.size, if it set one.
	// ---
	// GoMemLimitSize is the profile's runtime.goMemLimit.size, when it set one.
	// +optional
	GoMemLimitSize string `json:"goMemLimitSize,omitempty"`
	// The profile's reconcile.resyncInterval, if it set one.
	// ---
	// ResyncInterval is the profile's reconcile.resyncInterval, when it set one.
	// +optional
	ResyncInterval string `json:"resyncInterval,omitempty"`
}

var goDuration = regexp.MustCompile(`^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`)

func validDuration(field, v string) error {
	d, err := time.ParseDuration(v)
	if err != nil || !goDuration.MatchString(v) || d <= 0 {
		return fmt.Errorf("%s=%q: want a positive Go duration such as 15m", field, v)
	}
	return nil
}

// Validate is the render-time check of a profile: the same rules as the CRD's schema, so a profile the
// apiserver let through (an older CRD, a schema-less path) is still refused before it is rendered.
func (s ControllerProfileSpec) Validate() error {
	if s.Helm != nil {
		if s.Helm.Timeout != nil {
			if err := validDuration("helm.timeout", *s.Helm.Timeout); err != nil {
				return err
			}
		}
		if s.Helm.MaxHistory != nil && *s.Helm.MaxHistory < 2 {
			return fmt.Errorf("helm.maxHistory=%d: want at least 2 (a retry of a failed install needs room for the revision it replaces)", *s.Helm.MaxHistory)
		}
	}
	if s.Runtime != nil && s.Runtime.GoMemLimit != nil {
		g := s.Runtime.GoMemLimit
		switch {
		case g.From != nil && g.Size != nil:
			return fmt.Errorf("runtime.goMemLimit sets both from and size: exactly one")
		case g.From == nil && g.Size == nil:
			return fmt.Errorf("runtime.goMemLimit sets neither from nor size: exactly one")
		case g.From != nil && *g.From != GoMemLimitFromRequest && *g.From != GoMemLimitFromLimit:
			return fmt.Errorf("runtime.goMemLimit.from=%q: want request or limit", *g.From)
		case g.Size != nil && !goMemLimitSize.MatchString(*g.Size):
			return fmt.Errorf("runtime.goMemLimit.size=%q: want a Go size such as 384MiB (units B, KiB, MiB, GiB, TiB), not a Kubernetes quantity such as 128Mi", *g.Size)
		}
	}
	if s.Reconcile != nil && s.Reconcile.ResyncInterval != nil {
		if err := validDuration("reconcile.resyncInterval", *s.Reconcile.ResyncInterval); err != nil {
			return err
		}
	}
	return nil
}

// ProcessWideFields names the fields the profile sets that are process-wide in the controller: a pool
// member shares its process with every other member, so these cannot differ per member.
func (s ControllerProfileSpec) ProcessWideFields() []string {
	var out []string
	if s.Helm != nil && s.Helm.Timeout != nil {
		out = append(out, "helm.timeout")
	}
	if s.Helm != nil && s.Helm.MaxHistory != nil {
		out = append(out, "helm.maxHistory")
	}
	if s.Runtime != nil && s.Runtime.GoMemLimit != nil {
		out = append(out, "runtime.goMemLimit")
	}
	return out
}

// Applied is the record of this spec under name.
func (s ControllerProfileSpec) Applied(name string) *ControllerProfileApplied {
	a := &ControllerProfileApplied{Name: name}
	if s.Helm != nil {
		if s.Helm.Timeout != nil {
			a.HelmTimeout = *s.Helm.Timeout
		}
		if s.Helm.MaxHistory != nil {
			a.HelmMaxHistory = *s.Helm.MaxHistory
		}
	}
	if s.Runtime != nil && s.Runtime.GoMemLimit != nil {
		if s.Runtime.GoMemLimit.From != nil {
			a.GoMemLimitFrom = string(*s.Runtime.GoMemLimit.From)
		}
		if s.Runtime.GoMemLimit.Size != nil {
			a.GoMemLimitSize = *s.Runtime.GoMemLimit.Size
		}
	}
	if s.Reconcile != nil && s.Reconcile.ResyncInterval != nil {
		a.ResyncInterval = *s.Reconcile.ResyncInterval
	}
	return a
}
