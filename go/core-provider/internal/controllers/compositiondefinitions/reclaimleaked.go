package compositiondefinitions

import (
	"context"
	"fmt"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	crdclient "github.com/krateo-platformops/core-provider/internal/tools/crd"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
)

// A per-version controller Deployment is named "<resource>-<version>-controller" by
// deploy.resourceNamer + getCDCDeploymentNN. Kept here as constants rather than imported so this
// file does not reach into the deploy package's unexported helpers; asserted against a real
// rendered name in the test.
const (
	leakedControllerSuffix = "-controller"
)

// leakedController is a controller that core-provider created and then failed to retire: a cdc
// Deployment, or a pool member, named by its env ConfigMap.
type leakedController struct {
	Name    string
	Version string
}

// findLeakedControllers returns the per-version controller Deployments for this Kind that nothing
// can be using, and the reasons any candidate was KEPT.
//
// #270. A retirement that ran while 2.13.45's drain wedge was live aborted `Undeploy` partway: the
// Deployment delete had already succeeded or had not yet been issued, and the reconcile errored
// out. On 057 that left `installers-v0-3-480-controller` running at 2.13.45 two installer versions
// after it should have gone, invisible to core-provider's rewrite because the rewrite only touches
// controllers still in the desired set.
//
// It was inert — its CRD version no longer existed, so its informer watched nothing — but inertness
// is not something a cleanup may ASSUME. The predicate below establishes it.
//
// DELETING A CLAIMED CONTROLLER WOULD BE FAR WORSE THAN LEAVING DEBRIS, so this inherits
// prunableServedVersions' conservatism wholesale, including its blanket refusal:
//
//   - if ANY composition is unaccounted (no version label, or a label naming a version the CRD does
//     not carry), nothing is reclaimed at all. Such an instance is invisible to every label-keyed
//     check in this file, so it could be depending on any of these controllers (#189's gap).
//   - a version still present in the CRD's spec.versions is never a candidate, served or not. A
//     non-served version is still STORED data and its controller may be needed for a conversion.
//   - an instance labelled at a version the CRD no longer carries is covered BY the blanket refusal
//     rather than by a separate check: such a label is unaccounted by definition, so the two are the
//     same condition. A surviving mutant proved the separate check unreachable and it was removed.
//   - a version another CompositionDefinition references is kept, via the same predicate the
//     retirement path uses.
func (e *external) findLeakedControllers(ctx context.Context, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, selfName, selfNamespace string, placements []string) (leaked []leakedController, kept []string, err error) {
	// #977. The CRD is read LIVE for a local definition. This runs right after the served-version prune
	// that removed the very version a controller may be left for, and e.kube is the manager's cache: a
	// copy that still lists the pruned version answers version-still-on-crd and the controller is kept.
	// A read that fails retires nothing, as before.
	crd, err := crdclient.Get(ctx, e.liveCRDReader(), gvr.GroupResource())
	if err != nil {
		return nil, nil, fmt.Errorf("fetching CRD: %w", err)
	}
	if crd == nil {
		// No CRD means no reliable notion of which versions exist. Refuse rather than treat every
		// controller as leaked — that would delete the whole fleet for this Kind.
		return nil, []string{"ALL:no-crd"}, nil
	}

	known := make(map[string]bool, len(crd.Spec.Versions))
	knownList := make([]string, 0, len(crd.Spec.Versions))
	for _, v := range crd.Spec.Versions {
		known[v.Name] = true
		knownList = append(knownList, v.Name)
	}

	// THE BLANKET REFUSAL, first and unconditionally. An instance with no usable version label is
	// invisible to every check below, so its controller cannot be identified — and reclaiming
	// anything while one exists risks removing the controller it depends on.
	unaccounted, err := getters.GetUnaccountedCompositions(ctx, e.dynamic, gvr, knownList)
	if err != nil {
		return nil, nil, fmt.Errorf("checking for compositions with no usable version label: %w", err)
	}
	if unaccounted != nil && len(unaccounted.Items) > 0 {
		return nil, []string{fmt.Sprintf("ALL:unaccounted-instances=%d", len(unaccounted.Items))}, nil
	}

	found, scanKept, err := e.scanControllerDeployments(ctx, gvk, gvr, placements)
	if err != nil {
		return nil, nil, err
	}
	kept = append(kept, scanKept...)
	seen := make(map[string]bool, len(found))
	for _, f := range found {
		seen[f.Version] = true
	}
	// A controller a pool runs has no Deployment: what shows it is its env ConfigMap (#652). One left
	// behind for a version the CRD no longer carries is not inert as a dedicated one is. Its list fails,
	// and the pool's readiness with it.
	if !e.remote && e.mgmtDynamic != nil {
		pooled, perr := deploy.PoolMemberVersions(ctx, e.mgmtDynamic, ManagementNamespace, gvr.Group, gvr.Resource)
		if perr != nil {
			return nil, nil, perr
		}
		for _, version := range pooled {
			if !seen[version] {
				seen[version] = true
				found = append(found, leakedController{Name: deploy.MemberEnvConfigMapName(schema.GroupVersionResource{Group: gvr.Group, Version: version, Resource: gvr.Resource}), Version: version})
			}
		}
	}

	for _, f := range found {
		name, version := f.Name, f.Version
		if version == gvk.Version {
			kept = append(kept, version+":is-current")
			continue
		}
		if known[version] {
			// Present in the CRD, served or not. A non-served version is still stored data.
			kept = append(kept, version+":version-still-on-crd")
			continue
		}

		// NO per-version instance check here, and its absence is deliberate.
		//
		// I wrote one — GetOwnedCompositionsByVersionLabel for this version — and a surviving
		// compiling mutant proved it is UNREACHABLE. Any composition labelled at a version absent
		// from the CRD is, by definition, "unaccounted" under GetUnaccountedCompositions (its label
		// names a version not in knownList), so the blanket refusal above has already returned.
		// The two conditions are the same condition.
		//
		// Dead code shaped like a safeguard is worse than no code: it invites the next reader to
		// believe this function checks something it does not. The blanket refusal IS the #189
		// protection, and it is strictly stronger — it refuses to reclaim ANYTHING while such an
		// instance exists, rather than sparing one version's controller.

		referenced, rerr := e.versionReferencedByAnotherDefinition(ctx, schema.GroupVersionKind{
			Group: gvk.Group, Kind: gvk.Kind, Version: version,
		}, selfName, selfNamespace)
		if rerr != nil {
			return nil, nil, fmt.Errorf("checking references for %s: %w", version, rerr)
		}
		if referenced {
			kept = append(kept, version+":referenced-by-another-definition")
			continue
		}

		leaked = append(leaked, leakedController{Name: name, Version: version})
	}

	sort.Slice(leaked, func(i, j int) bool { return leaked[i].Name < leaked[j].Name })
	sort.Strings(kept)
	return leaked, kept, nil
}

