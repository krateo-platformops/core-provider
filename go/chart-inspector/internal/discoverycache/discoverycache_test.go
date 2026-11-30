package discoverycache_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/chart-inspector/internal/discoverycache"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
)

// fakeAPI is an API server that counts requests per path.
type fakeAPI struct {
	*httptest.Server
	mu       sync.Mutex
	counts   map[string]int
	groupUp  bool // /apis/new.group/v1 exists
	fooExist bool
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{counts: map[string]int{}, fooExist: true}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.counts[r.URL.Path]++
		up := f.groupUp
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			io.WriteString(w, `{"major":"1","minor":"30","gitVersion":"v1.30.0"}`)
		case "/api":
			io.WriteString(w, `{"kind":"APIVersions","versions":["v1"]}`)
		case "/apis":
			io.WriteString(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"example.org","versions":[{"groupVersion":"example.org/v1","version":"v1"}],"preferredVersion":{"groupVersion":"example.org/v1","version":"v1"}}]}`)
		case "/api/v1":
			io.WriteString(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"secrets","kind":"Secret","namespaced":true,"verbs":["get","list"]}]}`)
		case "/apis/example.org/v1":
			io.WriteString(w, `{"kind":"APIResourceList","groupVersion":"example.org/v1","resources":[{"name":"foos","kind":"Foo","namespaced":true,"verbs":["get","list"]}]}`)
		case "/apis/example.org/v1/namespaces/ns/foos/x":
			io.WriteString(w, `{"apiVersion":"example.org/v1","kind":"Foo","metadata":{"name":"x","namespace":"ns"}}`)
		case "/apis/new.group/v1":
			if up {
				io.WriteString(w, `{"kind":"APIResourceList","groupVersion":"new.group/v1","resources":[]}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
		case "/api/v1/namespaces/ns/secrets/s":
			io.WriteString(w, `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"s","namespace":"ns"}}`)
		case "/api/v1/namespaces/ns/secrets":
			io.WriteString(w, `{"apiVersion":"v1","kind":"SecretList","items":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","code":404}`)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeAPI) count(p string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts[p]
}

func (f *fakeAPI) dump() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ks []string
	for k := range f.counts {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var b strings.Builder
	for _, k := range ks {
		fmt.Fprintf(&b, "\n    %-45s %d", k, f.counts[k])
	}
	return b.String()
}

func cachedBase(t *testing.T, f *fakeAPI) (*rest.Config, *discoverycache.Cache) {
	t.Helper()
	c := discoverycache.New(0, 0, nil)
	cfg := &rest.Config{Host: f.URL, QPS: -1}
	if err := c.Install(cfg); err != nil {
		t.Fatal(err)
	}
	return cfg, c
}

var fooChart = &chart.Chart{
	Metadata: &chart.Metadata{Name: "c", Version: "0.1.0", APIVersion: "v2"},
	Templates: []*chart.File{{Name: "templates/a.yaml",
		Data: []byte(`{{ $o := lookup "example.org/v1" "Foo" "ns" "x" }}name: {{ $o.metadata.name }}`)}},
}

