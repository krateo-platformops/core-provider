//go:build envtest

package compositiondefinitions

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	"github.com/krateo-platformops/provider-runtime/pkg/resource/fake"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
)

// core-provider#991 on a real apiserver, through provider-runtime's own reconciler and the real
// connector: two definitions of one Kind and version in ONE namespace whose charts differ publish one
// schema ConfigMap between them. The ConfigMap's writes are read from what the apiserver SERVED, through
// a watch, and the Update calls from the connector.

const (
	schemaOwner991    = `{"type":"object","properties":{"ownerprop":{"type":"string"}}}`
	schemaFollower991 = `{"type":"object","properties":{"followerprop":{"type":"string"}}}`
)

// cmWatch991 records every persisted version of the schema ConfigMaps in a namespace.
type cmWatch991 struct {
	mu     sync.Mutex
	events []cmEvent991
	w      watch.Interface
}

type cmEvent991 struct {
	typ, name, rv string
	data          map[string]string
}

func watchSchemaConfigMaps991(t *testing.T, dyn dynamic.Interface, ns string) *cmWatch991 {
	t.Helper()
	w, err := dyn.Resource(cmGVR).Namespace(ns).Watch(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := &cmWatch991{w: w}
	go func() {
		for ev := range w.ResultChan() {
			u, ok := ev.Object.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			data, _, _ := unstructured.NestedStringMap(u.Object, "data")
			c.mu.Lock()
			c.events = append(c.events, cmEvent991{typ: string(ev.Type), name: u.GetName(), rv: u.GetResourceVersion(), data: data})
			c.mu.Unlock()
		}
	}()
	t.Cleanup(w.Stop)
	return c
}

// mark is the number of events so far; writesSince counts those after it, for the schema ConfigMaps.
func (c *cmWatch991) mark() int {
	time.Sleep(500 * time.Millisecond) // the watch is asynchronous
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.events)
}

func (c *cmWatch991) since(mark int) []cmEvent991 {
	time.Sleep(500 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []cmEvent991
	for _, ev := range c.events[mark:] {
		if strings.Contains(ev.name, "-jsonschema-") {
			out = append(out, ev)
		}
	}
	return out
}

// counting991 counts the Update calls of every pass.
type counting991 struct {
	reconciler.ExternalConnecter
	updates *atomic.Int32
}

func (c counting991) Connect(ctx context.Context, mg resource.Managed) (reconciler.ExternalClient, error) {
	x, err := c.ExternalConnecter.Connect(ctx, mg)
	if err != nil {
		return nil, err
	}
	return countedClient991{ExternalClient: x, updates: c.updates}, nil
}

type countedClient991 struct {
	reconciler.ExternalClient
	updates *atomic.Int32
}

func (c countedClient991) Update(ctx context.Context, mg resource.Managed) error {
	c.updates.Add(1)
	return c.ExternalClient.Update(ctx, mg)
}

func (e *env644) counting991(updates *atomic.Int32) *reconciler.Reconciler {
	return reconciler.NewReconciler(&fake.Manager{Client: e.kube, Scheme: e.c.cl.Scheme()},
		resource.ManagedKind(compositiondefinitionsv1alpha1.CompositionDefinitionGroupVersionKind),
		reconciler.WithExternalConnecter(counting991{
			ExternalConnecter: &connector{
				dynamic: e.c.dyn, client: e.c.cs, kube: e.kube, apiReader: e.reader,
				log: logging.NewNopLogger(), pluralizer: pluralizer644{e.c.cs.Discovery()}, leaseTimings: envtestLeaseTimings,
			},
			updates: updates,
		}),
		reconciler.WithCreationGracePeriod(0),
	)
}

func (e *env644) defineAt991(t *testing.T, chartName, cdName, path string) *cd644 {
	t.Helper()
	return e.defineIn991(t, chartName, cdName, path, self642CDNS)
}

// defineIn991 is defineAt991 in namespace ns, which it creates when it is not the default one.
func (e *env644) defineIn991(t *testing.T, chartName, cdName, path, ns string) *cd644 {
	t.Helper()
	if ns != self642CDNS {
		if err := e.c.cl.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
	}
	return e.define(t, chartName, cdName, func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Namespace = ns
		cd.Spec.Chart.Url, cd.Spec.Chart.Version = e.charts.srv.URL+path, "1.0.0"
	})
}

