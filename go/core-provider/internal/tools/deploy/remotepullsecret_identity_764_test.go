package deploy

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A definition whose "<ns>.<name>" is longer than a label value (63) still appears, by name, in the
// copies' definitions: its identity is read from the annotation, not from the (hashed) label value.
func TestListProjectedCopies_LongDefinitionNameIsNeverDropped_764(t *testing.T) {
	ctx := context.Background()
	longName := strings.Repeat("n", 70)
	hub := credFake(hubPullSecret("team", "pull", nil))
	spoke := credFake()
	for _, cd := range []string{"short", longName} {
		if err := project(t, hub, spoke, "team", cd, "team", "pull"); err != nil {
			t.Fatal(err)
		}
	}
	k, v := projectedForLabel("team", longName)
	if strings.Contains(v, longName) {
		t.Fatalf("fixture: the label value %q was not hashed, so this test would prove nothing", v)
	}
	copies, err := ListProjectedCopies(ctx, spoke)
	if err != nil {
		t.Fatal(err)
	}
	if len(copies) != 1 || len(copies[0].Definitions) != 2 {
		t.Fatalf("copies = %+v, want one copy used by both definitions", copies)
	}
	found := false
	for _, d := range copies[0].Definitions {
		found = found || (d.Namespace == "team" && d.Name == longName)
	}
	if !found {
		t.Fatalf("the long-named definition is missing from %+v (label key %s)", copies[0].Definitions, k)
	}
}

// A copy written label-only (before the identity annotation existed) is migrated on the next projection
// pass, and releasing the definition removes the annotation along with the label.
func TestProjectPullSecret_MigratesALabelOnlyCopyAndReleasesTheAnnotation_764(t *testing.T) {
	ctx := context.Background()
	hub := credFake(hubPullSecret("team", "pull", nil))
	spoke := credFake()
	if err := project(t, hub, spoke, "team", "a", "team", "pull"); err != nil {
		t.Fatal(err)
	}
	k, _ := projectedForLabel("team", "a")
	live, _ := spoke.Resource(secretGVR).Namespace("team").Get(ctx, "pull", metav1.GetOptions{})
	ann := live.GetAnnotations()
	delete(ann, k) // the shape an earlier version wrote: the label, no annotation
	live.SetAnnotations(ann)
	if _, err := spoke.Resource(secretGVR).Namespace("team").Update(ctx, live, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := project(t, hub, spoke, "team", "a", "team", "pull"); err != nil {
		t.Fatal(err)
	}
	live, _ = spoke.Resource(secretGVR).Namespace("team").Get(ctx, "pull", metav1.GetOptions{})
	if live.GetAnnotations()[k] != "team/a" {
		t.Fatalf("annotation after the next pass = %q, want team/a", live.GetAnnotations()[k])
	}

	// b keeps the copy; a leaves: its annotation and label both go.
	if err := project(t, hub, spoke, "team", "b", "team", "pull"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteProjectedPullSecret(ctx, spoke, "team", "a", pullChartFor("team", "pull")); err != nil {
		t.Fatal(err)
	}
	live, _ = spoke.Resource(secretGVR).Namespace("team").Get(ctx, "pull", metav1.GetOptions{})
	if _, ok := live.GetAnnotations()[k]; ok {
		t.Fatal("a released definition's annotation stayed on the copy")
	}
	if _, ok := live.GetLabels()[k]; ok {
		t.Fatal("a released definition's label stayed on the copy")
	}
}
