package deploy

import (
	"context"
	"errors"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

// #766. Who owns what a remote seed puts on a target, and a target that is the hub.
//
// The spoke is a fake dynamic client (what the seed writes through) next to a fake typed client (what
// the teardown deletes through). Both are built from the same objects, so a test asserts on the
// objects each ends with and, for "no write", on the dynamic fake's recorded actions.

const (
	ownHub   = "hub-uid-1"
	otherHub = "hub-uid-2"
	crdName  = "compositiondefinitions.core.krateo.io"
)

var ownershipListKinds = map[schema.GroupVersionResource]string{
	namespaceGVR:             "NamespaceList",
	crdGVR:                   "CustomResourceDefinitionList",
	compositionDefinitionGVR: "CompositionDefinitionList",
	serviceAccountGVR:        "ServiceAccountList",
	configMapGVR:             "ConfigMapList",
	secretGVR:                "SecretList",
	serviceGVR:               "ServiceList",
	deploymentGVR:            "DeploymentList",
	clusterRoleGVR:           "ClusterRoleList",
	clusterRoleBindingGVR:    "ClusterRoleBindingList",
}

func kubeSystem(uid string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": "kube-system", "uid": uid},
	}}
}

// embeddedCRD is the CRD the seed ships, as an unstructured object with the given labels and a fixed
// resourceVersion, standing in for a CRD that is already on the target.
func embeddedCRD(t *testing.T, labels map[string]any) *unstructured.Unstructured {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.Unmarshal(compositionDefinitionCRDBytes, crd); err != nil {
		t.Fatal(err)
	}
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(crd)
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: raw}
	u.SetAPIVersion("apiextensions.k8s.io/v1")
	u.SetKind("CustomResourceDefinition")
	u.SetResourceVersion("7")
	u.SetUID("crd-uid")
	if labels != nil {
		_ = unstructured.SetNestedMap(u.Object, labels, "metadata", "labels")
	}
	return u
}

func toTyped(t *testing.T, u *unstructured.Unstructured, into client.Object) client.Object {
	t.Helper()
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, into); err != nil {
		t.Fatal(err)
	}
	return into
}

// spokeOf builds the fake pair from objs. Typed copies of the CRD and of the chart-inspector objects
// go to the typed client.
func spokeOf(t *testing.T, typed []client.Object, objs ...runtime.Object) (*dynamicfake.FakeDynamicClient, client.Client) {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), ownershipListKinds, objs...)
	return dyn, fake.NewClientBuilder().WithScheme(seedScheme(t)).WithObjects(typed...).Build()
}

func seedScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := apiextensionsv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func seedOpts(hub string) RemoteSeedOptions {
	return RemoteSeedOptions{
		HubID: hub, Namespace: "team-a", CDName: "app-a",
		Chart:      &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example/chart", Version: "1.0.0"},
		PackageURL: "oci://example/chart:1.0.0",
		APIVersion: "composition.krateo.io/v1-0-0", Kind: "Demo", Resource: "demos",
	}
}

// writes returns the recorded actions that changed the target.
func targetWrites(dyn *dynamicfake.FakeDynamicClient) []string {
	var out []string
	for _, a := range dyn.Actions() {
		switch a.GetVerb() {
		case "get", "list", "watch":
		default:
			out = append(out, a.GetVerb()+" "+a.GetResource().Resource)
		}
	}
	return out
}

func crdWrites(dyn *dynamicfake.FakeDynamicClient) []string {
	var out []string
	for _, a := range dyn.Actions() {
		if a.GetResource().Resource != "customresourcedefinitions" {
			continue
		}
		switch a.GetVerb() {
		case "get", "list", "watch":
		default:
			out = append(out, a.GetVerb())
		}
	}
	return out
}

