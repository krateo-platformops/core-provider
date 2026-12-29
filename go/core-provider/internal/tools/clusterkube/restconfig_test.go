package clusterkube

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"

	"github.com/krateo-platformops/core-provider/internal/tools/writegate"
)

const testKubeconfig = `apiVersion: v1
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
    user: spoke
current-context: spoke
users:
- name: spoke
  user:
    token: kubeconfig-token
`

func TestRestConfigFromSecret_KubeconfigForm(t *testing.T) {
	t.Attr("okf-feature", "target-credentials")
	s := &corev1.Secret{Data: map[string][]byte{"kubeconfig": []byte(testKubeconfig)}}
	rc, err := restConfigFromSecret(s, "kubeconfig")
	if err != nil {
		t.Fatalf("form (a): %v", err)
	}
	if rc.Host != "https://kube.example.com:6443" {
		t.Fatalf("host = %q", rc.Host)
	}
	if rc.QPS == 0 || rc.Burst == 0 {
		t.Fatalf("QPS/Burst not defaulted: qps=%v burst=%v", rc.QPS, rc.Burst)
	}
}

func TestRestConfigFromSecret_TokenForm(t *testing.T) {
	t.Attr("okf-feature", "target-credentials")
	s := &corev1.Secret{Data: map[string][]byte{
		"token":  []byte("  sa-bearer-token\n"),
		"server": []byte("https://spoke.example.com:6443\n"),
		"ca.crt": []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"),
	}}
	// ref.Key points at "kubeconfig" (the default) which is absent -> falls back to token form.
	rc, err := restConfigFromSecret(s, "kubeconfig")
	if err != nil {
		t.Fatalf("form (b): %v", err)
	}
	if rc.Host != "https://spoke.example.com:6443" {
		t.Fatalf("host = %q (server not trimmed/used)", rc.Host)
	}
	if rc.BearerToken != "sa-bearer-token" {
		t.Fatalf("token = %q (not trimmed/used)", rc.BearerToken)
	}
	if len(rc.TLSClientConfig.CAData) == 0 {
		t.Fatal("ca.crt not wired into TLSClientConfig")
	}
	if rc.QPS == 0 || rc.Burst == 0 {
		t.Fatalf("QPS/Burst not defaulted")
	}
}

func TestRestConfigFromSecret_NeitherFormErrors(t *testing.T) {
	s := &corev1.Secret{Data: map[string][]byte{"unrelated": []byte("x")}}
	if _, err := restConfigFromSecret(s, "kubeconfig"); err == nil {
		t.Fatal("expected error when the secret has neither a kubeconfig nor token+server")
	}
	// token without server is not enough
	s2 := &corev1.Secret{Data: map[string][]byte{"token": []byte("t")}}
	if _, err := restConfigFromSecret(s2, "kubeconfig"); err == nil {
		t.Fatal("expected error when server is missing")
	}
}

// The Gate of the process holds for a remote cluster too: once it is shut, nothing is changed there, and reads pass.
func TestRestConfigFromSecret_CarriesTheProcessGate(t *testing.T) {
	t.Attr("okf-feature", "target-credentials")
	old := writegate.Process
	writegate.Process = writegate.New()
	t.Cleanup(func() { writegate.Process = old })
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	rc, err := restConfigFromSecret(&corev1.Secret{Data: map[string][]byte{"token": []byte("t"), "server": []byte(srv.URL)}}, "kubeconfig")
	if err != nil {
		t.Fatal(err)
	}
	c, err := rest.HTTPClientFor(rc)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method string) error {
		req, err := http.NewRequest(method, srv.URL, strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err == nil {
			err = resp.Body.Close()
		}
		return err
	}
	if err := request(http.MethodPost); err != nil {
		t.Fatalf("a change while the Gate is open: %v", err)
	}
	writegate.Process.Shut()
	if err := request(http.MethodPost); !errors.Is(err, writegate.ErrClosed) {
		t.Errorf("a change after the Gate is shut: %v, want %v", err, writegate.ErrClosed)
	}
	if err := request(http.MethodGet); err != nil {
		t.Errorf("a read after the Gate is shut: %v", err)
	}
}
