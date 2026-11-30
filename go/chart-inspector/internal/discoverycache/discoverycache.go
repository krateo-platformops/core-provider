// Package discoverycache caches Kubernetes API DISCOVERY responses at the HTTP layer of
// chart-inspector's clients (core-provider#534).
//
// WHY HTTP AND NOT A CLIENT. helm's template `lookup` builds a fresh discovery client from the
// render's rest.Config for every call (helm pkg/engine/lookup_func.go getAPIResourceForGVK) and
// helm's per-render capability check calls Invalidate() on the shared discovery client
// (pkg/action/action.go getCapabilities). Neither takes an injected cache, so the only seam every one
// of those clients passes through is the config's WrapTransport. Measured on 2.13.149 with 45 cdcs: ~217
// of ~613 reads per 60 s pass were discovery.
//
// WHAT IS CACHED: a successful (200) GET, with no query string except the `timeout` client-go itself
// adds to every discovery request when its client has a Timeout (it is not part of the key: it does not
// change the answer), of exactly /version, /api, /apis,
// /api/v1 or /apis/<group>/<version>. Nothing else, ever: no resource read, no list, no /openapi.
// The key is path plus the Accept header, because client-go asks for aggregated discovery with
// specific Accept values and the Content-Type of the answer must match what was asked.
//
// IDENTITY. The cache is per process and keyed on path+Accept only, which is correct ONLY because
// every client in chart-inspector authenticates as the same identity: its ServiceAccount, no
// impersonation. Install refuses a config that impersonates, and a source-level test pins that no
// chart-inspector code sets Impersonate, so a future impersonating client cannot share discovery.
//
// FRESHNESS. Everything is dropped on a CRD add, spec change or delete (Reset, wired to the CRD
// informer in main.go) and entries expire after a TTL. A response that was requested BEFORE an
// invalidation is not stored when it returns AFTER it (generation counter). Errors, non-200s and
// 404s are never stored, so a 404 for a group-version that does not exist yet cannot stick.
// Staleness is therefore bounded by the TTL for changes a CRD event does not cover (aggregated
// APIServices, built-in groups after an upgrade, a CRD becoming Established after its Add event).
package discoverycache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	helmv3 "github.com/krateo-platformops/plumbing/helm/v3"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	"k8s.io/client-go/rest"
)

// WatchCRDs empties the cache on every CRD add, spec change and delete, using plumbing's own CRD
// informer (the one helm's RESTMapper reset hangs off) so both see the same events by the same
// filter. plumbing's WithCRDInformer has no hook for a second invalidator, hence a second informer.
// It runs until ctx is done.
func (c *Cache) WatchCRDs(ctx context.Context, cli apiextclient.Interface, resync time.Duration, logf func(format string, v ...interface{})) error {
	return helmv3.NewCRDInformer(resync, cli, c, logf).Start(ctx)
}

const (
	// DefaultTTL is the staleness bound for changes no CRD event announces.
	DefaultTTL = 5 * time.Minute
	// MinTTL and MaxTTL bound the configured TTL.
	MinTTL = 10 * time.Second
	MaxTTL = time.Hour
	// DefaultMaxEntries bounds the number of cached responses. On overflow everything is evicted.
	DefaultMaxEntries = 1024
	// maxBody is the largest response stored. Discovery documents are far smaller.
	maxBody = 32 << 20
)

// Observer receives cache events for metrics. Any method may be a no-op.
type Observer interface {
	Hit()
	Miss()
	Invalidate(reason string)
}

type key struct{ path, accept string }

type entry struct {
	body        []byte
	contentType string
	stored      time.Time
}

// Cache is a concurrency-safe discovery response cache.
type Cache struct {
	ttl        time.Duration
	maxEntries int
	now        func() time.Time
	obs        Observer

	mu      sync.Mutex
	gen     uint64
	entries map[key]entry
}

// New returns a Cache. ttl is clamped to [MinTTL, MaxTTL]; a zero ttl means DefaultTTL.
// maxEntries <= 0 means DefaultMaxEntries. obs may be nil.
func New(ttl time.Duration, maxEntries int, obs Observer) *Cache {
	if ttl == 0 {
		ttl = DefaultTTL
	}
	if ttl < MinTTL {
		ttl = MinTTL
	}
	if ttl > MaxTTL {
		ttl = MaxTTL
	}
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	return &Cache{ttl: ttl, maxEntries: maxEntries, now: time.Now, obs: obs, entries: map[key]entry{}}
}