func typedCRDExists(t *testing.T, kube client.Client) bool {
	t.Helper()
	err := kube.Get(context.Background(), client.ObjectKey{Name: crdName}, &apiextensionsv1.CustomResourceDefinition{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// A CRD already on the target without the seed's label (a Helm-installed core-provider-crds) is not
// applied over: no write to it at all, and its resourceVersion is what it was. The seed still seeds
// the shadow, because the CRD is usable. Tearing down the last shadow leaves the CRD in place.
func TestSeed_UnlabelledCRDIsNotOverwritten_AndTeardownLeavesIt_766(t *testing.T) {
	foreign := embeddedCRD(t, map[string]any{"app.kubernetes.io/managed-by": "Helm"})
	dyn, kube := spokeOf(t, []client.Object{toTyped(t, foreign, &apiextensionsv1.CustomResourceDefinition{})}, kubeSystem("target-uid"), foreign)

	if err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if w := crdWrites(dyn); len(w) != 0 {
		t.Fatalf("seed wrote to a CRD it did not create: %v", w)
	}
	live, err := dyn.Resource(crdGVR).Get(context.Background(), crdName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if live.GetResourceVersion() != "7" {
		t.Fatalf("CRD resourceVersion = %q, want it unchanged at 7", live.GetResourceVersion())
	}
	if _, ok := live.GetLabels()[SeededByHubLabel]; ok {
		t.Fatal("seed labelled a CRD it did not create")
	}
	// control: the shadow was seeded, so the CRD was used and not merely refused.
	if _, err := dyn.Resource(compositionDefinitionGVR).Namespace("team-a").Get(context.Background(), "app-a", metav1.GetOptions{}); err != nil {
		t.Fatalf("control: the shadow was not created on the foreign CRD: %v", err)
	}

	before := len(dyn.Actions())
	err = TeardownRemoteSeed(context.Background(), kube, dyn, RemoteSeedTeardownOptions{
		HubID: ownHub, Namespace: "team-a", CDName: "app-a",
		ChartInspector: ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"},
	})
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if !typedCRDExists(t, kube) {
		t.Fatal("teardown of the last shadow deleted a CRD the seed did not create")
	}
	for _, a := range dyn.Actions()[before:] {
		if a.GetResource().Resource == "customresourcedefinitions" && a.GetVerb() == "delete" {
			t.Fatal("teardown sent a CRD delete")
		}
	}
	// control: this CD's own shadow is gone.
	if _, err := dyn.Resource(compositionDefinitionGVR).Namespace("team-a").Get(context.Background(), "app-a", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("control: the shadow survived teardown: %v", err)
	}
}

// A CRD the seed does not own and that cannot serve the shadow is a named refusal, not an overwrite.
func TestSeed_UnusableForeignCRDIsANamedRefusal_766(t *testing.T) {
	foreign := embeddedCRD(t, nil)
	vs, _, _ := unstructured.NestedSlice(foreign.Object, "spec", "versions")
	vs[0].(map[string]any)["served"] = false
	_ = unstructured.SetNestedSlice(foreign.Object, vs, "spec", "versions")
	dyn, kube := spokeOf(t, nil, kubeSystem("target-uid"), foreign)

	err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub))
	if !errors.Is(err, ErrForeignCRDUnusable) {
		t.Fatalf("seed error = %v, want ErrForeignCRDUnusable", err)
	}
	if w := crdWrites(dyn); len(w) != 0 {
		t.Fatalf("seed wrote the CRD: %v", w)
	}
}

// Control: the seed creates the CRD with the ownership label, a second seed refreshes it (it is ours),
// and tearing down the last shadow deletes it.
func TestSeed_CreatedCRDIsLabelled_AndTeardownDeletesIt_766(t *testing.T) {
	t.Attr("okf-feature", "remote-targets")
	dyn, kube := spokeOf(t, nil, kubeSystem("target-uid"))

	for i := 0; i < 2; i++ {
		if err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub)); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	live, err := dyn.Resource(crdGVR).Get(context.Background(), crdName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the seed did not create the CRD: %v", err)
	}
	if got := live.GetLabels()[SeededByHubLabel]; got != ownHub {
		t.Fatalf("CRD label %s = %q, want %q", SeededByHubLabel, got, ownHub)
	}

	// The typed client stands for the same target: give it the CRD the seed created.
	typed := toTyped(t, live, &apiextensionsv1.CustomResourceDefinition{})
	typed.SetResourceVersion("")
	_, kube = spokeOf(t, []client.Object{typed})
	err = TeardownRemoteSeed(context.Background(), kube, dyn, RemoteSeedTeardownOptions{
		HubID: ownHub, Namespace: "team-a", CDName: "app-a",
		ChartInspector: ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"},
	})
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if typedCRDExists(t, kube) {
		t.Fatal("control: teardown of the last shadow left the CRD the seed created")
	}
}

// A CRD labelled by ANOTHER hub is not this hub's to delete.
func TestTeardown_CRDSeededByAnotherHubSurvives_766(t *testing.T) {
	foreign := embeddedCRD(t, map[string]any{SeededByHubLabel: otherHub})
	dyn, kube := spokeOf(t, []client.Object{toTyped(t, foreign, &apiextensionsv1.CustomResourceDefinition{})}, kubeSystem("target-uid"), foreign)
	if err := TeardownRemoteSeed(context.Background(), kube, dyn, RemoteSeedTeardownOptions{
		HubID: ownHub, Namespace: "team-a", CDName: "app-a",
		ChartInspector: ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"},
	}); err != nil {
		t.Fatal(err)
	}
	if !typedCRDExists(t, kube) {
		t.Fatal("teardown deleted a CRD another hub seeded")
	}
}

// A target whose kube-system Namespace has the hub's UID is the hub: the seed refuses with
// ErrTargetIsHub before any write (the dynamic fake records only reads), and a teardown deletes
// nothing, the "shadow" named like a real definition on that cluster included.
func TestSeed_TargetThatIsTheHubIsRefusedBeforeAnyWrite_766(t *testing.T) {
	real := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "core.krateo.io/v1alpha1", "kind": "CompositionDefinition",
		"metadata": map[string]any{"namespace": "team-a", "name": "app-a"},
		"spec":     map[string]any{"chart": map[string]any{"url": "oci://real/chart", "version": "9.9.9"}},
	}}
	dyn, kube := spokeOf(t, nil, kubeSystem(ownHub), real)

	err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub))
	if !errors.Is(err, ErrTargetIsHub) {
		t.Fatalf("seed error = %v, want ErrTargetIsHub", err)
	}
	if w := targetWrites(dyn); len(w) != 0 {
		t.Fatalf("seed wrote to a target that is the hub: %v", w)
	}
	// control: a target with another UID is seeded (the refusal is about the UID, not the call).
	other, okube := spokeOf(t, nil, kubeSystem("target-uid"))
	if err := SeedRemoteTarget(context.Background(), okube, other, seedOpts(ownHub)); err != nil {
		t.Fatalf("control: %v", err)
	}
	if len(targetWrites(other)) == 0 {
		t.Fatal("control: a distinct target was not written, so the zero above proves nothing")
	}

	if err := TeardownRemoteSeed(context.Background(), kube, dyn, RemoteSeedTeardownOptions{
		HubID: ownHub, Namespace: "team-a", CDName: "app-a",
		ChartInspector: ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"},
	}); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if w := targetWrites(dyn); len(w) != 0 {
		t.Fatalf("teardown wrote to a target that is the hub: %v", w)
	}
	live, err := dyn.Resource(compositionDefinitionGVR).Namespace("team-a").Get(context.Background(), "app-a", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("teardown deleted the hub's own definition: %v", err)
	}
	if v, _, _ := unstructured.NestedString(live.Object, "spec", "chart", "version"); v != "9.9.9" {
		t.Fatalf("the hub's own definition was rewritten: chart.version = %q", v)
	}
}

