//go:build envtest

// #942, the exception grant's objects against a real apiserver:
//
//   - FlowWritesRevokesAndKeepsTheSharedObjectsClean: the granter in write mode, end to end (a fake
//     chart-inspector, the real reconciler). The exception objects exist before the marker says Granted,
//     carry no provenance and only their own owner key, the shared <release>-krateo-rbac objects hold only the
//     derived grant, and the composition's deletion revokes the exception objects.
//
//   - ShadowWritesNothing: with an exception on the list, shadow and off persist no write at all; write is the control.
//
//   - EffectFollowsTheList: with the RBAC authorizer on, the controller's identity can update the excepted role
//     while the exception is on the list, and cannot once the list drops it (the objects are deleted).
//
//     Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path -i) \
//     go test -tags envtest ./internal/controllers/compositiondefinitions/ -run RBACGranter942 -v
package compositiondefinitions

import (
	"context"
	"strconv"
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
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const flowExceptions = `["ClusterRole//x-cr/rel-m","Role/team/x-role/rel-m"]`

func flowAnswers() []rbacgrant.Resource {
	return []rbacgrant.Resource{{Group: "", Resource: "nodes", Verbs: verbsGLW}, {Group: "", Resource: "configmaps", Namespace: "team", Verbs: verbsGLW}}
}

func TestRBACGranter942FlowWritesRevokesAndKeepsTheSharedObjectsClean(t *testing.T) {
	e := startStzEnv(t)
	ctx := context.Background()
	if err := e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}); err != nil {
		t.Fatal(err)
	}
	h := startGranter(t, e, rbacgrant.ModeWrite, flowExceptions)
	h.insp.answers = map[string][]rbacgrant.Resource{"m": flowAnswers()}
	h.definition(t, "local", false)
	h.composition(t, "m", "")
	shared, exc := rbacgrant.ObjectName(granterRelease+"m"), rbacgrant.ExceptionsObjectName(granterRelease+"m")
	waitFor(t, "granted", func() bool { return h.markerState(t, shared) == rbacgrant.GrantStateGranted })

	// the marker is written last: with it present, the exception grant is complete
	ecr, ok := h.clusterRole(t, exc)
	if !ok {
		t.Fatal("the marker says Granted but the exception ClusterRole does not exist")
	}
	if want := []rbacv1.PolicyRule{{APIGroups: []string{rbacgrant.GroupRBAC}, Resources: []string{"clusterroles"}, ResourceNames: []string{"x-cr"}, Verbs: []string{"escalate"}}}; !equalRules(ecr.Rules, want) {
		t.Errorf("exception ClusterRole rules %v, want %v", ecr.Rules, want)
	}
	for _, o := range []struct {
		o   client.Object
		key types.NamespacedName
	}{
		{&rbacv1.ClusterRoleBinding{}, types.NamespacedName{Name: exc}},
		{&rbacv1.Role{}, types.NamespacedName{Namespace: "team", Name: exc}},
		{&rbacv1.RoleBinding{}, types.NamespacedName{Namespace: "team", Name: exc}},
	} {
		if !h.hasObject(t, o.o, o.key) {
			t.Errorf("%T %v does not exist although the marker says Granted", o.o, o.key)
		}
	}
	for k := range ecr.Annotations {
		if strings.HasPrefix(k, "provenance.rbac.krateo.io/") {
			t.Errorf("the exception ClusterRole carries a provenance annotation %q", k)
		}
	}
	uid := h.liveComposition(t, "m").GetUID()
	if _, ok := ecr.Labels[rbacgrant.ExceptionsOwnerLabelKey(uid)]; !ok {
		t.Errorf("no exception owner key on %v", ecr.Labels)
	}
	if _, ok := ecr.Labels[rbacgrant.OwnerLabelKey(uid)]; ok {
		t.Errorf("the shared owner key is on the exception object: the shared revoke and prune would see it")
	}
	scr, _ := h.clusterRole(t, shared)
	for _, r := range scr.Rules {
		if len(r.Verbs) == 1 && r.Verbs[0] == "escalate" {
			t.Errorf("the shared ClusterRole carries an escalate rule: %v", r)
		}
	}

	// the composition goes: the exception objects go with it
	if err := e.kube.Delete(ctx, h.liveComposition(t, "m")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exception objects revoked", func() bool {
		_, ok := h.clusterRole(t, exc)
		return !ok && !h.hasObject(t, &rbacv1.Role{}, types.NamespacedName{Namespace: "team", Name: exc}) &&
			!h.hasObject(t, &rbacv1.ClusterRoleBinding{}, types.NamespacedName{Name: exc}) &&
			!h.hasObject(t, &rbacv1.RoleBinding{}, types.NamespacedName{Namespace: "team", Name: exc})
	})
}

func equalRules(a, b []rbacv1.PolicyRule) bool { return sameRuleList(a, b) }

