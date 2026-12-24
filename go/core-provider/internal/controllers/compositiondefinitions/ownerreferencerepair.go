package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/crd/ownerref"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	record "k8s.io/client-go/tools/events"
)

// compositionGroup is the API group of every generated kind.
const compositionGroup = "composition.krateo.io"

// sharedCompositionLabel marks a Role or RoleBinding that was created for nothing but the access to one
// composition, so it has no use without it.
const sharedCompositionLabel = "krateo.io/shared-composition"

const (
	ownerReferenceRepairEvery = 5 * time.Minute
	// goneFor is how long a composition must have been missing before the access to it is removed: two reads
	// that are this far apart. During a restore from a backup a share can be there before its composition.
	goneFor = 4 * time.Minute
	// danglingReportEvery is how often one reference that is left as it is is reported.
	danglingReportEvery = time.Hour

	eventOwnerReferenceMoved    = "OwnerReferenceMoved"
	eventOwnerReferenceDangling = "OwnerReferenceDangling"
	eventSharedAccessRemoved    = "SharedAccessRemoved"
)

// ownerReferenceRepair looks after the references whose version is not served any more: those of an update
// made by a core-provider that did not move them (#1052), and those created with a version that was already
// gone. It runs at the start of the leader and then every five minutes, for the cluster core-provider runs on.
//
// The composition exists with the reference's UID: the reference moves to a served version. It does not
// exist: a Role or RoleBinding with sharedCompositionLabel that has no other owner is deleted, whether the
// version is served or not. Anything else is only reported, on the object.
//
// Moving the reference and leaving the deletion to Kubernetes is not enough (#1061). The garbage collector looks
// again at an object that gets a new owner, not at one whose owner has the same UID under another version
// (graph_builder.go, referencesDiffs: "changed"). When it first met the reference after the version was gone,
// as after every restart, it asks for the old version for ever, and the object stays.
type ownerReferenceRepair struct {
	dyn  dynamic.Interface
	meta metadata.Interface
	disc discovery.DiscoveryInterface
	rec  record.EventRecorder
	log  logging.Logger

	reported map[string]time.Time // when dangling last reported a reference
	missing  map[string]time.Time // since when the composition of a shared object is known to be gone
}

func (r *ownerReferenceRepair) NeedLeaderElection() bool { return true }

func (r *ownerReferenceRepair) Start(ctx context.Context) error {
	for {
		if err := r.run(ctx); err != nil && ctx.Err() == nil {
			r.log.Info("Some owner references to compositions could not be repaired, trying again", "error", err.Error(), "in", ownerReferenceRepairEvery.String())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(ownerReferenceRepairEvery):
		}
	}
}

func (r *ownerReferenceRepair) run(ctx context.Context) error {
	// What this run could not see starts again, so that two reads in a row have to agree.
	missing := map[string]time.Time{}
	defer func() { r.missing = missing }()
	refs, err := ownerref.InGroup(ctx, r.dyn, compositionGroup)
	if err != nil || len(refs) == 0 {
		return err
	}
	served, err := servedCompositionKinds(r.disc)
	if err != nil {
		return err
	}
	leaving, err := versionsPendingPrune(ctx, r.dyn)
	if err != nil {
		return err
	}
	var errs []error
	existing := map[string]map[types.UID]bool{}
	for _, ref := range refs {
		kind := served[ref.Owner.Kind]
		if ref.Labels[sharedCompositionLabel] == "true" && kind.serves(versionOf(ref)) {
			// The list only spares the reads one by one: what it does not name is read again before it counts as gone.
			if _, ok := existing[ref.Owner.Kind]; !ok {
				if existing[ref.Owner.Kind], err = r.uids(ctx, kind, versionOf(ref)); err != nil {
					errs = append(errs, err)
				}
			}
			if uids := existing[ref.Owner.Kind]; uids == nil || uids[ref.Owner.UID] {
				continue
			}
		}
		errs = append(errs, r.repair(ctx, ref, kind, leaving[ref.Owner.Kind], missing))
	}
	return errors.Join(errs...)
}

