package resources

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/krateo-platformops/chart-inspector/internal/discoverycache"
	"github.com/krateo-platformops/chart-inspector/internal/tracer"
	"k8s.io/client-go/rest"
)

// The per-render config must KEEP the base config's discovery cache and the User-Agent, and the
// tracer must still see every resource request: the render's `lookup`s are what derive the RBAC.
// Assigning WrapTransport in tracedConfig (instead of Wrap) drops the cache silently: every other
// test stays green and the discovery reads come back.
func TestTracedConfigKeepsTheDiscoveryCacheAndTheUserAgent(t *testing.T) {
	var mu sync.Mutex
	counts := map[string]int{}
	uas := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.URL.Path]++
		uas[r.URL.Path] = r.Header.Get("User-Agent")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	base := &rest.Config{Host: srv.URL, QPS: -1}
	if err := discoverycache.New(0, 0, nil).Install(base); err != nil {
		t.Fatal(err)
	}
	reqCfg := rest.CopyConfig(base)
	reqCfg.UserAgent = "per-render-ua"
	tr := &tracer.Tracer{}
	rt, err := rest.TransportFor(tracedConfig(reqCfg, tr))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/apis/example.org/v1", "/apis/example.org/v1", "/api/v1/namespaces/ns/secrets/s", "/api/v1/namespaces/ns/secrets/s"} {
		req, _ := http.NewRequest("GET", srv.URL+p, nil)
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("server saw: %v; user-agent of the miss: %q; tracer recorded %d resource requests",
		counts, uas["/apis/example.org/v1"], len(tr.GetResources()))
	if counts["/apis/example.org/v1"] != 1 {
		t.Errorf("discovery reached the server %d times, want 1: tracedConfig dropped the base cache", counts["/apis/example.org/v1"])
	}
	if counts["/api/v1/namespaces/ns/secrets/s"] != 2 {
		t.Errorf("a resource GET must never be cached: %d", counts["/api/v1/namespaces/ns/secrets/s"])
	}
	if got := len(tr.GetResources()); got != 2 {
		t.Errorf("tracer recorded %d resource requests, want 2 (the Secret GETs)", got)
	}
	if ua := uas["/apis/example.org/v1"]; ua != "per-render-ua" {
		t.Errorf("a cache miss must carry the render's User-Agent, got %q", ua)
	}
}
