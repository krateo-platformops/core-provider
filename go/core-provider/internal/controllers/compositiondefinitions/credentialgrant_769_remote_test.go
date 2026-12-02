package compositiondefinitions

import (
	"context"
	"testing"

	"github.com/krateo-platformops/core-provider/apis"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #769, remote path: two remote definitions share the credentials Role when they deploy to the same
// CLUSTER. A KubernetesTarget is namespaced and resolved in its definition's own namespace, so two objects
// in different namespaces can point at one cluster, which has one Role: the identity that decides sharing
// is the cluster's (status.clusterID), not the object's. An id that is not known counts as sharing.
func TestCredentialGrantSharedByTargetClusterNotTargetObject(t *testing.T) {
	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	gvk := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "FireworksApp"}
	onTarget := func(cd compositiondefinitionsv1alpha1.CompositionDefinition, target string) compositiondefinitionsv1alpha1.CompositionDefinition {
		cd.Spec.Deploy = &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: target}}
		return cd
	}
	pullRef := func(cd compositiondefinitionsv1alpha1.CompositionDefinition) compositiondefinitionsv1alpha1.CompositionDefinition {
		cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example/fw", Version: "1.0.0",
			Credentials: &compositiondefinitionsv1alpha1.Credentials{
				PullSecretRef: &compositiondefinitionsv1alpha1.PullSecretReference{Namespace: "creds", Name: "ghcr-pull"}}}
		return cd
	}
	// Always allowed, whatever the Secret says: a passwordRef on the same Secret.
	passwordRef := func(cd compositiondefinitionsv1alpha1.CompositionDefinition) compositiondefinitionsv1alpha1.CompositionDefinition {
		cd = pullRef(cd)
		cd.Spec.Chart.Credentials = &compositiondefinitionsv1alpha1.Credentials{
			PasswordRef: &rtv1.SecretKeySelector{Reference: rtv1.Reference{Namespace: "creds", Name: "ghcr-pull"}, Key: "k"}}
		return cd
	}
	kt := func(ns, name, clusterID string) *compositiondefinitionsv1alpha1.KubernetesTarget {
		k := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		k.SetNamespace(ns)
		k.SetName(name)
		k.Status.ClusterID = clusterID
		return k
	}
	secret := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"namespace": "creds", "name": "ghcr-pull"}}} // no opt-in: revoked
	needed := func(t *testing.T, targets []*compositiondefinitionsv1alpha1.KubernetesTarget, self compositiondefinitionsv1alpha1.CompositionDefinition, siblings ...compositiondefinitionsv1alpha1.CompositionDefinition) bool {
		t.Helper()
		objs := []runtime.Object{secret}
		for _, cd := range append([]compositiondefinitionsv1alpha1.CompositionDefinition{self}, siblings...) {
			u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&cd)
			if err != nil {
				t.Fatal(err)
			}
			o := &unstructured.Unstructured{Object: u}
			o.SetGroupVersionKind(schema.GroupVersionKind{Group: compositionDefinitionsGVR.Group, Version: compositionDefinitionsGVR.Version, Kind: "CompositionDefinition"})
			objs = append(objs, o)
		}
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			compositionDefinitionsGVR: "CompositionDefinitionList", secretGVR: "SecretList"}, objs...)
		sc := runtime.NewScheme()
		if err := apis.AddToScheme(sc); err != nil {
			t.Fatal(err)
		}
		b := clientfake.NewClientBuilder().WithScheme(sc)
		for _, k := range targets {
			b = b.WithObjects(k)
		}
		got, err := (&external{mgmt: b.Build(), mgmtDynamic: dyn}).credentialGrantNeededElsewhere(&self, gvk)(context.Background(), "creds", "ghcr-pull")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	a := onTarget(pullRef(ownerCD("tenant-a", "a", 0)), "t1")
	sibling := func(ns, target string) compositiondefinitionsv1alpha1.CompositionDefinition {
		return onTarget(passwordRef(ownerCD(ns, "b", 1)), target)
	}

	// Control: the very same KubernetesTarget object, whose cluster id is not even needed.
	if !needed(t, nil, a, sibling("tenant-a", "t1")) {
		t.Fatal("control: a sibling on the same KubernetesTarget object was not counted")
	}
	// Different clusters (different UIDs): the sibling's grant is on another cluster.
	if needed(t, []*compositiondefinitionsv1alpha1.KubernetesTarget{kt("tenant-a", "t1", "uid-1"), kt("tenant-a", "t2", "uid-2")}, a, sibling("tenant-a", "t2")) {
		t.Fatal("a sibling on ANOTHER cluster was counted as sharing this cluster's grant")
	}
	if needed(t, []*compositiondefinitionsv1alpha1.KubernetesTarget{kt("tenant-a", "t1", "uid-1"), kt("tenant-b", "t1", "uid-2")}, a, sibling("tenant-b", "t1")) {
		t.Fatal("a sibling whose same-named target (another namespace) is another cluster was counted")
	}
	// Two KubernetesTarget objects in different namespaces that report the SAME cluster: one Role.
	same := []*compositiondefinitionsv1alpha1.KubernetesTarget{kt("tenant-a", "t1", "uid-1"), kt("tenant-b", "spoke", "uid-1")}
	if !needed(t, same, a, sibling("tenant-b", "spoke")) {
		t.Fatal("a sibling whose target object is another but whose cluster is the same was not counted: its grant would be deleted")
	}
	// Unknown cluster id on either side counts as sharing: nothing is deleted.
	if !needed(t, []*compositiondefinitionsv1alpha1.KubernetesTarget{kt("tenant-a", "t1", ""), kt("tenant-b", "spoke", "uid-1")}, a, sibling("tenant-b", "spoke")) {
		t.Fatal("an unknown cluster id on this target was read as a different cluster")
	}
	if !needed(t, []*compositiondefinitionsv1alpha1.KubernetesTarget{kt("tenant-a", "t1", "uid-1"), kt("tenant-b", "spoke", "")}, a, sibling("tenant-b", "spoke")) {
		t.Fatal("an unknown cluster id on the sibling's target was read as a different cluster")
	}
	if !needed(t, []*compositiondefinitionsv1alpha1.KubernetesTarget{kt("tenant-a", "t1", "uid-1")}, a, sibling("tenant-b", "spoke")) {
		t.Fatal("an unresolvable sibling target was read as a different cluster")
	}
}