// notThisKindsController returns "" when dep's own container args identify it as the controller for
// group/resource at version (the -group=, -resource= and -version= flags every cdc template passes,
// which are what the controller actually watches), and otherwise a keep reason: "foreign" when the
// args name something else, "unidentified" when there are none to read.
func notThisKindsController(dep *appsv1.Deployment, group, resource, version string) string {
	for _, c := range dep.Spec.Template.Spec.Containers {
		var g, r, v string
		var found bool
		for _, a := range c.Args {
			switch {
			case strings.HasPrefix(a, "-group="):
				g, found = strings.TrimPrefix(a, "-group="), true
			case strings.HasPrefix(a, "-resource="):
				r = strings.TrimPrefix(a, "-resource=")
			case strings.HasPrefix(a, "-version="):
				v = strings.TrimPrefix(a, "-version=")
			}
		}
		if !found {
			continue
		}
		if g == group && r == resource && v == version {
			return ""
		}
		return "foreign"
	}
	return "unidentified"
}

// scanControllerDeployments is the one scan of the placements' Deployments for this Kind's per-version
// controllers, shared by the predicate (findLeakedControllers) and Observe's cheap first check
// (leftoverControllerCandidate), so the two can never disagree on what counts as a controller of this Kind.
// It returns one entry per version, and the keep reasons of the Deployments it refused to count. Reads the
// manager's cache for a local definition: a Deployment list costs no API call there.
func (e *external) scanControllerDeployments(ctx context.Context, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, placements []string) (found []leakedController, kept []string, err error) {
	// #313: a controller may live in more than one placement (the controller namespace, and the
	// definition's own while the migration has not reached it; old versions retire in place). Every
	// placement is listed, and each VERSION is decided once: retire() removes it from every placement.
	if len(placements) == 0 {
		return nil, nil, fmt.Errorf("no placements to look for leaked controllers in")
	}
	var candidates []appsv1.Deployment
	for _, ns := range placements {
		var deps appsv1.DeploymentList
		if err := e.kube.List(ctx, &deps, client.InNamespace(ns)); err != nil {
			// A failed LIST is not evidence of absence, and here the destructive reading would be to
			// treat an unreadable namespace as having nothing to keep. Refuse.
			return nil, nil, fmt.Errorf("listing deployments in %s: %w", ns, err)
		}
		candidates = append(candidates, deps.Items...)
	}

	prefix := gvr.Resource + "-"
	seen := map[string]bool{}
	for i := range candidates {
		name := candidates[i].Name
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, leakedControllerSuffix) {
			continue
		}
		version := strings.TrimSuffix(strings.TrimPrefix(name, prefix), leakedControllerSuffix)
		if version == "" {
			continue
		}
		// The NAME is a derived identity, and it is shared: oasgen-provider names its controllers
		// <RestDefinition name>-controller with exactly this package's labels, so a RestDefinition
		// called <plural>-<anything> in a placement matches the pattern above. #313 made the
		// management namespace a placement, which is where such controllers can live. Before the
		// version is even counted, the Deployment must SAY it is this Kind's controller at that
		// version, in the args it runs with. A foreign or unreadable one is kept: on this path
		// "cannot tell" must never mean "delete". Checked BEFORE seen[], so a foreign Deployment
		// cannot mark a version seen and hide this Kind's real controller in another placement.
		if why := notThisKindsController(&candidates[i], gvk.Group, gvr.Resource, version); why != "" {
			kept = append(kept, fmt.Sprintf("%s/%s:%s", candidates[i].Namespace, name, why))
			continue
		}
		if seen[version] {
			continue
		}
		seen[version] = true
		found = append(found, leakedController{Name: name, Version: version})
	}
	return found, kept, nil
}

