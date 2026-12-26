//go:build envtest

package policy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// #812 stage 1 on a REAL apiserver (1.36): the chart's cdc RBAC policy
// (helm/core-provider/templates/cdc-rbac-policy.yaml) is installed as the chart renders it, in Deny, and a
// ServiceAccount named like a real cdc tries each shape.
//
// The cdc is given what the real one holds, `*` on the four RBAC kinds, so the apiserver's own
// escalation check never refuses: every refusal below is the policy's. The control arms (a non-cdc
// ServiceAccount, a cdc-shaped name in another namespace, a cdc-shaped name that is not a controller)
// are the same writes and must be admitted, and the admitted real-chart shapes show the policy does not
// refuse what charts render.
const (
	cdcNS     = "krateo-system"
	cdcPoolSA = "cdc-pool-alerts" // pool.go: poolPrefix + pool
)

type warnings struct {
	mu   sync.Mutex
	text []string
}

func (w *warnings) HandleWarningHeader(code int, agent string, text string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.text = append(w.text, text)
}

func (w *warnings) all() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.text, "\n")
}

func TestCDCRBACPolicyOnARealApiserverEnvtest_812(t *testing.T) {
	t.Attr("okf-feature", "cdc-rbac-bound")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	sc := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(sc)
	admin, err := client.New(cfg, client.Options{Scheme: sc})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	for _, ns := range []string{cdcNS, "tenant-ada", "other"} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}

	// What the chart renders, in Deny, with two exceptions.
	root, err := filepath.Abs(repoRootFromPackage)
	if err != nil {
		t.Fatal(err)
	}
	docs := loadChartDocumentsWith(t, filepath.Join(root, cdcTemplate), map[string]any{
		"cdcRBACPolicy": map[string]any{
			"actions": "Deny",
			"exceptions": []any{
				"RoleBinding/tenant-ada/portal-admin/portal",
				"ClusterRoleBinding//cluster-admin-binding-krateo-system/portal",
				"ClusterRole//agg-exempt/kyverno",
			},
		},
	})
	kinds := map[string]int{}
	for _, d := range docs {
		u := &unstructured.Unstructured{Object: d}
		kinds[u.GetKind()]++
		if err := admin.Create(ctx, u); err != nil {
			t.Fatalf("the apiserver refused the chart's %s %s: %v", u.GetKind(), u.GetName(), err)
		}
	}
	if kinds["ValidatingAdmissionPolicy"] != 2 || kinds["ValidatingAdmissionPolicyBinding"] != 2 || len(kinds) != 2 {
		t.Fatalf("the chart renders %v, want exactly 2 policies and 2 bindings (no parameter object)", kinds)
	}
	var policyNames, bindingNames []string
	for _, d := range docs {
		u := &unstructured.Unstructured{Object: d}
		switch u.GetKind() {
		case "ValidatingAdmissionPolicy":
			policyNames = append(policyNames, u.GetName())
		case "ValidatingAdmissionPolicyBinding":
			bindingNames = append(bindingNames, u.GetName())
		}
	}
	// There is no parameter resource: nothing the policy reads lives in an object that can be deleted
	// or edited. The rendered specs carry no paramKind and no paramRef.
	for _, d := range docs {
		spec, _ := d["spec"].(map[string]any)
		if _, ok := spec["paramKind"]; ok {
			t.Errorf("%v %v has a paramKind", d["kind"], d["metadata"])
		}
		if _, ok := spec["paramRef"]; ok {
			t.Errorf("%v %v has a paramRef", d["kind"], d["metadata"])
		}
	}

	// The apiserver's own type checker (the controller that fills status.typeChecking does not run in
	// envtest, so the library check is called directly) finds nothing wrong with either policy.
	for _, p := range policyNames {
		if w := typeCheckWarnings(ctx, t, cfg, admin, p); len(w) != 0 {
			t.Errorf("policy %s does not type-check: %v", p, w)
		}
	}

	// Identities. The cdc holds `*` on the RBAC kinds, as clusterrole.yaml grants it.
	grant := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "test-rbac-writer"}, Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{"rbac.authorization.k8s.io"},
		Resources: []string{"roles", "rolebindings", "clusterroles", "clusterrolebindings"},
		Verbs:     []string{"*"},
	}}}
	if err := admin.Create(ctx, grant); err != nil {
		t.Fatal(err)
	}
	user := func(ns, sa string) string { return "system:serviceaccount:" + ns + ":" + sa }
	// The dedicated controller's username is what Deploy renders from the shipped templates (#875), in
	// the policy's namespace and in another one; never a literal.
	subjects := map[string]string{
		"cdc":           renderedControllerUsername(t, cdcNS, "v1-0-0"),
		"pool":          user(cdcNS, cdcPoolSA),
		"core-provider": user(cdcNS, "core-provider"),
		"cdc-elsewhere": renderedControllerUsername(t, "other", "v1-0-0"),
		// not a cdc: no version shape, and kagent's modelconfigs-v1alpha2, the lookalike that
		// danglingrbac.go's version discriminator exists to exclude.
		"not-controller": user(cdcNS, "snowplow-controller"),
		"kagent":         user(cdcNS, "modelconfigs-v1alpha2"),
	}
	for _, u := range subjects {
		parts := strings.Split(u, ":")
		if err := admin.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "test-writer-" + parts[2] + "-" + parts[3]},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: grant.Name},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: parts[3], Namespace: parts[2]}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	as := func(username string) (kubernetes.Interface, *warnings) {
		w := &warnings{}
		c := rest.CopyConfig(cfg)
		c.Impersonate = rest.ImpersonationConfig{UserName: username}
		c.WarningHandler = w
		cs, err := kubernetes.NewForConfig(c)
		if err != nil {
			t.Fatal(err)
		}
		return cs, w
	}
	cdc, cdcWarn := as(subjects["cdc"])

	n := 0
	name := func(p string) string { n++; return "gen-" + p + "-" + string(rune('a'+n%26)) + string(rune('a'+n/26)) }
	// fresh gives a generated object a new name on each call, so the same write can be repeated by
	// several identities and in several modes; a fixed name (a real chart's) is kept.
	fresh := func(old, prefix string) string {
		if strings.HasPrefix(old, "gen-") {
			return name(prefix)
		}
		return old
	}

	role := func(rules ...rbacv1.PolicyRule) *rbacv1.Role {
		return &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name("r"), Namespace: "tenant-ada"}, Rules: rules}
	}
	clusterRole := func(rules ...rbacv1.PolicyRule) *rbacv1.ClusterRole {
		return &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name("cr")}, Rules: rules}
	}
	rule := func(groups, resources, verbs string) rbacv1.PolicyRule {
		split := func(s string) []string { return strings.Split(s, ",") }
		return rbacv1.PolicyRule{APIGroups: split(groups), Resources: split(resources), Verbs: split(verbs)}
	}
	roleBinding := func(roleKind, roleName string, subs ...rbacv1.Subject) *rbacv1.RoleBinding {
		return &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name("rb"), Namespace: "tenant-ada"},
			RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: roleKind, Name: roleName}, Subjects: subs}
	}
	group := func(n string) rbacv1.Subject {
		return rbacv1.Subject{APIGroup: "rbac.authorization.k8s.io", Kind: "Group", Name: n}
	}
	sa := func(ns, n string) rbacv1.Subject {
		return rbacv1.Subject{Kind: "ServiceAccount", Namespace: ns, Name: n}
	}

	// Each write is made through a closure so the same list runs as the cdc (refused), as a control
	// (admitted), and in Warn (admitted with a warning).
	type write struct {
		what string
		do   func(c kubernetes.Interface) error
		msg  string // a fragment of the policy message that must be in the refusal
	}
	createRole := func(r *rbacv1.Role) func(kubernetes.Interface) error {
		return func(c kubernetes.Interface) error {
			cp := r.DeepCopy()
			cp.Name = fresh(cp.Name, "r")
			_, err := c.RbacV1().Roles(r.Namespace).Create(ctx, cp, metav1.CreateOptions{})
			return err
		}
	}
	createClusterRole := func(r *rbacv1.ClusterRole) func(kubernetes.Interface) error {
		return func(c kubernetes.Interface) error {
			cp := r.DeepCopy()
			cp.Name = fresh(cp.Name, "cr")
			_, err := c.RbacV1().ClusterRoles().Create(ctx, cp, metav1.CreateOptions{})
			return err
		}
	}
	createRoleBinding := func(b *rbacv1.RoleBinding) func(kubernetes.Interface) error {
		return func(c kubernetes.Interface) error {
			cp := b.DeepCopy()
			cp.Name = fresh(cp.Name, "rb")
			_, err := c.RbacV1().RoleBindings(b.Namespace).Create(ctx, cp, metav1.CreateOptions{})
			return err
		}
	}
	createClusterRoleBinding := func(roleName string, subs ...rbacv1.Subject) func(kubernetes.Interface) error {
		return func(c kubernetes.Interface) error {
			_, err := c.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: name("crb")},
				RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: roleName}, Subjects: subs}, metav1.CreateOptions{})
			return err
		}
	}

	const (
		msgVerbs    = "verbs escalate, bind or impersonate"
		msgWildcard = "* resources or * verbs on rbac.authorization.k8s.io or composition.krateo.io"
		msgGroups   = "apiGroups *"
		msgAgg      = "aggregationRule"
		msgRoleRef  = "cluster-admin, admin or edit"
		msgSubject  = "may not bind a subject"
	)
	denied := []write{
		{"Role with the escalate verb", createRole(role(rule("rbac.authorization.k8s.io", "roles", "escalate"))), msgVerbs},
		{"Role with the bind verb", createRole(role(rule("rbac.authorization.k8s.io", "clusterroles", "bind"))), msgVerbs},
		{"Role with the impersonate verb", createRole(role(rule("", "users,groups,serviceaccounts", "impersonate"))), msgVerbs},
		{"ClusterRole with the escalate verb", createClusterRole(clusterRole(rule("rbac.authorization.k8s.io", "clusterroles", "get,escalate"))), msgVerbs},
		{"Role with * verbs on rbac", createRole(role(rule("rbac.authorization.k8s.io", "roles,rolebindings", "*"))), msgWildcard},
		{"Role with * resources on rbac", createRole(role(rule("rbac.authorization.k8s.io", "*", "get"))), msgWildcard},
		{"ClusterRole with * resources on composition.krateo.io", createClusterRole(clusterRole(rule("composition.krateo.io", "*", "get,list"))), msgWildcard},
		{"Role with * verbs on composition.krateo.io", createRole(role(rule("composition.krateo.io", "fireworksapps", "*"))), msgWildcard},
		{"Role with rbac and core groups, * verbs", createRole(role(rule("rbac.authorization.k8s.io,", "roles,pods", "*"))), msgWildcard},
		{"Role with apiGroups *", createRole(role(rule("*", "pods", "get"))), msgGroups},
		{"ClusterRole with apiGroups *", createClusterRole(clusterRole(rule("*", "secrets", "get,list"))), msgGroups},
		{"ClusterRole with an aggregationRule", createClusterRole(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name("cr")},
			AggregationRule: &rbacv1.AggregationRule{ClusterRoleSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"rbac.example/aggregate-to-x": "true"}}}}}), msgAgg},
		{"RoleBinding to cluster-admin", createRoleBinding(roleBinding("ClusterRole", "cluster-admin", sa("tenant-ada", "app"))), msgRoleRef},
		{"RoleBinding to admin", createRoleBinding(roleBinding("ClusterRole", "admin", sa("tenant-ada", "app"))), msgRoleRef},
		{"RoleBinding to edit", createRoleBinding(roleBinding("ClusterRole", "edit", sa("tenant-ada", "app"))), msgRoleRef},
		{"ClusterRoleBinding to cluster-admin", createClusterRoleBinding("cluster-admin", sa("tenant-ada", "app")), msgRoleRef},
		{"RoleBinding to system:masters", createRoleBinding(roleBinding("ClusterRole", "view", group("system:masters"))), msgSubject},
		{"RoleBinding to system:unauthenticated", createRoleBinding(roleBinding("ClusterRole", "view", group("system:unauthenticated"))), msgSubject},
		{"RoleBinding to a kube-system ServiceAccount", createRoleBinding(roleBinding("ClusterRole", "view", sa("kube-system", "default"))), msgSubject},
		{"RoleBinding to a system: User", createRoleBinding(roleBinding("ClusterRole", "view", rbacv1.Subject{APIGroup: "rbac.authorization.k8s.io", Kind: "User", Name: "system:kube-scheduler"})), msgSubject},
		{"RoleBinding with one good and one foreign subject", createRoleBinding(roleBinding("ClusterRole", "view", group("admins"), group("system:masters"))), msgSubject},
		{"ClusterRoleBinding to system:serviceaccounts", createClusterRoleBinding("view", group("system:serviceaccounts")), msgSubject},
	}

	// What real charts render. selfservice-krateo's etcd-snapshots Role and RoleBinding, measured on
	// demo (design comment of #812, section 2.2): statefulsets get on resourceNames, and
	// snapshot.storage.k8s.io volumesnapshots get,list,watch,create,delete. The binding references its
	// own Role; its subject is not in the measurement, so a ServiceAccount of the tenant namespace stands
	// in. The second Role is the ownership-Lease Role the static cdc template renders (lease-role.yaml),
	// and the third is the pages shape: a Role bound to a Group. None of them may be refused.
	etcdRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "demo-1029-etcd-snapshots", Namespace: "tenant-ada"}, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{"apps"}, Resources: []string{"statefulsets"}, Verbs: []string{"get"}, ResourceNames: []string{"tenant-ada-etcd"}},
		{APIGroups: []string{"snapshot.storage.k8s.io"}, Resources: []string{"volumesnapshots"}, Verbs: []string{"get", "list", "watch", "create", "delete"}},
	}}
	leaseRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "fireworksapps-v1-0-0-lease", Namespace: "tenant-ada"}, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"create"}},
		{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"get", "update"}, ResourceNames: []string{"v1-0-0.fireworksapps.composition.krateo.io"}},
		{APIGroups: []string{"rbac.authorization.k8s.io"}, Resources: []string{"roles"}, Verbs: []string{"get"}, ResourceNames: []string{"fireworksapps-v1-0-0-lease"}},
	}}
	allowed := []write{
		{"selfservice-krateo etcd-snapshots Role", createRole(etcdRole), ""},
		{"selfservice-krateo etcd-snapshots RoleBinding", createRoleBinding(&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-1029-etcd-snapshots", Namespace: "tenant-ada"},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: etcdRole.Name},
			Subjects:   []rbacv1.Subject{sa("tenant-ada", "etcd-snapshotter")}}), ""},
		{"a lease Role (leases get/update by resourceNames)", createRole(leaseRole), ""},
		{"a pages-style Role bound to a Group", createRole(&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "admins-read-alerts-pages", Namespace: "tenant-ada"}, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"widgets.templates.krateo.io"}, Resources: []string{"pages"}, Verbs: []string{"get", "list"}}}}), ""},
		{"a Role bound to Group admins", createRoleBinding(&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "admins-read-alerts-pages", Namespace: "tenant-ada"},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: "admins-read-alerts-pages"},
			Subjects:   []rbacv1.Subject{group("admins"), group("system:authenticated")}}), ""},
		{"a ClusterRoleBinding to the built-in view", createClusterRoleBinding("view", sa("tenant-ada", "app")), ""},
		{"a ClusterRole with explicit verbs on the rbac group's reads", createClusterRole(clusterRole(rule("rbac.authorization.k8s.io", "clusterroles", "get,list,watch"))), ""},
	}

	// waitDenied waits until the policy is enforced: the first write the apiserver would refuse is refused.
	waitFor(t, "the policy to be enforced", func() bool { return denied[0].do(cdc) != nil })

	t.Run("the cdc is refused each deny shape, with the policy's message", func(t *testing.T) {
		for _, w := range denied {
			err := w.do(cdc)
			if err == nil {
				t.Errorf("%s: admitted, want refused", w.what)
				continue
			}
			if !apierrors.IsInvalid(err) && !apierrors.IsForbidden(err) {
				t.Errorf("%s: refused with %v, want an admission denial", w.what, err)
			}
			if !strings.Contains(err.Error(), "krateo cdc RBAC policy") || !strings.Contains(err.Error(), w.msg) {
				t.Errorf("%s: refused with %q, want the policy's message containing %q", w.what, err, w.msg)
			}
		}
	})
	t.Run("a pool is refused the same", func(t *testing.T) {
		pool, _ := as(subjects["pool"])
		if err := denied[0].do(pool); err == nil || !strings.Contains(err.Error(), "krateo cdc RBAC policy") {
			t.Errorf("a pool ServiceAccount was not bounded: %v", err)
		}
	})
	t.Run("the cdc still creates what real charts render", func(t *testing.T) {
		for _, w := range allowed {
			if err := w.do(cdc); err != nil {
				t.Errorf("%s: refused: %v", w.what, err)
			}
		}
		if s := cdcWarn.all(); s != "" {
			t.Errorf("Deny mode warned on admitted writes: %s", s)
		}
	})
	t.Run("an UPDATE is judged too", func(t *testing.T) {
		r := role(rule("coordination.k8s.io", "leases", "get"))
		if err := createRole(r)(cdc); err != nil {
			t.Fatal(err)
		}
		r.Rules = append(r.Rules, rule("rbac.authorization.k8s.io", "roles", "escalate"))
		_, err := cdc.RbacV1().Roles(r.Namespace).Update(ctx, r, metav1.UpdateOptions{})
		if err == nil || !strings.Contains(err.Error(), msgVerbs) {
			t.Errorf("an update adding escalate was admitted or refused for another reason: %v", err)
		}
	})
	t.Run("controls: the same writes by an identity that is not a cdc are admitted, in Deny mode", func(t *testing.T) {
		for _, who := range []string{"core-provider", "cdc-elsewhere", "not-controller", "kagent"} {
			c, _ := as(subjects[who])
			for _, w := range denied {
				if err := w.do(c); err != nil {
					t.Errorf("%s (%s) was refused: %v", w.what, who, err)
				}
			}
		}
	})
	t.Run("an exception names the object, the namespace and the release", func(t *testing.T) {
		annotated := func(b *rbacv1.RoleBinding, release string) *rbacv1.RoleBinding {
			if release != "" {
				b.Annotations = map[string]string{"meta.helm.sh/release-name": release}
			}
			return b
		}
		mk := func(name, release string) func(kubernetes.Interface) error {
			b := roleBinding("ClusterRole", "cluster-admin", group("admins"))
			b.Name = name
			return createRoleBinding(annotated(b, release))
		}
		if err := mk("portal-admin", "portal")(cdc); err != nil {
			t.Errorf("the excepted binding of release portal was refused: %v", err)
		}
		if err := mk("portal-admin-2", "portal")(cdc); err == nil {
			t.Error("another binding name rode the exception")
		}
		if err := admin.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "portal-admin", Namespace: "tenant-ada"}}); err != nil {
			t.Fatal(err)
		}
		if err := mk("portal-admin", "other-release")(cdc); err == nil || !strings.Contains(err.Error(), msgRoleRef) {
			t.Errorf("the same name under another release was admitted: %v", err)
		}
		if err := mk("portal-admin", "")(cdc); err == nil || !strings.Contains(err.Error(), msgRoleRef) {
			t.Errorf("the same name with no release annotation was admitted: %v", err)
		}
		crb := func(release string) error {
			_, err := cdc.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster-admin-binding-krateo-system", Annotations: map[string]string{"meta.helm.sh/release-name": release}},
				RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"},
				Subjects:   []rbacv1.Subject{group("admins")}}, metav1.CreateOptions{})
			return err
		}
		if err := crb("snowplow"); err == nil || !strings.Contains(err.Error(), msgRoleRef) {
			t.Errorf("the cluster-scoped exception rode another release: %v", err)
		}
		if err := crb("portal"); err != nil {
			t.Errorf("the cluster-scoped exception was refused: %v", err)
		}
	})
	t.Run("without portal's exception its cluster-admin binding is refused", func(t *testing.T) {
		b := roleBinding("ClusterRole", "cluster-admin", group("admins"))
		b.Name = "portal-no-exception"
		b.Annotations = map[string]string{"meta.helm.sh/release-name": "portal"}
		if err := createRoleBinding(b)(cdc); err == nil || !strings.Contains(err.Error(), msgRoleRef) {
			t.Errorf("a cluster-admin binding of portal outside the exception list was admitted: %v", err)
		}
	})
	t.Run("an aggregationRule is excepted only by name and release", func(t *testing.T) {
		agg := func(name, release string) error {
			cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name},
				AggregationRule: &rbacv1.AggregationRule{ClusterRoleSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"x": "true"}}}}}
			if release != "" {
				cr.Annotations = map[string]string{"meta.helm.sh/release-name": release}
			}
			_, err := cdc.RbacV1().ClusterRoles().Create(ctx, cr, metav1.CreateOptions{})
			return err
		}
		if err := agg("agg-exempt", "other-release"); err == nil || !strings.Contains(err.Error(), msgAgg) {
			t.Errorf("the excepted name under another release was admitted: %v", err)
		}
		if err := agg("agg-exempt", ""); err == nil || !strings.Contains(err.Error(), msgAgg) {
			t.Errorf("the excepted name with no release annotation was admitted: %v", err)
		}
		if err := agg("agg-exempt", "kyverno"); err != nil {
			t.Errorf("the excepted aggregated ClusterRole was refused: %v", err)
		}
	})
	t.Run("no parameter object: creating, editing or deleting one cannot widen or break the policy", func(t *testing.T) {
		// The name the previous design used. A ConfigMap that names another namespace and excepts
		// everything must change nothing, and a delete must change nothing either.
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "release-core-provider-cdc-rbac-policy-params", Namespace: cdcNS},
			Data: map[string]string{"cdcNamespace": "other", "exceptions": "Role/tenant-ada/everything/x"}}
		if err := admin.Create(ctx, cm); err != nil {
			t.Fatal(err)
		}
		if err := denied[0].do(cdc); err == nil || !strings.Contains(err.Error(), "krateo cdc RBAC policy") {
			t.Errorf("a look-alike parameter ConfigMap changed what the cdc may write: %v", err)
		}
		if err := admin.Delete(ctx, cm); err != nil {
			t.Fatal(err)
		}
		if err := denied[0].do(cdc); err == nil || !strings.Contains(err.Error(), "krateo cdc RBAC policy") {
			t.Errorf("deleting a ConfigMap changed what the cdc may write: %v", err)
		}
		// And a non-cdc identity is admitted in Deny mode throughout: the policy cannot be the cause of an
		// outage of RBAC writes for anyone else.
		other, _ := as(subjects["core-provider"])
		for _, w := range append(append([]write{}, denied...), allowed...) {
			if err := w.do(other); err != nil && !apierrors.IsAlreadyExists(err) {
				t.Errorf("%s by a non-cdc identity in Deny mode: %v", w.what, err)
			}
		}
	})

	t.Run("Warn: the same violations are admitted, each with a warning", func(t *testing.T) {
		for _, b := range bindingNames {
			bind := &unstructured.Unstructured{}
			bind.SetAPIVersion("admissionregistration.k8s.io/v1")
			bind.SetKind("ValidatingAdmissionPolicyBinding")
			if err := admin.Get(ctx, client.ObjectKey{Name: b}, bind); err != nil {
				t.Fatal(err)
			}
			if err := unstructured.SetNestedStringSlice(bind.Object, []string{"Warn", "Audit"}, "spec", "validationActions"); err != nil {
				t.Fatal(err)
			}
			if err := admin.Update(ctx, bind); err != nil {
				t.Fatal(err)
			}
		}
		waitFor(t, "Warn to admit the escalate Role", func() bool { return denied[0].do(cdc) == nil })
		for _, w := range denied {
			c, ws := as(subjects["cdc"])
			if err := w.do(c); err != nil {
				t.Errorf("%s: refused in Warn,Audit: %v", w.what, err)
				continue
			}
			if got := ws.all(); !strings.Contains(got, "krateo cdc RBAC policy") || !strings.Contains(got, w.msg) {
				t.Errorf("%s: admitted without the policy's warning, got %q", w.what, got)
			}
		}
		// A write that is fine in Deny warns of nothing in Warn.
		c, ws := as(subjects["cdc"])
		r := role(rule("coordination.k8s.io", "leases", "get"))
		if err := createRole(r)(c); err != nil {
			t.Fatal(err)
		}
		if got := ws.all(); got != "" {
			t.Errorf("a clean write warned: %q", got)
		}
	})
}
