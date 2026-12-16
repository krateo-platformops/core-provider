package compositiondefinitions

import (
	"context"
	"sync"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/plumbing/labels"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #955: a migration relabels instances onto the new version, and the new version's controller reads
// the apiRef RESTActions from the first pass. The per-namespace Role of that version (written from the
// instances ON the version, by an asynchronous reconciler) used to arrive ~38 s after the relabel, so
// those passes were Forbidden. At the moment an instance FIRST carries the new version label, the new
// version's Role must already exist in its namespace.
func TestMigrateAndCheck_955_RoleExistsWhenInstanceFirstCarriesTheVersion(t *testing.T) {
	sp := newPlanSnowplow(t)
	withSnowplowURL(t, sp.srv.URL)

	const oldVersion = "v0-9-0"
	cd := planDefinition()
	cd.Status.Managed.Kind = planGVK.Kind
	cd.Status.Managed.VersionInfo = []compositiondefinitionsv1alpha1.VersionDetail{{Version: oldVersion}, {Version: planGVR.Version}}

	owned := func(ns, name string) *unstructured.Unstructured {
		u := planComposition(ns, name)
		u.SetLabels(map[string]string{
			labels.CompositionVersionLabel:             oldVersion,
			deploy.CompositionDefinitionNameLabel:      cd.Name,
			deploy.CompositionDefinitionNamespaceLabel: cd.Namespace,
		})
		return u
	}
	crb := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding",
		"metadata": map[string]any{"name": deploy.ApiRefRBACName(planGVR)},
		"subjects": []any{map[string]any{"kind": "Group", "name": "krateo:cdc:fireworksapps", "apiGroup": "rbac.authorization.k8s.io"}}}}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		planGVR: "FireworksAppList", restActionsGVR: "RESTActionList", roleGVR: "RoleList", roleBindingGVR: "RoleBindingList"},
		restAction(1), crb, owned("tenant-a", "c1"), owned("tenant-b", "c2"))

	// The order of writes, in one log: a Role of the version written into a namespace, and an instance
	// of that namespace given the version's label. (A reactor cannot read through the same fake: its
	// Invokes holds the client's lock.)
	roleName := deploy.ApiRefRBACName(planGVR)
	var mu sync.Mutex
	granted := map[string]bool{}
	var relabelled, missing []string
	for _, verb := range []string{"create", "patch", "update"} {
		dyn.PrependReactor(verb, roleGVR.Resource, func(a clienttesting.Action) (bool, runtime.Object, error) {
			mu.Lock()
			defer mu.Unlock()
			granted[a.GetNamespace()] = true
			return false, nil, nil
		})
	}
	dyn.PrependReactor("update", planGVR.Resource, func(a clienttesting.Action) (bool, runtime.Object, error) {
		u := a.(clienttesting.UpdateAction).GetObject().(*unstructured.Unstructured)
		if u.GetLabels()[labels.CompositionVersionLabel] != planGVR.Version {
			return false, nil, nil
		}
		mu.Lock()
		defer mu.Unlock()
		relabelled = append(relabelled, u.GetNamespace())
		if !granted[u.GetNamespace()] {
			missing = append(missing, u.GetNamespace())
		}
		return false, nil, nil
	})

	e := &external{
		dynamic: dyn,
		kube:    clientfake.NewClientBuilder().WithScheme(scheme885b(t)).Build(),
		planner: plannerFor691(sp, dyn),
	}
	if err := e.migrateAndCheck(context.Background(), cd, planGVR, planGVK, logging.NewNopLogger()); err != nil {
		t.Fatal(err)
	}
	// Calibration: the instances were relabelled, so an empty "missing" is about order, not about no move.
	if len(relabelled) != 2 {
		t.Fatalf("control: %d relabel write(s) seen (%v), want 2", len(relabelled), relabelled)
	}
	if len(missing) != 0 {
		t.Fatalf("instances in %v were given the new version's label before %s existed in their namespace: the new controller's apiRef is Forbidden until the Roles reconciler catches up", missing, roleName)
	}
}
