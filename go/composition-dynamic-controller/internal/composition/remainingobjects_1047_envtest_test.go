//go:build envtest

package composition

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
	"helm.sh/helm/v3/pkg/release"
	helmtime "helm.sh/helm/v3/pkg/time"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

// arm1047 is an application whose chart drops the ConfigMap "extra" (in extraNS) while its deletion is refused.
type arm1047 struct {
	*arm636
	extraNS string
	dropped atomic.Bool // what chart-inspector answers
}

func (e *env636) arm1047(t *testing.T, ns string, mode rbac.PruneMode, extraNS string) *arm1047 {
	t.Helper()
	a := &arm1047{extraNS: extraNS}
	chart := map[string]string{"extra.yaml": "{{- if .Values.both }}\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: extra\n  namespace: " + extraNS + "\ndata:\n  k: v\n{{- end }}\n"}
	a.arm636 = e.arm(t, ns, getter636{ann: map[string]string{}, url: serveChart636(t, "0.1.0", chart)})
	a.h.rbacPrune = mode
	inspector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		object := func(group, resource, namespace, name string) map[string]any {
			return map[string]any{"group": group, "version": "v1", "resource": resource, "namespace": namespace, "name": name, "verbs": []string{"*"}}
		}
		out := []map[string]any{object("", "persistentvolumeclaims", ns, "data"), object("batch", "jobs", ns, "hook-1")}
		for _, n := range []string{"app", "hook-2", "hook-3", "upgrade-ran", "predelete-ran"} {
			out = append(out, object("", "configmaps", ns, n))
		}
		if !a.dropped.Load() {
			out = append(out, object("", "configmaps", extraNS, "extra"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(inspector.Close)
	a.h.chartInspectorUrl = inspector.URL
	if extraNS != ns {
		if _, err := e.kube.CoreV1().Namespaces().Create(e.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: extraNS}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

// refuseDeletion makes the API server refuse to delete the ConfigMap "extra", as an admission policy does.
func (e *env636) refuseDeletion(t *testing.T) {
	t.Helper()
	policies := e.kube.AdmissionregistrationV1()
	fail := admissionv1.Fail
	if _, err := policies.ValidatingAdmissionPolicies().Create(e.ctx, &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "keep-extra"},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{FailurePolicy: &fail,
			MatchConstraints: &admissionv1.MatchResources{ResourceRules: []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
				Operations: []admissionv1.OperationType{admissionv1.Delete}, Rule: admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}}}}}},
			Validations: []admissionv1.Validation{{Expression: "oldObject.metadata.name != 'extra' || has(oldObject.metadata.labels.free)"}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := policies.ValidatingAdmissionPolicyBindings().Create(e.ctx, &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "keep-extra"},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: "keep-extra", ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	probe := e.kube.CoreV1().ConfigMaps("default")
	if _, err := probe.Create(e.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "extra", Labels: map[string]string{"a": "b"}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(time.Minute); probe.Delete(e.ctx, "extra", metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}}) == nil; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the policy never took effect")
		}
	}
}

func (a *arm1047) pass() {
	a.t.Helper()
	if err := a.observe(); err != nil {
		a.t.Fatal(err)
	}
}

// mayDelete asks the API server whether the controller's ServiceAccount may delete the ConfigMap. want is waited
// for, because the authorizer follows a changed role after a moment.
func (a *arm1047) mayDelete(namespace, name string, want bool) {
	a.t.Helper()
	got := !want
	for end := time.Now().Add(5 * time.Second); got != want && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		r, err := a.e.kube.AuthorizationV1().SubjectAccessReviews().Create(a.e.ctx, &authzv1.SubjectAccessReview{Spec: authzv1.SubjectAccessReviewSpec{
			User:               "system:serviceaccount:" + a.ns + ":cdc",
			ResourceAttributes: &authzv1.ResourceAttributes{Namespace: namespace, Verb: "delete", Resource: "configmaps", Name: name}}}, metav1.CreateOptions{})
		if err != nil {
			a.t.Fatal(err)
		}
		got = r.Status.Allowed
	}
	if got != want {
		a.t.Errorf("the controller may delete %s/%s: %v, want %v", namespace, name, got, want)
	}
}

func (a *arm1047) extra(change string) {
	a.t.Helper()
	if _, err := a.e.kube.CoreV1().ConfigMaps(a.extraNS).Patch(a.e.ctx, "extra", types.MergePatchType, []byte(change), metav1.PatchOptions{}); err != nil {
		a.t.Fatal(err)
	}
}

// The ways to a release that has forgotten an object that is still there.
const (
	afterRollback  = "a rollback of an interrupted upgrade"
	thenOther      = "a rollback of an interrupted upgrade, then another version"
	afterUnknown   = "a failed revision that does not say what it applied"
	afterReinstall = "a lost release installed again"
)

