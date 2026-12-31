//go:build envtest

package composition

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"helm.sh/helm/v3/pkg/release"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// chart1071 is chart640 with a Deployment whose selector is a value: a change of it is refused by the API server.
var chart1071 = func() map[string]string {
	c := map[string]string{"web.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  namespace: {{ .Release.Namespace }}\nspec:\n  selector:\n    matchLabels: {app: {{ .Values.sel | default \"a\" }}}\n" +
		"  template:\n    metadata:\n      labels: {app: {{ .Values.sel | default \"a\" }}}\n    spec:\n      containers:\n      - {name: c, image: busybox}\n"}
	for k, v := range chart640 {
		c[k] = v
	}
	return c
}()

// sim1071 is an arm whose handler lives on the test's own clock.
type sim1071 struct {
	*arm636
	at time.Time
}

func (e *env636) sim1071(t *testing.T, ns string) *sim1071 {
	t.Helper()
	s := &sim1071{arm636: e.arm(t, ns, getter636{url: serveChart636(t, "0.1.0", chart1071), ann: map[string]string{}}), at: time.Now()}
	s.restart()
	return s
}

// restart is a new process: what it remembered is gone.
func (s *sim1071) restart() {
	s.h.attempts.mu.Lock()
	defer s.h.attempts.mu.Unlock()
	s.h.attempts.by, s.h.attempts.now = nil, func() time.Time { return s.at }
}

func (s *sim1071) latest() (n int, status string) {
	s.t.Helper()
	h := strings.Fields(s.history())
	if _, err := fmt.Sscanf(strings.Replace(h[len(h)-1], ":", " ", 1), "%d %s", &n, &status); err != nil {
		s.t.Fatal(err)
	}
	return n, status
}

// pass is one Observe, and what it answered.
func (s *sim1071) pass() (controller.ExternalObservation, error) {
	s.t.Helper()
	return s.h.Observe(s.e.ctx, s.get())
}

// run makes a pass every step, and returns when the revisions came, since the start.
func (s *sim1071) run(d, step time.Duration) (at []time.Duration) {
	s.t.Helper()
	start := s.at
	last, _ := s.latest()
	for ; s.at.Sub(start) < d; s.at = s.at.Add(step) {
		_, _ = s.pass()
		if n, _ := s.latest(); n != last {
			at, last = append(at, s.at.Sub(start)), n
		}
	}
	return at
}

func (s *sim1071) condition(kind string) (c metav1.Condition) {
	conds, _, _ := unstructured.NestedSlice(s.get().Object, "status", "conditions")
	for _, x := range conds {
		if m := x.(map[string]any); m["type"] == kind {
			b, _ := json.Marshal(m)
			_ = json.Unmarshal(b, &c)
		}
	}
	return c
}

// hookRun is the pre-upgrade hook's object: helm makes it anew each time it runs.
func (s *sim1071) hookRun() string {
	if c := s.cmGet("pre-hook"); c != nil {
		return string(c.UID)
	}
	return ""
}

func (s *sim1071) badSelector() {
	s.edit(func(u *unstructured.Unstructured) {
		u.Object["spec"] = map[string]any{"k": "v1", "hookns": s.ns, "both": true, "sel": "b"}
	})
}

