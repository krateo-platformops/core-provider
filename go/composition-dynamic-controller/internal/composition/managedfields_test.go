package composition

import (
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Entries of the group come to the version; those that become the same one hold the fields of both. An entry
// of another group stays, and nothing is reported when nothing has to move.
func TestEntriesAt(t *testing.T) {
	early, late := metav1.NewTime(time.Unix(100, 0)), metav1.NewTime(time.Unix(200, 0))
	entry := func(manager, version string, op metav1.ManagedFieldsOperationType, at *metav1.Time, fields string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, APIVersion: version, Operation: op, Time: at, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(fields)}}
	}
	const apply, update = metav1.ManagedFieldsOperationApply, metav1.ManagedFieldsOperationUpdate
	to := schema.GroupVersion{Group: "composition.krateo.io", Version: "v2-0-0"}
	got, err := entriesAt([]metav1.ManagedFieldsEntry{
		entry("ui", "composition.krateo.io/v1-0-0", apply, &late, `{"f:spec":{"f:a":{}}}`),
		entry("ui", "composition.krateo.io/v2-0-0", apply, &early, `{"f:spec":{"f:b":{}}}`),
		entry("ui", "composition.krateo.io/v1-0-0", update, &early, `{"f:spec":{"f:c":{}}}`),
		entry("other", "example.io/v1", update, &early, `{"f:spec":{"f:d":{}}}`),
	}, to)
	if err != nil {
		t.Fatal(err)
	}
	want := []metav1.ManagedFieldsEntry{
		entry("ui", "composition.krateo.io/v2-0-0", apply, &late, `{"f:spec":{"f:a":{},"f:b":{}}}`),
		entry("ui", "composition.krateo.io/v2-0-0", update, &early, `{"f:spec":{"f:c":{}}}`),
		entry("other", "example.io/v1", update, &early, `{"f:spec":{"f:d":{}}}`),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if got, err := entriesAt(want, to); got != nil || err != nil {
		t.Errorf("nothing left to do: %+v, %v", got, err)
	}
}
