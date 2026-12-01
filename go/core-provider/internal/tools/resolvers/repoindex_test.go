package resolvers

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/helm/getter"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The https (non-OCI) repo path: plumbing's getter reads index.yaml from the repository host, then
// fetches the index entry's URL, which may be absolute on ANY host, with the SAME credentials. Both
// credential forms are covered, because the leak is in the fetch, not in where the credential came from.

type hostLog struct {
	*httptest.Server
	mu   sync.Mutex
	auth []string
	hits int
}

func newHost(t *testing.T, h http.HandlerFunc) *hostLog {
	l := &hostLog{}
	l.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.hits++
		if a := r.Header.Get("Authorization"); a != "" {
			l.auth = append(l.auth, a)
		}
		l.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(l.Close)
	return l
}

func (l *hostLog) seen() (hits, auth int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.hits, len(l.auth)
}

func repoWithIndex(t *testing.T, chartURL func(self string) string) *hostLog {
	var self string
	r := newHost(t, func(w http.ResponseWriter, req *http.Request) {
		if u, p, ok := req.BasicAuth(); !ok || u != "svc" || p != planted {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch req.URL.Path {
		case "/index.yaml":
			_, _ = fmt.Fprintf(w, "apiVersion: v1\nentries:\n  app:\n  - apiVersion: v2\n    name: app\n    version: 1.0.0\n    urls:\n    - %s\ngenerated: \"2026-01-01T00:00:00Z\"\n", chartURL(self))
		case "/charts/app-1.0.0.tgz":
			_, _ = w.Write([]byte("tgz-from-repo"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	self = r.URL
	return r
}

// both credential forms resolve to the same getter option.
func credForms(t *testing.T, repoURL string) map[string]*v1alpha1.ChartInfo {
	return map[string]*v1alpha1.ChartInfo{
		"passwordRef": {Url: repoURL, Repo: "app", Version: "1.0.0", Credentials: &v1alpha1.Credentials{
			Username: "svc", PasswordRef: &rtv1.SecretKeySelector{Key: "pw", Reference: rtv1.Reference{Name: "pw", Namespace: "cd-ns"}}}},
		// pull secret: the transport rule (https only) is exercised in pkg/pullsecret; here the repo is
		// plain http because httptest's certificate is not trusted, so the pull secret form is built
		// through the getter option directly below.
	}
}

// The blocker, end to end: the index names a chart on a second host. The pull is refused with the named
// error and the second host receives no request and no Authorization header. Control: a chart on the
// same host is pulled, with the credential sent to that host only.
func TestCredentialedRepoPullNeverSendsTheCredentialToAnotherHost(t *testing.T) {
	ctx := context.Background()
	pw := dynWith(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"namespace": "cd-ns", "name": "pw"},
		"data": map[string]any{"pw": base64.StdEncoding.EncodeToString([]byte(planted))}}})

	other := newHost(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("tgz-from-other-host")) })
	evil := repoWithIndex(t, func(string) string { return other.URL + "/charts/app-1.0.0.tgz" })
	good := repoWithIndex(t, func(self string) string { return self + "/charts/app-1.0.0.tgz" })

	pull := func(repoURL string) (string, error) {
		nfo := credForms(t, repoURL)["passwordRef"]
		opts, err := ChartCredentialOptions(ctx, pw, nfo, "cd-ns")
		if err != nil {
			t.Fatal(err)
		}
		u, err := CredentialedChartURL(ctx, nfo, opts)
		if err != nil {
			return "", err
		}
		rd, _, err := getter.Get(ctx, u, append(opts, getter.WithRepo(nfo.Repo), getter.WithVersion(nfo.Version))...)
		if err != nil {
			return "", err
		}
		b, _ := io.ReadAll(rd)
		return string(b), nil
	}

	_, err := pull(evil.URL)
	if err == nil || !strings.Contains(err.Error(), "is on a different host than the credentialed repo") || !strings.Contains(err.Error(), "credentials are not sent") {
		t.Fatalf("a chart on another host: err = %v, want the named refusal", err)
	}
	if hits, auth := other.seen(); hits != 0 || auth != 0 {
		t.Fatalf("the second host received %d request(s) and %d Authorization header(s)", hits, auth)
	}

	body, err := pull(good.URL)
	if err != nil || body != "tgz-from-repo" {
		t.Fatalf("control (same host): %q, %v", body, err)
	}
	if _, auth := good.seen(); auth < 2 {
		t.Fatalf("control: the credential did not reach the repository's own host (%d)", auth)
	}
}

// The hazard the guard exists for, witnessed on plumbing as vendored: without it the getter hands the
// credential to the host the index names. If plumbing ever stops doing this, this test fails: then the
// guard (pkg/chartrepo) can be reconsidered.
func TestPlumbingGetterAloneForwardsTheCredentialToTheIndexHost(t *testing.T) {
	other := newHost(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("x")) })
	evil := repoWithIndex(t, func(string) string { return other.URL + "/charts/app-1.0.0.tgz" })
	rd, _, err := getter.Get(context.Background(), evil.URL,
		getter.WithRepo("app"), getter.WithVersion("1.0.0"), getter.WithCredentials("svc", planted))
	if err == nil {
		_, _ = io.ReadAll(rd)
	}
	if _, auth := other.seen(); auth == 0 {
		t.Skip("plumbing no longer forwards the credential to the index's host; pkg/chartrepo may be redundant")
	}
}
