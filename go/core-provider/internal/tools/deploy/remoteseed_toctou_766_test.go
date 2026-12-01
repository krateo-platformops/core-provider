package deploy

import (
	"context"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// #766, the delete's precondition. The ownership read and the delete are two calls; an object of the
// same name created between them is not the one that proved ownership. The fakes below replace the
// object at the moment of the delete (a new UID, no label) and then apply the apiserver's rule: a delete
// whose UID precondition does not match the live object is a Conflict. A teardown that sent no
// precondition deletes the replacement.

// A same-name shadow CompositionDefinition recreated between the get and the delete survives, and the
// teardown does not fail on the conflict.
func TestTeardown_ShadowRecreatedBetweenGetAndDeleteIsNotDeleted_766(t *testing.T) {
	owned := cdObject("team-a", "app-a", map[string]any{SeededByHubLabel: ownHub}, "1")
	owned.SetUID("uid-1")
	dyn, kube := spokeOf(t, nil, kubeSystem("target-uid"), owned)
	dyn.PrependReactor("delete", "compositiondefinitions", func(a clienttesting.Action) (bool, runtime.Object, error) {
		del := a.(clienttesting.DeleteActionImpl)
		fresh := cdObject("team-a", "app-a", nil, "9.9.9")
		fresh.SetUID("uid-2")
		if err := dyn.Tracker().Update(compositionDefinitionGVR, fresh, "team-a"); err != nil {
			t.Fatal(err)
		}
		if p := del.DeleteOptions.Preconditions; p != nil && p.UID != nil && *p.UID != "uid-2" {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "core.krateo.io", Resource: "compositiondefinitions"}, "app-a", nil)
		}
		return false, nil, nil // no precondition: the apiserver deletes whatever is there
	})

	if err := TeardownRemoteSeed(context.Background(), kube, dyn, teardownOpts()); err != nil {
		t.Fatalf("a conflict must read as 'not ours now', not as an error: %v", err)
	}
	live, err := dyn.Resource(compositionDefinitionGVR).Namespace("team-a").Get(context.Background(), "app-a", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the recreated definition was deleted: %v", err)
	}
	if v, _, _ := unstructured.NestedString(live.Object, "spec", "chart", "version"); v != "9.9.9" || live.GetUID() != "uid-2" {
		t.Fatalf("the surviving definition is not the replacement: version %q uid %s", v, live.GetUID())
	}
}

// The chart-inspector objects and the CRD recreated between the get and the delete survive too.
func TestTeardown_InspectorObjectsAndCRDRecreatedBetweenGetAndDeleteSurvive_766(t *testing.T) {
	ours := embeddedCRD(t, map[string]any{SeededByHubLabel: ownHub})
	crd := toTyped(t, ours, &apiextensionsv1.CustomResourceDefinition{})
	crd.SetUID("u1")
	crd.SetResourceVersion("")
	typed := []client.Object{crd}
	for _, o := range inspectorObjects(map[string]string{SeededByHubLabel: ownHub}) {
		o.SetUID("u1")
		typed = append(typed, o)
	}
	dyn, _ := spokeOf(t, nil, kubeSystem("target-uid"), ours)

	kube := fake.NewClientBuilder().WithScheme(seedScheme(t)).WithObjects(typed...).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			// the object is replaced: a new UID, and none of the seed's label
			fresh := obj.DeepCopyObject().(client.Object)
			if err := c.Delete(ctx, fresh); err != nil {
				return err
			}
			fresh.SetUID("u2")
			fresh.SetLabels(nil)
			fresh.SetResourceVersion("")
			if err := c.Create(ctx, fresh); err != nil {
				return err
			}
			var o client.DeleteOptions
			o.ApplyOptions(opts)
			if p := o.Preconditions; p != nil && p.UID != nil && *p.UID != "u2" {
				return apierrors.NewConflict(schema.GroupResource{Resource: "objects"}, obj.GetName(), nil)
			}
			return c.Delete(ctx, obj)
		},
	}).Build()

	if err := TeardownRemoteSeed(context.Background(), kube, dyn, teardownOpts()); err != nil {
		t.Fatalf("a conflict must read as 'not ours now', not as an error: %v", err)
	}
	if got := survivors(t, kube); got != 4 {
		t.Errorf("%d of the 4 chart-inspector objects survive, want 4", got)
	}
	if !typedCRDExists(t, kube) {
		t.Error("the recreated CRD was deleted")
	}
	var live apiextensionsv1.CustomResourceDefinition
	if err := kube.Get(context.Background(), types.NamespacedName{Name: crdName}, &live); err != nil || live.UID != "u2" {
		t.Errorf("the surviving CRD is not the replacement: %v uid %s", err, live.UID)
	}
}

// A target Namespace the seed did not create is never deleted: the seed only ensures it exists, and the
// teardown has no Namespace delete at all. The Namespaces are on the target before the seed (unlabelled),
// and after a seed and a last-out teardown they are still there, with no delete action sent for them.
func TestSeedAndTeardown_UnlabelledTargetNamespaceIsNeverDeleted_766(t *testing.T) {
	ns := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name}}}
	}
	dyn, kube := spokeOf(t, nil, kubeSystem("target-uid"), ns("team-a"), ns("krateo-system"))
	if err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub)); err != nil {
		t.Fatal(err)
	}
	if err := TeardownRemoteSeed(context.Background(), kube, dyn, teardownOpts()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"team-a", "krateo-system"} {
		if _, err := dyn.Resource(namespaceGVR).Get(context.Background(), name, metav1.GetOptions{}); err != nil {
			t.Errorf("namespace %s did not survive a seed and a teardown: %v", name, err)
		}
	}
	for _, a := range dyn.Actions() {
		if a.GetVerb() == "delete" && a.GetResource().Resource == "namespaces" {
			t.Errorf("a namespace delete was sent: %v", a)
		}
	}
	// control: the last-out teardown did run (the shadow it deletes is gone), so the absence above is not
	// "nothing ran".
	if _, err := dyn.Resource(compositionDefinitionGVR).Namespace("team-a").Get(context.Background(), "app-a", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("control: the teardown did not run: %v", err)
	}
}
