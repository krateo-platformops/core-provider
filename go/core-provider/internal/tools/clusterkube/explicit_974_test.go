package clusterkube

import (
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// kubeconfigWith builds a kubeconfig whose current-context user is `userBody`, plus an optional second,
// never-selected user.
func kubeconfigWith(userBody, otherUser string) string {
	return `apiVersion: v1
kind: Config
clusters:
- name: spoke
  cluster:
    server: https://kube.example.com:6443
    insecure-skip-tls-verify: true
contexts:
- name: spoke
  context:
    cluster: spoke
    user: used
current-context: spoke
users:
- name: used
  user:
` + userBody + otherUser
}

func secretOf(kc string) *corev1.Secret {
	return &corev1.Secret{Data: map[string][]byte{"kubeconfig": []byte(kc)}}
}

func TestRestConfigFromSecret_ExplicitCredentialRules(t *testing.T) {
	const execUser = "    exec:\n      apiVersion: client.authentication.k8s.io/v1\n      command: /nonexistent/plugin\n      interactiveMode: Never\n"
	const apUser = "    auth-provider:\n      name: gcp\n"
	cases := []struct {
		name    string
		kc      string
		refused bool
		field   string
	}{
		{"exec user is refused", kubeconfigWith(execUser, ""), true, "exec"},
		{"auth-provider user is refused", kubeconfigWith(apUser, ""), true, "auth-provider"},
		{"static token is accepted", kubeconfigWith("    token: abc\n", ""), false, ""},
		{"client certificate is accepted", kubeconfigWith("    client-certificate-data: Zm9v\n    client-key-data: YmFy\n", ""), false, ""},
		// Rule: only the user of the current-context is judged. An unused user with exec is not consulted.
		{"unused exec user beside a static used user is accepted",
			kubeconfigWith("    token: abc\n", "- name: unused\n  user:\n"+execUser), false, ""},
		{"used exec user beside a static unused user is refused",
			kubeconfigWith(execUser, "- name: other\n  user:\n    token: x\n"), true, "exec"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc, err := restConfigFromSecret(secretOf(tc.kc), "kubeconfig")
			if tc.refused {
				if !errors.Is(err, ErrCredentialsNotExplicit) {
					t.Fatalf("err = %v, want ErrCredentialsNotExplicit", err)
				}
				if rc != nil {
					t.Fatal("a refused kubeconfig must not yield a rest.Config")
				}
				if !strings.Contains(err.Error(), tc.field) {
					t.Errorf("message %q does not name %q", err, tc.field)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if rc.ExecProvider != nil || rc.AuthProvider != nil {
				t.Fatal("accepted config carries a delegated credential")
			}
		})
	}
}

func TestRestConfigFromSecret_TokenFormStillAccepted974(t *testing.T) {
	s := &corev1.Secret{Data: map[string][]byte{"token": []byte("t"), "server": []byte("https://x:6443")}}
	if _, err := restConfigFromSecret(s, "kubeconfig"); err != nil {
		t.Fatal(err)
	}
}

// The final assertion is exercised on its own: the kubeconfig pre-check would otherwise always fire first.
func TestAssertExplicit(t *testing.T) {
	if err := assertExplicit(&rest.Config{BearerToken: "t"}); err != nil {
		t.Fatal(err)
	}
	if err := assertExplicit(&rest.Config{ExecProvider: newExec()}); !errors.Is(err, ErrCredentialsNotExplicit) {
		t.Fatalf("exec: %v", err)
	}
	if err := assertExplicit(&rest.Config{AuthProvider: newAuthProvider()}); !errors.Is(err, ErrCredentialsNotExplicit) {
		t.Fatalf("auth-provider: %v", err)
	}
}

func newExec() *clientcmdapi.ExecConfig {
	return &clientcmdapi.ExecConfig{Command: "x", APIVersion: "client.authentication.k8s.io/v1"}
}

func newAuthProvider() *clientcmdapi.AuthProviderConfig {
	return &clientcmdapi.AuthProviderConfig{Name: "gcp"}
}