// forgotten drops "extra" along one of these ways, and checks the premise of #1047: the release says deployed and
// has forgotten an object that is still there. An upgrade alone does not get there: plumbing keeps an object that
// Helm failed to delete in the new revision (TestEnvtest_1047_AnUpgradeKeepsWhatItFailedToDelete).
func (a *arm1047) forgotten(way string) {
	a.t.Helper()
	a.firstInstall(false)
	a.pass()
	a.mayDelete(a.extraNS, "extra", true)
	st, name := a.storage(), a.relName()
	switch way {
	case afterRollback, thenOther:
		// Revision 2 has no "extra", and revision 3, which creates it again, is interrupted after its objects:
		// that is what is stored when the controller is killed there.
		a.extra(`{"metadata":{"labels":{"free":"yes"}}}`)
		a.edit(a.fixSpec)
		a.pass()
		if _, err := a.e.kube.CoreV1().ConfigMaps(a.extraNS).Get(a.e.ctx, "extra", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			a.t.Fatalf("premise: revision 2 deleted extra: %v", err)
		}
		a.edit(func(u *unstructured.Unstructured) {
			a.fixSpec(u)
			_ = unstructured.SetNestedField(u.Object, true, "spec", "both")
		})
		a.pass()
		for v, status := range map[int]release.Status{2: release.StatusDeployed, 3: release.StatusPendingUpgrade} {
			r, err := st.Get(name, v)
			if err != nil {
				a.t.Fatal(err)
			}
			r.Info.Status, r.Info.LastDeployed = status, helmtime.Time{Time: time.Now().Add(-time.Hour)}
			if err := st.Update(r); err != nil {
				a.t.Fatal(err)
			}
		}
	case afterUnknown:
		// What an upgrade by hand with Helm itself leaves when it fails.
		r, err := st.Get(name, 1)
		if err != nil {
			a.t.Fatal(err)
		}
		r.Version, r.Labels, r.Info.Status = 2, nil, release.StatusFailed
		if err := st.Create(r); err != nil {
			a.t.Fatal(err)
		}
	}
	a.drop(way == thenOther)
	a.pass()
	if way == afterReinstall {
		revisions, err := st.History(name)
		if err != nil {
			a.t.Fatal(err)
		}
		for _, r := range revisions {
			if _, err := st.Delete(name, r.Version); err != nil {
				a.t.Fatal(err)
			}
		}
		// The chart's own hook Job does not allow a second one, so an install over it fails for another reason.
		background := metav1.DeletePropagationBackground
		if err := a.e.kube.BatchV1().Jobs(a.ns).Delete(a.e.ctx, "hook-1", metav1.DeleteOptions{PropagationPolicy: &background}); err != nil {
			a.t.Fatal(err)
		}
		for end := time.Now().Add(10 * time.Second); a.jobUID("hook-1") != ""; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				a.t.Fatal("the hook Job does not go")
			}
		}
		if obs, err := a.h.Observe(a.e.ctx, a.get()); err != nil || obs.ResourceExists {
			a.t.Fatalf("premise: the release is lost: %+v, %v", obs, err)
		}
		if err := a.h.Create(a.e.ctx, a.get()); err != nil {
			a.t.Fatal(err)
		}
	}
	if named, status := a.release(); named || status != release.StatusDeployed {
		a.t.Fatalf("premise: the release (%s) is %s and names extra: %v", a.history(), status, named)
	}
	cm, err := a.e.kube.CoreV1().ConfigMaps(a.extraNS).Get(a.e.ctx, "extra", metav1.GetOptions{})
	if err != nil || cm.Annotations[helmReleaseNameAnnotation] != name {
		a.t.Fatalf("premise: extra is still there and of this release: %v, %v", cm, err)
	}
}

// drop asks for a render without "extra": with other values, or with another chart version.
func (a *arm1047) drop(otherVersion bool) {
	a.t.Helper()
	a.dropped.Store(true)
	if otherVersion {
		a.getter(func(g *getter636) {
			g.version, g.definitionVersion = "0.2.0", "0.2.0"
			g.url = serveChart636(a.t, "0.2.0", map[string]string{"extra.yaml": ""})
		})
		return
	}
	a.edit(a.fixSpec)
}

// release says whether the latest revision names "extra", and its status.
func (a *arm1047) release() (named bool, status release.Status) {
	a.t.Helper()
	rel, err := a.storage().Last(a.relName())
	if err != nil {
		a.t.Fatal(err)
	}
	return strings.Contains(rel.Manifest, "name: extra"), rel.Info.Status
}

// passes runs a few passes after the one that upgraded: the first of them already meets every condition of the prune.
func (a *arm1047) passes() {
	a.t.Helper()
	for range 3 {
		a.pass()
	}
}

