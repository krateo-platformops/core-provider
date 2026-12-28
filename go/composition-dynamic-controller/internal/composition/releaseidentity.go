package composition

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"

	helmconfig "github.com/krateo-platformops/plumbing/helm"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/processor"
)

// Label keys stamped on EVERY rendered object by plumbing's post-renderer
// (plumbing/helm/utils/postrenderer.go). They are copied here as literals rather than imported
// because plumbing declares them inline in Run() with no exported constants; if that changes,
// import them and delete these.
const (
	labelCompositionGroup     = "krateo.io/composition-group"
	labelCompositionResource  = "krateo.io/composition-resource"
	labelCompositionName      = "krateo.io/composition-name"
	labelCompositionNamespace = "krateo.io/composition-namespace"
)

// compositionIdentity is the part of a composition's identity that SURVIVES RECREATION, which is
// the only part a recreated CR can be matched on.
//
// WHY NOT THE RELEASE NAME. The name is <CR name>-<hash(UID[:8])>, and #322's first design matched
// it by shape: prefix plus a suffix of the right length. Diego pointed out what that cannot do.
// Two compositions may share a name in one namespace — different CompositionDefinitions are
// different CRDs, so `my-app` can exist as two kinds at once — and the shape test cannot tell
// their releases apart, because after recreation there is no UID left to check the suffix against:
//
//	A recreated, A's old release present  -> 2 candidates -> refuse, and A never converges again
//	A recreated, A's old release GONE     -> 1 candidate  -> A ADOPTS B'S RELEASE
//
// The second is a helm upgrade of B's release with A's chart: one composition taking another's
// workloads, which is the outcome ErrAmbiguousRelease exists to prevent, reached through the arm
// that does not fire. And the name can be overridden outright — SetReleaseName is write-once, so a
// krateo.io/release-name on the object wins and need not begin with the CR name at all, in which
// case the shape test filters out the composition's OWN release and mints a second one, leaving
// #303 unfixed for exactly those compositions.
//
// WHY THESE FOUR FIELDS. plumbing's post-renderer stamps eight labels on every rendered object and
// helm RECORDS that manifest in the release, so the identity is stored at install time rather than
// re-asserted by us at adoption time. Of the eight:
//
//	composition-group, -resource, -name, -namespace  stable across recreation  -> USED
//	composition-id (the UID)                         new on every recreation   -> must NOT be used
//	composition-installed-version                    CHANGES ON EVERY BUMP     -> must NOT be used
//	composition-kind                                 redundant with -resource
//	krateo-namespace                                 not part of the identity
//
// composition-id and composition-installed-version are the two that would look most like
// precision and would each defeat the whole purpose: a bump is precisely a version change, and a
// recreation is precisely a new UID.
//
// # Why excluding the version is load-bearing, and not merely convenient
//
// MEASURED ON a0-openstack-d4, pre-#322 (2.13.57), during an ordinary 0.3.32 -> 0.3.33 bump. The
// two halves of #303 are CAUSALLY COUPLED, and the coupling runs through the rendered selector:
//
//  1. the parent re-renders: the old CR is deleted, a new one created
//
//  2. the old CR's Delete detects a version-migration handover and SKIPS the uninstall, so the
//     old release's objects stay in the cluster (correct -- uninstalling mid-bump destroys
//     stateful children, #168)
//
//  3. the new CR mints a release name from its own new UID, and a chart's workload selector is
//     DERIVED FROM THE RELEASE NAME:
//
//     DaemonSet.apps "openvswitch" is invalid: spec.selector: Invalid value:
//     {"matchLabels":{"app.kubernetes.io/instance":"openvswitch-54xd86b6", ...}}:
//     field is immutable
//
//     The live object carries instance=openvswitch-d2z2v8c9 from the surviving release. The
//     selector is immutable, so the install is REFUSED.
//
//  4. so the second release does not merely sit beside the first -- it CANNOT WORK, and the
//     composition retries the upgrade forever (six revisions, none deployed)
//
// So adoption is not only about release COUNT. Adopting the survivor means the rendered selector
// is the one the live objects already carry, which is why there is no immutability error and no
// second release at all. **A changed release name is an unpatchable object**, and the version being
// absent from this identity is what lets the name stay the same across a bump.
//
// TestCompositionIdentity_ExcludesTheUIDAndTheVersion is therefore load-bearing for a reason its
// own comment did not state: not "the identity should be stable" as a principle, but "an unstable
// identity renames the release, and renaming the release renders a selector Kubernetes will not
// accept". Found by the installer session reading the full create error, which I had only seen
// truncated.
//
// The same error appears on a0-openstack-d3's mariadb, months older -- `spec.selector: field is
// immutable` on a self-heal apply, with Services bound to the failed release. Two clusters, one
// defect at different ages.
type compositionIdentity struct {
	Group     string
	Resource  string
	Name      string
	Namespace string
}

