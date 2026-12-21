//go:build envtest

package compositiondefinitions

import (
	"context"
	"slices"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// core-provider#719 on a real apiserver, through provider-runtime's reconciler and the real connector:
// a definition being DELETED whose chart is unreadable, while a sibling definition keeps the shared
// Kind's CRD. The readable path answers ResourceExists=false once handed over (handedOver); the
// unreadable path answered from the CRD alone, so Delete skipped the CRD (a sibling needs it), returned
// nil, and the next Observe said "exists" again: Delete repeated for ever and the finalizer stayed.

// sharedPair719 is two definitions of one chart, hence one Kind, both at rest. B's chart is served from
// a path of its own so that taking it away makes only B's chart unreadable.
func sharedPair719(t *testing.T, e *env644) (a, b *cd644, unserveB func()) {
	t.Helper()
	e.charts.add(t, "shared", "1.0.0", `{"type":"object"}`)
	const bPath = "/b/shared-1.0.0.tgz"
	e.charts.mu.Lock()
	e.charts.tgz[bPath] = slices.Clone(e.charts.tgz["/shared-1.0.0.tgz"])
	e.charts.mu.Unlock()
	a = e.define(t, "shared", "shared-a", nil)
	a.rest(6)
	b = e.define(t, "shared", "shared-b", func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Chart.Url = e.charts.srv.URL + bPath
	})
	b.rest(6)
	return a, b, func() {
		e.charts.mu.Lock()
		delete(e.charts.tgz, bPath)
		e.charts.mu.Unlock()
	}
}

func (d *cd644) gone719() bool {
	d.t.Helper()
	err := d.e.c.cl.Get(context.Background(), d.key, &compositiondefinitionsv1alpha1.CompositionDefinition{})
	if err != nil && !apierrors.IsNotFound(err) {
		d.t.Fatal(err)
	}
	return apierrors.IsNotFound(err)
}

func TestEnvtest_719_UnreadableChartDeleteWithASiblingReleasesTheFinalizer(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	e := start644(t)
	a, b, unserveB := sharedPair719(t, e)

	gvk := a.cd().Status.CurrentGVK()
	crdName := a.cd().Status.Resource + "." + gvk.Group
	getCRD := func() *apiextensionsv1.CustomResourceDefinition {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := e.c.cl.Get(context.Background(), client.ObjectKey{Name: crdName}, crd); err != nil {
			t.Fatalf("the shared CRD %s: %v", crdName, err)
		}
		return crd
	}
	if bg := b.cd().Status.CurrentGVK(); bg != gvk {
		t.Fatalf("premise: A and B share one Kind; A %s, B %s", gvk, bg)
	}
	crd0, aRV0 := getCRD().ResourceVersion, a.cd().ResourceVersion

	unserveB() // B's chart is now a 404
	if err := e.c.cl.Delete(context.Background(), b.cd()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8 && !b.gone719(); i++ {
		_, _ = b.pass()
	}
	if !b.gone719() {
		cd := b.cd()
		t.Fatalf("B is still Deleting after 8 passes with finalizers %v (Ready=%s %q): Delete repeats for ever",
			cd.GetFinalizers(), b.cond("Ready"), b.message("Ready"))
	}
	if acd := a.cd(); !slices.Contains(acd.GetFinalizers(), reconciler.QualifiedFinalizerName) || acd.DeletionTimestamp != nil {
		t.Errorf("A is not live: finalizers %v deletionTimestamp %v", acd.GetFinalizers(), acd.DeletionTimestamp)
	}
	if got := getCRD().ResourceVersion; got != crd0 {
		t.Errorf("the shared CRD changed: resourceVersion %s -> %s", crd0, got)
	}
	if got := a.cd().ResourceVersion; got != aRV0 {
		t.Errorf("A was written: resourceVersion %s -> %s", aRV0, got)
	}
}
