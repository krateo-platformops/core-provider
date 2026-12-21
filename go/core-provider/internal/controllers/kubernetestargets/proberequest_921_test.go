package kubernetestargets

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/targetreason"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// #921: status.lastProbeRequest echoes the annotation core.krateo.io/probe-requested-at as the
// reconcile that probed read it, in the same write as lastProbeTime, on every probe outcome.

func probeTarget(annotations map[string]string) *compositiondefinitionsv1alpha1.KubernetesTarget {
	return &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "krateo-system", Annotations: annotations},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"}, Key: "kubeconfig"},
		},
	}
}

func recordedEcho(t *testing.T, kt *compositiondefinitionsv1alpha1.KubernetesTarget, reason targetreason.Reason) *compositiondefinitionsv1alpha1.KubernetesTarget {
	t.Helper()
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).Build()
	r := &Reconciler{client: cl, log: logging.NewNopLogger(), poll: defaultPollInterval}
	if _, err := r.record(context.Background(), kt, reason, "m", nil, ""); err != nil {
		t.Fatal(err)
	}
	got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: kt.Namespace, Name: kt.Name}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.LastProbeTime == nil {
		t.Fatal("control: lastProbeTime was not written by the same record() call")
	}
	return got
}

func TestRecordEchoesTheProbeRequest(t *testing.T) {
	t.Attr("okf-feature", "target-probe")
	// The second token is not a timestamp: the echo is the annotation's value verbatim, never parsed.
	for _, token := range []string{"2026-12-14T10:00:00Z", "click-7f3a/needs verbatim"} {
		// Available and two failure reasons: one Healthy outcome, two Down.
		for _, reason := range []targetreason.Reason{targetreason.Available, targetreason.CredentialsUnreadable, targetreason.Unreachable} {
			got := recordedEcho(t, probeTarget(map[string]string{ProbeRequestedAtAnnotation: token}), reason)
			if got.Status.LastProbeRequest != token {
				t.Errorf("reason %s: status.lastProbeRequest = %q, want %q", reason.Name, got.Status.LastProbeRequest, token)
			}
		}
	}
}

func TestRecordClearsTheEchoWhenTheAnnotationIsAbsent(t *testing.T) {
	for _, reason := range []targetreason.Reason{targetreason.Available, targetreason.Unreachable} {
		kt := probeTarget(nil)
		kt.Status.LastProbeRequest = "left-by-an-earlier-probe"
		got := recordedEcho(t, kt, reason)
		if got.Status.LastProbeRequest != "" {
			t.Errorf("reason %s: status.lastProbeRequest = %q, want it cleared when the annotation is absent", reason.Name, got.Status.LastProbeRequest)
		}
	}
}

// Through Reconcile, against a reachable target and against a missing kubeconfig, the echo is the
// annotation of the object that reconcile fetched.
func TestReconcileEchoesTheProbeRequest(t *testing.T) {
	t.Attr("okf-feature", "target-probe")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/namespaces/kube-system" {
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"cluster-uid-7"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"major":"1","minor":"36","gitVersion":"v1.36.4"}`))
	}))
	defer srv.Close()
	run := func(secretPresent bool) *compositiondefinitionsv1alpha1.KubernetesTarget {
		kt := probeTarget(map[string]string{ProbeRequestedAtAnnotation: "tok-921"})
		b := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, hubNamespace()).
			WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{})
		if secretPresent {
			b = b.WithObjects(tokenSecret(srv.URL))
		}
		cl := b.Build()
		r := &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval}
		nn := types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: nn}); err != nil {
			t.Fatal(err)
		}
		got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		if err := cl.Get(context.Background(), nn, got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	ok := run(true)
	if ok.Status.ConnectionStatus != connHealthy {
		t.Fatalf("control: the reachable target is %q, not Healthy", ok.Status.ConnectionStatus)
	}
	if ok.Status.LastProbeRequest != "tok-921" {
		t.Errorf("healthy: status.lastProbeRequest = %q, want tok-921", ok.Status.LastProbeRequest)
	}
	down := run(false)
	if down.Status.ConnectionStatus != connDown {
		t.Fatalf("control: the target with no kubeconfig is %q, not Down", down.Status.ConnectionStatus)
	}
	if down.Status.LastProbeRequest != "tok-921" {
		t.Errorf("down: status.lastProbeRequest = %q, want tok-921", down.Status.LastProbeRequest)
	}
}