// render does what one /resources render does to discovery: helm's capability check (Invalidate on
// the SHARED discovery client, then version + groups-and-resources), then helm's real lookup through
// the render's own config copy, which builds a fresh discovery client per call.
func render(t *testing.T, base *rest.Config, shared discovery.CachedDiscoveryInterface) {
	t.Helper()
	shared.Invalidate()
	if _, err := shared.ServerVersion(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := shared.ServerGroupsAndResources(); err != nil {
		t.Fatal(err)
	}
	reqCfg := rest.CopyConfig(base)
	reqCfg.UserAgent = "test-render"
	out, err := engine.New(reqCfg).Render(fooChart, chartutil.Values{})
	if err != nil {
		t.Fatal(err)
	}
	if got := out["c/templates/a.yaml"]; got != "name: x" {
		t.Fatalf("lookup did not resolve: %q", got)
	}
}

func sharedClient(t *testing.T, base *rest.Config) discovery.CachedDiscoveryInterface {
	dc, err := discovery.NewDiscoveryClientForConfig(base)
	if err != nil {
		t.Fatal(err)
	}
	return memory.NewMemCacheClient(dc)
}

func TestRendersFetchDiscoveryOnceDespiteHelmInvalidate(t *testing.T) {
	f := newFakeAPI(t)
	base, _ := cachedBase(t, f)
	shared := sharedClient(t, base)
	const n = 6
	for i := 0; i < n; i++ {
		render(t, base, shared)
	}
	t.Logf("per-path requests after %d renders (each: helm Invalidate() + lookup):%s", n, f.dump())
	for _, p := range []string{"/version", "/api", "/apis", "/api/v1", "/apis/example.org/v1"} {
		if got := f.count(p); got != 1 {
			t.Errorf("%s fetched %d times across %d renders, want 1", p, got, n)
		}
	}
	if got := f.count("/apis/example.org/v1/namespaces/ns/foos/x"); got != n {
		t.Errorf("the looked-up object itself must be read every render: %d, want %d", got, n)
	}
}

func TestWithoutTheCacheEveryRenderRefetches(t *testing.T) {
	// The control: the same renders against an unwrapped config really do refetch, so the
	// "once" above is the cache's doing and not a property of the fake server or of helm.
	f := newFakeAPI(t)
	base := &rest.Config{Host: f.URL, QPS: -1}
	shared := sharedClient(t, base)
	const n = 6
	for i := 0; i < n; i++ {
		render(t, base, shared)
	}
	t.Logf("UNCACHED per-path requests after %d renders:%s", n, f.dump())
	// Two per render: helm's capability sweep and the lookup's own discovery client.
	if got := f.count("/apis/example.org/v1"); got != 2*n {
		t.Errorf("control: /apis/example.org/v1 = %d, want %d", got, 2*n)
	}
	if got := f.count("/version"); got != n {
		t.Errorf("control: /version = %d, want %d", got, n)
	}
}

func TestInvalidationRefetchesOnNextLookup(t *testing.T) {
	f := newFakeAPI(t)
	base, c := cachedBase(t, f)
	shared := sharedClient(t, base)
	render(t, base, shared)
	render(t, base, shared)
	if got := f.count("/apis/example.org/v1"); got != 1 {
		t.Fatalf("precondition: %d", got)
	}
	c.Reset()
	render(t, base, shared)
	t.Logf("after Reset + one more render:%s", f.dump())
	if got := f.count("/apis/example.org/v1"); got != 2 {
		t.Errorf("/apis/example.org/v1 = %d after invalidation, want 2", got)
	}
	if got := f.count("/version"); got != 2 {
		t.Errorf("/version = %d after invalidation, want 2", got)
	}
}

func TestCRDEventInvalidates(t *testing.T) {
	f := newFakeAPI(t)
	base, c := cachedBase(t, f)
	shared := sharedClient(t, base)
	render(t, base, shared)

	cli := apiextfake.NewSimpleClientset()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.WatchCRDs(ctx, cli, time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // let the informer start before the event
	// Warm again so the cache is non-empty when the event arrives.
	render(t, base, shared)
	before := f.count("/apis/example.org/v1")
	if before != 1 {
		t.Fatalf("precondition: %d", before)
	}
	if _, err := cli.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, &apiextv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "foos.example.org"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		render(t, base, shared)
		if f.count("/apis/example.org/v1") > before {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a CRD add never invalidated the cache:%s", f.dump())
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("CRD add invalidated the cache:%s", f.dump())
}

// gate is an inner RoundTripper that parks the first request until released.
type gate struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
	body    string
}

func (g *gate) RoundTrip(req *http.Request) (*http.Response, error) {
	g.mu.Lock()
	g.calls++
	first := g.calls == 1
	body := g.body
	g.mu.Unlock()
	if first {
		close(g.entered)
		<-g.release
	}
	return &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func get(t *testing.T, rt http.RoundTripper, path, accept string) (int, string) {
	t.Helper()
	target := path
	if strings.HasPrefix(path, "/") {
		target = "http://x" + path
	}
	req, _ := http.NewRequest(http.MethodGet, target, nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, string(b)
}

func TestInvalidationBetweenRequestAndResponseIsNotStored(t *testing.T) {
	c := discoverycache.New(0, 0, nil)
	g := &gate{entered: make(chan struct{}), release: make(chan struct{}), body: "STALE"}
	rt := c.Wrap(g)

	done := make(chan string)
	go func() { _, b := get(t, rt, "/apis/example.org/v1", ""); done <- b }()
	<-g.entered // the request is in flight: its generation is recorded
	c.Reset()   // a CRD event lands while it is in flight
	g.mu.Lock()
	g.body = "FRESH"
	g.mu.Unlock()
	close(g.release)
	if b := <-done; b != "STALE" {
		t.Fatalf("the in-flight caller must still get its own response, got %q", b)
	}
	// The stale response must NOT have been stored: the next request reaches the server.
	if _, b := get(t, rt, "/apis/example.org/v1", ""); b != "FRESH" {
		t.Errorf("a response that crossed an invalidation was cached: got %q, want FRESH", b)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	t.Logf("inner calls: %d (1 stale in flight + 1 refetch)", g.calls)
	if g.calls != 2 {
		t.Errorf("inner calls = %d, want 2", g.calls)
	}
}

func TestNon200IsNeverCached(t *testing.T) {
	f := newFakeAPI(t)
	base, _ := cachedBase(t, f)
	rt, err := rest.TransportFor(base)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, rt, f.URL+"/apis/new.group/v1", ""); code != 404 {
		t.Fatalf("precondition: %d", code)
	}
	if code, _ := get(t, rt, f.URL+"/apis/new.group/v1", ""); code != 404 {
		t.Fatalf("still absent: %d", code)
	}
	if got := f.count("/apis/new.group/v1"); got != 2 {
		t.Errorf("a 404 was cached: server saw %d requests, want 2", got)
	}
	f.mu.Lock()
	f.groupUp = true // the group appears
	f.mu.Unlock()
	code, body := get(t, rt, f.URL+"/apis/new.group/v1", "")
	if code != 200 || !strings.Contains(body, "new.group/v1") {
		t.Errorf("the new group must be seen at once, got %d %q", code, body)
	}
	// And now that it is a 200 it IS cached.
	get(t, rt, f.URL+"/apis/new.group/v1", "")
	t.Logf("per-path requests:%s", f.dump())
	if got := f.count("/apis/new.group/v1"); got != 3 {
		t.Errorf("server saw %d requests, want 3 (404, 404, 200; then a hit)", got)
	}
}

func TestAcceptKeysTheEntry(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Header.Get("Accept")]++
		mu.Unlock()
		ct := "application/json"
		if strings.Contains(r.Header.Get("Accept"), "apidiscovery") {
			ct = "application/json;g=apidiscovery.k8s.io;v=v2;as=APIGroupDiscoveryList"
		}
		w.Header().Set("Content-Type", ct)
		io.WriteString(w, "body-for:"+r.Header.Get("Accept"))
	}))
	defer srv.Close()
	c := discoverycache.New(0, 0, nil)
	cfg := &rest.Config{Host: srv.URL}
	_ = c.Install(cfg)
	rt, _ := rest.TransportFor(cfg)

	agg := "application/json;g=apidiscovery.k8s.io;v=v2;as=APIGroupDiscoveryList,application/json"
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest("GET", srv.URL+"/apis", nil)
		req.Header.Set("Accept", agg)
		r1, _ := rt.RoundTrip(req)
		b1, _ := io.ReadAll(r1.Body)
		req2, _ := http.NewRequest("GET", srv.URL+"/apis", nil)
		req2.Header.Set("Accept", "application/json")
		r2, _ := rt.RoundTrip(req2)
		b2, _ := io.ReadAll(r2.Body)
		if string(b1) != "body-for:"+agg || !strings.Contains(r1.Header.Get("Content-Type"), "apidiscovery") {
			t.Fatalf("aggregated Accept cross-served: %q %q", b1, r1.Header.Get("Content-Type"))
		}
		if string(b2) != "body-for:application/json" || r2.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("plain Accept cross-served: %q %q", b2, r2.Header.Get("Content-Type"))
		}
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("server saw per Accept: %v", seen)
	if len(seen) != 2 || seen[agg] != 1 || seen["application/json"] != 1 {
		t.Errorf("want one fetch per distinct Accept, got %v", seen)
	}
}

