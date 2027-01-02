package deploy

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// With the list on, a remote target's copy of chart-inspector reads every kind, as before: nobody keeps a role for the
// target's CRDs. The binding to the hub's role of CRD kinds comes first in the list here, as its name can.
func TestProjectChartInspector_TheCopyReadsEveryKind(t *testing.T) {
	t.Attr("okf-feature", "chart-inspector-kinds")
	in := metav1.ObjectMeta{Name: "ci", Namespace: "krateo-system"}
	sa := []rbacv1.Subject{{Kind: "ServiceAccount", Name: "ci", Namespace: "krateo-system"}}
	ref := func(n string) rbacv1.RoleRef {
		return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: n}
	}
	hub := fake.NewClientBuilder().WithScheme(seedScheme(t)).WithObjects([]client.Object{
		&corev1.ServiceAccount{ObjectMeta: in},
		&appsv1.Deployment{ObjectMeta: in, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "i"}}}}}},
		&corev1.Service{ObjectMeta: in},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "a-crds", Labels: map[string]string{chartInspectorRoleLabel: chartInspectorRoleCRDs}}, Subjects: sa, RoleRef: ref("a-crds")},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "ci"}, Subjects: sa, RoleRef: ref("ci")},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "ci", Labels: map[string]string{chartInspectorRoleLabel: chartInspectorRoleListed}}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}}}},
	}...).Build()
	dyn, spoke := spokeOf(t, nil)
	if err := ProjectChartInspector(context.Background(), hub, spoke, dyn, ChartInspectorCoords{Name: "ci", Namespace: "krateo-system", Port: 8081}, ownHub); err != nil {
		t.Fatal(err)
	}
	role, err := dyn.Resource(clusterRoleGVR).Get(context.Background(), "ci", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the copy has no role: %v", err)
	}
	rules, _, _ := unstructured.NestedSlice(role.Object, "rules")
	if len(rules) != 1 || rules[0].(map[string]any)["resources"].([]any)[0] != "*" || role.GetLabels()[chartInspectorRoleLabel] != "" {
		t.Errorf("the copy's role: %v with labels %v, want every kind", rules, role.GetLabels())
	}
	if _, err := dyn.Resource(clusterRoleBindingGVR).Get(context.Background(), "a-crds", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the binding to the hub's role of CRD kinds is on the target: %v", err)
	}
}
