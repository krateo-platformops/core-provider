package compositionmirror

import (
	"context"
	"strconv"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #831: the hub copy of a remote composition never carries the SPOKE's observedGeneration. Hub and spoke
// count generations independently, so the spoke's number on the hub object is a number about another object.
// It carries the hub generation of the spec the spoke's conditions describe, or what it had.

func hubObs831(t *testing.T, u *unstructured.Unstructured) (int64, bool) {
	t.Helper()
	v, found, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	return v, found
}

func TestMirrorStatusUp_ObservedGenerationIsTheHubsOwn_831(t *testing.T) {
	t.Attr("okf-feature", "composition-mirror")
	i := func(v int64) *int64 { return &v }
	for _, c := range []struct {
		name string
		// the hub copy before
		hubObserved *int64
		// the spoke mirror
		spokeGen, spokeObserved int64
		annotation              string // hub generation the mirror's spec was written from
		wantObserved            *int64 // nil: none
	}{
		{"the spoke's conditions describe the mirror's current spec: the hub generation it was written from (not the spoke's number)",
			i(2), 7, 7, "5", i(5)},
		{"the spoke's conditions describe an earlier spec: the hub keeps what it had",
			i(2), 7, 6, "5", i(2)},
		{"nothing before and the spoke has not judged the spec: none, never the spoke's number",
			nil, 7, 6, "5", nil},
		{"never lowers: the annotation names a generation below what the hub has",
			i(9), 7, 7, "5", i(9)},
		{"a spoke status without observedGeneration: the hub keeps what it had",
			i(2), 7, 0, "5", i(2)},
		{"no annotation (a mirror written before this): the hub keeps what it had",
			i(2), 7, 7, "", i(2)},
	} {
		t.Run(c.name, func(t *testing.T) {
			hubStatus := map[string]interface{}{"old": true}
			if c.hubObserved != nil {
				hubStatus["observedGeneration"] = *c.hubObserved
			}
			hub := newFakeDyn(hubWithGeneration("portal-a", 5, hubStatus))
			spokeStatus := map[string]interface{}{"ready": true}
			if c.spokeObserved != 0 {
				spokeStatus["observedGeneration"] = c.spokeObserved
			}
			sp := withStatus(portal("portal-a", nil, true), spokeStatus)
			sp.SetGeneration(c.spokeGen)
			if c.annotation != "" {
				sp.SetAnnotations(map[string]string{hubGenerationAnnotation: c.annotation})
			}
			spoke := newFakeDyn(sp)
			if err := mirrorStatusUp(context.Background(), hub.Resource(testGVR).Namespace(testNamespace), spoke.Resource(testGVR).Namespace(testNamespace), "portal-a"); err != nil {
				t.Fatal(err)
			}
			o, _ := hub.Resource(testGVR).Namespace(testNamespace).Get(context.Background(), "portal-a", metav1.GetOptions{})
			got, found := hubObs831(t, o)
			switch {
			case c.wantObserved == nil && found:
				t.Errorf("hub observedGeneration = %d, want none", got)
			case c.wantObserved != nil && (!found || got != *c.wantObserved):
				t.Errorf("hub observedGeneration = %d (found %v), want %d", got, found, *c.wantObserved)
			}
			if ready, _ := o.Object["status"].(map[string]interface{})["ready"].(bool); !ready {
				t.Errorf("the rest of the spoke status was not copied: %v", o.Object["status"])
			}
		})
	}
}

// mirrorDown writes the hub generation in the same request as the spec, on create and on update, and an
// annotation that differs alone is a write (a mirror written before this carries none).
func TestMirrorDown_RecordsTheHubGeneration_831(t *testing.T) {
	hubInst := hubWithGeneration("portal-a", 5, nil)
	spoke := newFakeDyn()
	res := spoke.Resource(testGVR).Namespace(testNamespace)
	w, err := mirrorDown(context.Background(), res, testGVR, nil, hubInst, testAPIVersion, testKind, testNamespace)
	if err != nil || w != mirrorCreated {
		t.Fatalf("create: %v %v", w, err)
	}
	got, _ := res.Get(context.Background(), "portal-a", metav1.GetOptions{})
	if a := got.GetAnnotations()[hubGenerationAnnotation]; a != "5" {
		t.Errorf("created mirror annotation = %q, want 5", a)
	}
	if w, err = mirrorDown(context.Background(), res, testGVR, nil, hubInst, testAPIVersion, testKind, testNamespace); err != nil || w != mirrorUnchanged {
		t.Errorf("same hub generation and spec: %v %v, want unchanged", w, err)
	}
	hubInst.SetGeneration(6)
	if w, err = mirrorDown(context.Background(), res, testGVR, nil, hubInst, testAPIVersion, testKind, testNamespace); err != nil || w != mirrorUpdated {
		t.Errorf("a hub generation that moved: %v %v, want updated", w, err)
	}
	got, _ = res.Get(context.Background(), "portal-a", metav1.GetOptions{})
	if a := got.GetAnnotations()[hubGenerationAnnotation]; a != strconv.Itoa(6) {
		t.Errorf("updated mirror annotation = %q, want 6", a)
	}
}

// withHubGen marks a spoke mirror as written from the given hub generation (a mirror written by this version).
func withHubGen(u *unstructured.Unstructured, gen string) *unstructured.Unstructured {
	u.SetAnnotations(map[string]string{hubGenerationAnnotation: gen})
	return u
}