// schemaOf991 is the data of the one schema ConfigMap of the namespace, as a string.
func schemaOf991(t *testing.T, e *env644) string { return schemaIn991(t, e, self642CDNS) }

// schemaIn991 is the same in namespace ns.
func schemaIn991(t *testing.T, e *env644, ns string) string {
	t.Helper()
	list, err := e.c.dyn.Resource(cmGVR).Namespace(ns).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out string
	n := 0
	for _, it := range list.Items {
		if strings.Contains(it.GetName(), "-jsonschema-") {
			data, _, _ := unstructured.NestedStringMap(it.Object, "data")
			for _, v := range data {
				out += v
			}
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d schema ConfigMaps in %s, want 1", n, ns)
	}
	return out
}

// REPRODUCTION AND RULE: two definitions of one Kind and version in one namespace with charts that
// differ. Whatever they do, the ConfigMap a reader draws a form from carries the OWNER's schema (the one
// the CRD comes from), and a settled pair writes it, and calls Update, on no pass.
func TestEnvtest_991_OneNamespaceDifferentCharts(t *testing.T) {
	t.Attr("okf-feature", "one-controller-per-kind")
	e := start644(t)
	e.charts.addAt(t, "/a/pub-1.0.0.tgz", "pub", "1.0.0", schemaOwner991)
	e.charts.addAt(t, "/b/pub-1.0.0.tgz", "pub", "1.0.0", schemaFollower991)
	cms := watchSchemaConfigMaps991(t, e.c.dyn, self642CDNS)
	var updates atomic.Int32
	a := e.defineAt991(t, "pub", "pub-a", "/a/pub-1.0.0.tgz")
	a.r = e.counting991(&updates)
	a.rest(8)
	b := e.defineAt991(t, "pub", "pub-b", "/b/pub-1.0.0.tgz")
	b.r = e.counting991(&updates)
	b.rest(8)
	if o := b.cd().Status.Owner; o == nil || o.Name != "pub-a" {
		t.Fatalf("premise: pub-b must follow pub-a, status.owner = %+v", o)
	}
	for i := 0; i < 2; i++ { // each has seen the other's final write
		_, _ = a.pass()
		_, _ = b.pass()
	}
	mark := cms.mark()
	updates.Store(0)
	const passes = 5
	for i := 0; i < passes; i++ {
		if _, err := a.pass(); err != nil {
			t.Fatal(err)
		}
		if _, err := b.pass(); err != nil {
			t.Fatal(err)
		}
	}
	writes := cms.since(mark)
	got := schemaOf991(t, e)
	t.Logf("%d passes of each: %d writes to the schema ConfigMap, %d Update calls; ConfigMap carries the owner's schema: %v, the follower's: %v",
		passes, len(writes), updates.Load(), strings.Contains(got, "ownerprop"), strings.Contains(got, "followerprop"))
	for _, w := range writes {
		t.Logf("  write: %s rv=%s", w.typ, w.rv)
	}
	if len(writes) != 0 {
		t.Errorf("the schema ConfigMap was written %d times in %d passes of a settled pair", len(writes), passes)
	}
	if updates.Load() != 0 {
		t.Errorf("Update was called %d times in %d passes of a settled pair", updates.Load(), passes)
	}
	if !strings.Contains(got, "ownerprop") || strings.Contains(got, "followerprop") {
		t.Errorf("the published schema is not the owner's: %s", got)
	}
}

// rig991 is an owner (pub-a, in the default namespace) and one definition of the same Kind and version whose
// chart differs, both settled, with a watch on the schema ConfigMaps of the namespaces named.
type rig991 struct {
	e       *env644
	cms     map[string]*cmWatch991
	updates *atomic.Int32
}

func newRig991(t *testing.T, watchNS ...string) *rig991 {
	t.Helper()
	e := start644(t)
	r := &rig991{e: e, cms: map[string]*cmWatch991{}, updates: &atomic.Int32{}}
	for _, ns := range append([]string{self642CDNS}, watchNS...) {
		if ns != self642CDNS {
			if err := e.c.cl.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil && !apierrors.IsAlreadyExists(err) {
				t.Fatal(err)
			}
		}
		r.cms[ns] = watchSchemaConfigMaps991(t, e.c.dyn, ns)
	}
	return r
}

// define defines name in ns from the chart served at path, with the schema, and settles it.
func (r *rig991) define(t *testing.T, name, path, ns, valuesSchema string) *cd644 {
	t.Helper()
	r.e.charts.addAt(t, path, "pub", "1.0.0", valuesSchema)
	d := r.e.defineIn991(t, "pub", name, path, ns)
	d.r = r.e.counting991(r.updates)
	d.rest(8)
	return d
}

// steady runs passes of each definition, twice first so each has seen the others' final writes, and returns
// the writes to the schema ConfigMaps of every watched namespace and the Update calls of the passes counted.
func (r *rig991) steady(t *testing.T, passes int, ds ...*cd644) (writes int, updates int32) {
	t.Helper()
	for i := 0; i < 2; i++ {
		for _, d := range ds {
			_, _ = d.pass()
		}
	}
	marks := map[string]int{}
	for ns, w := range r.cms {
		marks[ns] = w.mark()
	}
	r.updates.Store(0)
	for i := 0; i < passes; i++ {
		for _, d := range ds {
			if _, err := d.pass(); err != nil {
				t.Fatal(err)
			}
		}
	}
	for ns, w := range r.cms {
		writes += len(w.since(marks[ns]))
	}
	return writes, r.updates.Load()
}

func (r *rig991) wantSteady(t *testing.T, what string, ds ...*cd644) {
	t.Helper()
	const passes = 5
	w, u := r.steady(t, passes, ds...)
	t.Logf("%s: %d passes of each: %d writes to the schema ConfigMaps, %d Update calls", what, passes, w, u)
	if w != 0 || u != 0 {
		t.Errorf("%s: a settled platform wrote %d times and called Update %d times in %d passes", what, w, u, passes)
	}
}

func wantSchema991(t *testing.T, got, want, notWant, what string) {
	t.Helper()
	if !strings.Contains(got, want) || strings.Contains(got, notWant) {
		t.Errorf("%s: the published schema should carry %s and not %s: %s", what, want, notWant, got)
	}
}

// A ConfigMap that already holds the follower's schema, as an earlier version left it, is put right by the
// OWNER after the upgrade, without a spec change; and once right, a settled pair writes nothing.
func TestEnvtest_991_UpgradeRepairsAConfigMapHoldingTheFollowersSchema(t *testing.T) {
	t.Attr("okf-feature", "one-controller-per-kind")
	r := newRig991(t)
	a := r.define(t, "pub-a", "/a/pub-1.0.0.tgz", self642CDNS, schemaOwner991)
	b := r.define(t, "pub-b", "/b/pub-1.0.0.tgz", self642CDNS, schemaFollower991)
	if o := b.cd().Status.Owner; o == nil || o.Name != "pub-a" {
		t.Fatalf("premise: pub-b must follow pub-a, status.owner = %+v", o)
	}
	// What 2.13.183 left: the follower's schema in the ConfigMap the owner reads as present.
	nn := deploy.DefinitionSchemaConfigMapNN(self642CDNS, a.cd().Status.CurrentGVR())
	u, err := r.e.c.dyn.Resource(cmGVR).Namespace(nn.Namespace).Get(context.Background(), nn.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	data, _, _ := unstructured.NestedStringMap(u.Object, "data")
	for k, v := range data {
		data[k] = strings.ReplaceAll(v, "ownerprop", "followerprop")
	}
	if err := unstructured.SetNestedStringMap(u.Object, data, "data"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.e.c.dyn.Resource(cmGVR).Namespace(nn.Namespace).Update(context.Background(), u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	wantSchema991(t, schemaOf991(t, r.e), "followerprop", "ownerprop", "premise: the ConfigMap holds the follower's schema")
	for i := 0; i < 4; i++ { // the follower first: it must not put its own back
		_, _ = b.pass()
		_, _ = a.pass()
	}
	wantSchema991(t, schemaOf991(t, r.e), "ownerprop", "followerprop", "after the passes")
	r.wantSteady(t, "after the repair", a, b)
}

// The same chart on both: nothing changes, and nothing is written.
func TestEnvtest_991_SameChartOnBoth(t *testing.T) {
	t.Attr("okf-feature", "one-controller-per-kind")
	r := newRig991(t)
	a := r.define(t, "pub-a", "/a/pub-1.0.0.tgz", self642CDNS, schemaOwner991)
	b := r.define(t, "pub-b", "/a2/pub-1.0.0.tgz", self642CDNS, schemaOwner991)
	wantSchema991(t, schemaOf991(t, r.e), "ownerprop", "followerprop", "same chart")
	r.wantSteady(t, "same chart on both", a, b)
}

// A follower in ANOTHER namespace keeps publishing its own copy there, as today.
func TestEnvtest_991_AFollowerInAnotherNamespaceKeepsItsOwnCopy(t *testing.T) {
	t.Attr("okf-feature", "one-controller-per-kind")
	const other = "team-991"
	r := newRig991(t, other)
	a := r.define(t, "pub-a", "/a/pub-1.0.0.tgz", self642CDNS, schemaOwner991)
	b := r.define(t, "pub-b", "/b/pub-1.0.0.tgz", other, schemaFollower991)
	if o := b.cd().Status.Owner; o == nil || o.Name != "pub-a" {
		t.Fatalf("premise: pub-b must follow pub-a, status.owner = %+v", o)
	}
	wantSchema991(t, schemaIn991(t, r.e, self642CDNS), "ownerprop", "followerprop", "the owner's namespace")
	wantSchema991(t, schemaIn991(t, r.e, other), "followerprop", "ownerprop", "the follower's namespace")
	r.wantSteady(t, "a follower in another namespace", a, b)
}

// Two followers in one namespace, the owner elsewhere: the oldest publishes, the other writes nothing.
func TestEnvtest_991_TwoFollowersInOneNamespaceTheOldestPublishes(t *testing.T) {
	t.Attr("okf-feature", "one-controller-per-kind")
	const other = "team-991"
	r := newRig991(t, other)
	a := r.define(t, "pub-a", "/a/pub-1.0.0.tgz", self642CDNS, schemaOwner991)
	b := r.define(t, "pub-b", "/b/pub-1.0.0.tgz", other, schemaFollower991)
	c := r.define(t, "pub-c", "/c/pub-1.0.0.tgz", other, `{"type":"object","properties":{"thirdprop":{"type":"string"}}}`)
	for _, d := range []*cd644{b, c} { // creation times have a second's resolution: pub-b is the older by name
		if o := d.cd().Status.Owner; o == nil || o.Name != "pub-a" {
			t.Fatalf("premise: %s must follow pub-a, status.owner = %+v", d.key.Name, o)
		}
	}
	wantSchema991(t, schemaIn991(t, r.e, other), "followerprop", "thirdprop", "the namespace of two followers")
	r.wantSteady(t, "two followers in one namespace", a, b, c)
}

// The owner is deleted: the successor's schema is published, in its namespace and in the old owner's when a
// definition remains there.
func TestEnvtest_991_WhenTheOwnerGoesTheSuccessorsSchemaIsPublished(t *testing.T) {
	t.Attr("okf-feature", "one-controller-per-kind")
	r := newRig991(t)
	a := r.define(t, "pub-a", "/a/pub-1.0.0.tgz", self642CDNS, schemaOwner991)
	b := r.define(t, "pub-b", "/b/pub-1.0.0.tgz", self642CDNS, schemaFollower991)
	wantSchema991(t, schemaOf991(t, r.e), "ownerprop", "followerprop", "before the owner goes")
	if err := r.e.c.cl.Delete(context.Background(), a.cd()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10 && !a.gone719(); i++ {
		_, _ = a.pass()
		_, _ = b.pass()
	}
	if !a.gone719() {
		t.Fatalf("pub-a is still Deleting (Ready=%s %q)", a.cond("Ready"), a.message("Ready"))
	}
	for i := 0; i < 6; i++ {
		_, _ = b.pass()
	}
	wantSchema991(t, schemaOf991(t, r.e), "followerprop", "ownerprop", "after the owner is gone")
	r.wantSteady(t, "after the hand-over", b)
}
