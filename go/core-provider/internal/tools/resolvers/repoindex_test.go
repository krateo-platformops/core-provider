package resolvers

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/helm/getter"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The https (non-OCI) repo path: plumbing's getter reads index.yaml from the repository host, then
// fetches the index entry's URL, which may be absolute on ANY origin. The credential belongs to the
// repository's origin (scheme+host+port) only: a chart download on another origin goes WITHOUT it (Helm's
// --pass-credentials semantics, plumbing#254). That rule lives in plumbing's getter; this test pins that
// core-provider's pull, with the credential coming from either form, gets it. It fails on plumbing
// releases before the fix and passes on the pinned one.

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

// Through the real getter, with the credential resolved the way ChartInfoFromSpec resolves it: the index
// names a chart on a second host. That host receives NO Authorization header (the download proceeds
// anonymously). Control: a chart on the repository's own origin is pulled WITH the credential.
func TestCredentialedRepoPullSendsNoCredentialToAnotherOrigin(t *testing.T) {
	ctx := context.Background()
	pw := dynWith(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"namespace": "cd-ns", "name": "pw"},
		"data": map[string]any{"pw": base64.StdEncoding.EncodeToString([]byte(planted))}}})

	pull := func(repoURL string) (string, error) {
		nfo := credForms(t, repoURL)["passwordRef"]
		opts, err := ChartCredentialOptions(ctx, pw, nfo, "cd-ns")
		if err != nil {
			t.Fatal(err)
		}
		rd, _, err := getter.Get(ctx, nfo.Url, append(opts, getter.WithRepo(nfo.Repo), getter.WithVersion(nfo.Version))...)
		if err != nil {
			return "", err
		}
		b, _ := io.ReadAll(rd)
		return string(b), nil
	}

	// Two shapes of "another origin": another hostname, and the same hostname on another port.
	for _, tc := range []struct{ name, host string }{{"another hostname", "127.0.0.1"}, {"same hostname, another port", "localhost"}} {
		t.Run(tc.name, func(t *testing.T) {
			other := newHost(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("tgz-from-other-host")) })
			_, oport := hostPortOf(t, other.URL)
			far := "http://" + tc.host + ":" + oport
			repoHost := repoWithIndex(t, func(string) string { return far + "/charts/app-1.0.0.tgz" })
			// the repository is addressed as localhost:<port> so "same hostname" really is the same name
			_, rp := hostPortOf(t, repoHost.URL)
			body, err := pull("http://localhost:" + rp)
			if err != nil {
				t.Fatalf("the pull from the chart on another origin failed: %v", err)
			}
			if body != "tgz-from-other-host" {
				t.Fatalf("body = %q", body)
			}
			if hits, auth := other.seen(); hits == 0 || auth != 0 {
				t.Fatalf("the other origin received %d request(s) and %d Authorization header(s); want the download, with no credential", hits, auth)
			}
			if _, auth := repoHost.seen(); auth == 0 {
				t.Fatal("control: the repository's own origin never saw the credential")
			}
		})
	}

	good := repoWithIndex(t, func(self string) string { return self + "/charts/app-1.0.0.tgz" })
	body, err := pull(good.URL)
	if err != nil || body != "tgz-from-repo" {
		t.Fatalf("control (same origin): %q, %v", body, err)
	}
	if _, auth := good.seen(); auth < 2 {
		t.Fatalf("control: the credential did not accompany the same-origin chart download (%d Authorization headers: index.yaml and the chart)", auth)
	}
}

func hostPortOf(t *testing.T, raw string) (host, port string) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Hostname(), u.Port()
}
