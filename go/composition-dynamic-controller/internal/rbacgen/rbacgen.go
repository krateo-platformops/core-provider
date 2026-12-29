package rbacgen

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/krateo-platformops/plumbing/ptr"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
)

type RBACGenInterface interface {
	Generate(ctx context.Context, params Parameters) (*rbac.RBAC, error)
	WithBaseName(string) RBACGenInterface
}

type Parameters struct {
	CompositionName                string                      // The name of the composition. Required.
	CompositionNamespace           string                      // The namespace of the composition. Required.
	CompositionGVR                 schema.GroupVersionResource // The GVR of the composition.
	CompositionDefinitionName      string                      // The name of the composition definition. Required.
	CompositionDefinitionNamespace string                      // The namespace of the composition definition.
	CompositionDefintionGVR        schema.GroupVersionResource // The GVR of the composition definition.

	// RequireChartDigest: the chart is pinned by spec.chart.digest, so chart-inspector must render it by
	// digest. The call is refused, and nothing is sent, when chart-inspector does not say it can
	// (core-provider#846).
	RequireChartDigest bool
}

type RBACGen struct {
	chartInspector chartinspector.ChartInspectorInterface
	baseName       string
	saName         string
	saNamespace    string
}

var _ RBACGenInterface = &RBACGen{}

func NewRBACGen(saName string, saNamespace string, chartInspector chartinspector.ChartInspectorInterface) *RBACGen {
	return &RBACGen{
		chartInspector: chartInspector,
		saName:         saName,
		saNamespace:    saNamespace,
	}
}

func (r *RBACGen) WithBaseName(baseName string) RBACGenInterface {
	r.baseName = baseName
	return r
}

// rbacNameSuffix keeps the RBAC we generate out of the namespace a chart can address.
//
// The generated objects used to be named after the release — which is the composition name. That
// is exactly what Helm's conventional fullname helper produces:
//
//	{{- if contains $name .Release.Name }}{{ .Release.Name }}{{ else }}...
//
// so ANY chart shipping its own Role/RoleBinding under `{{ include "chart.fullname" . }}` collides
// with ours whenever the composition name contains the chart name — the normal case, since a
// composition is usually named after its chart. It is one object with two writers, and Helm wins:
// Role (21) and RoleBinding (23) are applied before workloads like CronJob (34) in InstallOrder, so
// the overwrite is deterministic, not racy.
//
// Both halves were lost. The derived rules were replaced by the chart's, AND the binding's subject
// was rewritten from the cdc's ServiceAccount to the chart's, so the cdc ended up with no link to
// the Role at all. The install then failed on the first kind the STATIC baseline role does not
// already cover — which is how this surfaced as "cronjobs is missing from generated RBAC"
// (krateo-platformops/core-provider#130).
//
// The chart is not at fault: that helper is what `helm create` scaffolds. So the platform moves.
// The suffix has to be something a fullname template cannot produce — a chart would have to be
// NAMED "krateo-rbac" and released under a matching name to collide again.
const rbacNameSuffix = "-krateo-rbac"

// rbacName is the name of every RBAC object we generate for this composition.
func (r *RBACGen) rbacName() string {
	return r.baseName + rbacNameSuffix
}

func (r *RBACGen) Generate(ctx context.Context, params Parameters) (*rbac.RBAC, error) {
	resources, err := r.chartInspector.Resources(ctx, chartinspector.Parameters{
		CompositionName:                params.CompositionName,
		CompositionNamespace:           params.CompositionNamespace,
		CompositionGroup:               params.CompositionGVR.Group,
		CompositionVersion:             params.CompositionGVR.Version,
		CompositionResource:            params.CompositionGVR.Resource,
		CompositionDefinitionName:      params.CompositionDefinitionName,
		CompositionDefinitionNamespace: params.CompositionDefinitionNamespace,
		CompositionDefinitionGroup:     params.CompositionDefintionGVR.Group,
		CompositionDefinitionVersion:   params.CompositionDefintionGVR.Version,
		CompositionDefinitionResource:  params.CompositionDefintionGVR.Resource,
		// r.baseName is the resolved release name, set by WithBaseName at the call site. Sent
		// explicitly because chart-inspector cannot read it off the live object on the adoption
		// path, where the label does not exist yet (#329).
		ReleaseName:        r.baseName,
		RequireChartDigest: params.RequireChartDigest,
	})
	if err != nil {
		return nil, fmt.Errorf("getting resources from chart-inspector: %w", err)
	}
	policy := rbac.RBAC{
		ClusterRole:        rbac.InitClusterRole(r.rbacName()),
		ClusterRoleBinding: rbac.InitClusterRoleBinding(r.rbacName(), r.rbacName(), r.saName, r.saNamespace),
		Namespaced:         map[string]rbac.Namespaced{},
		Namespaces:         []*corev1.Namespace{},
	}

	// Derive the rules (derive.go, #923): one unscoped rule per (group, resource, namespace) for collection
	// reads and for create, plus resourceNames-scoped rules for the named observations, one per verb set. Both writers
	// (this one and core-provider's stage-2 granter) run the same derivation.
	obs := make([]observation, 0, len(resources))
	for _, resource := range resources {
		// A NAMED namespace object needs its Namespace created only if the chart RENDERS it, that is if the
		// observation carries the verbs that create it (#1013). A collection lookup of namespaces
		// (Name=="") must NOT — it would create a Namespace named "". A Namespace that is only looked up
		// arrives narrowed to get, list, watch: it yields its read rule below and nothing else, so a chart
		// asking "does this Namespace exist?" neither creates it nor writes this release's name into it.
		if resource.Namespace == "" && resource.Group == "" && resource.Version == "v1" &&
			resource.Resource == "namespaces" && resource.Name != "" && mayCreate(resource.Verbs) {
			policy.Namespaces = append(policy.Namespaces, rbac.CreateNamespace(resource.Name, r.baseName, params.CompositionNamespace))
		}
		obs = append(obs, observation{group: resource.Group, resource: resource.Resource, namespace: resource.Namespace, name: resource.Name, verbs: resource.Verbs})
	}

	for _, d := range deriveRules(obs) {
		if d.key.namespace == "" {
			policy.ClusterRole.Rules = append(policy.ClusterRole.Rules, d.rule)
			continue
		}
		if _, ok := policy.Namespaced[d.key.namespace]; !ok {
			policy.Namespaced[d.key.namespace] = rbac.Namespaced{
				Role:        rbac.InitRole(r.rbacName(), d.key.namespace),
				RoleBinding: rbac.InitRoleBinding(r.rbacName(), r.rbacName(), d.key.namespace, r.saName, r.saNamespace),
			}
		}
		policy.Namespaced[d.key.namespace].Role.Rules = append(policy.Namespaced[d.key.namespace].Role.Rules, d.rule)
	}
	return ptr.To(policy), nil
}

// mayCreate reports whether an observation carries the verbs that create the object: none at all (an
// older chart-inspector, which could not tell a lookup from a rendered object), "*" (the tracer's answer
// for an object the chart renders) or "create".
func mayCreate(verbs []string) bool {
	return len(verbs) == 0 || slices.Contains(verbs, "*") || slices.Contains(verbs, "create")
}
