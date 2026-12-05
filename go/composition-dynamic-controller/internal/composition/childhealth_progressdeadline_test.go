package composition

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #771: a Deployment the Deployment controller itself declared stalled (Progressing=False,
// reason ProgressDeadlineExceeded) must read failed, not converging forever. Measured on krateo-057:
// agentiko-mcp-server sat Ready=False/Creating for an hour on a pod in CreateContainerConfigError.

func workloadObj(kind string, ready int64, spec map[string]any, conds ...map[string]any) *unstructured.Unstructured {
	cs := make([]any, 0, len(conds)+1)
	if ready >= 1 {
		// The Deployment controller publishes Available=True beside the counts; kstatus reads it (#826).
		cs = append(cs, map[string]any{"type": "Available", "status": "True"})
	}
	for _, c := range conds {
		cs = append(cs, c)
	}
	sp := map[string]any{"replicas": int64(1)}
	for k, v := range spec {
		sp[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": kind,
		"metadata": map[string]any{"name": "web", "namespace": "ns"},
		"spec":     sp,
		"status": map[string]any{
			"replicas": int64(1), "updatedReplicas": int64(1), "availableReplicas": ready,
			"readyReplicas": ready, "unavailableReplicas": int64(1) - ready, "conditions": cs,
		},
	}}
}

func progressing(status, reason string) map[string]any {
	return map[string]any{"type": "Progressing", "status": status, "reason": reason}
}

func TestWorkloadEval_ProgressDeadlineExceededIsFailedWithDetail(t *testing.T) {
	d := workloadObj("Deployment", 0, nil, progressing("False", "ProgressDeadlineExceeded"))
	ev := classifyChildEval("apps", d, false)
	if ev.state != childFailed || ev.detail != "ProgressDeadlineExceeded" {
		t.Fatalf("got state=%d detail=%q, want childFailed/ProgressDeadlineExceeded", ev.state, ev.detail)
	}
}

// The parent's verdict, which is what the operator reads.
func TestRollup_ProgressDeadlineExceededReadsUnavailable(t *testing.T) {
	h := &handler{}
	d := workloadObj("Deployment", 0, nil, progressing("False", "ProgressDeadlineExceeded"))
	mg := &unstructured.Unstructured{Object: map[string]any{}}
	setManaged(mg, map[string]any{"apiVersion": "apps/v1", "resource": "deployments", "name": "web", "namespace": "ns"})

	v := h.rollupManagedChildren(context.Background(), fakeDynWith(d), mg)

	const want = "managed children not healthy: deployments/ns/web (ProgressDeadlineExceeded)"
	if v.ready || v.reason != "Unavailable" || v.message != want {
		t.Fatalf("got ready=%v reason=%s message=%q, want Unavailable %q", v.ready, v.reason, v.message, want)
	}
}

func TestWorkloadEval_WithinDeadlineStaysConverging(t *testing.T) {
	d := workloadObj("Deployment", 0, nil, progressing("True", "ReplicaSetUpdated"))
	if ev := classifyChildEval("apps", d, false); ev.state != childConverging {
		t.Fatalf("a rollout inside its deadline (CrashLoopBackOff, #96) must converge, got %d", ev.state)
	}
	// The reason alone is not the signal: the condition must also be False.
	for _, st := range []string{"True", "Unknown"} {
		o := workloadObj("Deployment", 0, nil, progressing(st, "ProgressDeadlineExceeded"))
		if ev := classifyChildEval("apps", o, false); ev.state != childConverging {
			t.Errorf("Progressing=%s must not read failed, got %d", st, ev.state)
		}
	}
}

func TestWorkloadEval_PausedIsNotFailed(t *testing.T) {
	bySpec := workloadObj("Deployment", 0, map[string]any{"paused": true}, progressing("False", "ProgressDeadlineExceeded"))
	if ev := classifyChildEval("apps", bySpec, false); ev.state == childFailed {
		t.Error("spec.paused must not be failed by the progress-deadline rule")
	}
	byReason := workloadObj("Deployment", 0, nil, progressing("False", "DeploymentPaused"))
	if ev := classifyChildEval("apps", byReason, false); ev.state == childFailed {
		t.Error("Progressing reason DeploymentPaused must not be failed")
	}
}

func TestWorkloadEval_ReadyWinsOverStaleCondition(t *testing.T) {
	d := workloadObj("Deployment", 1, nil, progressing("False", "ProgressDeadlineExceeded"))
	if ev := classifyChildEval("apps", d, false); ev.state != childHealthy {
		t.Fatalf("a fully ready Deployment is healthy whatever stale condition it carries, got %d", ev.state)
	}
}

// StatefulSet and ReplicaSet have no progress deadline; a PDE-shaped condition on them is not a signal.
func TestWorkloadEval_OtherKindsIgnoreProgressCondition(t *testing.T) {
	for _, k := range []string{"StatefulSet", "ReplicaSet"} {
		o := workloadObj(k, 0, nil, progressing("False", "ProgressDeadlineExceeded"))
		if ev := classifyChildEval("apps", o, false); ev.state != childConverging || ev.detail != "" {
			t.Errorf("%s: got state=%d detail=%q, want unchanged childConverging", k, ev.state, ev.detail)
		}
	}
}
