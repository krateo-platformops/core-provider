//go:build envtest

// A projected Degraded must survive a values change that takes Observe and then Update in one
// reconcile. The runtime's handleUpdate FETCHES the stored object before calling Update
// (unstructured-runtime pkg/controller/worker.go), so Update reads whatever
// Observe left stored; the measurement is what that is, with every status write recorded.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) \
//	go test -tags envtest ./internal/composition/ -run Envtest_Degraded_Survives -v
package composition

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
)

// valuesChart serves a chart whose one ConfigMap renders .Values.k, so a spec change is a real change.
func valuesChart(t *testing.T) string { return chartOf(t, nil) }

// chartOf is valuesChart with more files.
func chartOf(t *testing.T, more map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := map[string]string{
		"Chart.yaml":        "apiVersion: v2\nname: degr534\nversion: 1.0.0\n",
		"templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-cm\ndata:\n  k: {{ .Values.k | quote }}\n",
	}
	maps.Copy(files, more)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "degr534/" + name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	tgz := buf.Bytes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tgz) }))
	t.Cleanup(srv.Close)
	return chartURL(srv, tgz, "degr534-1.0.0.tgz")
}

// readyWrites records the Ready each status write of the composition carries, in order.
type readyWrites struct {
	mu   sync.Mutex
	list []string
	next http.RoundTripper
}

func (w *readyWrites) reset() {
	w.mu.Lock()
	w.list = nil
	w.mu.Unlock()
}

func (w *readyWrites) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.list, " | ")
}

func (w *readyWrites) RoundTrip(r *http.Request) (*http.Response, error) {
	if (r.Method == http.MethodPut || r.Method == http.MethodPatch) && strings.Contains(r.URL.Path, "/"+gvr636.Resource+"/") &&
		strings.HasSuffix(r.URL.Path, "/status") && r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		var u struct {
			Status struct {
				Conditions []map[string]any `json:"conditions"`
			} `json:"status"`
		}
		got := r.Method + " (no Ready in the body)"
		if json.Unmarshal(b, &u) == nil {
			for _, c := range u.Status.Conditions {
				if c["type"] == "Ready" {
					got = r.Method + " " + c["status"].(string) + "/" + c["reason"].(string) + " (" + trunc(c["message"]) + ")"
				}
			}
		}
		w.mu.Lock()
		w.list = append(w.list, got)
		w.mu.Unlock()
	}
	return w.next.RoundTrip(r)
}

func TestEnvtest_Degraded_SurvivesAValuesChangeThroughObserveAndUpdate(t *testing.T) {
	t.Attr("okf-feature", "projected-health")
	e := start636(t)
	a := e.arm(t, "nsdegraded2", getter636{url: valuesChart(t), version: "1.0.0"})
	rec := &readyWrites{}
	cfg := rest.CopyConfig(e.cfg)
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper { rec.next = rt; return rec }
	a.h.kubeconfig = cfg

	u, err := e.dyn.Resource(gvr636).Namespace(a.ns).Create(e.ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr636.GroupVersion().String(), "kind": "Firework",
		"metadata": map[string]any{"name": "fw", "namespace": a.ns}, "spec": map[string]any{"k": "v1"},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.h.Create(e.ctx, u); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6 && a.ready() != "True/Available"; i++ {
		if err := a.observe(); err != nil {
			t.Fatal(err)
		}
	}
	if a.ready() != "True/Available" {
		t.Fatalf("control: Ready %s before the change, want True/Available", a.ready())
	}

	// The chart projects Degraded, and the next pass makes it Degraded.
	hu := a.get()
	_ = unstructured.SetNestedMap(hu.Object, map[string]any{"ready": false, "reason": "Degraded", "message": "1/2 parts ready"}, "status", "health")
	if _, err := e.dyn.Resource(gvr636).Namespace(a.ns).UpdateStatus(e.ctx, hu, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := a.observe(); err != nil {
		t.Fatal(err)
	}
	if a.ready() != "False/Degraded" {
		t.Fatalf("control: Ready %s after the projection, want False/Degraded", a.ready())
	}

	// A values change, then the Observe -> Update pair of one reconcile.
	rec.reset()
	a.edit(func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, "v2", "spec", "k") })
	obs, err := a.h.Observe(e.ctx, a.get())
	if err != nil {
		t.Fatal(err)
	}
	if obs.ResourceUpToDate {
		t.Fatal("control: Observe reported up to date after a values change, so Update never ran and this measures nothing")
	}
	afterObserve := a.ready()
	if err := a.h.Update(e.ctx, a.get()); err != nil { // the runtime's handleUpdate fetches the stored object
		t.Fatal(err)
	}
	t.Logf("status writes in the reconcile: %s", rec)
	t.Logf("stored Ready after Observe: %s; after Update: %s", afterObserve, a.ready())
	if got := a.ready(); got != "False/Degraded" {
		t.Errorf("stored Ready after Update = %s, want False/Degraded (writes: %s)", got, rec)
	}
}

