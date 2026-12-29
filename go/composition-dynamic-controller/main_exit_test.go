package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/shortid"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"go.opentelemetry.io/otel/sdk/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfeatures "k8s.io/client-go/features"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec/otlptest"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/manager"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/writegate"
)

// TestMain switches client-go's WatchListClient gate off: the fake dynamic client does not send the bookmark that a
// watch-list stream ends its first list with (see internal/health).
func TestMain(m *testing.M) {
	type featureSetter interface {
		Set(clientfeatures.Feature, bool) error
	}
	if fg, ok := clientfeatures.FeatureGates().(featureSetter); ok {
		if err := fg.Set(clientfeatures.WatchListClient, false); err != nil {
			panic("failed to disable WatchListClient feature gate: " + err.Error())
		}
	}
	os.Exit(m.Run())
}

// exitStderr is the process's stderr.
type exitStderr struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *exitStderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *exitStderr) lines(t *testing.T) []map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(s.b.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("line %q: %v", l, err)
		}
		out = append(out, m)
	}
	return out
}

// exitClient is a member's handler: its first pass runs until it is told to stop. Only Observe is ever called,
// because the object is always up to date.
type exitClient struct {
	observe func(ctx context.Context)
	once    sync.Once
}

func (c *exitClient) Observe(ctx context.Context, _ *unstructured.Unstructured) (controller.ExternalObservation, error) {
	c.once.Do(func() { c.observe(ctx) })
	return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
}
func (c *exitClient) Create(context.Context, *unstructured.Unstructured) error { return nil }
func (c *exitClient) Update(context.Context, *unstructured.Unstructured) error { return nil }
func (c *exitClient) Delete(context.Context, *unstructured.Unstructured) error { return nil }

type exitPluralizer struct{}

func (exitPluralizer) GVKtoGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	return gvk.GroupVersion().WithResource(strings.ToLower(gvk.Kind) + "s"), nil
}

// exitMember is a member with one object, over fakes. listErr makes its list fail; own is its Lease (nil: none).
func exitMember(t *testing.T, log logging.Logger, observe func(context.Context), own *controller.Ownership, listErr error) manager.Built {
	t.Helper()
	gvk := schema.GroupVersionKind{Group: "test.example.org", Version: "v1", Kind: "Test"}
	gvr := gvk.GroupVersion().WithResource("tests")
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind("TestList"), &unstructured.UnstructuredList{})
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace("ns")
	obj.SetName("one")
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{gvr: "TestList"}, obj)
	if listErr != nil {
		dyn.PrependReactor("list", "tests", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, listErr })
	}
	sid, err := shortid.New(1, shortid.DefaultABC, 2342)
	if err != nil {
		t.Fatal(err)
	}
	drain := time.Minute // no case needs it; the process has a limit of its own
	c, err := controller.New(sid, controller.Options{
		Client: dyn, GVR: gvr, Namespace: "ns", ResyncInterval: time.Minute,
		Recorder: event.NewNopRecorder(), ThrottledRecorder: event.NewNopRecorder(), Logger: log, Pluralizer: exitPluralizer{},
		GlobalRateLimiter:       workqueue.DefaultTypedControllerRateLimiter[any](),
		GracefulShutdownTimeout: &drain, Ownership: own,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.SetExternalClient(&exitClient{observe: observe})
	return manager.Built{Member: manager.Member{GVR: gvr}, Controller: c}
}

// exitLease is a Lease that can be taken at once and, once lose is called, no longer be renewed.
func exitLease() (own *controller.Ownership, lose func()) {
	var lost atomic.Bool
	cs := kubefake.NewClientset()
	cs.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if lost.Load() {
			return true, nil, errors.New("the apiserver cannot be reached")
		}
		return false, nil, nil
	})
	return &controller.Ownership{Leases: cs.CoordinationV1(), Namespace: "krateo-system", Name: "v1.tests.test.example.org", Identity: "pod-a",
		LeaseDuration: 1500 * time.Millisecond, RenewDeadline: time.Second, RetryPeriod: 200 * time.Millisecond}, func() { lost.Store(true) }
}