// An unreadable target id is an error, never "not the hub".
func TestSeed_UnreadableTargetIDIsAnError_766(t *testing.T) {
	dyn, kube := spokeOf(t, nil) // no kube-system Namespace
	if err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub)); err == nil {
		t.Fatal("seed proceeded without being able to tell the target from the hub")
	}
	if w := targetWrites(dyn); len(w) != 0 {
		t.Fatalf("seed wrote: %v", w)
	}
}

func inspectorObjects(labels map[string]string) []client.Object {
	meta := func() metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system", Labels: labels}
	}
	return []client.Object{
		&corev1.Service{ObjectMeta: meta()},
		&appsv1.Deployment{ObjectMeta: meta()},
		&corev1.ConfigMap{ObjectMeta: meta()},
		&corev1.ServiceAccount{ObjectMeta: meta()},
	}
}

func survivors(t *testing.T, kube client.Client) int {
	t.Helper()
	n := 0
	for _, o := range inspectorObjects(nil) {
		err := kube.Get(context.Background(), types.NamespacedName{Namespace: "krateo-system", Name: "ci"}, o)
		if err == nil {
			n++
		} else if !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}
	return n
}

// Chart-inspector objects the projection did not create survive teardown; the ones it did create go.
func TestDeleteProjectedChartInspector_OnlyDeletesWhatTheProjectionCreated_766(t *testing.T) {
	coords := ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"}
	for _, tc := range []struct {
		name   string
		labels map[string]string
		want   int
	}{
		{"unlabelled (the spoke's own)", nil, 4},
		{"seeded by another hub", map[string]string{SeededByHubLabel: otherHub}, 4},
		{"control: seeded by this hub", map[string]string{SeededByHubLabel: ownHub}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kube := fake.NewClientBuilder().WithScheme(seedScheme(t)).WithObjects(inspectorObjects(tc.labels)...).Build()
			if err := DeleteProjectedChartInspector(context.Background(), kube, coords, ownHub); err != nil {
				t.Fatal(err)
			}
			if got := survivors(t, kube); got != tc.want {
				t.Fatalf("%d of the 4 chart-inspector objects survive, want %d", got, tc.want)
			}
		})
	}
}

