package compositiondefinitions

// core-provider#885 (b): ApiRefRBACComplete reports the Roles that EXIST, and the Roles reconciler alone
// removes a retired version's Roles, after the current version's are confirmed.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/apis"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func scheme885b(t *testing.T) *runtime.Scheme {
	t.Helper()
	sc := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(sc)
	_ = apiextensionsv1.AddToScheme(sc)
	if err := apis.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	return sc
}

// roleObjs is the Role and RoleBinding of version name in ns, stamped with digest (none when empty).
func roleObjs(name, ns, digest string) (*rbacv1.Role, *rbacv1.RoleBinding) {
	meta := func() metav1.ObjectMeta {
		m := metav1.ObjectMeta{Namespace: ns, Name: name, Labels: map[string]string{
			deploy.ApiRefRBACLabel: name, deploy.ApiRefRBACDefinitionLabel: "d", deploy.ApiRefRBACDefinitionNamespaceLabel: "default"}}
		if digest != "" {
			m.Annotations = map[string]string{deploy.ApiRefRBACDigestAnnotation: digest}
		}
		return m
	}
	return &rbacv1.Role{ObjectMeta: meta()}, &rbacv1.RoleBinding{ObjectMeta: meta()}
}

// pass runs the definition's own pass against kube the way Observe does and returns the condition it
// recorded and the kicks it sent.
func pass(t *testing.T, kube client.Client, p *apiRefPlanner) (rtvCondition, *[]types.NamespacedName, *compositiondefinitionsv1alpha1.CompositionDefinition) {
	t.Helper()
	var kicks []types.NamespacedName
	p.kick = func(k types.NamespacedName) { kicks = append(kicks, k) }
	cd := planDefinition()
	e := &external{planner: p, kube: kube}
	opts := deploy.DeployOptions{}
	if err := e.planApiRef(context.Background(), cd, planGVR, &opts); err != nil {
		t.Fatal(err)
	}
	e.recordApiRef(cd, nil)
	c := cd.GetCondition(conditionTypeApiRefRBACComplete)
	return rtvCondition{reason: string(c.Reason), status: string(c.Status), message: c.Message}, &kicks, cd
}

type rtvCondition struct{ reason, status, message string }

func planDigest885b(t *testing.T, p *apiRefPlanner) string {
	t.Helper()
	plan, err := p.plan(context.Background(), planDefinition(), planGVR)
	if err != nil {
		t.Fatal(err)
	}
	return plan.digest
}

// (a) A planned namespace with no Role reads RolesPending, never True: the planted control.
func TestRolesPending_NoRoleForAPlannedNamespace(t *testing.T) {
	p := partialPlanner(t, newPartialSnowplow(t), "a/c1", "b/c2")
	kube := clientfake.NewClientBuilder().WithScheme(scheme885b(t)).Build()
	got, kicks, _ := pass(t, kube, p)
	if got.reason != "RolesPending" || got.status != "Unknown" {
		t.Fatalf("no Role exists: condition = %+v, want Unknown/RolesPending", got)
	}
	if !strings.Contains(got.message, "2 of 2") || !strings.Contains(got.message, "a, b") {
		t.Errorf("the message must count and name the namespaces: %q", got.message)
	}
	if len(*kicks) == 0 {
		t.Errorf("Observe must kick the Roles reconciler while the Roles are pending")
	}
}

// (b) A Role with a stale digest, or one without its RoleBinding, reads RolesPending.
func TestRolesPending_StaleDigestOrMissingBinding(t *testing.T) {
	p := partialPlanner(t, newPartialSnowplow(t), "a/c1", "b/c2")
	name := deploy.ApiRefRBACName(planGVR)
	digest := planDigest885b(t, p)
	sc := scheme885b(t)

	// a: current; b: a Role and a RoleBinding stamped with another plan's digest.
	ra, ba := roleObjs(name, "a", digest)
	rb, bb := roleObjs(name, "b", "an-older-plan")
	kube := clientfake.NewClientBuilder().WithScheme(sc).WithObjects(ra, ba, rb, bb).Build()
	got, _, _ := pass(t, kube, p)
	if got.reason != "RolesPending" || !strings.Contains(got.message, "1 of 2") || !strings.Contains(got.message, ": b;") {
		t.Fatalf("a stale digest in b: condition = %+v, want RolesPending naming b only", got)
	}

	// Written before the annotation existed: no digest at all.
	rb2, bb2 := roleObjs(name, "b", "")
	kube = clientfake.NewClientBuilder().WithScheme(sc).WithObjects(ra, ba, rb2, bb2).Build()
	if got, _, _ := pass(t, kube, p); got.reason != "RolesPending" {
		t.Errorf("a Role from before the annotation: condition = %+v, want RolesPending", got)
	}

	// A Role without its RoleBinding grants nothing.
	rb3, _ := roleObjs(name, "b", digest)
	kube = clientfake.NewClientBuilder().WithScheme(sc).WithObjects(ra, ba, rb3).Build()
	if got, _, _ := pass(t, kube, p); got.reason != "RolesPending" {
		t.Errorf("a Role without a RoleBinding: condition = %+v, want RolesPending", got)
	}

	// Another version's Roles, current digest, do not count for this one.
	other := deploy.ApiRefRBACName(schema.GroupVersionResource{Group: planGVR.Group, Version: "v0-9-0", Resource: planGVR.Resource})
	ro, bo := roleObjs(other, "b", digest)
	kube = clientfake.NewClientBuilder().WithScheme(sc).WithObjects(ra, ba, ro, bo).Build()
	if got, _, _ := pass(t, kube, p); got.reason != "RolesPending" {
		t.Errorf("another version's Roles in b: condition = %+v, want RolesPending", got)
	}
}

