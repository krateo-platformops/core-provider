//go:build envtest

package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	crdclient "github.com/krateo-platformops/core-provider/internal/tools/crd"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// #880 through provider-runtime's own reconciler on a real apiserver: a composition CRD write that is
// over budget even with every held version released is refused BEFORE any write, as Ready=False/CompositionCRDTooLarge.

// compositionCRDsOf is the composition CRDs whose name contains part.
func compositionCRDsOf(t *testing.T, cl client.Client, part string) []apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	var l apiextensionsv1.CustomResourceDefinitionList
	if err := cl.List(context.Background(), &l); err != nil {
		t.Fatal(err)
	}
	var out []apiextensionsv1.CustomResourceDefinition
	for _, c := range l.Items {
		if c.Spec.Group == compositionGroup && strings.Contains(c.Name, part) {
			out = append(out, c)
		}
	}
	return out
}

func (d *cd644) servedVersions880(crd apiextensionsv1.CustomResourceDefinition) []string {
	var out []string
	for _, v := range crd.Spec.Versions {
		if v.Served {
			out = append(out, v.Name)
		}
	}
	return out
}

// Case 1: a first create whose single generated version is over the budget. Ready says so, and the CRD
// was never written. The passes repeat (the refusal is retried with backoff) and still write nothing.
func TestEnvtest_880_FirstCreateTooLargeWritesNothing(t *testing.T) {
	e := start644(t)
	e.charts.add(t, "hugefirst", "1.0.0", string(bigSchema(1_600_000)))
	d := e.define(t, "hugefirst", "hugefirst", nil)
	for i := 0; i < 3; i++ {
		_, _ = d.pass()
	}
	if got := d.cond("Ready"); got != "False/CompositionCRDTooLarge" {
		t.Fatalf("Ready = %s (%q), want False/CompositionCRDTooLarge", got, d.message("Ready"))
	}
	if m := d.message("Ready"); !strings.Contains(m, "values.schema.json") || !strings.Contains(m, "1400000") {
		t.Errorf("message %q must give the budget and point at the chart's schema", m)
	}
	if got := compositionCRDsOf(t, e.c.cl, "hugefirst"); len(got) != 0 {
		t.Errorf("the CRD was written: %d found (the refusal must come before any write)", len(got))
	}
	// Control: the same definition's chart, small, is created, so the CRD lookup above can see a CRD.
	e.charts.add(t, "smallfirst", "1.0.0", `{"type":"object"}`)
	e.define(t, "smallfirst", "smallfirst", nil).rest(6)
	if got := compositionCRDsOf(t, e.c.cl, "smallfirst"); len(got) != 1 {
		t.Fatalf("control: %d CRDs for the small chart, want 1", len(got))
	}
}

// Case 2: a new version alone over the budget, nothing held. Refused, and the live CRD is untouched
// (same resourceVersion, same served versions); the message names the chart schema, not a holder.
func TestEnvtest_880_NewVersionAloneTooLarge(t *testing.T) {
	e := start644(t)
	d := e.settled(t, "alonebump")
	before := compositionCRDsOf(t, e.c.cl, "alonebump")
	if len(before) != 1 {
		t.Fatalf("setup: %d CRDs", len(before))
	}
	d.bump("2.0.0", string(bigSchema(1_600_000)))
	for i := 0; i < 3; i++ {
		_, _ = d.pass()
	}
	if got := d.cond("Ready"); got != "False/CompositionCRDTooLarge" {
		t.Fatalf("Ready = %s (%q), want False/CompositionCRDTooLarge", got, d.message("Ready"))
	}
	m := d.message("Ready")
	if !strings.Contains(m, "values.schema.json") || strings.Contains(m, "held by") {
		t.Errorf("message %q must name the chart's schema, not a holder", m)
	}
	// Refused BEFORE the write: the measure said so, not the apiserver (which would also leave the CRD alone).
	if !strings.Contains(m, "by itself") || strings.Contains(m, "refused by the apiserver") {
		t.Errorf("message %q must be the pre-write refusal, not the apiserver's", m)
	}
	after := compositionCRDsOf(t, e.c.cl, "alonebump")
	if len(after) != 1 || after[0].ResourceVersion != before[0].ResourceVersion {
		t.Errorf("the live CRD changed: resourceVersion %s -> %v", before[0].ResourceVersion, after)
	}
	if got := fmt.Sprint(d.servedVersions880(after[0])); got != fmt.Sprint(d.servedVersions880(before[0])) {
		t.Errorf("served versions %s -> %s", d.servedVersions880(before[0]), got)
	}
}

