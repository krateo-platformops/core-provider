package crd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	apiextensionsscheme "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/scheme"
	clientsetscheme "k8s.io/client-go/kubernetes/scheme"

	contexttools "github.com/krateo-platformops/core-provider/internal/tools/context"
	"github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"github.com/krateo-platformops/core-provider/internal/tools/kube/watcher"
	"github.com/krateo-platformops/core-provider/internal/tools/retry"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/gengo/namer"
	"k8s.io/gengo/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	crdRetryAttempts     = 10
	crdRetryInitialDelay = 100 * time.Millisecond
	crdRetryMaximumDelay = 100 * time.Millisecond
)

func InferGroupResource(gk schema.GroupKind) schema.GroupResource {
	kind := types.Type{Name: types.Name{Name: gk.Kind}}
	namer := namer.NewPrivatePluralNamer(nil)
	return schema.GroupResource{
		Group:    gk.Group,
		Resource: strings.ToLower(namer.Name(&kind)),
	}

}

func Uninstall(ctx context.Context, kube client.Client, gr schema.GroupResource) error {
	if err := registerEventually(); err != nil {
		return err
	}

	_, err := retry.Do[struct{}](ctx, retry.Config[struct{}]{
		Attempts:     crdRetryAttempts,
		InitialDelay: crdRetryInitialDelay,
		MaximumDelay: crdRetryMaximumDelay,
		Retryable:    isRetryableCRDError,
	}, func(context.Context) (struct{}, error) {
		obj := apiextensionsv1.CustomResourceDefinition{}
		err := kube.Get(ctx, client.ObjectKey{Name: gr.String()}, &obj, &client.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return struct{}{}, nil
			}

			return struct{}{}, err
		}

		err = kube.Delete(ctx, &obj, &client.DeleteOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return struct{}{}, nil
			}

			return struct{}{}, err
		}

		return struct{}{}, nil
	})
	return err
}

func Get(ctx context.Context, kube client.Reader, gr schema.GroupResource) (*apiextensionsv1.CustomResourceDefinition, error) {
	if err := registerEventually(); err != nil {
		return nil, err
	}

	res := apiextensionsv1.CustomResourceDefinition{}
	err := kube.Get(ctx, client.ObjectKey{Name: gr.String()}, &res, &client.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		} else {
			return nil, err
		}
	}

	// Typed reads do not always populate TypeMeta (notably with the direct, non-cached
	// client used for remote targets). Downstream apply derives the GVK from the object,
	// so set it explicitly to keep CRD updates working regardless of the client.
	res.SetGroupVersionKind(apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition"))

	return &res, nil
}

func Lookup(ctx context.Context, kube client.Reader, gvr schema.GroupVersionResource) (bool, error) {
	if err := registerEventually(); err != nil {
		return false, err
	}

	res := apiextensionsv1.CustomResourceDefinition{}
	err := kube.Get(ctx, client.ObjectKey{Name: gvr.GroupResource().String()}, &res, &client.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		} else {
			return false, err
		}
	}

	for _, el := range res.Spec.Versions {
		if el.Name == gvr.Version {
			return true, nil
		}
	}

	return false, nil
}

func isRetryableCRDError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, context.Canceled) {
		return false
	}

	return true
}

// UpdateVersion updates the given CRD to set the given version spec. If the version
// does not exist, the CRD is created
// If the version exists, its specs are updated
// Before returning, the CRD is applied to the cluster and waited to be established with a watcher
// Returns an error if any occurs
func ApplyOrUpdateCRD(ctx context.Context,
	cli client.Client,
	dyn dynamic.Interface,
	newcrd *apiextensionsv1.CustomResourceDefinition,
) (schema.GroupVersionResource, error) {
	return ApplyOrUpdateCRDDropping(ctx, cli, dyn, newcrd, nil)
}

