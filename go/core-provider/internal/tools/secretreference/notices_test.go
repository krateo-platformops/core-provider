package secretreference

import (
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"k8s.io/apimachinery/pkg/types"
)

func TestNotices_OncePerChange(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	n := NewNotices()
	a, b := types.NamespacedName{Namespace: "team", Name: "a"}, types.NamespacedName{Namespace: "team", Name: "b"}
	var said []string
	say := func(o types.NamespacedName, r *pullsecret.Refusal) {
		n.Say(o, pullsecret.NamespaceRule, pullsecret.RefPassword, r, func(s string) { said = append(said, o.Name+" "+s) }, func() { said = append(said, o.Name+" cleared") })
	}
	want := func(when string, count int, last string) {
		t.Helper()
		if len(said) != count || (count > 0 && !strings.Contains(said[count-1], last)) {
			t.Fatalf("%s: said %q, want %d with the last containing %q", when, said, count, last)
		}
	}
	one := pullsecret.PasswordNamespace("other", "team")
	two := pullsecret.PasswordAddress("oci://r.example/c", true)

	say(a, nil)
	want("nothing to say", 0, "")
	say(a, one)
	say(a, one)
	want("the same twice", 1, `a With secretReferences.namespace "on", `+pullsecret.RefPassword+" is refused")
	say(b, one)
	want("another object", 2, "b ")
	say(a, two)
	want("another condition", 3, "insecureSkipVerifyTLS")
	say(a, nil)
	say(a, nil)
	want("corrected", 4, "a cleared")
	n.Forget(b)
	say(b, one)
	want("a new object of the same name", 5, "b ")

	// The two rules are said each for itself.
	n.Say(b, pullsecret.ServerRule, pullsecret.RefPassword, two, func(s string) { said = append(said, "b "+s) }, func() {})
	say(b, one)
	want("the other rule about the same reference", 6, `b With secretReferences.server "on"`)

	var none *Notices // a reconciler built without one says nothing
	none.Forget(a)
	none.Say(a, pullsecret.ServerRule, "x", one, func(string) { t.Error("said") }, func() { t.Error("said") })
}
