//go:build envtest

package compositiondefinitions

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A LOCAL definition annotated krateo.io/deletion-policy: orphan is released on provider-runtime v1.28.0
// with nothing deleted, whichever finalizer name it carries: the new one (managedresource.krateo.io/finalizer),
// the old one (finalizer.managedresource.krateo.io), or both.
//
// What carries it: the runtime's reconciler, on a deleted object whose meta.ManagementDecision(managed)
// may not delete, calls removeFinalizer with no Connect, Observe or Delete (reconciler.go, "If managed
// resource has a deletion timestamp and ... Orphan"), and the default finalizer
// (resource.NewMigratingAPIFinalizer(c, QualifiedFinalizerName, FinalizerName)) removes every accepted
// name in one write. core-provider overrides neither: it passes no WithFinalizer (checked below), so a
// definition carrying the old name, which the migrating finalizer would only swap on a LIVE pass, is
// released by the delete itself.
//
// Remote definitions also carry compositionmirror.krateo.io/hub-teardown; they are out of scope (#803).
//
// The reconcile is driven by hand (pass), as everywhere in this harness: nothing runs between a test's
// write and its next pass, so the old name cannot be swapped to the new one before the delete.
//
// DELETE WITNESS. The controller has no Delete hook, so the witness is its effects, three independent
// ones: the generated CRD, the cdc Deployment and the composition instance keep their UIDs; and no
// version of the definition the apiserver ever served carries Ready reason Deleting, which Delete sets
// as its first act and the runtime writes. Case 4 (no orphan) is the control: the same instruments see
// the deletion, so a zero in cases 1-3 is not an instrument that cannot fire.

type deployed struct {
	crd, dep, inst types.UID
	crdName        string
	gvr            schema.GroupVersionResource
}

// orphanDeployed settles a local definition (annotated when orphan), with a composition instance of its
// generated Kind, and returns the UIDs of what it deployed.
func orphanDeployed(t *testing.T, e *env644, name string, orphan bool) (*cd644, deployed) {
	t.Helper()
	ctx := context.Background()
	e.charts.add(t, name, "1.0.0", `{"type":"object"}`)
	d := e.define(t, name, name, func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		if orphan {
			cd.SetAnnotations(map[string]string{managementpolicy.DeletionAnnotationKey: managementpolicy.DeletionOrphan})
		}
	})
	d.rest(6)

	cd := d.cd()
	if cd.Spec.Deploy != nil && cd.Spec.Deploy.TargetRef != nil {
		t.Fatalf("premise: the definition is remote (%+v)", cd.Spec.Deploy)
	}
	gvk := cd.Status.CurrentGVK()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := e.c.cl.Get(ctx, client.ObjectKey{Name: cd.Status.Resource + "." + gvk.Group}, crd); err != nil {
		t.Fatalf("premise: the generated CRD: %v", err)
	}
	var deps appsv1.DeploymentList
	if err := e.c.cl.List(ctx, &deps, client.InNamespace(self642NS)); err != nil {
		t.Fatal(err)
	}
	if len(deps.Items) != 1 {
		t.Fatalf("premise: %d cdc Deployments in %s, want 1", len(deps.Items), self642NS)
	}
	gvr := schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: cd.Status.Resource}
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(gvk.GroupVersion().String())
	u.SetKind(gvk.Kind)
	u.SetName("one")
	u.SetNamespace(self642CDNS)
	u.SetLabels(map[string]string{
		deploy.CompositionVersionLabel:             gvk.Version,
		deploy.CompositionDefinitionNameLabel:      d.key.Name,
		deploy.CompositionDefinitionNamespaceLabel: d.key.Namespace,
	})
	var inst *unstructured.Unstructured
	var err error
	for i := 0; i < 50; i++ { // the CRD is served a moment after it is Established
		if inst, err = e.c.raw.Resource(gvr).Namespace(self642CDNS).Create(ctx, u, metav1.CreateOptions{}); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("premise: the composition instance: %v", err)
	}
	return d, deployed{crd: crd.UID, dep: deps.Items[0].UID, inst: inst.GetUID(), crdName: crd.Name, gvr: gvr}
}

