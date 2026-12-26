//go:build envtest

package composition

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

const ownerName1075, ownerNamespace1075 = "meta.helm.sh/release-name", "meta.helm.sh/release-namespace"

// ownerLookups records how the revisions of a release in namespace are asked for, and refuses it when told to.
type ownerLookups struct {
	namespace string
	mu        sync.Mutex
	accept    []string
	refuse    bool
}

func (o *ownerLookups) install(cfg *rest.Config) *rest.Config {
	cfg = rest.CopyConfig(cfg)
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/api/v1/namespaces/"+o.namespace+"/secrets" {
				return next.RoundTrip(r)
			}
			o.mu.Lock()
			o.accept = append(o.accept, r.Header.Get("Accept"))
			refuse := o.refuse
			o.mu.Unlock()
			if !refuse {
				return next.RoundTrip(r)
			}
			return &http.Response{StatusCode: 403, Status: "403 Forbidden", Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
				Body: io.NopCloser(bytes.NewReader([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403,"message":"no"}`)))}, nil
		})
	})
	return cfg
}

// Two applications whose charts render one object: each says whose it also is, and works as before.
func TestEnvtest_1075_SharedObjectsAreNamed(t *testing.T) {
	const nsA, nsB, nsC, nsOther = "share-a", "share-b", "share-c", "share-other"
	e := start636(t)
	shared := map[string]string{"shared.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: shared\n  namespace: " + nsA + "\ndata:\n  k: v\n"}
	a := e.arm(t, nsA, getter636{url: serveChart636(t, "0.1.0", shared), ann: map[string]string{}})
	a.firstInstall(false)
	if n := a.h.shared.counts(); n[ownerExists]+n[ownerGone]+n[ownerUnknown]+n[objectUnread] != 0 {
		t.Fatalf("control: nobody shares anything yet: %v", n)
	}
	b := e.arm(t, nsB, getter636{ann: map[string]string{}})
	b.firstInstall(false)

	pass := func(x *arm636, what string, want map[string]int) string {
		t.Helper()
		if _, err := x.h.Observe(e.ctx, x.get()); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		got := x.h.shared.counts()
		for _, k := range []string{ownerExists, ownerGone, ownerUnknown, objectUnread} {
			if got[k] != want[k] {
				t.Errorf("%s: %s=%d, want %d", what, k, got[k], want[k])
			}
		}
		var named string
		for _, s := range strings.Split(x.drainEvents(), "|") {
			if strings.Contains(s, reasonObjectsShared) {
				named += s
				for _, ns := range []string{nsB, nsC, nsOther} {
					if x.ns != ns && strings.Contains(s, ns) {
						t.Errorf("%s: the event names namespace %s: %s", what, ns, s)
					}
				}
			}
		}
		t.Logf("SAMPLE %s: %s", what, named)
		return named
	}
	names := func(event string, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(event, p) {
				t.Errorf("the event does not say %q: %s", p, event)
			}
		}
	}
	owner := func() string {
		return a.cmGet("shared").Annotations[ownerName1075]
	}

	b.getter(func(g *getter636) {
		g.url = serveChart636(t, "0.1.1", shared)
		g.version, g.definitionVersion = "0.1.1", "0.1.1"
	})
	names(pass(b, "b's update takes a's object", map[string]int{ownerExists: 1}),
		"configmaps "+nsA+"/shared", "a release in another namespace")
	if b.ready() != "True/Available" || b.history() != "1:superseded 2:deployed" || owner() != b.relName() {
		t.Errorf("the report changed what the pass does: %s, history %s, owner %s", b.ready(), b.history(), owner())
	}
	if ev := pass(b, "b again", nil); ev != "" {
		t.Errorf("said again: %s", ev)
	}
	names(pass(a, "a, whose object it was", map[string]int{ownerExists: 1}), "a release in another namespace")

	// The third application meets it in its install.
	c := e.arm(t, nsC, getter636{url: serveChart636(t, "0.1.0", shared), ann: map[string]string{}})
	c.firstInstall(false) // it drops the events
	if n := c.h.shared.counts(); n[ownerExists] != 1 {
		t.Errorf("an install: %v", n)
	}

	// The marks of a release that is gone belong to nobody, and "could not ask" is not "gone".
	if _, err := e.kube.CoreV1().Namespaces().Create(e.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsOther}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	mark := func() {
		t.Helper()
		cm := a.cmGet("shared")
		cm.Annotations[ownerName1075], cm.Annotations[ownerNamespace1075] = "former", nsOther
		if _, err := e.kube.CoreV1().ConfigMaps(nsA).Update(e.ctx, cm, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	o := &ownerLookups{namespace: nsOther}
	a.h.kubeconfig = o.install(e.cfg)
	mark()
	if ev := pass(a, "a release that is gone", map[string]int{ownerGone: 1}); ev != "" {
		t.Errorf("an object of a release that is gone is reported as shared: %s", ev)
	}
	o.refuse = true
	mark()
	names(pass(a, "a release that cannot be looked up", map[string]int{ownerUnknown: 1}), "a release in another namespace, which could not be looked up")
	if len(o.accept) != 2 {
		t.Errorf("asked %d times, want once per pass", len(o.accept))
	}
	for _, s := range o.accept {
		if !strings.Contains(s, "PartialObjectMetadata") {
			t.Errorf("the revisions were asked for with their content: %s", s)
		}
	}
}