// liveCRDReader is what reads the CRD a retirement decision rests on: the API server itself for a local
// definition (#977), because e.kube there is the manager's cache and a decision taken right after a write
// to the CRD must see that write. For a remote definition e.kube is already a direct client to the target.
func (e *external) liveCRDReader() client.Reader {
	if e.apiReader != nil && !e.remote {
		return e.apiReader
	}
	return e.kube
}

// leftoverControllerCandidate is the CHEAP first half of Observe's check (#977): is there a controller
// Deployment of this Kind, at a version that is not the current one, which the CRD in hand does not
// carry? Only then can findLeakedControllers return anything for a Deployment, and only then is its live
// CRD read and instance list worth paying for. Reads the cache only: the Deployment list, and the CRD
// Observe already holds. A candidate is a question, not an answer: the predicate decides.
//
// A controller a pool runs has no Deployment (#652); finding one costs a live list, so a pool-member
// leftover is not driven from here and waits for the next Update, as before. That makes this narrower
// than the predicate, never wider, which is the safe direction.
func (e *external) leftoverControllerCandidate(ctx context.Context, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, crd *apiextensionsv1.CustomResourceDefinition, placements []string) (bool, error) {
	if crd == nil {
		return false, nil
	}
	found, _, err := e.scanControllerDeployments(ctx, gvk, gvr, placements)
	if err != nil {
		return false, err
	}
	known := make(map[string]bool, len(crd.Spec.Versions))
	for _, v := range crd.Spec.Versions {
		known[v.Name] = true
	}
	for _, f := range found {
		if f.Version != gvk.Version && !known[f.Version] {
			return true, nil
		}
	}
	return false, nil
}
