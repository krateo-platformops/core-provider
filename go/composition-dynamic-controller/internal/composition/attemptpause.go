package composition

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
)

// The pauses between Helm attempts that fail (#1071). An attempt writes a revision and runs the chart's pre-upgrade or
// pre-install hooks, and the runtime alone repeats a failing one about six times a minute for ever: its retry budget is
// filled again at every resync.
//
// The pause stands before the revision and nowhere else, so a waiting pass still renders the chart, heals what the
// failed revision had applied, and recovers a release that is stuck. It holds only for the revision that this
// controller saw fail, made from the same inputs.
//
// The memory is in the process. A controller that starts anew makes one attempt and then goes on with the pause that the
// stored revisions show.
const (
	// Any failure that may pass by itself, which is every one that is not known to stay. The longest is about what the
	// runtime alone left between two of its bursts, so nothing waits longer than it did before the pauses.
	shortestPause = time.Second
	longestPause  = 30 * time.Second

	// A change that the API server refuses for what it says.
	shortestRefusedPause = 30 * time.Second
	longestRefusedPause  = 10 * time.Minute

	// attemptKeepFor is how long after its pause an attempt is remembered: a composition that failed and is not looked
	// at any more was deleted or moved to another controller.
	attemptKeepFor = time.Hour
)

// failedAttempt is the last failed attempt for a composition.
type failedAttempt struct {
	inputs   string // see newAttempt
	request  string // the reconciliation somebody had asked for
	revision int    // what the attempt left as the latest revision, failed
	refused  bool
	pause    time.Duration
	next     time.Time
	err      error // a *nextAttempt
}

// attempts holds them. The zero value is ready to use.
type attempts struct {
	mu  sync.Mutex
	now func() time.Time // nil: time.Now
	by  map[types.UID]failedAttempt
}

func (a *attempts) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *attempts) get(uid types.UID) (failedAttempt, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f, ok := a.by[uid]
	return f, ok
}

func (a *attempts) set(uid types.UID, f failedAttempt) {
	now := a.clock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.by == nil {
		a.by = map[types.UID]failedAttempt{}
	}
	for k, old := range a.by {
		if now.Sub(old.next) > attemptKeepFor {
			delete(a.by, k)
		}
	}
	a.by[uid] = f
}

func (a *attempts) forget(uid types.UID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.by, uid)
}

// nextAttempt is the error of a failed attempt, and when the next one comes.
type nextAttempt struct {
	err error
	at  time.Time
}

func (e *nextAttempt) Error() string { return e.err.Error() + "; " + e.when() }
func (e *nextAttempt) Unwrap() error { return e.err }
func (e *nextAttempt) when() string {
	return "next attempt at " + e.at.UTC().Format(time.RFC3339) + ", or at once after a change or a requested reconciliation"
}

// splitNextAttempt is what failed, and the sentence about the next attempt ("" when there is none).
func splitNextAttempt(err error) (error, string) {
	if n, ok := errors.AsType[*nextAttempt](err); ok {
		return n.err, n.when()
	}
	return err, ""
}

// waiting is returned instead of an attempt that is not due yet.
type waiting struct{ last failedAttempt }

func (w *waiting) Error() string { return w.last.err.Error() }
func (w *waiting) Unwrap() error { return w.last.err }

func waitingIn(err error) *waiting {
	w, _ := errors.AsType[*waiting](err)
	return w
}

// helmAttempt is one pass's Helm operation on the release. nil lets everything through.
type helmAttempt struct {
	all             *attempts
	uid             types.UID
	inputs, request string
	rel             *helmconfig.Release // the latest revision before it; nil: none
	begun           bool                // a revision is about to be written
}

// newAttempt takes what the operation is made of, before Helm sees the values: it may complete them in place. The
// generations cover what the values don't show, and the plan the annotations that decide between an install and an upgrade.
func (h *handler) newAttempt(ctx context.Context, mg *unstructured.Unstructured, pkg *archive.Info, values map[string]any, rel *helmconfig.Release, plan failedInstallPlan) *helmAttempt {
	if rel == nil {
		plan = planInstallAgain
	}
	a := &helmAttempt{all: &h.attempts, uid: mg.GetUID(), rel: rel}
	rr, _ := ctx.Value(reconcileRequestKey{}).(reconcileRequest)
	a.request = rr.token
	var definition any
	if cd := pkg.CompositionDefinitionInfo; cd != nil {
		definition = []any{cd.UID, cd.Generation}
	}
	if b, err := json.Marshal([]any{pkg.URL, pkg.Repo, pkg.Version, pkg.ChartDigest, definition, mg.GetGeneration(), plan, values}); err == nil {
		a.inputs = fmt.Sprintf("%x", sha256.Sum256(b))
	}
	return a
}

// due returns *waiting when the last attempt was the same one and its pause is not over.
func (a *helmAttempt) due() error {
	if a == nil {
		return nil
	}
	last, ok := a.all.get(a.uid)
	if !ok || a.inputs == "" || last.inputs != a.inputs || (a.request != "" && a.request != last.request) ||
		a.rel == nil || a.rel.Status != helmconfig.StatusFailed || a.rel.Revision != last.revision || !a.all.clock().Before(last.next) {
		return nil
	}
	return &waiting{last}
}

// begin is due for an operation that writes a revision as soon as it is called.
func (a *helmAttempt) begin() error {
	err := a.due()
	if a != nil {
		a.begun = err == nil
	}
	return err
}