func TestResourceReadsAreNeverCached(t *testing.T) {
	f := newFakeAPI(t)
	base, _ := cachedBase(t, f)
	rt, _ := rest.TransportFor(base)
	paths := []string{
		"/api/v1/namespaces/ns/secrets/s",           // a resource GET
		"/api/v1/namespaces/ns/secrets",             // a list
		"/apis/example.org/v1/namespaces/ns/foos/x", // a custom resource GET
		"/openapi/v3",
		"/version?foo=1", // a query string client-go does not send
	}
	for _, p := range paths {
		for i := 0; i < 2; i++ {
			get(t, rt, f.URL+p, "")
		}
	}
	t.Logf("per-path requests (each requested twice):%s", f.dump())
	for _, p := range []string{"/api/v1/namespaces/ns/secrets/s", "/api/v1/namespaces/ns/secrets",
		"/apis/example.org/v1/namespaces/ns/foos/x", "/openapi/v3", "/version"} {
		if got := f.count(p); got != 2 {
			t.Errorf("%s reached the server %d times, want 2 (never cached)", p, got)
		}
	}
	// Non-GET never cached either.
	req, _ := http.NewRequest("POST", f.URL+"/version", strings.NewReader("{}"))
	for i := 0; i < 2; i++ {
		r, err := rt.RoundTrip(req.Clone(context.Background()))
		if err == nil {
			r.Body.Close()
		}
	}
}

