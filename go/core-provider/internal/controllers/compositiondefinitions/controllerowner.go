package compositiondefinitions

import (
	"context"
	"fmt"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"strings"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/status"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	contexttools "github.com/krateo-platformops/core-provider/internal/tools/context"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery/cached/memory"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlevent "sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// One composition-dynamic-controller per generated Kind+version, however many definitions point
// at it.
//
// The controller is unscoped: it is started with -group/-version/-resource only and watches every
// instance carrying that version's label, cluster-wide. Its cluster-scoped RBAC
// ({resource}-{apiVersion} ClusterRole/ClusterRoleBinding, and the apiRef RBAC) carries no
// namespace in its name. So when two LOCAL definitions in different namespaces target the same
// Kind+version — which is what moving a live definition to another namespace looks like halfway
// through — each used to deploy its own controller, both reconciled the same instances, the
// shared ClusterRoleBinding named whichever ServiceAccount deployed last (so each definition's
// Lookup digest disagreed with the other's and they redeployed in turn every poll), and deleting
// either one deleted the shared RBAC out from under the other.
//
// The rule now: the OLDEST live local definition on a Kind+version owns the controller (ties
// broken by namespace, then name, so every reconcile of every definition elects the same one).
// The others are followers: they deploy nothing, retire any controller they deployed before this
// rule existed, and keep their status current so the delete path's reference counting sees them.
// They still migrate their OWN instances between versions; only the CRD and the controller are
// the owner's.
// A definition being deleted never owns, so the next-oldest takes over the moment deletion starts.
//
// creationTimestamp is the sort key on purpose: it is immutable. generation/resourceVersion are
// not ownership signals (core-provider's own migrations are metadata writes and do not move
// generation).
//
// Remote definitions are out of this: a remote target gets a controller dedicated to that
// definition on the spoke, so they neither own nor follow.

// olderDefinition reports whether a sorts before b in the ownership order.
func olderDefinition(a, b *compositiondefinitionsv1alpha1.CompositionDefinition) bool {
	ta, tb := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !ta.Equal(&tb) {
		return ta.Before(&tb)
	}
	if a.GetNamespace() != b.GetNamespace() {
		return a.GetNamespace() < b.GetNamespace()
	}
	return a.GetName() < b.GetName()
}

// oldestLiveLocalSibling returns the oldest definition in cds that is not self, not being deleted
// and not remote, or nil when there is none.
//
// Skipping definitions that are being deleted is load-bearing, not hygiene: with siblings also
// matched on spec (targetsVersion), two same-chart definitions deleted together would otherwise
// each name the other as successor, neither would uninstall, and the instances and CRD would leak
// with no controller. Skipping them, both take the last-definition path, which is right because
// both are going away.
func oldestLiveLocalSibling(self *compositiondefinitionsv1alpha1.CompositionDefinition, cds []compositiondefinitionsv1alpha1.CompositionDefinition) *compositiondefinitionsv1alpha1.CompositionDefinition {
	var oldest *compositiondefinitionsv1alpha1.CompositionDefinition
	for i := range cds {
		cd := &cds[i]
		if cd.GetName() == self.GetName() && cd.GetNamespace() == self.GetNamespace() {
			continue
		}
		if cd.GetDeletionTimestamp() != nil || clusterkube.IsRemote(cd.Spec.Deploy) {
			continue
		}
		if oldest == nil || olderDefinition(cd, oldest) {
			oldest = cd
		}
	}
	return oldest
}

// electControllerOwner returns the definition that owns the controller self would otherwise
// deploy, or nil when self owns it. cds are the definitions currently targeting that Kind+version.
func electControllerOwner(self *compositiondefinitionsv1alpha1.CompositionDefinition, cds []compositiondefinitionsv1alpha1.CompositionDefinition) *compositiondefinitionsv1alpha1.CompositionDefinition {
	if clusterkube.IsRemote(self.Spec.Deploy) {
		return nil
	}
	if o := oldestLiveLocalSibling(self, cds); o != nil && olderDefinition(o, self) {
		return o
	}
	return nil
}

// ownerReference is status.owner for the elected owner (core-provider#616): the owner's namespace and
// name on a follower, nil when this definition owns its Kind x version (owner == nil, including a
// remote definition, which runs its own controller). A nil result is what clears the field when a
// follower becomes the owner.
func ownerReference(owner *compositiondefinitionsv1alpha1.CompositionDefinition) *compositiondefinitionsv1alpha1.DefinitionReference {
	if owner == nil {
		return nil
	}
	return &compositiondefinitionsv1alpha1.DefinitionReference{Namespace: owner.Namespace, Name: owner.Name}
}

// controllerOwner returns the definition that runs the shared controller for gvk when that is not
// cr; nil means cr owns it (or is remote, and has its own).
func (e *external) controllerOwner(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind) (*compositiondefinitionsv1alpha1.CompositionDefinition, error) {
	if clusterkube.IsRemote(cr.Spec.Deploy) {
		return nil, nil
	}
	cds, err := getters.GetCompositionDefinitionsWithVersion(ctx, e.mgmt, gvk)
	if err != nil {
		return nil, fmt.Errorf("error listing CompositionDefinitions on %s: %w", gvk.String(), err)
	}
	return electControllerOwner(cr, cds), nil
}

// chartRef is the part of a chart reference that decides the generated Kind+version: two
// definitions with equal chartRefs generate the same CRD version by construction, whether or not
// either has reconciled yet.
type chartRef struct{ url, repo, version string }

func chartRefOf(c *compositiondefinitionsv1alpha1.ChartInfo) chartRef {
	if c == nil {
		return chartRef{}
	}
	return chartRef{url: c.Url, repo: c.Repo, version: c.Version}
}

func chartRefOfProps(c *compositiondefinitionsv1alpha1.ChartInfoProps) chartRef {
	if c == nil {
		return chartRef{}
	}
	return chartRef{url: c.Url, repo: c.Repo, version: c.Version}
}

// targetsVersion reports whether cd targets gvk: either its status says so, or — before it has
// reconciled even once — its spec names the very chart (chart) that generates gvk.
//
// The second clause is what a helm upgrade that moves a definition needs. It creates the new
// definition and deletes the old one within a second, and the old one's Delete can run before
// core-provider has observed the new one at all. Matching on status alone, the new definition
// was invisible there, the delete took the last-definition path, and it uninstalled the live
// instances and deleted the CRD (caught by a kind rehearsal of installer 0.3.457).
//
// The race is PRE-EXISTING, not something #203 introduced: before #203 the same delete gated on
// `len(lst) == 1` from GetCompositionDefinitions, which also reads Status.CurrentGVK and was blind
// in the same window. Reverting #203 was never a fix.
//
// Why spec-derived: the clause must not be "simplified" onto another status field.
// Status.CurrentGVK, Status.Managed and Status.Managed.VersionInfo are all written by the same
// first reconcile, so they share the same blind window; adding one as a "second opinion" is one
// signal wearing two hats. The chart reference is in the spec from the moment the object exists.
// It is sound because the generated GVK is a pure function of the chart (chartfs: group fixed,
// version from the chart's version, kind from the chart's name) and no spec field overrides it.
//
// An unreconciled sibling counts, deliberately, whatever keeps it unreconciled. The case that
// decides it is a definition whose first reconcile ERRORS (an unreachable chart, a registry
// hiccup): it stays without a status GVK indefinitely, and that failure must never become the
// reason the Kind's CRD and instances are deleted. A sibling paused with krateo.io/paused is in the
// same state and is treated the same: it still declares the Kind+version, so deleting the other
// definition hands over to it instead of tearing the Kind down. An operator who wants the
// teardown deletes both. (The integration test reaches this state by pausing the new copy.)
//
// It is NOT total. The GVK depends on the chart's name and version, while chartRef also compares
// url and repo, so the same chart served from a different URL (a mirror, a fork, a registry
// migration) generates the same GVK but does not match here. That gap only produces false
// negatives, i.e. the pre-existing behaviour, never a false successor. Don't read chart equality
// as a complete answer to the window.
func targetsVersion(cd *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, chart chartRef) bool {
	if cd.Status.CurrentGVK() == gvk {
		return true
	}
	return chart != (chartRef{}) && chartRefOf(cd.Spec.Chart) == chart
}

// controllerSuccessor returns the live local definition that takes over gvk's controller once cr
// stops running it, or nil when no other definition still needs it. chart is the chart that
// generates gvk (cr's current chart, or the one recorded for an older version), so a successor is
// recognised even before its status is populated.
func (e *external) controllerSuccessor(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, chart chartRef) (*compositiondefinitionsv1alpha1.CompositionDefinition, error) {
	var all compositiondefinitionsv1alpha1.CompositionDefinitionList
	if err := e.mgmt.List(ctx, &all); err != nil {
		return nil, fmt.Errorf("error listing CompositionDefinitions on %s: %w", gvk.String(), err)
	}
	var cds []compositiondefinitionsv1alpha1.CompositionDefinition
	for i := range all.Items {
		if targetsVersion(&all.Items[i], gvk, chart) {
			cds = append(cds, all.Items[i])
		}
	}
	return oldestLiveLocalSibling(cr, cds), nil
}

// kindReferencedElsewhere reports whether a live local definition other than cr still needs the
// generated Kind gk, so cr's delete must leave the shared CRD standing. The second return value
// names who, for the log.
//
// This replaces counting definitions by Status.CurrentGVK on the delete path (#214). The two gates
// in front of that teardown disagreed about SCOPE: controllerSuccessor is version-specific and —
// since #212 — spec-aware, while the CRD gate was Kind-wide and status-only. So a sibling on a
// DIFFERENT version of the same Kind that had not reconciled yet was invisible to both: the
// successor lookup rejected it on version, the Kind count never saw it at all, and the delete
// removed the shared CRD. Deleting a CRD deletes EVERY version's instances of that Kind, including
// the sibling's, so this is the most destructive act on the path and had the weakest gate.
//
// A sibling with no status is judged in three steps, cheapest and most certain first.
//
//  1. chartsOfKind (#216) gives the url+repo of every chart KNOWN to generate gk, gathered from
//     the status of definitions that have served it. The version is excluded, so this is a
//     Kind-level chart identity — if the sibling's spec names one of those charts it is on this
//     Kind, decided from data already in hand with no fetch at all.
//  2. Otherwise resolve the sibling's chart to the GVK it generates, with the very functions
//     Delete used on cr's own (ChartInfoFromSpec + ChartGroupVersionKind). Exact, and it also
//     catches the same chart served from a mirror, which step 1 cannot see.
//  3. If that chart cannot be read, hold ONLY when the known set is empty — see below.
//
// Nothing is fetched for a sibling that HAS a status GVK: it has already told us its Kind, which
// keeps the cost at zero fetches normally and one during a hand-over, not one per definition
// (83 of them on krateo-057).
//
// Step 3 is bounded, and the bound is the point. An unresolvable chart must hold, because a
// definition whose chart cannot be read is precisely the definition whose first reconcile is
// failing, and that failure must never become the reason a Kind's CRD and every instance of it
// are deleted — the rule targetsVersion states for the version gate. But holding on EVERY Kind
// for any unreadable definition is not fail-safe, it is a platform-wide off switch: one
// definition with a private chart and no status (krateo-system/github-provider-kog on the demo,
// found in review of #217) would keep every Kind's CRD on the cluster, on every last-definition
// delete, logged only at Debug.
//
// So the hold is confined to the Kinds the unreadable chart could actually be. Step 1 has already
// held it if its chart is a known chart of gk. If gk has known charts and this is not one of
// them, it is a different chart and is skipped. Only when gk has NO known charts — nobody has
// ever reconciled it, so there is no discriminator — is the unreadable chart held against it, and
// that is also the case where deleting the CRD is least justified.
//
// It is NOT total, in one narrow direction acmp also raised: a definition re-pointed at a chart
// with a different NAME changes its Kind in place, and until it reconciles its status still names
// the old Kind, so it is trusted on the old Kind and not consulted about the new one. Pre-existing
// status-only behaviour for that case, false-negative only, and closing it would mean fetching
// every definition's chart on every delete.
func (e *external) kindReferencedElsewhere(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gk schema.GroupKind) (keepReason, error) {
	cds, err := e.liveDefinitions(ctx)
	if err != nil {
		return keepReason{}, err
	}
	return referencesKind(ctx, cr, cds, gk, e.chartGroupKind, localScope)
}

// keepReason says whether the CRD is held and why, as a fixed token rather than prose so a caller
// can branch on it. Every token names POSITIVE evidence that some definition is on this Kind —
// there is deliberately no "could not tell" token, because the gate never holds on ignorance
// alone (see the unreadable-chart case in referencesKind).
type keepReason struct {
	keep bool
	who  string
	why  string // "status" | "spec" | "chart"
}

func (k keepReason) String() string {
	if !k.keep {
		return ""
	}
	return fmt.Sprintf("%s (%s)", k.who, k.why)
}

// chartGroupKind resolves a definition's chart to the Kind it generates, with the same two calls
// Delete uses on cr's own chart.
func (e *external) chartGroupKind(ctx context.Context, c *compositiondefinitionsv1alpha1.ChartInfo, cdNamespace string) (schema.GroupKind, error) {
	pkg, dir, err := chart.ChartInfoFromSpec(ctx, e.mgmtDynamic, c, cdNamespace)
	if err != nil {
		return schema.GroupKind{}, err
	}
	gvk, err := chart.ChartGroupVersionKind(pkg, dir)
	if err != nil {
		return schema.GroupKind{}, err
	}
	return gvk.GroupKind(), nil
}

// kindResolver maps a chart reference to the Kind it generates. Injected so the decision below is
// a pure function of the definitions plus this one lookup.
type kindResolver func(ctx context.Context, c *compositiondefinitionsv1alpha1.ChartInfo, cdNamespace string) (schema.GroupKind, error)

// kindScope says which definitions referencesKind judges. The zero value is the LOCAL rule: only local
// definitions count, because a local CRD is the hub's. A remote definition's CRD is on its spoke, so
// the remote rule (#802) counts only remote definitions, and only those on the same spoke as self.
type kindScope struct {
	remote bool
	// sameSpoke says whether cd deploys to the same cluster as self. It is asked only for a definition
	// already judged to generate the Kind, so a target nobody shares a Kind with is never identified. An
	// error means it could not tell; referencesKind returns it rather than answer, because "could not
	// determine" must never resolve to delete a CRD. Nil for the local scope.
	sameSpoke func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) (bool, error)
}

