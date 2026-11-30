package compositiondefinitions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	"github.com/krateo-platformops/provider-runtime/pkg/resource/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// THE CONTRACT, WRITTEN OUT AGAIN ON PURPOSE. These literals are not the package's constants:
// observability's alert pins them, so a change to a constant must fail here and be a decision.
const (
	contractMsg = "definition refused"
	// The keys the line adds, and nothing else of its own.
	contractKeys = "generation,name,namespace,reconcileID,reason,verdict"
)

// logBuf is a log sink two loggers share, as the engine's logger and controller-runtime's share stderr.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) raw() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Split(strings.TrimSpace(l.b.String()), "\n")
}

// lines are the decoded records whose msg is msg.
func (l *logBuf) lines(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ln := range l.raw() {
		var rec map[string]any
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			continue
		}
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

// recordingLoggers builds the engine's logger (logging.NewSlogLogger over the OTel handler, as main.go
// does) and controller-runtime's (the same handler through logr, as ctrl.SetLogger does), on one sink.
func recordingLoggers() (*logBuf, logging.Logger, logr.Logger) {
	buf := &logBuf{}
	engine := logging.NewSlogLogger(*slog.New(logging.NewOTelJSONHandler(slog.LevelInfo, buf))).WithValues("controller", "compositiondefinition")
	return buf, engine, logr.FromSlogHandler(logging.NewOTelJSONHandler(slog.LevelInfo, buf))
}

// stubExternal is an ExternalClient whose methods are functions, recording the reconcileID each saw.
type stubExternal struct {
	observe func(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (reconciler.ExternalObservation, error)
	create  func(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) error
	update  func(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) error

	mu  sync.Mutex
	ids map[string][]string // method -> reconcileIDs seen inside it
}

func (s *stubExternal) saw(method string, ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids == nil {
		s.ids = map[string][]string{}
	}
	s.ids[method] = append(s.ids[method], string(controller.ReconcileIDFromContext(ctx)))
}

func (s *stubExternal) Observe(ctx context.Context, mg resource.Managed) (reconciler.ExternalObservation, error) {
	s.saw("observe", ctx)
	return s.observe(ctx, mg.(*compositiondefinitionsv1alpha1.CompositionDefinition))
}

func (s *stubExternal) Create(ctx context.Context, mg resource.Managed) error {
	s.saw("create", ctx)
	return s.create(ctx, mg.(*compositiondefinitionsv1alpha1.CompositionDefinition))
}

func (s *stubExternal) Update(ctx context.Context, mg resource.Managed) error {
	s.saw("update", ctx)
	return s.update(ctx, mg.(*compositiondefinitionsv1alpha1.CompositionDefinition))
}

func (s *stubExternal) Delete(context.Context, resource.Managed) error { return nil }

// stubConnector hands out the stub. The refusal line is not written by the client: the reconciler built by
// newRefusalReconciler writes it through the hook Setup installs.
type stubConnector struct {
	ext *stubExternal
}

func (c stubConnector) Connect(context.Context, resource.Managed) (reconciler.ExternalClient, error) {
	return c.ext, nil
}

// newRefusalReconciler is the managed reconciler built as Setup builds it where the line is concerned:
// the same option, refusalHookOption, with the engine's logger.
func newRefusalReconciler(t *testing.T, kc client.Client, conn reconciler.ExternalConnecter, engine logging.Logger) *reconciler.Reconciler {
	t.Helper()
	return reconciler.NewReconciler(&fake.Manager{Client: kc, Scheme: scheme(t)},
		resource.ManagedKind(compositiondefinitionsv1alpha1.CompositionDefinitionGroupVersionKind),
		reconciler.WithExternalConnecter(conn),
		reconciler.WithCreationGracePeriod(0),
		refusalHookOption(engine),
	)
}

func refusalCD() *compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	cd.SetName("refused")
	cd.SetNamespace("krateo-system")
	cd.SetGeneration(7)
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "http://chart.invalid/refused-0.1.0.tgz", Version: "0.1.0"}
	return cd
}

