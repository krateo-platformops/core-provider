//go:build envtest

package composition

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// lines1020 is what a controller logs, in the format it logs in.
type lines1020 struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lines1020) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lines1020) logger() logging.Logger {
	return logging.NewSlogLogger(slog.New(logging.NewOTelJSONHandler(slog.LevelInfo, l)))
}

// refused returns the lines "composition refused" since the last call.
func (l *lines1020) refused() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, s := range strings.Split(l.buf.String(), "\n") {
		if strings.Contains(s, `"msg":"composition refused"`) {
			out = append(out, s)
		}
	}
	l.buf.Reset()
	return out
}

// The contract of docs/internals/cdc-events-and-logs.md, through the REAL runtime: one line per failed pass on a
// first create and on an installed composition, with these keys once each, and without the chart's words.
func TestEnvtest_1020_RefusedLine(t *testing.T) {
	e := start636(t)
	a := e.arm(t, "refusedline", getter636{ann: map[string]string{}})
	i, l := a.inspector646(refused646(t)), &lines1020{}
	a.create646(nil)

	check := func(when, reason string, generation float64) {
		t.Helper()
		calls := i.calls.Load()
		l.refused()
		stop := a.runLogging(l.logger())
		a.failedPasses646(i, 3)
		stop()
		passes, got := int(i.calls.Load()-calls), l.refused()
		if len(got) != passes {
			t.Errorf("%s: %d lines for %d refused renders", when, len(got), passes)
		}
		for _, s := range got {
			var line map[string]any
			if err := json.Unmarshal([]byte(s), &line); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"level": "INFO", "kind": "Firework", "apiVersion": gvr636.GroupVersion().String(), "namespace": a.ns, "name": "fw", "reason": reason, "generation": generation}
			for k, v := range want {
				if line[k] != v {
					t.Errorf("%s: %s is %v, want %v: %s", when, k, line[k], v, s)
				}
				if n := strings.Count(s, `"`+k+`":`); n != 1 {
					t.Errorf("%s: the key %s is there %d times: %s", when, k, n, s)
				}
			}
			if id, _ := line["traceId"].(string); id == "" {
				t.Errorf("%s: no traceId: %s", when, s)
			}
			if strings.Contains(s, "mcp.audience") {
				t.Errorf("%s: the line quotes the chart: %s", when, s)
			}
		}
	}
	check("a first create", "TemplateRefused", 1)
	i.failed.Store(&failure646{http.StatusUnprocessableEntity, unserved646})
	check("a kind that is not served", "UnservedKind", 1)

	i.failed.Store(nil)
	stop := a.runLogging(l.logger())
	waitUntil(t, "the install", 120*time.Second, func() bool {
		return a.has646("Synced", "True/ReconcileSuccess") && a.history() == "1:deployed"
	})
	stop()
	if got := l.refused(); len(got) != 0 {
		t.Errorf("a render that succeeds logged %v", got)
	}

	i.failed.Store(refused646(t))
	a.edit(func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, "v2", "spec", "k") })
	check("an installed composition", "TemplateRefused", 2)

	// No answer, as while chart-inspector is replaced: nothing yet.
	a.h.chartInspectorUrl = "http://127.0.0.1:1"
	stop = a.runLogging(l.logger())
	waitUntil(t, "no answer", 60*time.Second, func() bool { return a.has646("ChartRenderable", "False/InspectorUnavailable") })
	stop()
	if got := l.refused(); len(got) != 0 {
		t.Errorf("no answer yet logged %v", got)
	}

	// Being deleted: a refused render does not stop the deletion.
	a.h.chartInspectorUrl = i.url
	a.edit(func(u *unstructured.Unstructured) { u.SetFinalizers([]string{"test.krateo.io/hold"}) })
	if err := e.dyn.Resource(gvr636).Namespace(a.ns).Delete(e.ctx, "fw", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	// A Create that was in flight when the deletion came: its answer reaches nobody.
	ctx := xcontext.BuildContext(e.ctx, xcontext.WithLogger(l.logger()))
	if err := a.h.Create(ctx, a.get()); err == nil {
		t.Error("premise: the Create must be refused")
	}
	if got := l.refused(); len(got) != 0 {
		t.Errorf("a Create during a deletion logged %v", got)
	}
	stop = a.runLogging(l.logger())
	waitUntil(t, "the uninstall", 120*time.Second, func() bool { return a.history() == "" })
	stop()
	if got := l.refused(); len(got) != 0 {
		t.Errorf("a deletion logged %v", got)
	}
}