// before is the BeforeRevision of a reconcile: begin, then record.
func (a *helmAttempt) before(record func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := a.begin(); err != nil {
			return err
		}
		return record(ctx)
	}
}

func (a *helmAttempt) succeeded() {
	if a != nil {
		a.all.forget(a.uid)
	}
}

// failed remembers the attempt that ended with err and returns err with the time of the next one. Only an attempt that left
// a failed revision costs anything; for any other err is returned as it is, and the runtime repeats it as it always did.
func (a *helmAttempt) failed(ctx context.Context, hc helmconfig.Client, releaseName string, err error) error {
	if a == nil || !a.begun || err == nil || startedNothing(err) || ctx.Err() != nil {
		return err
	}
	history, herr := hc.History(ctx, releaseName, &helmconfig.HistoryConfig{})
	if herr != nil {
		return err
	}
	latest := latestRevision(history)
	if latest == nil || latest.Status != helmconfig.StatusFailed || (a.rel != nil && latest.Revision == a.rel.Revision) {
		return err
	}
	f := failedAttempt{inputs: a.inputs, request: a.request, revision: latest.Revision, refused: refusedForWhatItSays(err)}
	shortest, longest := shortestPause, longestPause
	if f.refused {
		shortest, longest = shortestRefusedPause, longestRefusedPause
	}
	last, known := a.all.get(a.uid)
	switch {
	case known && last.inputs == f.inputs && last.refused == f.refused:
		f.pause = 2 * last.pause
	case !known:
		f.pause = 2 * sinceSameAttempt(history, latest)
	}
	f.pause = min(max(f.pause, shortest), longest)
	f.next = a.all.clock().Add(f.pause)
	f.err = &nextAttempt{err: err, at: f.next}
	a.all.set(a.uid, f)
	return f.err
}

func latestRevision(history []*helmconfig.Release) (latest *helmconfig.Release) {
	for _, r := range history {
		if r != nil && (latest == nil || r.Revision > latest.Revision) {
			latest = r
		}
	}
	return latest
}

// sinceSameAttempt is the time between latest and the revision before it, when that one failed with the same chart
// version and values. It is what an earlier process waited, or longer.
func sinceSameAttempt(history []*helmconfig.Release, latest *helmconfig.Release) time.Duration {
	for _, r := range history {
		if r == nil || r.Revision != latest.Revision-1 || r.Status != helmconfig.StatusFailed || r.ChartVersion != latest.ChartVersion {
			continue
		}
		a, aerr := json.Marshal(r.Values)
		b, berr := json.Marshal(latest.Values)
		if aerr == nil && berr == nil && string(a) == string(b) {
			return latest.Updated.Sub(r.Updated)
		}
	}
	return 0
}

// invalidObject is the API server's answer to an object it refuses as invalid (apierrors.NewInvalid): its kind, its group
// and its name. Helm hands on the answers for several objects as one text, so the typed error is gone.
var invalidObject = regexp.MustCompile(`(?:^|\s)[A-Z][A-Za-z0-9]*((?:\.[a-z0-9-]+)*) "[^"]*" is invalid: `)

// refusedForWhatItSays says whether err is a refusal that the same attempt meets again: a kind of Kubernetes itself with a
// value it doesn't take, such as a changed selector of a Deployment. Not a custom resource: a newer definition of its kind
// may be on its way, as in every update of a platform. Not a missing right, for the same reason. Nor an address or a port
// that another object holds.
func refusedForWhatItSays(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok && len(joined.Unwrap()) > 0 {
		err = joined.Unwrap()[0] // the second is what the repair before the attempt met
	}
	text := err.Error()
	if strings.Contains(text, "already allocated") {
		return false
	}
	for _, m := range invalidObject.FindAllStringSubmatch(text, -1) {
		if clientgoscheme.Scheme.IsGroupRegistered(strings.TrimPrefix(m[1], ".")) {
			return true
		}
	}
	return false
}

// recordWaiting writes the Ready that the last attempt ended with, for a pass that made none. The text is the same until
// the next attempt, so the API server records nothing for it. The returned error is marked controller.ReadyAssessed.
func recordWaiting(ctx context.Context, mg *unstructured.Unstructured, w *waiting, plan failedInstallPlan, opts tools.UpdateOptions) error {
	judged := judgedReconcileFailure(w.last.err)
	if plan == planInstallAgain {
		return failObserveWithCondition(ctx, mg, failedInstallReady(mg, w.last.err), fmt.Errorf("installing helm chart: %w", w.last.err), judged, opts)
	}
	return failObserveWithFinding(ctx, mg, fmt.Errorf("reconciling helm chart: %w", w.last.err), judged, opts)
}

// observeWaiting ends an Observe that made no attempt. Not with an error: the runtime repeats those within seconds. It
// reports nothing to do, as a graceful pause does, with the Synced of a failure, and asks for the pass that is due.
func (h *handler) observeWaiting(ctx context.Context, mg *unstructured.Unstructured, w *waiting, plan failedInstallPlan, opts tools.UpdateOptions) (controller.ExternalObservation, error) {
	err := recordWaiting(ctx, mg, w, plan, opts)
	if !controller.IsReadyAssessed(err) {
		return controller.ExternalObservation{}, err
	}
	return controller.ExternalObservation{
		ResourceExists: true, ResourceUpToDate: true,
		RecheckAfter: max(w.last.next.Sub(h.attempts.clock()), time.Second),
		Conditions:   []metav1.Condition{conditionreason.SyncedReconcileError.WithMessage("observe failed: " + err.Error())},
	}, nil
}
