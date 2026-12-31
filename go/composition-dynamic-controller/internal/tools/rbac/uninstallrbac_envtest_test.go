//go:build envtest

package rbac

import (
	"context"
	"os"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/envtestreap"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The teardown by name against a real API server, which checks the UID and the resourceVersion of the request (#300).
func TestEnvtest_UninstallRBACDeletesOnlyItsOwn(t *testing.T) {
	t.Attr("okf-feature", "resource-policy-keep")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS unset")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	require.NoError(t, err)
	defer func() { _ = envtestreap.Stop(env) }()
	ctx := context.Background()
	_, err = kubernetes.NewForConfigOrDie(cfg).CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	i := NewRBACInstaller(dynamic.NewForConfigOrDie(cfg))
	set := computedFor(ownerA, "ns", ruleWeb)
	set.ClusterRoleBinding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "rel-krateo-rbac"}
	set.Namespaced["ns"].RoleBinding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "rel-krateo-rbac"}
	for name, ann := range map[string]map[string]string{"its own": nil, "a release's": {helmReleaseNameAnnotation: "other"}, "kept": {HelmResourcePolicyAnnotation: "keep"}} {
		_, err := i.ApplyRBAC(ctx, set.DeepCopy())
		require.NoError(t, err)
		for kind, k := range derivedKinds {
			u, err := i.client(k.gvr, k.ns).Get(ctx, "rel-krateo-rbac", metav1.GetOptions{})
			require.NoError(t, err)
			u.SetAnnotations(ann)
			_, err = i.client(k.gvr, k.ns).Update(ctx, u, metav1.UpdateOptions{})
			require.NoError(t, err, kind)
		}
		require.NoError(t, i.UninstallRBAC(ctx, set), name)
		for kind, k := range derivedKinds {
			_, err := i.client(k.gvr, k.ns).Get(ctx, "rel-krateo-rbac", metav1.GetOptions{})
			if ann == nil {
				require.True(t, apierrors.IsNotFound(err), "%s: %s is still there: %v", name, kind, err)
				continue
			}
			require.NoError(t, err, "%s: %s", name, kind)
			require.NoError(t, i.client(k.gvr, k.ns).Delete(ctx, "rel-krateo-rbac", metav1.DeleteOptions{}))
		}
	}
}
