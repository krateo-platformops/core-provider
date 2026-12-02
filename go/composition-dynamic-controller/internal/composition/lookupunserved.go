package composition

import (
	"errors"
	"regexp"
	"sync"
	"text/template"
	"time"

	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
)

// core-provider#797 (and installer#1150): a chart's `lookup` at a composition version that a CRD
// prune just stopped serving, or that a version add has not yet made served, fails the dry-run render
// with
//
//	error calling lookup: unable to get apiresource from unstructured: composition.krateo.io/v0-6-0,
//	Kind=IdentityLifecycle: the server could not find the requested resource
//
// helm wraps that into a template error, plumbing marks it ErrTemplateExecution, and Observe used to
// record Ready=False/Unavailable for as long as the apiserver's served set kept moving. The next
// render, after it settles, succeeds: the failure says the cluster is changing under the render, not
// that the chart is wrong. So Observe answers it with controller.RequeueAfter (nothing written, no
// retry budget) for a bounded time, and with today's path once the bound is spent.

// lookupUnservedRecheck is how soon Observe looks again after such a render.
const lookupUnservedRecheck = 5 * time.Second

// lookupUnservedBound is how long the same (composition, kind) may keep failing this way and still be
// treated as transient. Past it a chart that hard-codes a version that is never served surfaces as
// today (Ready=False/Unavailable with the real message). Decided in #797: bounded like #577 and #774,
// and in memory only, because a status field would be a composition-status schema change. Its
// consequence: a cdc restart restarts the grace, so a permanently failing chart is held back by at
// most this much more per restart.
const lookupUnservedBound = 2 * time.Minute

// lookupGraceKeepFor is how long an entry survives without being refreshed before it is dropped, so
// a composition deleted while failing does not leave its entry behind forever.
const lookupGraceKeepFor = time.Hour

// groupVersionDiscovery is the one discovery call the check needs: the same call helm's lookup makes
// (helm pkg/engine/lookup_func.go getAPIResourceForGVK), so the re-check asks the apiserver exactly
// the question the render asked.
type groupVersionDiscovery interface {
	ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error)
}

// lookupGVKPattern is the GVK in helm's lookup error. helm does NOT carry it in a typed field: it is
// only in the message (`errors.Wrapf(err, "unable to get apiresource from unstructured: %s",
// gvk.String())`, gvk.String() = "group/version, Kind=kind"), so it is read from that fixed prefix.
// It is a LOCATOR, never the verdict: it is applied only to an error that is already typed (a
// template.ExecError whose chain holds a NotFound StatusError), and the discovery re-check decides. A
// message that does not match leaves the error on today's path.
var lookupGVKPattern = regexp.MustCompile(`unable to get apiresource from unstructured: ([^\s,:]*), Kind=([^\s:,]+)`)

// lookupOnUnservedKind reports whether err is a chart `lookup` that failed because the apiserver did
// not serve the kind it asked about at render time, and which kind. All of:
//
//   - err is a failure inside the chart's templates (template.ExecError in the chain);
//   - the chain holds a NotFound StatusError. helm's lookup swallows an object NotFound itself, so a
//     NotFound that reaches the render error is the discovery of the group-version answering "no such
//     resource" (measured, #797);
//   - the GVK can be read from the error (lookupGVKPattern);
//   - a FRESH discovery for that group-version ANSWERS: either the kind is not served now (the prune
//     is still in effect), or it is served now, in which case the served set CHANGED between the
//     render and this check (the add race, installer#1150: the render saw a version in the CRD list
//     before discovery served it). Both are the apiserver moving. A discovery that does not answer
//     (any error other than NotFound) is not evidence of either, so it is not transient: "could not
//     determine" never reads as transient.
func lookupOnUnservedKind(err error, d groupVersionDiscovery) (gvk schema.GroupVersionKind, servedNow, ok bool) {
	var none schema.GroupVersionKind
	if err == nil || d == nil {
		return none, false, false
	}
	var execErr template.ExecError
	if !errors.As(err, &execErr) || !apierrors.IsNotFound(err) {
		return none, false, false
	}
	m := lookupGVKPattern.FindStringSubmatch(err.Error())
	if m == nil {
		return none, false, false
	}
	gv, perr := schema.ParseGroupVersion(m[1])
	if perr != nil {
		return none, false, false
	}
	gvk = gv.WithKind(m[2])
	list, derr := d.ServerResourcesForGroupVersion(gv.String())
	switch {
	case derr == nil:
		for _, r := range list.APIResources {
			if r.Kind == gvk.Kind {
				return gvk, true, true
			}
		}
		return gvk, false, true // the group-version is served but the kind is not
	case apierrors.IsNotFound(derr):
		return gvk, false, true
	default:
		return none, false, false
	}
}