// Case 3: own + new over the budget, the new one alone fits, nothing holds own. Refused with the new
// reason, the message says the transitional write is too large, and own is still served.
func TestEnvtest_880_OwnPlusNewTooLargeNewAloneFits(t *testing.T) {
	e := start644(t)
	e.charts.add(t, "transit", "1.0.0", string(bigSchema(750_000)))
	d := e.define(t, "transit", "transit", nil)
	d.rest(6)
	before := compositionCRDsOf(t, e.c.cl, "transit")
	if len(before) != 1 {
		t.Fatalf("setup: %d CRDs", len(before))
	}
	d.bump("2.0.0", string(bigSchema(750_000)))
	for i := 0; i < 3; i++ {
		_, _ = d.pass()
	}
	if got := d.cond("Ready"); got != "False/CompositionCRDTooLarge" {
		t.Fatalf("Ready = %s (%q), want False/CompositionCRDTooLarge", got, d.message("Ready"))
	}
	if m := d.message("Ready"); !strings.Contains(m, "transitional") || strings.Contains(m, "held by") {
		t.Errorf("message %q must say the transitional write is too large and name no holder", m)
	}
	after := compositionCRDsOf(t, e.c.cl, "transit")
	if len(after) != 1 || after[0].ResourceVersion != before[0].ResourceVersion {
		t.Fatalf("the live CRD changed: %s -> %v", before[0].ResourceVersion, after)
	}
	if got := fmt.Sprint(d.servedVersions880(after[0])); got != "[v1-0-0]" {
		t.Errorf("own must still be served alone, got %s", got)
	}
	// The refusal clears when the schema shrinks (the same definition, a small new version is added).
	d.bump("3.0.0", `{"type":"object"}`)
	d.rest(8)
	if got := d.cond("Ready"); got != "True/Available" {
		t.Errorf("after a small chart version: Ready = %s (%q)", got, d.message("Ready"))
	}
}

