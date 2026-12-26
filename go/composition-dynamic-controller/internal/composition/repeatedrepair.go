package composition

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/metrics"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// A repair counts as a success, so nobody learns when the same field has to be repaired for the hundredth time (#1092).
// Either another program writes it as well, or the chart renders another value each time; both stay until a person ends it.
const (
	reasonRepairedAgain = "RepairedAgain"

	// repairedAgainMessage is a CONSUMER CONTRACT (docs/internals/cdc-events-and-logs.md), with the keys object, paths
	// and repairs, and those the runtime's logger of the pass writes: kind, apiVersion, namespace, name, traceId.
	repairedAgainMessage = "composition repaired again"

	// A person who changes a field by hand does it once or twice. A program does it every time, whatever the resync
	// interval is, so this counts repairs in a span of time and not passes in a row.
	repeatedRepairs    = 5
	repeatedRepairSpan = time.Hour
	maxRepairsNamed    = 3
)

// repairs is when each path of each composition was repaired lately.
type repairs struct {
	mu sync.Mutex
	by map[types.UID]*repairedPaths
}

type repairedPaths struct {
	at   map[string][]time.Time // by object and path, at most repeatedRepairs each
	told time.Time
}

// note records that keys were repaired now. It returns those repaired repeatedRepairs times within the span, and
// whether to say so: when it begins, and once per span while it lasts.
func (r *repairs) note(uid types.UID, keys []string, now time.Time) (again []string, tell bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.by == nil {
		r.by = map[types.UID]*repairedPaths{}
	}
	p := r.by[uid]
	if p == nil {
		p = &repairedPaths{at: map[string][]time.Time{}}
		r.by[uid] = p
	}
	for k, at := range p.at { // forget what has been quiet for the span
		if now.Sub(at[len(at)-1]) > repeatedRepairSpan {
			delete(p.at, k)
		}
	}
	for _, k := range keys {
		at := append(p.at[k], now)
		at = at[max(0, len(at)-repeatedRepairs):]
		p.at[k] = at
		if len(at) == repeatedRepairs && now.Sub(at[0]) <= repeatedRepairSpan {
			again = append(again, k)
		}
	}
	slices.Sort(again)
	tell = len(again) > 0 && (p.told.IsZero() || now.Sub(p.told) > repeatedRepairSpan)
	if tell {
		p.told = now
	}
	return again, tell
}

func (r *repairs) forget(uid types.UID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.by, uid)
}

// repairKeys names what res repaired: each changed path, or the object when it was created or deleted as a whole.
// The keys of a Secret's data are not named.
func repairKeys(res *helmconfig.ReconcileResult) (keys []string) {
	for _, o := range res.ChangedObjects {
		paths := res.ChangedPaths[o]
		if len(paths) == 0 {
			keys = append(keys, o)
		}
		for _, p := range paths {
			if strings.HasPrefix(o, "v1/Secret/") {
				if field, _, _ := strings.Cut(p, "["); field == "data" || field == "stringData" {
					p = field
				} else if strings.HasPrefix(p, "data.") || strings.HasPrefix(p, "stringData.") {
					p, _, _ = strings.Cut(p, ".")
				}
			}
			keys = append(keys, o+" "+p)
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys) // each counts once in a pass
}

// logRepairedAgain writes one line for each object, of the first maxRepairsNamed.
func logRepairedAgain(log logging.Logger, again []string) {
	var objects []string
	paths := map[string][]string{}
	for _, k := range again {
		o, p, _ := strings.Cut(k, " ")
		if !slices.Contains(objects, o) {
			objects = append(objects, o)
		}
		if p != "" {
			paths[o] = append(paths[o], p)
		}
	}
	for _, o := range objects[:min(len(objects), maxRepairsNamed)] {
		log.Warn(repairedAgainMessage, "object", o, "paths", paths[o], "repairs", repeatedRepairs)
	}
}

// noteRepair counts a repair of mg (isRepair) and says so when the same path had to be repaired again and again. Ready
// stays: after each repair the composition is as wanted. Paths only, never a value.
func (h *handler) noteRepair(ctx context.Context, mg *unstructured.Unstructured, res *helmconfig.ReconcileResult) {
	if res == nil || !res.Changed || res.WriteWithheld {
		return
	}
	again, tell := h.repairs.note(mg.GetUID(), repairKeys(res), time.Now())
	if len(again) == 0 {
		return
	}
	metrics.FromContext(ctx).IncRepeatedRepairs(ctx)
	if !tell {
		return
	}
	named, more := again, ""
	if len(named) > maxRepairsNamed {
		named, more = again[:maxRepairsNamed], fmt.Sprintf(" and %d more", len(again)-maxRepairsNamed)
	}
	text := fmt.Sprintf("Repaired at least %d times within an hour, and changed again each time: %s%s. Another program writes it too, or the chart renders another value each time",
		repeatedRepairs, strings.Join(named, ", "), more)
	logRepairedAgain(xcontext.Logger(ctx), again)
	h.eventRecorder.Event(mg, event.Warning(reasonRepairedAgain, "Reconcile", errors.New(text)))
}