// ProjectWrite is the object ApplyOrUpdateCRDDropping sends for newcrd over live, computed in memory
// (live is not modified), and whether it differs from live. It is the ONE place the spec changes of
// that write are made, so a caller that needs the write's size (the add plan, #494) measures the very
// object that would be sent:
//   - #207: a vacuum storage version orphaned in status.storedVersions is restored;
//   - #484: the versions in drop leave spec.versions (vacuum never does);
//   - a changed status schema is applied to the existing versions;
//   - newcrd's version is appended (served, not storage) when absent.
//
// storedVersions is the caller's (TrimStoredVersions): it needs the apiserver.
func ProjectWrite(live, newcrd *apiextensionsv1.CustomResourceDefinition, drop map[string]bool) (*apiextensionsv1.CustomResourceDefinition, bool, error) {
	crd := live.DeepCopy()
	nc := newcrd.DeepCopy()
	generation.AddCompositionVersionColumn(nc)
	version := nc.Spec.Versions[0].Name
	mutated := false

	// #207, BEFORE the append below, deliberately: the append is the only other place vacuum is
	// created, and it is unreachable for a CRD that already carries the version being reconciled,
	// which is exactly the damaged CRD's situation. A no-op in every state but that one; see
	// generation.RestoreOrphanedVacuum.
	if generation.RestoreOrphanedVacuum(crd) {
		mutated = true
	}
	if generation.RemoveStaleVersions(crd, drop) {
		mutated = true
	}
	// A CRD generated before krateo.io/reports-readiness existed differs from the generated one in
	// this label alone: the write adds it and touches nothing else.
	if generation.SyncReportsReadiness(crd, nc) {
		mutated = true
	}

	statusEqual, err := generation.StatusEqual(crd, nc)
	if err != nil {
		return nil, false, fmt.Errorf("error comparing CRD status: %w", err)
	}
	// The status change and the version bump are INDEPENDENT and both apply in one write (#190).
	if !statusEqual {
		// Only the static part (the status) of the versions that already exist is updated, never the
		// dynamically generated spec.
		if err := generation.UpdateStatus(crd, nc.Spec.Versions[0]); err != nil {
			return nil, false, fmt.Errorf("error updating CRD version: %w", err)
		}
		// Backfill the VERSION printer column onto pre-existing served versions. Idempotent.
		generation.AddCompositionVersionColumn(crd)
		mutated = true
	}

	// #534: a served version's SPEC schema is refreshed too, but only when the generated one is
	// provably looser (every difference is a known loosening, generation.CompareSpec). Before this
	// the spec schema was written only when the version was appended, so a generator fix never
	// reached a version already served. A difference that is not provably looser keeps the served
	// schema; the definition's SpecSchemaCurrent condition reports it.
	drift, err := generation.CompareSpec(crd, nc)
	if err != nil {
		return nil, false, fmt.Errorf("error comparing CRD spec schema: %w", err)
	}
	if drift.Looser() && generation.ReplaceSpec(crd, nc) {
		mutated = true
	}

	if !generation.GVKExists(crd, schema.GroupVersionKind{Group: nc.Spec.Group, Kind: nc.Spec.Names.Kind, Version: version}) {
		appended, err := generation.AppendVersion(*crd, *nc)
		if err != nil {
			return nil, false, fmt.Errorf("error appending version to CRD: %w", err)
		}
		crd = appended
		// The served versions are schema-passthrough, so the built-in None converter is equivalent and
		// needs no webhook; lossless storage across heterogeneous schemas is the permissive vacuum
		// storage version's job, not conversion's. Identical for local and remote targets.
		setNoneConversion(crd)
		generation.SetServedStorage(crd, version, true, false)
		mutated = true
	}
	return crd, mutated, nil
}

