package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #773: a retryable chart-fetch failure holds a reconciled definition's Ready for 3 failures or 2
// minutes, whichever comes first. Everything else keeps #649's immediate Ready=False/Unavailable.

func registryStatus(code int) error {
	u, _ := url.Parse("https://ghcr.io/v2/krateoplatformops/chart/manifests/1.0.0")
	return fmt.Errorf("reading chart: %w", fmt.Errorf("failed to resolve reference: %w",
		&errcode.ErrorResponse{Method: http.MethodGet, URL: u, StatusCode: code}))
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

var deadline = fmt.Errorf("reading chart: %w", fmt.Errorf("failed to fetch manifest: %w", context.DeadlineExceeded))

func TestRetryableChartFetch_773(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"deadline exceeded through wrapping", deadline, true},
		{"net.Error that times out", fmt.Errorf("x: %w", &url.Error{Op: "Get", URL: "https://ghcr.io", Err: timeoutErr{}}), true},
		{"connection refused", fmt.Errorf("x: %w", &net.OpError{Op: "dial", Err: &net.OpError{Err: syscall.ECONNREFUSED}}), true},
		{"connection reset", fmt.Errorf("x: %w", &net.OpError{Op: "read", Err: syscall.ECONNRESET}), true},
		{"DNS temporary failure", fmt.Errorf("x: %w", &net.DNSError{Err: "server misbehaving", IsTemporary: true}), true},
		{"DNS timeout", fmt.Errorf("x: %w", &net.DNSError{Err: "i/o timeout", IsTimeout: true}), true},
		{"registry 500", registryStatus(500), true},
		{"registry 503", registryStatus(503), true},
		{"registry 429", registryStatus(429), true},
		{"registry 401", registryStatus(401), false},
		{"registry 403", registryStatus(403), false},
		{"registry 404", registryStatus(404), false},
		{"registry 400", registryStatus(400), false},
		{"DNS name does not exist", fmt.Errorf("x: %w", &net.DNSError{Err: "no such host", IsNotFound: true}), false},
		{"canceled", fmt.Errorf("x: %w", context.Canceled), false},
		{"unknown", errors.New("tgz archive should contain only one root dir"), false},
		{"plain-HTTP status text (no typed error)", errors.New("failed to fetch https://x/c.tgz : 503 Service Unavailable"), false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := retryableChartFetch(tc.err); got != tc.want {
				t.Fatalf("retryableChartFetch = %v, want %v", got, tc.want)
			}
		})
	}
}

type graceHarness struct {
	t     *testing.T
	kc    client.Client
	now   time.Time
	cd    *compositiondefinitionsv1alpha1.CompositionDefinition
	req   *memberRequeue
	nodes int
}

func newGraceHarness(t *testing.T) *graceHarness {
	cd := cdWithStatusGVK("composition.krateo.io/v1-0-0", "FireworksApp", "fireworksapps")
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://ghcr.io/krateoplatformops/chart", Version: "1.0.0"}
	cd.SetConditions(cdreason.Available.Condition())
	kc := clientfake.NewClientBuilder().WithScheme(scheme(t)).
		WithObjects(cd, generatedCRD("fireworksapps", "composition.krateo.io", "v1-0-0")).WithStatusSubresource(cd).Build()
	return &graceHarness{t: t, kc: kc, cd: cd, req: &memberRequeue{}, now: time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)}
}

// external is a FRESH controller instance each call, reading nothing but the clock and the shared queue.
func (h *graceHarness) external() *external {
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{compositionDefinitionsGVR: "CompositionDefinitionList"})
	return &external{kube: h.kc, mgmt: h.kc, mgmtDynamic: dyn, requeue: h.req, clock: func() time.Time { return h.now }}
}

// fail runs one failing pass on a fresh controller over cd and returns the answer.
func (h *graceHarness) fail(cd *compositiondefinitionsv1alpha1.CompositionDefinition, cause error) (obsExists, upToDate bool, err error) {
	h.t.Helper()
	obs, err := h.external().observeWithoutChart(context.Background(), cd, cause, logging.NewNopLogger())
	return obs.ResourceExists, obs.ResourceUpToDate, err
}

