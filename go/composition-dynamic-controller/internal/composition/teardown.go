package composition

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	helmconfig "github.com/krateo-platformops/plumbing/helm"

	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// pendingChild is a managed child that has been asked to delete but is still holding its finalizer.
type pendingChild struct {
	id       string
	since    time.Time // the child's own deletionTimestamp
	hasSince bool
}

// drainFinalizerBoundChildren deletes the composition's finalizer-bearing managed children FIRST and
// reports the ones still holding their finalizer (krateo-core-provider#108).
//
// Why this must happen before `helm uninstall`:
//
// helm sorts a release's manifests by kind, and kinds it does not know go LAST — from helm's own
// kind_sorter.go, "unknown kind is last". `Secret` is a known kind at position 32 of UninstallOrder,
// while a composition's custom resources (git.krateo.io LocalResource, github.krateo.io Repository,
// ...) are unknown kinds. So a plain uninstall deletes the credential Secret BEFORE the resources
// that need those credentials to tear their own remote state down. The child's provider then cannot
// Connect, so it can never finalize:
//
//	connect failed: retrieving .toRepo username: cannot get <name>-git-username secret:
//	Secret "<name>-git-username" not found
//
// On krateo-057 that stranded 11 children of four deleted BuilderPublish claims — finalizers held for
// six days, reconcile-erroring every few seconds, with no parent left to fix them.
//
// The selector is "has finalizers", deliberately, rather than a kind list. A finalizer IS the
// resource declaring "I have work to do before I can go", so it is exactly the set that can strand;
// everything else deletes instantly and needs no ordering. It also derives the risk set from the
// live cluster instead of a hardcoded list that would rot as new providers appear — and it
// self-evidently never touches the credential Secret, which carries no finalizer and must survive
// until the children that need it are gone.
//
// FAIL-SAFE: every uncertainty degrades to today's behaviour. An unreadable status.managed, a failed
// GET, a Forbidden, a missing REST mapping — all are skipped, so the caller falls through to a plain
// uninstall. This can only ever ADD successful cleanups, never block a deletion that works today.
//
// AUDIT (#1016). The DELETE this sends is the controller's own write, so it is recorded here, when it is
// sent, under the action of the operation it belongs to (helm.uninstall): the provider's external call
// comes after it. The uid is the one of the object that was read, and the request carries it as a
// precondition, so the record can only name the object that was deleted. The second return value is what
// every read of this pass showed; the uninstall's own records are corrected with it (teardownReads).
func (h *handler) drainFinalizerBoundChildren(ctx context.Context, dyn dynamic.Interface, mg *unstructured.Unstructured) ([]pendingChild, teardownReads) {
	log := xcontext.Logger(ctx)
	reads := teardownReads{}

	managed, found, _ := unstructured.NestedSlice(mg.Object, "status", "managed")
	if !found || len(managed) == 0 {
		return nil, reads
	}

	var pending []pendingChild
	for _, m := range managed {
		ref, ok := m.(map[string]any)
		if !ok {
			continue
		}
		apiVersion := stringField(ref, "apiVersion")
		resource := stringField(ref, "resource")
		name := stringField(ref, "name")
		namespace := stringField(ref, "namespace")
		if apiVersion == "" || resource == "" || name == "" {
			continue
		}
		gv, err := schema.ParseGroupVersion(apiVersion)
		if err != nil {
			continue
		}

		var ri dynamic.ResourceInterface = dyn.Resource(gv.WithResource(resource))
		if namespace != "" {
			ri = dyn.Resource(gv.WithResource(resource)).Namespace(namespace)
		}

		obj, err := ri.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			// Already gone (NotFound) or unreadable (Forbidden / no mapping): nothing to drain.
			if apierrors.IsNotFound(err) {
				reads.gone(gv.Group, resource, namespace, name)
			}
			continue
		}
		reads.live(gv.Group, resource, namespace, name, string(obj.GetUID()))
		if obj.GetAnnotations()["helm.sh/resource-policy"] == "keep" {
			// #482: helm never deletes a kept resource, so the drain must not either. Pre-deleting it
			// would destroy exactly what the chart asked to keep beyond the release (openstack's root
			// openstack-credential-identity-admin ExternalSecret carries keep).
			continue
		}
		if obj.GetAnnotations()[compositionMeta.AnnotationKeyTeardown] == compositionMeta.TeardownWithRelease {
			// #482: the chart says helm deletes this child with the release, after the pre-delete
			// hooks. An ExternalSecret whose target Secret a hook reads carries ESO's finalizer, and
			// pre-deleting it garbage-collected the Secret before the hook ran (osh-052, glance).
			continue
		}
		if !hasProviderFinalizer(obj.GetFinalizers()) {
			// No finalizer, or only Kubernetes' own protection finalizers => nothing for a provider
			// to clean up first. A finalizer-free child deletes instantly in helm's sweep (crucially
			// the credential Secret, so we never pull it out early). A protection finalizer such as
			// kubernetes.io/pvc-protection only waits for a consumer that helm itself removes, so
			// draining it could only ever wait out the grace (#482: 5 min on a PVC in use).
			continue
		}

		p := pendingChild{id: childID(ref)}
		if ts := obj.GetDeletionTimestamp(); ts != nil {
			p.since, p.hasSince = ts.Time, true
		} else {
			// Not yet asked to delete — ask now, while its dependencies still exist.
			uid := obj.GetUID()
			err := ri.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
			if apierrors.IsConflict(err) && replaced(ctx, ri, name, uid) {
				// Another object took the name between the read and the request, or the child went away.
				// Nothing was deleted; it stays pending, so the next pass reads what is there now.
				h.audit.CountExcluded(ctx, auditrec.ActionUninstall, auditrec.ExcludedConflictRetried, 1)
				log.Debug("child teardown: the child was replaced under the same name, reading it again", "child", p.id)
			} else {
				h.audit.RecordChildDelete(ctx, auditrec.ActionUninstall, gv.WithResource(resource), obj, err, mg)
				if err != nil && !apierrors.IsNotFound(err) {
					log.Debug("child teardown: delete failed, leaving it to helm", "child", p.id, "error", err.Error())
					continue
				}
			}
			p.since, p.hasSince = time.Now(), true
		}
		pending = append(pending, p)
	}
	return pending, reads
}