// lookupGrace remembers, in memory, when each (composition, kind) first failed this way. The zero
// value is ready to use.
type lookupGrace struct {
	mu    sync.Mutex
	now   func() time.Time // nil: time.Now
	first map[lookupGraceKey]time.Time
	seen  map[lookupGraceKey]time.Time
}

type lookupGraceKey struct {
	uid types.UID
	gvk schema.GroupVersionKind
}

func (g *lookupGrace) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// within records a failure of (uid, gvk) and reports how long that pair has been failing since the
// first time it was recorded, and whether that is still inside the bound.
func (g *lookupGrace) within(uid types.UID, gvk schema.GroupVersionKind) (since time.Duration, inside bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock()
	if g.first == nil {
		g.first, g.seen = map[lookupGraceKey]time.Time{}, map[lookupGraceKey]time.Time{}
	}
	for k, t := range g.seen {
		if now.Sub(t) > lookupGraceKeepFor {
			delete(g.first, k)
			delete(g.seen, k)
		}
	}
	k := lookupGraceKey{uid, gvk}
	if _, ok := g.first[k]; !ok {
		g.first[k] = now
	}
	g.seen[k] = now
	since = now.Sub(g.first[k])
	return since, since < lookupUnservedBound
}

// clear forgets every kind recorded for uid: a render of that composition succeeded.
func (g *lookupGrace) clear(uid types.UID) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k := range g.first {
		if k.uid == uid {
			delete(g.first, k)
			delete(g.seen, k)
		}
	}
}

// lookupDiscovery is the discovery the re-check asks: a fresh, uncached client on the handler's
// config, as helm's lookup uses. A shared cached client would answer from the very state the render
// raced. nil when the handler has no config (tests that do not inject one).
func (h *handler) lookupDiscovery() groupVersionDiscovery {
	if h.lookupDiscoveryOverride != nil {
		return h.lookupDiscoveryOverride
	}
	if h.kubeconfig == nil {
		return nil
	}
	c, err := discovery.NewDiscoveryClientForConfig(rest.CopyConfig(h.kubeconfig))
	if err != nil {
		return nil
	}
	return c
}

// deferOnTransientLookup is Observe's answer to a failed render: when it is a lookup of a kind the
// apiserver is moving under (see the file comment) and the same (composition, kind) has been failing
// for less than lookupUnservedBound, it returns the controller.RequeueAfter error to hand back, and
// true. Nothing is recorded on the composition and no retry budget is spent. Otherwise it returns
// false and the caller takes today's path.
func (h *handler) deferOnTransientLookup(log logging.Logger, uid types.UID, renderErr error) (error, bool) {
	gvk, servedNow, ok := lookupOnUnservedKind(renderErr, h.lookupDiscovery())
	if !ok {
		return nil, false
	}
	since, inside := h.lookupGrace.within(uid, gvk)
	if !inside {
		log.Warn("A chart lookup keeps failing on a kind the apiserver does not serve; the grace for a moving served set is spent, so this is now reported as a failure",
			"gvk", gvk.String(), "servedNow", servedNow, "failingFor", since.String(), "bound", lookupUnservedBound.String(), "error", renderErr.Error())
		return nil, false
	}
	log.Info("A chart lookup hit a kind the apiserver does not serve at render time; treating it as transient and rendering again soon",
		"gvk", gvk.String(), "servedNow", servedNow, "failingFor", since.String(), "bound", lookupUnservedBound.String(), "requeueAfter", lookupUnservedRecheck.String())
	return controller.RequeueAfter(renderErr, lookupUnservedRecheck), true
}