// Helm calls an upgrade a success although it could not delete an object that the upgrade drops. The object stays in
// the release through every later upgrade, so the clean-up waits, and it is deleted once that is possible.
func TestEnvtest_1047_AnUpgradeKeepsWhatItFailedToDelete(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac-prune")
	e := start636(t)
	e.refuseDeletion(t)
	a := e.arm1047(t, "carried", rbac.PruneOn, "carried")
	a.firstInstall(false)
	a.pass()
	stays := func(after string, revision int) {
		t.Helper()
		a.pass()
		a.passes()
		if named, status := a.release(); !named || status != release.StatusDeployed || !strings.HasSuffix(a.history(), fmt.Sprintf("%d:deployed", revision)) {
			t.Fatalf("after %s: history %s, the release names extra: %v", after, a.history(), named)
		}
		a.mayDelete(a.ns, "extra", true)
	}
	a.drop(false)
	stays("other values", 2)
	a.edit(func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, "v2", "spec", "k") })
	stays("other values again", 3)
	a.drop(true)
	stays("another version", 4)

	a.extra(`{"metadata":{"labels":{"free":"yes"}}}`)
	a.pass()
	a.passes()
	if named, _ := a.release(); named || a.cm("extra") {
		t.Errorf("the release names extra: %v, extra is there: %v", named, a.cm("extra"))
	}
	a.mayDelete(a.ns, "extra", false)
	a.mayDelete(a.ns, "app", true)
}