// (c) Everything present with the current digest reads today's True reason, and sends no kick.
func TestRolesPending_AllPresentReadsTheTrueReason(t *testing.T) {
	p := partialPlanner(t, newPartialSnowplow(t), "a/c1", "b/c2")
	name := deploy.ApiRefRBACName(planGVR)
	digest := planDigest885b(t, p)
	ra, ba := roleObjs(name, "a", digest)
	rb, bb := roleObjs(name, "b", digest)
	kube := clientfake.NewClientBuilder().WithScheme(scheme885b(t)).WithObjects(ra, ba, rb, bb).Build()
	p.markApplied(types.NamespacedName{Namespace: "default", Name: "d"}, name, digest)
	got, kicks, _ := pass(t, kube, p)
	if got.reason != "ReadSetResolved" || got.status != "True" {
		t.Fatalf("all Roles present: condition = %+v, want True/%s", got, "ReadSetResolved")
	}
	if len(*kicks) != 0 {
		t.Errorf("nothing is owed: no kick expected, got %v", *kicks)
	}
}

// (d) A failed read is RolesNotDetermined (Unknown), never "absent".
func TestRolesPending_AFailedListIsNotDetermined(t *testing.T) {
	p := partialPlanner(t, newPartialSnowplow(t), "a/c1")
	name := deploy.ApiRefRBACName(planGVR)
	digest := planDigest885b(t, p)
	ra, ba := roleObjs(name, "a", digest)
	kube := clientfake.NewClientBuilder().WithScheme(scheme885b(t)).WithObjects(ra, ba).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*rbacv1.RoleList); ok {
				return errors.New("the cache is not synced")
			}
			return c.List(ctx, list, opts...)
		}}).Build()
	got, _, _ := pass(t, kube, p)
	if got.reason != "RolesNotDetermined" || got.status != "Unknown" {
		t.Fatalf("a failed LIST: condition = %+v, want Unknown/RolesNotDetermined", got)
	}
}

// The True reasons are the ones held back; a failure keeps its own reason.
func TestRolesPending_AFailureKeepsItsOwnReason(t *testing.T) {
	cd := planDefinition()
	e := &external{roles: &rolesState{planned: 1, lacking: []string{"a"}}}
	e.recordApiRef(cd, errors.New("not an apiRef failure"))
	if c := cd.GetCondition(conditionTypeApiRefRBACComplete); c.Reason == "RolesPending" {
		t.Errorf("an error from elsewhere must leave the condition alone, got %+v", c)
	}
}

func TestRolesPendingMessageNamesTheFirstFive(t *testing.T) {
	var lacking []string
	for i := 0; i < 8; i++ {
		lacking = append(lacking, fmt.Sprintf("ns-%d", i))
	}
	msg := rolesPendingMessage(&rolesState{planned: 9, lacking: lacking})
	for _, want := range []string{"8 of 9", "ns-0, ns-1, ns-2, ns-3, ns-4 +3 more"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "ns-5") {
		t.Errorf("only the first five are named: %q", msg)
	}
}

// ---- the prune, by the Roles reconciler ----

type pruneFixture struct {
	r       *apiRefRolesReconciler
	dyn     *dynfake.FakeDynamicClient
	plan    *apiRefPlan
	key     types.NamespacedName
	gvr     schema.GroupVersionResource
	name    string
	oldName string
	oldGVR  schema.GroupVersionResource
	digest  string
}