func TestRBACGranter942ShadowAndOffWriteNothing(t *testing.T) {
	run := func(t *testing.T, mode rbacgrant.Mode) (all, rbac []string) {
		e := startStzEnv(t)
		if err := e.kube.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}); err != nil {
			t.Fatal(err)
		}
		h := startGranter(t, e, mode, flowExceptions)
		h.insp.answers = map[string][]rbacgrant.Resource{"m": flowAnswers()}
		h.definition(t, "local", false)
		h.composition(t, "m", "")
		switch mode {
		case rbacgrant.ModeWrite:
			waitFor(t, "write", func() bool {
				return h.markerState(t, rbacgrant.ObjectName(granterRelease+"m")) == rbacgrant.GrantStateGranted
			})
		case rbacgrant.ModeShadow:
			waitFor(t, "a shadow pass", func() bool { return h.insp.callsFor("m") >= 1 && h.result(t, granterResultMissing) >= 1 })
			time.Sleep(3 * time.Second)
		default:
			time.Sleep(4 * time.Second)
		}
		return h.wire.snapshot(), h.wire.rbacWrites()
	}
	for _, mode := range []rbacgrant.Mode{rbacgrant.ModeOff, rbacgrant.ModeShadow} {
		if all, _ := run(t, mode); len(all) != 0 {
			t.Errorf("mode %s persisted writes: %v", mode, all)
		}
	}
	// the control: write mode writes the exception objects in this same scenario
	_, rbac := run(t, rbacgrant.ModeWrite)
	// (the wire recorder sees POST paths without the name: 4 shared objects + 4 exception objects + the marker)
	posts := 0
	for _, w := range rbac {
		if strings.HasPrefix(w, "POST ") {
			posts++
		}
	}
	if posts < 8 {
		t.Errorf("control: write mode recorded %d object creations (%v), want 8: the shared ClusterRole, binding, Role, RoleBinding and the exception ones", posts, rbac)
	}
}

// With the apiserver's RBAC authorizer on: the grant is in effect while the exception is listed and gone once
// the list drops it.
func TestRBACGranter942EffectFollowsTheList(t *testing.T) {
	e := startStzEnv(t)
	ctx := context.Background()
	dyn, err := dynamic.NewForConfig(e.cfg.Config)
	if err != nil {
		t.Fatal(err)
	}
	w := &grantWriter{dyn: dyn}
	wide := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list"}}}
	root := kubernetes.NewForConfigOrDie(e.cfg.Config)
	if _, err := root.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "filled"}, Rules: wide}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	sa := rbacv1.Subject{Kind: "ServiceAccount", Name: "cdc-eff", Namespace: stzNS}
	c := rest.CopyConfig(e.cfg.Config)
	c.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + stzNS + ":cdc-eff"}
	cs := kubernetes.NewForConfigOrDie(c)
	n := 0
	update := func() error {
		cur, err := cs.RbacV1().ClusterRoles().Get(ctx, "filled", metav1.GetOptions{})
		if err != nil {
			return err
		}
		n++
		cur.Labels = map[string]string{"t": strconv.Itoa(n)}
		_, err = cs.RbacV1().ClusterRoles().Update(ctx, cur, metav1.UpdateOptions{})
		return err
	}
	until := func(what string, ok func(error) bool) {
		t.Helper()
		var err error
		for end := time.Now().Add(25 * time.Second); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
			if err = update(); ok(err) {
				return
			}
		}
		t.Fatalf("%s: last error %v", what, err)
	}
	base := rbacgrant.Compute([]rbacgrant.Resource{{Group: rbacv1.GroupName, Resource: "clusterroles", Name: "filled", Verbs: []string{"get", "update"}}})
	// the control arm: the base grant alone does not allow the update
	if _, err := w.grant(ctx, grantInput{release: "eff", uid: "u", digest: strings.Repeat("a", 64), want: base, subject: sa}); err != nil {
		t.Fatal(err)
	}
	until("update without the exception", func(err error) bool {
		return err != nil && apierrors.IsForbidden(err) && strings.Contains(err.Error(), escalationRefused)
	})
	// listed
	exc, _ := rbacgrant.ParseExceptions(`["ClusterRole//filled/eff"]`)
	if _, err := w.grant(ctx, grantInput{release: "eff", uid: "u", digest: strings.Repeat("a", 64), want: base, exceptions: exc.Grant("eff", nil), subject: sa}); err != nil {
		t.Fatal(err)
	}
	until("update with the exception", func(err error) bool { return err == nil })
	// dropped from the list: the objects are deleted and the identity loses the grant
	if _, err := w.grant(ctx, grantInput{release: "eff", uid: "u", digest: strings.Repeat("a", 64), want: base, subject: sa}); err != nil {
		t.Fatal(err)
	}
	until("update after the exception was dropped", func(err error) bool {
		return err != nil && apierrors.IsForbidden(err) && strings.Contains(err.Error(), escalationRefused)
	})
	if _, err := root.RbacV1().ClusterRoles().Get(ctx, rbacgrant.ExceptionsObjectName("eff"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the exception ClusterRole survived the dropped exception: %v", err)
	}
}
