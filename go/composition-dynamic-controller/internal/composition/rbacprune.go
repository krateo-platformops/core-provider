package composition

import (
	"context"
	"fmt"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/metrics"
)

// #814 (#923 phase 2b): stale-rule removal for the derived RBAC, the cdc's half. The decisions are in
// internal/tools/rbac (provenance.go: the same code core-provider's granter carries; prune.go: this
// writer's object I/O). This file holds what only the handler knows: the gates under which a pass may prune,
// and the deployed-digest stamp.

// RBACPruneEnvvar is the switch: off (default), report or on. Any other value is refused at startup.
const RBACPruneEnvvar = "COMPOSITION_CONTROLLER_RBAC_PRUNE"

// The reasons a settle did not run, counted as composition_rbac_prune_total{result="held",reason=...} like
// the holds Plan itself reports.
const (
	pruneGateWaitPath    = "gate_grant_wait" // core-provider's granter owns the RBAC in the wait path
	pruneGateNoRBAC      = "gate_no_rbac_set"
	pruneGateHelmWrote   = "gate_helm_write"
	pruneGateNotDeployed = "gate_not_deployed"
	pruneGateRevision    = "gate_revision_moved"
	pruneGateRetiring    = "gate_retiring"
	pruneGateWithheld    = "gate_update_withheld"
	pruneGateChart       = "gate_chart_mismatch"
	pruneGateUndeleted   = "gate_undeleted_objects"
)

// deployedDigest is the grant digest (core-provider rbacgrant.Digest semantics: the composition's
// generation, its definition, the chart) of the release rel, or "" when rel is not deployed. It is what
// status.rbacDeployedDigest records.
func (h *handler) deployedDigest(mg *unstructured.Unstructured, pkg *archive.Info, releaseName string, rel *helmconfig.Release) string {
	if rel == nil || rel.Status != helmconfig.StatusDeployed || pkg == nil {
		return ""
	}
	return h.grantDigest(mg, pkg, releaseName)
}

// pruneConfig is the installer's prune configuration for one composition, or nil when the mode is off.
func (h *handler) pruneConfig(ctx context.Context, mg *unstructured.Unstructured, pkg *archive.Info, dyn dynamic.Interface, releaseName, ref string) *rbac.PruneConfig {
	if !h.rbacPrune.Computes() {
		return nil
	}
	m := metrics.FromContext(ctx)
	log := xcontext.Logger(ctx)
	return &rbac.PruneConfig{
		Mode:   h.rbacPrune,
		Owner:  mg.GetUID(),
		Ref:    ref,
		Digest: h.grantDigest(mg, pkg, releaseName),
		Liveness: rbac.NewLiveness(dyn, func(group, resource string) (string, error) {
			return servedVersion(h.kubeconfig, group, resource)
		}),
		Remaining:               remainingObjects(h.kubeconfig, releaseName, mg.GetNamespace()),
		ServiceAccountNamespace: h.saNamespace, ServiceAccountName: h.saName,
		Outcome: func(result, reason string, n int) {
			m.AddRBACPrune(ctx, result, reason, n)
			switch result {
			case rbac.OutcomeWouldRemove:
				log.Info("RBAC prune (report): would remove stale rules from a derived role; nothing written",
					"rules", n, "owner", string(mg.GetUID()), "composition", ref)
			case rbac.OutcomeRemoved:
				log.Info("RBAC prune: removed stale rules from a derived role", "rules", n, "owner", string(mg.GetUID()), "composition", ref)
			case rbac.OutcomeHeld:
				log.Debug("RBAC prune held: nothing removed", "reason", reason, "owner", string(mg.GetUID()), "composition", ref)
			}
		},
	}
}

// servedVersion is the version of group that serves resource (rbac.ResolveServedVersion): every composition Kind
// shares one group and serves its own version, so the preferred version is not the answer.
func servedVersion(cfg *rest.Config, group, resource string) (string, error) {
	if cfg == nil {
		return "", fmt.Errorf("no kubeconfig to resolve %q", group)
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return "", err
	}
	return rbac.ResolveServedVersion(dc, group, resource)
}

