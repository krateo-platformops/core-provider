//go:build envtest

package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// shareOf creates a Role and a RoleBinding that belong to the composition name at version, behind a first
// owner of another kind.
func shareOf(t *testing.T, cl client.Client, kind, version, name string, uid types.UID) (*rbacv1.Role, *rbacv1.RoleBinding) {
	t.Helper()
	meta := func(n string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: n, Namespace: "default", Labels: map[string]string{"a": "b"}, OwnerReferences: []metav1.OwnerReference{
			{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "11111111-1111-1111-1111-111111111111"},
			{APIVersion: compositionGroup + "/" + version, Kind: kind, Name: name, UID: uid},
		}}
	}
	n := "share-" + strings.ToLower(string(uid))[:8]
	role := &rbacv1.Role{ObjectMeta: meta(n), Rules: []rbacv1.PolicyRule{{APIGroups: []string{compositionGroup}, Resources: []string{"*"}, ResourceNames: []string{name}, Verbs: []string{"get"}}}}
	rb := &rbacv1.RoleBinding{ObjectMeta: meta(n), Subjects: []rbacv1.Subject{{Kind: "User", APIGroup: "rbac.authorization.k8s.io", Name: "someone"}}, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: n}}
	for _, o := range []client.Object{role, rb} {
		if err := cl.Create(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	return role, rb
}

// onlyMoved fails unless o differs from what it was only by the version of its second owner.
func onlyMoved(t *testing.T, cl client.Client, was client.Object, version string) {
	t.Helper()
	now := was.DeepCopyObject().(client.Object)
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(was), now); err != nil {
		t.Fatal(err)
	}
	want := was.DeepCopyObject().(client.Object)
	refs := want.GetOwnerReferences()
	refs[1].APIVersion = compositionGroup + "/" + version
	want.SetOwnerReferences(refs)
	for _, o := range []client.Object{now, want} {
		o.SetManagedFields(nil)
		o.SetResourceVersion("")
	}
	if !reflect.DeepEqual(now, want) {
		t.Errorf("%T:\n got %+v\nwant %+v", was, now, want)
	}
}

func uidOfInstance(t *testing.T, dyn dynamic.Interface, gvr schema.GroupVersionResource, name string) types.UID {
	t.Helper()
	u, err := dyn.Resource(gvr).Namespace("default").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return u.GetUID()
}

func graceOver(version string) []compositiondefinitionsv1alpha1.PendingPrune {
	return []compositiondefinitionsv1alpha1.PendingPrune{{Version: version, EligibleSince: metav1.NewTime(time.Now().Add(-servedVersionPruneGrace - time.Second))}}
}