// has reports what is still there, by UID: a replaced object is not the one deployed. It reads the names
// recorded when the definition was deployed, so it works once the definition is gone.
func (e *env644) has(t *testing.T, want deployed) (crd, dep, inst bool) {
	t.Helper()
	ctx := context.Background()
	c := &apiextensionsv1.CustomResourceDefinition{}
	err := e.c.cl.Get(ctx, client.ObjectKey{Name: want.crdName}, c)
	crd = err == nil && c.UID == want.crd && c.DeletionTimestamp == nil
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	var deps appsv1.DeploymentList
	if err := e.c.cl.List(ctx, &deps, client.InNamespace(self642NS)); err != nil {
		t.Fatal(err)
	}
	for _, x := range deps.Items {
		dep = dep || (x.UID == want.dep && x.DeletionTimestamp == nil)
	}
	i, err := e.c.raw.Resource(want.gvr).Namespace(self642CDNS).Get(ctx, "one", metav1.GetOptions{})
	inst = err == nil && i.GetUID() == want.inst && i.GetDeletionTimestamp() == nil
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return
}

// setFinalizers writes the definition's finalizer list as given.
func (d *cd644) setFinalizers(fs ...string) {
	d.t.Helper()
	d.edit(func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) { cd.SetFinalizers(fs) })
}

// sawDeleting reports whether any served version of the definition carried Ready reason Deleting.
func (w *watch644) sawDeleting() bool {
	time.Sleep(2 * time.Second) // let the watch deliver what the last write persisted
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, u := range w.evs {
		conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
		for _, c := range conds {
			m, _ := c.(map[string]any)
			if m["type"] == string(rtv1.TypeReady) && m["reason"] == string(rtv1.ReasonDeleting) {
				return true
			}
		}
	}
	return false
}

func orphanCase(t *testing.T, name string, finalizers ...string) {
	t.Helper()
	start := time.Now()
	e := start644(t)
	d, want := orphanDeployed(t, e, name, true)

	// premise: the controller put the NEW name on it, and only it.
	if got := d.cd().GetFinalizers(); !slices.Equal(got, []string{reconciler.QualifiedFinalizerName}) {
		t.Fatalf("premise: finalizers after settling = %v, want only %s", got, reconciler.QualifiedFinalizerName)
	}
	d.setFinalizers(finalizers...)
	if got := d.cd().GetFinalizers(); !slices.Equal(got, finalizers) {
		t.Fatalf("premise: finalizers before the delete = %v, want %v", got, finalizers)
	}
	if c, dp, i := e.has(t, want); !c || !dp || !i {
		t.Fatalf("premise: CRD %v Deployment %v instance %v before the delete", c, dp, i)
	}
	w := d.watch()

	if err := e.c.cl.Delete(context.Background(), d.cd()); err != nil {
		t.Fatal(err)
	}
	// No pass ran between the write above and this delete: the old name is still the old name.
	if cd := d.cd(); !slices.Equal(cd.GetFinalizers(), finalizers) || cd.DeletionTimestamp == nil {
		t.Fatalf("premise: after the delete finalizers = %v (want %v), deletionTimestamp %v", cd.GetFinalizers(), finalizers, cd.DeletionTimestamp)
	}

	// Bounded: three passes and a wall clock. A finalizer the runtime does not remove leaves the object
	// in place and the loop ends.
	passes := 0
	until := time.Now().Add(time.Minute)
	for ; passes < 3 && time.Now().Before(until) && !d.gone719(); passes++ {
		if _, err := d.pass(); err != nil {
			t.Fatalf("pass %d: %v", passes+1, err)
		}
	}
	if !d.gone719() {
		cd := d.cd()
		t.Fatalf("the definition is still there after %d passes: finalizers %v, deletionTimestamp %v", passes, cd.GetFinalizers(), cd.DeletionTimestamp)
	}
	crd, dep, inst := e.has(t, want)
	if !crd || !dep || !inst {
		t.Errorf("deleted something: generated CRD kept=%v, cdc Deployment kept=%v, composition instance kept=%v", crd, dep, inst)
	}
	if w.sawDeleting() {
		t.Errorf("the apiserver served a version with Ready reason Deleting: the controller's Delete ran")
	}
	if t.Failed() {
		return
	}
	t.Logf("finalizers %v released in %d pass(es); CRD, Deployment, instance kept by UID; no Deleting served; %s", finalizers, passes, time.Since(start).Truncate(time.Millisecond))
}