func waitClosed(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Errorf("not within 30s: %s", what)
	}
}

// However the controller ends, the records it wrote are sent first, those of a pass that is still ending included.
// When the receiver cannot be reached the exit keeps to its limit, and the last line says how many there were.
func TestExit_FlushesAuditRecords(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	process := func(gate *writegate.Gate, log logging.Logger) manager.Process {
		return manager.Process{Log: log, Workers: 1, GracefulShutdownTimeout: 5 * time.Second, PodNamespace: "krateo-system", Gate: gate}
	}
	// Each case runs the controller to its end and returns the exit code; ctx ends when stop is called. pass is one
	// pass: a record at its begin, and one while it ends, after its context or the process's has ended.
	type runner struct {
		ctx     context.Context
		stop    func()
		gate    *writegate.Gate
		log     logging.Logger
		emit    func()
		pass    func(context.Context)
		started chan struct{}
	}
	for _, tc := range []struct {
		name    string
		code    int
		records int
		run     func(t *testing.T, r runner) int
	}{
		{"lost lease", 1, 2, func(t *testing.T, r runner) int {
			own, lose := exitLease()
			go func() { waitClosed(t, "the pass begins", r.started); lose() }()
			return runController(r.ctx, context.Background(), r.log, process(r.gate, r.log), []manager.Built{exitMember(t, r.log, r.pass, own, nil)}, 0)
		}},
		{"controller error", 1, 2, func(t *testing.T, r runner) int {
			// The second member never gets its list, and says so when it is stopped.
			go func() { waitClosed(t, "the pass begins", r.started); r.stop() }()
			return runController(r.ctx, context.Background(), r.log, process(r.gate, r.log), []manager.Built{
				exitMember(t, r.log, r.pass, nil, nil),
				exitMember(t, r.log, func(context.Context) {}, nil, errors.New("the list is refused")),
			}, 0)
		}},
		{"pool error", 1, 3, func(t *testing.T, r runner) int {
			for range 3 {
				r.emit()
			}
			// Without a governor the pool refuses to run.
			return runPool(r.ctx, context.Background(), r.log, process(r.gate, r.log), &rest.Config{Host: "http://127.0.0.1:1"}, "members", nil, 0)
		}},
		{"normal stop", 0, 2, func(t *testing.T, r runner) int {
			go func() { waitClosed(t, "the pass begins", r.started); r.stop() }()
			return runController(r.ctx, context.Background(), r.log, process(r.gate, r.log), []manager.Built{exitMember(t, r.log, r.pass, nil, nil)}, 0)
		}},
	} {
		for _, reachable := range []bool{true, false} {
			name, limit := tc.name+", receiver reachable", 20*time.Second
			if !reachable {
				name, limit = tc.name+", receiver unreachable", 300*time.Millisecond
			}
			t.Run(name, func(t *testing.T) {
				rcv := otlptest.New(t)
				if !reachable {
					rcv.Server.Close()
				}
				t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", rcv.URL())
				t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
				var stderr exitStderr
				handler := slog.NewJSONHandler(&stderr, nil)
				log := logging.NewLogrLogger(logr.FromSlogHandler(handler))
				lp, export, err := auditrec.NewAuditLoggerProvider(context.Background(), true, "test-service", auditrec.AuditQueueBytes, slog.New(handler))
				if err != nil {
					t.Fatal(err)
				}
				emitter := audit.New(lp.Logger("test/audit"), audit.WithWriter(audit.WriterController))
				emit := func() {
					emitter.Emit(context.Background(), audit.Event{Action: "rbac.apply", Verb: "create", HTTPMethod: "POST", Outcome: audit.OutcomeSuccess,
						Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles", Kind: "Role", Namespace: "ns", ObjectName: "one", Preview: audit.PreviewFalse})
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				// A signal after the audit records that writes a line of its own, as metrics do when nobody listens.
				exit := &auditrec.Exit{Limits: auditrec.ExitLimits{Settle: 20 * time.Second, Audit: limit, Signal: time.Second},
					Log: slog.New(handler), Gate: writegate.New(), Audit: export,
					Metrics: func(context.Context) error { return errors.New("nobody listens") }}
				started := make(chan struct{})
				pass := func(passCtx context.Context) {
					leave, err := exit.Gate.Enter()
					if err != nil {
						t.Errorf("the pass cannot begin: %v", err)
						return
					}
					defer leave()
					emit()
					close(started)
					select {
					case <-passCtx.Done():
					case <-ctx.Done():
					}
					time.Sleep(100 * time.Millisecond) // it is still ending when a lost Lease has already ended the run
					emit()
				}

				code := tc.run(t, runner{ctx, cancel, exit.Gate, log, emit, pass, started})
				begin := time.Now()
				exit.Run()
				took := time.Since(begin)

				if code != tc.code {
					t.Errorf("exit code %d, want %d", code, tc.code)
				}
				lines := stderr.lines(t)
				var ours []map[string]any
				for _, l := range lines {
					switch l["msg"] {
					case auditrec.AuditExportShutdownMsg:
						ours = append(ours, l)
					case audit.QueueShutdownMessage:
						t.Errorf("the queue's own line says it a second time: %v", l)
					}
				}
				if reachable {
					if got := rcv.Count(audit.EventName); got != tc.records {
						t.Errorf("%d records arrived, want %d", got, tc.records)
					}
					if len(ours) != 0 {
						t.Errorf("every record arrived, and yet: %v", ours)
					}
					return
				}
				if last := lines[len(lines)-1]; len(ours) != 1 || last["msg"] != auditrec.AuditExportShutdownMsg || last["notDelivered"] != float64(tc.records) {
					t.Errorf("lines %v and last line %v, want one, the last, with notDelivered=%d", ours, last, tc.records)
				}
				if took < limit || took > 15*time.Second {
					t.Errorf("the exit took %s, want the limit of %s used and kept", took, limit)
				}
			})
		}
	}
}

// After a lost Lease nothing is changed any more, not even by a pass that does not look at its context: from the
// moment the run has returned, before the audit records are sent.
func TestExit_NoChangeAfterALostLease(t *testing.T) {
	t.Attr("okf-feature", "per-version-controller")
	var changes atomic.Int64
	apiserver := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { changes.Add(1) }))
	defer apiserver.Close()
	gate := writegate.New()
	cfg := &rest.Config{Host: apiserver.URL}
	gate.Install(cfg)
	client, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	change := func() error {
		resp, err := client.Post(apiserver.URL, "application/json", strings.NewReader("{}"))
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			err = resp.Body.Close()
		}
		return err
	}
	own, lose := exitLease()
	stop, stopped := make(chan struct{}), make(chan struct{})
	var stopOnce sync.Once
	stopWriter := func() { stopOnce.Do(func() { close(stop) }) }
	defer stopWriter()
	var refused, other atomic.Int64
	stubborn := func(context.Context) { // writes until the test ends, whatever its context says
		defer close(stopped)
		for {
			switch err := change(); {
			case errors.Is(err, writegate.ErrClosed):
				refused.Add(1)
			case err != nil:
				other.Add(1)
			case changes.Load() == 3:
				lose()
			}
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	log := logging.NewNopLogger()
	process := manager.Process{Log: log, Workers: 1, GracefulShutdownTimeout: 5 * time.Second, Gate: gate}
	if code := runController(context.Background(), context.Background(), log, process, []manager.Built{exitMember(t, log, stubborn, own, nil)}, 0); code != 1 {
		t.Fatalf("exit code %d after a lost Lease, want 1", code)
	}
	if !gate.Wait(20 * time.Second) {
		t.Fatal("a change is still on its way, 20s after the run returned")
	}
	before, refusedBefore := changes.Load(), refused.Load()
	if before < 3 {
		t.Fatalf("%d changes before the Lease was lost, want at least 3: the test shows nothing", before)
	}
	for deadline := time.Now().Add(20 * time.Second); refused.Load() < refusedBefore+10; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the pass is not refused: %d refusals, %d other errors", refused.Load(), other.Load())
		}
	}
	(&auditrec.Exit{Limits: auditrec.ExitLimits{}, Log: slog.New(slog.DiscardHandler), Gate: gate}).Run()
	stopWriter()
	waitClosed(t, "the pass ends", stopped)
	if after := changes.Load(); after != before {
		t.Errorf("%d changes after the Lease was lost", after-before)
	}
}