var localScope = kindScope{}

// confirm turns "cd generates the Kind" into the verdict: the reason when cd is in scope (done), the
// error when that could not be told (done), and not done when cd is on another spoke.
func (s kindScope) confirm(cd *compositiondefinitionsv1alpha1.CompositionDefinition, r keepReason) (keepReason, bool, error) {
	if s.sameSpoke == nil {
		return r, true, nil
	}
	same, err := s.sameSpoke(cd)
	if err != nil {
		return keepReason{}, true, err
	}
	if !same {
		return keepReason{}, false, nil
	}
	return r, true, nil
}

// referencesKind is the decision behind kindReferencedElsewhere, separated from the listing so it
// can be exercised over a definition population directly. resolve is called only for a definition
// with no status GVK whose chart is not already known to generate gk.
func referencesKind(ctx context.Context, self *compositiondefinitionsv1alpha1.CompositionDefinition, cds []compositiondefinitionsv1alpha1.CompositionDefinition, gk schema.GroupKind, resolve kindResolver, scope kindScope) (keepReason, error) {
	// Built over every definition, self included: self is being deleted but it does generate gk,
	// so its own chart belongs in the Kind's identity — that is what recognises an unreconciled
	// sibling carrying the same chart at another version.
	known := chartsOfKind(cds, gk)
	if c := self.Spec.Chart; c != nil && c.Url != "" {
		known[chartRef{url: c.Url, repo: c.Repo}] = true
	}

	for i := range cds {
		cd := &cds[i]
		if cd.GetName() == self.GetName() && cd.GetNamespace() == self.GetNamespace() {
			continue
		}
		// A definition already terminating is going away too, so it is not a reason to keep the
		// Kind — the same exclusion oldestLiveLocalSibling makes, and for the same reason: two
		// definitions deleted together must not each cite the other and leak the CRD. A definition of
		// the other deployment kind is never in scope: a local CRD is the hub's, a remote one is on a
		// spoke, and they are different CRDs (kindScope).
		if cd.GetDeletionTimestamp() != nil || clusterkube.IsRemote(cd.Spec.Deploy) != scope.remote {
			continue
		}
		who := cd.GetNamespace() + "/" + cd.GetName()

		if sgvk := cd.Status.CurrentGVK(); sgvk.Kind != "" {
			if sgvk.GroupKind() == gk {
				if r, done, err := scope.confirm(cd, keepReason{keep: true, who: who, why: "status"}); done {
					return r, err
				}
			}
			continue
		}

		// No status. Its spec naming a chart already known to generate gk settles it without a
		// fetch, and keeps working when that chart cannot be read at all.
		if specOfKind(cd, known) {
			if r, done, err := scope.confirm(cd, keepReason{keep: true, who: who, why: "spec"}); done {
				return r, err
			}
			continue
		}

		cgk, err := resolve(ctx, cd.Spec.Chart, cd.GetNamespace())
		if err != nil {
			// Unreadable, and specOfKind above already said its chart is not one of gk's. gk
			// always HAS a known chart — self's own, added above, since self generates gk — so
			// there is always a discriminator here and it has already answered: a different
			// chart. Skip it.
			//
			// Holding instead is what #217 did first, and it is not fail-safe but a platform-wide
			// off switch: one definition with a private chart and no status
			// (krateo-system/github-provider-kog on the demo) would keep EVERY Kind's CRD on the
			// cluster, on every last-definition delete, logged only at Debug. A gate that never
			// says no is not a gate.
			//
			// The residual is narrow and real: the same chart served from a MIRROR has an unknown
			// url, so an unreadable+unreconciled+mirrored sibling is missed and its CRD can go.
			// That needs all three at once, and it is the same mirror gap specOfKind and
			// targetsVersion already document. Preferred over freezing teardown fleet-wide.
			// Info, not Debug: an unreadable chart means a definition whose first reconcile is
			// failing, and it is the one thing here an operator may need to act on (acmp, #217).
			contexttools.LoggerFromCtx(ctx, logging.NewNopLogger()).Info(
				"CRD gate: sibling chart unreadable and not a known chart of this Kind; not holding",
				"definition", who, "kind", gk.String(), "error", err.Error())
			continue
		}
		if cgk == gk {
			if r, done, err := scope.confirm(cd, keepReason{keep: true, who: who, why: "chart"}); done {
				return r, err
			}
		}
	}
	return keepReason{}, nil
}