// uids are the compositions of kind that exist.
func (r *ownerReferenceRepair) uids(ctx context.Context, kind servedKind, version string) (map[types.UID]bool, error) {
	out := map[types.UID]bool{}
	opts := metav1.ListOptions{Limit: 500}
	for {
		l, err := r.meta.Resource(schema.GroupVersionResource{Group: compositionGroup, Version: version, Resource: kind.plural}).List(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("listing %s: %w", kind.plural, err)
		}
		for i := range l.Items {
			out[l.Items[i].UID] = true
		}
		if opts.Continue = l.Continue; opts.Continue == "" {
			return out, nil
		}
	}
}

// versionsPendingPrune are the versions that are about to be removed, by kind: a reference that moves there
// would have to move again.
func versionsPendingPrune(ctx context.Context, dyn dynamic.Interface) (map[string]map[string]bool, error) {
	l, err := dyn.Resource(compositiondefinitionsv1alpha1.SchemeGroupVersion.WithResource("compositiondefinitions")).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing the CompositionDefinitions: %w", err)
	}
	out := map[string]map[string]bool{}
	for i := range l.Items {
		kind, _, _ := unstructured.NestedString(l.Items[i].Object, "status", "kind")
		pending, _, _ := unstructured.NestedSlice(l.Items[i].Object, "status", "servedVersionsPendingPrune")
		for _, p := range pending {
			if m, ok := p.(map[string]any); ok {
				if v, _ := m["version"].(string); v != "" {
					if out[kind] == nil {
						out[kind] = map[string]bool{}
					}
					out[kind][v] = true
				}
			}
		}
	}
	return out, nil
}

// servedKind is where one composition kind is served.
type servedKind struct {
	plural   string
	versions []string
}

// staying is the version a reference moves to: the preferred one of those that are not about to go, or of all
// when there is no other.
func (k servedKind) staying(leaving map[string]bool) string {
	var stay []string
	for _, v := range k.versions {
		if !leaving[v] {
			stay = append(stay, v)
		}
	}
	if len(stay) == 0 {
		stay = k.versions
	}
	return ownerref.Preferred(stay)
}

func (k servedKind) serves(version string) bool {
	for _, v := range k.versions {
		if v == version {
			return true
		}
	}
	return false
}

// servedCompositionKinds asks the API server which kinds it serves in the compositions' group. A group it
// could not list completely is an error: a missing version would read as one that is not served.
func servedCompositionKinds(disc discovery.DiscoveryInterface) (map[string]servedKind, error) {
	_, lists, err := disc.ServerGroupsAndResources()
	failed, partial := discovery.GroupDiscoveryFailedErrorGroups(err)
	if err != nil && !partial {
		return nil, fmt.Errorf("listing the served kinds: %w", err)
	}
	for gv, gvErr := range failed {
		if gv.Group == compositionGroup {
			return nil, fmt.Errorf("listing the served kinds of %s: %w", gv, gvErr)
		}
	}
	out := map[string]servedKind{}
	for _, l := range lists {
		gv, err := schema.ParseGroupVersion(l.GroupVersion)
		if err != nil || gv.Group != compositionGroup {
			continue
		}
		for _, res := range l.APIResources {
			if strings.Contains(res.Name, "/") {
				continue
			}
			k := out[res.Kind]
			k.plural = res.Name
			k.versions = append(k.versions, gv.Version)
			out[res.Kind] = k
		}
	}
	return out, nil
}