// persist is what the runtime does after a pass: write the status. reload is what a restarted controller
// (or Observe's own re-read through apiReader) sees.
func (h *graceHarness) persist(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
	h.t.Helper()
	if err := h.kc.Status().Update(context.Background(), cd); err != nil {
		h.t.Fatal(err)
	}
}

func (h *graceHarness) reload() *compositiondefinitionsv1alpha1.CompositionDefinition {
	h.t.Helper()
	fresh := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := h.kc.Get(context.Background(), client.ObjectKeyFromObject(h.cd), fresh); err != nil {
		h.t.Fatal(err)
	}
	return fresh
}

func readyReason(cd *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	c := cd.GetCondition("Ready")
	return string(c.Status) + "/" + string(c.Reason)
}

func (h *graceHarness) wantUnavailable(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
	h.t.Helper()
	if got := readyReason(cd); got != "False/Unavailable" {
		h.t.Fatalf("Ready = %s, want False/Unavailable", got)
	}
}

func (h *graceHarness) wantHeld(cd *compositiondefinitionsv1alpha1.CompositionDefinition, failures int) {
	h.t.Helper()
	if got := readyReason(cd); got != "True/Available" {
		h.t.Fatalf("Ready = %s, want True/Available kept", got)
	}
	if cd.Status.ChartFetch == nil || cd.Status.ChartFetch.ConsecutiveFailures != failures {
		h.t.Fatalf("status.chartFetch = %+v, want %d consecutive failures", cd.Status.ChartFetch, failures)
	}
}

func TestChartFetchGrace_773_SingleTimeoutKeepsReady(t *testing.T) {
	t.Attr("okf-feature", "chart-fetch-grace")
	h := newGraceHarness(t)
	exists, upToDate, err := h.fail(h.cd, deadline)
	if err != nil || !exists || !upToDate {
		t.Fatalf("exists=%v upToDate=%v err=%v; want an up-to-date answer so the runtime neither creates nor updates", exists, upToDate, err)
	}
	h.wantHeld(h.cd, 1)
	if !h.cd.Status.ChartFetch.FirstFailureAt.Time.Equal(h.now) {
		t.Errorf("firstFailureAt = %v, want %v", h.cd.Status.ChartFetch.FirstFailureAt, h.now)
	}
	// Observed again soon: the poll hook, which the runtime asks for its requeue, returns <= 20 s.
	if d := memberPollHook(h.req)(h.cd, 10*time.Minute); d > 20*time.Second {
		t.Errorf("requeue = %v, want <= 20s", d)
	}
}

func TestChartFetchGrace_773_ThreeConsecutiveTimeoutsGoUnavailable(t *testing.T) {
	t.Attr("okf-feature", "chart-fetch-grace")
	h := newGraceHarness(t)
	for i := 1; i <= 2; i++ {
		h.fail(h.cd, deadline)
		h.persist(h.cd)
		h.cd = h.reload()
		h.now = h.now.Add(20 * time.Second)
		h.wantHeld(h.cd, i)
	}
	h.fail(h.cd, deadline)
	h.wantUnavailable(h.cd)
	if h.cd.Status.ChartFetch == nil || h.cd.Status.ChartFetch.ConsecutiveFailures != 3 {
		t.Errorf("status.chartFetch = %+v, want the run kept at 3 so it stays Unavailable", h.cd.Status.ChartFetch)
	}
}