// core-provider#1052: what belongs to a composition by an ownerReference names the version the composition
// had then. Before that version goes, the reference moves; one that cannot move keeps the version.
func TestEnvtest_OwnerReferencesMoveBeforeTheirVersionGoes(t *testing.T) {
	cl, dyn := startAddEnv(t)
	ctx := context.Background()
	curGVK, gvrV1, gvrV2, crdName := buildTwoVersionCRD(t, ctx, cl, dyn)
	createInstance(t, ctx, dyn, curGVK, gvrV2, "app", "v2-0-0")
	e := newExternal(cl, dyn)
	cr := definitionOn("v2-0-0", curGVK.Kind)
	role, rb := shareOf(t, cl, curGVK.Kind, "v1-0-0", "app", uidOfInstance(t, dyn, gvrV2, "app"))

	// Another composition had this name. Its share must not become this composition's, and holds the version.
	gone, goneRB := shareOf(t, cl, curGVK.Kind, "v1-0-0", "app", "22222222-2222-2222-2222-222222222222")
	cr.Status.ServedVersionsPendingPrune = graceOver("v1-0-0")
	if pruned, err := e.pruneStaleServedVersions(ctx, cr, curGVK, gvrV2); err != nil || len(pruned) != 0 {
		t.Fatalf("pruned %v (%v), want nothing while a reference is left that cannot move", pruned, err)
	}
	if h := cr.Status.ServedVersionsHeld; len(h) != 1 || h[0].Version != "v1-0-0" || !strings.HasPrefix(h[0].Reason, "owner-references=2:") || !strings.Contains(h[0].Reason, "default/"+gone.Name) {
		t.Errorf("held = %+v, want v1-0-0 held by the two objects of %s", h, gone.Name)
	}
	for _, o := range []client.Object{role, rb, gone, goneRB} {
		onlyMoved(t, cl, o, "v1-0-0") // untouched
	}

	// The garbage collector removes them.
	for _, o := range []client.Object{gone, goneRB} {
		if err := cl.Delete(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if prunable, kept, err := e.prunableServedVersions(ctx, curGVK, gvrV1, "self", "default"); err != nil || !contains(prunable, "v1-0-0") {
		t.Fatalf("prunable = %v, kept = %v (%v), want v1-0-0 prunable: what is left can move", prunable, kept, err)
	}
	onlyMoved(t, cl, role, "v1-0-0") // the question writes nothing

	cr.Status.ServedVersionsPendingPrune = graceOver("v1-0-0")
	if pruned, err := e.pruneStaleServedVersions(ctx, cr, curGVK, gvrV2); err != nil || fmt.Sprint(pruned) != "[v1-0-0]" {
		t.Fatalf("pruned %v (%v), want v1-0-0", pruned, err)
	}
	onlyMoved(t, cl, role, "v2-0-0")
	onlyMoved(t, cl, rb, "v2-0-0")
	if served, _ := servedOf(t, cl, crdName); fmt.Sprint(served) != "[v2-0-0]" {
		t.Errorf("served = %v, want [v2-0-0]", served)
	}
}

// The other write that removes a version: the one that adds the next.
func TestEnvtest_OwnerReferencesMoveBeforeAnAddDropsTheirVersion(t *testing.T) {
	cl, dyn := startAddEnv(t)
	ctx := context.Background()
	curGVK, _, gvrV2, crdName := buildTwoVersionCRD(t, ctx, cl, dyn)
	createInstance(t, ctx, dyn, curGVK, gvrV2, "app", "v2-0-0")
	e := newExternal(cl, dyn)
	cr := definitionOn("v2-0-0", curGVK.Kind)
	cr.Status.ServedVersionsPendingPrune = graceOver("v1-0-0")
	role, rb := shareOf(t, cl, curGVK.Kind, "v1-0-0", "app", uidOfInstance(t, dyn, gvrV2, "app"))

	gvkV3 := schema.GroupVersionKind{Group: compositionGroup, Version: "v3-0-0", Kind: curGVK.Kind}
	crdV3, err := crdutils.GenerateCRD(specSchema("baz"), gvkV3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.applyCompositionCRD(ctx, cr, gvkV3, crdV3); err != nil {
		t.Fatal(err)
	}
	if served, _ := servedOf(t, cl, crdName); fmt.Sprint(served) != "[v2-0-0 v3-0-0]" {
		t.Errorf("served = %v, want [v2-0-0 v3-0-0]", served)
	}
	onlyMoved(t, cl, role, "v2-0-0")
	onlyMoved(t, cl, rb, "v2-0-0")
}

// Kubernetes watches a kind through the first of its versions, and that is the one a reference has to name:
// not the newest, and not one that leaves as well.
func TestEnvtest_OwnerReferencesNameTheVersionKubernetesWatches(t *testing.T) {
	cl, dyn := startAddEnv(t)
	ctx := context.Background()
	curGVK, _, gvrV2, _ := buildTwoVersionCRD(t, ctx, cl, dyn)
	createInstance(t, ctx, dyn, curGVK, gvrV2, "app", "v2-0-0")
	role, rb := shareOf(t, cl, curGVK.Kind, "v1-0-0", "app", uidOfInstance(t, dyn, gvrV2, "app"))
	live := &apiextensionsv1.CustomResourceDefinition{}
	for _, v := range []string{"v3-0-0", "v1-0-0", "v2-0-0", "v1-5-0", "v4-0-0"} {
		live.Spec.Versions = append(live.Spec.Versions, apiextensionsv1.CustomResourceDefinitionVersion{Name: v, Served: true})
	}
	live.Spec.Versions = append(live.Spec.Versions, apiextensionsv1.CustomResourceDefinitionVersion{Name: "v0-0-1"})
	if err := newExternal(cl, dyn).moveOwnerReferences(ctx, curGVK, gvrV2, live, map[string]bool{"v1-0-0": true, "v1-5-0": true}); err != nil {
		t.Fatal(err)
	}
	onlyMoved(t, cl, role, "v2-0-0")
	onlyMoved(t, cl, rb, "v2-0-0")
}

// failing answers the lists, or the patches, of one resource with an error.
type failing struct {
	dynamic.Interface
	resource, verb string
}

var errRefused = errors.New("refused by the test")

func (f failing) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	r := f.Interface.Resource(gvr)
	if gvr.Resource != f.resource {
		return r
	}
	return failingNamespaceable{r, f.verb}
}

type failingNamespaceable struct {
	dynamic.NamespaceableResourceInterface
	verb string
}

func (f failingNamespaceable) List(ctx context.Context, o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	if f.verb == "list" {
		return nil, errRefused
	}
	return f.NamespaceableResourceInterface.List(ctx, o)
}

func (f failingNamespaceable) Namespace(ns string) dynamic.ResourceInterface {
	return failingNamespaced{f.NamespaceableResourceInterface.Namespace(ns), f.verb}
}

type failingNamespaced struct {
	dynamic.ResourceInterface
	verb string
}

func (f failingNamespaced) Patch(ctx context.Context, name string, pt types.PatchType, data []byte, o metav1.PatchOptions, sub ...string) (*unstructured.Unstructured, error) {
	if f.verb == "patch" {
		return nil, errRefused
	}
	return f.ResourceInterface.Patch(ctx, name, pt, data, o, sub...)
}

// Not knowing is not "none": the version stays.
func TestEnvtest_OwnerReferencesThatCannotBeReadOrMovedKeepTheVersion(t *testing.T) {
	cl, dyn := startAddEnv(t)
	ctx := context.Background()
	curGVK, _, gvrV2, crdName := buildTwoVersionCRD(t, ctx, cl, dyn)
	createInstance(t, ctx, dyn, curGVK, gvrV2, "app", "v2-0-0")
	shareOf(t, cl, curGVK.Kind, "v1-0-0", "app", uidOfInstance(t, dyn, gvrV2, "app"))
	for _, f := range []failing{{resource: "roles", verb: "list"}, {resource: "rolebindings", verb: "list"}, {resource: "roles", verb: "patch"}} {
		f.Interface = dyn
		cr := definitionOn("v2-0-0", curGVK.Kind)
		cr.Status.ServedVersionsPendingPrune = graceOver("v1-0-0")
		if pruned, err := newExternal(cl, f).pruneStaleServedVersions(ctx, cr, curGVK, gvrV2); !errors.Is(err, errRefused) || len(pruned) != 0 {
			t.Errorf("%s %s refused: pruned %v (%v), want the refusal", f.verb, f.resource, pruned, err)
		}
		if served, _ := servedOf(t, cl, crdName); fmt.Sprint(served) != "[v1-0-0 v2-0-0]" {
			t.Errorf("%s %s refused: served = %v, want both versions", f.verb, f.resource, served)
		}
	}
}

// afterRoleList runs then after each list of Roles, which ends a look for references.
type afterRoleList struct {
	dynamic.Interface
	then func()
}

func (a afterRoleList) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	r := a.Interface.Resource(gvr)
	if gvr.Resource != "roles" {
		return r
	}
	return afterList{r, a.then}
}

type afterList struct {
	dynamic.NamespaceableResourceInterface
	then func()
}

func (a afterList) List(ctx context.Context, o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	l, err := a.NamespaceableResourceInterface.List(ctx, o)
	a.then()
	return l, err
}

// A share created between the look for references and the write that removes the version is moved right after it.
func TestEnvtest_OwnerReferencesCreatedInBetweenMoveToo(t *testing.T) {
	cl, dyn := startAddEnv(t)
	ctx := context.Background()
	curGVK, _, gvrV2, crdName := buildTwoVersionCRD(t, ctx, cl, dyn)
	createInstance(t, ctx, dyn, curGVK, gvrV2, "app", "v2-0-0")
	uid := uidOfInstance(t, dyn, gvrV2, "app")
	gvkV3 := schema.GroupVersionKind{Group: compositionGroup, Version: "v3-0-0", Kind: curGVK.Kind}
	crdV3, err := crdutils.GenerateCRD(specSchema("baz"), gvkV3)
	if err != nil {
		t.Fatal(err)
	}
	removals := []struct {
		name string
		run  func(e *external, cr *compositiondefinitionsv1alpha1.CompositionDefinition) error
		gone string
	}{
		{"the write that adds the next version", func(e *external, cr *compositiondefinitionsv1alpha1.CompositionDefinition) error {
			_, err := e.applyCompositionCRD(ctx, cr, gvkV3, crdV3)
			return err
		}, "v1-0-0"},
		{"the clean-up", func(e *external, cr *compositiondefinitionsv1alpha1.CompositionDefinition) error {
			_, err := e.pruneStaleServedVersions(ctx, cr, curGVK, gvrV2)
			return err
		}, "v3-0-0"},
	}
	for _, r := range removals {
		var role *rbacv1.Role
		var rb *rbacv1.RoleBinding
		// The first look decides what may go, the second is the one before the write.
		looks := 0
		dynHook := afterRoleList{dyn, func() {
			if looks++; looks == 2 {
				role, rb = shareOf(t, cl, curGVK.Kind, r.gone, "app", uid)
			}
		}}
		cr := definitionOn("v2-0-0", curGVK.Kind)
		cr.Status.ServedVersionsPendingPrune = graceOver(r.gone)
		if err := r.run(newExternal(cl, dynHook), cr); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		if role == nil {
			t.Fatalf("%s: control: the share was never created", r.name)
		}
		if served, _ := servedOf(t, cl, crdName); contains(served, r.gone) {
			t.Fatalf("%s: control: served = %v, want it without %s", r.name, served, r.gone)
		}
		onlyMoved(t, cl, role, "v2-0-0")
		onlyMoved(t, cl, rb, "v2-0-0")
		for _, o := range []client.Object{role, rb} {
			if err := cl.Delete(ctx, o); err != nil {
				t.Fatal(err)
			}
		}
	}
}
