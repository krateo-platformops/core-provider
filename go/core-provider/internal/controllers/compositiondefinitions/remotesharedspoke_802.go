package compositiondefinitions

import (
	"context"
	"fmt"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositionmirror"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// #802. A remote definition's generated CRD is on its SPOKE, and it is not dedicated to that definition:
// two remote definitions that generate one Kind (in one namespace or in two) and deploy to the same
// cluster share one CRD there, and deleting the CRD deletes every instance of the Kind on that spoke,
// whoever owns them. So the remote delete applies the rule the local delete applies on the hub
// (kindReferencedElsewhere): the CRD stays while another live definition of the Kind uses the same
// cluster, and the instances it removes are only its own.
//
// Which definitions share a spoke is decided by cluster identity, not by name. A KubernetesTarget is
// namespaced and resolved in its definition's namespace, so two targets with different names, or in
// different namespaces, can point at one cluster. The identity is the one the KubernetesTarget reconciler
// records on every probe, status.clusterID (the UID of the cluster's kube-system Namespace).

// remoteKindSharedOnSpoke reports whether a live remote definition other than cr still needs the
// generated Kind gk on the spoke cr deploys to, so cr's delete must leave the CRD there. The Kind rule
// is the local one (referencesKind: group and kind, any version, judged from status, then spec, then
// chart); only the population differs.
//
// An error means it could not be told: the definitions cannot be listed, or a target's identity cannot
// be resolved. The caller returns it and the finalizer stays, never "not shared".
func (e *external) remoteKindSharedOnSpoke(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gk schema.GroupKind) (keepReason, error) {
	cds, err := e.liveDefinitions(ctx)
	if err != nil {
		return keepReason{}, err
	}
	return referencesKind(ctx, cr, cds, gk, e.chartGroupKind, kindScope{
		remote: true,
		sameSpoke: func(other *compositiondefinitionsv1alpha1.CompositionDefinition) (bool, error) {
			return e.sameSpoke(ctx, cr, other)
		},
	})
}

// sameSpoke reports whether two remote definitions deploy to the same cluster. The same KubernetesTarget
// (namespace and name) is the same cluster without a lookup. Otherwise the two targets' recorded
// status.clusterID are compared, and a target that is unreadable or has not recorded one is an error:
// absence is "unknown", never "a different cluster" (KubernetesTargetStatus.ClusterID).
func (e *external) sameSpoke(ctx context.Context, a, b *compositiondefinitionsv1alpha1.CompositionDefinition) (bool, error) {
	if a.Namespace == b.Namespace && a.Spec.Deploy.TargetRef.Name == b.Spec.Deploy.TargetRef.Name {
		return true, nil
	}
	ida, err := e.recordedClusterID(ctx, a)
	if err != nil {
		return false, err
	}
	idb, err := e.recordedClusterID(ctx, b)
	if err != nil {
		return false, err
	}
	return ida == idb, nil
}

// recordedClusterID is the status.clusterID of the KubernetesTarget cd deploys to.
func (e *external) recordedClusterID(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition) (string, error) {
	name := cd.Spec.Deploy.TargetRef.Name
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := e.mgmt.Get(ctx, client.ObjectKey{Namespace: cd.Namespace, Name: name}, kt); err != nil {
		return "", fmt.Errorf("reading KubernetesTarget %s/%s to identify the cluster %s/%s deploys to: %w", cd.Namespace, name, cd.Namespace, cd.Name, err)
	}
	if kt.Status.ClusterID == "" {
		return "", fmt.Errorf("KubernetesTarget %s/%s has not recorded status.clusterID, so whether %s/%s shares a cluster with another definition cannot be told", cd.Namespace, name, cd.Namespace, cd.Name)
	}
	return kt.Status.ClusterID, nil
}

// ownedOnSpoke returns the predicate for the instances of gvr on the spoke that are cr's to remove: the
// rule the reflector's teardown applies to cr's mirrors, through the same code.
func (e *external) ownedOnSpoke(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource, gk schema.GroupKind) (func(*unstructured.Unstructured) bool, error) {
	return compositionmirror.OwnsSpokeInstance(ctx, e.mgmt, e.mgmtDynamic, cr, gvr, gk)
}

// spokeScope narrows the instances a remote Delete works on. With nothing else of the Kind on the spoke
// (owns is nil) it is every instance: the CRD goes with them and Undeploy refuses to remove it while any
// remain. With another definition of the Kind on the same spoke it is only cr's own; the rest are that
// definition's, or cannot be attributed, and stay.
func spokeScope(ul *unstructured.UnstructuredList, owns func(*unstructured.Unstructured) bool) *unstructured.UnstructuredList {
	if owns == nil {
		return ul
	}
	var kept []unstructured.Unstructured
	for i := range ul.Items {
		if owns(&ul.Items[i]) {
			kept = append(kept, ul.Items[i])
		}
	}
	ul.Items = kept
	return ul
}
