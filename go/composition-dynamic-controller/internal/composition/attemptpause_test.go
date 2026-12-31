package composition

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

const refused1071 = `reconcile: upgrading to a changed desired state (values): cannot patch "web" with kind Deployment: Deployment.apps "web" is invalid: spec.selector: Invalid value: {"matchLabels":{"app":"b"}}: field is immutable`

// world1071 is a composition whose every Helm attempt fails, on a clock that nothing but the test moves.
type world1071 struct {
	helmconfig.Client
	h       *handler
	at      time.Time
	mg      *unstructured.Unstructured
	pkg     *archive.Info
	values  map[string]any
	token   string
	history []*helmconfig.Release
	listErr error
	tries   []time.Duration // since the start
	start   time.Time
}

func newWorld1071() *world1071 {
	w := &world1071{at: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC), values: map[string]any{"k": "v"},
		mg: &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"uid": "u-1", "generation": int64(2)}}},
		pkg: &archive.Info{URL: "oci://x/web", Version: "1.0.0", ChartDigest: "sha256:a",
			CompositionDefinitionInfo: &archive.CompositionDefinitionInfo{UID: "d-1", Generation: 3}},
		history: []*helmconfig.Release{{Revision: 1, Status: helmconfig.StatusDeployed, ChartVersion: "1.0.0"}}}
	w.start = w.at
	w.restart()
	return w
}

// restart is a new process: what it remembered is gone.
func (w *world1071) restart() {
	w.h = &handler{attempts: attempts{now: func() time.Time { return w.at }}}
}

func (w *world1071) History(context.Context, string, *helmconfig.HistoryConfig) ([]*helmconfig.Release, error) {
	return w.history, w.listErr
}

// pass is one reconcile, whose Helm operation fails with text when it is let through.
func (w *world1071) pass(t *testing.T, text string) error {
	t.Helper()
	ctx := context.WithValue(context.Background(), reconcileRequestKey{}, reconcileRequest{token: w.token, set: true})
	try := w.h.newAttempt(ctx, w.mg, w.pkg, w.values, latestRevision(w.history), planUpgrade)
	err := try.before(func(context.Context) error { return nil })(ctx)
	if waitingIn(err) != nil {
		return err
	}
	if err != nil {
		t.Fatal(err)
	}
	w.tries = append(w.tries, w.at.Sub(w.start))
	rev := &helmconfig.Release{Revision: latestRevision(w.history).Revision + 1, Status: helmconfig.StatusFailed, ChartVersion: w.pkg.Version, Values: map[string]any{"k": w.values["k"]}, Updated: w.at}
	if w.history = append(w.history, rev); len(w.history) > 3 { // what helm keeps by default: the deployed one and the latest
		w.history = append([]*helmconfig.Release{w.history[0]}, w.history[len(w.history)-2:]...)
	}
	return try.failed(ctx, w, "r", errors.New(text))
}

// run makes a pass every second.
func (w *world1071) run(t *testing.T, d time.Duration, text string) {
	t.Helper()
	for end := w.at.Add(d); w.at.Before(end); w.at = w.at.Add(time.Second) {
		if err := w.pass(t, text); err == nil {
			t.Fatal("a pass of a release that keeps failing reported nothing")
		}
	}
}

func (w *world1071) triesIn(from, to time.Duration) (n int) {
	for _, at := range w.tries {
		if at >= from && at < to {
			n++
		}
	}
	return n
}

// What the API server refuses for what it says is tried after 30 s, then 1, 2, 4, 8 and 10 minutes.
func TestAttemptPause_GrowsForARefusal(t *testing.T) {
	t.Attr("okf-feature", "failed-attempt-pauses")
	w := newWorld1071()
	w.run(t, 2*time.Hour, refused1071)
	if got, want := fmt.Sprint(w.tries[:min(9, len(w.tries))]), "[0s 30s 1m30s 3m30s 7m30s 15m30s 25m30s 35m30s 45m30s]"; got != want {
		t.Errorf("attempts at %s, want %s", got, want)
	}
	if n := w.triesIn(time.Hour, 2*time.Hour); n != 6 {
		t.Errorf("%d attempts in the second hour, want 6", n)
	}
}

