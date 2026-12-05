package composition

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"strconv"
	"strings"
	"time"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/plumbing/env"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The no-progress bound of a StatefulSet, DaemonSet or ReplicaSet child (core-provider#534, Diego,
// 2026-12-05).
//
// kstatus fails only a Deployment past progressDeadlineSeconds (cli-utils v1.2.2 core.go:184-186). The
// other three workload kinds have no Failed outcome, so a StatefulSet whose new pod crash-loops held
// its composition at Ready=False/Creating for good. They are bounded like a Deployment: a child that
// makes NO PROGRESS for longer than its deadline is read as failed (detail NoProgress), so the parent is
// Ready=False/Unavailable and names the child with its counts.
//
// "No progress for N seconds", never "not finished within N": a large StatefulSet rolling slowly and
// steadily changes its fingerprint at every step and never fails.
//
// The clock is status.childProgress on the composition, durable across a restart and a failed pass: the
// verdict is computed from the STORED progressedAt, never from memory. A missing record (first sight
// after an upgrade or a restart, or a write the apiserver pruned because the CRD schema did not declare
// the field yet) starts the clock now and reads converging. It never reads failed.

const (
	// progressDeadlineEnvvar overrides the default deadline of a workload that does not set its own.
	progressDeadlineEnvvar = "COMPOSITION_CONTROLLER_WORKLOAD_PROGRESS_DEADLINE"
	// maxChildProgress bounds status.childProgress. A converging child past it has no clock and stays
	// converging: never failed falsely, only unbounded as before.
	maxChildProgress = 64
	// detailNoProgress is the detail of a child failed by this bound.
	detailNoProgress = "NoProgress"
)

// defaultProgressDeadline is Deployment's own API default (spec.progressDeadlineSeconds, 600).
var defaultProgressDeadline = env.Duration(progressDeadlineEnvvar, 600*time.Second)

// progressClock is the clock of the bound; a test replaces it.
var progressClock = time.Now

// progressRecord is one entry of status.childProgress.
type progressRecord struct {
	child        string
	fp           string
	best         int64
	progressedAt time.Time
}

// isProgressBoundedKind: the kinds this bound covers. A Deployment has its own deadline in the API.
func isProgressBoundedKind(kind string) bool {
	return kind == "StatefulSet" || kind == "DaemonSet" || kind == "ReplicaSet"
}

// onDeleteStrategy: the workload is updated by hand, so its rollout does not progress by itself and
// is exempt from the bound.
func onDeleteStrategy(obj *unstructured.Unstructured) bool {
	t, _, _ := unstructured.NestedString(obj.Object, "spec", "updateStrategy", "type")
	return (obj.GetKind() == "StatefulSet" || obj.GetKind() == "DaemonSet") && t == "OnDelete"
}

// progressDeadlineOf is the deadline of obj: its krateo.io/progress-deadline-seconds annotation when it
// is a positive integer, else the default. bad is the annotation's value when it was present and
// unusable, so the caller can log it; there is no "disable" value.
func progressDeadlineOf(obj *unstructured.Unstructured) (d time.Duration, bad string) {
	v, ok := obj.GetAnnotations()[compositionMeta.AnnotationKeyProgressDeadlineSeconds]
	if !ok {
		return defaultProgressDeadline, ""
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 32)
	if err != nil || n <= 0 {
		return defaultProgressDeadline, v
	}
	return time.Duration(n) * time.Second, ""
}

func nestedInt(obj *unstructured.Unstructured, fields ...string) int64 {
	n, _, _ := unstructured.NestedInt64(obj.Object, fields...)
	return n
}

// progressFingerprint is the rollout's STRUCTURE, hashed, and best, the highest ready/available count.
//
// Ready and available are NOT in the hash: under CrashLoopBackOff a container with no readiness probe
// is Ready while it runs and not Ready between crashes, so readyReplicas can toggle and would reset the
// clock forever. They count only as a rise over best. A structural field changes when the rollout
// actually moves: a StatefulSet creates the next ordinal only after the previous one is ready, so
// updatedReplicas freezes under a crash-looping new pod.
func progressFingerprint(obj *unstructured.Unstructured) (fp string, best int64) {
	var parts []string
	add := func(k string, v any) { parts = append(parts, fmt.Sprintf("%s=%v", k, v)) }
	add("kind", obj.GetKind())
	add("generation", obj.GetGeneration())
	add("observedGeneration", nestedInt(obj, "status", "observedGeneration"))
	str := func(f string) string { s, _, _ := unstructured.NestedString(obj.Object, "status", f); return s }
	switch obj.GetKind() {
	case "StatefulSet":
		add("updateRevision", str("updateRevision"))
		add("currentRevision", str("currentRevision"))
		add("updatedReplicas", nestedInt(obj, "status", "updatedReplicas"))
		add("currentReplicas", nestedInt(obj, "status", "currentReplicas"))
		best = max(nestedInt(obj, "status", "readyReplicas"), nestedInt(obj, "status", "availableReplicas"))
	case "DaemonSet":
		add("desired", nestedInt(obj, "status", "desiredNumberScheduled"))
		add("current", nestedInt(obj, "status", "currentNumberScheduled"))
		add("updated", nestedInt(obj, "status", "updatedNumberScheduled"))
		best = max(nestedInt(obj, "status", "numberReady"), nestedInt(obj, "status", "numberAvailable"))
	case "ReplicaSet":
		add("fullyLabeled", nestedInt(obj, "status", "fullyLabeledReplicas"))
		best = max(nestedInt(obj, "status", "readyReplicas"), nestedInt(obj, "status", "availableReplicas"))
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:8]), best
}

