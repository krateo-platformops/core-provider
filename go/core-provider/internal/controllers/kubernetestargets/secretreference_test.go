package kubernetestargets

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/targetreason"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/secretreference"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// withRules sets both rules for one test.
func withRules(t *testing.T, namespace, server pullsecret.Mode) {
	t.Helper()
	pullsecret.NamespaceRule.Set(namespace)
	pullsecret.ServerRule.Set(server)
	t.Cleanup(func() {
		pullsecret.NamespaceRule.Set(pullsecret.ModeOff)
		pullsecret.ServerRule.Set(pullsecret.ModeOff)
	})
}

func withMode(t *testing.T, m pullsecret.Mode) {
	t.Helper()
	withRules(t, m, m)
}

// refEnv is a KubernetesTarget of namespace team; its Secret (krateo-system/spoke-kubeconfig) reaches a live server.
func refEnv(t *testing.T, targetNS, authnURL string, annotations map[string]string) (*Reconciler, *record.FakeRecorder, func() *compositiondefinitionsv1alpha1.KubernetesTarget) {
	t.Helper()
	version := versionHandler(`{"major":"1","minor":"36","gitVersion":"v1.36.4"}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/namespaces/kube-system" { // how the target is told from the hub
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"target-uid"}}`))
			return
		}
		version(w, r)
	}))
	t.Cleanup(srv.Close)
	sec := tokenSecret(srv.URL)
	sec.Annotations = annotations
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: targetNS},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{AuthnURL: authnURL,
			KubeconfigRef: rtv1.SecretKeySelector{Name: "spoke-kubeconfig", Namespace: "krateo-system", Key: "kubeconfig"}}}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, sec, hubNamespace()).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).Build()
	rec := record.NewFakeRecorder(10)
	r := &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval, rec: rec, notices: secretreference.NewNotices()}
	key := types.NamespacedName{Namespace: targetNS, Name: "spoke"}
	return r, rec, func() *compositiondefinitionsv1alpha1.KubernetesTarget {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		if err := cl.Get(context.Background(), key, got); err != nil {
			t.Fatal(err)
		}
		return got
	}
}

func TestReconcile_SecretReferencePerMode(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	named := map[string]string{pullsecret.AuthnHostAnnotation: "authn.example"}
	refused := string(targetreason.SecretReferenceRefused.Name)
	for _, tc := range []struct {
		name, targetNS, authnURL string
		annotations              map[string]string
		mode                     pullsecret.Mode
		refused                  string // the reference, "" = none
		conn                     string
		events                   int
	}{
		{"off, kubeconfig elsewhere", "team", "", nil, pullsecret.ModeOff, "", connHealthy, 0},
		{"report, kubeconfig elsewhere", "team", "", nil, pullsecret.ModeReport, "", connHealthy, 1},
		{"on, kubeconfig elsewhere", "team", "", nil, pullsecret.ModeOn, pullsecret.RefKubeconfig, connDown, 0},
		{"on, own kubeconfig", "krateo-system", "", nil, pullsecret.ModeOn, "", connHealthy, 0},
		{"off, authnUrl not named", "krateo-system", "https://authn.example", nil, pullsecret.ModeOff, "", connHealthy, 0},
		{"report, authnUrl not named", "krateo-system", "https://authn.example", nil, pullsecret.ModeReport, "", connHealthy, 1},
		{"report, both", "team", "http://authn.example", named, pullsecret.ModeReport, "", connHealthy, 2},
		{"on, authnUrl not named", "krateo-system", "https://authn.example", nil, pullsecret.ModeOn, pullsecret.RefAuthnURL, connHealthy, 0},
		{"on, authnUrl http", "krateo-system", "http://authn.example", named, pullsecret.ModeOn, pullsecret.RefAuthnURL, connHealthy, 0},
		{"on, authnUrl named", "krateo-system", "https://authn.example", named, pullsecret.ModeOn, "", connHealthy, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withMode(t, tc.mode)
			_, rec, pass := refEnv(t, tc.targetNS, tc.authnURL, tc.annotations)
			var got *compositiondefinitionsv1alpha1.KubernetesTarget
			for i := 0; i < 3; i++ {
				got = pass()
			}
			c := got.Status.GetCondition(rtv1.TypeReady)
			if (string(c.Reason) == refused) != (tc.refused != "") || !strings.Contains(c.Message, tc.refused) || (tc.refused != "" && c.Status != metav1.ConditionFalse) {
				t.Errorf("Ready = %s/%s (%q), want refused reference %q", c.Status, c.Reason, c.Message, tc.refused)
			}
			if tc.refused == "" && string(c.Reason) != targetreason.Available.Name {
				t.Errorf("Ready = %s/%s (%q), want Available", c.Status, c.Reason, c.Message)
			}
			if want := pullsecret.KubeconfigNamespace("krateo-system", tc.targetNS); tc.refused == pullsecret.RefKubeconfig && c.Message != want.Error() {
				t.Errorf("message %q, want the refusal alone: %q", c.Message, want)
			}
			if got.Status.ConnectionStatus != tc.conn {
				t.Errorf("connectionStatus = %q, want %q", got.Status.ConnectionStatus, tc.conn)
			}
			if n := len(rec.Events); n != tc.events {
				t.Fatalf("%d events after three passes, want %d", n, tc.events)
			}
			for len(rec.Events) > 0 {
				if ev := <-rec.Events; !strings.HasPrefix(ev, "Warning "+secretreference.EventReason) {
					t.Errorf("event %q", ev)
				}
			}
		})
	}
}

