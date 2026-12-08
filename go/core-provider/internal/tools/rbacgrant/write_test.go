package rbacgrant

import (
	"os"
	"reflect"
	"regexp"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

func rule(group, res string, verbs ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{res}, Verbs: verbs}
}

// Union never removes: every existing rule is still there, in its place, after any want.
func TestUnionRulesNeverRemovesAndDoesNotDuplicate(t *testing.T) {
	existing := []rbacv1.PolicyRule{rule("", "secrets", "get"), rule("", "nodes", "get", "list", "watch")}
	got, changed := UnionRules(existing, []rbacv1.PolicyRule{rule("", "nodes", "get", "list", "watch"), rule("", "pods", "get")})
	want := []rbacv1.PolicyRule{rule("", "secrets", "get"), rule("", "nodes", "get", "list", "watch"), rule("", "pods", "get")}
	if !changed || !reflect.DeepEqual(got, want) {
		t.Errorf("UnionRules = %v (changed %v), want %v", got, changed, want)
	}
	// An empty want, or one the existing already holds, is not a change: no write follows.
	if _, changed := UnionRules(existing, nil); changed {
		t.Error("an empty want reported a change")
	}
	if _, changed := UnionRules(existing, existing[:1]); changed {
		t.Error("a held rule reported a change")
	}
	// The input slice is not edited in place.
	if len(existing) != 2 {
		t.Errorf("the existing slice was edited: %v", existing)
	}
	// A narrower verb set is a DIFFERENT rule: both stay (a wildcard does not subsume, as in Compare).
	got, _ = UnionRules([]rbacv1.PolicyRule{rule("", "pods", "*")}, []rbacv1.PolicyRule{rule("", "pods", "get")})
	if len(got) != 2 {
		t.Errorf("a wildcard rule absorbed a narrower one or lost itself: %v", got)
	}
}

func TestUnionSubjectsAndLabelsKeepEverything(t *testing.T) {
	a := rbacv1.Subject{Kind: "ServiceAccount", Name: "a", Namespace: "ns"}
	b := rbacv1.Subject{Kind: "ServiceAccount", Name: "b", Namespace: "ns"}
	got, changed := UnionSubjects([]rbacv1.Subject{a}, []rbacv1.Subject{a, b})
	if !changed || !reflect.DeepEqual(got, []rbacv1.Subject{a, b}) {
		t.Errorf("UnionSubjects = %v %v", got, changed)
	}
	if _, changed := UnionSubjects(got, []rbacv1.Subject{b}); changed {
		t.Error("a held subject reported a change")
	}
	// Same name in another namespace is another subject.
	if got, _ := UnionSubjects([]rbacv1.Subject{a}, []rbacv1.Subject{{Kind: "ServiceAccount", Name: "a", Namespace: "other"}}); len(got) != 2 {
		t.Errorf("a ServiceAccount of another namespace was merged: %v", got)
	}
	l, changed := UnionLabels(map[string]string{"keep": "1", "x": "old"}, map[string]string{"x": "new", "add": "2"})
	if !changed || l["keep"] != "1" || l["x"] != "new" || l["add"] != "2" {
		t.Errorf("UnionLabels = %v %v", l, changed)
	}
	if _, changed := UnionLabels(l, map[string]string{"add": "2"}); changed {
		t.Error("a held label reported a change")
	}
}

func TestOwnedNameAndOtherOwners(t *testing.T) {
	for name, want := range map[string]bool{"rel-krateo-rbac": true, "a-krateo-rbac": true, "-krateo-rbac": false, "krateo-rbac": false, "rel": false, "rel-krateo-rbac-x": false, "": false} {
		if got := OwnedName(name); got != want {
			t.Errorf("OwnedName(%q) = %v, want %v", name, got, want)
		}
	}
	labels := map[string]string{OwnerLabelKey("u1"): "true", OwnerLabelKey("u2"): "true", "unrelated": "x"}
	if n := OtherOwners(labels, "u1"); n != 1 {
		t.Errorf("OtherOwners = %d, want 1", n)
	}
	if n := OtherOwners(labels, "u3"); n != 2 {
		t.Errorf("OtherOwners of a non-owner = %d, want 2", n)
	}
}

func TestMarkerRoundTripAndValidation(t *testing.T) {
	digest := Digest(DigestInputs{CompositionUID: "u"})
	m := Marker{State: GrantStateRefused, Digest: digest, Message: "no"}
	ann, changed := ApplyMarker(map[string]string{"keep": "me"}, m)
	if !changed || ann["keep"] != "me" || ann[AnnotationGrantState] != GrantStateRefused || ann[AnnotationGrantMessage] != "no" {
		t.Errorf("ApplyMarker = %v %v", ann, changed)
	}
	if _, changed := ApplyMarker(ann, m); changed {
		t.Error("an applied marker reported a change")
	}
	// Granted afterwards removes the stale refusal text.
	g := Marker{State: GrantStateGranted, Digest: digest}
	ann, changed = ApplyMarker(ann, g)
	if _, has := ann[AnnotationGrantMessage]; !changed || has || ann[AnnotationGrantState] != GrantStateGranted {
		t.Errorf("ApplyMarker(Granted) = %v %v: a stale message must go", ann, changed)
	}
	for _, bad := range []Marker{{State: "granted", Digest: digest}, {State: GrantStateGranted, Digest: "abc"}, {State: GrantStateGranted}} {
		if bad.Validate() == nil {
			t.Errorf("Validate accepted %+v", bad)
		}
	}
	if g.Validate() != nil || m.Validate() != nil {
		t.Error("Validate refused a good marker")
	}
}

// The owner label is the cdc's (#402), so either writer can revoke by it.
func TestOwnerLabelMatchesTheCDC(t *testing.T) {
	raw, err := os.ReadFile(repoRoot + "/go/composition-dynamic-controller/internal/tools/rbac/owner.go")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`const OwnerLabelPrefix = "([^"]+)"`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("OwnerLabelPrefix not found in the cdc's owner.go; this pin reads nothing")
	}
	if string(m[1]) != OwnerLabelPrefix {
		t.Errorf("OwnerLabelPrefix = %q, the cdc's is %q", OwnerLabelPrefix, m[1])
	}
}