// ProjectedWriteBytes is the JSON size of the object ApplyOrUpdateCRDDropping would send for newcrd
// over live (ProjectWrite), metadata and all, as the request carries it. JSON over-states etcd's
// protobuf encoding of a CRD, so a budget compared against it errs toward refusing (#494).
func ProjectedWriteBytes(live, newcrd *apiextensionsv1.CustomResourceDefinition, drop map[string]bool) (int, error) {
	projected, _, err := ProjectWrite(live, newcrd, drop)
	if err != nil {
		return 0, err
	}
	b, err := json.Marshal(projected)
	if err != nil {
		return 0, fmt.Errorf("measuring the projected CRD write: %w", err)
	}
	return len(b), nil
}

// CreateWriteBytes is the JSON size of the object the create path of ApplyOrUpdateCRDDropping sends for
// newcrd when no CRD exists yet, metadata and all (newcrd, with the version printer column). It is also the
// size of a write that would carry newcrd's version alone. JSON over-states etcd's protobuf encoding,
// as ProjectedWriteBytes does (#880).
func CreateWriteBytes(newcrd *apiextensionsv1.CustomResourceDefinition) (int, error) {
	nc := newcrd.DeepCopy()
	generation.AddCompositionVersionColumn(nc)
	b, err := json.Marshal(nc)
	if err != nil {
		return 0, fmt.Errorf("measuring the CRD create write: %w", err)
	}
	return len(b), nil
}

