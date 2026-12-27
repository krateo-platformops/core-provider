//go:build envtest

package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// core-provider#1096 on a real apiserver: a definition that serves two versions is deleted while a
// composition is held on the older one. No composition controller runs here: a composition carries a
// finalizer, and the test takes it off in the controller's place, only while that version's controller
// is deployed.

const (
	finalizer1096 = "test.krateo.io/composition-controller"
	schema1096    = `{"type":"object","properties":{"region":{"type":"string"}}}`
	open1096      = `{"type":"object"}`
	narrow1096    = `{"type":"object","properties":{"size":{"type":"string"}}}` // without region
)

func manual1096(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
	cd.Spec.UpgradePolicy = compositiondefinitionsv1alpha1.UpgradePolicyManual
}

// comp1096 is one composition, read and written through the endpoint of its own version.
type comp1096 struct {
	dyn      dynamic.Interface
	gvr      schema.GroupVersionResource
	ns, name string
	uid      types.UID
}

// comp1096 creates a composition of the definition's Kind on its current version.
func (d *cd644) comp1096(dyn dynamic.Interface, name string, finalizers ...string) comp1096 {
	d.t.Helper()
	st := d.cd().Status
	c := comp1096{dyn: dyn, gvr: st.CurrentGVR(), ns: self642CDNS, name: name}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"region": "here"}}}
	u.SetGroupVersionKind(st.CurrentGVK())
	u.SetNamespace(c.ns)
	u.SetName(name)
	u.SetFinalizers(finalizers)
	u.SetLabels(map[string]string{
		deploy.CompositionVersionLabel:             c.gvr.Version,
		deploy.CompositionDefinitionNameLabel:      d.key.Name,
		deploy.CompositionDefinitionNamespaceLabel: d.key.Namespace,
	})
	var err error
	for range 50 { // the CRD serves a version a moment after it carries it
		var got *unstructured.Unstructured
		if got, err = dyn.Resource(c.gvr).Namespace(c.ns).Create(context.Background(), u, metav1.CreateOptions{}); err == nil {
			c.uid = got.GetUID()
			return c
		}
		time.Sleep(200 * time.Millisecond)
	}
	d.t.Fatalf("premise: the composition %s on %s: %v", name, c.gvr.Version, err)
	return c
}

// state is "gone", "deleting" or "kept", and the object, read through the endpoint of version.
func (c comp1096) state(t *testing.T, version string) (string, *unstructured.Unstructured) {
	t.Helper()
	at := c.gvr
	at.Version = version
	u, err := c.dyn.Resource(at).Namespace(c.ns).Get(context.Background(), c.name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return "gone", nil
	case err != nil:
		t.Fatal(err)
	case u.GetUID() != c.uid:
		t.Fatalf("the composition %s was replaced: uid %s, was %s", c.name, u.GetUID(), c.uid)
	case u.GetDeletionTimestamp() != nil:
		return "deleting", u
	}
	return "kept", u
}

func region1096(u *unstructured.Unstructured) string {
	r, _, _ := unstructured.NestedString(u.Object, "spec", "region")
	return r
}

func (c comp1096) want(t *testing.T, when, want string) {
	t.Helper()
	if got, _ := c.state(t, c.gvr.Version); got != want {
		t.Errorf("%s: the composition %s on %s is %s, want %s", when, c.name, c.gvr.Version, got, want)
	}
}

