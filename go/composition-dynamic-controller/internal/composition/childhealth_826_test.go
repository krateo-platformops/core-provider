package composition

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #826: a workload's replica counts describe the generation its controller last observed. The rollup
// defers to kstatus so a workload that has not yet seen its new spec, or is mid-rollout, is converging.

func settledDeployment(gen, observed int64) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "web", "namespace": "ns", "generation": gen},
		"spec":     map[string]any{"replicas": int64(2)},
		"status": map[string]any{
			"observedGeneration": observed, "replicas": int64(2), "updatedReplicas": int64(2),
			"availableReplicas": int64(2), "readyReplicas": int64(2),
			"conditions": []any{map[string]any{"type": "Available", "status": "True"}},
		},
	}}
}

func TestWorkloadEval_826_StaleGenerationIsConverging(t *testing.T) {
	if got := classifyChild("apps", settledDeployment(2, 2)); got != childHealthy {
		t.Fatalf("control: a settled Deployment at generation 2 observed 2: got %d want healthy", got)
	}
	// The counts are all ready, but they were published for generation 1.
	if got := classifyChild("apps", settledDeployment(2, 1)); got != childConverging {
		t.Errorf("Deployment generation 2, observed 1, all counts ready: got %d want converging", got)
	}
}

func TestWorkloadEval_826_MidRolloutIsConverging(t *testing.T) {
	d := settledDeployment(2, 2)
	// Observed, ready by count, but only one of two replicas runs the new template.
	_ = unstructured.SetNestedField(d.Object, int64(1), "status", "updatedReplicas")
	if got := classifyChild("apps", d); got != childConverging {
		t.Errorf("Deployment with updatedReplicas 1 < replicas 2: got %d want converging", got)
	}
}

func TestWorkloadEval_826_StatefulSetRevisionMismatchIsConverging(t *testing.T) {
	sts := func(current, update string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1", "kind": "StatefulSet",
			"metadata": map[string]any{"name": "db", "namespace": "ns", "generation": int64(2)},
			"spec":     map[string]any{"replicas": int64(2)},
			"status": map[string]any{
				"observedGeneration": int64(2), "replicas": int64(2), "readyReplicas": int64(2),
				"currentReplicas": int64(2), "updatedReplicas": int64(2),
				"currentRevision": current, "updateRevision": update,
			},
		}}
	}
	if got := classifyChild("apps", sts("db-b", "db-b")); got != childHealthy {
		t.Fatalf("control: matching revisions: got %d want healthy", got)
	}
	if got := classifyChild("apps", sts("db-a", "db-b")); got != childConverging {
		t.Errorf("StatefulSet updateRevision != currentRevision: got %d want converging", got)
	}
}

func TestWorkloadEval_826_DaemonSetUpdatedBelowDesiredIsConverging(t *testing.T) {
	ds := func(updated int64) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1", "kind": "DaemonSet",
			"metadata": map[string]any{"name": "agent", "namespace": "ns", "generation": int64(2)},
			"status": map[string]any{
				"observedGeneration": int64(2), "desiredNumberScheduled": int64(3), "currentNumberScheduled": int64(3),
				"updatedNumberScheduled": updated, "numberAvailable": int64(3), "numberReady": int64(3),
			},
		}}
	}
	if got := classifyChild("apps", ds(3)); got != childHealthy {
		t.Fatalf("control: all updated: got %d want healthy", got)
	}
	if got := classifyChild("apps", ds(1)); got != childConverging {
		t.Errorf("DaemonSet updatedNumberScheduled 1 < desired 3: got %d want converging", got)
	}
}

// A workload just created: its controller has published nothing, which is the normal Creating, and it
// is healthy once its status catches up.
func TestWorkloadEval_826_FirstCreateIsCreatingThenAvailable(t *testing.T) {
	for _, status := range []map[string]any{nil, {"observedGeneration": int64(0)}} {
		d := settledDeployment(1, 1)
		d.Object["status"] = map[string]any{}
		if status != nil {
			d.Object["status"] = status
		}
		if got := classifyChild("apps", d); got != childConverging {
			t.Errorf("fresh Deployment, status %v: got %d want converging", status, got)
		}
	}
	if got := classifyChild("apps", settledDeployment(1, 1)); got != childHealthy {
		t.Errorf("Deployment whose status caught up: got %d want healthy", got)
	}
}

