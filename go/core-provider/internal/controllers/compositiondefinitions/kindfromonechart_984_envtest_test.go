//go:build envtest

package compositiondefinitions

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	"github.com/krateo-platformops/provider-runtime/pkg/resource/fake"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlevent "sigs.k8s.io/controller-runtime/pkg/event"
)

// core-provider#984 on a real apiserver, through provider-runtime's own reconciler and the real
// connector. The CRD is the generated one (crds/), so a status field it did not declare would be pruned
// and read back absent: every expectation is read from what the apiserver SERVED.

// addAt serves chart name at version, with valuesSchema, at path instead of name-version.tgz: two charts
// with one name, from two places.
func (s *charts644) addAt(t *testing.T, path, name, version, valuesSchema string) {
	t.Helper()
	s.addChart(t, name, version, valuesSchema, "")
	key := "/" + name + "-" + version + ".tgz"
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tgz[path] = s.tgz[key]
	delete(s.tgz, key)
}

func (e *env644) defineAt984(t *testing.T, chartName, cdName, path, version string) *cd644 {
	t.Helper()
	return e.define(t, chartName, cdName, func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Chart.Url, cd.Spec.Chart.Version = e.charts.srv.URL+path, version
	})
}

// counting984 counts the status writes and the Update calls of every pass.
type counting984 struct {
	reconciler.ExternalConnecter
	updates *atomic.Int32
}

func (c counting984) Connect(ctx context.Context, mg resource.Managed) (reconciler.ExternalClient, error) {
	x, err := c.ExternalConnecter.Connect(ctx, mg)
	if err != nil {
		return nil, err
	}
	return countedClient984{ExternalClient: x, updates: c.updates}, nil
}

type countedClient984 struct {
	reconciler.ExternalClient
	updates *atomic.Int32
}

func (c countedClient984) Update(ctx context.Context, mg resource.Managed) error {
	c.updates.Add(1)
	return c.ExternalClient.Update(ctx, mg)
}

func (e *env644) counting984(statuses, updates *atomic.Int32) *reconciler.Reconciler {
	kube := statusCount669{Client: e.kube, n: statuses}
	return reconciler.NewReconciler(&fake.Manager{Client: kube, Scheme: e.c.cl.Scheme()},
		resource.ManagedKind(compositiondefinitionsv1alpha1.CompositionDefinitionGroupVersionKind),
		reconciler.WithExternalConnecter(counting984{
			ExternalConnecter: &connector{
				dynamic: e.c.dyn, client: e.c.cs, kube: e.kube, apiReader: e.reader,
				log: logging.NewNopLogger(), pluralizer: pluralizer644{e.c.cs.Discovery()}, leaseTimings: envtestLeaseTimings,
			},
			updates: updates,
		}),
		reconciler.WithCreationGracePeriod(0),
	)
}

const (
	schemaPlain984 = `{"type":"object"}`
	schemaOther984 = `{"type":"object","properties":{"x":{"type":"string"}}}`
)

// REPRODUCTION, case 1: the same chart version from two sources whose files differ. The younger
// definition follows the older (the premise), stays Ready as it always did, and now says the charts differ.
func TestEnvtest_984_SameVersionDifferentChart(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	e := start644(t)
	e.charts.addAt(t, "/a/clash-1.0.0.tgz", "clash", "1.0.0", schemaPlain984)
	e.charts.addAt(t, "/b/clash-1.0.0.tgz", "clash", "1.0.0", schemaOther984)
	a := e.defineAt984(t, "clash", "clash-a", "/a/clash-1.0.0.tgz", "1.0.0")
	a.rest(8)
	b := e.defineAt984(t, "clash", "clash-b", "/b/clash-1.0.0.tgz", "1.0.0")
	b.rest(8)

	if o := b.cd().Status.Owner; o == nil || o.Name != "clash-a" {
		t.Fatalf("premise: clash-b must follow clash-a, status.owner = %+v", o)
	}
	if got := b.cond("KindFromOneChart"); got != "False/DifferentChart" {
		t.Fatalf("clash-b KindFromOneChart = %s (%q), want False/DifferentChart", got, b.message("KindFromOneChart"))
	}
	if m := b.message("KindFromOneChart"); !strings.Contains(m, "/clash-a also defines Kind Clash 1.0.0, from a different chart") {
		t.Errorf("message = %q", m)
	}
	if got := a.cond("KindFromOneChart"); got != "True/NoEarlierDefinition" {
		t.Errorf("clash-a KindFromOneChart = %s, want True/NoEarlierDefinition: a newcomer must not flag the older definition", got)
	}
	if b.cond("Ready") != "True/Available" {
		t.Errorf("clash-b Ready = %s: the condition must not change Ready", b.cond("Ready"))
	}
	t.Logf("clash-b: %s %s", b.cond("KindFromOneChart"), b.message("KindFromOneChart"))
}