// driven is what a drive of the real reconcilers produced.
type driven struct {
	buf    *logBuf
	passes int64
}

// drive runs the managed reconciler, built the way Setup builds it, under a real controller-runtime
// controller (the one that generates the reconcileID and logs "Reconciler error"), until it has
// completed at least passes reconciles, then stops it and waits for it to return.
func drive(t *testing.T, cd *compositiondefinitionsv1alpha1.CompositionDefinition, conn reconciler.ExternalConnecter, buf *logBuf, engine logging.Logger, ctrlLog logr.Logger, passes int64) driven {
	t.Helper()
	kc := clientfake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(cd).WithStatusSubresource(cd).Build()
	return driveOver(t, kc, cd, conn, buf, engine, ctrlLog, passes)
}

func driveOver(t *testing.T, kc client.Client, cd *compositiondefinitionsv1alpha1.CompositionDefinition, conn reconciler.ExternalConnecter, buf *logBuf, engine logging.Logger, ctrlLog logr.Logger, passes int64) driven {
	t.Helper()
	rec := newRefusalReconciler(t, kc, conn, engine)
	var done atomic.Int64
	counted := reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
		res, err := rec.Reconcile(ctx, req)
		done.Add(1)
		return res, err
	})
	skip := true
	c, err := controller.NewUnmanaged("refusal-"+strings.ReplaceAll(t.Name(), "/", "-"), controller.Options{
		Reconciler:         counted,
		SkipNameValidation: &skip,
		LogConstructor:     func(*reconcile.Request) logr.Logger { return ctrlLog },
	})
	if err != nil {
		t.Fatal(err)
	}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cd)}
	if err := c.Watch(source.Func(func(_ context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		q.Add(req)
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- c.Start(ctx) }()
	deadline := time.Now().Add(60 * time.Second)
	for done.Load() < passes {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("only %d of %d reconciles completed in 60s", done.Load(), passes)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-stopped; err != nil {
		t.Fatalf("controller: %v", err)
	}
	return driven{buf: buf, passes: done.Load()}
}

// idsOf is the reconcileID of each record, sorted.
func idsOf(recs []map[string]any) []string {
	var out []string
	for _, r := range recs {
		id, _ := r["reconcileID"].(string)
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool { return strings.Join(a, "\x00") == strings.Join(b, "\x00") }

// The headline test: a definition whose chart has no values.schema.json, through the real connector,
// the real managed reconciler and a real controller-runtime controller. Every reconcile returns the
// refusal, so controller-runtime logs one "Reconciler error" for it, and the engine logs exactly one
// "definition refused" for it, carrying the reconcileID controller-runtime generated for THAT
// reconcile. Compared as multisets of IDs: a missing, extra, doubled or different ID fails it.
func TestRefusalLineCarriesTheReconcileID(t *testing.T) {
	tgz := chartTGZ(t, noRootSchema)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tgz) }))
	t.Cleanup(srv.Close)

	cd := refusalCD()
	cd.Spec.Chart.Url = srv.URL + "/contradicting-0.1.0.tgz"
	buf, engine, ctrlLog := recordingLoggers()
	kc := clientfake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(cd).WithStatusSubresource(cd).Build()
	conn := &connector{
		dynamic: dynfake.NewSimpleDynamicClient(scheme(t)), client: k8sfake.NewSimpleClientset(),
		kube: kc, apiReader: kc, log: engine, pluralizer: notFoundPluralizer{},
	}
	d := driveOver(t, kc, cd, conn, buf, engine, ctrlLog, 4)

	errs := buf.lines(t, "Reconciler error")
	refused := buf.lines(t, contractMsg)
	// The control: the instrument sees controller-runtime's lines, and the error is the refusal's.
	if int64(len(errs)) != d.passes {
		t.Fatalf("%d \"Reconciler error\" lines for %d reconciles: the instrument does not see controller-runtime's line", len(errs), d.passes)
	}
	for _, e := range errs {
		if id, _ := e["reconcileID"].(string); id == "" {
			t.Fatalf("controller-runtime's line carries no reconcileID: %v", e)
		}
	}
	if len(refused) != len(errs) {
		t.Fatalf("%d %q lines for %d \"Reconciler error\" lines, want one each", len(refused), contractMsg, len(errs))
	}
	if got, want := idsOf(refused), idsOf(errs); !equalStrings(got, want) {
		t.Fatalf("reconcileIDs on the refusal lines %v differ from controller-runtime's %v", got, want)
	}
	for _, r := range refused {
		if r["reason"] != cdreason.ReasonValuesSchemaMissing || r["verdict"] != "failed" ||
			r["namespace"] != "krateo-system" || r["name"] != "refused" || r["generation"] != float64(7) {
			t.Errorf("refusal line has the wrong values: %v", r)
		}
	}
}