// controllerDeployedIn reports whether namespace holds a controller for gvr: its own Deployment, or, in
// the management namespace, a pool that runs it or has not finished draining it.
func (e *external) controllerDeployedIn(ctx context.Context, namespace string, gvr schema.GroupVersionResource) (bool, error) {
	var dep appsv1.Deployment
	err := e.kube.Get(ctx, deploy.ControllerDeploymentKey(namespace, gvr), &dep)
	if apierrors.IsNotFound(err) {
		if namespace != ManagementNamespace || e.remote {
			return false, nil
		}
		return e.runsInPool(ctx, namespace, gvr)
	}
	if err != nil {
		return false, fmt.Errorf("error looking up controller deployment for %s in %s: %w", gvr.String(), namespace, err)
	}
	return true, nil
}

// handOverController removes the controller cr deployed for gvr in its own namespace while
// another definition (successor) keeps the Kind+version alive: only the objects in cr's namespace
// go, the shared cluster-scoped RBAC stays for the successor's controller, and every derived
// binding naming cr's controller ServiceAccount is repointed at the successor's, which has the
// same name in the successor's namespace.
//
// Instances are never touched, and the CRD is never deleted. Two definitions in the SAME namespace
// share every controller object by name, so there is nothing of cr's own to remove and nothing to
// rebind: the successor's next deploy rewrites them.
func (e *external) handOverController(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, chartInfo *compositiondefinitionsv1alpha1.ChartInfo, gvr schema.GroupVersionResource, successor *compositiondefinitionsv1alpha1.CompositionDefinition, log logging.Logger) error {
	// #313. The question was always "do the two share a controller PLACEMENT?". Before #313 that was
	// the same as sharing a namespace; now every local definition's controller lives in the
	// management namespace, so a hand-over moves nothing. The one thing cr can still own alone is a
	// LEGACY pre-#313 copy in its own namespace, and only when its successor is elsewhere (in the same
	// namespace that copy is shared, and the successor's relocation removes it).
	if sharePlacement(cr, successor) {
		legacy := ownLegacyPlacement(cr, successor)
		if legacy == "" {
			log.Debug("Composition controller stays: the next owner shares its placement",
				"gvr", gvr.String(), "to", successor.Namespace+"/"+successor.Name, "placement", controllerNamespace(cr))
			return nil
		}
		if present, err := e.controllerDeployedIn(ctx, legacy, gvr); err != nil || !present {
			return err
		}
		opts := e.retiredUndeployOptions(cr, chartInfo, gvr, legacy)
		opts.KeepShared = true
		if err := deploy.Undeploy(ctx, e.kube, opts); err != nil {
			return fmt.Errorf("error removing the legacy %s controller from %s on hand-over to %s/%s: %w",
				gvr.String(), legacy, successor.Namespace, successor.Name, err)
		}
		if _, err := deploy.ResubjectDerivedRBAC(ctx, deploy.ResubjectOptions{
			DynamicClient: e.dynamic, Namespace: legacy, NewNamespace: controllerNamespace(successor),
			OldGVR: gvr, NewGVR: gvr,
		}); err != nil {
			return fmt.Errorf("error re-subjecting derived RBAC from %s to %s: %w", legacy, controllerNamespace(successor), err)
		}
		log.Debug("Removed the legacy controller copy on hand-over", "gvr", gvr.String(), "from", legacy)
		return nil
	}
	if err := deploy.Undeploy(ctx, e.kube, deploy.UndeployOptions{
		DiscoveryClient:        memory.NewMemCacheClient(e.client.Discovery()),
		Spec:                   chartInfo,
		KubeClient:             e.kube,
		GVR:                    gvr,
		Namespace:              cr.Namespace,
		DefinitionName:         cr.Name,
		ControllerNamespace:    controllerNamespace(cr),
		SkipCRD:                true,
		KeepShared:             true,
		DynamicClient:          e.dynamic,
		HubDynamicClient:       e.mgmtDynamic,
		RBACFolderPath:         CDCrbacConfigFolder,
		DeploymentTemplatePath: CDCtemplateDeploymentPath,
		ServiceTemplatePath:    ServiceTemplatePath,
		ConfigmapTemplatePath:  CDCtemplateConfigmapPath,
		JsonSchemaTemplatePath: JSONSchemaTemplateConfigmapPath,
		AuthnNamespace:         AuthnNamespace,
	}); err != nil {
		return fmt.Errorf("error handing the %s controller over to %s/%s: %w", gvr.String(), successor.Namespace, successor.Name, err)
	}

	repaired, err := deploy.ResubjectDerivedRBAC(ctx, deploy.ResubjectOptions{
		DynamicClient: e.dynamic,
		Namespace:     controllerNamespace(cr),
		NewNamespace:  controllerNamespace(successor),
		OldGVR:        gvr,
		NewGVR:        gvr,
	})
	if err != nil {
		return fmt.Errorf("error re-subjecting derived RBAC from %s to %s: %w", cr.Namespace, successor.Namespace, err)
	}
	log.Debug("Handed the composition controller over to another definition",
		"gvr", gvr.String(), "to", successor.Namespace+"/"+successor.Name, "rebound", repaired)
	return nil
}

