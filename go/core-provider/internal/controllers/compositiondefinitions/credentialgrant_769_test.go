package compositiondefinitions

import (
	"context"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// #769: which definitions share the credentials Role a revoked opt-in would delete.
func TestCredentialGrantNeededElsewhere(t *testing.T) {
	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	gvk := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "FireworksApp"}
	withPull := func(cd compositiondefinitionsv1alpha1.CompositionDefinition, name string) compositiondefinitionsv1alpha1.CompositionDefinition {
		cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example/fw", Version: "1.0.0",
			Credentials: &compositiondefinitionsv1alpha1.Credentials{
				PullSecretRef: &compositiondefinitionsv1alpha1.PullSecretReference{Namespace: "creds", Name: name}}}
		return cd
	}
	secret := func(allowed string) *unstructured.Unstructured {
		md := map[string]any{"namespace": "creds", "name": "ghcr-pull"}
		if allowed != "" {
			md["annotations"] = map[string]any{pullsecret.AllowedNamespacesAnnotation: allowed}
		}
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": md}}
	}
	self := withPull(ownerCD("tenant-a", "fw", 0), "ghcr-pull")
	run := func(t *testing.T, sec *unstructured.Unstructured, siblings ...compositiondefinitionsv1alpha1.CompositionDefinition) bool {
		t.Helper()
		objs := []runtime.Object{}
		if sec != nil {
			objs = append(objs, sec)
		}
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
		got, err := (&external{mgmtDynamic: dyn}).credentialGrantNeededElsewhere(&self, gvk)(context.Background(), "creds", "ghcr-pull")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	sibling := withPull(ownerCD("tenant-b", "fw", 1), "ghcr-pull")

	if run(t, secret("tenant-a"), sibling) {
		t.Error("a sibling the Secret does not list was counted as needing the grant")
	}
	if !run(t, secret("tenant-a,tenant-b"), sibling) {
		t.Error("control: a sibling the Secret lists was not counted as needing the grant")
	}
	if run(t, secret("tenant-a,tenant-b"), deleting(sibling)) {
		t.Error("a sibling being deleted was counted as needing the grant")
	}
	if run(t, secret("tenant-a,tenant-b"), remoteCD(sibling)) {
		t.Error("a remote sibling (another placement, its own Role) was counted as needing the local grant")
	}
	if run(t, secret("tenant-a,tenant-b"), withPull(ownerCD("tenant-b", "fw", 1), "another-secret")) {
		t.Error("a sibling naming another Secret was counted as needing this grant")
	}
	other := withPull(ownerCD("tenant-b", "other", 1), "ghcr-pull")
	other.Spec.Chart.Url = "oci://example/other"
	if run(t, secret("tenant-a,tenant-b"), other) {
		t.Error("a definition on another Kind+version was counted as sharing the Role")
	}
	if run(t, secret("tenant-a")) {
		t.Error("with no sibling at all the grant was counted as needed")
	}
}