// A target that breaks both rules, under every combination: the namespace rule stops it, the server rule only takes the
// URL away, and each reports for itself.
func TestReconcile_EveryCombination(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	for _, namespace := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
		for _, server := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
			withRules(t, namespace, server)
			_, rec, pass := refEnv(t, "team", "http://authn.example", nil)
			pass()
			got := pass()
			c := got.Status.GetCondition(rtv1.TypeReady)
			reason, setting, conn := targetreason.Available.Name, "", connHealthy
			if server == pullsecret.ModeOn {
				reason, setting = targetreason.SecretReferenceRefused.Name, pullsecret.ServerRule.Setting
			}
			if namespace == pullsecret.ModeOn {
				reason, setting, conn = targetreason.SecretReferenceRefused.Name, pullsecret.NamespaceRule.Setting, connDown
			}
			at := "namespace=" + string(namespace) + " server=" + string(server)
			if string(c.Reason) != reason || !strings.Contains(c.Message, setting) || got.Status.ConnectionStatus != conn {
				t.Errorf("%s: Ready = %s/%s (%q), %s; want %s by %q, %s", at, c.Status, c.Reason, c.Message, got.Status.ConnectionStatus, reason, setting, conn)
			}
			want := 0
			if namespace == pullsecret.ModeReport {
				want++
			}
			if server == pullsecret.ModeReport && namespace != pullsecret.ModeOn {
				want++
			}
			if n := len(rec.Events); n != want {
				t.Errorf("%s: %d events, want %d", at, n, want)
			}
		}
	}
}

// A target being deleted with copies on it is not released by a refusal: what is on the target cannot be seen.
func TestFinalize_RefusedKubeconfigKeepsTheDeletionWaiting(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	withMode(t, pullsecret.ModeOn)
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "team", Finalizers: []string{deploy.TargetFinalizer}},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{KubeconfigRef: rtv1.SecretKeySelector{Name: "spoke-kubeconfig", Namespace: "krateo-system", Key: "kubeconfig"}}}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, hubNamespace()).WithStatusSubresource(kt).Build()
	if err := cl.Delete(context.Background(), kt); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval, notices: secretreference.NewNotices()}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(kt)}); err != nil {
		t.Fatal(err)
	}
	got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(kt), got); err != nil {
		t.Fatalf("the target was released: %v", err)
	}
	said := ""
	for _, c := range got.Status.Conditions {
		said += c.Message + "\n"
	}
	if !hasFinalizer(got) || !strings.Contains(said, pullsecret.RefKubeconfig+" is refused") {
		t.Errorf("finalizers %v, conditions say %q; want it held and the refusal named", got.Finalizers, said)
	}
}
