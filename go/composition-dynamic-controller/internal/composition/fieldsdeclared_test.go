package composition

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The server's sentence quotes the names in a list; a path shown to others does not.
func TestUndeclaredPathsShowNoValues(t *testing.T) {
	got := undeclaredPaths(`failed to create typed patch object (ns/x; apps/v1, Kind=Deployment): errors:
  .spec.template.spec.containers[name="hunter2 is my name"].imagee: field not declared in schema
  .spec.bogus: field not declared in schema
  .spec.bogus: field not declared in schema
  .spec.pässword!: field not declared in schema`)
	want := []string{"(a field whose name is not shown)", ".spec.bogus", ".spec.template.spec.containers[].imagee"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q, want %q", got, want)
	}
	if p := undeclaredPaths(`admission webhook "x" denied the request: .spec.a is wrong`); p != nil {
		t.Errorf("read from another error: %q", p)
	}
}

func TestFieldsCondition(t *testing.T) {
	undeclared := fieldFinding{object: "Service/a", paths: []string{".spec.x"}}
	unchecked := fieldFinding{object: "Service/b", why: "its kind is not served"}
	for name, tc := range map[string]struct {
		found  []fieldFinding
		status metav1.ConditionStatus
		reason string
		has    []string
	}{
		"nothing found":                {nil, metav1.ConditionTrue, "AllDeclared", nil},
		"not checked is never a yes":   {[]fieldFinding{unchecked}, metav1.ConditionUnknown, "NotChecked", []string{"Service/b", "its kind is not served", "1 of the chart's 7"}},
		"found, and one not checked":   {[]fieldFinding{unchecked, undeclared}, metav1.ConditionFalse, "UndeclaredFields", []string{"Service/a .spec.x", "1 more could not be checked"}},
		"many are named up to a limit": {many(12), metav1.ConditionFalse, "UndeclaredFields", []string{"and 2 more", "and 1 more"}},
	} {
		c := fieldsCondition(tc.found, 7)
		if c.Type != "FieldsDeclared" || c.Status != tc.status || c.Reason != tc.reason {
			t.Errorf("%s: %+v", name, c)
		}
		for _, w := range tc.has {
			if !strings.Contains(c.Message, w) {
				t.Errorf("%s: %q does not say %q", name, c.Message, w)
			}
		}
	}
}

func many(n int) (out []fieldFinding) {
	for range n {
		out = append(out, fieldFinding{object: "Service/a", paths: []string{".a", ".b", ".c", ".d", ".e", ".f"}})
	}
	return out
}

func TestFieldChecksAreAskedAgain(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	f := &fieldChecks{now: func() time.Time { return now }}
	yes, no, unknown := fieldsCondition(nil, 1), fieldsCondition(many(1), 1), fieldsCondition([]fieldFinding{{object: "x", why: "y"}}, 1)
	f.remember("yes", "k", yes)
	f.remember("no", "k", no)
	f.remember("unknown", "k", unknown)
	has := func(uid, key string) bool {
		_, ok := f.known(types.UID(uid), key)
		return ok
	}
	if !has("yes", "k") || !has("no", "k") || !has("unknown", "k") || has("yes", "another content") || has("another", "k") {
		t.Error("an answer is for one composition and one content")
	}
	if n := f.counts(); n["AllDeclared"] != 1 || n["UndeclaredFields"] != 1 || n["NotChecked"] != 1 {
		t.Errorf("counts %v", n)
	}
	now = now.Add(fieldsRecheckUnknown)
	if !has("yes", "k") || !has("no", "k") || has("unknown", "k") {
		t.Error("after 10 minutes only what could not be checked is asked again")
	}
	now = now.Add(fieldsRecheckFound)
	if !has("yes", "k") || has("no", "k") {
		t.Error("after an hour what was found is asked again")
	}
	f.forget("yes")
	now = now.Add(fieldsForgetAfter)
	f.remember("new", "k", yes)
	if n := f.counts(); n["AllDeclared"] != 1 || n["UndeclaredFields"] != 0 || n["NotChecked"] != 0 {
		t.Errorf("compositions that are gone are still counted: %v", n)
	}
}