// handedOver reports whether a definition being deleted has finished handing its Kind+version
// over: a live local successor exists and no controller of this definition's own is left in its
// namespace.
//
// Ordering: it can only become true AFTER Delete's handOverController has removed this
// definition's controller (the first Observe of a deletion still finds it, returns "exists", and
// Delete runs), so it never short-circuits the hand-over it depends on.
//
// Same namespace: true at once, with no Delete, by construction. Every controller object is named
// {resource}-{apiVersion} in the definition's namespace, so two definitions there on one version
// share ONE ServiceAccount, Deployment and ConfigMap, and the shared ClusterRoleBinding's subject is
// that same ServiceAccount whichever of them deployed last. Nothing belongs to the leaving
// definition alone, and nothing it could remove would leave the successor's controller without a
// live identity. The successor redeploys its own configuration on its next reconcile (its status
// digest is empty while it follows, so its Observe reports not up to date).
// definitionGone is Observe's decision that a deleting definition's external resource is gone, so
// the reconciler may drop the finalizer. Separated as a truth table because it is the counterpart
// of Delete's keep-the-CRD decision, and #205 was the two disagreeing.
//
// The disagreement: Delete keeps the shared CRD when ANY live definition still needs the Kind
// (kindReferencedElsewhere, Kind-wide and spec-aware since #214), while Observe only reported gone
// when a successor took over this exact Kind+VERSION. A sibling on another version therefore kept
// the CRD standing while Observe went on reporting it as this definition's, the finalizer never
// dropped, and Delete re-ran forever.
//
// That is the same shape as #214 itself — a Kind-wide gate against a version-specific one — and
// #214's fix widened it, because skipCRD became true in strictly more cases. Before it, the
// cross-version case deleted the CRD and the definition terminated cleanly BY DESTROYING IT. The
// better failure, but a new one, and this is where it landed.
//
// ownControllerPresent is what keeps the ordering safe in every branch: it can only be false after
// Delete has removed this definition's controller, so the early return can never short-circuit the
// cleanup it depends on. The first Observe of a deletion still finds the controller, reports
// exists, and Delete runs.
//
// successorSharesNamespace is true at once with no Delete, by construction: two definitions in one
// namespace share every controller object by name, so nothing belongs to the leaving definition
// alone. That shortcut is version-specific and deliberately not extended to the Kind-level branch —
// a sibling on another version has its own {resource}-{version}-named objects, so this definition's
// are genuinely its own and must actually be removed first.
func definitionGone(remote, hasVersionSuccessor, successorSharesNamespace, kindHeldByAnother, ownControllerPresent bool) bool {
	if remote {
		// A remote definition has no version successor (that is a hub controller's hand-over). Its CRD
		// and cdc are on its spoke and go with it, unless another remote definition of the Kind uses
		// the same spoke (#802): then Delete keeps the CRD, and Observe must report gone once this
		// definition's own controller is removed, or Delete would repeat for ever (#205, #719). With
		// nothing else holding the Kind the teardown runs, whatever the hub's accounting says.
		return kindHeldByAnother && !ownControllerPresent
	}
	if hasVersionSuccessor {
		if successorSharesNamespace {
			return true
		}
		return !ownControllerPresent
	}
	if kindHeldByAnother {
		return !ownControllerPresent
	}
	return false
}

