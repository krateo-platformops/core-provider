package composition

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #831: stampJudged stamps the generation the pass READ, and never lowers a stored one.

func obj831(gen int64, stored *int64) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "x"}}}
	u.SetGeneration(gen)
	if stored != nil {
		_ = unstructured.SetNestedField(u.Object, *stored, "status", "observedGeneration")
	}
	return u
}

func og831(u *unstructured.Unstructured) (int64, bool) {
	v, found, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	return v, found
}

func TestStampJudged_831(t *testing.T) {
	t.Attr("okf-feature", "composition-observed-generation")
	i := func(v int64) *int64 { return &v }
	for _, tc := range []struct {
		name    string
		passGen int64 // the generation the pass read; 0: no pass context
		mgGen   int64 // the generation mg carries at the write
		stored  *int64
		want    int64
	}{
		{"first stamp", 1, 1, nil, 1},
		{"advances", 2, 2, i(1), 2},
		{"never lowers a stored value", 1, 1, i(2), 2},
		{"stamps the generation the pass read, not the newer one mg was re-read at", 2, 3, i(1), 2},
		{"no pass context: mg's own generation", 0, 4, i(1), 4},
		{"same generation again", 2, 2, i(2), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mg := obj831(tc.mgGen, tc.stored)
			ctx := context.Background()
			if tc.passGen != 0 {
				ctx = withPassGeneration(ctx, obj831(tc.passGen, nil))
			}
			if err := stampJudged(ctx, mg); err != nil {
				t.Fatal(err)
			}
			if got, found := og831(mg); !found || got != tc.want {
				t.Errorf("observedGeneration = %d (found %v), want %d", got, found, tc.want)
			}
		})
	}
}
