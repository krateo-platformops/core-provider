package clusterkube

import (
	"context"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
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

func tokenForm(ns string, annotations map[string]string) *corev1.Secret {
	s := kubeconfigSecret("")
	s.Namespace, s.Annotations = ns, annotations
	s.Data = map[string][]byte{"token": []byte("t"), "server": []byte("https://127.0.0.1:1")}
	return s
}

// The kubeconfig Secret must be in the KubernetesTarget's own namespace. A refusal is the same whether the
// Secret exists or not.
func TestRemote_KubeconfigNamespacePerMode(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	for _, tc := range []struct {
		mode    pullsecret.Mode
		own     bool
		refused bool
	}{
		{pullsecret.ModeOff, false, false}, {pullsecret.ModeReport, false, false},
		{pullsecret.ModeOn, false, true}, {pullsecret.ModeOn, true, false},
	} {
		withMode(t, tc.mode)
		ns, kt := secretNS, kubernetesTarget()
		if tc.own {
			ns, kt.Spec.KubeconfigRef.Namespace = targetNS, targetNS
		}
		clients, err := Remote(context.Background(), newFakeClient(kt, tokenForm(ns, nil)).Build(), targetNS, remoteDeploy())
		if refused := pullsecret.AsRefusal(err) != nil; refused != tc.refused || (clients != nil) == tc.refused {
			t.Errorf("mode %s, own namespace %v: err = %v, want refused %v", tc.mode, tc.own, err, tc.refused)
		}
		if tc.refused {
			_, missing := Remote(context.Background(), newFakeClient([]runtime.Object{kt}...).Build(), targetNS, remoteDeploy())
			if missing == nil || missing.Error() != err.Error() {
				t.Errorf("a missing Secret says %v, an existing one %v; want the same", missing, err)
			}
			if !strings.Contains(err.Error(), "KubernetesTarget "+targetName+": ") {
				t.Errorf("the refusal %q does not name the target", err)
			}
		}
	}
}

// A refused authnUrl is not used; the clients of the target are there all the same.
func TestRemote_AuthnURLPerMode(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	named := map[string]string{pullsecret.AuthnHostAnnotation: "authn.example"}
	for _, tc := range []struct {
		mode        pullsecret.Mode
		url         string
		annotations map[string]string
		refused     bool
		used        string
	}{
		{pullsecret.ModeOff, "http://authn.example", nil, true, "http://authn.example"},
		{pullsecret.ModeReport, "https://authn.example", nil, true, "https://authn.example"},
		{pullsecret.ModeOn, "https://authn.example", nil, true, ""},
		{pullsecret.ModeOn, "http://authn.example", named, true, ""},
		{pullsecret.ModeOn, "https://authn.example", named, false, "https://authn.example"},
		{pullsecret.ModeOn, "", nil, false, ""},
	} {
		withMode(t, tc.mode)
		kt := kubernetesTarget()
		kt.Spec.KubeconfigRef.Namespace, kt.Spec.AuthnURL = targetNS, tc.url
		clients, err := Remote(context.Background(), newFakeClient(kt, tokenForm(targetNS, tc.annotations)).Build(), targetNS, remoteDeploy())
		if err != nil {
			t.Fatal(err)
		}
		if (clients.AuthnURLRefusal != nil) != tc.refused || clients.AuthnURL != tc.used {
			t.Errorf("mode %s, url %q: refusal %v, AuthnURL %q; want refused %v, %q", tc.mode, tc.url, clients.AuthnURLRefusal, clients.AuthnURL, tc.refused, tc.used)
		}
	}
}

// kubeconfigRef and authnUrl under every combination: each follows its own setting only.
func TestRemote_EveryCombination(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	for _, namespace := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
		for _, server := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
			for _, ns := range []string{targetNS, secretNS} {
				withRules(t, namespace, server)
				kt := kubernetesTarget()
				kt.Spec.KubeconfigRef.Namespace, kt.Spec.AuthnURL = ns, "http://authn.example" // breaks the server rule
				clients, err := Remote(context.Background(), newFakeClient(kt, tokenForm(ns, nil)).Build(), targetNS, remoteDeploy())
				at := "namespace=" + string(namespace) + " server=" + string(server) + ", Secret in " + ns
				if ns == secretNS && namespace == pullsecret.ModeOn {
					if r := pullsecret.AsRefusal(err); r == nil || r.Rule != pullsecret.NamespaceRule {
						t.Errorf("%s: %v, want a refusal by the namespace rule", at, err)
					}
					continue
				}
				if err != nil {
					t.Errorf("%s: %v", at, err)
					continue
				}
				if want := server != pullsecret.ModeOn; (clients.AuthnURL != "") != want {
					t.Errorf("%s: AuthnURL %q, want it used: %v", at, clients.AuthnURL, want)
				}
			}
		}
	}
}