// The release has forgotten an object that is still there. The right to delete it stays until it is gone or
// somebody else's (#1047).
func TestEnvtest_1047_TheRightToDeleteAnObjectTheReleaseForgot(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac-prune")
	e := start636(t)
	e.refuseDeletion(t)

	for ns, way := range map[string]string{"f-rollback": afterRollback, "f-version": thenOther, "f-unknown": afterUnknown, "f-lost": afterReinstall} {
		t.Run(way, func(t *testing.T) {
			a := e.arm1047(t, ns, rbac.PruneOn, ns)
			a.forgotten(way)
			a.passes()
			a.mayDelete(a.ns, "extra", true)
			a.mayDelete(a.ns, "app", true)

			a.extra(`{"metadata":{"labels":{"free":"yes"}}}`)
			if err := e.kube.CoreV1().ConfigMaps(a.ns).Delete(e.ctx, "extra", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			a.passes()
			a.mayDelete(a.ns, "extra", false)
			a.mayDelete(a.ns, "app", true)
		})
	}
	for name, change := range map[string]string{
		"another-release":  `{"metadata":{"annotations":{"meta.helm.sh/release-name":"another"}}}`,
		"no-release":       `{"metadata":{"annotations":{"meta.helm.sh/release-name":null,"meta.helm.sh/release-namespace":null}}}`,
		"kept-on-purpose":  `{"metadata":{"annotations":{"helm.sh/resource-policy":"keep"}}}`,
		"same-name-abroad": `{"metadata":{"annotations":{"meta.helm.sh/release-namespace":"elsewhere"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			a := e.arm1047(t, name, rbac.PruneOn, name)
			a.forgotten(afterRollback)
			a.passes()
			a.mayDelete(a.ns, "extra", true)
			a.extra(change)
			a.passes()
			a.mayDelete(a.ns, "extra", false)
		})
	}
	t.Run("in a namespace of its own", func(t *testing.T) {
		a := e.arm1047(t, "own", rbac.PruneOn, "own-2")
		a.forgotten(afterRollback)
		a.passes()
		a.mayDelete("own-2", "extra", true)
		a.extra(`{"metadata":{"labels":{"free":"yes"}}}`)
		if err := e.kube.CoreV1().ConfigMaps("own-2").Delete(e.ctx, "extra", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		a.passes()
		roles, err := e.kube.RbacV1().Roles("own-2").List(e.ctx, metav1.ListOptions{})
		bindings, berr := e.kube.RbacV1().RoleBindings("own-2").List(e.ctx, metav1.ListOptions{})
		if err != nil || berr != nil || len(roles.Items)+len(bindings.Items) != 0 {
			t.Errorf("the role and its binding go with the object: %v, %v, %v, %v", roles, err, bindings, berr)
		}
	})
	t.Run("report changes nothing", func(t *testing.T) {
		a := e.arm1047(t, "report", rbac.PruneReport, "report-2")
		a.forgotten(afterRollback)
		state := func() string {
			out := ""
			for _, ns := range []string{"report", "report-2"} {
				roles, err := e.kube.RbacV1().Roles(ns).List(e.ctx, metav1.ListOptions{})
				bindings, berr := e.kube.RbacV1().RoleBindings(ns).List(e.ctx, metav1.ListOptions{})
				if err != nil || berr != nil || len(roles.Items) != 1 || len(bindings.Items) != 1 {
					t.Fatalf("%s: %v, %v, %v, %v", ns, roles, err, bindings, berr)
				}
				out += roles.Items[0].ResourceVersion + " " + bindings.Items[0].ResourceVersion + " "
			}
			return out
		}
		before := state()
		a.passes()
		if after := state(); after != before {
			t.Errorf("the roles and bindings were written: %s, before %s", after, before)
		}
	})
}

// What remainingObjects says about each kind of answer, as an identity with only some rights.
func TestEnvtest_1047_RemainingObjects(t *testing.T) {
	e := start636(t)
	marks := map[string]string{helmReleaseNameAnnotation: "rel", helmReleaseNamespaceAnnotation: "home"}
	for _, ns := range []string{"r1", "r2"} {
		if _, err := e.kube.CoreV1().Namespaces().Create(e.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Annotations: marks}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		for name, ann := range map[string]map[string]string{"ours": marks, "plain": nil} {
			if _, err := e.kube.CoreV1().ConfigMaps(ns).Create(e.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: ann}}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := e.dyn.Resource(gvr636).Namespace("r1").Create(e.ctx, &unstructured.Unstructured{Object: map[string]any{"apiVersion": gvr636.GroupVersion().String(), "kind": "Firework",
		"metadata": map[string]any{"name": "fw", "namespace": "r1", "annotations": map[string]any{helmReleaseNameAnnotation: "rel", helmReleaseNamespaceAnnotation: "home"}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	admin := remainingObjects(e.cfg, "rel", "home")
	check := func(name string, look rbac.Remaining, group, resource, namespace string, names []string, want string) {
		t.Helper()
		got, err := look(e.ctx, group, resource, namespace, names)
		said := fmt.Sprint(got)
		if err != nil {
			said = "error"
		}
		if said != want {
			t.Errorf("%s: %s (%v), want %s", name, said, err, want)
		}
	}
	check("named", admin, "", "configmaps", "r1", []string{"ours", "plain", "none"}, "[{r1 ours}]")
	check("all of a namespace", admin, "", "configmaps", "r1", nil, "[{r1 ours}]")
	check("a name in every namespace", admin, "", "configmaps", "", []string{"ours"}, "[{r1 ours} {r2 ours}]")
	check("everything", admin, "", "configmaps", "", nil, "[{r1 ours} {r2 ours}]")
	check("cluster-scoped", admin, "", "namespaces", "", []string{"r1", "none"}, "[{ r1}]")
	check("a cluster-scoped kind in a Role", admin, "", "namespaces", "r1", []string{"r1"}, "[]")
	check("a namespace that is gone", admin, "", "configmaps", "none", []string{"ours"}, "[]")
	check("another release", remainingObjects(e.cfg, "rel2", "home"), "", "configmaps", "r1", nil, "[]")
	check("no release", remainingObjects(e.cfg, "", "home"), "", "configmaps", "r1", nil, "error")
	check("a custom resource", admin, gvr636.Group, gvr636.Resource, "r1", []string{"fw"}, "[{r1 fw}]")

	as := rest.CopyConfig(e.cfg)
	as.Impersonate = rest.ImpersonationConfig{UserName: "somebody", Groups: []string{"system:authenticated"}}
	check("no right to read", remainingObjects(as, "rel", "home"), "", "configmaps", "r1", []string{"ours"}, "error")
	check("no right to list", remainingObjects(as, "rel", "home"), "", "configmaps", "", []string{"ours"}, "error")
	if _, err := e.kube.RbacV1().Roles("r1").Create(e.ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "one"}, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"ours"}, Verbs: []string{"get"}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.kube.RbacV1().RoleBindings("r1").Create(e.ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "one"},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "one"}, Subjects: []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: "somebody"}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var err error
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if _, err = remainingObjects(as, "rel", "home")(e.ctx, "", "configmaps", "r1", []string{"ours"}); !apierrors.IsForbidden(err) {
			break
		}
	}
	check("the derived right to one object is enough", remainingObjects(as, "rel", "home"), "", "configmaps", "r1", []string{"ours"}, "[{r1 ours}]")

	// The kind goes, and its objects with it.
	if err := apiextclient.NewForConfigOrDie(e.cfg).ApiextensionsV1().CustomResourceDefinitions().Delete(e.ctx, gvr636.Resource+"."+gvr636.Group, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	// First the objects go, then the path, then discovery follows, so one good answer may be followed by an error.
	good := 0
	for end := time.Now().Add(30 * time.Second); good < 10 && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if got, err := admin(e.ctx, gvr636.Group, gvr636.Resource, "r1", []string{"fw"}); err == nil && len(got) == 0 {
			good++
		} else {
			good = 0
		}
	}
	check("a kind that is gone", admin, gvr636.Group, gvr636.Resource, "r1", []string{"fw"}, "[]")
}