func TestCacheable(t *testing.T) {
	yes := []string{"/version", "/api", "/apis", "/api/v1", "/apis/example.org/v1", "/apis/apps/v1"}
	no := []string{"/", "/api/v1/", "/api/v1/namespaces", "/apis/apps", "/apis/apps/v1/deployments",
		"/apis/apps/v1/", "/apis//v1", "/openapi/v3", "/version/", "/apis/", "/healthz", "/api/v1/secrets"}
	for _, p := range yes {
		req, _ := http.NewRequest("GET", "http://x"+p, nil)
		if !discoverycache.Cacheable(req) {
			t.Errorf("%s should be cacheable", p)
		}
	}
	for _, p := range no {
		req, _ := http.NewRequest("GET", "http://x"+p, nil)
		if discoverycache.Cacheable(req) {
			t.Errorf("%s must not be cacheable", p)
		}
	}
	req, _ := http.NewRequest("GET", "http://x/version?x=1", nil)
	if discoverycache.Cacheable(req) {
		t.Error("a foreign query string must not be cacheable")
	}
	req, _ = http.NewRequest("GET", "http://x/version?timeout=32s", nil)
	if !discoverycache.Cacheable(req) {
		t.Error("the timeout client-go adds must stay cacheable")
	}
	req, _ = http.NewRequest("GET", "http://x/version?timeout=32s&x=1", nil)
	if discoverycache.Cacheable(req) {
		t.Error("timeout plus anything else must not be cacheable")
	}
	req, _ = http.NewRequest("POST", "http://x/version", nil)
	if discoverycache.Cacheable(req) {
		t.Error("a POST must not be cacheable")
	}
}

func TestTTLExpires(t *testing.T) {
	var calls int
	inner := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("x")), Request: req}, nil
	})
	c := discoverycache.New(time.Minute, 0, nil)
	now := time.Now()
	discoverycache.SetNow(c, func() time.Time { return now })
	rt := c.Wrap(inner)
	get(t, rt, "/version", "")
	get(t, rt, "/version", "")
	if calls != 1 {
		t.Fatalf("calls=%d want 1", calls)
	}
	now = now.Add(2 * time.Minute)
	get(t, rt, "/version", "")
	if calls != 2 {
		t.Errorf("calls=%d after TTL, want 2", calls)
	}
}

func TestTTLIsBounded(t *testing.T) {
	for _, tc := range []struct{ in, want time.Duration }{
		{0, discoverycache.DefaultTTL}, {time.Second, discoverycache.MinTTL}, {100 * time.Hour, discoverycache.MaxTTL},
		{time.Minute, time.Minute},
	} {
		if got := discoverycache.TTL(discoverycache.New(tc.in, 0, nil)); got != tc.want {
			t.Errorf("New(%v) ttl = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestOverflowEvictsAndStaysBounded(t *testing.T) {
	inner := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("x")), Request: req}, nil
	})
	c := discoverycache.New(0, 4, nil)
	rt := c.Wrap(inner)
	for i := 0; i < 50; i++ {
		get(t, rt, fmt.Sprintf("/apis/g%d/v1", i), "")
		if n := discoverycache.Len(c); n > 4 {
			t.Fatalf("cache grew to %d entries, cap is 4", n)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInstallRefusesAnImpersonatingConfig(t *testing.T) {
	c := discoverycache.New(0, 0, nil)
	for _, cfg := range []*rest.Config{
		{Impersonate: rest.ImpersonationConfig{UserName: "u"}},
		{Impersonate: rest.ImpersonationConfig{Groups: []string{"g"}}},
		{Impersonate: rest.ImpersonationConfig{UID: "1"}},
	} {
		if err := c.Install(cfg); err == nil {
			t.Errorf("Install accepted %+v", cfg.Impersonate)
		}
		if cfg.WrapTransport != nil {
			t.Error("a refused config must be left untouched")
		}
	}
}

type countingObserver struct{ hit, miss, inv int }

func (o *countingObserver) Hit()              { o.hit++ }
func (o *countingObserver) Miss()             { o.miss++ }
func (o *countingObserver) Invalidate(string) { o.inv++ }

func TestObserverCounts(t *testing.T) {
	o := &countingObserver{}
	inner := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("x")), Request: req}, nil
	})
	c := discoverycache.New(0, 0, o)
	rt := c.Wrap(inner)
	get(t, rt, "/version", "")
	get(t, rt, "/version", "")
	c.Reset()
	if o.hit != 1 || o.miss != 1 || o.inv != 1 {
		t.Errorf("hit/miss/inv = %d/%d/%d, want 1/1/1", o.hit, o.miss, o.inv)
	}
}

func TestConcurrentUse(t *testing.T) {
	f := newFakeAPI(t)
	base, c := cachedBase(t, f)
	rt, _ := rest.TransportFor(base)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if (i+j)%7 == 0 {
					c.Reset()
				}
				if code, _ := get(t, rt, f.URL+"/apis/example.org/v1", ""); code != 200 {
					t.Errorf("code %d", code)
				}
			}
		}(i)
	}
	wg.Wait()
}