// The projection labels what it creates and does not update an object of the same name it did not.
func TestProjectChartInspector_LabelsWhatItCreatesAndSkipsWhatItDidNot_766(t *testing.T) {
	coords := ChartInspectorCoords{Name: "ci", Namespace: "krateo-system", Port: 8081}
	hubObjs := []client.Object{
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system"}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system"},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "hub-image"}}}}}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system"}},
	}
	hub := fake.NewClientBuilder().WithScheme(seedScheme(t)).WithObjects(hubObjs...).Build()

	// The spoke already runs its own chart-inspector Deployment, unlabelled.
	own := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "ci", "namespace": "krateo-system", "resourceVersion": "3"},
		"spec":     map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "c", "image": "spoke-image"}}}}},
	}}
	dyn, spoke := spokeOf(t, nil, own)

	if err := ProjectChartInspector(context.Background(), hub, spoke, dyn, coords, ownHub); err != nil {
		t.Fatal(err)
	}
	dep, err := dyn.Resource(deploymentGVR).Namespace("krateo-system").Get(context.Background(), "ci", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if img, _, _ := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers"); img[0].(map[string]any)["image"] != "spoke-image" || dep.GetResourceVersion() != "3" {
		t.Fatalf("the projection updated a Deployment it did not create: %v (rv %s)", img, dep.GetResourceVersion())
	}
	for _, g := range []schema.GroupVersionResource{serviceAccountGVR, serviceGVR} {
		o, err := dyn.Resource(g).Namespace("krateo-system").Get(context.Background(), "ci", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("%s was not projected: %v", g.Resource, err)
		}
		if got := o.GetLabels()[SeededByHubLabel]; got != ownHub {
			t.Fatalf("%s label = %q, want %q", g.Resource, got, ownHub)
		}
	}
}
