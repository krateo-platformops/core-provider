package deploy

import (
	"context"
	"errors"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

// #768. SeedRemoteTarget ensures the target namespace: created when absent, never modified when it
// exists (a full Update would strip Pod Security Admission and GitOps labels the target's operators put
// there).

func targetNamespace(labels, annotations map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"name": "team-a", "uid": "ns-uid", "resourceVersion": "42"}
	if labels != nil {
		meta["labels"] = labels
	}
	if annotations != nil {
		meta["annotations"] = annotations
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": meta}}
}

func namespaceWrites(w []string) []string {
	var out []string
	for _, s := range w {
		if s == "create namespaces" || s == "update namespaces" || s == "patch namespaces" || s == "delete namespaces" {
			out = append(out, s)
		}
	}
	return out
}

func TestSeed_ExistingNamespaceIsNotModified_768(t *testing.T) {
	labels := map[string]any{"pod-security.kubernetes.io/enforce": "restricted", "app.kubernetes.io/managed-by": "argocd"}
	annotations := map[string]any{"argocd.argoproj.io/tracking-id": "x"}
	dyn, kube := spokeOf(t, nil, kubeSystem("target-uid"), targetNamespace(labels, annotations))

	if err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub)); err != nil {
		t.Fatal(err)
	}
	if w := namespaceWrites(targetWrites(dyn)); len(w) != 0 {
		t.Fatalf("the seed wrote to an existing namespace: %v", w)
	}
	got, err := dyn.Resource(namespaceGVR).Get(context.Background(), "team-a", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetLabels()["pod-security.kubernetes.io/enforce"] != "restricted" || got.GetLabels()["app.kubernetes.io/managed-by"] != "argocd" || len(got.GetLabels()) != 2 {
		t.Fatalf("labels changed: %v", got.GetLabels())
	}
	if got.GetAnnotations()["argocd.argoproj.io/tracking-id"] != "x" {
		t.Fatalf("annotations changed: %v", got.GetAnnotations())
	}
	if got.GetResourceVersion() != "42" {
		t.Fatalf("resourceVersion moved: %s", got.GetResourceVersion())
	}
}

func TestSeed_AbsentNamespaceIsCreatedWithTheOwnershipLabel_768(t *testing.T) {
	dyn, kube := spokeOf(t, nil, kubeSystem("target-uid"))
	if err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub)); err != nil {
		t.Fatal(err)
	}
	got, err := dyn.Resource(namespaceGVR).Get(context.Background(), "team-a", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("namespace not created: %v", err)
	}
	if got.GetLabels()[SeededByHubLabel] != ownHub {
		t.Fatalf("labels = %v, want %s=%s", got.GetLabels(), SeededByHubLabel, ownHub)
	}
}

func TestSeed_NamespaceCreateRaceCountsAsExisting_768(t *testing.T) {
	dyn, kube := spokeOf(t, nil, kubeSystem("target-uid"))
	dyn.PrependReactor("create", "namespaces", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewAlreadyExists(namespaceGVR.GroupResource(), "team-a")
	})
	if err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub)); err != nil {
		t.Fatalf("an AlreadyExists on the namespace create is an existing namespace, got %v", err)
	}
}

func TestSeed_NamespaceReadErrorIsReturnedAndNothingIsCreated_768(t *testing.T) {
	dyn, kube := spokeOf(t, nil, kubeSystem("target-uid"))
	boom := errors.New("connection refused")
	dyn.PrependReactor("get", "namespaces", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.(k8stesting.GetAction).GetName() == "team-a" {
			return true, nil, boom
		}
		return false, nil, nil
	})
	err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub))
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the namespace read error", err)
	}
	if w := namespaceWrites(targetWrites(dyn)); len(w) != 0 {
		t.Fatalf("a failed read was treated as absent: %v", w)
	}
	// control: the same fake without the reactor seeds, so the error, not the fixture, stopped it.
	dyn2, kube2 := spokeOf(t, nil, kubeSystem("target-uid"))
	if err := SeedRemoteTarget(context.Background(), kube2, dyn2, seedOpts(ownHub)); err != nil {
		t.Fatalf("control: %v", err)
	}
}

func TestTeardown_LeavesAnUnlabelledPreExistingNamespaceAlone_768(t *testing.T) {
	crd := embeddedCRD(t, map[string]any{SeededByHubLabel: ownHub})
	typed := append(inspectorObjects(map[string]string{SeededByHubLabel: ownHub}),
		toTyped(t, crd, &apiextensionsv1.CustomResourceDefinition{}))
	dyn, kube := spokeOf(t, typed, kubeSystem("target-uid"), crd, targetNamespace(map[string]any{"pod-security.kubernetes.io/enforce": "restricted"}, nil))

	if err := TeardownRemoteSeed(context.Background(), kube, dyn, teardownOpts()); err != nil {
		t.Fatal(err)
	}
	if w := namespaceWrites(targetWrites(dyn)); len(w) != 0 {
		t.Fatalf("teardown wrote to the namespace: %v", w)
	}
	if _, err := dyn.Resource(namespaceGVR).Get(context.Background(), "team-a", metav1.GetOptions{}); err != nil {
		t.Fatalf("namespace gone: %v", err)
	}
	// control: teardown did run (the owned CRD is gone), so the namespace surviving is a decision.
	if typedCRDExists(t, kube) {
		t.Fatal("control: the owned CRD was not deleted, so teardown did not run its delete path")
	}
}
