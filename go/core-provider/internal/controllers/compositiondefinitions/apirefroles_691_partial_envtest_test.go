//go:build envtest

// core-provider#691 follow-up against a real apiserver: snowplow 1.12.82 answers a RESTAction whose
// one stage cannot be enumerated with a 422 that still carries the rows of the stages that can. Those
// rows are granted, nothing already granted is pruned or narrowed while the stage is unresolved, the
// condition and status name the stage by its token, and when snowplow answers 200 the next pass
// converges and prunes.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path) \
//	go test -tags envtest ./internal/controllers/compositiondefinitions/ -run ApiRefPartialReadSet691 -v
package compositiondefinitions

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/restactionrbac"
	"github.com/krateo-platformops/plumbing/labels"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func TestApiRefPartialReadSet691Envtest(t *testing.T) {
	t.Attr("okf-feature", "apiref-rbac-generation")
	oldNS := ManagementNamespace
	t.Cleanup(func() { ManagementNamespace = oldNS })
	e := startStzEnv(t)
	ctx := context.Background()

	var partial atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extras := map[string]any{}
		_ = json.Unmarshal([]byte(r.URL.Query().Get("extras")), &extras)
		ns, _ := extras["compositionNamespace"].(string)
		body := map[string]any{
			"restaction": map[string]string{"name": "ra", "namespace": "krateo-system"},
			"readSet":    []restactionrbac.Resource{{Version: "v1", Resource: "pods", Namespace: ns, Verb: "list"}},
		}
		if partial.Load() {
			body["unresolved"] = []map[string]string{{"stage": "detail", "reason": "unrenderedTemplate", "message": "SNOWPLOW PROSE"}}
			w.WriteHeader(http.StatusUnprocessableEntity)
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	old := SnowplowURL
	SnowplowURL = srv.URL
	t.Cleanup(func() { SnowplowURL = old })

	for _, ns := range []string{"team-a", "team-z"} {
		if err := e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	dyn := dynamic.NewForConfigOrDie(e.cfg.Config)

	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "d"}}
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example/charts/fireworks", Version: "1.0.0"}
	cd.Spec.ApiRef = &compositiondefinitionsv1alpha1.ApiReference{Name: "ra", Namespace: "krateo-system"}
	if err := e.kube.Create(ctx, cd); err != nil {
		t.Fatal(err)
	}
	cd.Status.ApiVersion, cd.Status.Kind, cd.Status.Resource = stzGVK.GroupVersion().String(), stzGVK.Kind, stzGVR.Resource
	cd.SetConditions(rtv1.Available())
	if err := e.kube.Status().Update(ctx, cd); err != nil {
		t.Fatal(err)
	}
	name := deploy.ApiRefRBACName(stzGVR)
	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, Name: "krateo:cdc:fireworksapps-v1-0-0", APIGroup: rbacv1.GroupName}},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}}
	if err := e.kube.Create(ctx, crb); err != nil {
		t.Fatal(err)
	}

	// Pre-existing grants, as an earlier complete pass left them: team-a's Role holds a services rule the
	// partial answer does not mention, and team-z has a Role no composition lives in.
	labelsOf := map[string]string{deploy.ApiRefRBACLabel: name, deploy.ApiRefRBACDefinitionLabel: "d", deploy.ApiRefRBACDefinitionNamespaceLabel: "default"}
	servicesRule := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"get"}}
	for _, ns := range []string{"team-a", "team-z"} {
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labelsOf}, Rules: []rbacv1.PolicyRule{servicesRule}}
		if err := e.kube.Create(ctx, role); err != nil {
			t.Fatal(err)
		}
	}

	mgr, err := ctrl.NewManager(e.cfg.Config, ctrl.Options{Scheme: e.kube.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"},
		// The package's other envtest registers a controller of this name in the same process.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		t.Fatal(err)
	}
	planner := newAPIRefPlanner(dyn, func() *restactionrbac.Client { return restactionrbac.New(srv.URL) })
	kicks := make(chan event.GenericEvent, 8)
	planner.kick = func(k types.NamespacedName) {
		kicks <- event.GenericEvent{Object: &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: k.Namespace, Name: k.Name}}}
	}
	if err := setupApiRefRoles(mgr, dyn, planner, kicks, logging.NewNopLogger()); err != nil {
		t.Fatal(err)
	}
	mctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = mgr.Start(mctx) }()

	roleIn := func(ns string) *rbacv1.Role {
		r := &rbacv1.Role{}
		if err := e.kube.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, r); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			t.Fatal(err)
		}
		return r
	}
	has := func(r *rbacv1.Role, resource string) bool {
		if r == nil {
			return false
		}
		for _, rule := range r.Rules {
			for _, res := range rule.Resources {
				if res == resource {
					return true
				}
			}
		}
		return false
	}

	// snowplow answers 422: one resolved namespaced row (pods in the composition's namespace) and one
	// unresolved stage.
	partial.Store(true)
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(stzGVK)
	u.SetNamespace("team-a")
	u.SetName("c1")
	u.SetLabels(map[string]string{labels.CompositionVersionLabel: stzVersion})
	if err := e.kube.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	eventually691(t, "the resolved row is granted in team-a, beside the pre-existing services rule", func() bool {
		r := roleIn("team-a")
		return has(r, "pods") && has(r, "services")
	})
	// Not pruned, not narrowed: team-z's Role (no composition there) is still present and team-a's
	// services rule is still held. Give a wrongly pruning pass the time it needs to show.
	eventually691(t, "the Roles reconciler applied an add-only plan", func() bool {
		planner.mu.Lock()
		defer planner.mu.Unlock()
		return strings.HasSuffix(planner.applied[types.NamespacedName{Namespace: "default", Name: "d"}].digest, "+additive")
	})
	if roleIn("team-z") == nil {
		t.Fatal("under a 422 team-z's Role was pruned: nothing may be pruned while a stage is unresolved")
	}
	if !has(roleIn("team-a"), "services") {
		t.Fatal("under a 422 team-a's pre-existing rule was narrowed")
	}

	// The definition's pass names the stage by its token and says nothing of snowplow's prose.
	live := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := e.kube.Get(ctx, types.NamespacedName{Namespace: "default", Name: "d"}, live); err != nil {
		t.Fatal(err)
	}
	opts := deploy.DeployOptions{}
	if err := (&external{planner: planner}).planApiRef(ctx, live, stzGVR, &opts); err != nil {
		t.Fatalf("a partial read-set failed the definition's pass: %v", err)
	}
	recordApiRefRBAC(live, nil)
	cond := live.GetCondition(conditionTypeApiRefRBACComplete)
	if cond.Status != metav1.ConditionFalse || cond.Reason != "StageUnresolvable" ||
		!strings.Contains(cond.Message, "detail (unrenderedTemplate)") || strings.Contains(cond.Message, "SNOWPLOW PROSE") {
		t.Errorf("condition = %s/%s %q, want False/StageUnresolvable naming detail (unrenderedTemplate), never snowplow's prose", cond.Status, cond.Reason, cond.Message)
	}
	st := live.Status.ApiRefRBAC
	if st == nil || len(st.UnresolvedStages) != 1 || st.UnresolvedStages[0].Stage != "detail" || st.UnresolvedStages[0].Reason != "unrenderedTemplate" || st.UnresolvedStagesDropped != 0 {
		t.Errorf("status.apiRefRBAC = %+v", st)
	}
	if !opts.ApiRefKeepClusterRules {
		t.Error("with a stage unresolved Deploy must be told to keep the ClusterRole's rules")
	}

	// snowplow answers 200: the next pass converges and prunes.
	partial.Store(false)
	if err := (&external{planner: planner}).planApiRef(ctx, live, stzGVR, &opts); err != nil {
		t.Fatal(err)
	}
	recordApiRefRBAC(live, nil)
	eventually691(t, "after the 200, team-z's Role is pruned and team-a's holds only the resolved row", func() bool {
		a := roleIn("team-a")
		return roleIn("team-z") == nil && has(a, "pods") && !has(a, "services")
	})
	cond = live.GetCondition(conditionTypeApiRefRBACComplete)
	if cond.Status != metav1.ConditionTrue || len(live.Status.ApiRefRBAC.UnresolvedStages) != 0 {
		t.Errorf("after the 200 the condition is %s/%s with stages %v, want True and none", cond.Status, cond.Reason, live.Status.ApiRefRBAC.UnresolvedStages)
	}
}