func TestEnvtest_OrphanLocalNewFinalizerReleasesAndDeletesNothing(t *testing.T) {
	orphanCase(t, "orphannew", reconciler.QualifiedFinalizerName)
}

// The old name only: written before the delete, with no pass between, so the migrating finalizer has no
// live pass in which to swap it. Under a finalizer that knew only the new name, the object would stay.
func TestEnvtest_OrphanLocalOldFinalizerReleasesAndDeletesNothing(t *testing.T) {
	orphanCase(t, "orphanold", reconciler.FinalizerName)
}

func TestEnvtest_OrphanLocalBothFinalizersReleasesAndDeletesNothing(t *testing.T) {
	orphanCase(t, "orphanboth", reconciler.QualifiedFinalizerName, reconciler.FinalizerName)
}

// The control: the same definition without the annotation. The normal delete path runs, and the
// instruments see it: Deleting is served, the instance goes, and the generated CRD and the cdc
// Deployment are removed.
func TestEnvtest_OrphanControlWithoutAnnotationDeletes(t *testing.T) {
	start := time.Now()
	e := start644(t)
	d, want := orphanDeployed(t, e, "orphancontrol", false)
	w := d.watch()
	if err := e.c.cl.Delete(context.Background(), d.cd()); err != nil {
		t.Fatal(err)
	}
	passes := 0
	for ; passes < 10 && !d.gone719(); passes++ {
		_, _ = d.pass()
	}
	gone := d.gone719()
	crd, dep, inst := e.has(t, want)
	if inst {
		t.Errorf("control: the composition instance survived the delete")
	}
	if !gone {
		t.Errorf("control: the definition is still there after %d passes: finalizers %v", passes, d.cd().GetFinalizers())
	}
	if crd || dep {
		t.Errorf("control: generated CRD kept=%v, cdc Deployment kept=%v; the normal delete removes both", crd, dep)
	}
	if !w.sawDeleting() {
		t.Errorf("control: no served version carried Ready reason Deleting: the instrument cannot see Delete")
	}
	t.Logf("control: gone after %d pass(es) (CRD kept=%v Deployment kept=%v instance kept=%v) %s", passes, crd, dep, inst, time.Since(start).Truncate(time.Millisecond))
}

// core-provider passes no WithFinalizer to its reconciler, so the runtime's default (the migrating
// finalizer) applies. The harness above builds its reconciler the way SetupController does; this is
// the only link between the two, and it is a mention guard: it fails if a non-test file of this package
// selects WithFinalizer, and says nothing of what would then be passed.
func TestOrphanProductionPassesNoWithFinalizer(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("files: %v (%d)", err, len(files))
	}
	checked, setup := 0, false
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		ast.Inspect(af, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok {
				if s.Sel.Name == "WithFinalizer" {
					t.Errorf("%s passes WithFinalizer: the orphan release is no longer the runtime default's", f)
				}
				if s.Sel.Name == "NewReconciler" {
					setup = true
				}
			}
			return true
		})
	}
	if !setup {
		t.Errorf("control: no NewReconciler call found in %d files; the guard is not looking at SetupController", checked)
	}
}
