package kubernetestargets

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// #766. A scan that cannot run is SeedOwnershipUnknown, and the verdict of an earlier probe does not
// survive it: a stale False or True would report what was recorded, not what is on the target.
func TestSeedOwnership_UnreadableTargetIsUnknownAndNoEarlierVerdictSurvives_766(t *testing.T) {
	var failing atomic.Bool
	var labels atomic.Value
	labels.Store(`{}`) // unlabelled: the first verdict is False
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			_, _ = w.Write([]byte(`{"major":"1","minor":"36","gitVersion":"v1.36.1"}`))
		case "/api/v1/namespaces/kube-system":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"target-uid"}}`))
		case "/apis/apps/v1/namespaces/krateo-system/deployments/ci":
			if failing.Load() {
				http.Error(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"InternalError","code":500}`, http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"ci","namespace":"krateo-system","labels":` + labels.Load().(string) + `}}`))
		case "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings":
			_, _ = w.Write([]byte(`{"apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRoleBindingList","items":[]}`))
		default:
			http.Error(w, notFound, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "krateo-system"},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"}, Key: "kubeconfig"},
		},
	}
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "krateo-system"},
		Spec: compositiondefinitionsv1alpha1.CompositionDefinitionSpec{
			Deploy: &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: "spoke"}},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, cd, tokenSecret(srv.URL), hubNamespace()).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).Build()
	r := &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval,
		inspector: func() (deploy.ChartInspectorCoords, error) {
			return deploy.ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"}, nil
		}}
	probe := func() rtv1.Condition {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}}); err != nil {
			t.Fatal(err)
		}
		got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}, got); err != nil {
			t.Fatal(err)
		}
		return seedOwnershipCondition(t, got)
	}

	if c := probe(); string(c.Reason) != "SeedObjectsNotOwned" {
		t.Fatalf("control: first verdict = %s/%s, want SeedObjectsNotOwned", c.Status, c.Reason)
	}
	failing.Store(true)
	c := probe()
	if c.Status != metav1.ConditionUnknown || string(c.Reason) != "SeedOwnershipUnknown" {
		t.Fatalf("unreadable target: SeedOwnership = %s/%s (%q), want Unknown/SeedOwnershipUnknown", c.Status, c.Reason, c.Message)
	}
	if !strings.Contains(c.Message, "cannot read the target's seeded objects") {
		t.Fatalf("the message does not say which step failed: %q", c.Message)
	}

	// The same from a True verdict: recover, label for this hub, then fail again.
	failing.Store(false)
	labels.Store(`{"core.krateo.io/seeded-by-hub":"hub-uid"}`)
	if c := probe(); string(c.Reason) != "SeedObjectsOwned" {
		t.Fatalf("control: recovered verdict = %s/%s, want SeedObjectsOwned", c.Status, c.Reason)
	}
	failing.Store(true)
	if c := probe(); string(c.Reason) != "SeedOwnershipUnknown" {
		t.Fatalf("a True verdict survived an unreadable target: %s/%s", c.Status, c.Reason)
	}
}