// handedOver reports whether a definition being deleted has finished handing over: nothing it owns
// outlives it, so Observe may report the external resource gone and let the finalizer drop.
//
// Asks the same question Delete asks, at both granularities — see definitionGone.
func (e *external) handedOver(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource) (bool, error) {
	remote := clusterkube.IsRemote(cr.Spec.Deploy)
	var successor *compositiondefinitionsv1alpha1.CompositionDefinition
	var err error
	if !remote {
		if successor, err = e.controllerSuccessor(ctx, cr, gvk, chartRefOf(cr.Spec.Chart)); err != nil {
			return false, err
		}
	}

	kindHeld := false
	if remote {
		// #802: the spoke's CRD stays for another remote definition of the Kind on the same cluster,
		// and Delete's gate is this one. "Could not determine" is an error, never "gone".
		keep, kerr := e.remoteKindSharedOnSpoke(ctx, cr, gvk.GroupKind())
		if kerr != nil {
			return false, kerr
		}
		kindHeld = keep.keep
	} else if successor == nil {
		// No successor on this exact version. The CRD may still be standing for another version of
		// the same Kind, in which case it is not this definition's to wait on.
		keep, kerr := e.kindReferencedElsewhere(ctx, cr, gvk.GroupKind())
		if kerr != nil {
			return false, kerr
		}
		kindHeld = keep.keep
	}
	if successor == nil && !kindHeld {
		return false, nil
	}

	// #313: "shares" means shares a controller PLACEMENT. A legacy copy cr owns alone is still
	// cr's own, and must be gone before the finalizer drops, or it would keep reconciling beside the
	// successor's controller.
	legacyOwn := false
	if l := ownLegacyPlacement(cr, successor); l != "" {
		if legacyOwn, err = e.controllerDeployedIn(ctx, l, gvr); err != nil {
			return false, err
		}
	}
	sharesNS := successor != nil && sharePlacement(cr, successor) && !legacyOwn
	own := legacyOwn
	if !sharesNS && !legacyOwn {
		own, err = e.controllerDeployedIn(ctx, controllerNamespace(cr), gvr)
		if err != nil {
			return false, err
		}
	}
	if !definitionGone(false, successor != nil, sharesNS, kindHeld, own) {
		return false, nil
	}
	// Its published schema is its own too (definitionschema.go): not gone while that copy remains.
	remains, err := e.ownSchemaRemains(ctx, cr, gvk, gvr)
	if err != nil {
		return false, err
	}
	return !remains, nil
}