// progressCounts is the "<ready>/<desired> ready, <updated>/<desired> updated" part of the message.
func progressCounts(obj *unstructured.Unstructured) string {
	switch obj.GetKind() {
	case "DaemonSet":
		d := nestedInt(obj, "status", "desiredNumberScheduled")
		return fmt.Sprintf("%d/%d ready, %d/%d updated", nestedInt(obj, "status", "numberReady"), d, nestedInt(obj, "status", "updatedNumberScheduled"), d)
	case "ReplicaSet":
		d := int64(1)
		if v, found, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas"); found {
			d = v
		}
		return fmt.Sprintf("%d/%d ready, %d/%d labeled", nestedInt(obj, "status", "readyReplicas"), d, nestedInt(obj, "status", "fullyLabeledReplicas"), d)
	}
	d := int64(1)
	if v, found, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas"); found {
		d = v
	}
	return fmt.Sprintf("%d/%d ready, %d/%d updated", nestedInt(obj, "status", "readyReplicas"), d, nestedInt(obj, "status", "updatedReplicas"), d)
}

// progressVerdict advances child's clock and says whether the rollout has stalled past deadline.
//
// prev is nil for a child with no record (first sight): the clock starts at now and failed is false.
// Progress is a changed fingerprint or a ready/available count above prev.best; anything else keeps
// prev's progressedAt. A stored time in the future (skew between pods) is read as now.
func progressVerdict(obj *unstructured.Unstructured, child string, prev *progressRecord, now time.Time, deadline time.Duration) (next progressRecord, failed bool, detail string) {
	fp, best := progressFingerprint(obj)
	next = progressRecord{child: child, fp: fp, best: best, progressedAt: now}
	if prev != nil && !prev.progressedAt.IsZero() && prev.fp == fp && best <= prev.best {
		next.best = prev.best
		next.progressedAt = prev.progressedAt
		if next.progressedAt.After(now) {
			next.progressedAt = now
		}
	}
	stalled := now.Sub(next.progressedAt)
	if stalled <= deadline {
		return next, false, ""
	}
	return next, true, fmt.Sprintf("%s: %s, no change for %s, deadline %s", detailNoProgress,
		progressCounts(obj), stalled.Round(time.Second), deadline)
}

// readChildProgress reads status.childProgress. An entry that cannot be read is dropped, which reads as
// first sight for its child: the clock restarts, and never fails.
func readChildProgress(mg *unstructured.Unstructured) map[string]progressRecord {
	out := map[string]progressRecord{}
	list, _, _ := unstructured.NestedSlice(mg.Object, "status", "childProgress")
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		child := stringField(m, "child")
		at, err := time.Parse(time.RFC3339, stringField(m, "progressedAt"))
		if child == "" || err != nil {
			continue
		}
		best, _ := int64Field(m, "best")
		out[child] = progressRecord{child: child, fp: stringField(m, "fp"), best: best, progressedAt: at}
	}
	return out
}

// writeChildProgress sets status.childProgress to recs, or removes it when there are none.
func writeChildProgress(mg *unstructured.Unstructured, recs []progressRecord) error {
	if len(recs) == 0 {
		unstructured.RemoveNestedField(mg.Object, "status", "childProgress")
		return nil
	}
	list := make([]any, 0, len(recs))
	for _, r := range recs {
		list = append(list, map[string]any{
			"child": r.child, "fp": r.fp, "best": r.best,
			"progressedAt": r.progressedAt.UTC().Format(time.RFC3339),
		})
	}
	return unstructured.SetNestedSlice(mg.Object, list, "status", "childProgress")
}

// progressBound is one rollup's use of the bound: the records it started from, and the ones it leaves.
type progressBound struct {
	prev map[string]progressRecord
	next []progressRecord
	now  time.Time
}

func newProgressBound(mg *unstructured.Unstructured) *progressBound {
	return &progressBound{prev: readChildProgress(mg), now: progressClock()}
}

// apply judges one child. A StatefulSet, DaemonSet or ReplicaSet that is converging gets its clock
// advanced and, when it has stalled past its deadline, is failed with detail NoProgress. Every other
// child, and any other verdict, passes through unchanged and keeps no record.
func (b *progressBound) apply(ctx context.Context, ref map[string]any, obj *unstructured.Unstructured, ev childEval) childEval {
	if ev.state != childConverging || obj == nil || !isProgressBoundedKind(obj.GetKind()) ||
		!strings.HasPrefix(obj.GetAPIVersion(), "apps/") || onDeleteStrategy(obj) {
		return ev
	}
	if len(b.next) >= maxChildProgress {
		return ev // no clock past the cap: converging, never failed
	}
	id := childID(ref)
	deadline, bad := progressDeadlineOf(obj)
	if bad != "" {
		xcontext.Logger(ctx).Info("Ignoring an unusable "+compositionMeta.AnnotationKeyProgressDeadlineSeconds+"; using the default",
			"child", id, "value", bad, "default", defaultProgressDeadline.String())
	}
	var prev *progressRecord
	if r, ok := b.prev[id]; ok {
		prev = &r
	}
	next, failed, detail := progressVerdict(obj, id, prev, b.now, deadline)
	b.next = append(b.next, next)
	if failed {
		return childEval{state: childFailed, detail: detail}
	}
	return ev
}
