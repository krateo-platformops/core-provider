//go:build envtest

// #942: an object on the approved exception list is also what the granter grants for. A ServiceAccount that
// holds ONLY the granter's grant for its release, on a real apiserver with the RBAC authorizer on, can write
// the excepted role (create it, and update one whose rules another identity filled with permissions the
// ServiceAccount lacks) and cannot write the same role when it is not on the list. The grant is written by
// the granter's own writer (grantWriter.grant) from rbacgrant.Compute and Exceptions.Grant, not built by hand.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path -i) \
//	go test -tags envtest ./internal/controllers/compositiondefinitions/ -run RBACGranter942 -v
package compositiondefinitions

import (
	"context"
	"encoding/json"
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
	"k8s.io/utils/ptr"
)

const escalationRefused = "not currently held"

func TestRBACGranter942ExceptedRolesAreWritableAndOthersAreNot(t *testing.T) {
	e := startStzEnv(t)
	ctx := context.Background()
	if err := e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}); err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(e.cfg.Config)
	if err != nil {
		t.Fatal(err)
	}
	w := &grantWriter{dyn: dyn}

	// What the contained rules look like: permissions the controller does NOT hold.
	wide := []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles"}, ResourceNames: []string{"some-other-cr"}, Verbs: []string{"escalate"}},
	}
	wideNS := wide[:1]

	// The chart observations chart-inspector reports for the controller: the roles it writes, named.
	// A named observation with verbs ["*"] is the tracer's named case: name-scoped verbs plus an unscoped create.
	// (No verbs at all would be the legacy unscoped "*", which would hide the exception.)
	star := []string{"*"}
	obs := func(names ...string) []rbacgrant.Resource {
		var out []rbacgrant.Resource
		for _, n := range names {
			out = append(out,
				rbacgrant.Resource{Group: rbacv1.GroupName, Resource: "clusterroles", Name: n, Verbs: star},
				rbacgrant.Resource{Group: rbacv1.GroupName, Resource: "roles", Namespace: "team", Name: n, Verbs: star})
		}
		return out
	}
	ex, err := rbacgrant.ParseExceptions(`["ClusterRole//listed-cr/rel-listed","Role/team/listed-role/rel-listed",
		"ClusterRole//unlisted-cr/rel-other"]`)
	if err != nil {
		t.Fatal(err)
	}

	// Two releases with identical observations; only "rel-listed" has exceptions naming its objects. The
	// third entry is another release's: it must not help rel-unlisted.
	sas := map[string]string{}
	for i, release := range []string{"rel-listed", "rel-unlisted"} {
		sa := "cdc-" + release
		sas[release] = "system:serviceaccount:krateo-system:" + sa
		want := rbacgrant.Compute(obs("listed-cr", "unlisted-cr", "listed-role", "unlisted-role"))
		if _, err := w.grant(ctx, grantInput{release: release, uid: types.UID("uid-" + release), digest: strings.Repeat("a", 64), want: want, exceptions: ex.Grant(release, nil),
			subject: rbacv1.Subject{Kind: "ServiceAccount", Name: sa, Namespace: stzNS}}); err != nil {
			t.Fatalf("granting %s (%d): %v", release, i, err)
		}
	}
	as := func(user string) kubernetes.Interface {
		c := rest.CopyConfig(e.cfg.Config)
		c.Impersonate = rest.ImpersonationConfig{UserName: user}
		cs, err := kubernetes.NewForConfig(c)
		if err != nil {
			t.Fatal(err)
		}
		return cs
	}
	listed, unlisted := as(sas["rel-listed"]), as(sas["rel-unlisted"])

	// retry absorbs the apiserver's RBAC cache catching up with the grant just written; it stops at the
	// first answer that is not "Forbidden for a reason other than want".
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

	// A CREATE is written as a server-side apply (a PATCH with the name in the URL), which is how the cdc
	// writes. A POST create carries no name in the URL, and the apiserver's escalate check reads that
	// name: a resourceNames-scoped escalate never matches it. TestRBACGranter942PostCreateIsNotCovered
	// pins that limit.
	apply := func(cs kubernetes.Interface, obj any, name, ns string) error {
		raw, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		opts := metav1.PatchOptions{FieldManager: "test-controller", Force: ptr.To(true)}
		if ns == "" {
			_, err = cs.RbacV1().ClusterRoles().Patch(ctx, name, types.ApplyPatchType, raw, opts)
		} else {
			_, err = cs.RbacV1().Roles(ns).Patch(ctx, name, types.ApplyPatchType, raw, opts)
		}
		return err
	}
	cr := func(name string) *rbacv1.ClusterRole {
		return &rbacv1.ClusterRole{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole"},
			ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: wide}
	}
	rl := func(name string) *rbacv1.Role {
		return &rbacv1.Role{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team"}, Rules: wideNS}
	}

	// 1. The same write is refused when the object is not on the list (a different name of the same
	// release, and the same name under a release with no exception for it).
	for what, fn := range map[string]func() error{
		"unlisted ClusterRole, listed release":   func() error { return apply(listed, cr("unlisted-cr"), "unlisted-cr", "") },
		"listed name, release without exception": func() error { return apply(unlisted, cr("listed-cr"), "listed-cr", "") },
		"unlisted Role, listed release":          func() error { return apply(listed, rl("unlisted-role"), "unlisted-role", "team") },
	} {
		err := retry(what, escalationRefused, fn)
		if err == nil || !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), escalationRefused) {
			t.Errorf("%s: err %v, want Forbidden %q", what, err, escalationRefused)
		}
	}

	// 2. CREATE a ClusterRole that contains escalate on another ClusterRole, and a Role that holds secrets,
	// both on the list.
	if err := retry("create listed ClusterRole", "", func() error { return apply(listed, cr("listed-cr"), "listed-cr", "") }); err != nil {
		t.Fatalf("an excepted ClusterRole could not be created by the controller that holds only the granter's grant: %v", err)
	}
	if err := retry("create excepted Role", "", func() error { return apply(listed, rl("listed-role"), "listed-role", "team") }); err != nil {
		t.Fatalf("an excepted Role could not be created: %v", err)
	}

	// 2b. A server-side-apply PATCH of the role that now exists (the same call as 2, on an existing object).
	if err := retry("patch existing listed ClusterRole", "", func() error { return apply(listed, cr("listed-cr"), "listed-cr", "") }); err != nil {
		t.Fatalf("an SSA patch of an existing excepted ClusterRole failed: %v", err)
	}

	// 3. UPDATE a role whose rules ANOTHER identity filled with permissions the controller lacks: the
	// update must succeed when it is on the list, and fail when it is not (the control arm).
	mk := func(name string) {
		t.Helper()
		if _, err := kubernetes.NewForConfigOrDie(e.cfg.Config).RbacV1().ClusterRoles().Create(ctx,
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: wide}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	mk("listed-cr-filled")
	mk("unlisted-cr-filled")
	// listed-cr-filled is excepted for rel-listed through a second grant that names it.
	ex2, _ := rbacgrant.ParseExceptions(`["ClusterRole//listed-cr/rel-listed","Role/team/listed-role/rel-listed","ClusterRole//listed-cr-filled/rel-listed"]`)
	want := rbacgrant.Compute(append(obs("listed-cr", "unlisted-cr", "listed-role", "unlisted-role"),
		rbacgrant.Resource{Group: rbacv1.GroupName, Resource: "clusterroles", Name: "listed-cr-filled", Verbs: star},
		rbacgrant.Resource{Group: rbacv1.GroupName, Resource: "clusterroles", Name: "unlisted-cr-filled", Verbs: star}))
	if _, err := w.grant(ctx, grantInput{release: "rel-listed", uid: types.UID("uid-rel-listed"), digest: strings.Repeat("a", 64), want: want, exceptions: ex2.Grant("rel-listed", nil),
		subject: rbacv1.Subject{Kind: "ServiceAccount", Name: "cdc-rel-listed", Namespace: stzNS}}); err != nil {
		t.Fatal(err)
	}
	update := func(name string) error {
		cur, err := listed.RbacV1().ClusterRoles().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		cur.Labels = map[string]string{"touched": "by-the-controller"}
		_, err = listed.RbacV1().ClusterRoles().Update(ctx, cur, metav1.UpdateOptions{})
		return err
	}
	if err := retry("update listed", "", func() error { return update("listed-cr-filled") }); err != nil {
		t.Fatalf("the controller could not update an excepted ClusterRole whose rules another identity filled: %v", err)
	}
	if err := retry("update unlisted", escalationRefused, func() error { return update("unlisted-cr-filled") }); err == nil || !strings.Contains(err.Error(), escalationRefused) {
		t.Errorf("update of a role not on the list: err %v, want Forbidden %q", err, escalationRefused)
	}
}