// ReplicaSet defers to kstatus too: one not fully labelled/available is converging.
func TestWorkloadEval_826_ReplicaSet(t *testing.T) {
	rs := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "ReplicaSet",
		"metadata": map[string]any{"name": "web-x", "namespace": "ns", "generation": int64(1)},
		"spec":     map[string]any{"replicas": int64(1)},
		"status": map[string]any{"observedGeneration": int64(1), "replicas": int64(1), "fullyLabeledReplicas": int64(1),
			"availableReplicas": int64(1), "readyReplicas": int64(1)},
	}}
	if got := classifyChild("apps", rs); got != childHealthy {
		t.Fatalf("control: settled ReplicaSet: got %d want healthy", got)
	}
	_ = unstructured.SetNestedField(rs.Object, int64(0), "status", "readyReplicas")
	if got := classifyChild("apps", rs); got != childConverging {
		t.Errorf("ReplicaSet 0 ready: got %d want converging", got)
	}
}

// Krateo CR children: a Ready=True written for an older generation of the child says nothing about its
// current spec. Does the rollup read it so?
func TestKrateoChild_826_ObservedGenerationBehindIsConverging(t *testing.T) {
	cr := func(gen, observed int64) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "widgets.krateo.io/v1", "kind": "Widget",
			"metadata": map[string]any{"name": "w", "namespace": "ns", "generation": gen},
			"status": map[string]any{
				"observedGeneration": observed,
				"conditions":         []any{map[string]any{"type": "Ready", "status": "True", "reason": "Available"}},
			},
		}}
	}
	if got := classifyChild("widgets.krateo.io", cr(2, 2)); got != childHealthy {
		t.Fatalf("control: current Ready=True: got %d want healthy", got)
	}
	if got := classifyChild("widgets.krateo.io", cr(2, 1)); got != childConverging {
		t.Errorf("Krateo CR Ready=True with observedGeneration 1 < generation 2: got %d want converging", got)
	}
}

// A pause is the owner's deliberate resting state (Diego, 2026-12-05): a paused Deployment whose counts
// are ready is healthy, as before kstatus (which reads it as in progress forever); one that is not
// serving, or has not observed its spec, is converging; an unpaused one falls through to kstatus.
func TestWorkloadEval_826_PausedDeployment(t *testing.T) {
	paused := func(mut func(*unstructured.Unstructured)) *unstructured.Unstructured {
		d := settledDeployment(2, 2)
		_ = unstructured.SetNestedField(d.Object, true, "spec", "paused")
		_ = unstructured.SetNestedField(d.Object, int64(600), "spec", "progressDeadlineSeconds")
		_ = unstructured.SetNestedSlice(d.Object, []any{
			map[string]any{"type": "Available", "status": "True"},
			map[string]any{"type": "Progressing", "status": "Unknown", "reason": "DeploymentPaused"},
		}, "status", "conditions")
		if mut != nil {
			mut(d)
		}
		return d
	}
	if got := classifyChild("apps", paused(nil)); got != childHealthy {
		t.Errorf("paused and serving: got %d want healthy", got)
	}
	short := paused(func(d *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(d.Object, int64(1), "status", "readyReplicas")
		_ = unstructured.SetNestedField(d.Object, int64(1), "status", "unavailableReplicas")
	})
	if got := classifyChild("apps", short); got != childConverging {
		t.Errorf("paused with counts short: got %d want converging", got)
	}
	stale := paused(func(d *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(d.Object, int64(1), "status", "observedGeneration")
	})
	if got := classifyChild("apps", stale); got != childConverging {
		t.Errorf("paused, observedGeneration behind: got %d want converging", got)
	}
	// Unpaused, same shape (Progressing Unknown, deadline defaulted): kstatus decides, not the guard.
	unpaused := paused(func(d *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(d.Object, false, "spec", "paused")
	})
	if got := classifyChild("apps", unpaused); got != childConverging {
		t.Errorf("unpaused with Progressing=Unknown: got %d want converging (kstatus)", got)
	}
}
