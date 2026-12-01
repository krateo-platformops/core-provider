package deploy

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// UnownedObject is an object on a target that the remote seed would write or delete if it owned it
// (#766), and does not, because it lacks SeededByHubLabel for this hub. The seed skips it and says so
// in its log; UnownedSeedObjects is how the KubernetesTarget reports the same fact on the target.
type UnownedObject struct {
	Kind      string
	Namespace string
	Name      string
}

func (u UnownedObject) String() string {
	if u.Namespace == "" {
		return u.Kind + " " + u.Name
	}
	return u.Kind + " " + u.Namespace + "/" + u.Name
}

// DescribeUnowned renders the list for a condition message, capped at max entries.
func DescribeUnowned(objs []UnownedObject, max int) string {
	parts := make([]string, 0, len(objs))
	for i, o := range objs {
		if i == max {
			parts = append(parts, fmt.Sprintf("and %d more", len(objs)-max))
			break
		}
		parts = append(parts, o.String())
	}
	return strings.Join(parts, "; ")
}

// UnownedSeedObjects lists, read-only, every object the seed would have written for these shadow
// definitions that already exists on the target without SeededByHubLabel=hubID: the
// compositiondefinitions CRD, each shadow CompositionDefinition, and the chart-inspector set (its
// ServiceAccount, Deployment, Service, ConfigMap, and the ClusterRoleBinding and ClusterRole bound to
// the ServiceAccount). An absent object is not listed. A failed read is an error, never an empty list.
// A zero-valued coords skips the chart-inspector set.
func UnownedSeedObjects(ctx context.Context, dyn dynamic.Interface, hubID string, coords ChartInspectorCoords, shadows []types.NamespacedName) ([]UnownedObject, error) {
	var out []UnownedObject
	check := func(gvr schema.GroupVersionResource, kind, ns, name string) (*unstructured.Unstructured, error) {
		live, err := dyn.Resource(gvr).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading %s %s on target: %w", kind, name, err)
		}
		if !ownedByHub(live.GetLabels(), hubID) {
			out = append(out, UnownedObject{Kind: kind, Namespace: ns, Name: name})
		}
		return live, nil
	}
	if _, err := check(crdGVR, "CustomResourceDefinition", "", compositionDefinitionGVR.Resource+"."+compositionDefinitionGVR.Group); err != nil {
		return nil, err
	}
	for _, s := range shadows {
		if _, err := check(compositionDefinitionGVR, "CompositionDefinition", s.Namespace, s.Name); err != nil {
			return nil, err
		}
	}
	if coords.Name == "" {
		return out, nil
	}
	for _, o := range []struct {
		gvr  schema.GroupVersionResource
		kind string
	}{{serviceAccountGVR, "ServiceAccount"}, {deploymentGVR, "Deployment"}, {serviceGVR, "Service"}, {configMapGVR, "ConfigMap"}} {
		if _, err := check(o.gvr, o.kind, coords.Namespace, coords.Name); err != nil {
			return nil, err
		}
	}
	crbs, err := dyn.Resource(clusterRoleBindingGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing ClusterRoleBindings on target: %w", err)
	}
	for i := range crbs.Items {
		crb := &crbs.Items[i]
		subjects, _, _ := unstructured.NestedSlice(crb.Object, "subjects")
		binds := false
		for _, s := range subjects {
			m, _ := s.(map[string]any)
			if m["kind"] == "ServiceAccount" && m["name"] == coords.Name && m["namespace"] == coords.Namespace {
				binds = true
			}
		}
		if !binds {
			continue
		}
		if !ownedByHub(crb.GetLabels(), hubID) {
			out = append(out, UnownedObject{Kind: "ClusterRoleBinding", Name: crb.GetName()})
		}
		if role, _, _ := unstructured.NestedString(crb.Object, "roleRef", "name"); role != "" {
			if _, err := check(clusterRoleGVR, "ClusterRole", "", role); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}
