package composition

import (
	"time"

	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// statusFirstReadyTime is status.firstReadyTime: when this composition was first Ready (RFC3339).
// Written once, in the status write that stores Ready=True for the first time, and never cleared or
// overwritten. It is the cdc's durable record of "was Ready before", which a projected Degraded
// needs (docs/how-to/projected-health.md). A stored Ready cannot be that record: a pass that dies
// between writing Ready=False/HelmOperationInProgress and its final write leaves a Ready that says
// nothing about the past.
//
// It is a reserved baseline status key (core-provider's statusfields.go), so a statusDataTemplate
// cannot project over it.
const statusFirstReadyTime = "firstReadyTime"

// hasFirstReadyTime reports whether the composition was Ready before.
func hasFirstReadyTime(mg *unstructured.Unstructured) bool {
	v, found, _ := unstructured.NestedString(mg.Object, "status", statusFirstReadyTime)
	return found && v != ""
}

// stampFirstReadyTime sets status.firstReadyTime from the Ready condition's lastTransitionTime when
// the Ready held on mg is True and the field is unset, and does nothing otherwise. It never
// overwrites. A composition that was Ready before the field existed gets it on its first pass, from
// the condition it already stores; a first Ready=True just stamped carries the transition time of
// that write, so one rule covers both.
func stampFirstReadyTime(mg *unstructured.Unstructured) {
	if hasFirstReadyTime(mg) {
		return
	}
	ready := conditionsOn(mg, condition.TypeReady)
	if len(ready) != 1 || ready[0].Status != metav1.ConditionTrue {
		return
	}
	at := ready[0].LastTransitionTime.Time
	if at.IsZero() {
		at = time.Now()
	}
	_ = unstructured.SetNestedField(mg.Object, at.UTC().Format(time.RFC3339), "status", statusFirstReadyTime)
}