func TestChartFetchGrace_773_TwoMinutesGoUnavailableBeforeThreeFailures(t *testing.T) {
	h := newGraceHarness(t)
	h.fail(h.cd, deadline)
	h.persist(h.cd)
	h.cd = h.reload()
	h.now = h.now.Add(2*time.Minute + time.Second)
	h.fail(h.cd, deadline)
	h.wantUnavailable(h.cd)
	if h.cd.Status.ChartFetch.ConsecutiveFailures != 2 {
		t.Fatalf("failures = %d, want 2: the window, not the count, ended the grace", h.cd.Status.ChartFetch.ConsecutiveFailures)
	}

	// Control for the boundary: the same second pass inside the window is still held.
	h = newGraceHarness(t)
	h.fail(h.cd, deadline)
	h.persist(h.cd)
	h.cd = h.reload()
	h.now = h.now.Add(2*time.Minute - time.Second)
	h.fail(h.cd, deadline)
	h.wantHeld(h.cd, 2)
}

func TestChartFetchGrace_773_NonRetryableIsChartUnreadableAtOnce(t *testing.T) {
	t.Attr("okf-feature", "chart-fetch-grace")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"401", registryStatus(401)},
		{"403", registryStatus(403)},
		{"404", registryStatus(404)},
		{"unknown", errors.New("tgz archive should contain only one root dir")},
		{"plain-HTTP 503 text, which carries no typed status", errors.New("failed to fetch https://x/c.tgz : 503 Service Unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGraceHarness(t)
			// A run in progress is ended by a non-retryable failure.
			h.cd.Status.ChartFetch = &compositiondefinitionsv1alpha1.ChartFetchStatus{FirstFailureAt: metav1.NewTime(h.now), ConsecutiveFailures: 1}
			exists, upToDate, err := h.fail(h.cd, tc.err)
			if err != nil || !exists || upToDate {
				t.Fatalf("exists=%v upToDate=%v err=%v; want today's answer (exists, not up to date)", exists, upToDate, err)
			}
			if got := readyReason(h.cd); got != "False/ChartUnreadable" {
				t.Fatalf("Ready = %s, want False/ChartUnreadable (a retry does not cure it)", got)
			}
			if msg := h.cd.GetCondition("Ready").Message; !strings.Contains(msg, "chart could not be read") {
				t.Errorf("message %q does not name the cause", msg)
			}
			if h.cd.Status.ChartFetch != nil {
				t.Errorf("status.chartFetch = %+v, want it cleared", h.cd.Status.ChartFetch)
			}
		})
	}
}

// Held only when there is a Ready worth keeping: no GVK on status means the definition never reconciled
// and #713 refuses it as before, and a definition being deleted is never held.
func TestChartFetchGrace_773_NotHeldWhereThereIsNothingToKeep(t *testing.T) {
	t.Run("never reconciled: the #713 refusal", func(t *testing.T) {
		h := newGraceHarness(t)
		h.cd.Status.ApiVersion, h.cd.Status.Resource = "", ""
		_, _, err := h.fail(h.cd, deadline)
		if err == nil {
			t.Fatal("want the #713 refusal error")
		}
		h.wantUnavailable(h.cd)
	})
	t.Run("being deleted: teardown does not wait, the run is untouched", func(t *testing.T) {
		h := newGraceHarness(t)
		now := metav1.NewTime(h.now)
		h.cd.DeletionTimestamp = &now
		h.cd.Finalizers = []string{"managedresource.krateo.io/finalizer"}
		h.fail(h.cd, deadline)
		h.wantUnavailable(h.cd)
		if h.cd.Status.ChartFetch != nil {
			t.Errorf("status.chartFetch = %+v, want none for a definition being deleted", h.cd.Status.ChartFetch)
		}
	})
	t.Run("create handshake in flight", func(t *testing.T) {
		h := newGraceHarness(t)
		meta.SetExternalCreatePending(h.cd, h.now)
		h.fail(h.cd, deadline)
		h.wantUnavailable(h.cd)
	})
}

