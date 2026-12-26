package composition

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
)

func TestSharedObjectsRemember(t *testing.T) {
	var s sharedObjects
	one := map[string]int{ownerExists: 1}
	if !s.remember("a", one, "x") || s.remember("a", one, "x") {
		t.Error("a text is told once")
	}
	if s.remember("a", nil, "") || s.counts()[ownerExists] != 0 {
		t.Error("an answer without shared objects counts nothing and tells nothing")
	}
	if s.remember("a", one, "x") {
		t.Error("two releases taking an object in turns would be told on every pass")
	}
	if !s.remember("a", one, "y") || !s.remember("b", one, "x") || s.counts()[ownerExists] != 2 {
		t.Error("another text, and another composition, are told")
	}
	s.forget("a")
	if s.counts()[ownerExists] != 1 || !s.remember("a", one, "y") {
		t.Error("a deleted composition is still remembered")
	}
}

func TestSharedTextNamesFive(t *testing.T) {
	if sharedText(nil) != "" {
		t.Error("nothing shared, nothing said")
	}
	got := sharedText([]string{"o1", "o2", "o3", "o4", "o5", "o6", "o7"})
	if !strings.Contains(got, "deletes 7 object(s)") || !strings.Contains(got, "o5 and 2 more") || strings.Contains(got, "o6") {
		t.Error(got)
	}
}

func TestReleaseForEvent(t *testing.T) {
	owner := types.NamespacedName{Namespace: "n", Name: "other"}
	if s := releaseForEvent(owner, "n"); s != "release other" {
		t.Error(s)
	}
	if s := releaseForEvent(owner, "m"); strings.Contains(s, "other") {
		t.Errorf("names a release of another namespace: %s", s)
	}
}

// Helm can keep its releases elsewhere than in Secrets; no Secret then says nothing.
func TestReleaseStateOtherDriver(t *testing.T) {
	t.Setenv("HELM_DRIVER", "configmap")
	if s := (&handler{}).releaseState(context.Background(), types.NamespacedName{Namespace: "n", Name: "r"}); s != ownerUnknown {
		t.Error(s)
	}
}
