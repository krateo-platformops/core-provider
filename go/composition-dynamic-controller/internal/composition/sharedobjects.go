package composition

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/metrics"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/metadata"
)

// Two Helm releases that both render one object take it from each other, and deleting either deletes it for both
// (#1075). This names such objects and changes nothing.

const (
	reasonObjectsShared = "ObjectsShared"

	sharedOwnerTimeout = 10 * time.Second
	maxSharedNamed     = 5
)

// What is known about the release an object's marks name. "Not known" is its own answer: the marks of a release
// that is gone are nobody's, so taking one for the other decides who may keep the object.
const (
	ownerExists  = "exists"
	ownerGone    = "gone"
	ownerUnknown = "unknown"
	// objectUnread: the object itself could not be read, so nobody knows whose it is.
	objectUnread = "unread"
)

// sharedObjects is the last answer for each composition.
type sharedObjects struct {
	mu sync.Mutex
	by map[types.UID]sharedAnswer
}

type sharedAnswer struct {
	counts map[string]int
	told   string // the last text that was reported; it outlives an answer without shared objects
}

// remember stores counts for uid and reports whether text is new.
func (s *sharedObjects) remember(uid types.UID, counts map[string]int, text string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.by == nil {
		s.by = map[types.UID]sharedAnswer{}
	}
	a := s.by[uid]
	a.counts = counts
	tell := text != "" && text != a.told
	if tell {
		a.told = text
	}
	s.by[uid] = a
	return tell
}

func (s *sharedObjects) forget(uid types.UID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.by, uid)
}

func (s *sharedObjects) counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := map[string]int{ownerExists: 0, ownerGone: 0, ownerUnknown: 0, objectUnread: 0}
	for _, a := range s.by {
		for k, v := range a.counts {
			n[k] += v
		}
	}
	return n
}

func (h *handler) reportSharedAfterPass(ctx context.Context, mg *unstructured.Unstructured, res *helmconfig.ReconcileResult) {
	if res != nil {
		h.reportShared(ctx, mg, res.Foreign, res.ForeignUnread)
	}
}

func (h *handler) reportSharedAfter(ctx context.Context, mg *unstructured.Unstructured, op *helmconfig.OperationResult) {
	if op != nil {
		h.reportShared(ctx, mg, op.Foreign, 0)
	}
}

// reportShared names the objects of mg's chart that another existing release owns: an event and a log line when
// the answer changes, and the gauge on every pass.
func (h *handler) reportShared(ctx context.Context, mg *unstructured.Unstructured, foreign []helmconfig.ForeignObject, unread int) {
	counts := map[string]int{objectUnread: unread}
	var named, shown []string // for the log, and for the event: see below
	if len(foreign) > 0 {
		if h.kubeconfig == nil {
			return
		}
		cctx, cancel := context.WithTimeout(ctx, sharedOwnerTimeout)
		defer cancel()
		states := map[types.NamespacedName]string{}
		for _, o := range foreign {
			owner := types.NamespacedName{Namespace: o.ReleaseNamespace, Name: o.ReleaseName}
			state, ok := states[owner]
			if !ok {
				state = h.releaseState(cctx, owner)
				states[owner] = state
			}
			counts[state]++
			if state == ownerGone {
				continue
			}
			object := strings.TrimPrefix(o.Resource+" "+strings.TrimPrefix(o.Namespace+"/"+o.Name, "/"), " ")
			full, forEvent := fmt.Sprintf("release %s in %s", owner.Name, owner.Namespace), releaseForEvent(owner, mg.GetNamespace())
			unknown := ""
			if state == ownerUnknown {
				unknown = ", which could not be looked up"
			}
			named = append(named, object+" ("+full+unknown+")")
			shown = append(shown, object+" ("+forEvent+unknown+")")
		}
		if ctx.Err() != nil { // the pass ends here; the next one asks
			return
		}
	}
	if text := sharedText(named); h.shared.remember(mg.GetUID(), counts, text) {
		xcontext.Logger(ctx).Warn(text)
		h.eventRecorder.Event(mg, event.Warning(reasonObjectsShared, "Reconcile", errors.New(sharedText(shown))))
	}
	h.writeSharedCounts(ctx)
}

// forgetShared takes a composition that is being deleted out of the counts. They are written here as well: when it is
// the controller's last one, no other pass writes them.
func (h *handler) forgetShared(ctx context.Context, uid types.UID) {
	h.shared.forget(uid)
	h.writeSharedCounts(ctx)
}

func (h *handler) writeSharedCounts(ctx context.Context) {
	m := metrics.FromContext(ctx)
	for state, n := range h.shared.counts() {
		m.SetSharedObjects(ctx, state, n)
	}
}

// releaseForEvent is owner as the event on a composition in namespace names it. Whoever may open the composition reads
// its events, and that need not include the other release's namespace; the log has the full name.
func releaseForEvent(owner types.NamespacedName, namespace string) string {
	if owner.Namespace != namespace {
		return "a release in another namespace"
	}
	return "release " + owner.Name
}

func sharedText(named []string) string {
	if len(named) == 0 {
		return ""
	}
	list, more := named, ""
	if len(named) > maxSharedNamed {
		list, more = named[:maxSharedNamed], fmt.Sprintf(" and %d more", len(named)-maxSharedNamed)
	}
	return fmt.Sprintf("Deleting this composition also deletes %d object(s) that belong to another Helm release too, and each release overwrites what the other wrote: %s%s",
		len(named), strings.Join(list, ", "), more)
}

// releaseState asks Helm's storage whether a release has any revision. Metadata only: the revisions hold another
// application's values.
func (h *handler) releaseState(ctx context.Context, release types.NamespacedName) string {
	if d := os.Getenv("HELM_DRIVER"); d != "" && d != "secret" && d != "secrets" {
		return ownerUnknown
	}
	c, err := metadata.NewForConfig(h.kubeconfig)
	if err != nil {
		return ownerUnknown
	}
	l, err := c.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).Namespace(release.Namespace).List(ctx,
		metav1.ListOptions{LabelSelector: labels.Set{"owner": "helm", "name": release.Name}.String(), Limit: 1})
	switch {
	case err != nil:
		xcontext.Logger(ctx).Info("The release that owns an object of this chart could not be looked up", "release", release.String(), "error", err.Error())
		return ownerUnknown
	case len(l.Items) == 0:
		return ownerGone
	}
	return ownerExists
}