// The reconcileID is reachable from every ExternalClient method the runtime calls: the ID seen inside
// Observe and inside Create is the one on controller-runtime's line for that reconcile. A plain error
// from Create is not a refusal, so it also yields no refusal line.
func TestReconcileIDReachesObserveAndCreate(t *testing.T) {
	ext := &stubExternal{
		observe: func(_ context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (reconciler.ExternalObservation, error) {
			cr.SetConditions(cdreason.Creating.Condition())
			return reconciler.ExternalObservation{ResourceExists: false}, nil
		},
		create: func(context.Context, *compositiondefinitionsv1alpha1.CompositionDefinition) error {
			return errors.New("a plain failure")
		},
	}
	buf, engine, ctrlLog := recordingLoggers()
	d := drive(t, refusalCD(), stubConnector{ext}, buf, engine, ctrlLog, 3)

	errs := buf.lines(t, "Reconciler error")
	if int64(len(errs)) != d.passes {
		t.Fatalf("%d \"Reconciler error\" lines for %d reconciles", len(errs), d.passes)
	}
	want := idsOf(errs)
	for _, method := range []string{"observe", "create"} {
		got := append([]string(nil), ext.ids[method]...)
		sort.Strings(got)
		if !equalStrings(got, want) {
			t.Errorf("reconcileIDs seen in %s %v differ from controller-runtime's %v", method, got, want)
		}
	}
	if n := len(buf.lines(t, contractMsg)); n != 0 {
		t.Errorf("a plain Create error logged %d refusal lines", n)
	}
}

// The three arms that must stay silent, and a refusal raised from Update, through the real path.
func TestRefusalLineOnlyForAFailedClassReadyAssessedError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ext       *stubExternal
		wantLines int // per reconcile
		wantErrs  bool
		reason    string
		policy    string // krateo.io/management-policy annotation, when set
	}{
		{
			name: "a converging reason marked ReadyAssessed logs nothing",
			ext: &stubExternal{observe: func(_ context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (reconciler.ExternalObservation, error) {
				cr.SetConditions(cdreason.Creating.Condition())
				return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(errors.New("assessed but converging"))
			}},
			wantErrs: true,
		},
		{
			name: "a successful reconcile logs nothing",
			ext: &stubExternal{observe: func(_ context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (reconciler.ExternalObservation, error) {
				cr.SetConditions(cdreason.Available.Condition())
				return reconciler.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
			}},
		},
		{
			name: "an error not marked ReadyAssessed logs nothing, whatever Ready says",
			ext: &stubExternal{observe: func(_ context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (reconciler.ExternalObservation, error) {
				cr.SetConditions(cdreason.ValuesSchemaMissing.WithMessage("set, but the error is plain"))
				return reconciler.ExternalObservation{}, errors.New("plain")
			}},
			wantErrs: true,
		},
		{
			// The runtime's own error, not marked ReadyAssessed: provider-runtime decides it from the
			// annotation and an Observe that reports the definition absent, then sets Ready itself.
			name:   "an observe-only definition that is absent logs one line per reconcile (IsCreateWithheldByPolicy)",
			policy: "observe",
			ext: &stubExternal{observe: func(context.Context, *compositiondefinitionsv1alpha1.CompositionDefinition) (reconciler.ExternalObservation, error) {
				return reconciler.ExternalObservation{ResourceExists: false}, nil
			}},
			wantLines: 1, wantErrs: true, reason: string(rtv1.ReasonCreateWithheldByPolicy),
		},
		{
			// The stale-reason hazard: Ready kept CreateWithheldByPolicy from an earlier pass and this
			// pass fails with a plain error. The reason alone must not log.
			name: "a plain error with a stale CreateWithheldByPolicy Ready reason logs nothing",
			ext: &stubExternal{observe: func(_ context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (reconciler.ExternalObservation, error) {
				cr.SetConditions(rtv1.CreateWithheldByPolicy("stale, from an earlier pass"))
				return reconciler.ExternalObservation{}, errors.New("plain")
			}},
			wantErrs: true,
		},
		{
			name: "a failed-class refusal from Update logs one line per reconcile",
			ext: &stubExternal{
				observe: func(_ context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (reconciler.ExternalObservation, error) {
					cr.SetConditions(cdreason.Available.Condition())
					return reconciler.ExternalObservation{ResourceExists: true, ResourceUpToDate: false}, nil
				},
				update: func(_ context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) error {
					cr.SetConditions(cdreason.RemoteChartUnreachable.WithMessage("cluster-local"))
					return reconciler.ReadyAssessed(errors.New("cluster-local"))
				},
			},
			wantLines: 1, wantErrs: true, reason: cdreason.ReasonRemoteChartUnreachable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf, engine, ctrlLog := recordingLoggers()
			// A reconcile that succeeds is polled again only after the poll interval: one pass.
			passes := int64(3)
			if !tc.wantErrs {
				passes = 1
			}
			cd := refusalCD()
			if tc.policy != "" {
				cd.SetAnnotations(map[string]string{"krateo.io/management-policy": tc.policy})
			}
			d := drive(t, cd, stubConnector{tc.ext}, buf, engine, ctrlLog, passes)
			errs := buf.lines(t, "Reconciler error")
			if tc.wantErrs && int64(len(errs)) != d.passes {
				t.Fatalf("%d \"Reconciler error\" lines for %d reconciles: the control did not fire", len(errs), d.passes)
			}
			if !tc.wantErrs && len(errs) != 0 {
				t.Fatalf("%d \"Reconciler error\" lines on a reconcile that succeeds", len(errs))
			}
			refused := buf.lines(t, contractMsg)
			if int64(len(refused)) != int64(tc.wantLines)*d.passes {
				t.Fatalf("%d refusal lines for %d reconciles, want %d each", len(refused), d.passes, tc.wantLines)
			}
			if tc.wantLines > 0 {
				if got, want := idsOf(refused), idsOf(errs); !equalStrings(got, want) {
					t.Errorf("refusal reconcileIDs %v differ from controller-runtime's %v", got, want)
				}
				for _, r := range refused {
					if r["reason"] != tc.reason || r["verdict"] != "failed" {
						t.Errorf("wrong reason or verdict: %v", r)
					}
				}
			}
		})
	}
}

// The line's shape is a consumer contract: the message, the level, the key names it adds, and that none
// repeats a key the logger already writes. The expectations are literals in this file.
func TestRefusalLineContract(t *testing.T) {
	ext := &stubExternal{observe: func(_ context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (reconciler.ExternalObservation, error) {
		cr.SetConditions(cdreason.ValuesSchemaMissing.WithMessage("m"))
		return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(errors.New("m"))
	}}
	buf, engine, _ := recordingLoggers()
	cd := refusalCD()
	// The real managed reconciler, called directly: no controller-runtime, so no reconcileID on the ctx.
	kc := clientfake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(cd).WithStatusSubresource(cd).Build()
	managed := newRefusalReconciler(t, kc, stubConnector{ext}, engine)
	if _, err := managed.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cd)}); !reconciler.IsReadyAssessed(err) {
		t.Fatalf("Reconcile did not return the ReadyAssessed refusal: %v", err)
	}
	raws := []string{}
	for _, ln := range buf.raw() {
		if strings.Contains(ln, `"msg":"`+contractMsg+`"`) {
			raws = append(raws, ln)
		}
	}
	if len(raws) != 1 {
		t.Fatalf("%d lines with msg %q, want 1 (all: %v)", len(raws), contractMsg, buf.raw())
	}
	t.Logf("the line: %s", raws[0])
	var rec map[string]any
	if err := json.Unmarshal([]byte(raws[0]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["level"] != "INFO" && rec["level"] != "info" {
		t.Errorf("level = %v, want Info", rec["level"])
	}
	for _, k := range strings.Split(contractKeys, ",") {
		if _, ok := rec[k]; !ok {
			t.Errorf("key %q is missing from the line: %s", k, raws[0])
		}
		if n := len(regexp.MustCompile(`"`+k+`":`).FindAllString(raws[0], -1)); n != 1 {
			t.Errorf("key %q appears %d times on the line, want once: %s", k, n, raws[0])
		}
	}
	// With no controller-runtime ctx there is no ID to log: the key stays, empty, rather than vanishing.
	if v, ok := rec["reconcileID"]; !ok || v != "" {
		t.Errorf("reconcileID = %v, %v outside controller-runtime, want the key present and empty", v, ok)
	}
	// Only the contract's keys are the line's own: every other key is the logger's (level, msg, ...), and
	// is the same set a line from this logger without the refusal's keys carries, plus "controller".
	engine.Info("probe")
	var probe map[string]any
	for _, ln := range buf.raw() {
		if strings.Contains(ln, `"msg":"probe"`) {
			_ = json.Unmarshal([]byte(ln), &probe)
		}
	}
	own := strings.Split(contractKeys, ",")
	var extra []string
	for k := range rec {
		if _, inProbe := probe[k]; inProbe {
			continue
		}
		extra = append(extra, k)
	}
	sort.Strings(extra)
	sort.Strings(own)
	if !equalStrings(extra, own) {
		t.Errorf("keys the line adds to the logger's own: %v, the contract says %v", extra, own)
	}
}

// The doc also says what the line does not cover: a failed-verdict Ready reason written by anything other than
// core-provider (provider-runtime's reconciler) gets no refusal line. The reasons and their writers are read from
// cd-ready-reasons.json, the same source of truth the consumer reads, and each must be named in that section.
func TestRefusalLineDocumentedBoundary(t *testing.T) {
	b, err := os.ReadFile("../../../../../docs/internals/engine-log-lines.md")
	if err != nil {
		t.Fatal(err)
	}
	const heading = "## What the line does not cover"
	_, section, ok := strings.Cut(string(b), heading)
	if !ok {
		t.Fatalf("the doc has no %q section", heading)
	}
	if i := strings.Index(section, "\n## "); i >= 0 {
		section = section[:i]
	}
	j, err := os.ReadFile("../../../../../docs/cd-ready-reasons.json")
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		Reasons []struct {
			Condition string   `json:"condition"`
			Reason    string   `json:"reason"`
			Verdict   string   `json:"verdict"`
			Writers   []string `json:"writers"`
		} `json:"reasons"`
	}
	if err := json.Unmarshal(j, &reg); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, r := range reg.Reasons {
		if r.Condition != string(rtv1.TypeReady) || r.Verdict != string(cdreason.Failed) {
			continue
		}
		for _, w := range r.Writers {
			if w == string(cdreason.WriterCoreProvider) {
				continue
			}
			checked++
			if !strings.Contains(section, "`"+r.Reason+"`") {
				t.Errorf("the %q section does not list the failed-verdict reason %s, written by %s", heading, r.Reason, w)
			}
		}
	}
	// A control: the registry has at least one such reason today, so a zero would mean the read failed.
	if checked == 0 {
		t.Fatal("no failed-verdict Ready reason with a non-core-provider writer was read from cd-ready-reasons.json")
	}
}

// The doc a consumer reads names the same message and keys, so the doc and the code cannot drift apart.
func TestRefusalLineDocumented(t *testing.T) {
	b, err := os.ReadFile("../../../../../docs/internals/engine-log-lines.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	if !strings.Contains(doc, "`"+contractMsg+"`") {
		t.Errorf("the doc does not name the message %q", contractMsg)
	}
	for _, k := range strings.Split(contractKeys, ",") {
		if !strings.Contains(doc, "`"+k+"`") {
			t.Errorf("the doc does not name the key %q", k)
		}
	}
	for _, r := range cdreason.Table() {
		if r.Type() == rtv1.TypeReady && r.ParentVerdict() == cdreason.Failed && r.Writer() == cdreason.WriterCoreProvider {
			if !strings.Contains(doc, "`"+r.String()+"`") {
				t.Errorf("the doc does not list the failed-class reason %s", r.String())
			}
		}
	}
}

// ONE LINE PER FAILING RECONCILE, counted per call of the real managed reconciler (the hook is the runtime's:
// it fires once on a Reconcile that returns an error). Each row says how many refusal lines ONE Reconcile
// call writes, and the control on each row is the error (or its absence) that call returned. The mutants
// this kills: the hook not installed (every want-1 row reads 0) and the verdict filter dropped (the
// converging row reads 1).
func TestRefusalLineOncePerFailingReconcile(t *testing.T) {
	statusConflict := apierrors.NewConflict(schema.GroupResource{Group: compositiondefinitionsv1alpha1.Group, Resource: "compositiondefinitions"}, "refused", errors.New("the object has been modified"))
	observeRefusal := func(cond func() rtv1.Condition, err error) *stubExternal {
		return &stubExternal{observe: func(_ context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (reconciler.ExternalObservation, error) {
			cr.SetConditions(cond())
			return reconciler.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, err
		}}
	}
	for _, tc := range []struct {
		name       string
		ext        *stubExternal
		statusFail error // returned by every status write
		wantErr    bool
		wantLines  int
		wantReason string
	}{
		{
			name:      "a failed-verdict refusal from Observe: one line",
			ext:       observeRefusal(func() rtv1.Condition { return cdreason.ValuesSchemaMissing.WithMessage("m") }, reconciler.ReadyAssessed(errors.New("m"))),
			wantErr:   true,
			wantLines: 1, wantReason: cdreason.ReasonValuesSchemaMissing,
		},
		{
			name:    "a converging reason with a ReadyAssessed error: none",
			ext:     observeRefusal(func() rtv1.Condition { return cdreason.Creating.Condition() }, reconciler.ReadyAssessed(errors.New("m"))),
			wantErr: true,
		},
		{
			name:    "a failed-verdict reason with an error not marked ReadyAssessed: none",
			ext:     observeRefusal(func() rtv1.Condition { return cdreason.ValuesSchemaMissing.WithMessage("m") }, errors.New("plain")),
			wantErr: true,
		},
		{
			name: "a nil-returning pass: none",
			ext:  observeRefusal(func() rtv1.Condition { return cdreason.Available.Condition() }, nil),
		},
		{
			// v1.23.0: a conflict from a method requeues with a nil error, so the hook is not called.
			name: "a conflict from Observe, which the runtime requeues without an error: none",
			ext:  observeRefusal(func() rtv1.Condition { return cdreason.ValuesSchemaMissing.WithMessage("m") }, statusConflict),
		},
		{
			// The deliberate behaviour (PR body, c): the pass's error is ReadyAssessed and the Ready condition the pass
			// set, in memory, is failed-verdict, so the line is written although the status write was rejected.
			name:       "a refusal whose status write conflicts: one line, the conflict is the error",
			ext:        observeRefusal(func() rtv1.Condition { return cdreason.ValuesSchemaMissing.WithMessage("m") }, reconciler.ReadyAssessed(errors.New("m"))),
			statusFail: statusConflict,
			wantErr:    true,
			wantLines:  1, wantReason: cdreason.ReasonValuesSchemaMissing,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf, engine, _ := recordingLoggers()
			cd := refusalCD()
			kc := clientfake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(cd).WithStatusSubresource(cd).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if tc.statusFail != nil {
						return tc.statusFail
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				}}).Build()
			rec := newRefusalReconciler(t, kc, stubConnector{tc.ext}, engine)
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cd)}
			for call := 1; call <= 3; call++ {
				before := len(buf.lines(t, contractMsg))
				_, err := rec.Reconcile(context.Background(), req)
				// The control: the call returned the error, or not, that the row says.
				if (err != nil) != tc.wantErr {
					t.Fatalf("call %d: Reconcile error = %v, want an error: %v", call, err, tc.wantErr)
				}
				lines := buf.lines(t, contractMsg)
				if got := len(lines) - before; got != tc.wantLines {
					t.Fatalf("call %d: %d %q lines from one Reconcile, want %d (all: %v)", call, got, contractMsg, tc.wantLines, buf.raw())
				}
				if tc.wantLines > 0 && lines[len(lines)-1]["reason"] != tc.wantReason {
					t.Errorf("call %d: line reason = %v, want %s", call, lines[len(lines)-1]["reason"], tc.wantReason)
				}
			}
		})
	}
}

