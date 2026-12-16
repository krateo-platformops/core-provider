//go:build envtest

// #942 (bindings): a RoleBinding or ClusterRoleBinding on the approved exception list gives the controller
// `bind` on the role its roleRef names, and nothing else. On a real apiserver with the RBAC authorizer on, a
// ServiceAccount that holds ONLY the granter's grant for its release can POST-create (a plain Create, not a
// server-side apply) a binding to a role holding permissions the ServiceAccount lacks when the binding is
// listed, and the same Create is Forbidden when it is not. The grant is written by the granter's own writer
// from rbacgrant.Compute, Exceptions.Grant and the roleRef that chart-inspector reports.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path -i) \
//	go test -tags envtest ./internal/controllers/compositiondefinitions/ -run RBACGranter942Bind -v
package compositiondefinitions

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestRBACGranter942BindListedBindingsArePostCreatableAndOthersAreNot(t *testing.T) {
	e := startStzEnv(t)
	ctx := context.Background()
	if err := e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}); err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(e.cfg.Config)
	if err != nil {
		t.Fatal(err)
	}
	admin := kubernetes.NewForConfigOrDie(e.cfg.Config)
	// Roles holding permissions the controller lacks (secrets), created by the admin.
	secrets := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list"}}}
	for _, n := range []string{"wide-cr", "other-wide-cr"} {
		if _, err := admin.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: n}, Rules: secrets}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"wide-role", "other-wide-role"} {
		if _, err := admin.RbacV1().Roles("team").Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "team"}, Rules: secrets}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	const g = rbacv1.GroupName
	star := []string{"*"}
	ref := func(kind, name string) *rbacgrant.RoleRef {
		return &rbacgrant.RoleRef{APIGroup: g, Kind: kind, Name: name}
	}
	// What chart-inspector reports for the chart: each binding with its roleRef.
	obs := []rbacgrant.Resource{
		{Group: g, Resource: "clusterrolebindings", Name: "listed-crb", Verbs: star, RoleRef: ref("ClusterRole", "wide-cr")},
		{Group: g, Resource: "clusterrolebindings", Name: "unlisted-crb", Verbs: star, RoleRef: ref("ClusterRole", "other-wide-cr")},
		{Group: g, Resource: "rolebindings", Namespace: "team", Name: "listed-rb-role", Verbs: star, RoleRef: ref("Role", "wide-role")},
		{Group: g, Resource: "rolebindings", Namespace: "team", Name: "listed-rb-cr", Verbs: star, RoleRef: ref("ClusterRole", "wide-cr")},
		{Group: g, Resource: "rolebindings", Namespace: "team", Name: "unlisted-rb", Verbs: star, RoleRef: ref("Role", "other-wide-role")},
	}
	ex, err := rbacgrant.ParseExceptions(`["ClusterRoleBinding//listed-crb/rel-listed","RoleBinding/team/listed-rb-role/rel-listed",
		"RoleBinding/team/listed-rb-cr/rel-listed","ClusterRoleBinding//unlisted-crb/rel-other"]`)
	if err != nil {
		t.Fatal(err)
	}
	w := &grantWriter{dyn: dyn}
	sas := map[string]string{}
	for _, release := range []string{"rel-listed", "rel-unlisted"} {
		sa := "cdc-" + release
		sas[release] = "system:serviceaccount:" + stzNS + ":" + sa
		want := rbacgrant.Compute(obs)
		if _, err := w.grant(ctx, grantInput{release: release, uid: types.UID("uid-" + release), digest: strings.Repeat("a", 64), want: want, exceptions: ex.Grant(release, obs),
			subject: rbacv1.Subject{Kind: "ServiceAccount", Name: sa, Namespace: stzNS}}); err != nil {
			t.Fatalf("granting %s: %v", release, err)
		}
	}
	as := func(user string) kubernetes.Interface {
		c := rest.CopyConfig(e.cfg.Config)
		c.Impersonate = rest.ImpersonationConfig{UserName: user}
		return kubernetes.NewForConfigOrDie(c)
	}
	listed, unlisted := as(sas["rel-listed"]), as(sas["rel-unlisted"])

	retry := func(what, want string, fn func() error) error {
		t.Helper()
		var err error
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			err = fn()
			if err == nil || !apierrors.IsForbidden(err) || (want != "" && strings.Contains(err.Error(), want)) {
				return err
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatalf("%s: still forbidden for the wrong reason after 20s: %v", what, err)
		return err
	}
	subj := []rbacv1.Subject{{Kind: "ServiceAccount", Name: "someone", Namespace: "team"}}
	crb := func(cs kubernetes.Interface, name, cr string) func() error {
		return func() error {
			_, err := cs.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, Subjects: subj,
				RoleRef: rbacv1.RoleRef{APIGroup: g, Kind: "ClusterRole", Name: cr}}, metav1.CreateOptions{})
			return err
		}
	}
	rb := func(cs kubernetes.Interface, name, kind, role string) func() error {
		return func() error {
			_, err := cs.RbacV1().RoleBindings("team").Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team"}, Subjects: subj,
				RoleRef: rbacv1.RoleRef{APIGroup: g, Kind: kind, Name: role}}, metav1.CreateOptions{})
			return err
		}
	}

	// The control arm: the same plain Create is refused when the binding is not listed (another name of the
	// same release, the same name under a release without the exception).
	for what, fn := range map[string]func() error{
		"unlisted ClusterRoleBinding, listed release":          crb(listed, "unlisted-crb", "other-wide-cr"),
		"listed ClusterRoleBinding, release without exception": crb(unlisted, "listed-crb", "wide-cr"),
		"unlisted RoleBinding, listed release":                 rb(listed, "unlisted-rb", "Role", "other-wide-role"),
		"listed RoleBinding, release without exception":        rb(unlisted, "listed-rb-role", "Role", "wide-role"),
	} {
		err := retry(what, escalationRefused, fn)
		if err == nil || !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), escalationRefused) {
			t.Errorf("%s: err %v, want Forbidden %q", what, err, escalationRefused)
		}
	}

	// The listed ones are created by a plain POST.
	for what, fn := range map[string]func() error{
		"listed ClusterRoleBinding":           crb(listed, "listed-crb", "wide-cr"),
		"listed RoleBinding to a Role":        rb(listed, "listed-rb-role", "Role", "wide-role"),
		"listed RoleBinding to a ClusterRole": rb(listed, "listed-rb-cr", "ClusterRole", "wide-cr"),
	} {
		if err := retry(what, "", fn); err != nil {
			t.Errorf("%s could not be created by a plain POST: %v", what, err)
		}
	}

	// A binding's grant is on the ROLE it names (not on the binding's name): once the listed release can
	// bind wide-role, another binding to the same role is covered too, which is why the control arm above
	// uses a different role. Nothing beyond the roles named is bound.
	// bind is on the role named, nothing more: the listed release still cannot bind another role.
	if err := retry("listed release, other role", escalationRefused, crb(listed, "listed-crb-2", "other-wide-cr")); err == nil || !strings.Contains(err.Error(), escalationRefused) {
		t.Errorf("a listed binding's grant bound another role: err %v", err)
	}
}