// ApplyOrUpdateCRDDropping is ApplyOrUpdateCRD that also removes the served versions in drop IN THE
// SAME spec write (#484).
//
// Why the same write. A CRD carries every served version's full schema, and etcd refuses a request
// over its limit (default 1.5 MiB) with "etcdserver: request is too large". Adding the new version
// first and pruning afterwards makes the CRD briefly carry the stale version, the current one AND the
// new one: on krateo-057 that was three ~600 KB versions of installers, and every reconcile failed at
// the add, before the prune could run. Removing the due versions in the write that adds keeps the CRD
// at most the current version plus the new one.
//
// drop must not name the version being applied (a caller that computed that has a bug, and dropping
// it would remove the version this call exists to add); it is refused. On the create path (no CRD
// yet) there is nothing to drop.
func ApplyOrUpdateCRDDropping(ctx context.Context,
	cli client.Client,
	dyn dynamic.Interface,
	newcrd *apiextensionsv1.CustomResourceDefinition,
	drop map[string]bool,
) (schema.GroupVersionResource, error) {

	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())

	// Getting GVR from CRD
	gvr := schema.GroupVersionResource{
		Group:    newcrd.Spec.Group,
		Version:  newcrd.Spec.Versions[0].Name,
		Resource: newcrd.Spec.Names.Plural,
	}
	if drop[gvr.Version] {
		return gvr, fmt.Errorf("refusing to drop served version %q in the write that applies it", gvr.Version)
	}

	// Surface the per-instance served version (#234B) in kubectl. Done on newcrd before any path so
	// the create path applies it and the append path (AppendVersion) carries it onto the new version.
	generation.AddCompositionVersionColumn(newcrd)

	crd, err := Get(ctx, cli, gvr.GroupResource())
	if err != nil {
		return gvr, fmt.Errorf("error getting CRD: %w", err)
	}

	if crd == nil {
		log.Debug("Creating CRD", "gvr", gvr.String())
		// A CRD that appears between the read above and this write (another reconcile, another
		// replica) is not overwritten wholesale: the update path projects newcrd onto it (#633).
		err = ApplyProjected(ctx, dyn, newcrd, func(current *apiextensionsv1.CustomResourceDefinition) (*apiextensionsv1.CustomResourceDefinition, error) {
			out, _, err := ProjectWrite(current, newcrd, nil)
			return out, err
		})
		if err != nil {
			return gvr, fmt.Errorf("error applying CRD: %w", err)
		}
		err = watcher.NewWatcher(
			dyn,
			apiextensionsv1.SchemeGroupVersion.WithResource("customresourcedefinitions"),
			1*time.Minute,
			IsReady).WatchResource(ctx, "", newcrd.Name)
		if err != nil {
			return gvr, fmt.Errorf("error waiting for CRD to be established: %w", err)
		}

		return gvr, nil
	}
	log.Debug("Updating CRD", "gvr", gvr.String())

	// #484: the prune-due versions leave in this same spec write, so the object the apiserver receives
	// never carries them together with the new version. storedVersions is trimmed on the apiserver
	// FIRST (it must not name a version the spec write removes); every spec change is then computed
	// by ProjectWrite, the same function the add plan measures (#494), so the size checked and the
	// object written cannot differ.
	if err := TrimStoredVersions(ctx, cli, crd, drop); err != nil {
		return gvr, err
	}
	// The status change and the version bump are INDEPENDENT and land in one write; they used to be
	// exclusive, so ApplyOrUpdateCRD reported the new GVR having never added that version (#190).
	dropping := false
	for _, v := range crd.Spec.Versions {
		if drop[v.Name] && v.Name != "vacuum" {
			dropping = true
		}
	}
	projected, mutated, err := ProjectWrite(crd, newcrd, drop)
	if err != nil {
		return gvr, err
	}
	if dropping {
		log.Info("Dropping prune-due served versions in the CRD write that adds a version",
			"crd", crd.Name, "adding", gvr.Version, "dropped", sortedKeys(drop))
	}
	crd = projected

	if !mutated {
		log.Debug("CRD version exists and is equal, skipping update", "crd", crd.Name, "version", gvr.Version)
		return gvr, nil
	}

	// #633: the write is ProjectWrite over the CRD as the apiserver holds it on this attempt, not over
	// the (possibly cached) copy read above, so a change another writer made in between survives. The
	// decision to write at all (mutated) is the copy's; re-projecting an already-current CRD sends an
	// Update the apiserver persists nothing for.
	err = ApplyProjected(ctx, dyn, crd, func(current *apiextensionsv1.CustomResourceDefinition) (*apiextensionsv1.CustomResourceDefinition, error) {
		out, _, err := ProjectWrite(current, newcrd, drop)
		return out, err
	})
	if err != nil {
		return gvr, fmt.Errorf("error applying CRD update: %w", err)
	}

	// WAITING ON servesVersion, NOT IsReady (#339). This is the UPDATE path: the CRD already
	// exists, so Established is already True and never goes False here -- passing IsReady made this
	// wait return immediately, having proven only that the object exists. It did not prove that the
	// version this reconcile just appended is one the apiserver will answer on, which is the single
	// fact every caller downstream assumes: the controller goes on to build a cdc Deployment for
	// that GVR, and installer's umbrella asks `inst.crdExists <kind> <new version>` with the answer
	// gating whether live compositions are pruned.
	//
	// The CREATE path above keeps IsReady deliberately. There, Established genuinely transitions
	// false->true and the CRD has exactly one version, so the two predicates agree; the asymmetry
	// is the point rather than an oversight.
	err = watcher.NewWatcher(
		dyn,
		apiextensionsv1.SchemeGroupVersion.WithResource("customresourcedefinitions"),
		1*time.Minute,
		servesVersion(gvr.Version)).WatchResource(ctx, "", crd.Name)
	if err != nil {
		// The reason is read off the object we have rather than inferred from the timeout, so the
		// log distinguishes "our apply never landed" from "the apiserver has the version and is
		// not serving it" -- two different problems that a timeout alone reports identically.
		live, gerr := Get(ctx, cli, gvr.GroupResource())
		why := "could not re-read the CRD to say why"
		if gerr == nil {
			if d := ServedVersionDisagreement(live, gvr.Version); d != "" {
				why = d
			} else {
				why = "the CRD now agrees, so the wait lost a race rather than finding a problem"
			}
		}
		return gvr, fmt.Errorf("error waiting for CRD to serve version %q (%s): %w", gvr.Version, why, err)
	}

	return gvr, nil
}