func (c compositionIdentity) String() string {
	return fmt.Sprintf("%s/%s %s/%s", c.Group, c.Resource, c.Namespace, c.Name)
}

// identityFor is the identity to look for, built from the CR itself. The GVR comes from the same
// pluralizer the post-renderer used, so the comparison is between two values produced the same way
// rather than between a stored label and a locally reconstructed plural.
func identityFor(gvr schema.GroupVersionResource, name, namespace string) compositionIdentity {
	return compositionIdentity{
		Group:     gvr.Group,
		Resource:  gvr.Resource,
		Name:      name,
		Namespace: namespace,
	}
}

// identityFromLabels reads an identity off one rendered object's labels, reporting false when the
// object does not carry a complete one.
//
// ALL FOUR OR NOTHING. A partial match is not a weaker match, it is a different claim: an object
// carrying only composition-name would match every composition of that name in the namespace,
// which is the exact confusion this type exists to remove.
func identityFromLabels(l map[string]string) (compositionIdentity, bool) {
	id := compositionIdentity{
		Group:     l[labelCompositionGroup],
		Resource:  l[labelCompositionResource],
		Name:      l[labelCompositionName],
		Namespace: l[labelCompositionNamespace],
	}
	return id.complete()
}

// identityFromValues reads the identity from the values the release was installed with, by the same
// rule: all four fields or nothing (#1098).
//
// Every install and upgrade of this controller stores them there (InjectGlobalValues), and they win
// over what the spec says under the same names. helm stores them with the revision before it runs
// anything, so they are there in every status. compositionId and compositionInstalledVersion stand
// beside them and are left out, for the reasons given at compositionIdentity.
func identityFromValues(values map[string]any) (compositionIdentity, bool) {
	global, _ := values["global"].(map[string]any)
	field := func(key string) string {
		v, _ := global[key].(string)
		return v
	}
	return compositionIdentity{
		Group:     field("compositionGroup"),
		Resource:  field("compositionResource"),
		Name:      field("compositionName"),
		Namespace: field("compositionNamespace"),
	}.complete()
}

// complete returns the identity and true when all four fields are set, and nothing otherwise.
//
// Group is legitimately empty for core-group objects, but a composition's group never is:
// compositions live under composition.krateo.io. So an empty group means that it was not recorded,
// not that the group is "".
func (c compositionIdentity) complete() (compositionIdentity, bool) {
	if c.Group == "" || c.Resource == "" || c.Name == "" || c.Namespace == "" {
		return compositionIdentity{}, false
	}
	return c, true
}

// releaseCandidate is a stored release reduced to what the adoption decision needs.
type releaseCandidate struct {
	// Name is the release name as helm holds it.
	Name string
	// Identities are the distinct composition identities the release records: those stamped on its
	// objects, or the one in its values when no object names any. Normally exactly one; more than one would mean a release rendered for two
	// compositions, which nothing produces today and which must not be adopted either way.
	Identities []compositionIdentity
	// Decoded reports whether the release's manifest could be read at all. A release whose
	// manifest cannot be decoded yields NO EVIDENCE, and no evidence must never read as
	// evidence of a match — see pickAdoptableRelease.
	Decoded bool
}

// Owns reports whether this release is recorded as the given composition's.
func (c releaseCandidate) Owns(want compositionIdentity) bool {
	for _, id := range c.Identities {
		if id == want {
			return true
		}
	}
	return false
}

// candidateFromRelease reduces a stored release to its recorded composition identities.
//
// The manifest is helm's own record of what it installed, so this reads a fact rather than
// recomputing one. It is the first source: what is deployed says whose it is.
//
// The release's values are the second, asked only when no object of a readable manifest names a
// composition (#1098). helm keeps lifecycle HOOKS out of Manifest by construction
// (releaseutil.SortManifests splits them), so a chart that has only hooks records an empty manifest.
// Without the values such a release could never be recognised: after a failed first install it was not
// installed again, and a deletion waited for ever.
//
// A manifest that cannot be decoded is NOT one that names nobody: it may name another composition. It
// stays no evidence, whatever the values say. Values that lack a field are no evidence either.
func candidateFromRelease(rel *helmconfig.Release) releaseCandidate {
	cand := releaseCandidate{Name: rel.Name}

	objs, _, err := processor.DecodeMinRelease(rel)
	if err != nil {
		return cand
	}
	cand.Decoded = true

	seen := make(map[compositionIdentity]struct{}, 1)
	for i := range objs {
		id, ok := identityFromLabels(objs[i].GetLabels())
		if !ok {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		cand.Identities = append(cand.Identities, id)
	}
	if len(cand.Identities) == 0 {
		if id, ok := identityFromValues(rel.Values); ok {
			cand.Identities = append(cand.Identities, id)
		}
	}
	return cand
}