// IsCreateWithheldByPolicy true, but Ready says something else: the predicate alone must not log. The
// runtime never produces this pair (it sets CreateWithheldByPolicy in the same pass that returns the
// error), so it cannot be driven through the reconciler; it is the hook called with the pair by hand,
// the only way to hold the reason check apart from the predicate.
func TestRefusalLineWithheldErrorNeedsTheWithheldReason(t *testing.T) {
	buf, engine, _ := recordingLoggers()
	cr := refusalCD()
	cr.SetConditions(cdreason.ValuesSchemaMissing.WithMessage("a failed reason, but not the withheld one"))
	err := fmt.Errorf("observe: %w", reconciler.ErrCreateWithheldByPolicy)
	if !reconciler.IsCreateWithheldByPolicy(err) {
		t.Fatal("the control: the wrapped error is not recognised by the predicate")
	}
	refusalHook(engine)(context.Background(), cr, err)
	if n := len(buf.lines(t, contractMsg)); n != 0 {
		t.Errorf("%d refusal lines for the withheld error with Ready reason %s", n, cr.GetCondition(rtv1.TypeReady).Reason)
	}
	// The same error with the matching reason does log (the control for the zero above).
	cr.SetConditions(rtv1.CreateWithheldByPolicy("m"))
	refusalHook(engine)(context.Background(), cr, err)
	if n := len(buf.lines(t, contractMsg)); n != 1 {
		t.Errorf("%d refusal lines for the withheld error with the matching reason, want 1", n)
	}
}