// pruneInput is what Observe knows at the point it may prune.
type pruneInput struct {
	pkg         *archive.Info
	releaseName string
	// use holds the set this pass computed before helm (use.computed) and the revision it was computed for.
	use *rbacCacheUse
	// rel is the release the reconcile left: reconcileRes.Release.
	rel *helmconfig.Release
	// helmWrote: this pass wrote the release (a reconcile that changed the cluster, a stuck-operation
	// recovery, or an install again).
	helmWrote bool
	retiring  bool
	withheld  bool
	// undeleted: objects this pass meant to delete that are still alive and still in the release
	// (failedIntendedDeletions).
	undeleted int
}

// pruneGate says why this pass must not prune, or "" when every gate holds. ALL must hold:
//   - the cdc applied the RBAC itself this pass (not the wait path) and chart-inspector SUCCEEDED, which is
//     what use.computed being set means;
//   - this pass did no helm write;
//   - the release is deployed and its revision is the one the set was computed for;
//   - the chart the release runs is the chart this controller renders (an older version's controller does
//     not prune against the definition's newer chart) and the controller is not retiring;
//   - the management policy allows update;
//   - every object the render dropped is deleted: until then the release holds it, and deleting it takes the
//     rule that names it, which the computed set no longer has. One the release has forgotten since does not
//     hold the pass: only the rule for it stays (remainingObjects).
func (h *handler) pruneGate(in pruneInput) string {
	switch {
	case h.grant != nil:
		return pruneGateWaitPath
	case in.use == nil || in.use.computed == nil:
		return pruneGateNoRBAC
	case in.helmWrote:
		return pruneGateHelmWrote
	case in.rel == nil || in.rel.Status != helmconfig.StatusDeployed:
		return pruneGateNotDeployed
	case in.rel.Revision != in.use.revision:
		return pruneGateRevision
	case in.retiring:
		return pruneGateRetiring
	case in.withheld:
		return pruneGateWithheld
	case in.undeleted > 0:
		return pruneGateUndeleted
	case in.pkg != nil && in.pkg.Version != "" && installedChartVersion(in.rel) != "" && in.pkg.Version != installedChartVersion(in.rel):
		return pruneGateChart
	case in.pkg != nil && in.pkg.DefinitionVersion != "" && in.pkg.Version != in.pkg.DefinitionVersion:
		// chart-inspector renders the definition's CURRENT chart; this controller runs an older one (#461).
		return pruneGateChart
	}
	return ""
}

// settleDerivedRBAC runs the prune of Observe, behind pruneGate. Nothing here fails the pass: a hold or an
// error is counted and logged, and the next pass tries again.
func (h *handler) settleDerivedRBAC(ctx context.Context, mg *unstructured.Unstructured, dyn dynamic.Interface, in pruneInput) {
	if !h.rbacPrune.Computes() {
		return
	}
	m := metrics.FromContext(ctx)
	if reason := h.pruneGate(in); reason != "" {
		m.AddRBACPrune(ctx, rbac.OutcomeHeld, reason, 1)
		return
	}
	gvr, err := h.pluralizer.GVKtoGVR(mg.GroupVersionKind())
	if err != nil {
		m.AddRBACPrune(ctx, rbac.OutcomeHeld, "gate_no_gvr", 1)
		return
	}
	ref := rbac.CompositionRef(gvr.Group, gvr.Resource, mg.GetNamespace(), mg.GetName())
	inst := rbac.NewRBACInstaller(h.audit.RoleClient(dyn, mg))
	inst.Prune = h.pruneConfig(ctx, mg, in.pkg, dyn, in.releaseName, ref)
	if err := inst.Settle(ctx, in.use.computed); err != nil {
		xcontext.Logger(ctx).Debug("RBAC prune did not complete; nothing further removed this pass", "error", err.Error())
	}
}

// observeDeployedDigest is Observe's stamp: the digest of the release the reconcile left, and nothing when
// the management policy withholds updates (the release then is whatever it was, not what this spec asks).
func observeDeployedDigest(h *handler, mg *unstructured.Unstructured, pkg *archive.Info, releaseName string, rel *helmconfig.Release, updateWithheld bool, withheld string) string {
	if updateWithheld || withheld != "" {
		return ""
	}
	return h.deployedDigest(mg, pkg, releaseName, rel)
}