// The example of the issue: an upgrade the API server refuses writes a revision, and runs the pre-upgrade hook, after
// growing pauses. What the pause must not hold up goes on: the repair of the other objects, a change, a request.
func TestEnvtest_1071_ARefusedUpgradePauses(t *testing.T) {
	t.Attr("okf-feature", "failed-attempt-pauses")
	s := start636(t).sim1071(t, "refused1071")
	s.firstInstall(false)
	s.badSelector()
	at := s.run(10*time.Minute, 10*time.Second)
	if got, want := fmt.Sprint(at), "[0s 30s 1m30s 3m30s 7m30s]"; got != want {
		t.Fatalf("revisions at %s, want %s", got, want)
	}

	// What the user reads, and that a waiting pass changes nothing on the object.
	last, _ := s.h.attempts.get(s.get().GetUID())
	next := "next attempt at " + last.next.UTC().Format(time.RFC3339)
	ready := s.condition("Ready")
	t.Logf("SAMPLE Ready %s/%s: %s", ready.Status, ready.Reason, ready.Message)
	if ready.Reason != "Unavailable" || !strings.Contains(ready.Message, "spec.selector") || !strings.Contains(ready.Message, next) {
		t.Errorf("Ready %s/%s %q, want the refusal and %q", ready.Status, ready.Reason, ready.Message, next)
	}
	hook, version := s.hookRun(), s.get().GetResourceVersion()
	if hook == "" {
		t.Fatal("control: the pre-upgrade hook never ran")
	}
	obs, err := s.pass()
	if err != nil || !obs.ResourceExists || !obs.ResourceUpToDate || obs.RecheckAfter != last.next.Sub(s.at) ||
		len(obs.Conditions) != 1 || obs.Conditions[0].Reason != "ReconcileError" || !strings.Contains(obs.Conditions[0].Message, next) {
		t.Errorf("a waiting pass answered %+v, %v", obs, err)
	}
	if v := s.get().GetResourceVersion(); v != version {
		t.Errorf("a waiting pass changed the composition: %s -> %s", version, v)
	}
	if err := s.h.Update(s.e.ctx, s.get()); err == nil {
		t.Error("an Update during the pause reported success")
	}
	if n, _ := s.latest(); s.hookRun() != hook || n != 6 {
		t.Errorf("an Update during the pause: revision %d, the hook ran again: %v", n, s.hookRun() != hook)
	}

	// Another object of the release is still looked after.
	if err := s.e.kube.CoreV1().ConfigMaps(s.ns).Delete(s.e.ctx, "b", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pass(); err != nil || !s.cm("b") {
		t.Errorf("a deleted object during the pause: back %v, err %v", s.cm("b"), err)
	}

	// A requested reconciliation is an attempt, once.
	s.setAnnotation(compositionMeta.AnnotationKeyReconcileRequestedAt, "please")
	if at := s.run(20*time.Second, 5*time.Second); fmt.Sprint(at) != "[0s]" {
		t.Errorf("revisions after a request at %v, want one at once", at)
	}

	// A new controller makes one attempt.
	s.restart()
	if at := s.run(25*time.Second, 5*time.Second); fmt.Sprint(at) != "[0s]" {
		t.Errorf("revisions after a restart at %v, want one at once", at)
	}

	// The change that repairs it is applied at once, and the pauses are over.
	s.edit(func(u *unstructured.Unstructured) {
		u.Object["spec"] = map[string]any{"k": "v2", "hookns": s.ns, "both": true}
	})
	if err := s.observe(); err != nil {
		t.Fatal(err)
	}
	if _, status := s.latest(); status != "deployed" || s.cmGet("app") == nil || s.cmGet("app").Data["k"] != "v2" {
		t.Errorf("after the repair: %s", s.history())
	}
	if _, held := s.h.attempts.get(s.get().GetUID()); held {
		t.Error("still remembered after a success")
	}
	// Drift of the healthy release is repaired at once.
	if err := s.e.kube.AppsV1().Deployments(s.ns).Delete(s.e.ctx, "web", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = s.observe()
	if _, err := s.e.kube.AppsV1().Deployments(s.ns).Get(s.e.ctx, "web", metav1.GetOptions{}); err != nil {
		t.Errorf("the healthy release's Deployment did not come back: %v", err)
	}
}

// A failure that may pass is tried again within 30 seconds, and what passes is upgraded by the next attempt.
func TestEnvtest_1071_AFailureThatMayPassStaysQuick(t *testing.T) {
	t.Attr("okf-feature", "failed-attempt-pauses")
	s := start636(t).sim1071(t, "passing1071")
	s.firstInstall(false)
	s.edit(func(u *unstructured.Unstructured) {
		u.Object["spec"] = map[string]any{"k": "v2", "hookns": s.ns, "both": true, "prens": "late1071"}
	})
	if got, want := fmt.Sprint(s.run(2*time.Minute, time.Second)), "[0s 1s 3s 7s 15s 31s 1m1s 1m31s]"; got != want {
		t.Fatalf("revisions at %s, want %s", got, want)
	}
	s.e.arm(t, "late1071", getter636{}) // the namespace the hook needs
	at := s.run(35*time.Second, time.Second)
	if _, status := s.latest(); len(at) != 1 || status != "deployed" {
		t.Errorf("revisions at %v after the cause was gone: %s", at, s.history())
	}
	if _, held := s.h.attempts.get(s.get().GetUID()); held {
		t.Error("still remembered after an Observe that succeeded")
	}
}

// A first install that fails pauses the same way: no hook runs and no retry is counted in between.
func TestEnvtest_1071_AFailedFirstInstallPauses(t *testing.T) {
	t.Attr("okf-feature", "failed-attempt-pauses")
	s := start636(t).sim1071(t, "install1071")
	s.firstInstall(true)
	if last, _ := s.h.attempts.get(s.get().GetUID()); last.revision != 1 {
		t.Fatalf("the failed Create is not remembered: %+v", last)
	}
	if got, want := fmt.Sprint(s.run(2*time.Minute, time.Second)), "[1s 3s 7s 15s 31s 1m1s 1m31s]"; got != want {
		t.Fatalf("retries at %s, want %s", got, want)
	}
	// The clock stands at 2m, one second before the next attempt.
	s.at = s.at.Add(-time.Second)
	u, ready := s.get(), s.condition("Ready")
	t.Logf("SAMPLE Ready %s/%s: %s", ready.Status, ready.Reason, ready.Message)
	if n := installFailureCount(u); n != 8 || ready.Reason != "InstallFailing" || strings.Count(ready.Message, "next attempt at ") != 1 {
		t.Errorf("%d failures counted, Ready %s %q", n, ready.Reason, ready.Message)
	}
	hook, version := s.jobUID("hook-1"), u.GetResourceVersion()
	if obs, err := s.pass(); err != nil || obs.RecheckAfter <= 0 || s.jobUID("hook-1") != hook || s.get().GetResourceVersion() != version {
		t.Errorf("a waiting pass answered %+v, %v, or changed something", obs, err)
	}
	if err := s.h.Create(s.e.ctx, s.get()); err == nil || !strings.Contains(err.Error(), "next attempt at ") {
		t.Errorf("a Create during the pause: %v", err)
	}
	if err := s.h.Update(s.e.ctx, s.get()); err == nil {
		t.Error("an Update during the pause reported success")
	}
	if n, _ := s.latest(); n != 8 || s.jobUID("hook-1") != hook || installFailureCount(s.get()) != 8 {
		t.Errorf("a Create or Update during the pause installed: revision %d", n)
	}
	s.edit(s.fixSpec)
	if err := s.observe(); err != nil {
		t.Fatal(err)
	}
	if _, status := s.latest(); status != "deployed" {
		t.Errorf("the repaired spec was not installed at once: %s", s.history())
	}
}

// A release that is stuck is recovered during the pause: it is another revision than the one that failed.
func TestEnvtest_1071_AStuckReleaseIsRecoveredDuringThePause(t *testing.T) {
	s := start636(t).sim1071(t, "stuck1071")
	s.firstInstall(false)
	s.badSelector()
	s.run(3*time.Minute, 10*time.Second)
	n, _ := s.latest()
	r, err := s.storage().Get(s.relName(), n)
	if err != nil {
		t.Fatal(err)
	}
	stuck, info := *r, *r.Info
	stuck.Version, stuck.Info = n+1, &info
	stuck.Info.Status = release.StatusPendingUpgrade
	stuck.Info.LastDeployed.Time = time.Now().Add(-time.Hour)
	if err := s.storage().Create(&stuck); err != nil {
		t.Fatal(err)
	}
	_, _ = s.pass()
	if got, status := s.latest(); got != n+3 || status != "failed" { // the rollback, then the attempt it makes room for
		t.Errorf("history %s, want a rollback after revision %d and an attempt", s.history(), n+1)
	}
	if at := s.run(20*time.Second, 5*time.Second); len(at) != 0 {
		t.Errorf("revisions after the recovery at %v: the attempt after it has no pause", at)
	}
}

// The real runtime on the real clock: the next attempt comes when the condition says, without a resync.
func TestEnvtest_1071_TheRuntimeComesBackInTime(t *testing.T) {
	t.Attr("okf-feature", "failed-attempt-pauses")
	s := start636(t).sim1071(t, "runtime1071")
	s.firstInstall(false)
	s.badSelector()
	stop := s.runLogging(logging.NewNopLogger()) // its resync is an hour, and it sets the real clock
	defer stop()
	waitUntil(t, "the first attempt", 30*time.Second, func() bool { n, st := s.latest(); return n == 2 && st == "failed" })
	first := time.Now()
	waitUntil(t, "a Ready with the next attempt", 10*time.Second, func() bool { return strings.Contains(s.condition("Ready").Message, "next attempt at ") })
	waitUntil(t, "the second attempt", 60*time.Second, func() bool { n, _ := s.latest(); return n >= 3 })
	if took := time.Since(first); took < 28*time.Second || took > 40*time.Second {
		t.Errorf("the second attempt came after %s, want about 30s", took)
	}
	waitUntil(t, "Synced to say it failed", 10*time.Second, func() bool {
		c := s.condition("Synced")
		return c.Status == "False" && c.Reason == "ReconcileError"
	})
}
