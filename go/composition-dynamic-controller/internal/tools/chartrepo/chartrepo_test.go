package chartrepo

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const planted = "PLANTED-TOKEN-7f3a9c"

// recorder is an httptest host that records every Authorization header it receives.
type recorder struct {
	*httptest.Server
	mu   sync.Mutex
	auth []string
	hits int
}

func newRecorder(t *testing.T, h http.HandlerFunc) *recorder {
	r := &recorder{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.hits++
		if a := req.Header.Get("Authorization"); a != "" {
			r.auth = append(r.auth, a)
		}
		r.mu.Unlock()
		h(w, req)
	}))
	t.Cleanup(r.Close)
	return r
}

func indexFor(chartURL string) string {
	return fmt.Sprintf(`apiVersion: v1
entries:
  app:
  - apiVersion: v2
    name: app
    version: 1.0.0
    urls:
    - %s
generated: "2026-01-01T00:00:00Z"
`, chartURL)
}

// repoServing serves index.yaml (with the given chart url) and requires basic auth for it.
func repoServing(t *testing.T, chartURL func(self string) string) *recorder {
	var self string
	r := newRecorder(t, func(w http.ResponseWriter, req *http.Request) {
		if u, p, ok := req.BasicAuth(); !ok || u != "svc" || p != planted {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if req.URL.Path == "/index.yaml" {
			_, _ = w.Write([]byte(indexFor(chartURL(self))))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	self = r.URL
	return r
}

// The blocker: the index points the chart at a SECOND host. Resolve refuses with the named error,
// and the second host receives no Authorization header (it receives no request at all).
func TestResolve_RefusesAChartOnAnotherHost(t *testing.T) {
	other := newRecorder(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("tgz")) })
	repoHost := repoServing(t, func(string) string { return other.URL + "/charts/app-1.0.0.tgz?token=secret-in-query" })

	got, err := Resolve(context.Background(), repoHost.URL, "app", "1.0.0", false, "svc", planted)
	if err == nil {
		t.Fatalf("a chart on another host was accepted: %q", got)
	}
	host := strings.TrimPrefix(repoHost.URL, "http://")
	want := fmt.Sprintf("chart URL %q from index is on a different host than the credentialed repo %q; credentials are not sent",
		other.URL+"/charts/app-1.0.0.tgz", host)
	if err.Error() != want {
		t.Fatalf("error = %q\nwant    %q", err.Error(), want)
	}
	if strings.Contains(err.Error(), "secret-in-query") || strings.Contains(err.Error(), planted) {
		t.Fatalf("the error carries a query string or a credential: %v", err)
	}
	other.mu.Lock()
	defer other.mu.Unlock()
	if len(other.auth) != 0 || other.hits != 0 {
		t.Fatalf("the other host received %d request(s), %d Authorization header(s)", other.hits, len(other.auth))
	}
	if got != "" {
		t.Fatalf("a URL came back with the refusal: %q", got)
	}
}

// Control: the same host (absolute URL), and a relative URL, both resolve, and the credential reached
// the repository's own host for index.yaml. Same hostname on another port is another host.
func TestResolve_SameHostAndRelativeKeepWorking(t *testing.T) {
	abs := repoServing(t, func(self string) string { return self + "/charts/app-1.0.0.tgz" })
	got, err := Resolve(context.Background(), abs.URL, "app", "1.0.0", false, "svc", planted)
	if err != nil || got != abs.URL+"/charts/app-1.0.0.tgz" {
		t.Fatalf("absolute same host: %q, %v", got, err)
	}
	abs.mu.Lock()
	if len(abs.auth) != 1 {
		t.Fatalf("control: the repository host saw %d Authorization headers, want 1", len(abs.auth))
	}
	abs.mu.Unlock()

	rel := repoServing(t, func(string) string { return "charts/app-1.0.0.tgz" })
	got, err = Resolve(context.Background(), rel.URL, "app", "1.0.0", false, "svc", planted)
	if err != nil || got != rel.URL+"/charts/app-1.0.0.tgz" {
		t.Fatalf("relative: %q, %v", got, err)
	}

	port := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {})
	samehostname := repoServing(t, func(string) string {
		return strings.Replace(port.URL, "127.0.0.1", "127.0.0.1", 1) + "/a.tgz"
	})
	if _, err := Resolve(context.Background(), samehostname.URL, "app", "1.0.0", false, "svc", planted); err == nil {
		t.Fatal("the same hostname on another port is another host, and was accepted")
	}
}

// A scheme change on the same host is a different origin too (https index, http chart).
func TestResolve_SchemeChangeIsAnotherHost(t *testing.T) {
	r := repoServing(t, func(self string) string { return "https://" + strings.TrimPrefix(self, "http://") + "/a.tgz" })
	if _, err := Resolve(context.Background(), r.URL, "app", "1.0.0", false, "svc", planted); err == nil ||
		!strings.Contains(err.Error(), "different host") {
		t.Fatalf("err = %v", err)
	}
}

// Nothing to guard: no credential, oci, a direct tgz, and a non-http scheme return "" and fetch nothing.
func TestResolve_NotACredentialedRepoPull(t *testing.T) {
	r := repoServing(t, func(string) string { return "http://elsewhere.example/a.tgz" })
	for name, tc := range map[string]struct{ uri, user, pass string }{
		"no credential": {r.URL, "", ""},
		"oci":           {"oci://registry.example/charts/app", "svc", planted},
		"direct tgz":    {r.URL + "/a.tgz", "svc", planted},
		"other scheme":  {"ftp://x.example/r", "svc", planted},
	} {
		got, err := Resolve(context.Background(), tc.uri, "app", "1.0.0", false, tc.user, tc.pass)
		if err != nil || got != "" {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	if r.hits != 0 {
		t.Fatalf("the repository was contacted %d times for pulls that are not credentialed repo pulls", r.hits)
	}
}

// A repository that refuses the credential is an error naming the host, not a value.
func TestResolve_IndexRefused(t *testing.T) {
	r := repoServing(t, func(string) string { return "a.tgz" })
	_, err := Resolve(context.Background(), r.URL, "app", "1.0.0", false, "svc", "wrong")
	if err == nil || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("err = %v", err)
	}
}
