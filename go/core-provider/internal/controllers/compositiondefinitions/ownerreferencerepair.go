package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/krateo-platformops/core-provider/internal/tools/crd/ownerref"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	record "k8s.io/client-go/tools/events"
)

// compositionGroup is the API group of every generated kind.
const compositionGroup = "composition.krateo.io"

// sharedCompositionLabel marks a Role or RoleBinding that was created for nothing but the access to one
// composition, so it has no use without it.
const sharedCompositionLabel = "krateo.io/shared-composition"

const (
	ownerReferenceRepairEvery = 5 * time.Minute
	// danglingReportEvery is how often one reference that is left as it is is reported.
	danglingReportEvery = time.Hour

	eventOwnerReferenceMoved    = "OwnerReferenceMoved"
	eventOwnerReferenceDangling = "OwnerReferenceDangling"
)

// ownerReferenceRepair looks after the references whose version is not served any more: those of an update
// made by a core-provider that did not move them (#1052), and those created with a version that was already
// gone. It runs at the start of the leader and then every five minutes, for the cluster core-provider runs on.
//
// The composition exists with the reference's UID: the reference moves to a served version. It does not
// exist: a Role or RoleBinding with sharedCompositionLabel is moved too, and Kubernetes, which can now look
// the owner up, removes it. Nothing is deleted here. Anything else is only reported, on the object.
type ownerReferenceRepair struct {
	dyn  dynamic.Interface
	disc discovery.DiscoveryInterface
	rec  record.EventRecorder
	log  logging.Logger

	reported map[string]time.Time // when dangling last reported a reference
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
	refs, err := ownerref.InGroup(ctx, r.dyn, compositionGroup)
	if err != nil || len(refs) == 0 {
		return err
	}
	served, err := servedCompositionKinds(r.disc)
	if err != nil {
		return err
	}
	var errs []error
	for _, ref := range refs {
		errs = append(errs, r.repair(ctx, ref, served[ref.Owner.Kind]))
	}
	return errors.Join(errs...)
}

// servedKind is where one composition kind is served.
type servedKind struct {
	plural   string
	versions []string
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

func (r *ownerReferenceRepair) repair(ctx context.Context, ref ownerref.Reference, kind servedKind) error {
	composition := ref.Owner.Kind + " " + ref.Namespace + "/" + ref.Owner.Name
	if kind.serves(strings.TrimPrefix(ref.Owner.APIVersion, compositionGroup+"/")) {
		return nil
	}
	if len(kind.versions) == 0 {
		r.dangling(ref, fmt.Sprintf("it belongs to %s, and this kind is not served any more; delete it if nobody needs it", composition))
		return nil
	}
	to := ownerref.Preferred(kind.versions)
	owner, err := r.dyn.Resource(schema.GroupVersionResource{Group: compositionGroup, Version: to, Resource: kind.plural}).
		Namespace(ref.Namespace).Get(ctx, ref.Owner.Name, metav1.GetOptions{})
	// A path that is not served answers 404 too, but not in the API's words: that is not an answer about
	// the composition.
	if err != nil && (!apierrors.IsNotFound(err) || apierrors.HasStatusCause(err, metav1.CauseTypeUnexpectedServerResponse)) {
		return fmt.Errorf("reading the owner of %s: %w", ref, err)
	}
	exists := err == nil && owner.GetUID() == ref.Owner.UID
	if !exists && ref.Labels[sharedCompositionLabel] != "true" {
		r.dangling(ref, fmt.Sprintf("it belongs to %s with the UID %s, which does not exist any more; delete it if nobody needs it", composition, ref.Owner.UID))
		return nil
	}
	if err := ref.MoveTo(ctx, r.dyn, compositionGroup+"/"+to); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // The object is gone.
		}
		return err
	}
	msg := fmt.Sprintf("its owner reference to %s names %s now: %s is not served any more", composition, to, ref.Owner.APIVersion)
	if !exists {
		msg += "; that composition does not exist any more, so Kubernetes removes this object"
	}
	r.log.Info("Moved an owner reference to a served version", "object", ref.String(), "composition", composition, "uid", string(ref.Owner.UID), "compositionExists", exists, "from", ref.Owner.APIVersion, "to", to)
	r.rec.Eventf(objectOf(ref), nil, corev1.EventTypeNormal, eventOwnerReferenceMoved, "RepairOwnerReference", "%s", msg)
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

func objectOf(ref ownerref.Reference) *metav1.PartialObjectMetadata {
	kind := map[string]string{"roles": "Role", "rolebindings": "RoleBinding"}[ref.Object.Resource]
	return &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: ref.Object.GroupVersion().String(), Kind: kind},
		ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name, UID: ref.UID},
	}
}
