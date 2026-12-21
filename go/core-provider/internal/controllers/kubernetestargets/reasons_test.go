package kubernetestargets

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// probeCase drives the reconciler against a real HTTP server standing in for the target's API, so
// the error shapes the reason is chosen from (a StatusError for 401/403, a transport error for a
// refused connection) are the ones client-go really produces, not ones the test constructs.
type probeCase struct {
	name string
	// handler serves the target's /version; nil means no server is started.
	handler http.HandlerFunc
	// closed starts the server and closes it before the probe: a refused connection.
	closed bool
	// targetUID is the UID of the target's kube-system Namespace; "" means "target-uid".
	targetUID string
	// nsStatus, when non-zero, is the HTTP status the target answers the kube-system read with.
	nsStatus int
	// secret builds the credential Secret given the server URL; nil means no Secret exists.
	secret func(url string) *corev1.Secret

	wantReason  string
	wantStatus  metav1.ConditionStatus
	wantConn    string
	wantVersion string
	wantRequeue time.Duration
}

const hubUID = "hub-uid"

// hubNamespace is the hub's kube-system Namespace, whose UID is the hub's id.
func hubNamespace() *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: hubUID}}
}

func secretWith(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke-kubeconfig", Namespace: "krateo-system"},
		Data:       data,
	}
}

func tokenSecret(url string) *corev1.Secret {
	return secretWith(map[string][]byte{"token": []byte("t"), "server": []byte(url)})
}

func versionHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

func statusHandler(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { http.Error(w, "nope", code) }
}

func TestReconcile_ReasonTable(t *testing.T) {
	t.Attr("okf-feature", "target-probe")
	down := func(c probeCase, reason string) probeCase {
		c.wantReason, c.wantStatus, c.wantConn, c.wantRequeue = reason, metav1.ConditionFalse, connDown, downRetryInterval
		return c
	}
	healthy := func(c probeCase, reason string, status metav1.ConditionStatus, ver string) probeCase {
		c.wantReason, c.wantStatus, c.wantConn, c.wantVersion, c.wantRequeue = reason, status, connHealthy, ver, defaultPollInterval
		return c
	}
	cases := []probeCase{
		down(probeCase{name: "missing Secret"}, "CredentialsUnreadable"),
		down(probeCase{name: "no kubeconfig key and no token+server", secret: func(string) *corev1.Secret {
			return secretWith(map[string][]byte{"other": []byte("x")})
		}}, "CredentialsUnreadable"),
		down(probeCase{name: "kubeconfig does not parse", secret: func(string) *corev1.Secret {
			return secretWith(map[string][]byte{"kubeconfig": []byte("::: not a kubeconfig :::")})
		}}, "CredentialsUnreadable"),
		down(probeCase{name: "401", handler: statusHandler(http.StatusUnauthorized), secret: tokenSecret}, "AuthFailed"),
		down(probeCase{name: "403", handler: statusHandler(http.StatusForbidden), secret: tokenSecret}, "AuthFailed"),
		down(probeCase{name: "dial error", handler: versionHandler("{}"), closed: true, secret: tokenSecret}, "Unreachable"),
		down(probeCase{name: "5xx", handler: statusHandler(http.StatusServiceUnavailable), secret: tokenSecret}, "Unreachable"),
		healthy(probeCase{name: "v1.35.2 is below the floor", secret: tokenSecret,
			handler: versionHandler(`{"major":"1","minor":"35","gitVersion":"v1.35.2"}`)},
			"VersionTooOld", metav1.ConditionFalse, "v1.35.2"),
		healthy(probeCase{name: "GKE v1.36.4-gke.2377000 meets the floor", secret: tokenSecret,
			handler: versionHandler(`{"major":"1","minor":"36","gitVersion":"v1.36.4-gke.2377000"}`)},
			"Available", metav1.ConditionTrue, "v1.36.4-gke.2377000"),
		healthy(probeCase{name: "minor 36+ is parsed when GitVersion is not legible", secret: tokenSecret,
			handler: versionHandler(`{"major":"1","minor":"36+","gitVersion":"custom-build"}`)},
			"Available", metav1.ConditionTrue, "custom-build"),
		healthy(probeCase{name: "minor 35+ is parsed and is too old", secret: tokenSecret,
			handler: versionHandler(`{"major":"1","minor":"35+","gitVersion":"custom-build"}`)},
			"VersionTooOld", metav1.ConditionFalse, "custom-build"),
		// Not judged: an unparseable version must not read TooOld.
		// #766: the target's kube-system UID is the hub's.
		healthy(probeCase{name: "target is the hub cluster", secret: tokenSecret, targetUID: hubUID,
			handler: versionHandler(`{"major":"1","minor":"36","gitVersion":"v1.36.4"}`)},
			"TargetIsHub", metav1.ConditionFalse, "v1.36.4"),
		down(probeCase{name: "kube-system unreadable on the target", secret: tokenSecret, nsStatus: http.StatusForbidden, wantVersion: "v1.36.4",
			handler: versionHandler(`{"major":"1","minor":"36","gitVersion":"v1.36.4"}`)}, "AuthFailed"),
		healthy(probeCase{name: "unparseable version is Available", secret: tokenSecret,
			handler: versionHandler(`{"major":"","minor":"","gitVersion":"weird"}`)},
			"Available", metav1.ConditionTrue, "weird"),
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url := "https://127.0.0.1:1"
			if tc.handler != nil {
				uid := tc.targetUID
				if uid == "" {
					uid = "target-uid"
				}
				inner := tc.handler
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/v1/namespaces/kube-system" {
						if tc.nsStatus != 0 {
							http.Error(w, "nope", tc.nsStatus)
							return
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"` + uid + `"}}`))
						return
					}
					inner(w, r)
				}))
				url = srv.URL
				if tc.closed {
					srv.Close()
				} else {
					defer srv.Close()
				}
			}
			kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "krateo-system"},
				Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
					KubeconfigRef: rtv1.SecretKeySelector{
						Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"},
						Key:       "kubeconfig",
					},
				},
			}
			b := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, hubNamespace()).
				WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{})
			if tc.secret != nil {
				b = b.WithObjects(tc.secret(url))
			}
			cl := b.Build()
			r := &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval}
			res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}})
			if err != nil {
				t.Fatalf("Reconcile returned error: %v", err)
			}
			if res.RequeueAfter != tc.wantRequeue {
				t.Errorf("requeue = %v, want %v", res.RequeueAfter, tc.wantRequeue)
			}
			got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}, got); err != nil {
				t.Fatal(err)
			}
			c := got.Status.GetCondition(rtv1.TypeReady)
			if string(c.Reason) != tc.wantReason || c.Status != tc.wantStatus {
				t.Errorf("Ready = %s/%s (%q), want %s/%s", c.Status, c.Reason, c.Message, tc.wantStatus, tc.wantReason)
			}
			if got.Status.ConnectionStatus != tc.wantConn {
				t.Errorf("connectionStatus = %q, want %q", got.Status.ConnectionStatus, tc.wantConn)
			}
			if got.Status.Version != tc.wantVersion {
				t.Errorf("version = %q, want %q", got.Status.Version, tc.wantVersion)
			}
			if tc.wantReason != "Available" && strings.TrimSpace(c.Message) == "" {
				t.Errorf("a non-Available reason must carry the underlying detail in its message")
			}
		})
	}
}