func setNoneConversion(crd *apiextensionsv1.CustomResourceDefinition) {
	crd.Spec.Conversion = &apiextensionsv1.CustomResourceConversion{
		Strategy: apiextensionsv1.NoneConverter,
	}
}

func IsReady(crd *apiextensionsv1.CustomResourceDefinition) bool {
	if crd != nil {
		for _, cond := range crd.Status.Conditions {
			if cond.Type == apiextensionsv1.Established && cond.Status == apiextensionsv1.ConditionTrue {
				return true
			}
		}
	}
	return false
}

// ServedVersionDisagreement reports why the live CRD does not yet serve `version`, or "" when it
// does. The returned string is a reason, never a bare bool, because the two ways this fails are
// different problems: a version absent from spec.versions means our own apply has not landed, and
// a version present but not served means the apiserver has it and is refusing to answer on it.
//
// WHY THIS IS NOT IsReady. Established says the CRD's names were accepted and the resource is
// servable. It is silent about WHICH versions are served, and for an existing CRD it is already
// True and NEVER GOES FALSE across an update -- so on a version bump the Established gate is
// satisfied for the entire window in which the apiserver does not yet answer on the new version
// (#339).
//
// WHAT THAT WINDOW COSTS, measured rather than imagined. installer's umbrella gates every
// composition on `inst.crdExists <kind> <component's new version>`, with the `$crd` term ANDed
// OUTSIDE the ($deps or $exists) escape -- so when the gate is false the escape is unreachable and
// the composition is pruned rather than left alone. The upstream openstack umbrella had the same
// shape and pruned 34 live CRs at a bump instant (openstack#166, 6 of 6 survivors carrying
// origin-version=v0-3-33). The installer session measured zero prunes across many pin bumps and
// said the right thing about it: "it did not happen on these rolls" is not "it cannot happen".
// This is the mechanism by which it can, and the reason their result was a race they were winning.
func ServedVersionDisagreement(live *apiextensionsv1.CustomResourceDefinition, version string) string {
	if live == nil {
		// NOT "agreement". A nil CRD cannot be shown to serve anything, and on a gate whose false
		// answer prunes live resources, "could not determine" must never read as "nothing to do".
		return "the CRD could not be read, so it cannot be shown to serve any version"
	}
	if !IsReady(live) {
		return "the CRD is not Established"
	}
	for _, v := range live.Spec.Versions {
		if v.Name != version {
			continue
		}
		if !v.Served {
			return fmt.Sprintf("version %q is present in spec.versions but served=false, so the "+
				"apiserver has it and will not answer on it", version)
		}
		return ""
	}
	return fmt.Sprintf("version %q is absent from spec.versions (the CRD declares %s), so the "+
		"apply has not landed yet", version, strings.Join(declaredVersions(live), ", "))
}

func declaredVersions(crd *apiextensionsv1.CustomResourceDefinition) []string {
	out := make([]string, 0, len(crd.Spec.Versions))
	for _, v := range crd.Spec.Versions {
		out = append(out, v.Name)
	}
	return out
}

// servesVersion builds a watcher predicate for ServedVersionDisagreement.
//
// A FACTORY RATHER THAN A SECOND IsReady: the watcher takes func(*CRD) bool, and the version to
// wait for is only known at the call site. Passing IsReady there is what made the update path's
// wait vacuous, and a predicate that cannot see the version cannot be anything else.
func servesVersion(version string) func(*apiextensionsv1.CustomResourceDefinition) bool {
	return func(crd *apiextensionsv1.CustomResourceDefinition) bool {
		return ServedVersionDisagreement(crd, version) == ""
	}
}

func registerEventually() error {
	if clientsetscheme.Scheme.IsGroupRegistered(apiextensionsv1.SchemeGroupVersion.Group) {
		return nil
	}

	return apiextensionsscheme.AddToScheme(clientsetscheme.Scheme)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
