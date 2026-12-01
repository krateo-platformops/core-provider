package compositionmirror

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sync"
	"time"

	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
)

// status.placement on a hub Composition of a remote CompositionDefinition (docs/design/placement-status.md).
// Written only here, as a JSON merge patch of that one key on the status subresource, so it never
// overwrites a sibling and never conflicts. mirrorStatusUp preserves it and its equality guard ignores it.

const (
	placementKey = "placement"

	// placementHeartbeat is how stale status.placement.lastMirroredAt may get on a Placed composition
	// before it is rewritten (Diego, 2026-12-01). The portal calls Placed stale after three of these.
	placementHeartbeat = 5 * time.Minute

	placementMessageMax = 512

	placementModeRemote = "Remote"
)

// PlacementState is the closed set of status.placement.state values.
type PlacementState string

const (
	PlacementPlaced            PlacementState = "Placed"
	PlacementPending           PlacementState = "Pending"
	PlacementTargetNotSeeded   PlacementState = "TargetNotSeeded"
	PlacementTargetNotFound    PlacementState = "TargetNotFound"
	PlacementTargetUnreachable PlacementState = "TargetUnreachable"
	PlacementMirrorFailing     PlacementState = "MirrorFailing"
	// PlacementAnnotationIgnored is defined for the schema and the consumer contract but NOT written by
	// this controller: it is the local-definition case, which needs its own watcher (a later change).
	// PlacementPending is likewise defined and unwritten: every pass attempts the mirror before it writes.
	PlacementAnnotationIgnored PlacementState = "AnnotationIgnored"
)

// servedChecker says whether the spoke behind target serves gvr, by asking its discovery. It is only
// called on the 404 path, so the happy path pays nothing.
type servedChecker func(ctx context.Context, target string, gvr schema.GroupVersionResource) (bool, error)

// spokeServes asks a spoke's discovery whether gvr is a served resource. A group-version the server
// does not serve answers 404, which is "not served", not an error; any other failure is returned.
func spokeServes(disc discovery.DiscoveryInterface, gvr schema.GroupVersionResource) (bool, error) {
	list, err := disc.ServerResourcesForGroupVersion(gvr.GroupVersion().String())
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	for _, r := range list.APIResources {
		if r.Name == gvr.Resource {
			return true, nil
		}
	}
	return false, nil
}

// placementWriter writes status.placement. One per Reconciler; safe for concurrent reconciles.
type placementWriter struct {
	now       func() time.Time
	heartbeat time.Duration
	log       logging.Logger

	mu sync.Mutex
	// pruned records, per generated resource, when a patch last came back without status.placement: the
	// served CRD predates the field and the apiserver pruned it (design 3.6). The writer then waits one
	// heartbeat before trying that resource again instead of patching every resync; the CD's own
	// reconcile brings the schema (StatusEqual drift) and the next attempt lands.
	pruned map[schema.GroupVersionResource]time.Time
}

func newPlacementWriter(log logging.Logger) *placementWriter {
	return &placementWriter{now: time.Now, heartbeat: placementHeartbeat, log: log, pruned: map[schema.GroupVersionResource]time.Time{}}
}

// classify maps a failed spoke operation to a placement state and message. err must be the failure of
// the spoke operation itself. A 404 is ambiguous (the object, or the whole Kind, is missing), so it asks
// the spoke's discovery whether the resource is served; it never reads the error's text.
func classify(ctx context.Context, err error, target string, gvr schema.GroupVersionResource, served servedChecker) (PlacementState, string) {
	if apierrors.IsNotFound(err) && served != nil {
		ok, derr := served(ctx, target, gvr)
		switch {
		case derr != nil:
			if isUnreachable(derr) {
				return PlacementTargetUnreachable, derr.Error()
			}
			return PlacementMirrorFailing, err.Error()
		case !ok:
			return PlacementTargetNotSeeded, fmt.Sprintf("the spoke does not serve %s", gvr.String())
		}
		return PlacementMirrorFailing, err.Error()
	}
	if isUnreachable(err) {
		return PlacementTargetUnreachable, err.Error()
	}
	return PlacementMirrorFailing, err.Error()
}

