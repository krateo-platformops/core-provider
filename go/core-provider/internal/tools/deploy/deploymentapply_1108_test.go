package deploy

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Who set a key decides whether an apply that doesn't set it keeps it (#1108).
func TestKeepOthersMetadata(t *testing.T) {
	t.Attr("okf-feature", "controller-pools")
	set := func(manager string, annotations ...string) any {
		keys := map[string]any{".": map[string]any{}}
		for _, a := range annotations {
			keys["f:"+a] = map[string]any{}
		}
		return map[string]any{"manager": manager, "operation": "Update",
			"fieldsV1": map[string]any{"f:metadata": map[string]any{"f:annotations": keys}}}
	}
	all := map[string]string{"dropped": "ours", "both": "live", "theirs": "x", "unrecorded": "x",
		revisionAnnotation: "3", DigestHoldAnnotation: "cdc:1"}
	managed := []any{set(ownFieldManager(), "dropped", "both"), set("restore", "theirs", DigestHoldAnnotation)}

	for name, c := range map[string]struct {
		managed []any
		want    map[string]string
	}{
		"recorded":         {managed, map[string]string{"both": "wanted", "theirs": "x", revisionAnnotation: "3"}},
		"nothing recorded": {nil, map[string]string{"both": "wanted", revisionAnnotation: "3"}},
	} {
		t.Run(name, func(t *testing.T) {
			current := depObject("cdc:1", 1, all)
			if c.managed != nil {
				if err := unstructured.SetNestedSlice(current.Object, c.managed, "metadata", "managedFields"); err != nil {
					t.Fatal(err)
				}
			}
			desired := depObject("cdc:1", 1, map[string]string{"both": "wanted"})
			if err := keepOthersMetadata(current, desired); err != nil {
				t.Fatal(err)
			}
			if got := desired.GetAnnotations(); !reflect.DeepEqual(got, c.want) {
				t.Errorf("annotations = %v, want %v", got, c.want)
			}
		})
	}
}