// A member that does not end holds the process no longer than its share of the pod's grace period.
func TestRunController_DoesNotWaitForAMemberThatDoesNotEnd(t *testing.T) {
	t.Attr("okf-feature", "per-version-controller")
	t.Parallel() // StopMargin long
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	end := make(chan struct{})
	defer close(end)
	log := logging.NewNopLogger()
	process := manager.Process{Log: log, Workers: 1, GracefulShutdownTimeout: 100 * time.Millisecond, Gate: writegate.New()}
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		runController(ctx, context.Background(), log, process, []manager.Built{exitMember(t, log, func(context.Context) { stop(); <-end }, nil, nil)}, 0)
	}()
	waitClosed(t, "the run returns", returned)
}

// run sets each step of the exit up, and gives the Gate to the clients and to the controllers. Each step is tested
// where it is; that they are joined shows only here, because run needs a cluster.
func TestExit_RunSetsUpEveryStep(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`(?m)^\texit := &auditrec\.Exit\{Limits: auditrec\.DefaultExitLimits, .*Gate: writegate\.New\(\), Logs: logsShutdown\}$`,
		`(?m)^\texit\.Gate\.Install\(cfg\)$`,
		`(?m)^\texit\.RuntimeMetrics = telemetryShutdown$`,
		`(?m)^\texit\.Traces = tracingShutdown$`,
		`(?m)^\tif exit\.Metrics, err = metrics\.InitMetrics\(`,
		`(?m)^\texit\.Audit = auditExport$`,
		`(?m)^\t\tGate: +exit\.Gate,$`,
	} {
		if !regexp.MustCompile(line).Match(src) {
			t.Errorf("main.go has no line %s", line)
		}
	}
}