// repair looks after one reference. missing collects since when the composition of a shared object is gone.
func (r *ownerReferenceRepair) repair(ctx context.Context, ref ownerref.Reference, kind servedKind, leaving map[string]bool, missing map[string]time.Time) error {
	composition := ref.Owner.Kind + " " + ref.Namespace + "/" + ref.Owner.Name
	shared, isServed := ref.Labels[sharedCompositionLabel] == "true", kind.serves(versionOf(ref))
	if isServed && !shared {
		return nil // Kubernetes looks after it.
	}
	if len(kind.versions) == 0 {
		r.dangling(ref, fmt.Sprintf("it belongs to %s, and this kind is not served any more; delete it if nobody needs it", composition))
		return nil
	}
	to := kind.staying(leaving)
	owner, err := r.dyn.Resource(schema.GroupVersionResource{Group: compositionGroup, Version: to, Resource: kind.plural}).
		Namespace(ref.Namespace).Get(ctx, ref.Owner.Name, metav1.GetOptions{})
	// A path that is not served answers 404 too, but not in the API's words: that is not an answer about
	// the composition.
	if err != nil && (!apierrors.IsNotFound(err) || apierrors.HasStatusCause(err, metav1.CauseTypeUnexpectedServerResponse)) {
		return fmt.Errorf("reading the owner of %s: %w", ref, err)
	}
	exists := err == nil && owner.GetUID() == ref.Owner.UID
	switch {
	case exists && isServed:
		return nil
	case !exists && shared && ref.Owners == 1:
		return r.removeShared(ctx, ref, composition, missing)
	case !exists && !isServed:
		why := fmt.Sprintf("it belongs to %s with the UID %s, which does not exist any more; delete it if nobody needs it", composition, ref.Owner.UID)
		if ref.Owners > 1 {
			why += ", it has other owners too"
		}
		r.dangling(ref, why)
		return nil
	case !exists:
		return nil // It has other owners, and Kubernetes can look this one up.
	}
	if err := ref.MoveTo(ctx, r.dyn, compositionGroup+"/"+to); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // The object is gone.
		}
		return err
	}
	r.log.Info("Moved an owner reference to a served version", "object", ref.String(), "composition", composition, "uid", string(ref.Owner.UID), "from", ref.Owner.APIVersion, "to", to)
	r.rec.Eventf(objectOf(ref), nil, corev1.EventTypeNormal, eventOwnerReferenceMoved, "RepairOwnerReference", "%s",
		fmt.Sprintf("its owner reference to %s names %s now: %s is not served any more", composition, to, ref.Owner.APIVersion))
	return nil
}

// removeShared deletes ref's object once its composition has been gone for goneFor.
func (r *ownerReferenceRepair) removeShared(ctx context.Context, ref ownerref.Reference, composition string, missing map[string]time.Time) error {
	key := string(ref.UID) + "/" + string(ref.Owner.UID)
	since, known := r.missing[key]
	if !known {
		since = time.Now()
	}
	missing[key] = since
	if time.Since(since) < goneFor {
		return nil
	}
	if err := ref.Delete(ctx, r.dyn); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			return nil // It is gone, or somebody changed it: the next run looks again.
		}
		return err
	}
	why := fmt.Sprintf("it gave access to %s with the UID %s, which does not exist any more", composition, ref.Owner.UID)
	r.log.Info("Removed the access to a composition that does not exist any more", "object", ref.String(), "composition", composition, "uid", string(ref.Owner.UID), "missingSince", since.UTC().Format(time.RFC3339))
	r.rec.Eventf(objectOf(ref), nil, corev1.EventTypeNormal, eventSharedAccessRemoved, "RepairOwnerReference", "%s", ref.String()+" was deleted: "+why)
	return nil
}

func (r *ownerReferenceRepair) dangling(ref ownerref.Reference, why string) {
	key := string(ref.UID) + "/" + string(ref.Owner.UID)
	if at, ok := r.reported[key]; ok && time.Since(at) < danglingReportEvery {
		return
	}
	if r.reported == nil {
		r.reported = map[string]time.Time{}
	}
	r.reported[key] = time.Now()
	r.log.Info("Left an owner reference as it is", "object", ref.String(), "reference", ref.Owner.APIVersion, "why", why)
	r.rec.Eventf(objectOf(ref), nil, corev1.EventTypeWarning, eventOwnerReferenceDangling, "RepairOwnerReference", "%s", why)
}

func versionOf(ref ownerref.Reference) string {
	return strings.TrimPrefix(ref.Owner.APIVersion, compositionGroup+"/")
}

func objectOf(ref ownerref.Reference) *metav1.PartialObjectMetadata {
	kind := map[string]string{"roles": "Role", "rolebindings": "RoleBinding"}[ref.Object.Resource]
	return &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: ref.Object.GroupVersion().String(), Kind: kind},
		ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name, UID: ref.UID},
	}
}
