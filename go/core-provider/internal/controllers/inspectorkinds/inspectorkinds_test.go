package inspectorkinds

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func crdsNamed(names ...string) []metav1.PartialObjectMetadata {
	var out []metav1.PartialObjectMetadata
	for _, n := range names {
		out = append(out, metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: n}})
	}
	return out
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{"": Off, "off": Off, "report": Report, "on": On} {
		if got, err := ParseMode(in); err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"On", "true", "deny"} {
		if _, err := ParseMode(in); err == nil {
			t.Errorf("ParseMode(%q) is accepted", in)
		}
	}
}

func TestRulesAreTheKindsOfTheCRDs(t *testing.T) {
	t.Attr("okf-feature", "chart-inspector-kinds")
	got := rulesFor(kindsOfCRDs(crdsNamed("widgets.b.example.com", "gears.a.example.com", "apples.b.example.com",
		"*.evil.example.com", "pods/log.evil.example.com", "things.*", "nogroup")))
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"a.example.com"}, Resources: []string{"gears"}, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{"b.example.com"}, Resources: []string{"apples", "widgets"}, Verbs: []string{"get", "list", "watch"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rules = %+v\nwant %+v", got, want)
	}
	if back := rulesFor(kindsOf(got)); !reflect.DeepEqual(back, want) {
		t.Errorf("read back from the role: %+v\nwant %+v", back, want)
	}
}

// What a person wrote into the role by hand is no kind of a CRD, and does not survive in the next write.
func TestOnlyPlainKindsAreReadFromARole(t *testing.T) {
	all := []string{"get", "list", "watch"}
	got := kindsOf([]rbacv1.PolicyRule{
		{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}},
		{APIGroups: []string{"example.com"}, Resources: []string{"*", "a/log"}, Verbs: all},
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: all},
		{APIGroups: []string{"example.com"}, Resources: []string{"getonly"}, Verbs: []string{"get"}},
		{APIGroups: []string{"example.com"}, Resources: []string{"named"}, ResourceNames: []string{"x"}, Verbs: all},
		{APIGroups: []string{"example.com"}, Resources: []string{"good"}, Verbs: all},
	})
	if want := (schema.GroupResource{Group: "example.com", Resource: "good"}); len(got) != 1 || !got.Has(want) {
		t.Errorf("kinds = %v, want only %v", got.UnsortedList(), want)
	}
}

// The role is one object, and etcd takes 1.5 MB. Crossplane's large providers have about 1,000 CRDs each.
func TestFiveThousandCRDsFitIntoOneRole(t *testing.T) {
	var names []string
	for i := range 5000 {
		names = append(names, fmt.Sprintf("averagelylongresourcename%04ds.service%03d.cloud.provider.example.com", i, i%250))
	}
	raw, err := json.Marshal(rulesFor(kindsOfCRDs(crdsNamed(names...))))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("5,000 CRDs in 250 groups: %d bytes", len(raw))
	if len(raw) > 1<<20 {
		t.Errorf("%d bytes, too near to etcd's limit of 1.5 MB", len(raw))
	}
}