func trunc(v any) string {
	m, _ := v.(string)
	if len(m) > 50 {
		m = m[:50]
	}
	return m
}

// status.firstReadyTime against a real apiserver (a GET each time): stamped by the first Ready, kept
// through Degraded, a recovery and a second Degraded, back-filled on a Ready composition that lacks it,
// and what makes a projected Degraded survive a stored Ready that says nothing about the past.
func TestEnvtest_FirstReadyTime(t *testing.T) {
	e := start636(t)
	a := e.arm(t, "nsfirstready", getter636{url: valuesChart(t), version: "1.0.0"})
	first := func() string {
		v, _, _ := unstructured.NestedString(a.get().Object, "status", statusFirstReadyTime)
		return v
	}
	project := func(health map[string]any) {
		t.Helper()
		hu := a.get()
		_ = unstructured.SetNestedMap(hu.Object, health, "status", "health")
		if _, err := e.dyn.Resource(gvr636).Namespace(a.ns).UpdateStatus(e.ctx, hu, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := a.observe(); err != nil {
			t.Fatal(err)
		}
	}
	degradedHealth := map[string]any{"ready": false, "reason": "Degraded", "message": "1/2 parts ready"}

	u, err := e.dyn.Resource(gvr636).Namespace(a.ns).Create(e.ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr636.GroupVersion().String(), "kind": "Firework",
		"metadata": map[string]any{"name": "fw", "namespace": a.ns}, "spec": map[string]any{"k": "v1"},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.h.Create(e.ctx, u); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6 && a.ready() != "True/Available"; i++ {
		if first() != "" {
			t.Fatalf("firstReadyTime %q set while Ready is %s", first(), a.ready())
		}
		if err := a.observe(); err != nil {
			t.Fatal(err)
		}
	}
	if a.ready() != "True/Available" {
		t.Fatalf("control: Ready %s, want True/Available", a.ready())
	}
	stamped := first()
	if stamped == "" {
		t.Fatal("the first Ready=True did not stamp status.firstReadyTime")
	}

	// Degraded, recovery, Degraded again: the field does not move.
	for _, step := range []struct {
		health map[string]any
		want   string
	}{{degradedHealth, "False/Degraded"}, {map[string]any{}, "True/Available"}, {degradedHealth, "False/Degraded"}} {
		time.Sleep(1100 * time.Millisecond)
		project(step.health)
		if a.ready() != step.want {
			t.Fatalf("Ready %s, want %s", a.ready(), step.want)
		}
		if got := first(); got != stamped {
			t.Fatalf("firstReadyTime moved from %q to %q (Ready %s)", stamped, got, a.ready())
		}
	}

	// THE FAILED-PASS HOLE: the stored Ready names an operation, not the past; the field does.
	hu := a.get()
	conds, _, _ := unstructured.NestedSlice(hu.Object, "status", "conditions")
	for _, c := range conds {
		if m := c.(map[string]any); m["type"] == "Ready" {
			m["status"], m["reason"], m["message"] = "False", "HelmOperationInProgress", "helm reconcile in progress"
		}
	}
	_ = unstructured.SetNestedSlice(hu.Object, conds, "status", "conditions")
	if _, err := e.dyn.Resource(gvr636).Namespace(a.ns).UpdateStatus(e.ctx, hu, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := a.observe(); err != nil {
		t.Fatal(err)
	}
	if a.ready() != "False/Degraded" {
		t.Errorf("stored Ready=False/HelmOperationInProgress with firstReadyTime set, projected Degraded: Ready %s, want False/Degraded", a.ready())
	}

	// A Ready composition from before the field: it appears on the next pass, from the condition's time.
	project(map[string]any{})
	if a.ready() != "True/Available" {
		t.Fatalf("control: Ready %s, want True/Available", a.ready())
	}
	hu = a.get()
	unstructured.RemoveNestedField(hu.Object, "status", statusFirstReadyTime)
	if _, err := e.dyn.Resource(gvr636).Namespace(a.ns).UpdateStatus(e.ctx, hu, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if first() != "" {
		t.Fatal("control: the field was not removed")
	}
	readyAt := condOf(a.get(), "Ready").LastTransitionTime.UTC().Format(time.RFC3339)
	if err := a.observe(); err != nil {
		t.Fatal(err)
	}
	if got := first(); got != readyAt {
		t.Errorf("a Ready composition without the field got %q on its next pass, want Ready's lastTransitionTime %q", got, readyAt)
	}
}