// The stale-reason hazard at the hook: a plain error arrives with Ready still reading
// CreateWithheldByPolicy (kept from an earlier pass). The reason alone must not log. This holds the
// predicate apart from the reason check: the reconciler-driven row of the same hazard is silent for a
// plain error whatever the hook does, so it cannot tell the predicate from its absence.
func TestRefusalLineStaleWithheldReasonNeedsTheWithheldError(t *testing.T) {
	buf, engine, _ := recordingLoggers()
	cr := refusalCD()
	cr.SetConditions(rtv1.CreateWithheldByPolicy("stale, from an earlier pass"))
	err := errors.New("plain")
	if reconciler.IsCreateWithheldByPolicy(err) || reconciler.IsReadyAssessed(err) {
		t.Fatal("the control: the plain error is recognised")
	}
	refusalHook(engine)(context.Background(), cr, err)
	if n := len(buf.lines(t, contractMsg)); n != 0 {
		t.Errorf("%d refusal lines for a plain error with a stale CreateWithheldByPolicy reason", n)
	}
	// The control for the zero: the same Ready with the withheld error logs.
	refusalHook(engine)(context.Background(), cr, fmt.Errorf("observe: %w", reconciler.ErrCreateWithheldByPolicy))
	if n := len(buf.lines(t, contractMsg)); n != 1 {
		t.Errorf("%d refusal lines for the withheld error, want 1", n)
	}
}