// Reset drops every entry and advances the generation, so a response already in flight is not
// stored when it returns. It is the invalidator the CRD informer calls.
func (c *Cache) Reset() { c.invalidate("crd-event") }

func (c *Cache) invalidate(reason string) {
	c.mu.Lock()
	c.gen++
	c.entries = map[key]entry{}
	c.mu.Unlock()
	if c.obs != nil {
		c.obs.Invalidate(reason)
	}
}

// Install wraps cfg's transport with the cache. It composes with any WrapTransport already set
// (the cache becomes the inner wrapper, so a later wrapper such as the render's tracer still sees
// every request). It refuses a config that impersonates: see the package comment.
func (c *Cache) Install(cfg *rest.Config) error {
	if cfg.Impersonate.UserName != "" || cfg.Impersonate.UID != "" ||
		len(cfg.Impersonate.Groups) > 0 || len(cfg.Impersonate.Extra) > 0 {
		return errors.New("discoverycache: refusing to cache discovery for an impersonating client: " +
			"the cache is keyed on path and Accept only and would share one identity's discovery with another")
	}
	cfg.Wrap(c.Wrap)
	return nil
}

// Wrap returns a RoundTripper that serves cacheable discovery GETs from the cache.
func (c *Cache) Wrap(rt http.RoundTripper) http.RoundTripper {
	return &roundTripper{c: c, next: rt}
}

type roundTripper struct {
	c    *Cache
	next http.RoundTripper
}

// Cacheable reports whether a request is one of the discovery GETs the cache may hold.
func Cacheable(req *http.Request) bool {
	if req.Method != http.MethodGet || req.URL == nil || req.URL.Fragment != "" || !onlyTimeoutQuery(req.URL.RawQuery) {
		return false
	}
	switch p := req.URL.Path; p {
	case "/version", "/api", "/apis", "/api/v1":
		return true
	default:
		rest, ok := strings.CutPrefix(p, "/apis/")
		if !ok {
			return false
		}
		parts := strings.Split(rest, "/")
		return len(parts) == 2 && parts[0] != "" && parts[1] != ""
	}
}

// onlyTimeoutQuery accepts an empty query or exactly one parameter, `timeout`: client-go puts it on
// every request of a client with a Timeout (discovery clients default to 32 s). Anything else is not
// a discovery request this cache understands.
func onlyTimeoutQuery(raw string) bool {
	if raw == "" {
		return true
	}
	q, err := url.ParseQuery(raw)
	if err != nil || len(q) != 1 {
		return false
	}
	_, ok := q["timeout"]
	return ok
}

func (rt *roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !Cacheable(req) {
		return rt.next.RoundTrip(req)
	}
	c := rt.c
	k := key{path: req.URL.Path, accept: req.Header.Get("Accept")}

	c.mu.Lock()
	gen := c.gen
	e, ok := c.entries[k]
	if ok && c.now().Sub(e.stored) > c.ttl {
		delete(c.entries, k)
		ok = false
	}
	c.mu.Unlock()
	if ok {
		if c.obs != nil {
			c.obs.Hit()
		}
		return e.response(req), nil
	}
	if c.obs != nil {
		c.obs.Miss()
	}

	resp, err := rt.next.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("discoverycache: reading %s: %w", req.URL.Path, err)
	}
	fresh := entry{body: body, contentType: resp.Header.Get("Content-Type"), stored: c.now()}
	if len(body) <= maxBody {
		c.store(k, gen, fresh)
	}
	// Hand the caller what was read, whether or not it was stored.
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// store keeps e only if no invalidation happened since the request that produced it started.
func (c *Cache) store(k key, gen uint64, e entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen != c.gen {
		return
	}
	if _, exists := c.entries[k]; !exists && len(c.entries) >= c.maxEntries {
		c.entries = map[key]entry{}
		if c.obs != nil {
			c.obs.Invalidate("overflow")
		}
	}
	c.entries[k] = e
}

func (e entry) response(req *http.Request) *http.Response {
	h := http.Header{}
	if e.contentType != "" {
		h.Set("Content-Type", e.contentType)
	}
	return &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        h,
		Body:          io.NopCloser(bytes.NewReader(e.body)),
		ContentLength: int64(len(e.body)),
		Request:       req,
	}
}