// Whatever may pass by itself is tried again within 30 s, however long it has failed.
func TestAttemptPause_StaysShortForWhatMayPass(t *testing.T) {
	t.Attr("okf-feature", "failed-attempt-pauses")
	w := newWorld1071()
	w.run(t, 2*time.Hour, `failed calling webhook "x": no endpoints available for service "x"`)
	if got, want := fmt.Sprint(w.tries[:min(8, len(w.tries))]), "[0s 1s 3s 7s 15s 31s 1m1s 1m31s]"; got != want {
		t.Errorf("attempts at %s, want %s", got, want)
	}
	for i := 1; i < len(w.tries); i++ {
		if gap := w.tries[i] - w.tries[i-1]; gap > longestPause {
			t.Fatalf("attempt %d came after %s", i, gap)
		}
	}
	// A refusal after it begins its own pauses, and a passing failure after a refusal begins its own.
	w.at = w.at.Add(longestPause)
	from := w.at.Sub(w.start)
	w.run(t, 40*time.Second, refused1071)
	if n := w.triesIn(from, from+40*time.Second); n != 2 {
		t.Errorf("%d attempts in 40 s after the failure became a refusal, want 2", n)
	}
	w.run(t, 30*time.Minute, refused1071)
	w.at = w.at.Add(longestRefusedPause)
	from = w.at.Sub(w.start)
	w.run(t, 20*time.Second, "context deadline exceeded")
	if n := w.triesIn(from, from+20*time.Second); n != 5 {
		t.Errorf("%d attempts in 20 s after the refusal became a passing failure, want 5", n)
	}
}

func TestAttemptPause_AChangeIsTriedAtOnce(t *testing.T) {
	t.Attr("okf-feature", "failed-attempt-pauses")
	byHand := func(status helmconfig.Status) func(*world1071) {
		return func(w *world1071) {
			w.history = append(w.history, &helmconfig.Release{Revision: latestRevision(w.history).Revision + 1, Status: status})
		}
	}
	for name, change := range map[string]func(*world1071){
		"spec":                   func(w *world1071) { w.mg.SetGeneration(3) },
		"values":                 func(w *world1071) { w.values["k"] = "w" },
		"injected values":        func(w *world1071) { w.values["global"] = map[string]any{"a": "b"} },
		"chart version":          func(w *world1071) { w.pkg.Version = "1.0.1" },
		"chart digest":           func(w *world1071) { w.pkg.ChartDigest = "sha256:b" },
		"chart address":          func(w *world1071) { w.pkg.URL = "oci://y/web" },
		"definition":             func(w *world1071) { w.pkg.CompositionDefinitionInfo.Generation++ },
		"other definition":       func(w *world1071) { w.pkg.CompositionDefinitionInfo.UID = "d-2" },
		"requested":              func(w *world1071) { w.token = "now" },
		"rolled back by hand":    byHand(helmconfig.StatusDeployed),
		"failed by another hand": byHand(helmconfig.StatusFailed),
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld1071()
			w.run(t, 20*time.Minute, refused1071)
			before := len(w.tries)
			if w.run(t, 5*time.Second, refused1071); len(w.tries) != before {
				t.Fatal("control: an attempt without a change")
			}
			change(w)
			if w.run(t, 20*time.Second, refused1071); len(w.tries) != before+1 {
				t.Errorf("%d attempts in 20 s after the change, want 1", len(w.tries)-before)
			}
		})
	}
	// The annotation taken away asks for nothing.
	w := newWorld1071()
	w.token = "now"
	w.run(t, time.Minute, refused1071)
	before := len(w.tries)
	w.token = ""
	if w.run(t, 10*time.Second, refused1071); len(w.tries) != before {
		t.Error("an attempt because a request was removed")
	}
}

// A new process makes one attempt. The two stored revisions show how long the last pause was.
func TestAttemptPause_ARestartGoesOn(t *testing.T) {
	t.Attr("okf-feature", "failed-attempt-pauses")
	w := newWorld1071()
	w.run(t, time.Hour, refused1071)
	w.restart()
	from := w.at.Sub(w.start)
	w.run(t, time.Hour, refused1071)
	if n := w.triesIn(from, from+time.Hour); n < 5 || n > 7 {
		t.Errorf("%d attempts in the hour after the restart, want about 6: %v", n, w.tries)
	}
	if n := w.triesIn(from, from+time.Minute); n != 1 {
		t.Errorf("%d attempts in the first minute after the restart, want 1", n)
	}
	// Not taken from a revision that was made with other values: that is the first failure of these.
	w = newWorld1071()
	w.run(t, 30*time.Minute, refused1071)
	w.restart()
	w.values["k"] = "w"
	from = w.at.Sub(w.start)
	w.run(t, 40*time.Second, refused1071)
	if n := w.triesIn(from, from+40*time.Second); n != 2 {
		t.Errorf("%d attempts in 40 s with new values after the restart, want 2", n)
	}
}