// REPRODUCTION, case 2: another version of the name, from another source and from the same one.
func TestEnvtest_984_AnotherVersion(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	e := start644(t)
	e.charts.addAt(t, "/a/mix-1.0.0.tgz", "mix", "1.0.0", schemaPlain984)
	e.charts.addAt(t, "/b/mix-2.0.0.tgz", "mix", "2.0.0", schemaOther984)
	e.charts.addAt(t, "/a/mix-3.0.0.tgz", "mix", "3.0.0", schemaOther984)
	a := e.defineAt984(t, "mix", "mix-a", "/a/mix-1.0.0.tgz", "1.0.0")
	a.rest(8)
	b := e.defineAt984(t, "mix", "mix-b", "/b/mix-2.0.0.tgz", "2.0.0")
	b.rest(10)
	if got := b.cond("KindFromOneChart"); got != "Unknown/SourcesDiffer" {
		t.Errorf("another version from another source: %s (%q), want Unknown/SourcesDiffer", got, b.message("KindFromOneChart"))
	}
	c := e.defineAt984(t, "mix", "mix-c", "/a/mix-3.0.0.tgz", "3.0.0")
	c.rest(10)
	// c is compared with a (same source dir /a, another version) and with b (another source): b decides.
	if got := c.cond("KindFromOneChart"); got != "Unknown/SourcesDiffer" {
		t.Errorf("mix-c: %s (%q), want Unknown/SourcesDiffer from its comparison with mix-b", got, c.message("KindFromOneChart"))
	}
	t.Logf("mix-b: %s %s", b.cond("KindFromOneChart"), b.message("KindFromOneChart"))
}

// The same chart under two definitions (a move, a mirror) reads True/SameChart.
func TestEnvtest_984_SameChart(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	e := start644(t)
	e.charts.addAt(t, "/a/same-1.0.0.tgz", "same", "1.0.0", schemaPlain984)
	e.charts.addAt(t, "/b/same-1.0.0.tgz", "same", "1.0.0", schemaPlain984)
	a := e.defineAt984(t, "same", "same-a", "/a/same-1.0.0.tgz", "1.0.0")
	a.rest(8)
	b := e.defineAt984(t, "same", "same-b", "/b/same-1.0.0.tgz", "1.0.0")
	b.rest(8)
	if got := b.cond("KindFromOneChart"); got != "True/SameChart" {
		t.Errorf("same-b KindFromOneChart = %s (%q), want True/SameChart", got, b.message("KindFromOneChart"))
	}
	t.Logf("same-b: %s %s", b.cond("KindFromOneChart"), b.message("KindFromOneChart"))
}

