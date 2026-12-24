//go:build envtest

package composition

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

// questions records the reads of the published schemas and answers the ones for `refuse` itself. A write that is
// a dry run would be a question too: admission webhooks and the audit log see it.
type questions struct {
	mu     sync.Mutex
	asked  []string
	dryRun []string
	refuse string
}

func (q *questions) install(cfg *rest.Config) *rest.Config {
	cfg = rest.CopyConfig(cfg)
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			q.mu.Lock()
			defer q.mu.Unlock()
			if r.URL.Query().Get("dryRun") != "" {
				q.dryRun = append(q.dryRun, r.Method+" "+r.URL.Path)
			}
			if !strings.HasPrefix(r.URL.Path, "/openapi/v3") {
				q.mu.Unlock()
				defer q.mu.Lock()
				return next.RoundTrip(r)
			}
			q.asked = append(q.asked, r.URL.Path)
			if q.refuse == "" || !strings.HasSuffix(r.URL.Path, q.refuse) {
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
// Ready says so. The condition names the fields, the server is asked once per content, and only reads are sent.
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
	if len(first) < 2 {
		t.Fatalf("control: read %v, want the index and a schema", first)
	}
	at := func() time.Time { return a.h.fields.by[a.get().GetUID()].at } // Helm reads schemas too: requests do not tell
	checked := at()
	observe("again")
	if at() != checked {
		t.Error("an unchanged release was checked again")
	}

	hook := strings.Replace(hookCM636("upgrade-ran", "post-upgrade", 1, "{{ .Release.Namespace }}"), "\ndata:\n", "\nhookBogus: 1\ndata:\n", 1)
	a.getter(func(g *getter636) {
		g.url = serveChart636(t, "0.1.1", map[string]string{"svc.yaml": "apiVersion: v1\nkind: Service\nmetadata:\n  name: odd\n  namespace: {{ .Release.Namespace }}\nspec:\n  bogusField: 1\n  ports:\n  - name: web\n    port: 80\n    wrong: x\n", "upg.yaml": hook,
			"sec.yaml": "apiVersion: v1\nkind: Secret\nmetadata:\n  name: flat\n  namespace: {{ .Release.Namespace }}\nhunter2: x\n"})
		g.version, g.definitionVersion = "0.1.1", "0.1.1"
	})
	observe("fields the kinds do not have")
	is("fields the kinds do not have", "False", "UndeclaredFields", "Service/odd", ".spec.bogusField",
		"ConfigMap/upgrade-ran (a field whose name is not shown)", "Secret/flat (a field whose name is not shown)", "3 of the chart's")
	if c := condOf(a.get(), "FieldsDeclared"); strings.Contains(c.Message, "hunter2") || strings.Contains(c.Message, "hookBogus") {
		t.Errorf("a key of a Secret or ConfigMap is shown: %s", c.Message)
	}
	if a.history() != "1:superseded 2:deployed" || !a.cm("upgrade-ran") {
		t.Errorf("the check changed what the pass does: history %s", a.history())
	}
	checked = at()
	observe("the pass after")
	is("the pass after", "False", "UndeclaredFields", "Service/odd")
	if a.ready() != "True/Available" {
		t.Errorf("Ready is %s: the condition is a report only", a.ready())
	}
	if at() != checked {
		t.Error("checked again")
	}

	next := func(version, object string) {
		a.getter(func(g *getter636) {
			g.url = serveChart636(t, version, map[string]string{"app2.yaml": object})
			g.version, g.definitionVersion = version, version
		})
	}
	next("0.1.2", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: app2\n  namespace: {{ .Release.Namespace }}\n")
	a.h.fields.schemas.by = nil // as a minute later
	q.mu.Lock()
	q.refuse = "/openapi/v3/api/v1"
	q.mu.Unlock()
	observe("schemas that cannot be read")
	is("schemas that cannot be read", "Unknown", "NotChecked", "ConfigMap/app2 (the server's schemas could not be read)")
	if c := condOf(a.get(), "FieldsDeclared"); strings.Contains(c.Message, "topsecret") {
		t.Error("the server's sentence is repeated")
	}
	q.mu.Lock()
	q.refuse = ""
	if len(q.dryRun) != 0 {
		t.Errorf("sent as a write: %v", q.dryRun)
	}
	q.mu.Unlock()
	if a.history() != "1:superseded 2:superseded 3:deployed" {
		t.Errorf("history %s", a.history())
	}
}

// A list with two entries of one key is refused by an apply as well; it is not an undeclared field, and not a yes.
// The answer for a kind with a schema that keeps unknown fields is the server's: declared.
func TestEnvtest_FieldsDeclared_AgreesWithTheServer(t *testing.T) {
	e := start636(t)
	for name, doc := range map[string]string{
		"Deployment": `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"%s","namespace":"default"},"spec":{"selector":{"matchLabels":{"a":"b"}},"template":{"metadata":{"labels":{"a":"b"}},"spec":{"containers":[{"name":"c","image":"i"%s}]}}}}`,
		"CRD":        `{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"%s.agree.example"},"spec":{"group":"agree.example","scope":"Namespaced","names":{"kind":"K","plural":"%[1]s"},"versions":[{"name":"v1","served":true,"storage":true,"schema":{"openAPIV3Schema":{"type":"object"%s}}}]}}`,
	} {
		for what, extra := range map[string]string{
			"clean": "", "undeclared": `,"bogus":1`,
			"nullField": map[string]string{"Deployment": `,"resources":null`, "CRD": `,"properties":null`}[name],
			"twice":     map[string]string{"Deployment": `,"env":[{"name":"A","value":"1"},{"name":"A","value":"2"}]`, "CRD": ""}[name],
			"intOrStr":  map[string]string{"Deployment": `,"resources":{"limits":{"cpu":1,"memory":"1Gi"}}`, "CRD": ""}[name],
			"wrongType": map[string]string{"Deployment": `,"env":"text"`, "CRD": `,"properties":"text"`}[name],
		} {
			text := fmt.Sprintf(doc, strings.ToLower(what), extra)
			if strings.Contains(text, "%!") {
				t.Fatal(text)
			}
			u := &unstructured.Unstructured{}
			if err := u.UnmarshalJSON([]byte(text)); err != nil {
				t.Fatal(err)
			}
			path := "/apis/apps/v1/namespaces/default/deployments/"
			if name == "CRD" {
				path = "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/"
			}
			server := e.kube.Discovery().RESTClient().Patch(types.ApplyPatchType).AbsPath(path+u.GetName()).
				Param("fieldManager", "x").Param("force", "true").Param("dryRun", "All").Body([]byte(text)).Do(e.ctx).Error()
			found, n := (&fieldSchemas{}).check(e.ctx, e.cfg, &helmconfig.Release{Manifest: text})
			if n != 1 {
				t.Fatalf("%s %s: %d objects", name, what, n)
			}
			refused := server != nil && strings.Contains(server.Error(), "failed to create typed patch object")
			t.Logf("%s %s: server refuses the conversion: %v, check: %+v", name, what, refused, found)
			if refused != (len(found) == 1) || (server != nil && strings.Contains(server.Error(), "not declared")) != (len(found) == 1 && len(found[0].paths) > 0) {
				t.Errorf("%s %s: the server says %v, the check %+v", name, what, server, found)
			}
		}
	}
}