// replaced reports whether the object the DELETE named by uid is no longer the one under that name. It
// tells the two meanings of a 409 apart: a failed precondition, and an admission webhook that refuses with
// that code, which would be refused again on every pass and keep the teardown waiting for ever. When the
// object cannot be read the answer is no: the refusal is recorded and helm asks for the child.
func replaced(ctx context.Context, ri dynamic.ResourceInterface, name string, uid types.UID) bool {
	now, err := ri.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return apierrors.IsNotFound(err)
	}
	return now.GetUID() != uid
}

// teardownReads is what this pass's reads of the managed children showed, by group/resource/namespace/name:
// the uid of a live child, "" for one that was already gone. A child that could not be read is absent.
type teardownReads map[string]string

func teardownReadKey(group, resource, namespace, name string) string {
	return group + "/" + resource + "/" + namespace + "/" + name
}

func (c teardownReads) live(group, resource, namespace, name, uid string) {
	c[teardownReadKey(group, resource, namespace, name)] = uid
}

func (c teardownReads) gone(group, resource, namespace, name string) {
	c[teardownReadKey(group, resource, namespace, name)] = ""
}

// correct returns an uninstall's result with the verdicts the audit may record (#1016), and how many it
// left out. helm knows its children from the release manifest only: a deleted child's verdict has no uid,
// and a child that was already gone counts as deleted, because helm tolerates the 404.
//   - A child this pass's read found gone is left out: this uninstall deleted nothing there. One the drain
//     deleted has its record already, from the pass that sent the DELETE. This needs no memory, so a
//     restart between two passes changes nothing.
//   - A child the read found live gets that uid. helm sends its DELETE without a precondition, so for a
//     child recreated within those moments the record would name the old one.
func (c teardownReads) correct(op *helmconfig.OperationResult) (*helmconfig.OperationResult, int) {
	if op == nil || len(c) == 0 {
		return op, 0
	}
	out, left := *op, 0
	out.Objects = make([]helmconfig.ObjectVerdict, 0, len(op.Objects))
	for _, v := range op.Objects {
		uid, read := c[teardownReadKey(v.Group, v.Resource, v.Namespace, v.Name)]
		if read && v.Change == helmconfig.ChangeDeleted {
			if uid == "" {
				left++
				continue
			}
			if v.UID == "" {
				v.UID = uid
			}
		}
		out.Objects = append(out.Objects, v)
	}
	return &out, left
}

// drainedFor returns how long the longest-waiting pending child has been deleting. Elapsed time
// comes from the children's own deletionTimestamps — stamped by the apiserver — so the wait is
// stateless and survives a controller restart mid-teardown.
func drainedFor(pending []pendingChild, now time.Time) time.Duration {
	var longest time.Duration
	for _, p := range pending {
		if !p.hasSince {
			continue
		}
		if d := now.Sub(p.since); d > longest {
			longest = d
		}
	}
	return longest
}

// pendingIDs renders the pending children for a message, capped so a large composition does not
// produce an unreadable error.
func pendingIDs(pending []pendingChild) string {
	ids := make([]string, 0, len(pending))
	for _, p := range pending {
		ids = append(ids, p.id)
	}
	return joinCap(ids, 3)
}

// waitingForChildrenErr is returned while children are still finalizing, to requeue the composition.
func waitingForChildrenErr(pending []pendingChild, waited time.Duration) error {
	return fmt.Errorf("waiting for %d managed child(ren) to finalize before uninstalling (%s; waiting %s)",
		len(pending), pendingIDs(pending), waited.Truncate(time.Second))
}

// hasProviderFinalizer reports whether finalizers include one that is not Kubernetes' own: a
// provider's "I have work to do before I can go", the case #108's drain exists for. Kubernetes'
// built-in finalizers (kubernetes.io/*, "kubernetes", "foregroundDeletion", "orphan") protect an
// object while something else still uses it, or govern garbage collection; none of them finishes
// before helm uninstall removes the object's consumers (#482).
func hasProviderFinalizer(finalizers []string) bool {
	for _, f := range finalizers {
		switch {
		case strings.HasPrefix(f, "kubernetes.io/"), f == "kubernetes", f == metav1.FinalizerDeleteDependents, f == metav1.FinalizerOrphanDependents:
			continue
		default:
			return true
		}
	}
	return false
}
