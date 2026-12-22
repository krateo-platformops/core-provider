package resolvers

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/helm/getter"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// planted is a recognisable credential: it is what the redirect and never-surfaced tests look for.
const planted = "planted-xxxxxxxxxxxx"

func pullSecret(ns, name string, ann map[string]any, auths map[string]map[string]any) *unstructured.Unstructured {
	cfg, _ := json.Marshal(map[string]any{"auths": auths})
	md := map[string]any{"namespace": ns, "name": name}
	if ann != nil {
		md["annotations"] = ann
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "metadata": md, "type": "kubernetes.io/dockerconfigjson",
		"data": map[string]any{".dockerconfigjson": base64.StdEncoding.EncodeToString(cfg)},
	}}
}

func dynWith(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), objs...)
}

func authOf(user, pass string) map[string]any {
	return map[string]any{"auth": base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))}
}

func pullChart(url string) *v1alpha1.ChartInfo {
	return &v1alpha1.ChartInfo{Url: url, Version: "1.0.0", Credentials: &v1alpha1.Credentials{
		PullSecretRef: &v1alpha1.PullSecretReference{Name: "pull", Namespace: "cd-ns"},
	}}
}

// A pull secret becomes the getter's basic credential; username+passwordRef keeps working; both
// forms at once and neither are refused rather than one winning.
func TestChartCredentialOptions_Forms(t *testing.T) {
	t.Attr("okf-feature", "chart-credentials")
	ctx := context.Background()
	dyn := dynWith(pullSecret("cd-ns", "pull", nil, map[string]map[string]any{"r.example": authOf("alice", "pw")}))

	opts, err := ChartCredentialOptions(ctx, dyn, pullChart("oci://r.example/c"), "cd-ns")
	if err != nil || len(opts) != 1 {
		t.Fatalf("opts=%d err=%v", len(opts), err)
	}
	got := getter.GetOptions{}
	_ = opts[0](&got)
	if got.Username != "alice" || got.Password != "pw" {
		t.Fatalf("credential = %q/%q", got.Username, got.Password)
	}

	if o, err := ChartCredentialOptions(ctx, dyn, &v1alpha1.ChartInfo{Url: "oci://x"}, "cd-ns"); err != nil || o != nil {
		t.Fatalf("no credentials: %v %v", o, err)
	}

	both := pullChart("oci://r.example/c")
	both.Credentials.Username = "u"
	both.Credentials.PasswordRef = &rtv1.SecretKeySelector{Key: "k", Reference: rtv1.Reference{Name: "n", Namespace: "cd-ns"}}
	if _, err := ChartCredentialOptions(ctx, dyn, both, "cd-ns"); err == nil || !strings.Contains(err.Error(), "set one form") {
		t.Fatalf("both forms must be refused: %v", err)
	}
	if _, err := ChartCredentialOptions(ctx, dyn, &v1alpha1.ChartInfo{Url: "oci://x", Credentials: &v1alpha1.Credentials{}}, "cd-ns"); err == nil {
		t.Fatal("empty credentials accepted")
	}

	pw := dynWith(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"namespace": "cd-ns", "name": "n"},
		"data": map[string]any{"k": base64.StdEncoding.EncodeToString([]byte("secretpw"))}}})
	legacy := &v1alpha1.ChartInfo{Url: "oci://x", Credentials: &v1alpha1.Credentials{Username: "u",
		PasswordRef: &rtv1.SecretKeySelector{Key: "k", Reference: rtv1.Reference{Name: "n", Namespace: "cd-ns"}}}}
	opts, err = ChartCredentialOptions(ctx, pw, legacy, "cd-ns")
	if err != nil || len(opts) != 1 {
		t.Fatalf("passwordRef: %v", err)
	}
	got = getter.GetOptions{}
	_ = opts[0](&got)
	if got.Username != "u" || got.Password != "secretpw" {
		t.Fatalf("passwordRef credential = %q/%q", got.Username, got.Password)
	}
}

// fakeRegistry is an OCI registry that demands basic auth and answers the chart blob with a redirect.
type fakeRegistry struct {
	*httptest.Server
	chart    []byte
	manifest []byte
	mDigest  digest.Digest
}

