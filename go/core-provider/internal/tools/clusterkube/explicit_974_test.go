package clusterkube

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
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
	t.Attr("okf-feature", "target-credentials-explicit")
	const execUser = "    exec:\n      apiVersion: client.authentication.k8s.io/v1\n      command: /nonexistent/plugin\n      interactiveMode: Never\n"
	const apUser = "    auth-provider:\n      name: gcp\n"
	tokenFile := filepath.Join(t.TempDir(), "dummy-credential-value")
	if err := os.WriteFile(tokenFile, []byte("DUMMY-FILE-CONTENT-123"), 0o600); err != nil {
		t.Fatal(err)
	}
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
		{"inline token and client certificate data together are accepted", kubeconfigWith("    token: abc\n    client-certificate-data: Zm9v\n    client-key-data: YmFy\n", ""), false, ""},
		{"tokenFile is refused", kubeconfigWith("    tokenFile: "+tokenFile+"\n", ""), true, "tokenFile"},
		{"tokenFile is refused even beside an inline token", kubeconfigWith("    tokenFile: "+tokenFile+"\n    token: abc\n", ""), true, "tokenFile"},
		{"client-certificate path is refused", kubeconfigWith("    client-certificate: "+tokenFile+"\n    client-key-data: YmFy\n", ""), true, "client-certificate"},
		{"client-key path is refused", kubeconfigWith("    client-certificate-data: Zm9v\n    client-key: "+tokenFile+"\n", ""), true, "client-key"},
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
				if strings.Contains(err.Error(), "DUMMY-FILE-CONTENT-123") {
					t.Errorf("the file's content leaked into the error: %q", err)
				}
				if !strings.Contains(err.Error(), "sets "+tc.field+";") {
					t.Errorf("message %q does not say `sets %s;`", err, tc.field)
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

func TestAssertExplicitFiles(t *testing.T) {
	for name, rc := range map[string]*rest.Config{
		"token file": {BearerTokenFile: "/x"},
		"cert file":  {TLSClientConfig: rest.TLSClientConfig{CertFile: "/x"}},
		"key file":   {TLSClientConfig: rest.TLSClientConfig{KeyFile: "/x"}},
	} {
		if err := assertExplicit(rc); !errors.Is(err, ErrCredentialsNotExplicit) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A CA file is not a credential.
	if err := assertExplicit(&rest.Config{BearerToken: "t", TLSClientConfig: rest.TLSClientConfig{CAFile: "/ca"}}); err != nil {
		t.Errorf("CAFile: %v", err)
	}
}

// With no current-context, client-go resolves the user named "" ; the pre-check judges that one too.
func TestRestConfigFromSecret_NoCurrentContext(t *testing.T) {
	t.Attr("okf-feature", "target-credentials-explicit")
	tokenFile := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(tokenFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, field, user string }{
		{"exec", "exec", "    exec:\n      apiVersion: client.authentication.k8s.io/v1\n      command: /nonexistent\n      interactiveMode: Never\n"},
		{"tokenFile", "tokenFile", "    tokenFile: " + tokenFile + "\n"},
	} {
		kc := "apiVersion: v1\nkind: Config\nclusters:\n- name: \"\"\n  cluster:\n    server: https://kube.example.com:6443\nusers:\n- name: \"\"\n  user:\n" + tc.user
		// Control: does client-go itself yield a config from this kubeconfig?
		parsed, perr := clientcmd.RESTConfigFromKubeConfig([]byte(kc))
		t.Logf("%s: client-go alone: config=%v err=%v", tc.name, parsed != nil, perr)
		rc, err := restConfigFromSecret(secretOf(kc), "kubeconfig")
		if perr == nil && !errors.Is(err, ErrCredentialsNotExplicit) {
			t.Errorf("%s: client-go builds a config but it was not refused (rc=%v err=%v)", tc.name, rc != nil, err)
		}
		if rc != nil {
			t.Errorf("%s: a config was returned", tc.name)
		}
		if err == nil || !strings.Contains(err.Error(), "sets "+tc.field+";") {
			t.Errorf("%s: message %v does not say `sets %s;`", tc.name, err, tc.field)
		}
	}
}
