package kubernetestargets

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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

// #766. SeedOwnership names what the seed would skip. The target is a real HTTP server, so the dynamic
// client the controller reads with is the production one.

const notFound = `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`

func ownershipTarget(t *testing.T, deploymentLabels string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			_, _ = w.Write([]byte(`{"major":"1","minor":"36","gitVersion":"v1.36.1"}`))
		case "/api/v1/namespaces/kube-system":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"target-uid"}}`))
		case "/apis/apps/v1/namespaces/krateo-system/deployments/ci":
			_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"ci","namespace":"krateo-system","labels":` + deploymentLabels + `}}`))
		case "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings":
			_, _ = w.Write([]byte(`{"apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRoleBindingList","items":[]}`))
		default:
			http.Error(w, notFound, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func probeOwnership(t *testing.T, srv *httptest.Server, withDefinition bool) *compositiondefinitionsv1alpha1.KubernetesTarget {
	t.Helper()
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "krateo-system"},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"}, Key: "kubeconfig"},
		},
	}
	b := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, tokenSecret(srv.URL), hubNamespace()).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{})
	if withDefinition {
		b = b.WithObjects(&compositiondefinitionsv1alpha1.CompositionDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "krateo-system"},
			Spec: compositiondefinitionsv1alpha1.CompositionDefinitionSpec{
				Deploy: &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: "spoke"}},
			},
		})
	}
	cl := b.Build()
	r := &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval,
		inspector: func() (deploy.ChartInspectorCoords, error) {
			return deploy.ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"}, nil
		}}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}}); err != nil {
		t.Fatal(err)
	}
	got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}, got); err != nil {
		t.Fatal(err)
	}
	return got
}

func seedOwnershipCondition(t *testing.T, kt *compositiondefinitionsv1alpha1.KubernetesTarget) rtv1.Condition {
	t.Helper()
	for _, c := range kt.Status.Conditions {
		if c.Type == "SeedOwnership" {
			return c
		}
	}
	t.Fatalf("no SeedOwnership condition in %+v", kt.Status.Conditions)
	return rtv1.Condition{}
}

// An unlabelled chart-inspector object on a target a definition deploys to: SeedObjectsNotOwned, False,
// the message listing it by kind and namespace/name and carrying the adoption command.
func TestSeedOwnership_UnlabelledChartInspectorObjectIsListed_766(t *testing.T) {
	c := seedOwnershipCondition(t, probeOwnership(t, ownershipTarget(t, `{}`), true))
	if c.Status != metav1.ConditionFalse || string(c.Reason) != "SeedObjectsNotOwned" {
		t.Fatalf("SeedOwnership = %s/%s (%q), want False/SeedObjectsNotOwned", c.Status, c.Reason, c.Message)
	}
	if !strings.Contains(c.Message, "Deployment krateo-system/ci") || !strings.Contains(c.Message, "kubectl label") {
		t.Fatalf("message does not list the object and the adoption step: %q", c.Message)
	}
}

// Control: the same object labelled for this hub, SeedObjectsOwned. The hub's id is the UID of the hub's
// kube-system Namespace, hub-uid in this test.
func TestSeedOwnership_LabelledForThisHubIsOwned_766(t *testing.T) {
	c := seedOwnershipCondition(t, probeOwnership(t, ownershipTarget(t, `{"core.krateo.io/seeded-by-hub":"hub-uid"}`), true))
	if c.Status != metav1.ConditionTrue || string(c.Reason) != "SeedObjectsOwned" {
		t.Fatalf("SeedOwnership = %s/%s (%q), want True/SeedObjectsOwned", c.Status, c.Reason, c.Message)
	}
}

// Labelled for another hub is not this hub's.
func TestSeedOwnership_LabelledForAnotherHubIsListed_766(t *testing.T) {
	c := seedOwnershipCondition(t, probeOwnership(t, ownershipTarget(t, `{"core.krateo.io/seeded-by-hub":"other"}`), true))
	if string(c.Reason) != "SeedObjectsNotOwned" {
		t.Fatalf("SeedOwnership = %s/%s, want SeedObjectsNotOwned", c.Status, c.Reason)
	}
}

// A target no definition deploys to has nothing seeded, so a foreign object there is not reported.
func TestSeedOwnership_UnusedTargetIsOwned_766(t *testing.T) {
	c := seedOwnershipCondition(t, probeOwnership(t, ownershipTarget(t, `{}`), false))
	if c.Status != metav1.ConditionTrue || string(c.Reason) != "SeedObjectsOwned" {
		t.Fatalf("SeedOwnership = %s/%s, want True/SeedObjectsOwned", c.Status, c.Reason)
	}
}