// A restart mid-streak: each pass runs on a fresh controller over the definition as the API server
// stores it, so only status.chartFetch carries the run.
func TestChartFetchGrace_773_StreakSurvivesARestart(t *testing.T) {
	h := newGraceHarness(t)
	h.fail(h.cd, deadline)
	h.persist(h.cd)

	h.now = h.now.Add(20 * time.Second)
	restarted := h.reload() // what a new process reads
	if restarted.Status.ChartFetch == nil || restarted.Status.ChartFetch.ConsecutiveFailures != 1 {
		t.Fatalf("stored status.chartFetch = %+v, want 1 failure", restarted.Status.ChartFetch)
	}
	h.fail(restarted, deadline)
	h.wantHeld(restarted, 2)
	h.persist(restarted)

	h.now = h.now.Add(20 * time.Second)
	again := h.reload()
	h.fail(again, deadline)
	h.wantUnavailable(again) // the third failure is counted across two restarts
}

// Success after 2 failures clears the run: Observe reads the chart, and the stored run is gone.
func TestChartFetchGrace_773_SuccessClearsTheStreak(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(chartYAMLTGZ(t, "apiVersion: v2\nname: contents\nversion: 1.0.0\n"))
	}))
	t.Cleanup(srv.Close)
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	cd.SetName("contents")
	cd.SetNamespace("krateo-system")
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: srv.URL + "/contents-1.0.0.tgz", Version: "1.0.0"}
	cd.Status.ChartFetch = &compositiondefinitionsv1alpha1.ChartFetchStatus{FirstFailureAt: metav1.NewTime(time.Now()), ConsecutiveFailures: 2}
	req := &memberRequeue{}
	req.set(client.ObjectKeyFromObject(cd), time.Now().Add(-time.Minute)) // what the held pass left behind
	kc := clientfake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(cd).WithStatusSubresource(cd).Build()
	e := &external{
		kube: kc, mgmt: kc, apiReader: kc, requeue: req,
		mgmtDynamic: dynfake.NewSimpleDynamicClient(scheme(t)),
		client:      k8sfake.NewSimpleClientset(),
		log:         logging.NewNopLogger(),
		pluralizer:  notFoundPluralizer{},
	}
	_, _ = e.Observe(context.Background(), cd)
	if cd.Status.ChartFetch != nil {
		t.Errorf("status.chartFetch = %+v after a chart read that succeeded, want cleared", cd.Status.ChartFetch)
	}
	if d := memberPollHook(req)(cd, 10*time.Minute); d != 10*time.Minute {
		t.Errorf("poll interval = %v, want the plain 10m: the held pass's requeue must not outlive the run", d)
	}
}

// Through Observe: a fetch that ends in a deadline holds Ready; the same Observe with the chart gone
// (404) does not.
func TestChartFetchGrace_773_ObserveWiring(t *testing.T) {
	t.Attr("okf-feature", "chart-fetch-grace")
	run := func(t *testing.T, status int, ctx context.Context) *compositiondefinitionsv1alpha1.CompositionDefinition {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(srv.Close)
		h := newGraceHarness(t)
		h.cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: srv.URL + "/c-1.0.0.tgz", Version: "1.0.0"}
		if err := h.kc.Update(context.Background(), h.cd); err != nil {
			t.Fatal(err)
		}
		e := h.external()
		e.apiReader, e.mgmtDynamic = h.kc, dynfake.NewSimpleDynamicClient(scheme(t))
		e.client, e.log, e.pluralizer = k8sfake.NewSimpleClientset(), logging.NewNopLogger(), notFoundPluralizer{}
		_, _ = e.Observe(ctx, h.cd)
		return h.cd
	}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	held := run(t, http.StatusOK, expired)
	if got := readyReason(held); got != "True/Available" || held.Status.ChartFetch == nil || held.Status.ChartFetch.ConsecutiveFailures != 1 {
		t.Errorf("deadline: Ready = %s, chartFetch = %+v; want True/Available kept with 1 failure", got, held.Status.ChartFetch)
	}
	gone := run(t, http.StatusNotFound, context.Background())
	if got := readyReason(gone); got != "False/ChartUnreadable" || gone.Status.ChartFetch != nil {
		t.Errorf("404: Ready = %s, chartFetch = %+v; want False/ChartUnreadable and no run", got, gone.Status.ChartFetch)
	}
}