func newFakeRegistry(t *testing.T, wantUser, wantPass, blobRedirect string) *fakeRegistry {
	t.Helper()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("chart-bytes"))
	_ = zw.Close()
	chart := gz.Bytes()
	cd := digest.FromBytes(chart)
	cfg := []byte("{}")
	m := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    ocispec.Descriptor{MediaType: "application/vnd.cncf.helm.config.v1+json", Digest: digest.FromBytes(cfg), Size: int64(len(cfg))},
		Layers:    []ocispec.Descriptor{{MediaType: getter.ChartLayerMediaType, Digest: cd, Size: int64(len(chart))}},
	}
	mb, _ := json.Marshal(m)
	r := &fakeRegistry{chart: chart, manifest: mb, mDigest: digest.FromBytes(mb)}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		u, p, ok := req.BasicAuth()
		if !ok || u != wantUser || p != wantPass {
			w.Header().Set("WWW-Authenticate", `Basic realm="fake"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case req.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case strings.Contains(req.URL.Path, "/manifests/"):
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", r.mDigest.String())
			w.Header().Set("Content-Length", fmt.Sprint(len(r.manifest)))
			if req.Method != http.MethodHead {
				_, _ = w.Write(r.manifest)
			}
		case strings.Contains(req.URL.Path, "/blobs/"):
			http.Redirect(w, req, blobRedirect, http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(r.Close)
	return r
}

// blobHost serves the redirected blob and records every Authorization header it receives.
type blobHost struct {
	*httptest.Server
	mu      sync.Mutex
	headers []string
	hits    int
}

func newBlobHost(t *testing.T, body func() []byte) *blobHost {
	b := &blobHost{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b.mu.Lock()
		b.hits++
		if a := req.Header.Get("Authorization"); a != "" {
			b.headers = append(b.headers, a)
		}
		b.mu.Unlock()
		_, _ = w.Write(body())
	}))
	t.Cleanup(b.Close)
	return b
}

func hostPort(t *testing.T, raw string) (host, port string) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Hostname(), u.Port()
}

// Requirement 6: the registry authenticates, then redirects the chart blob to ANOTHER host. That host
// must receive no Authorization header. The pull goes through ChartCredentialOptions and the real
// plumbing getter, with the credential coming from the pull secret.
//
// Two shapes of "another host": a different hostname (localhost -> 127.0.0.1), and the same hostname
// on another port (a different service on the same machine; Go's own redirect rule compares
// hostnames only, so this shape is the one a library default would leak).
func TestPullSecretCredentialDoesNotFollowACrossHostRedirect(t *testing.T) {
	for _, tc := range []struct{ name, blobHostName string }{
		{"different hostname", "127.0.0.1"},
		{"same hostname, different port", "localhost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var blob *blobHost
			var reg *fakeRegistry
			blob = newBlobHost(t, func() []byte { return reg.chart })
			_, bport := hostPort(t, blob.URL)
			reg = newFakeRegistry(t, "svc", planted, "http://"+tc.blobHostName+":"+bport+"/blob")
			_, rport := hostPort(t, reg.URL)
			regHost := "localhost:" + rport

			dyn := dynWith(pullSecret("cd-ns", "pull", nil, map[string]map[string]any{regHost: authOf("svc", planted)}))
			chartURL := "oci://" + regHost + "/charts/app"
			opts, err := ChartCredentialOptions(context.Background(), dyn, pullChart(chartURL), "cd-ns")
			if err != nil {
				t.Fatal(err)
			}
			opts = append(opts, getter.WithVersion("1.0.0"))
			rd, _, err := getter.Get(context.Background(), chartURL, opts...)
			if err != nil {
				t.Fatalf("the authenticated pull through the redirect failed: %v", err)
			}
			got, err := io.ReadAll(rd)
			if err != nil || !bytes.Equal(got, reg.chart) {
				t.Fatalf("chart bytes not served via the redirect: err=%v", err)
			}
			blob.mu.Lock()
			defer blob.mu.Unlock()
			if blob.hits == 0 {
				t.Fatal("the redirect target was never reached: the test proved nothing")
			}
			if len(blob.headers) != 0 {
				t.Fatalf("the redirect target received Authorization: %d header(s) (credential forwarded to another host)", len(blob.headers))
			}
		})
	}
}

// The same rule for the https/http repository path (plumbing fetch): a chart served from a repository
// that redirects to another host gets no Authorization there. The credential option is the same one a
// pull secret produces; plain http is used only because httptest's TLS certificate is not trusted, and
// the code under test (fetch) is the same for both schemes.
func TestRepoPullCredentialDoesNotFollowACrossHostRedirect(t *testing.T) {
	blob := newBlobHost(t, func() []byte { return []byte("tgz") })
	_, bport := hostPort(t, blob.URL)
	repo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if u, p, ok := req.BasicAuth(); !ok || u != "svc" || p != planted {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, req, "http://127.0.0.1:"+bport+"/chart.tgz", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(repo.Close)
	_, rport := hostPort(t, repo.URL)

	rd, _, err := getter.Get(context.Background(), "http://localhost:"+rport+"/chart.tgz", getter.WithCredentials("svc", planted))
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if b, _ := io.ReadAll(rd); string(b) != "tgz" {
		t.Fatalf("body = %q", b)
	}
	blob.mu.Lock()
	defer blob.mu.Unlock()
	if blob.hits == 0 || len(blob.headers) != 0 {
		t.Fatalf("hits=%d authorization headers on the redirect target=%d", blob.hits, len(blob.headers))
	}
}
