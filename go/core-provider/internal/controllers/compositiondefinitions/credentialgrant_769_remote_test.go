package compositiondefinitions

import (
	"context"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// #769, remote path: a remote definition shares the credentials Role only with definitions of the SAME
// KubernetesTarget. The target is namespaced and resolved in the referencing definition's own namespace,
// so its identity is (definition namespace, targetRef name). Matching on remoteness alone counted a
// definition on another target as a sibling, which kept the revoked grant on this one forever.
func TestCredentialGrantSharedOnlyWithinOneKubernetesTarget(t *testing.T) {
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
	secret := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"namespace": "creds", "name": "ghcr-pull"}}} // no opt-in: revoked
	needed := func(t *testing.T, self compositiondefinitionsv1alpha1.CompositionDefinition, siblings ...compositiondefinitionsv1alpha1.CompositionDefinition) bool {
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
		got, err := (&external{mgmtDynamic: dyn}).credentialGrantNeededElsewhere(&self, gvk)(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	a := onTarget(pullRef(ownerCD("tenant-a", "a", 0)), "t1")
	// Control: the same target in the same namespace, and the sibling still allowed, keeps the grant.
	if !needed(t, a, onTarget(passwordRef(ownerCD("tenant-a", "b", 1)), "t1")) {
		t.Fatal("control: a sibling on the same KubernetesTarget that still needs the Secret was not counted")
	}
	// Another target in the same namespace is another cluster.
	if needed(t, a, onTarget(passwordRef(ownerCD("tenant-a", "b", 1)), "t2")) {
		t.Fatal("a sibling on ANOTHER KubernetesTarget was counted as sharing this target's grant")
	}
	// The same target NAME in another namespace is another KubernetesTarget object.
	if needed(t, a, onTarget(passwordRef(ownerCD("tenant-b", "b", 1)), "t1")) {
		t.Fatal("a sibling whose targetRef resolves in another namespace was counted as the same target")
	}
}
