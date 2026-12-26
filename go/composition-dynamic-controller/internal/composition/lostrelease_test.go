package composition

import (
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestPathNotServed(t *testing.T) {
	things := schema.GroupResource{Group: "example.com", Resource: "things"}
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"an object that is gone", apierrors.NewNotFound(things, "a"), false},
		{"a path answered in plain text", apierrors.NewGenericServerResponse(404, "GET", things, "a", "404 page not found", 0, true), true},
		{"a path answered with a Status", apierrors.NewGenericServerResponse(404, "GET", schema.GroupResource{}, "", "", 0, false), true},
	} {
		if !apierrors.IsNotFound(c.err) {
			t.Fatalf("%s: not a 404", c.name)
		}
		if got := pathNotServed(c.err); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// An entry that names no object must not read as one object fewer.
func TestRecordedChildren(t *testing.T) {
	with := func(managed any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"managed": managed}}}
	}
	ok := map[string]any{"apiVersion": "v1", "resource": "configmaps", "namespace": "ns", "name": "a"}
	if got, err := recordedChildren(with([]any{ok})); err != nil || len(got) != 1 || got[0].String() != "configmaps ns/a" {
		t.Errorf("one entry: %v %v", got, err)
	}
	if got, err := recordedChildren(&unstructured.Unstructured{Object: map[string]any{}}); err != nil || len(got) != 0 {
		t.Errorf("no status: %v %v", got, err)
	}
	for name, bad := range map[string]any{
		"not a list": "x", "not an object": []any{ok, "x"}, "no name": []any{map[string]any{"apiVersion": "v1", "resource": "configmaps"}},
		"no version": []any{map[string]any{"resource": "configmaps", "name": "a"}}, "no resource": []any{map[string]any{"apiVersion": "v1", "name": "a"}},
	} {
		if got, err := recordedChildren(with(bad)); err == nil {
			t.Errorf("%s: read as %v", name, got)
		}
	}
}

// The values that Helm 3 and Helm 4 read as "keep", and those with which they delete nothing either.
func TestHelmKeeps(t *testing.T) {
	for _, v := range []string{"keep", "Keep", " keep ", "KEEP", "x", ""} {
		if !helmKeeps(map[string]string{helmResourcePolicyAnnotation: v}) {
			t.Errorf("%q: Helm leaves it", v)
		}
	}
	if helmKeeps(nil) || helmKeeps(map[string]string{"a": "keep"}) {
		t.Error("without the annotation Helm deletes it")
	}
}