// followerMarker is the part of a follower's Ready message that names its role. followerCondition
// writes it and isFollowerCondition reads it, so the two cannot drift apart (#387).
const followerMarker = " is run by CompositionDefinition "

func followerCondition(owner *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource) rtv1.Condition {
	return cdreason.Available.WithMessage(followerRole(owner, gvr))
}

func followerRole(owner *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource) string {
	return "composition controller for " + gvr.String() + followerMarker + owner.Namespace + "/" + owner.Name
}

// followerReady is a follower's Ready: the SHARED controller's readiness, as the owner reports it
// (controllerReadiness), naming the owner. A follower is Available only when the controller it runs on
// is (Diego, 2026-11-16: Available means the controller is up), and otherwise carries the same
// Creating or Unavailable, with the role appended, so #387 still recognises it.
func followerReady(controller rtv1.Condition, owner *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource) rtv1.Condition {
	if cdreason.Available.Is(controller) {
		return followerCondition(owner, gvr)
	}
	c := controller
	c.Message = controller.Message + "; " + followerRole(owner, gvr)
	return c
}

// isFollowerCondition reports whether c is a Ready condition observeFollower wrote, whatever the
// shared controller's state was.
func isFollowerCondition(c rtv1.Condition) bool {
	return c.Type == rtv1.TypeReady && strings.Contains(c.Message, followerMarker)
}

