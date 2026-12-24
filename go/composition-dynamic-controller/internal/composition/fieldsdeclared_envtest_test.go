//go:build envtest

package composition

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"k8s.io/client-go/rest"
)

// questions counts the dry runs and answers the ones for `refuse` itself.
type questions struct {
	mu     sync.Mutex
	asked  []string
	refuse string
}

func (q *questions) install(cfg *rest.Config) *rest.Config {
	cfg = rest.CopyConfig(cfg)
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodPatch || r.URL.Query().Get("dryRun") != "All" {
				return next.RoundTrip(r)
			}
			q.mu.Lock()
			q.asked = append(q.asked, r.URL.Path)
			refuse := q.refuse != "" && strings.HasSuffix(r.URL.Path, q.refuse)
			q.mu.Unlock()
			if !refuse {
				return next.RoundTrip(r)
			}
			return &http.Response{StatusCode: 403, Status: "403 Forbidden", Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
				Body: io.NopCloser(bytes.NewReader([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403,"message":"topsecret"}`)))}, nil
		})
	})
	return cfg
}

func (q *questions) take() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	a := q.asked
	q.asked = nil
	return a
}

// A chart with fields its kinds do not have, one of them in a hook, works as before: the release is deployed and
// Ready says so. The condition names the fields, and the server is asked once.
func TestEnvtest_FieldsDeclared(t *testing.T) {
	e := start636(t)
	a := e.arm(t, "fields", getter636{ann: map[string]string{}})
	q := &questions{}
	a.h.kubeconfig = q.install(e.cfg)
	a.firstInstall(false)
	q.take()

	observe := func(what string) {
		t.Helper()
		if _, err := a.h.Observe(e.ctx, a.get()); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	is := func(what, status, reason string, says ...string) {
		t.Helper()
		c := condOf(a.get(), "FieldsDeclared")
		if c == nil || string(c.Status) != status || c.Reason != reason {
			t.Fatalf("%s: %+v, want %s/%s", what, c, status, reason)
		}
		t.Logf("SAMPLE %s: %s", what, c.Message)
		for _, s := range says {
			if !strings.Contains(c.Message, s) {
				t.Errorf("%s: the message does not say %q", what, s)
			}
		}
	}

	observe("a chart without a fault")
	is("a chart without a fault", "True", "AllDeclared")
	first := q.take()
	if len(first) < 5 {
		t.Fatalf("control: asked about %v, want every object and hook", first)
	}
	observe("again")
	if again := q.take(); len(again) != 0 {
		t.Errorf("an unchanged release was asked about again: %v", again)
	}

	hook := strings.Replace(hookCM636("upgrade-ran", "post-upgrade", 1, "{{ .Release.Namespace }}"), "\ndata:\n", "\nhookBogus: 1\ndata:\n", 1)
	a.getter(func(g *getter636) {
		g.url = serveChart636(t, "0.1.1", map[string]string{"svc.yaml": "apiVersion: v1\nkind: Service\nmetadata:\n  name: odd\n  namespace: {{ .Release.Namespace }}\nspec:\n  bogusField: 1\n  ports:\n  - name: web\n    port: 80\n", "upg.yaml": hook})
		g.version, g.definitionVersion = "0.1.1", "0.1.1"
	})
	observe("fields the kinds do not have")
	is("fields the kinds do not have", "False", "UndeclaredFields", "Service/odd", ".spec.bogusField", "ConfigMap/upgrade-ran .(name-withheld)", "2 of the chart's")
	if a.history() != "1:superseded 2:deployed" || !a.cm("upgrade-ran") {
		t.Errorf("the check changed what the pass does: history %s", a.history())
	}
	q.take()
	observe("the pass after")
	is("the pass after", "False", "UndeclaredFields", "Service/odd")
	if a.ready() != "True/Available" {
		t.Errorf("Ready is %s: the condition is a report only", a.ready())
	}
	if again := q.take(); len(again) != 0 {
		t.Errorf("asked again: %v", again)
	}

	a.getter(func(g *getter636) {
		g.url = serveChart636(t, "0.1.2", map[string]string{"app2.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: app2\n  namespace: {{ .Release.Namespace }}\n"})
		g.version, g.definitionVersion = "0.1.2", "0.1.2"
	})
	q.mu.Lock()
	q.refuse = "/configmaps/app2"
	q.mu.Unlock()
	observe("a question that is refused")
	is("a question that is refused", "Unknown", "NotChecked", "ConfigMap/app2 (the server refused the dry run with HTTP 403)")
	if c := condOf(a.get(), "FieldsDeclared"); strings.Contains(c.Message, "topsecret") {
		t.Error("the server's sentence is repeated")
	}
	if a.history() != "1:superseded 2:superseded 3:deployed" {
		t.Errorf("history %s", a.history())
	}
}
