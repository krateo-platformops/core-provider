package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	helmv3 "github.com/krateo-platformops/plumbing/helm/v3"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
)

// crdRig is a stub API server that serves the CRD list and a CRD watch the test drives, and a few
// discovery documents it counts. main's own wiring (setupDiscoveryCache + helmClientOptions) is
// pointed at it, so a CRD event reaches the cache through plumbing's real WithCRDInformer path, not
// through an informer the test builds itself.
type crdRig struct {
	srv      *httptest.Server
	events   chan []byte
	mu       sync.Mutex
	counts   map[string]int
	watching int
}

const crdPath = "/apis/apiextensions.k8s.io/v1/customresourcedefinitions"

func newCRDRig(t *testing.T) *crdRig {
	t.Helper()
	r := &crdRig{events: make(chan []byte, 16), counts: map[string]int{}}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Path == crdPath {
			if req.URL.Query().Get("watch") == "true" {
				r.mu.Lock()
				r.watching++
				r.mu.Unlock()
				w.WriteHeader(http.StatusOK)
				// client-go 0.37 opens the list as a watch (sendInitialEvents) and treats the informer
				// as synced only at this bookmark; with nothing to list, it is the whole initial state.
				io.WriteString(w, `{"type":"BOOKMARK","object":{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"resourceVersion":"1","annotations":{"k8s.io/initial-events-end":"true"}}}}`+"\n")
				w.(http.Flusher).Flush()
				for {
					select {
					case ev := <-r.events:
						w.Write(append(ev, '\n'))
						w.(http.Flusher).Flush()
					case <-req.Context().Done():
						return
					}
				}
			}
			io.WriteString(w, `{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinitionList","metadata":{"resourceVersion":"1"},"items":[]}`)
			return
		}
		r.mu.Lock()
		r.counts[req.URL.Path]++
		r.mu.Unlock()
		switch req.URL.Path {
		case "/version":
			io.WriteString(w, `{"major":"1","minor":"30","gitVersion":"v1.30.0"}`)
		case "/apis/example.org/v1":
			io.WriteString(w, `{"kind":"APIResourceList","groupVersion":"example.org/v1","resources":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","code":404}`)
		}
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *crdRig) count(p string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counts[p]
}

func (r *crdRig) send(t *testing.T, typ string, crd *apixv1.CustomResourceDefinition) {
	t.Helper()
	crd.TypeMeta = metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "CustomResourceDefinition"}
	b, err := json.Marshal(map[string]any{"type": typ, "object": crd})
	if err != nil {
		t.Fatal(err)
	}
	r.events <- b
}

func testCRD(rv string, established apixv1.ConditionStatus, transition string) *apixv1.CustomResourceDefinition {
	return &apixv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "foos.example.org", ResourceVersion: rv, UID: "u1"},
		Spec: apixv1.CustomResourceDefinitionSpec{Group: "example.org", Scope: apixv1.NamespaceScoped,
			Names: apixv1.CustomResourceDefinitionNames{Plural: "foos", Kind: "Foo"}},
		Status: apixv1.CustomResourceDefinitionStatus{Conditions: []apixv1.CustomResourceDefinitionCondition{
			{Type: apixv1.Established, Status: established, Reason: transition},
			{Type: apixv1.NamesAccepted, Status: apixv1.ConditionTrue},
		}},
	}
}

// startMainWiring builds the cache and the helm client exactly as main does, against the rig, and
// returns a discovery client that goes through the same (cache-wrapped) config.
func startMainWiring(t *testing.T, r *crdRig) discovery.DiscoveryInterface {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	cfg := &rest.Config{Host: r.srv.URL, QPS: -1}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	also, err := setupDiscoveryCache(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	if len(also) != 1 {
		t.Fatalf("setupDiscoveryCache returned %d invalidators, want the cache", len(also))
	}
	c, err := helmv3.NewClient(cfg, helmClientOptions(cfg, log, also)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		w := r.watching
		r.mu.Unlock()
		if w > 0 {
			return dc
		}
		if time.Now().After(deadline) {
			t.Fatal("the CRD informer never opened its watch")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func lookup(t *testing.T, dc discovery.DiscoveryInterface) {
	t.Helper()
	if _, err := dc.ServerResourcesForGroupVersion("example.org/v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := dc.ServerVersion(); err != nil {
		t.Fatal(err)
	}
}

// invalidated warms the cache, runs trigger, and reports whether a later lookup reached the server.
func invalidated(t *testing.T, r *crdRig, dc discovery.DiscoveryInterface, wait time.Duration, trigger func()) bool {
	t.Helper()
	lookup(t, dc)
	before := r.count("/apis/example.org/v1")
	lookup(t, dc)
	if got := r.count("/apis/example.org/v1"); got != before {
		t.Fatalf("precondition: the second lookup must be a hit, server saw %d then %d", before, got)
	}
	trigger()
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		lookup(t, dc)
		if r.count("/apis/example.org/v1") > before {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func TestCRDAddSpecChangeAndDeleteInvalidateThroughWithCRDInformer(t *testing.T) {
	r := newCRDRig(t)
	dc := startMainWiring(t, r)

	if !invalidated(t, r, dc, 5*time.Second, func() { r.send(t, "ADDED", testCRD("2", apixv1.ConditionFalse, "a")) }) {
		t.Fatalf("a CRD add did not invalidate the discovery cache; per-path: /apis/example.org/v1=%d", r.count("/apis/example.org/v1"))
	}
	if !invalidated(t, r, dc, 5*time.Second, func() {
		c := testCRD("3", apixv1.ConditionFalse, "a")
		c.Spec.Names.ShortNames = []string{"f"}
		r.send(t, "MODIFIED", c)
	}) {
		t.Fatal("a CRD spec change did not invalidate the discovery cache")
	}
	if !invalidated(t, r, dc, 5*time.Second, func() { r.send(t, "DELETED", testCRD("4", apixv1.ConditionFalse, "a")) }) {
		t.Fatal("a CRD delete did not invalidate the discovery cache")
	}
	t.Logf("server saw /apis/example.org/v1 %d times, /version %d times", r.count("/apis/example.org/v1"), r.count("/version"))
}

func TestEstablishedFlippingTrueInvalidatesTheCache(t *testing.T) {
	r := newCRDRig(t)
	dc := startMainWiring(t, r)
	r.send(t, "ADDED", testCRD("2", apixv1.ConditionFalse, "NotYet"))
	time.Sleep(300 * time.Millisecond) // the Add's own reset lands before the cache is warmed below

	if !invalidated(t, r, dc, 5*time.Second, func() {
		r.send(t, "MODIFIED", testCRD("3", apixv1.ConditionTrue, "NotYet")) // only Established changes
	}) {
		t.Fatal("Established False -> True did not invalidate the discovery cache")
	}
}

func TestStatusWriteThatChangesNoServedStateDoesNotInvalidate(t *testing.T) {
	// The control: the invalidation above is the served-state trigger, not "every event invalidates".
	r := newCRDRig(t)
	dc := startMainWiring(t, r)
	r.send(t, "ADDED", testCRD("2", apixv1.ConditionTrue, "a"))
	time.Sleep(300 * time.Millisecond)

	if invalidated(t, r, dc, time.Second, func() {
		r.send(t, "MODIFIED", testCRD("3", apixv1.ConditionTrue, "only-a-reason-changed"))
	}) {
		t.Fatal("a status write that changes no served state invalidated the cache")
	}
}