// readyOnBecomingOwner is what Ready must say when Observe finds this definition owns the controller
// but Ready still carries the follower message from when it did not (#387).
//
// Nothing else replaces that message soon. Observe's owner path reaches Available only once the
// controller runs here, so the pass that discovers the new role returns "not up to date" first.
// Update then deploys and writes no Ready, and provider-runtime requeues after the poll interval
// (3 min by default). Until then the definition reported Ready=True naming a definition that no
// longer exists. Creating is what is true in that window: this definition owns the controller and
// is deploying it. The owner path's own Available supersedes it once that is done.
//
// Any other condition is left alone: this is a correction of one stale role, not a new opinion on
// readiness, so an owner that is merely correcting drift keeps the Ready it had.
func readyOnBecomingOwner(current rtv1.Condition, gvr schema.GroupVersionResource) (rtv1.Condition, bool) {
	if !isFollowerCondition(current) {
		return rtv1.Condition{}, false
	}
	return cdreason.Creating.WithMessage("this definition now runs the composition controller for " + gvr.String() + "; deploying it"), true
}

// observeFollower is Observe for a definition that does not own its Kind+version's controller.
// It is up to date once Update has moved its status onto this version, no controller of its own is
// left in its namespace (one deployed before ownership was elected), and none of ITS instances
// still wait for a version migration: a follower still migrates its own instances, because no other
// definition does that for it, and an unmigrated instance would hold every served-version prune of
// the Kind back for good. The CRD's status shape is the owner's, so it is not compared here.
func (e *external) observeFollower(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, crd *apiextensionsv1.CustomResourceDefinition, gvr schema.GroupVersionResource, gvk schema.GroupVersionKind, packageURL string, owner *compositiondefinitionsv1alpha1.CompositionDefinition, specSchemaBytes []byte) (reconciler.ExternalObservation, error) {
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())
	notUpToDate := reconciler.ExternalObservation{ResourceExists: true, ResourceUpToDate: false}

	if cr.Status.CurrentGVK() != gvk {
		log.Debug("Follower status not yet on this version", "status", cr.Status.CurrentGVK().String(), "chart", gvk.String())
		markUpdatePending(cr, "follower status not yet on "+gvk.Version)
		return notUpToDate, nil
	}
	// #313: a follower can only own a LEGACY copy, in its own namespace. In the management namespace
	// the controller there is the owner's, shared, and must not be read as the follower's.
	if legacy := ownLegacyPlacement(cr, owner); legacy != "" {
		own, err := e.controllerDeployedIn(ctx, legacy, gvr)
		if err != nil {
			return reconciler.ExternalObservation{}, err
		}
		if own {
			log.Debug("Follower still runs its own composition controller; handing it over",
				"gvr", gvr.String(), "owner", owner.Namespace+"/"+owner.Name)
			markUpdatePending(cr, "handing its own composition controller over to "+owner.Namespace+"/"+owner.Name)
			return notUpToDate, nil
		}
	}
	if cr.MigrationApproved(gvr.Version) {
		self := getters.DefinitionRef{Name: cr.Name, Namespace: cr.Namespace}
		for _, vi := range cr.Status.Managed.VersionInfo {
			if vi.Version == gvr.Version {
				continue
			}
			stale, err := getters.GetOwnedCompositionsByVersionLabel(ctx, e.dynamic, gvr, vi.Version, self)
			if err != nil {
				return reconciler.ExternalObservation{}, fmt.Errorf("error checking compositions on version %s: %w", vi.Version, err)
			}
			if len(stale.Items) > 0 {
				log.Debug("Follower's compositions pending version migration", "fromVersion", vi.Version, "toVersion", gvr.Version, "count", len(stale.Items))
				markUpdatePending(cr, fmt.Sprintf("%d follower compositions pending migration from %s", len(stale.Items), vi.Version))
				return notUpToDate, nil
			}
		}
	}

	// The follower's own published schema (definitionschema.go): missing or stale routes to Update,
	// which writes it. A read that fails is an error, never "current".
	if current, why, err := e.schemaCurrentForPublisher(ctx, cr, true, gvk, gvr, specSchemaBytes); err != nil {
		return reconciler.ExternalObservation{}, err
	} else if !current {
		log.Debug("Follower's JSON schema ConfigMap is not current", "gvr", gvr.String(), "why", why)
		markUpdatePending(cr, why)
		return notUpToDate, nil
	}

	if err := status.RefreshCompositionDefinitionStatus(cr, crd, gvr, gvk, packageURL); err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error refreshing CompositionDefinition status: %w", err)
	}
	cr.Status.Digest = ""
	// A follower reports the SHARED controller it runs on (#393): ControllerActive, and Ready through
	// followerReady, which keeps the follower marker #387 reads. An unreadable Deployment is returned,
	// as on the owner's path: it cannot vouch for Available.
	// The OWNER decides where the shared controller runs, in a pool or not (#580).
	placement := controllerPlacement(owner, gvr)
	cr.Status.Controller = &placement
	if err := e.applyFollowerConditions(ctx, cr, owner, gvr, placement); err != nil {
		return reconciler.ExternalObservation{}, err
	}
	e.markSpecJudged() // #644: status is on this spec's version (CurrentGVK == gvk above)
	return reconciler.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
}

// yieldController is Update's step for a definition that does not own its Kind+version's
// controller: instead of applying the CRD and deploying a controller, it hands over any controller
// it still runs in its own namespace. The owner established the CRD version this definition is on,
// so the pluralizer resolves it.
func (e *external) yieldController(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, owner *compositiondefinitionsv1alpha1.CompositionDefinition, log logging.Logger) (schema.GroupVersionResource, error) {
	gvr, err := e.pluralizer.GVKtoGVR(gvk)
	if err != nil {
		return gvr, fmt.Errorf("waiting for CompositionDefinition %s/%s to establish %s: %w", owner.Namespace, owner.Name, gvk.String(), err)
	}
	if err := e.handOverController(ctx, cr, cr.Spec.Chart.DeepCopy(), gvr, owner, log); err != nil {
		return gvr, err
	}
	cr.Status.Digest = ""
	log.Debug("Composition controller run by another definition", "gvr", gvr.String(), "owner", owner.Namespace+"/"+owner.Name)
	return gvr, nil
}