// newPruneFixture: a definition at planGVR, whose old version v0-9-0 left Roles in a and b. crdVersions
// are the versions the CRD still carries.
func newPruneFixture(t *testing.T, crdVersions ...string) *pruneFixture {
	t.Helper()
	p := partialPlanner(t, newPartialSnowplow(t), "a/c1", "b/c2")
	sc := scheme885b(t)
	f := &pruneFixture{gvr: planGVR, name: deploy.ApiRefRBACName(planGVR), key: types.NamespacedName{Namespace: "default", Name: "d"}}
	f.oldGVR = schema.GroupVersionResource{Group: planGVR.Group, Version: "v0-9-0", Resource: planGVR.Resource}
	f.oldName = deploy.ApiRefRBACName(f.oldGVR)
	f.digest = planDigest885b(t, p)
	plan, err := p.plan(context.Background(), planDefinition(), planGVR)
	if err != nil {
		t.Fatal(err)
	}
	f.plan = plan

	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "fireworksapps.composition.krateo.io"}}
	for _, v := range crdVersions {
		crd.Spec.Versions = append(crd.Spec.Versions, apiextensionsv1.CustomResourceDefinitionVersion{Name: v, Served: true})
	}
	cd := planDefinition()
	cd.Status.ApiVersion, cd.Status.Kind, cd.Status.Resource = planGVK.GroupVersion().String(), planGVK.Kind, planGVR.Resource
	kube := clientfake.NewClientBuilder().WithScheme(sc).WithObjects(crd, cd).Build()

	f.dyn = dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		roleGVR: "RoleList", roleBindingGVR: "RoleBindingList"})
	f.r = &apiRefRolesReconciler{kube: kube, dyn: f.dyn, planner: p, log: logging.NewNopLogger()}
	for _, ns := range []string{"a", "b"} {
		role, binding := roleObjs(f.oldName, ns, "old-plan")
		f.put(t, role, binding)
	}
	return f
}