// A POST create sends no name in the URL, and the apiserver's escalation check reads the name from the
// request, so a resourceNames-scoped `escalate` (what the exception grants, on purpose) does not cover it.
// This pins the limit so a change in the apiserver shows: an excepted object is written by apply or by
// update, not by a client-side POST.
func TestRBACGranter942PostCreateIsNotCovered(t *testing.T) {
	e := startStzEnv(t)
	ctx := context.Background()
	dyn, err := dynamic.NewForConfig(e.cfg.Config)
	if err != nil {
		t.Fatal(err)
	}
	ex, _ := rbacgrant.ParseExceptions(`["ClusterRole//listed-cr/rel"]`)
	want := rbacgrant.Compute([]rbacgrant.Resource{{Group: rbacv1.GroupName, Resource: "clusterroles", Name: "listed-cr", Verbs: []string{"*"}}})
	if _, err := (&grantWriter{dyn: dyn}).grant(ctx, grantInput{release: "rel", uid: "u", digest: strings.Repeat("a", 64), want: want, exceptions: ex.Grant("rel", nil),
		subject: rbacv1.Subject{Kind: "ServiceAccount", Name: "cdc-rel", Namespace: stzNS}}); err != nil {
		t.Fatal(err)
	}
	c := rest.CopyConfig(e.cfg.Config)
	c.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + stzNS + ":cdc-rel"}
	cs := kubernetes.NewForConfigOrDie(c)
	deadline := time.Now().Add(20 * time.Second)
	for {
		_, err = cs.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "listed-cr"},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}}}}, metav1.CreateOptions{})
		if (err != nil && strings.Contains(err.Error(), escalationRefused)) || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err == nil || !strings.Contains(err.Error(), escalationRefused) {
		t.Fatalf("a POST create of an excepted ClusterRole: err %v, want Forbidden %q (the apiserver reads no name on a POST)", err, escalationRefused)
	}
}
