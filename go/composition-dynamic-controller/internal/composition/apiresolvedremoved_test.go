package composition

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/statusprojection"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/events"
)

func conditionTypes(t *testing.T, mg *unstructured.Unstructured) map[string]int {
	t.Helper()
	items, _, err := unstructured.NestedSlice(mg.Object, "status", "conditions")
	if err != nil {
		t.Fatal(err)
	}
	n := map[string]int{}
	for _, it := range items {
		typ, _ := it.(map[string]any)["type"].(string)
		n[typ]++
	}
	return n
}

// core-provider#1099: the condition of an apiRef that failed goes with the apiRef, and stays while there is one.
func TestSetStatus_ApiResolvedGoesWithTheApiRef(t *testing.T) {
	t.Attr("okf-feature", "apiref-status-source")
	for name, template := range map[string][]statusprojection.Mapping{
		"template stays":     {{ForPath: "chartVersion", Expression: `${ .helm.version }`}},
		"template goes, too": nil,
	} {
		t.Run(name, func(t *testing.T) {
			mg := fireworksMg(4)
			opts := &statusManagerOpts{chartURL: "u", chartVersion: "1", conditionType: ConditionTypeAvailable}
			with := &handler{
				apiResolver:        &fakeResolver{err: errors.New("not found")},
				eventRecorder:      *event.NewAPIRecorder(events.NewFakeRecorder(10)),
				statusDataTemplate: []statusprojection.Mapping{{ForPath: "chartVersion", Expression: `${ .helm.version }`}},
			}
			for range 2 {
				if err := with.setStatus(context.Background(), mg, opts); err != nil {
					t.Fatal(err)
				}
				if n := conditionTypes(t, mg); n[ConditionTypeApiResolved] != 1 {
					t.Fatalf("with an apiRef: conditions %v, want one %s", n, ConditionTypeApiResolved)
				}
			}
			before := conditionTypes(t, mg)
			without := &handler{eventRecorder: with.eventRecorder, statusDataTemplate: template}
			if err := without.setStatus(context.Background(), mg, opts); err != nil {
				t.Fatal(err)
			}
			delete(before, ConditionTypeApiResolved)
			if after := conditionTypes(t, mg); !reflect.DeepEqual(after, before) || after["Ready"] != 1 {
				t.Errorf("without an apiRef: conditions %v, want %v", after, before)
			}
		})
	}
}

// Only that entry goes; the others stay as they were stored, one that no reader understands included. With nothing
// to remove, the object isn't touched.
func TestRemoveApiResolvedCondition_LeavesTheRest(t *testing.T) {
	t.Attr("okf-feature", "apiref-status-source")
	ready := map[string]any{"type": "Ready", "status": "True", "reason": "Available", "extra": "kept"}
	mg := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{
		ready, map[string]any{"type": ConditionTypeApiResolved, "status": "False"}, "odd",
	}}}}
	if err := removeApiResolvedCondition(mg); err != nil {
		t.Fatal(err)
	}
	got, _, _ := unstructured.NestedSlice(mg.Object, "status", "conditions")
	if want := []any{ready, "odd"}; !reflect.DeepEqual(got, want) {
		t.Errorf("conditions = %v, want %v", got, want)
	}
	empty := &unstructured.Unstructured{Object: map[string]any{}}
	if err := removeApiResolvedCondition(empty); err != nil || len(empty.Object) != 0 {
		t.Errorf("an object without a status became %v, error %v", empty.Object, err)
	}
}
