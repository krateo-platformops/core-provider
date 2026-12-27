package deploy

import (
	"context"
	"testing"

	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #768, one test per writer of a target namespace: an existing namespace with a PSA label and an
// annotation keeps both and its resourceVersion, and the writer did not write to namespaces at all.

func existingNS(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{
			"name": name, "uid": "ns-uid-" + name, "resourceVersion": "42",
			"labels":      map[string]any{"pod-security.kubernetes.io/enforce": "restricted"},
			"annotations": map[string]any{"argocd.argoproj.io/tracking-id": "x"},
		},
	}}
}

func assertNamespaceUntouched(t *testing.T, dyn *dynamicfake.FakeDynamicClient, name string) {
	t.Helper()
	if w := namespaceWrites(targetWrites(dyn)); len(w) != 0 {
		t.Fatalf("the writer wrote to an existing namespace: %v", w)
	}
	got, err := dyn.Resource(namespaceGVR).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetLabels()["pod-security.kubernetes.io/enforce"] != "restricted" || got.GetAnnotations()["argocd.argoproj.io/tracking-id"] != "x" {
		t.Fatalf("labels/annotations changed: %v / %v", got.GetLabels(), got.GetAnnotations())
	}
	if got.GetResourceVersion() != "42" {
		t.Fatalf("resourceVersion moved: %s", got.GetResourceVersion())
	}
}

func TestProjectChartInspector_ExistingNamespaceIsNotModified_768(t *testing.T) {
	coords := ChartInspectorCoords{Name: "ci", Namespace: "krateo-system", Port: 8081}
	hub := fake.NewClientBuilder().WithScheme(seedScheme(t)).WithObjects([]client.Object{
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system"}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system"},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "hub-image"}}}}}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system"}},
	}...).Build()
	dyn, spoke := spokeOf(t, nil, existingNS("krateo-system"))
	if err := ProjectChartInspector(context.Background(), hub, spoke, dyn, coords, ownHub); err != nil {
		t.Fatal(err)
	}
	if _, err := dyn.Resource(deploymentGVR).Namespace("krateo-system").Get(context.Background(), "ci", metav1.GetOptions{}); err != nil {
		t.Fatalf("control: the projection did not run: %v", err)
	}
	assertNamespaceUntouched(t, dyn, "krateo-system")
}

func TestProjectChartInspector_AbsentNamespaceIsCreatedWithTheHubLabel_768(t *testing.T) {
	coords := ChartInspectorCoords{Name: "ci", Namespace: "krateo-system", Port: 8081}
	hub := fake.NewClientBuilder().WithScheme(seedScheme(t)).WithObjects([]client.Object{
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system"}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system"},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "hub-image"}}}}}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system"}},
	}...).Build()
	dyn, spoke := spokeOf(t, nil)
	if err := ProjectChartInspector(context.Background(), hub, spoke, dyn, coords, ownHub); err != nil {
		t.Fatal(err)
	}
	got, err := dyn.Resource(namespaceGVR).Get(context.Background(), "krateo-system", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetLabels()[SeededByHubLabel] != ownHub {
		t.Fatalf("labels = %v, want %s=%s", got.GetLabels(), SeededByHubLabel, ownHub)
	}
}

func TestProjectChartCredential_ExistingNamespaceIsNotModified_768(t *testing.T) {
	hub := credFake(secretObj("creds", "chart-pw", nil, map[string]any{"token": b64Secret}))
	spoke := credFake(existingNS("creds"))
	if err := ProjectChartCredential(context.Background(), hub, spoke, "team", "a", credChart("creds", "chart-pw", "token")); err != nil {
		t.Fatal(err)
	}
	if _, ok := getSpokeSecret(spoke, "creds", "chart-pw"); !ok {
		t.Fatal("control: the projection did not run")
	}
	assertNamespaceUntouched(t, spoke, "creds")
}

func TestProjectPullSecret_ExistingNamespaceIsNotModified_768(t *testing.T) {
	hub := credFake(hubPullSecret("kube-system", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "team"}))
	spoke := credFake(existingNS("kube-system"))
	if err := project(t, hub, spoke, "team", "app", "kube-system", "ghcr-pull"); err != nil {
		t.Fatal(err)
	}
	if _, err := spoke.Resource(secretGVR).Namespace("kube-system").Get(context.Background(), "ghcr-pull", metav1.GetOptions{}); err != nil {
		t.Fatalf("control: the projection did not run: %v", err)
	}
	assertNamespaceUntouched(t, spoke, "kube-system")
}

// The two writers with no hub id create the namespace without an ownership label.
func TestProjectCredentialAndPullSecret_AbsentNamespaceIsCreatedUnlabelled_768(t *testing.T) {
	spoke := credFake()
	hub := credFake(secretObj("creds", "chart-pw", nil, map[string]any{"token": b64Secret}))
	if err := ProjectChartCredential(context.Background(), hub, spoke, "team", "a", credChart("creds", "chart-pw", "token")); err != nil {
		t.Fatal(err)
	}
	got, err := spoke.Resource(namespaceGVR).Get(context.Background(), "creds", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("namespace not created: %v", err)
	}
	if len(got.GetLabels()) != 0 {
		t.Fatalf("labels = %v, want none", got.GetLabels())
	}
}