// classifyResolve maps a failure to build a target's spoke client. A missing KubernetesTarget or
// kubeconfig Secret is TargetNotFound; everything else (bad kubeconfig, no connection) is TargetUnreachable.
func classifyResolve(err error) (PlacementState, string) {
	if apierrors.IsNotFound(err) {
		return PlacementTargetNotFound, err.Error()
	}
	return PlacementTargetUnreachable, err.Error()
}

// isUnreachable reports a spoke that did not answer: a timeout, a network failure or a 5xx. An API
// error below 500 means the spoke answered and refused, which is MirrorFailing.
func isUnreachable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return true
	}
	var se apierrors.APIStatus
	if errors.As(err, &se) {
		return se.Status().Code >= 500
	}
	return false
}

// record writes status.placement on one hub instance when it changed, or, for Placed, when
// lastMirroredAt is older than the heartbeat. inst is the instance as listed at the start of the pass,
// which is where the current placement is read from. A failure is logged and not returned: the
// placement is information about the mirror and must never fail it, and the next pass retries since the
// listed object will still differ.
func (w *placementWriter) record(ctx context.Context, hubRes dynamic.ResourceInterface, gvr schema.GroupVersionResource, inst *unstructured.Unstructured, target string, state PlacementState, message string) {
	if w == nil {
		return
	}
	if len(message) > placementMessageMax {
		message = message[:placementMessageMax]
	}
	cur, hasCur, _ := unstructured.NestedMap(inst.Object, "status", placementKey)
	now := w.now()

	str := func(k string) string { s, _, _ := unstructured.NestedString(cur, k); return s }
	changed := !hasCur ||
		str("mode") != placementModeRemote ||
		str("target") != target ||
		str("state") != string(state) ||
		str("message") != message ||
		observedGeneration(cur) != inst.GetGeneration()

	heartbeatDue := false
	if state == PlacementPlaced {
		last, err := time.Parse(time.RFC3339, str("lastMirroredAt"))
		heartbeatDue = err != nil || now.Sub(last) >= w.heartbeat
	}
	if !changed && !heartbeatDue {
		return
	}

	w.mu.Lock()
	since, wasPruned := w.pruned[gvr]
	w.mu.Unlock()
	if wasPruned && !hasCur && now.Sub(since) < w.heartbeat {
		return
	}

	p := map[string]interface{}{
		"mode":               placementModeRemote,
		"target":             target,
		"state":              string(state),
		"observedGeneration": inst.GetGeneration(),
	}
	if message == "" {
		p["message"] = nil // a merge patch deletes the key: absent for Placed
	} else {
		p["message"] = message
	}
	if state == PlacementPlaced {
		p["lastMirroredAt"] = now.UTC().Format(time.RFC3339)
	}
	body, err := json.Marshal(map[string]interface{}{"status": map[string]interface{}{placementKey: p}})
	if err != nil {
		w.log.Info("compositionmirror: encoding placement failed", "name", inst.GetName(), "error", err)
		return
	}
	out, err := hubRes.Patch(ctx, inst.GetName(), types.MergePatchType, body, metav1.PatchOptions{}, "status")
	if err != nil {
		if !apierrors.IsNotFound(err) { // the composition was deleted mid-pass
			w.log.Info("compositionmirror: writing status.placement failed", "name", inst.GetName(), "error", err)
		}
		return
	}

	// The apiserver prunes a field the served CRD does not declare, silently. Read the response back.
	_, landed, _ := unstructured.NestedMap(out.Object, "status", placementKey)
	w.mu.Lock()
	defer w.mu.Unlock()
	if landed {
		delete(w.pruned, gvr)
		return
	}
	if _, already := w.pruned[gvr]; !already {
		w.log.Info("compositionmirror: status.placement was pruned: the served CRD predates it; it lands after the definition's next reconcile",
			"gvr", gvr.String(), "name", inst.GetName())
	}
	w.pruned[gvr] = now
}

func observedGeneration(placement map[string]interface{}) int64 {
	switch v := placement["observedGeneration"].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	case int:
		return int64(v)
	}
	return -1
}
