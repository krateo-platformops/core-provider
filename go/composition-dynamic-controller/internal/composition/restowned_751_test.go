package composition

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"

	toolsdynamic "github.com/krateo-platformops/composition-dynamic-controller/internal/tools/dynamic"
)

// crdIndexOf is a CRD cache holding metadata-only CRDs (what the production informer keeps), each
// named <plural>.<group>; annotated says whether it carries the rest-definition annotation.
func crdIndexOf(crds map[string]bool) *toolsdynamic.CRDIndex {
	st := cache.NewStore(cache.MetaNamespaceKeyFunc)
	for name, annotated := range crds {
		m := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if annotated {
			m.Annotations = map[string]string{toolsdynamic.OwnedByRestDefinitionAnnotation: "demo-system/acme"}
		}
		_ = st.Add(m)
	}
	return toolsdynamic.NewCRDIndex(st)
}

// evalViaHandler drives the real GET path (childEvalOf) for a child in `group`/`resource`.
func evalViaHandler(t *testing.T, idx *toolsdynamic.CRDIndex, group, kind, resource string, status map[string]any) childEval {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": group + "/v1", "kind": kind,
		"metadata": map[string]any{"name": "c", "namespace": "ns", "generation": int64(3)},
		"status":   status,
	}}
	gvr := schema.GroupVersionResource{Group: group, Version: "v1", Resource: resource}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gvr: kind + "List"}, obj)
	h := &handler{crds: idx}
	ref := map[string]any{"apiVersion": group + "/v1", "resource": resource, "name": "c", "namespace": "ns"}
	return h.childEvalOf(context.Background(), dyn, ref, nil)
}

func restReady(status, reason string) map[string]any {
	return map[string]any{"conditions": conds(cond("Ready", status, reason))}
}

// #751: a rest-dynamic-controller kind in a non-krateo.io group is recognised by its CRD's
// annotation and reads its Krateo reasons.
func TestRestOwnedChild_751(t *testing.T) {
	const g = "acmefeedback.example.io"
	annotated := crdIndexOf(map[string]bool{"forms." + g: true})
	plain := crdIndexOf(map[string]bool{"forms." + g: false})

	t.Run("annotated example.io DriftNotConverging is failed", func(t *testing.T) {
		if got := evalViaHandler(t, annotated, g, "Form", "forms", restReady("False", "DriftNotConverging")); got.state != childFailed {
			t.Fatalf("state=%d, want childFailed", got.state)
		}
	})
	t.Run("same child, CRD without the annotation, is converging (third-party control)", func(t *testing.T) {
		if got := evalViaHandler(t, plain, g, "Form", "forms", restReady("False", "DriftNotConverging")); got.state != childConverging {
			t.Fatalf("state=%d, want childConverging", got.state)
		}
	})
	t.Run("annotated Ready=True/UpdateNotDeclared is healthy through the krateo arm", func(t *testing.T) {
		if got := evalViaHandler(t, annotated, g, "Form", "forms", restReady("True", "UpdateNotDeclared")); got.state != childHealthy {
			t.Fatalf("state=%d, want childHealthy", got.state)
		}
	})
	t.Run("CRD missing from the cache: suffix rule, so converging", func(t *testing.T) {
		if got := evalViaHandler(t, crdIndexOf(nil), g, "Form", "forms", restReady("False", "DriftNotConverging")); got.state != childConverging {
			t.Fatalf("state=%d, want childConverging", got.state)
		}
	})
	t.Run("nil index: suffix rule, so converging", func(t *testing.T) {
		if got := evalViaHandler(t, nil, g, "Form", "forms", restReady("False", "DriftNotConverging")); got.state != childConverging {
			t.Fatalf("state=%d, want childConverging", got.state)
		}
	})
	t.Run("krateo.io group without the annotation still reads krateo arms", func(t *testing.T) {
		got := evalViaHandler(t, crdIndexOf(nil), "forms.krateo.io", "Form", "forms", restReady("False", "DriftNotConverging"))
		if got.state != childFailed {
			t.Fatalf("state=%d, want childFailed", got.state)
		}
	})
	t.Run("annotation removed on update falls back to the suffix rule", func(t *testing.T) {
		st := cache.NewStore(cache.MetaNamespaceKeyFunc)
		with := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "forms." + g,
			Annotations: map[string]string{toolsdynamic.OwnedByRestDefinitionAnnotation: "ns/x"}}}
		_ = st.Add(with)
		idx := toolsdynamic.NewCRDIndex(st)
		if got := evalViaHandler(t, idx, g, "Form", "forms", restReady("False", "DriftNotConverging")); got.state != childFailed {
			t.Fatalf("annotated: state=%d, want childFailed", got.state)
		}
		_ = st.Update(&metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "forms." + g}})
		if got := evalViaHandler(t, idx, g, "Form", "forms", restReady("False", "DriftNotConverging")); got.state != childConverging {
			t.Fatalf("after removal: state=%d, want childConverging", got.state)
		}
	})
	t.Run("a built-in kind is never reported as rest-definition owned", func(t *testing.T) {
		// Built-ins have no CRD and the index is keyed <plural>.<group>, so "deployments.apps" is absent.
		if annotated.OwnedByRestDefinition("apps", "deployments") {
			t.Fatal("a built-in kind reported as rest-definition owned")
		}
	})
}

// A CloudNativePG Cluster (no annotation on its CRD) is unchanged, stale observedGeneration included.
func TestRestOwned_ThirdPartyUnchanged_751(t *testing.T) {
	idx := crdIndexOf(map[string]bool{"forms.acmefeedback.example.io": true})
	const g = "postgresql.cnpg.io"
	healthy := map[string]any{"conditions": conds(cond("Ready", "True", "ClusterIsReady", 3))}
	if got := evalViaHandler(t, idx, g, "Cluster", "clusters", healthy); got.state != childHealthy {
		t.Fatalf("Ready=True: state=%d, want childHealthy", got.state)
	}
	stale := map[string]any{"conditions": conds(cond("Ready", "True", "ClusterIsReady", 2))}
	if got := evalViaHandler(t, idx, g, "Cluster", "clusters", stale); got.state != childConverging {
		t.Fatalf("stale observedGeneration: state=%d, want childConverging", got.state)
	}
}