// finalize takes the finalizer off through version, as the controller of the composition's version would.
func (c comp1096) finalize(t *testing.T, version string) {
	t.Helper()
	at := c.gvr
	at.Version = version
	if _, err := c.dyn.Resource(at).Namespace(c.ns).Patch(context.Background(), c.name, types.MergePatchType,
		[]byte(`{"metadata":{"finalizers":null}}`), metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
}

// controller1096 reports whether the controller of gvr is deployed in ns.
func controller1096(t *testing.T, cl client.Client, ns string, gvr schema.GroupVersionResource) bool {
	t.Helper()
	dep := &appsv1.Deployment{}
	err := cl.Get(context.Background(), deploy.ControllerDeploymentKey(ns, gvr), dep)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil && dep.DeletionTimestamp == nil
}

func (e *env644) wantController1096(t *testing.T, when string, gvr schema.GroupVersionResource, want bool) {
	t.Helper()
	if got := controller1096(t, e.c.rawCl, self642NS, gvr); got != want {
		t.Errorf("%s: the controller of %s is deployed: %v, want %v", when, gvr.Version, got, want)
	}
}

func (e *env644) wantCRD1096(t *testing.T, when string, gvr schema.GroupVersionResource, want bool) {
	t.Helper()
	err := e.c.rawCl.Get(context.Background(), client.ObjectKey{Name: gvr.GroupResource().String()}, &apiextensionsv1.CustomResourceDefinition{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	if got := err == nil; got != want {
		t.Errorf("%s: the CRD is there: %v, want %v", when, got, want)
	}
}

func (d *cd644) delete1096() {
	d.t.Helper()
	if err := d.e.c.cl.Delete(context.Background(), d.cd()); err != nil {
		d.t.Fatal(err)
	}
}

func (d *cd644) mustGo1096(max int) {
	d.t.Helper()
	if !d.passes1035(max) {
		d.t.Fatalf("%s is still there: Synced=%s %q", d.key.Name, d.cond("Synced"), d.message("Synced"))
	}
}

func (d *cd644) mustWait1096(max int) {
	d.t.Helper()
	if d.passes1035(max) {
		d.t.Fatalf("%s is gone and did not wait", d.key.Name)
	}
}

// twoVersions1096 is a definition with upgradePolicy Manual that was moved from 1.0.0 to 2.0.0, and a
// composition held on 1.0.0. 2.0.0 no longer declares the field that the composition sets.
func twoVersions1096(t *testing.T, e *env644, finalizers ...string) (d *cd644, held comp1096, current schema.GroupVersionResource) {
	t.Helper()
	e.charts.add(t, "foo", "1.0.0", schema1096)
	d = e.define(t, "foo", "foo-a", manual1096)
	d.rest(8)
	held = d.comp1096(e.c.raw, "held", finalizers...)
	d.bump("2.0.0", narrow1096)
	d.rest(12)
	current = d.cd().Status.CurrentGVR()
	if current.Version == held.gvr.Version {
		t.Fatalf("premise: the definition did not move on from %s", held.gvr.Version)
	}
	held.want(t, "premise", "kept")
	if _, u := held.state(t, held.gvr.Version); u.GetLabels()[deploy.CompositionVersionLabel] != held.gvr.Version {
		t.Fatalf("premise: the composition was migrated: labels %v", u.GetLabels())
	}
	if _, u := held.state(t, current.Version); region1096(u) != "" {
		t.Fatalf("premise: %s keeps the field that it does not declare: %v", current.Version, u.Object["spec"])
	}
	e.wantController1096(t, "premise", held.gvr, true)
	e.wantController1096(t, "premise", current, true)
	return d, held, current
}

// The fault: the held composition was neither deleted nor looked after, and the definition stayed.
func TestEnvtest_1096_AHeldCompositionGoesWithItsDefinition(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	e := start644(t)
	d, held, v2 := twoVersions1096(t, e, finalizer1096)
	cur := d.comp1096(e.c.raw, "current", finalizer1096)

	d.delete1096()
	d.mustWait1096(3)
	held.want(t, "deleted", "deleting")
	cur.want(t, "deleted", "deleting")
	e.wantController1096(t, "both compositions are left", held.gvr, true)
	e.wantController1096(t, "both compositions are left", v2, true)
	if m := d.message("Synced"); !strings.Contains(m, "1 left on "+held.gvr.Version) || !strings.Contains(m, "1 left on "+v2.Version) {
		t.Errorf("Synced %q does not say on which versions compositions are left", m)
	}
	// Deleted through its own version: the other one does not declare the field, and would drop it.
	if _, u := held.state(t, held.gvr.Version); u != nil {
		if region1096(u) != "here" {
			t.Errorf("the deletion changed the spec its controller still needs: %v", u.Object["spec"])
		}
	}
	if t.Failed() {
		t.FailNow() // what follows takes the place of controllers that have to be there
	}

	cur.finalize(t, v2.Version)
	d.mustWait1096(2)
	e.wantController1096(t, "the held composition is left", held.gvr, true)
	if m := d.message("Synced"); !strings.Contains(m, "1 left on "+held.gvr.Version) || strings.Contains(m, "left on "+v2.Version) {
		t.Errorf("Synced %q does not say that only the older version is waited for", m)
	}

	held.finalize(t, held.gvr.Version)
	d.mustGo1096(8)
	e.wantController1096(t, "gone", held.gvr, false)
	e.wantController1096(t, "gone", v2, false)
	e.wantCRD1096(t, "gone", v2, false)
}

// The definition was moved to a chart version and deleted before that version was served.
func TestEnvtest_1096_AMoveThatWasNeverServed(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	e := start644(t)
	d := e.settled(t, "foo")
	c := d.comp1096(e.c.raw, "one", finalizer1096)
	d.bump("2.0.0", open1096)

	d.delete1096()
	d.mustWait1096(3)
	c.want(t, "deleted", "deleting")
	e.wantController1096(t, "the composition is left", c.gvr, true)
	if t.Failed() {
		t.FailNow()
	}
	c.finalize(t, c.gvr.Version)
	d.mustGo1096(8)
	e.wantController1096(t, "gone", c.gvr, false)
	e.wantCRD1096(t, "gone", c.gvr, false)
}

// The control: an older version without compositions goes with its definition, as before.
func TestEnvtest_1096_AnOlderVersionWithoutCompositions(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	e := start644(t)
	d, held, v2 := twoVersions1096(t, e)
	if err := e.c.raw.Resource(held.gvr).Namespace(held.ns).Delete(context.Background(), held.name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	d.delete1096()
	d.mustGo1096(8)
	e.wantController1096(t, "gone", held.gvr, false)
	e.wantController1096(t, "gone", v2, false)
	e.wantCRD1096(t, "gone", v2, false)
}

// The older version is another definition's current one: its compositions and its controller stay.
func TestEnvtest_1096_TheOlderVersionHasASuccessor(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	e := start644(t)
	d, held, v2 := twoVersions1096(t, e)
	b := e.define(t, "foo", "foo-b", manual1096) // at 1.0.0
	b.rest(12)

	d.delete1096()
	d.mustGo1096(8)
	held.want(t, "the first definition is gone", "kept")
	e.wantController1096(t, "the first definition is gone", held.gvr, true)
	e.wantController1096(t, "the first definition is gone", v2, false)
	e.wantCRD1096(t, "the first definition is gone", v2, true)
}

// No definition is at the older version, and another one holds a composition there too: it was moved on
// from it as well. The controller of that version is the only one that looks after both compositions.
func TestEnvtest_1096_AnotherDefinitionHoldsTheOlderVersionToo(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	e := start644(t)
	e.charts.add(t, "foo", "1.0.0", open1096)
	a := e.define(t, "foo", "foo-a", manual1096)
	a.rest(8)
	b := e.define(t, "foo", "foo-b", manual1096)
	b.rest(12)
	heldA, heldB := a.comp1096(e.c.raw, "held-a"), b.comp1096(e.c.raw, "held-b")
	a.bump("2.0.0", open1096)
	a.rest(12)
	b.bump("3.0.0", open1096)
	b.rest(12)
	onV2 := a.comp1096(e.c.raw, "current-a")
	v3 := b.cd().Status.CurrentGVR()
	e.wantController1096(t, "premise", heldA.gvr, true)

	a.delete1096()
	a.mustGo1096(8)
	heldA.want(t, "a is gone", "kept")
	heldB.want(t, "a is gone", "kept")
	onV2.want(t, "a is gone", "kept")
	e.wantController1096(t, "a is gone", heldA.gvr, true)
	e.wantController1096(t, "a is gone", v3, true)

	// The last definition takes all of it, also what it took over on a version it never was at.
	for range 4 {
		_, _ = b.pass()
	}
	b.delete1096()
	b.mustGo1096(8)
	e.wantController1096(t, "b is gone", heldA.gvr, false)
	e.wantController1096(t, "b is gone", v3, false)
	e.wantCRD1096(t, "b is gone", v3, false)
}

// Another definition has not reconciled, and only the older version has compositions. While its chart
// cannot be read nothing is uninstalled; when it can, it takes them over (#1035).
func TestEnvtest_1096_AnUnreadableSiblingIsWaitedFor(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	for _, c := range []struct {
		name string
		kept bool
	}{{"until its chart can be read", true}, {"until it is deleted", false}} {
		t.Run(c.name, func(t *testing.T) {
			e := start644(t)
			d, held, _ := twoVersions1096(t, e)
			b := e.defineAt984(t, "foo", "foo-b", sibling1035, "3.0.0") // nothing is served there

			d.delete1096()
			d.mustWait1096(3)
			held.want(t, "b's chart cannot be read", "kept")
			e.wantController1096(t, "b's chart cannot be read", held.gvr, true)
			if m := d.message("Synced"); !strings.Contains(m, b.key.String()) {
				t.Errorf("Synced %q does not name b", m)
			}
			want := "gone"
			if c.kept {
				want = "kept"
				e.charts.addAt(t, sibling1035, "foo", "3.0.0", open1096)
			} else {
				b.delete1096()
			}
			d.mustGo1096(8)
			held.want(t, "b's chart is no longer in question", want)
			e.wantController1096(t, "b's chart is no longer in question", held.gvr, c.kept)
		})
	}
}

// lists1096 answers the nth list of the compositions labelled version with an error, and no other.
type lists1096 struct {
	dynamic.Interface
	version string
	mu      sync.Mutex
	nth, n  int
}

func (l *lists1096) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return lister1096{l.Interface.Resource(gvr), l}
}

type lister1096 struct {
	dynamic.NamespaceableResourceInterface
	l *lists1096
}

func (r lister1096) Namespace(ns string) dynamic.ResourceInterface {
	return listerIn1096{r.NamespaceableResourceInterface.Namespace(ns), r.l}
}

type listerIn1096 struct {
	dynamic.ResourceInterface
	l *lists1096
}

func (r listerIn1096) List(ctx context.Context, o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	if strings.Contains(o.LabelSelector, deploy.CompositionVersionLabel+"="+r.l.version) {
		r.l.mu.Lock()
		r.l.n++
		fail := r.l.n == r.l.nth
		r.l.mu.Unlock()
		if fail {
			return nil, errors.New("injected: the compositions cannot be listed")
		}
	}
	return r.ResourceInterface.List(ctx, o)
}

func (l *lists1096) failOn(nth int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nth, l.n = nth, 0
}

func (l *lists1096) failed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n >= l.nth
}

// A list of the older version that fails is not "no compositions": the deletion stops there, and goes on
// once the list answers.
func TestEnvtest_1096_AListErrorStopsTheDeletion(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	for _, c := range []struct {
		name string
		held bool
		nth  int
	}{
		{"whether there are compositions", true, 1},
		{"right before the controller goes", false, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := start644(t)
			d, held, v2 := twoVersions1096(t, e)
			if !c.held {
				if err := e.c.raw.Resource(held.gvr).Namespace(held.ns).Delete(context.Background(), held.name, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			l := &lists1096{Interface: e.c.dyn, version: held.gvr.Version}
			e.c.dyn = l
			d.r = e.reconciler()
			d.delete1096()
			l.failOn(c.nth)
			d.mustWait1096(1)
			if !l.failed() {
				t.Fatal("premise: the list was not asked for")
			}
			if m := d.message("Synced"); d.cond("Synced") != "False/ReconcileError" || !strings.Contains(m, "injected") {
				t.Errorf("Synced=%s %q: the failed list is not reported", d.cond("Synced"), m)
			}
			e.wantController1096(t, "the list fails", held.gvr, true)
			e.wantController1096(t, "the list fails", v2, true)
			if c.held {
				held.want(t, "the list fails", "kept")
			}
			l.failOn(0)
			d.mustGo1096(8)
			e.wantController1096(t, "the list answers", held.gvr, false)
		})
	}
}

// The older version is still in the CRD and no longer served: it has no endpoint of its own.
func TestEnvtest_1096_AnOlderVersionThatIsNotServed(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	e := start644(t)
	d, held, v2 := twoVersions1096(t, e, finalizer1096)
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := e.c.rawCl.Get(context.Background(), client.ObjectKey{Name: v2.GroupResource().String()}, crd); err != nil {
		t.Fatal(err)
	}
	for i := range crd.Spec.Versions {
		if crd.Spec.Versions[i].Name == held.gvr.Version {
			crd.Spec.Versions[i].Served = false
		}
	}
	if err := e.c.rawCl.Update(context.Background(), crd); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if got, _ := held.state(t, held.gvr.Version); got == "gone" {
			break // its endpoint
		}
		if i == 50 {
			t.Fatal("premise: the older version is still served")
		}
		time.Sleep(200 * time.Millisecond)
	}

	d.delete1096()
	d.mustWait1096(3)
	if got, _ := held.state(t, v2.Version); got != "deleting" {
		t.Fatalf("the composition is %s, want deleting; Synced %q", got, d.message("Synced"))
	}
	held.finalize(t, v2.Version)
	d.mustGo1096(8)
	e.wantCRD1096(t, "gone", v2, false)
}

// Two remote definitions of one Kind on one cluster (#802). The first was moved on and holds a
// composition on the version that the second is at.
func TestEnvtest_1096_SharedRemoteTarget(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	p := setup802(t, true)
	move := func(d *cd644) {
		t.Helper()
		p.e.charts.add(t, "shared802", "2.0.0", open1096)
		d.edit(func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
			manual1096(cd)
			cd.Spec.Chart.Url, cd.Spec.Chart.Version = p.e.publicURL("shared802", "2.0.0"), "2.0.0"
		})
		d.rest(12)
	}
	spoke := dynamic.NewForConfigOrDie(p.e.spokeCfg)
	held := p.a.comp1096(spoke, "held-a", finalizer1096)
	bInst := p.instance(t, p.spokeA, ns802B, "inst-b", p.b)
	plain := p.instance(t, p.spokeA, ns802B, "inst-plain", nil)
	move(p.a)
	v2 := p.a.cd().Status.CurrentGVR()
	if v2.Version == p.gvr.Version || !controller1096(t, p.spokeA, self642CDNS, p.gvr) {
		t.Fatalf("premise: a is at %s, with the controller of %s beside it", v2.Version, p.gvr.Version)
	}
	roles := func() (n int) {
		t.Helper()
		var l rbacv1.ClusterRoleList
		if err := p.spokeA.List(context.Background(), &l); err != nil {
			t.Fatal(err)
		}
		for i := range l.Items {
			if strings.HasPrefix(l.Items[i].Name, p.gvr.Resource+"-"+p.gvr.Version) {
				n++
			}
		}
		return n
	}
	before := roles()
	if before == 0 {
		t.Fatal("premise: no ClusterRole of the older version on the target")
	}

	p.a.delete1096()
	p.a.mustWait1096(3)
	held.want(t, "a is deleted", "deleting")
	if t.Failed() {
		t.FailNow()
	}
	held.finalize(t, p.gvr.Version)
	p.a.mustGo1096(8)
	held.want(t, "a is gone", "gone")
	if got := p.uid(t, p.spokeA, ns802B, "inst-b"); got != bInst {
		t.Errorf("b's composition did not survive: uid %q -> %q", bInst, got)
	}
	if got := p.uid(t, p.spokeA, ns802B, "inst-plain"); got != plain {
		t.Errorf("a composition nobody can be shown to own did not survive: uid %q -> %q", plain, got)
	}
	if !controller1096(t, p.spokeA, ns802B, p.gvr) || roles() != before {
		t.Errorf("b's controller lost what it runs with: %d ClusterRoles of its version, were %d", roles(), before)
	}

	// The last definition on the target takes every version's compositions, and the CRD.
	move(p.b)
	p.b.delete1096()
	p.b.mustGo1096(10)
	if got := p.uid(t, p.spokeA, ns802B, "inst-b") + p.uid(t, p.spokeA, ns802B, "inst-plain"); got != "" {
		t.Errorf("compositions are left on the older version: %q", got)
	}
	if got := p.crdUID(t, p.spokeA); got != "" {
		t.Errorf("the CRD is left on the target (uid %q)", got)
	}
}
