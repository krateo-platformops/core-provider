package kubernetestargets

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// #769: status.clusterID is the target cluster's identity (its kube-system Namespace UID), recorded for
// core-provider's decision about which definitions share a credentials Role. Absent means unknown, so a
// probe that cannot read it must not leave the previous reading behind.
func TestReconcileRecordsTheTargetClusterID(t *testing.T) {
	var nsDenied atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/namespaces/kube-system" {
			if nsDenied.Load() {
				http.Error(w, "nope", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"cluster-uid-7"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"major":"1","minor":"36","gitVersion":"v1.36.4"}`))
	}))
	defer srv.Close()
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "krateo-system"},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"}, Key: "kubeconfig"},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, hubNamespace(), tokenSecret(srv.URL)).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).Build()
	r := &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval}
	nn := types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}
	clusterID := func() string {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: nn}); err != nil {
			t.Fatal(err)
		}
		got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		if err := cl.Get(context.Background(), nn, got); err != nil {
			t.Fatal(err)
		}
		return got.Status.ClusterID
	}

	if got := clusterID(); got != "cluster-uid-7" {
		t.Fatalf("status.clusterID = %q after a probe that read the target's kube-system UID", got)
	}
	// The next probe cannot read it (the same object now answers 403): the old reading is dropped, not kept.
	nsDenied.Store(true)
	if got := clusterID(); got != "" {
		t.Fatalf("status.clusterID = %q after a probe that could not read it: a stale id would name a cluster the target may no longer reach", got)
	}
}