// Case 5, against a real apiserver: a write that gets through the measure and is refused as too large
// is a 500 whose Status message is etcd's text, which crdWriteRejectedAsTooLarge maps. Three ~600 KB versions are the krateo-057
// wedge: two are accepted, the third is refused by etcd.
func TestEnvtest_880_ApiserverTooLargeIsMapped(t *testing.T) {
	cl, dyn := startAddEnv(t)
	ctx := context.Background()
	gen := func(v string) *apiextensionsv1.CustomResourceDefinition {
		c, err := crdutils.GenerateCRD(bigSchema(600000), schema.GroupVersionKind{Group: compositionGroup, Version: v, Kind: "Typed413"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	first := gen("v1-0-0")
	t.Cleanup(func() { _ = cl.Delete(context.Background(), first) })
	for _, v := range []string{"v1-0-0", "v2-0-0"} {
		if _, err := crdclient.ApplyOrUpdateCRD(ctx, cl, dyn, gen(v)); err != nil {
			t.Fatal(err)
		}
	}
	gvr, err := crdclient.ApplyOrUpdateCRDDropping(ctx, cl, dyn, gen("v3-0-0"), nil)
	if err == nil {
		t.Fatal("control: the third version must be refused")
	}
	var st apierrors.APIStatus
	if !errors.As(err, &st) || st.Status().Code != 500 || st.Status().Message != etcdRequestTooLarge {
		t.Fatalf("premise: the apiserver's refusal is a bare 500 with etcd's text, got %v", err)
	}
	r, ok := crdWriteRejectedAsTooLarge(fmt.Errorf("error applying or updating CRD: %w", err), gvr, []string{"v1-0-0", "v2-0-0", "v3-0-0"})
	if !ok || r.kind != crdTooLargeRejected {
		t.Fatalf("not mapped: %v", err)
	}
}

// The new version ALONE over the budget is decided before any holder or grace (#880): no release makes it fit.
// A held v2-0-0 would otherwise answer ServedVersionRefused ("the add proceeds once they are released", which is
// false), and a vacated one a grace wait that only delays the refusal.
func TestEnvtest_880_AloneOverBudgetBeatsHeldAndGrace(t *testing.T) {
	cl, dyn := startAddEnv(t)
	ctx := context.Background()
	oversized := func(field string) []byte {
		if field == "baz" { // the v3-0-0 the add brings
			return bigSchema(1_600_000)
		}
		return specSchema(field)
	}
	e, cr, crdV3, crdName, release := heldAddFixture(t, ctx, cl, dyn, oversized)
	gvkV3 := schema.GroupVersionKind{Group: compositionGroup, Version: "v3-0-0", Kind: cr.Status.Kind}
	_, gen0 := servedOf(t, cl, crdName)

	wantAlone := func(when string, err error) {
		t.Helper()
		if _, held := asServedVersionAddTooLarge(err); held {
			t.Fatalf("%s: answered ServedVersionRefused for a version no release can make fit: %v", when, err)
		}
		if _, waits := asServedVersionAddWaits(err); waits {
			t.Fatalf("%s: waited for a grace instead of refusing the oversized version: %v", when, err)
		}
		r, ok := asCompositionCRDTooLarge(err)
		if !ok || r.kind != crdTooLargeAlone {
			t.Fatalf("%s: returned %v, want the alone refusal", when, err)
		}
		if served, gen := servedOf(t, cl, crdName); fmt.Sprint(served) != "[v1-0-0 v2-0-0]" || gen != gen0 {
			t.Fatalf("%s: a refused add wrote the CRD: served=%v generation %d -> %d", when, served, gen0, gen)
		}
	}

	// v2-0-0 is held by the deployed release.
	_, err := e.applyCompositionCRD(ctx, cr, gvkV3, crdV3.DeepCopy())
	wantAlone("held version", err)

	// The holder lets go: v2-0-0 is vacated and would start a grace.
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: fmt.Sprintf("sh.helm.release.v1.%s.v3", release)}}
	if err := cl.Delete(ctx, sec); err != nil {
		t.Fatal(err)
	}
	_, err = e.applyCompositionCRD(ctx, cr, gvkV3, crdV3.DeepCopy())
	wantAlone("version in grace", err)
	if len(cr.Status.ServedVersionsPendingPrune) != 0 {
		t.Errorf("a refusal that precedes the grace must not start its clock: %+v", cr.Status.ServedVersionsPendingPrune)
	}
}

// A held version, and own + new over the budget even once it is released (the new version alone fits): the
// answer is CompositionCRDTooLarge (transitional), NOT ServedVersionRefused, whose promise ("the add proceeds
// once they are released") would be false. The held version is only measured out, never dropped.
func TestEnvtest_880_HeldPresentButOwnPlusNewOverBudgetIsTransitional(t *testing.T) {
	cl, dyn := startAddEnv(t)
	ctx := context.Background()
	sized := func(field string) []byte {
		switch field {
		case "foo", "baz": // own v1-0-0 and the new v3-0-0
			return bigSchema(750_000)
		}
		return specSchema(field) // the held v2-0-0
	}
	e, cr, crdV3, crdName, _ := heldAddFixture(t, ctx, cl, dyn, sized)
	gvkV3 := schema.GroupVersionKind{Group: compositionGroup, Version: "v3-0-0", Kind: cr.Status.Kind}
	_, gen0 := servedOf(t, cl, crdName)
	_, err := e.applyCompositionCRD(ctx, cr, gvkV3, crdV3.DeepCopy())
	if _, held := asServedVersionAddTooLarge(err); held {
		t.Fatalf("answered ServedVersionRefused though releasing the holder cannot make the add fit: %v", err)
	}
	r, ok := asCompositionCRDTooLarge(err)
	if !ok || r.kind != crdTooLargeTransitional {
		t.Fatalf("returned %v, want the transitional refusal", err)
	}
	if fmt.Sprint(r.released) != "[v2-0-0]" || !strings.Contains(r.Error(), "v2-0-0") {
		t.Errorf("released = %v, message %q: want the held v2-0-0 named as not helping", r.released, r.Error())
	}
	if served, gen := servedOf(t, cl, crdName); fmt.Sprint(served) != "[v1-0-0 v2-0-0]" || gen != gen0 {
		t.Errorf("the held version was dropped or the CRD written: served=%v generation %d -> %d", served, gen0, gen)
	}
}

// A version waiting out its grace AND own + new over the budget: the wait could never lead to the add, so the
// answer is the transitional refusal at once, with no wait and no grace clock started.
func TestEnvtest_880_GraceWaitingButOwnPlusNewOverBudgetIsTransitional(t *testing.T) {
	cl, dyn := startAddEnv(t)
	ctx := context.Background()
	sized := func(field string) []byte {
		switch field {
		case "foo", "baz": // own v1-0-0 and the new v3-0-0
			return bigSchema(750_000)
		}
		return specSchema(field) // v2-0-0, vacated once the holder lets go
	}
	e, cr, crdV3, crdName, release := heldAddFixture(t, ctx, cl, dyn, sized)
	gvkV3 := schema.GroupVersionKind{Group: compositionGroup, Version: "v3-0-0", Kind: cr.Status.Kind}
	_, gen0 := servedOf(t, cl, crdName)
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: fmt.Sprintf("sh.helm.release.v1.%s.v3", release)}}
	if err := cl.Delete(ctx, sec); err != nil {
		t.Fatal(err)
	}
	_, err := e.applyCompositionCRD(ctx, cr, gvkV3, crdV3.DeepCopy())
	if _, waits := asServedVersionAddWaits(err); waits {
		t.Fatalf("waited for a grace that cannot lead to the add: %v", err)
	}
	r, ok := asCompositionCRDTooLarge(err)
	if !ok || r.kind != crdTooLargeTransitional {
		t.Fatalf("returned %v, want the transitional refusal", err)
	}
	if len(cr.Status.ServedVersionsPendingPrune) != 0 {
		t.Errorf("a refusal that precedes the grace must not start its clock: %+v", cr.Status.ServedVersionsPendingPrune)
	}
	if served, gen := servedOf(t, cl, crdName); fmt.Sprint(served) != "[v1-0-0 v2-0-0]" || gen != gen0 {
		t.Errorf("the CRD was written: served=%v generation %d -> %d", served, gen0, gen)
	}
}