// Only the attempt that left a failed revision counts.
func TestAttemptPause_WhatIsNotRemembered(t *testing.T) {
	ctx := context.Background()
	stopped, stop := context.WithCancel(ctx)
	stop()
	for name, tc := range map[string]struct {
		ctx   context.Context
		err   error
		begin bool
		do    func(*world1071)
	}{
		"control":                      {ctx, errors.New("x"), true, func(*world1071) {}},
		"failed before the revision":   {ctx, errors.New("x"), false, func(*world1071) {}},
		"the controller is stopping":   {stopped, errors.New("x"), true, func(*world1071) {}},
		"another operation holds it":   {ctx, helmconfig.ErrOperationInProgress, true, func(*world1071) {}},
		"the history can't be read":    {ctx, errors.New("x"), true, func(w *world1071) { w.listErr = errors.New("unreachable") }},
		"no revision was written":      {ctx, errors.New("x"), true, func(w *world1071) { w.history = w.history[:1] }},
		"the revision is still locked": {ctx, errors.New("x"), true, func(w *world1071) { w.history[1].Status = helmconfig.StatusPendingUpgrade }},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld1071()
			w.history[0].Status = helmconfig.StatusFailed // so that "no revision was written" is told by the revision alone
			try := w.h.newAttempt(ctx, w.mg, w.pkg, w.values, w.history[0], planUpgrade)
			w.history = append(w.history, &helmconfig.Release{Revision: 2, Status: helmconfig.StatusFailed})
			tc.do(w)
			if tc.begin {
				if err := try.begin(); err != nil {
					t.Fatal(err)
				}
			}
			err := try.failed(tc.ctx, w, "r", tc.err)
			_, next := splitNextAttempt(err)
			_, held := w.h.attempts.get("u-1")
			if want := name == "control"; !errors.Is(err, tc.err) || (next != "") != want || held != want {
				t.Errorf("err %v, remembered %v, want %v", err, held, want)
			}
		})
	}
}

// The pause is over with the failure, and what is not looked at any more is dropped.
func TestAttemptPause_Forgets(t *testing.T) {
	w := newWorld1071()
	w.run(t, time.Minute, refused1071)
	w.h.newAttempt(context.Background(), w.mg, w.pkg, w.values, nil, planUpgrade).succeeded()
	if _, ok := w.h.attempts.get("u-1"); ok {
		t.Error("remembered after a success")
	}
	w.run(t, time.Second, refused1071)
	w.at = w.at.Add(2 * attemptKeepFor)
	w.h.attempts.set(types.UID("u-2"), failedAttempt{next: w.at})
	if _, ok := w.h.attempts.get("u-1"); ok {
		t.Error("still remembered an hour after its pause")
	}
}

func TestRefusedForWhatItSays(t *testing.T) {
	for text, want := range map[string]bool{
		refused1071: true,
		`cannot patch "a" with kind Widget: Widget.example.com "a" is invalid: x && cannot patch "s" with kind Service: Service "s" is invalid: spec.clusterIPs[0]: Invalid value: ["1"]: may not change once set`: true,
		`failed to create resource: Job.batch "j" is invalid: spec.template.spec.restartPolicy: Required value`:                                                                                                    true,
		`cannot patch "a" with kind Widget: Widget.example.com "a" is invalid: spec.size: Unsupported value: "xl"`:                                                                                                 false,
		`Service "s" is invalid: spec.ports[0].nodePort: Invalid value: 30080: provided port is already allocated`:                                                                                                 false,
		`deployments.apps "web" is forbidden: User "system:serviceaccount:a:b" cannot patch resource "deployments"`:                                                                                                false,
		`resource mapping not found for name: "a" namespace: "" from "": no matches for kind "Widget" in version "example.com/v1"`:                                                                                 false,
		`Internal error occurred: failed calling webhook "x": no endpoints available for service "x"`:                                                                                                              false,
		`Operation cannot be fulfilled on deployments.apps "web": the object has been modified`:                                                                                                                    false,
		`pre-upgrade hooks failed: 1 error occurred: job migrate failed: BackoffLimitExceeded`:                                                                                                                     false,
		`Put "https://10.0.0.1:443/apis/apps/v1": dial tcp 10.0.0.1:443: connect: connection refused`:                                                                                                              false,
		`context deadline exceeded`: false,
	} {
		if got := refusedForWhatItSays(errors.New(text)); got != want {
			t.Errorf("%v for %s", got, text)
		}
	}
	// What the repair before the attempt met says nothing about the attempt.
	if err := errors.Join(errors.New("no endpoints available"), errors.New(refused1071)); refusedForWhatItSays(err) {
		t.Error("judged by the repair")
	}
}

func TestFailedInstallReady_NamesTheNextAttempt(t *testing.T) {
	mg := ndPortal("")
	err := &nextAttempt{err: errors.New("hook failed"), at: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)}
	for n := int64(1); n <= installFailingAfter; n++ {
		_ = unstructured.SetNestedMap(mg.Object, map[string]any{"count": n, "lastError": "hook failed"}, "status", "installFailures")
		c := failedInstallReady(mg, err)
		if want := map[bool]string{true: "InstallFailing", false: "Creating"}[n >= installFailingAfter]; c.Reason != want ||
			!strings.Contains(c.Message, "hook failed; next attempt at 2026-12-31T10:00:00Z, or at once after a change or a requested reconciliation") {
			t.Errorf("after %d failures: %s %q", n, c.Reason, c.Message)
		}
	}
}
