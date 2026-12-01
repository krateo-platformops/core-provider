package compositiondefinitions

import (
	"context"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// #759 WIRING. internal/tools/deploy tests ProjectChartCredential and DeleteProjectedChartCredential
// directly; these tests say the remote seed and teardown CALL them. The registry, the chart getter and
// the cdc ConfigMap template are replaced through external.remoteHooks (they need real infrastructure);
// the credential steps are the real ones, run against fake hub and spoke clients, so the assertion is
// on the Secret the spoke ends up with, not on a call count.

var (
	wiringSecretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	wiringNSGVR     = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	wiringCDGVR     = schema.GroupVersionResource{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions"}
)

func wiringFake(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		wiringSecretGVR: "SecretList", wiringNSGVR: "NamespaceList", wiringCDGVR: "CompositionDefinitionList",
	}, objs...)
}

func wiringSecret(labels map[string]any) *unstructured.Unstructured {
	md := map[string]any{"namespace": "creds", "name": "chart-pw"}
	if labels != nil {
		md["labels"] = labels
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": md,
		"data": map[string]any{"token": "czNjcmV0"}}} // "s3cret"
}

func wiringShadow() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "core.krateo.io/v1alpha1", "kind": "CompositionDefinition",
		"metadata": map[string]any{"namespace": "team", "name": "app"},
		"spec": map[string]any{"chart": map[string]any{"credentials": map[string]any{
			"passwordRef": map[string]any{"namespace": "creds", "name": "chart-pw", "key": "token"}}}},
	}}
}

func wiringCD(remote, withCredential bool) *compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "app"},
		Spec: compositiondefinitionsv1alpha1.CompositionDefinitionSpec{
			Chart: &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://registry.example/charts/app", Version: "1.0.0"},
		},
	}
	if withCredential {
		cd.Spec.Chart.Credentials = &compositiondefinitionsv1alpha1.Credentials{
			Username:    "u",
			PasswordRef: &rtv1.SecretKeySelector{Reference: rtv1.Reference{Namespace: "creds", Name: "chart-pw"}, Key: "token"},
		}
	}
	if remote {
		cd.Spec.Deploy = &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: "spoke"}}
	}
	return cd
}

func wiringHooks() remoteSeedHooks {
	return remoteSeedHooks{
		hubID: func(context.Context, client.Reader) (string, error) { return "hub-uid", nil },
		packageURL: func(context.Context, dynamic.Interface, *compositiondefinitionsv1alpha1.ChartInfo, string) (string, error) {
			return "oci://registry.example/charts/app:1.0.0", nil
		},
		seedTarget:       func(context.Context, client.Client, dynamic.Interface, deploy.RemoteSeedOptions) error { return nil },
		projectInspector: func(context.Context, client.Client, client.Client, dynamic.Interface) error { return nil },
		// #764: the finalizer step needs a KubernetesTarget on the hub; the tests that look at it set the real step.
		ensureTargetGuard: func(context.Context, client.Client, string, string) error { return nil },
		teardownSeed:      func(context.Context, client.Client, dynamic.Interface, string, string) error { return nil },
	}
}

func spokeHasSecret(spoke dynamic.Interface) (*unstructured.Unstructured, bool) {
	u, err := spoke.Resource(wiringSecretGVR).Namespace("creds").Get(context.Background(), "chart-pw", metav1.GetOptions{})
	return u, err == nil
}

// A remote definition with a passwordRef: seedRemoteTargetIfNeeded leaves the Secret on the spoke.
func TestSeedRemoteTargetIfNeeded_ProjectsTheChartCredential_759(t *testing.T) {
	spoke := wiringFake()
	e := &external{mgmtDynamic: wiringFake(wiringSecret(nil)), dynamic: spoke, remoteHooks: wiringHooks()}

	if err := e.seedRemoteTargetIfNeeded(context.Background(), wiringCD(true, true), schema.GroupVersionResource{}, schema.GroupVersionKind{}); err != nil {
		t.Fatal(err)
	}
	got, ok := spokeHasSecret(spoke)
	if !ok {
		t.Fatal("seedRemoteTargetIfNeeded did not project the chart credential Secret to the spoke")
	}
	if v, _, _ := unstructured.NestedString(got.Object, "data", "token"); v != "czNjcmV0" {
		t.Fatalf("projected value = %q", v)
	}
}

// A local definition projects nothing, even when it names a credential.
func TestSeedRemoteTargetIfNeeded_LocalDefinitionProjectsNothing_759(t *testing.T) {
	spoke := wiringFake()
	e := &external{mgmtDynamic: wiringFake(wiringSecret(nil)), dynamic: spoke, remoteHooks: wiringHooks()}
	if err := e.seedRemoteTargetIfNeeded(context.Background(), wiringCD(false, true), schema.GroupVersionResource{}, schema.GroupVersionKind{}); err != nil {
		t.Fatal(err)
	}
	if len(spoke.Actions()) != 0 {
		t.Fatalf("spoke touched for a local definition: %v", spoke.Actions())
	}
}

// Teardown of the only remote definition naming the Secret removes the copy.
func TestTeardownRemoteSeedIfNeeded_RemovesTheProjectedChartCredential_759(t *testing.T) {
	spoke := wiringFake(wiringSecret(map[string]any{deploy.ProjectedByLabel: deploy.ProjectedByValue}), wiringShadow())
	e := &external{dynamic: spoke, remoteHooks: wiringHooks()}

	if err := e.teardownRemoteSeedIfNeeded(context.Background(), wiringCD(true, true)); err != nil {
		t.Fatal(err)
	}
	if _, ok := spokeHasSecret(spoke); ok {
		t.Fatal("teardownRemoteSeedIfNeeded left the projected chart credential on the spoke")
	}
}