// THE NO-LOOP RULE. A settled pair, whatever the condition says, sends no write the apiserver records and
// calls Update on neither: the condition is not an input to anything.
func TestEnvtest_984_AStablePairCausesNoWritesAndNoUpdates(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	e := start644(t)
	e.charts.addAt(t, "/a/stable-1.0.0.tgz", "stable", "1.0.0", schemaPlain984)
	e.charts.addAt(t, "/b/stable-1.0.0.tgz", "stable", "1.0.0", schemaOther984)
	var statuses, updates atomic.Int32
	a := e.defineAt984(t, "stable", "stable-a", "/a/stable-1.0.0.tgz", "1.0.0")
	a.r = e.counting984(&statuses, &updates)
	a.rest(8)
	b := e.defineAt984(t, "stable", "stable-b", "/b/stable-1.0.0.tgz", "1.0.0")
	b.r = e.counting984(&statuses, &updates)
	b.rest(8)
	if b.cond("KindFromOneChart") != "False/DifferentChart" {
		t.Fatalf("control: the pair must be in the False state, got %s", b.cond("KindFromOneChart"))
	}
	// One more round so each has seen the other's final record.
	for i := 0; i < 2; i++ {
		_, _ = a.pass()
		_, _ = b.pass()
	}
	rvA, rvB := a.cd().ResourceVersion, b.cd().ResourceVersion
	statuses.Store(0)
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
	t.Logf("%d passes of each: %d status updates sent, %d Update calls; resourceVersion A %s -> %s, B %s -> %s",
		passes, statuses.Load(), updates.Load(), rvA, a.cd().ResourceVersion, rvB, b.cd().ResourceVersion)
	if statuses.Load() < 2*passes {
		t.Fatalf("control: %d status updates in %d passes; the passes did not reach the status write, so an unchanged resourceVersion would prove nothing", statuses.Load(), 2*passes)
	}
	if updates.Load() != 0 {
		t.Errorf("Update was called %d times on a settled pair", updates.Load())
	}
	// BASELINE: one unrelated definition, no sibling, so nothing of #984 has anything to say. The runtime sends
	// one status per pass whatever the condition; the pair must add none.
	e.charts.addAt(t, "/c/solo-1.0.0.tgz", "solo", "1.0.0", schemaPlain984)
	var baseStatuses, baseUpdates atomic.Int32
	solo := e.defineAt984(t, "solo", "solo-a", "/c/solo-1.0.0.tgz", "1.0.0")
	solo.r = e.counting984(&baseStatuses, &baseUpdates)
	solo.rest(8)
	_, _ = solo.pass()
	baseStatuses.Store(0)
	for i := 0; i < passes; i++ {
		if _, err := solo.pass(); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("BASELINE (one definition with no sibling): %d status updates in %d passes; the pair: %d in %d", baseStatuses.Load(), passes, statuses.Load(), 2*passes)
	if statuses.Load() != 2*baseStatuses.Load() {
		t.Errorf("the pair sent %d status updates in %d passes; the baseline sends %d per %d passes: the condition added writes", statuses.Load(), 2*passes, baseStatuses.Load(), passes)
	}
	if a.cd().ResourceVersion != rvA || b.cd().ResourceVersion != rvB {
		t.Errorf("a settled pair is still being written: A %s -> %s, B %s -> %s", rvA, a.cd().ResourceVersion, rvB, b.cd().ResourceVersion)
	}
}

// AN OLDER CRD PRUNES THE TWO FIELDS. They are removed from the CRD's schema, as a cluster whose CRDs were
// not upgraded has it: the apiserver drops them from every status write. Nothing may loop and nothing may
// read as the same or as different: every pair is "cannot tell".
func TestEnvtest_984_AnOlderCRDPrunesTheDigests(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	e := start644(t)
	ctx := context.Background()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := e.c.cl.Get(ctx, client.ObjectKey{Name: "compositiondefinitions.core.krateo.io"}, crd); err != nil {
		t.Fatal(err)
	}
	removed := 0
	for i := range crd.Spec.Versions {
		chartSchema := crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"].Properties["chart"]
		for _, f := range []string{"contentDigest", "sourceDigest"} {
			if _, ok := chartSchema.Properties[f]; ok {
				delete(chartSchema.Properties, f)
				removed++
			}
		}
	}
	if removed != 2 {
		t.Fatalf("premise: the CRD must declare both fields before they are removed, removed %d", removed)
	}
	if err := e.c.cl.Update(ctx, crd); err != nil {
		t.Fatal(err)
	}

	e.charts.addAt(t, "/a/old-1.0.0.tgz", "old", "1.0.0", schemaPlain984)
	e.charts.addAt(t, "/b/old-1.0.0.tgz", "old", "1.0.0", schemaPlain984)
	a := e.defineAt984(t, "old", "old-a", "/a/old-1.0.0.tgz", "1.0.0")
	b := e.defineAt984(t, "old", "old-b", "/b/old-1.0.0.tgz", "1.0.0")
	var statuses, updates atomic.Int32
	a.r, b.r = e.counting984(&statuses, &updates), e.counting984(&statuses, &updates)
	// Wait until the apiserver really prunes (it picks the new schema up a moment after the update).
	deadline := time.Now().Add(20 * time.Second)
	for {
		_, _ = a.pass()
		if c := a.cd().Status.Chart; c != nil && c.Version == "1.0.0" && c.ContentDigest == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("control: the apiserver never pruned the digests: %+v", a.cd().Status.Chart)
		}
		time.Sleep(300 * time.Millisecond)
	}
	a.rest(8)
	b.rest(8)
	preA, preB := a.cd(), b.cd()
	wa, wb := a.watch(), b.watch()
	// POSITIVE CONTROL: a write that MUST be delivered to each watch, so that a watch that sees nothing
	// cannot pass for "no write woke anyone". A settled definition writes nothing by itself, which is the
	// property under test: without this write the watches would rightly be empty.
	a.annotate(map[string]string{"test.krateo.io/control": "a"})
	b.annotate(map[string]string{"test.krateo.io/control": "b"})
	for i := 0; i < 4; i++ {
		_, _ = a.pass()
		_, _ = b.pass()
	}
	if got := b.cond("KindFromOneChart"); got != "Unknown/ChartsNotComparable" {
		t.Errorf("old-b with pruned digests: %s (%q), want Unknown/ChartsNotComparable: never same, never different", got, b.message("KindFromOneChart"))
	}
	// Every version the apiserver served during the passes: no pair of consecutive versions may wake the siblings.
	for name, w := range map[string]*watch644{"old-a": wa, "old-b": wb} {
		w.waitFor984(t, name)
		w.mu.Lock()
		if len(w.evs) == 0 {
			w.mu.Unlock()
			t.Fatalf("%s: the control write was never delivered to the watch: the instrument sees nothing", name)
		}
		t.Logf("%s: the watch delivered %d versions", name, len(w.evs))
		prev := preA
		if name == "old-b" {
			prev = preB
		}
		for _, u := range w.evs {
			cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, cd); err != nil {
				w.mu.Unlock()
				t.Fatal(err)
			}
			if siblingHandoverPredicate().Update(ctrlevent.UpdateEvent{ObjectOld: prev, ObjectNew: cd}) {
				t.Errorf("%s: a write of an unchanged definition (resourceVersion %s -> %s) woke the siblings", name, prev.ResourceVersion, cd.ResourceVersion)
			}
			prev = cd
		}
		w.mu.Unlock()
	}
	rvA, rvB := a.cd().ResourceVersion, b.cd().ResourceVersion
	for i := 0; i < 4; i++ {
		_, _ = a.pass()
		_, _ = b.pass()
	}
	if a.cd().ResourceVersion != rvA || b.cd().ResourceVersion != rvB {
		t.Errorf("pruned fields keep the definitions being written: A %s -> %s, B %s -> %s", rvA, a.cd().ResourceVersion, rvB, b.cd().ResourceVersion)
	}
}

// waitFor984 gives the watch a moment to deliver what was written; unlike served() it does not demand a
// version, because a settled definition legitimately writes none.
func (w *watch644) waitFor984(t *testing.T, name string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		n := len(w.evs)
		w.mu.Unlock()
		if n > 0 {
			time.Sleep(500 * time.Millisecond) // let the rest of the burst arrive
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("%s: no version delivered within 10s", name)
}