// siblingHandoverPredicate passes the CompositionDefinition events after which another definition
// on the same Kind may have to take a controller over or judge its chart again: a deletion starting or
// completing, a definition moving to another version, and a definition whose recorded chart digests
// changed (KindFromOneChart, #984). Everything else is left to the definition's own watch, so
// sibling status writes do not ping-pong.
func siblingHandoverPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(ctrlevent.CreateEvent) bool { return false },
		GenericFunc: func(ctrlevent.GenericEvent) bool { return false },
		DeleteFunc:  func(ctrlevent.DeleteEvent) bool { return true },
		UpdateFunc: func(ev ctrlevent.UpdateEvent) bool {
			oldCD, ok1 := ev.ObjectOld.(*compositiondefinitionsv1alpha1.CompositionDefinition)
			newCD, ok2 := ev.ObjectNew.(*compositiondefinitionsv1alpha1.CompositionDefinition)
			if !ok1 || !ok2 {
				return false
			}
			if oldCD.GetDeletionTimestamp() == nil && newCD.GetDeletionTimestamp() != nil {
				return true
			}
			// #984: a definition that read a different chart (or whose chart changed source) changes what the
			// definitions of its Kind compare themselves with. The digests are written only by the definition's
			// own Observe, from its own spec and fetch, never from a sibling, and the condition they feed is not
			// among the fields compared: a sibling's condition write wakes no one.
			return oldCD.Status.ApiVersion != newCD.Status.ApiVersion || chartDigestsOf(oldCD) != chartDigestsOf(newCD)
		},
	}
}

// enqueueSiblingDefinitions maps a CompositionDefinition event to reconcile requests for every
// OTHER definition on the same generated group+kind, so a successor takes the controller over as
// soon as its owner goes, instead of at its next poll.
func enqueueSiblingDefinitions(cli client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		cd, ok := obj.(*compositiondefinitionsv1alpha1.CompositionDefinition)
		if !ok {
			return nil
		}
		gvk := cd.Status.CurrentGVK()
		if gvk.Kind == "" {
			return nil
		}
		siblings, err := getters.GetCompositionDefinitions(ctx, cli, gvk.GroupKind())
		if err != nil {
			return nil
		}
		var reqs []reconcile.Request
		for i := range siblings {
			s := &siblings[i]
			if s.Name == cd.Name && s.Namespace == cd.Namespace {
				continue
			}
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(s)})
		}
		return reqs
	}
}

// sharePlacement reports whether a and b's controllers live in the same place (#313), which is the
// question every hand-over decision asks. For two local definitions it is now always true: both
// controllers live in the management namespace.
func sharePlacement(a, b *compositiondefinitionsv1alpha1.CompositionDefinition) bool {
	return b != nil && controllerNamespace(a) == controllerNamespace(b)
}

// ownLegacyPlacement is the namespace of a pre-#313 controller copy that cr owns ALONE with respect
// to other: cr's own namespace, when cr is local and outside the management namespace, and other
// is absent or elsewhere. In the same namespace a legacy copy is shared with other (same name), so
// it is not cr's alone. "" when there is no such placement.
func ownLegacyPlacement(cr, other *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	legacy := legacyControllerNamespace(cr)
	if legacy == "" || (other != nil && other.Namespace == cr.Namespace) {
		return ""
	}
	return legacy
}

// applyFollowerConditions writes a follower's Ready and ControllerActive: the shared controller's, through
// followerReady (which keeps the follower marker #387 reads), then the #846 gate for a follower that pins its
// chart (followerDigestGate). An unreadable Deployment is returned: it cannot vouch for Available.
func (e *external) applyFollowerConditions(ctx context.Context, cr, owner *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource, placement compositiondefinitionsv1alpha1.ControllerStatus) error {
	ready, active, ok, readErr := e.controllerConditions(ctx, cr, placement, gvr)
	asFollower := func(c rtv1.Condition) rtv1.Condition { return followerReady(c, owner, gvr) }
	fallback := followerCondition(owner, gvr)
	if readErr == nil {
		// #846: a follower that pins its chart is refused unless the shared controller is enforced for the same
		// pin (followerDigestGate); the shared controller is not stopped for it.
		refusal, overrides, stopped, gerr := e.followerDigestGate(ctx, cr, owner, gvr, placement)
		if gerr != nil {
			return gerr
		}
		if stopped != nil && ok {
			active = *stopped
		}
		if refusal != nil {
			fallback = followerReady(*refusal, owner, gvr)
			plain := replaceAvailable(refusal)
			asFollower = func(c rtv1.Condition) rtv1.Condition {
				if overrides {
					return followerReady(*refusal, owner, gvr)
				}
				return followerReady(plain(c), owner, gvr)
			}
		}
	}
	return applyControllerConditions(cr, ready, active, ok, readErr, asFollower, fallback)
}