func (f *pruneFixture) put(t *testing.T, role *rbacv1.Role, binding *rbacv1.RoleBinding) {
	t.Helper()
	for _, o := range []struct {
		gvr schema.GroupVersionResource
		obj any
	}{{roleGVR, role}, {roleBindingGVR, binding}} {
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o.obj)
		if err != nil {
			t.Fatal(err)
		}
		un := &unstructured.Unstructured{Object: u}
		un.SetAPIVersion("rbac.authorization.k8s.io/v1")
		if o.gvr == roleGVR {
			un.SetKind("Role")
		} else {
			un.SetKind("RoleBinding")
		}
		if _, err := f.dyn.Resource(o.gvr).Namespace(un.GetNamespace()).Create(context.Background(), un, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

// has says whether Role and RoleBinding named name exist in ns.
func (f *pruneFixture) has(t *testing.T, name, ns string) bool {
	t.Helper()
	found := 0
	for _, gvr := range []schema.GroupVersionResource{roleGVR, roleBindingGVR} {
		_, err := f.dyn.Resource(gvr).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
		switch {
		case err == nil:
			found++
		case !apierrors.IsNotFound(err):
			t.Fatal(err)
		}
	}
	return found == 2
}

func (f *pruneFixture) applyCurrent(t *testing.T) {
	t.Helper()
	for _, ns := range []string{"a", "b"} {
		role, binding := roleObjs(f.name, ns, f.digest)
		f.put(t, role, binding)
	}
}

func (f *pruneFixture) prune(t *testing.T) error {
	t.Helper()
	return f.r.pruneRetiredVersionRoles(context.Background(), f.gvr, f.key, f.name, f.plan)
}

// (e) vN's Roles persist until vN+1's are confirmed, then they are pruned.
func TestPrune_RetiredVersionsRolesWaitForTheCurrentOnes(t *testing.T) {
	f := newPruneFixture(t, "v1-0-0") // the CRD no longer carries v0-9-0
	if err := f.prune(t); err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"a", "b"} {
		if !f.has(t, f.oldName, ns) {
			t.Fatalf("the old version's Roles in %s were removed before the current version's exist: a window with neither", ns)
		}
	}
	// Only a's current Roles exist: still not every planned namespace.
	role, binding := roleObjs(f.name, "a", f.digest)
	f.put(t, role, binding)
	if err := f.prune(t); err != nil || !f.has(t, f.oldName, "b") {
		t.Fatalf("one namespace unconfirmed: the old Roles must stay (err=%v)", err)
	}
	// Present, but for another plan's digest: not confirmed.
	role, binding = roleObjs(f.name, "b", "an-older-plan")
	f.put(t, role, binding)
	if err := f.prune(t); err != nil || !f.has(t, f.oldName, "a") {
		t.Fatalf("a stale digest is not a confirmation: the old Roles must stay (err=%v)", err)
	}
	if err := f.dyn.Resource(roleGVR).Namespace("b").Delete(context.Background(), f.name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := f.dyn.Resource(roleBindingGVR).Namespace("b").Delete(context.Background(), f.name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	role, binding = roleObjs(f.name, "b", f.digest)
	f.put(t, role, binding)

	if err := f.prune(t); err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"a", "b"} {
		if f.has(t, f.oldName, ns) {
			t.Errorf("the old version's Roles in %s must be pruned once the current version's are confirmed", ns)
		}
		if !f.has(t, f.name, ns) {
			t.Errorf("the current version's Roles in %s must survive the prune", ns)
		}
	}
}

// (f) A held version, still in the CRD, keeps its Roles; so does one another definition is at.
func TestPrune_AHeldVersionKeepsItsRoles(t *testing.T) {
	f := newPruneFixture(t, "v1-0-0", "v0-9-0")
	f.applyCurrent(t)
	if err := f.prune(t); err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"a", "b"} {
		if !f.has(t, f.oldName, ns) {
			t.Errorf("v0-9-0 is still in the CRD (held): its Roles in %s must stay", ns)
		}
	}

	// Gone from the CRD, but another definition is at it.
	g := newPruneFixture(t, "v1-0-0")
	g.applyCurrent(t)
	sibling := planDefinition()
	sibling.Name = "other"
	sibling.Status.ApiVersion, sibling.Status.Kind, sibling.Status.Resource = g.oldGVR.GroupVersion().String(), planGVK.Kind, planGVR.Resource
	if err := g.r.kube.Create(context.Background(), sibling); err != nil {
		t.Fatal(err)
	}
	if err := g.prune(t); err != nil || !g.has(t, g.oldName, "a") {
		t.Fatalf("a version another definition is at keeps its Roles (err=%v)", err)
	}
}

// Cannot determine keeps: an additive plan, no CRD, a failed CRD read, a failed LIST.
func TestPrune_CannotDetermineDeletesNothing(t *testing.T) {
	f := newPruneFixture(t, "v1-0-0")
	f.applyCurrent(t)
	f.plan.Unresolved = append(f.plan.Unresolved, compositiondefinitionsv1alpha1.ApiRefUnresolvedComposition{Namespace: "a", Name: "c1", Reason: "x"})
	if err := f.prune(t); err != nil || !f.has(t, f.oldName, "a") {
		t.Fatalf("an additive plan only adds (err=%v)", err)
	}
	f.plan.Unresolved = nil

	// No CRD at all.
	g := newPruneFixture(t, "v1-0-0")
	g.applyCurrent(t)
	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "fireworksapps.composition.krateo.io"}}
	if err := g.r.kube.Delete(context.Background(), crd); err != nil {
		t.Fatal(err)
	}
	if err := g.prune(t); err != nil || !g.has(t, g.oldName, "a") {
		t.Fatalf("no CRD: nothing says which versions are gone (err=%v)", err)
	}

	// A failed LIST of the Roles confirms nothing and deletes nothing.
	h := newPruneFixture(t, "v1-0-0")
	h.applyCurrent(t)
	h.dyn.PrependReactor("list", "roles", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver down")
	})
	if err := h.prune(t); err == nil {
		t.Fatal("a failed LIST must be an error")
	}
	if !h.has(t, h.oldName, "a") || !h.has(t, h.oldName, "b") {
		t.Fatal("a failed LIST deleted Roles")
	}
}

// A stale applied record ("already applied for this version", left by a Roles reconciler pass that raced
// a version bump) must not suppress the kick: the cluster lacks the current version's Roles, so Observe
// reads RolesPending and kicks.
func TestObserveKicksFromTheClusterWhateverTheAppliedRecordSays(t *testing.T) {
	p := partialPlanner(t, newPartialSnowplow(t), "a/c1", "b/c2")
	digest := planDigest885b(t, p)
	cd := planDefinition()
	p.markApplied(client.ObjectKeyFromObject(cd), deploy.ApiRefRBACName(planGVR), digest)
	kube := clientfake.NewClientBuilder().WithScheme(scheme885b(t)).Build()
	c, kicks, _ := pass(t, kube, p)
	if c.reason != "RolesPending" {
		t.Fatalf("condition = %+v, want RolesPending", c)
	}
	if len(*kicks) == 0 {
		t.Fatal("the applied record said \"same\" and the cluster has no Roles: Observe did not kick the Roles reconciler")
	}
}
