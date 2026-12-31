//go:build envtest

package compositiondefinitions

import (
	"context"
	"slices"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// #1125: a composition used the older version in between, so its grace starts again when the composition is moved.
// Both readers of the clock are asked: the prune at the end of an update, and the plan that adds the next version.
func TestEnvtest_1125_GraceStartsAgainAfterAFallback(t *testing.T) {
	cl, dyn := startAddEnv(t)
	ctx := context.Background()
	cur, gvrV1, gvrV2, crdName := buildTwoVersionCRD(t, ctx, cl, dyn)
	e := newExternal(cl, dyn)
	cr := definitionOn("v2-0-0", cur.Kind)
	cr.Status.Managed.VersionInfo = []compositiondefinitionsv1alpha1.VersionDetail{{Version: "v1-0-0"}, {Version: "v2-0-0"}}
	// The clock of the first vacating, long over, beside one of a version this pass moves nothing from.
	over := metav1.NewTime(time.Now().Add(-2 * servedVersionPruneGrace).Truncate(time.Second))
	cr.Status.ServedVersionsPendingPrune = []compositiondefinitionsv1alpha1.PendingPrune{{Version: "v1-0-0", EligibleSince: over}}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: cur.Group, Version: "v1-0-0", Kind: cur.Kind})
	u.SetNamespace("default")
	u.SetName("fell-back")
	u.SetLabels(map[string]string{deploy.CompositionVersionLabel: "v1-0-0",
		deploy.CompositionDefinitionNameLabel: cr.Name, deploy.CompositionDefinitionNamespaceLabel: cr.Namespace})
	if _, err := dyn.Resource(gvrV1).Namespace("default").Create(ctx, u, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := e.migrateAndCheck(ctx, cr, gvrV2, cur, logging.NewNopLogger()); err != nil {
		t.Fatal(err)
	}
	moved, err := dyn.Resource(gvrV2).Namespace("default").Get(ctx, "fell-back", metav1.GetOptions{})
	if err != nil || moved.GetLabels()[deploy.CompositionVersionLabel] != "v2-0-0" {
		t.Fatalf("control: the composition was not moved: %v %v", moved.GetLabels(), err)
	}

	// The reader that adds the next version waits for the new clock.
	next, err := generation.GenerateCRD(specSchema("baz"), schema.GroupVersionKind{Group: cur.Group, Version: "v3-0-0", Kind: cur.Kind})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := e.planServedVersionAdd(ctx, cr.DeepCopy(), schema.GroupVersionKind{Group: cur.Group, Version: "v3-0-0", Kind: cur.Kind}, next)
	if err != nil {
		t.Fatal(err)
	}
	if plan.wait == nil || !slices.Equal(plan.wait.waiting, []string{"v1-0-0"}) || time.Until(plan.wait.dueAt) < servedVersionPruneGrace-time.Minute {
		t.Errorf("adding the next version does not wait for the new grace: wait=%v drop=%v", plan.wait, plan.drop)
	}

	// The prune of the same update leaves the version and records the new start.
	if _, err := e.pruneStaleServedVersions(ctx, cr, cur, gvrV2); err != nil {
		t.Fatal(err)
	}
	if served, _ := servedOf(t, cl, crdName); !slices.Contains(served, "v1-0-0") {
		t.Fatalf("v1-0-0 was removed right after its last composition left it: served %v", served)
	}
	rec := cr.Status.ServedVersionsPendingPrune
	if len(rec) != 1 || rec[0].Version != "v1-0-0" || time.Since(rec[0].EligibleSince.Time) > time.Minute {
		t.Fatalf("the clock did not start again: %v", rec)
	}

	// A pass that moves nothing leaves the clock alone, and once it is over the version goes.
	cr.Status.ServedVersionsPendingPrune[0].EligibleSince = over
	if err := e.migrateAndCheck(ctx, cr, gvrV2, cur, logging.NewNopLogger()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pruneStaleServedVersions(ctx, cr, cur, gvrV2); err != nil {
		t.Fatal(err)
	}
	if served, _ := servedOf(t, cl, crdName); slices.Contains(served, "v1-0-0") {
		t.Errorf("v1-0-0 is still served after its grace: %v", served)
	}
}
