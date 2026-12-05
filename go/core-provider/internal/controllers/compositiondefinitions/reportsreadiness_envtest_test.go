//go:build envtest

package compositiondefinitions

import (
	"context"
	"testing"

	crdclient "github.com/krateo-platformops/core-provider/internal/tools/crd"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"github.com/krateo-platformops/plumbing/conditions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func readinessLabelOn(t *testing.T, cl client.Client, name string) string {
	t.Helper()
	got := &apiextensionsv1.CustomResourceDefinition{}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: name}, got); err != nil {
		t.Fatal(err)
	}
	return got.Labels[conditions.LabelReportsReadiness]
}

// A composition CRD written by applyCompositionCRD carries krateo.io/reports-readiness on a real
// apiserver: on the CREATE path, on the spoke AND on the hub of a remote definition (two apiservers),
// and, when the CRD already exists without it (created by an older core-provider), on the UPDATE path,
// where the label is the only thing that differs and must still be written.
func TestEnvtest_ReportsReadinessLabelOnCreateSpokeHubAndOnAnExistingCRD(t *testing.T) {
	ctx := context.Background()
	spokeCl, spokeDyn := startAddEnv(t)
	hubCl, hubDyn := startAddEnv(t)
	e := newExternal(spokeCl, spokeDyn)
	e.remote = true
	e.mgmt, e.mgmtDynamic = hubCl, hubDyn

	gvk := schema.GroupVersionKind{Group: compositionGroup, Version: "v1-0-0", Kind: "ReadinessProbe"}
	crd, err := crdutils.GenerateCRD(specSchema("foo"), gvk)
	if err != nil {
		t.Fatal(err)
	}
	cr := definitionOn("v1-0-0", gvk.Kind)
	name := crd.Name

	if _, err := e.applyCompositionCRD(ctx, cr, gvk, crd.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if got := readinessLabelOn(t, spokeCl, name); got != "true" {
		t.Errorf("spoke CRD label = %q, want true", got)
	}
	if got := readinessLabelOn(t, hubCl, name); got != "true" {
		t.Errorf("hub CRD label = %q, want true", got)
	}

	// An older core-provider's CRD: the same CRD with the label removed, on both clusters.
	for _, cl := range []client.Client{spokeCl, hubCl} {
		live := &apiextensionsv1.CustomResourceDefinition{}
		if err := cl.Get(ctx, types.NamespacedName{Name: name}, live); err != nil {
			t.Fatal(err)
		}
		delete(live.Labels, conditions.LabelReportsReadiness)
		live.Labels["owner"] = "an-older-core-provider"
		if err := cl.Update(ctx, live); err != nil {
			t.Fatal(err)
		}
		if got := readinessLabelOn(t, cl, name); got != "" {
			t.Fatalf("control: the label is still there: %q", got)
		}
	}
	gen := func(cl client.Client) int64 {
		live := &apiextensionsv1.CustomResourceDefinition{}
		if err := cl.Get(ctx, types.NamespacedName{Name: name}, live); err != nil {
			t.Fatal(err)
		}
		return live.Generation
	}
	spokeGen, hubGen := gen(spokeCl), gen(hubCl)

	// The next reconcile: the SAME generated CRD, nothing else different.
	if _, err := crdclient.ApplyOrUpdateCRD(ctx, spokeCl, spokeDyn, crd.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.applyCompositionCRD(ctx, cr, gvk, crd.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	for who, cl := range map[string]client.Client{"spoke": spokeCl, "hub": hubCl} {
		if got := readinessLabelOn(t, cl, name); got != "true" {
			t.Errorf("%s: an existing CRD without the label did not get it: %q", who, got)
		}
		live := &apiextensionsv1.CustomResourceDefinition{}
		if err := cl.Get(ctx, types.NamespacedName{Name: name}, live); err != nil {
			t.Fatal(err)
		}
		if live.Labels["owner"] != "an-older-core-provider" {
			t.Errorf("%s: the write dropped a label it does not own: %v", who, live.Labels)
		}
	}
	if gen(spokeCl) != spokeGen || gen(hubCl) != hubGen {
		t.Errorf("a labels-only write changed spec: spoke %d -> %d, hub %d -> %d", spokeGen, gen(spokeCl), hubGen, gen(hubCl))
	}
}