// Only main ends the process, and run defers the exit before it can return on any error of the controllers: with an
// os.Exit elsewhere, no deferred step would run.
func TestExit_OnlyMainEndsTheProcess(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	called := func(n ast.Node) string {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return ""
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return ""
		}
		x, ok := sel.X.(*ast.Ident)
		if !ok {
			return ""
		}
		return x.Name + "." + sel.Sel.Name
	}
	exits, deferred := 0, false
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			name := called(n)
			switch {
			case name == "os.Exit" && fn.Name.Name == "main":
				exits++
			case name == "os.Exit", strings.HasPrefix(name, "log.Fatal"), strings.HasPrefix(name, "log.Panic"):
				t.Errorf("%s calls %s: return the exit code instead", fn.Name.Name, name)
			}
			if def, ok := n.(*ast.DeferStmt); ok && fn.Name.Name == "run" {
				ast.Inspect(def, func(n ast.Node) bool {
					deferred = deferred || called(n) == "exit.Run"
					return true
				})
			}
			return true
		})
	}
	if exits != 1 || !deferred {
		t.Errorf("main calls os.Exit %d times (want 1), run defers exit.Run: %v (want true)", exits, deferred)
	}
}

// Every audit record says which version of the program wrote it, as every other signal of the process does.
func TestResourceAttributes(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	for _, tc := range []struct{ existing, version, want string }{
		{"", "2.13.203", "service.version=2.13.203,krateo.io/composition-gvr=g/v1/things"},
		{"a=b", "2.13.203", "a=b,service.version=2.13.203,krateo.io/composition-gvr=g/v1/things"},
		{"a=b", "", "a=b,krateo.io/composition-gvr=g/v1/things"},
	} {
		if got := resourceAttributes(tc.existing, tc.version, "g/v1/things"); got != tc.want {
			t.Errorf("resourceAttributes(%q, %q) = %q, want %q", tc.existing, tc.version, got, tc.want)
		}
	}
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", resourceAttributes("", "2.13.203", "g/v1/things"))
	res, err := resource.New(context.Background(), resource.WithFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := res.Set().Value("service.version"); v.AsString() != "2.13.203" {
		t.Errorf("service.version = %q", v.AsString())
	}
}
