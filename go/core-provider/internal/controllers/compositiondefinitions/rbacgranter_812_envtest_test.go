//go:build envtest

// The RBAC granter in SHADOW mode (#812 stage 2, PR 2) against a real apiserver and a fake
// chart-inspector: it computes the grant a composition would get, compares it with the live
// <release>-krateo-rbac roles, applies the clamp, skips remote definitions, does nothing when off, and
// WRITES NOTHING. The last claim is asserted on the wire: every request the manager and the granter's
// dynamic client send goes through a recording transport, and any POST, PUT, PATCH or DELETE fails the test.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path -i) \
//	go test -tags envtest ./internal/controllers/compositiondefinitions/ -run RBACGranter812 -v
package compositiondefinitions

import (
	"context"
	"encoding/json"
	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/krateo-platformops/plumbing/labels"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// wireRecorder remembers every request that is not a read.
type wireRecorder struct {
	mu      sync.Mutex
	writes  []string
	watches []string
	reads   atomic.Int64
	// fail, when set, answers a request with a 500 instead of sending it (a read the test breaks on
	// purpose). It sees reads and writes; the recorded counts are of what was ATTEMPTED.
	fail func(r *http.Request) bool
}

func (w *wireRecorder) wrap(rt http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			w.reads.Add(1)
			if q := r.URL.Query().Get("watch"); q == "true" || q == "1" {
				w.mu.Lock()
				w.watches = append(w.watches, r.URL.Path+"?"+r.URL.RawQuery+" accept="+r.Header.Get("Accept")+" at="+time.Now().Format("15:04:05.000"))
				w.mu.Unlock()
			}
		default:
			// A dry run persists nothing (rec642's rule).
			if r.URL.Query().Get("dryRun") == "" {
				w.mu.Lock()
				w.writes = append(w.writes, r.Method+" "+r.URL.Path)
				w.mu.Unlock()
			}
		}
		w.mu.Lock()
		fail := w.fail
		w.mu.Unlock()
		if fail != nil && fail(r) {
			return &http.Response{StatusCode: http.StatusInternalServerError, Status: "500 injected", Request: r,
				Header: http.Header{"Content-Type": []string{"application/json"}},
				Body:   io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"injected","reason":"InternalError","code":500}`))}, nil
		}
		return rt.RoundTrip(r)
	})
}

func (w *wireRecorder) setFail(f func(r *http.Request) bool) {
	w.mu.Lock()
	w.fail = f
	w.mu.Unlock()
}

// rbacWrites are the persisting writes to RBAC objects, the Lease heartbeat excluded.
func (w *wireRecorder) rbacWrites() []string {
	var out []string
	for _, x := range w.snapshot() {
		if strings.Contains(x, "/rbac.authorization.k8s.io/") {
			out = append(out, x)
		}
	}
	return out
}

func (w *wireRecorder) snapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.writes...)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakeInspector is chart-inspector's /resources: the answer per composition name, and every request.
type fakeInspector struct {
	mu      sync.Mutex
	answers map[string][]rbacgrant.Resource
	calls   map[string]int
	queries map[string]map[string]string
}

func newFakeInspector() *fakeInspector {
	return &fakeInspector{answers: map[string][]rbacgrant.Resource{}, calls: map[string]int{}, queries: map[string]map[string]string{}}
}

func (f *fakeInspector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("compositionName")
	f.mu.Lock()
	f.calls[name]++
	q := map[string]string{}
	for k := range r.URL.Query() {
		q[k] = r.URL.Query().Get(k)
	}
	f.queries[name] = q
	ans, ok := f.answers[name]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	_ = json.NewEncoder(w).Encode(ans)
}

func (f *fakeInspector) callsFor(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func (f *fakeInspector) total() (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		n += c
	}
	return n
}

// counterValue is the sum of a counter's data points whose attribute key equals value.
func counterValue(t *testing.T, rd *sdkmetric.ManualReader, metric, key, value string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := rd.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != metric {
				continue
			}
			data, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s is not an int64 counter", metric)
			}
			for _, dp := range data.DataPoints {
				if v, ok := dp.Attributes.Value(attribute.Key(key)); ok && v.AsString() == value {
					sum += dp.Value
				}
			}
		}
	}
	return sum
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(240 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type granterHarness struct {
	mgr  ctrl.Manager
	e    *stzEnv
	insp *fakeInspector
	wire *wireRecorder
	rd   *sdkmetric.ManualReader
	dyn  dynamic.Interface
	cfg  *rest.Config
	// startErr receives what mgr.Start returned (set by start; #989).
	startErr chan error
	records  *audittest.Recorder // the audit records of the granter's writes
}

const granterRelease = "rel-"

// harnessCacheSyncTimeout is the controllers' cache-sync timeout of the harness's manager; zero is controller-runtime's
// default (2 minutes). A test that wants a controller that cannot start to say so within seconds sets it (#989).
var harnessCacheSyncTimeout time.Duration

// startGranter creates the definitions, the live roles and the manager with the granter in mode.
func startGranter(t *testing.T, e *stzEnv, mode rbacgrant.Mode, exceptions string) *granterHarness {
	t.Helper()
	return startGranterWith(t, e, mode, exceptions, nil)
}

// startGranterWith is startGranter with a hook that runs on the manager before it starts.
func startGranterWith(t *testing.T, e *stzEnv, mode rbacgrant.Mode, exceptions string, pre func(ctrl.Manager)) *granterHarness {
	t.Helper()
	h := newGranterHarness(t, e, mode, exceptions)
	if pre != nil {
		pre(h.mgr)
	}
	h.start(t)
	return h
}

// start runs the manager. A test that has to prepare the cluster (and the inspector's answers) BEFORE the
// granter sees anything builds the harness with newGranterHarness, prepares, then starts it (#989).
func (h *granterHarness) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.startErr = make(chan error, 1)
	go func() { h.startErr <- h.mgr.Start(ctx) }()
}

// newGranterHarness builds the manager with the granter in mode and does not start it.
func newGranterHarness(t *testing.T, e *stzEnv, mode rbacgrant.Mode, exceptions string) *granterHarness {
	t.Helper()
	oldNS := ManagementNamespace
	t.Cleanup(func() { ManagementNamespace = oldNS })
	h := &granterHarness{e: e, insp: newFakeInspector(), wire: &wireRecorder{}, rd: sdkmetric.NewManualReader()}
	srv := httptest.NewServer(h.insp)
	t.Cleanup(srv.Close)

	// Every request of the manager and of the granter's dynamic client is recorded. The test's own client
	// (e.kube) is a different, unwrapped client.
	h.cfg = rest.CopyConfig(e.cfg.Config)
	h.cfg.Wrap(h.wire.wrap)
	h.dyn = dynamic.NewForConfigOrDie(h.cfg)

	mgr, err := ctrl.NewManager(h.cfg, ctrl.Options{Scheme: e.kube.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true), CacheSyncTimeout: harnessCacheSyncTimeout}})
	if err != nil {
		t.Fatal(err)
	}
	h.mgr = mgr
	old := rbacGranterSkipNameValidation
	rbacGranterSkipNameValidation = ptr.To(true)
	t.Cleanup(func() { rbacGranterSkipNameValidation = old })

	ex, err := rbacgrant.ParseExceptions(exceptions)
	if err != nil {
		t.Fatal(err)
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(h.rd))
	h.records = audittest.NewRecorder(t)
	rec, err := auditrec.NewRecorder(audit.New(h.records.Logger(auditrec.Scope), audit.WithWriter(audit.WriterController),
		audit.WithActor("system:serviceaccount:krateo-system:core-provider", audit.ClassController)), mp, auditrec.LabelsFrom(dynamic.NewForConfigOrDie(e.cfg.Config)))
	if err != nil {
		t.Fatal(err)
	}
	if err := SetupRBACGranter(mgr, h.dyn, RBACGranterOptions{Mode: mode, Exceptions: ex, InspectorURL: srv.URL,
		LeaseNamespace: stzNS, MeterProvider: mp, Audit: rec}, logging.NewNopLogger()); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *granterHarness) definition(t *testing.T, name string, remote bool) *compositiondefinitionsv1alpha1.CompositionDefinition {
	t.Helper()
	ctx := context.Background()
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example/charts/fireworks", Version: "1.0.0"}
	if remote {
		cd.Spec.Deploy = &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: "spoke"}}
	}
	if err := h.e.kube.Create(ctx, cd); err != nil {
		t.Fatal(err)
	}
	cd.Status.ApiVersion, cd.Status.Kind, cd.Status.Resource = stzGVK.GroupVersion().String(), stzGVK.Kind, stzGVR.Resource
	if err := h.e.kube.Status().Update(ctx, cd); err != nil {
		t.Fatal(err)
	}
	return cd
}

// composition creates a FireworksApp whose release is granterRelease+name, optionally attributed to a
// definition by the labels the cdc stamps.
func (h *granterHarness) composition(t *testing.T, name, cdName string) {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(stzGVK)
	u.SetNamespace("default")
	u.SetName(name)
	lbl := map[string]string{ReleaseNameLabel: granterRelease + name}
	if cdName != "" {
		lbl[labels.CompositionDefinitionNameLabel], lbl[labels.CompositionDefinitionNamespaceLabel] = cdName, "default"
	}
	u.SetLabels(lbl)
	if err := h.e.kube.Create(context.Background(), u); err != nil {
		t.Fatal(err)
	}
}

func (h *granterHarness) liveRBAC(t *testing.T, name string, cluster []rbacv1.PolicyRule, ns string, role []rbacv1.PolicyRule) {
	t.Helper()
	ctx := context.Background()
	obj := granterRelease + name + rbacgrant.MarkerClusterRoleSuffix
	if err := h.e.kube.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: obj}, Rules: cluster}); err != nil {
		t.Fatal(err)
	}
	if ns != "" {
		if err := h.e.kube.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: obj}, Rules: role}); err != nil {
			t.Fatal(err)
		}
	}
}

func (h *granterHarness) result(t *testing.T, r string) int64 {
	return counterValue(t, h.rd, MetricRBACGranterShadow, "result", r)
}

func TestRBACGranter812ShadowComputesComparesClampsAndWritesNothing(t *testing.T) {
	e := startStzEnv(t)
	ctx := context.Background()
	if err := e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}); err != nil {
		t.Fatal(err)
	}
	h := startGranter(t, e, rbacgrant.ModeShadow,
		`["Role/team/`+granterRelease+`excepted-krateo-rbac/`+granterRelease+`excepted"]`)

	gl := []string{"get", "list", "watch"}
	h.insp.answers = map[string][]rbacgrant.Resource{
		// match: what the cdc wrote is exactly what the granter computes.
		"match": {{Group: "", Resource: "configmaps", Namespace: "team", Verbs: gl}},
		// diff: the cdc wrote nodes get (the granter wants get list watch) and pods get (the granter does not).
		"diff": {{Group: "", Resource: "nodes", Verbs: gl}},
		// clamp: a * on the rbac group, no exception.
		"clamp": {{Group: rbacgrant.GroupRBAC, Resource: "roles", Namespace: "team", Verbs: []string{"*"}}},
		// excepted: the same, with the exact object of the exact release on the list.
		"excepted": {{Group: rbacgrant.GroupRBAC, Resource: "roles", Namespace: "team", Verbs: []string{"*"}}},
		// remote: never asked, but an answer exists so a call would be visible as a count, not as a 422.
		"remote": {{Group: "", Resource: "configmaps", Namespace: "team", Verbs: gl}},
	}
	h.definition(t, "local", false)
	h.definition(t, "remote-cd", true)
	cmRule := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"watch", "get", "list"}}
	h.liveRBAC(t, "match", nil, "team", []rbacv1.PolicyRule{cmRule})
	h.liveRBAC(t, "diff", []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get"}},
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}}, "", nil)
	star := []rbacv1.PolicyRule{{APIGroups: []string{rbacgrant.GroupRBAC}, Resources: []string{"roles"}, Verbs: []string{"*"}}}
	h.liveRBAC(t, "clamp", nil, "team", star)
	h.liveRBAC(t, "excepted", nil, "team", star)

	// The live objects as the cdc left them, to prove they are untouched.
	before := map[string]string{}
	for _, n := range []string{"match", "diff", "clamp", "excepted"} {
		cr := &rbacv1.ClusterRole{}
		if err := e.kube.Get(ctx, types.NamespacedName{Name: granterRelease + n + "-krateo-rbac"}, cr); err != nil {
			t.Fatal(err)
		}
		before[n] = cr.ResourceVersion
	}

	h.composition(t, "match", "")
	h.composition(t, "diff", "")
	h.composition(t, "clamp", "")
	h.composition(t, "excepted", "")
	h.composition(t, "remote", "remote-cd") // attributed to the remote definition by its labels

	t.Cleanup(func() {
		if t.Failed() {
			for _, r := range []string{granterResultMatch, granterResultMissing, granterResultExtra, granterResultMissingExtra,
				granterResultSkippedRemote, granterResultNoRelease, granterResultNoDefinition, granterResultInspectorRefused, granterResultInspectorError} {
				t.Logf("result %-22s = %d", r, h.result(t, r))
			}
			for _, v := range []string{"allowed", "excepted", "refused"} {
				t.Logf("clamp  %-22s = %d", v, counterValue(t, h.rd, MetricRBACGranterClamp, "verdict", v))
			}
			h.insp.mu.Lock()
			t.Logf("inspector calls: %v", h.insp.calls)
			h.insp.mu.Unlock()
		}
	})
	waitFor(t, "four comparisons and one remote skip", func() bool {
		return h.result(t, granterResultMatch) >= 1 && h.result(t, granterResultMissingExtra) >= 1 &&
			counterValue(t, h.rd, MetricRBACGranterClamp, "verdict", "refused") >= 1 &&
			counterValue(t, h.rd, MetricRBACGranterClamp, "verdict", "excepted") >= 1 &&
			h.result(t, granterResultSkippedRemote) >= 1
	})

	// match: the cdc's role is what the granter would write; it is the only match.
	if got := h.result(t, granterResultMatch); got < 1 {
		t.Errorf("match = %d", got)
	}
	// diff: nodes list+watch missing, pods get extra, so one missing_extra with 2 missing and 1 extra atoms.
	if got := counterValue(t, h.rd, MetricRBACGranterAtoms, "class", "missing_in_live"); got < 2 {
		t.Errorf("missing_in_live atoms = %d, want at least 2 (nodes list, nodes watch)", got)
	}
	if got := counterValue(t, h.rd, MetricRBACGranterAtoms, "class", "extra_in_live"); got < 1 {
		t.Errorf("extra_in_live atoms = %d, want at least 1 (pods get)", got)
	}
	// clamp: exactly one refused (no exception) and one excepted.
	if got := counterValue(t, h.rd, MetricRBACGranterClamp, "verdict", "refused"); got != 1 {
		t.Errorf("refused = %d, want 1", got)
	}
	if got := counterValue(t, h.rd, MetricRBACGranterClamp, "verdict", "excepted"); got != 1 {
		t.Errorf("excepted = %d, want 1", got)
	}
	// remote: counted, and chart-inspector was never asked about it.
	if h.insp.callsFor("remote") != 0 {
		t.Errorf("chart-inspector was asked %d times about a composition of a remote definition", h.insp.callsFor("remote"))
	}
	// The request has the cdc's shape: every required parameter, and the composition's release.
	q := h.insp.queries["match"]
	for k, want := range map[string]string{
		"compositionName": "match", "compositionNamespace": "default", "compositionVersion": stzVersion,
		"compositionResource": stzGVR.Resource, "compositionGroup": stzGVK.Group,
		"compositionDefinitionName": "local", "compositionDefinitionNamespace": "default",
		"compositionDefinitionResource": "compositiondefinitions", "releaseName": granterRelease + "match",
	} {
		if q[k] != want {
			t.Errorf("chart-inspector query %s = %q, want %q (query %v)", k, q[k], want, q)
		}
	}

	// WRITES NOTHING. Settle first: let every composition be seen more than once is not possible without a
	// resync, so check what the passes did while they ran.
	if w := h.wire.snapshot(); len(w) != 0 {
		t.Fatalf("shadow mode sent writes to the apiserver: %v", w)
	}
	for n, rv := range before {
		cr := &rbacv1.ClusterRole{}
		if err := e.kube.Get(ctx, types.NamespacedName{Name: granterRelease + n + "-krateo-rbac"}, cr); err != nil {
			t.Fatal(err)
		}
		if cr.ResourceVersion != rv {
			t.Errorf("ClusterRole %s was modified (resourceVersion %s -> %s)", cr.Name, rv, cr.ResourceVersion)
		}
		for k := range cr.Annotations {
			if strings.HasPrefix(k, "rbac.krateo.io/") {
				t.Errorf("ClusterRole %s carries the marker annotation %s", cr.Name, k)
			}
		}
	}
	// No heartbeat: a Lease named by the contract would read, to a cdc, as "the granter is alive".
	var lease coordinationv1.Lease
	err := e.kube.Get(ctx, types.NamespacedName{Namespace: stzNS, Name: rbacgrant.HeartbeatLeaseName}, &lease)
	if !apierrors.IsNotFound(err) {
		t.Errorf("shadow mode published the heartbeat Lease (get: %v)", err)
	}

	// Control: the recorder sees a write when there is one, so the empty snapshot above is a finding.
	cc, err := client.New(h.cfg, client.Options{Scheme: e.kube.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	if err := cc.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "control"}}); err != nil {
		t.Fatal(err)
	}
	if w := h.wire.snapshot(); len(w) != 1 || !strings.HasPrefix(w[0], "POST") {
		t.Fatalf("control: the recorder saw %v after a known POST", w)
	}
	if h.wire.reads.Load() == 0 {
		t.Fatal("control: the recorder saw no reads, so it is not on the path")
	}
}

// A remote definition starts no watch.
func TestRBACGranter812RemoteDefinitionStartsNoWatch(t *testing.T) {
	mk := func(remote bool) *compositiondefinitionsv1alpha1.CompositionDefinition {
		cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "d"}}
		cd.Status.ApiVersion, cd.Status.Kind, cd.Status.Resource = stzGVK.GroupVersion().String(), stzGVK.Kind, stzGVR.Resource
		if remote {
			cd.Spec.Deploy = &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: "spoke"}}
		}
		return cd
	}
	r := &rbacGranterReconciler{log: logging.NewNopLogger(), kube: clientfake.NewClientBuilder().WithScheme(scheme885b(t)).WithObjects(mk(true)).Build()}
	if res, err := r.reconcileDefinition(context.Background(), grantRequest{DefinitionNamespace: "default", DefinitionName: "d"}); err != nil || res != (reconcile.Result{}) {
		t.Errorf("a remote definition's pass = %v, %v; want nothing", res, err)
	}
	if watchesFor(r.cache).Registered(stzGVK, watchSubscriberRBACGranter) {
		t.Error("a remote definition started a composition watch")
	}
}

// Mode off registers nothing: no controller, no watch, no chart-inspector call, no read of the API.
func TestRBACGranter812ModeOffDoesNothing(t *testing.T) {
	e := startStzEnv(t)
	h := startGranter(t, e, rbacgrant.ModeOff, "")
	h.insp.answers = map[string][]rbacgrant.Resource{"x": {{Group: "", Resource: "configmaps", Namespace: "default", Verbs: []string{"get"}}}}
	h.definition(t, "local", false)
	h.composition(t, "x", "")
	// Give a registered granter every chance: it would have asked within a second or two.
	time.Sleep(6 * time.Second)
	if h.insp.total() != 0 {
		t.Errorf("mode off asked chart-inspector %d times", h.insp.total())
	}
	if counterValue(t, h.rd, MetricRBACGranterShadow, "result", granterResultMissing) != 0 {
		t.Error("mode off counted a pass")
	}
	if w := h.wire.snapshot(); len(w) != 0 {
		t.Errorf("mode off wrote: %v", w)
	}
	// An unknown mode does not start (it is not read as off or as on).
	if err := SetupRBACGranterFromConfig(nil, nil, "enforce", "", "", logging.NewNopLogger()); err == nil {
		t.Error("the unaccepted mode `enforce` was accepted")
	}
	if err := SetupRBACGranterFromConfig(nil, nil, "shadow", "", "{not json", logging.NewNopLogger()); err == nil {
		t.Error("malformed exceptions were accepted")
	}
	// #814: an unknown prune value does not start either, whatever the mode (it is not read as on or as off).
	for _, mode := range []string{"off", "write"} {
		if err := SetupRBACGranterFromConfig(nil, nil, mode, "enabled", "", logging.NewNopLogger()); err == nil {
			t.Errorf("the unaccepted prune value `enabled` was accepted with mode %s", mode)
		}
	}
}

// Control for the off test: the same setup in shadow does ask. Without it "zero calls" would also be
// what a harness that never delivers an event reports.
func TestRBACGranter812ShadowAsksChartInspector(t *testing.T) {
	e := startStzEnv(t)
	h := startGranter(t, e, rbacgrant.ModeShadow, "")
	h.insp.answers = map[string][]rbacgrant.Resource{"x": {{Group: "", Resource: "configmaps", Namespace: "default", Verbs: []string{"get"}}}}
	h.definition(t, "local", false)
	h.composition(t, "x", "")
	waitFor(t, "a shadow pass", func() bool { return h.insp.callsFor("x") >= 1 && h.result(t, granterResultMissing) >= 1 })
}
