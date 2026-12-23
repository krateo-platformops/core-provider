package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// One chart may be written in two ways; every comparison of two definitions goes through chartSourceOf.
func TestChartSourceOf_1035(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	type c struct{ url, repo string }
	for _, p := range []struct {
		name string
		a, b c
		same bool
	}{
		{"oci: whole address against url and repo", c{"oci://r.example/charts/foo", ""}, c{"oci://r.example/charts", "foo"}, true},
		{"oci: a trailing slash", c{"oci://r.example/charts/foo/", ""}, c{"oci://r.example/charts/", "foo"}, true},
		{"oci: another chart of the registry", c{"oci://r.example/charts/foo", ""}, c{"oci://r.example/charts", "bar"}, false},
		{"oci: the registry path is not the chart", c{"oci://r.example/charts", ""}, c{"oci://r.example/charts", "foo"}, false},
		{"archive: repo is ignored", c{"https://c.example/foo-1.0.0.tgz", ""}, c{"https://c.example/foo-1.0.0.tgz", "foo"}, true},
		{"archive: .tar.gz too", c{"https://c.example/foo.tar.gz", "x"}, c{"https://c.example/foo.tar.gz", "y"}, true},
		{"helm repository: repo names the chart", c{"https://c.example/charts", "foo"}, c{"https://c.example/charts", "bar"}, false},
		{"helm repository: repo is not a path", c{"https://c.example/charts/foo", ""}, c{"https://c.example/charts", "foo"}, false},
		{"helm repository: a trailing slash", c{"https://c.example/charts/", "foo"}, c{"https://c.example/charts", "foo"}, true},
	} {
		if got := chartSourceOf(p.a.url, p.a.repo) == chartSourceOf(p.b.url, p.b.repo); got != p.same {
			t.Errorf("%s: %+v and %+v: same=%v, want %v", p.name, p.a, p.b, got, p.same)
		}
	}
	// The KindFromOneChart condition says "a different source" from the same identity.
	k := func(x c) string {
		return chartSourceKey(&compositiondefinitionsv1alpha1.ChartInfo{Url: x.url, Repo: x.repo})
	}
	if k(c{"oci://r.example/charts/foo", ""}) != k(c{"oci://R.example/charts/", "foo"}) {
		t.Error("the condition takes one OCI chart written in two ways for two sources")
	}
	if k(c{"https://c.example/charts/foo", ""}) == k(c{"https://c.example/charts", "foo"}) {
		t.Error("the condition joins url and repo of a Helm repository")
	}
}

// The real pair of #1035: one side writes the whole address, the other url and repo, at another version,
// and has not reconciled. No chart is read for it.
func TestAdopterFor_1035_OneChartWrittenInTwoWays(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	self := deleting(reconciledOn("a", "foo", 0, refGK, "oci://r.example/charts/foo", "1.0.0"))
	b := chartedCD("b", "foo", 1, "oci://r.example/charts", "2.0.0")
	b.Spec.Chart.Repo = "foo"
	cds := []compositiondefinitionsv1alpha1.CompositionDefinition{self, b}
	if got := adopterOfServed(cds, refGK, "v1-0-0", map[string]bool{"v1-0-0": true}); got == nil || got.Namespace != "b" {
		t.Fatalf("adopter = %v, want b/foo: its compositions are uninstalled otherwise", got)
	}
	b.Spec.Chart.Repo = "bar"
	cds[1] = b
	if got := adopterOfServed(cds, refGK, "v1-0-0", map[string]bool{"v1-0-0": true}); got != nil {
		t.Fatalf("control: another chart of the same registry was elected (%s/%s)", got.Namespace, got.Name)
	}
}

func TestUnreadAdopter_1035(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	const other = "oci://elsewhere.example/charts/foo"
	self := deleting(reconciledOn("a", "foo", 0, refGK, refURL, "1.0.0"))
	remote := remoteCD(chartedCD("r", "foo", 1, other, "2.0.0"))
	noChart := chartedCD("n", "foo", 1, other, "2.0.0")
	noChart.Spec.Chart = nil
	is := func(gk schema.GroupKind) func(string) (schema.GroupKind, error) {
		return func(string) (schema.GroupKind, error) { return gk, nil }
	}
	broken := func(ns string) (schema.GroupKind, error) {
		if ns == "x" || ns == "w" {
			return schema.GroupKind{}, errors.New("404: secret-registry.example said no")
		}
		return refGK, nil
	}
	for _, c := range []struct {
		name    string
		others  []compositiondefinitionsv1alpha1.CompositionDefinition
		resolve func(ns string) (schema.GroupKind, error)
		adopter string
		unread  string
		reads   int
	}{
		{"alone", nil, is(refGK), "", "", 0},
		{"its chart generates the Kind", []compositiondefinitionsv1alpha1.CompositionDefinition{chartedCD("b", "foo", 1, other, "2.0.0")}, is(refGK), "b/foo", "", 1},
		{"its chart generates another Kind", []compositiondefinitionsv1alpha1.CompositionDefinition{chartedCD("b", "foo", 1, other, "2.0.0")}, is(schema.GroupKind{Group: refGK.Group, Kind: "Other"}), "", "", 1},
		{"the oldest of two", []compositiondefinitionsv1alpha1.CompositionDefinition{chartedCD("c", "foo", 2, other, "2.0.0"), chartedCD("b", "foo", 1, other, "2.0.0")}, is(refGK), "b/foo", "", 2},
		{"being deleted itself", []compositiondefinitionsv1alpha1.CompositionDefinition{deleting(chartedCD("b", "foo", 1, other, "2.0.0"))}, is(refGK), "", "", 0},
		{"on another cluster", []compositiondefinitionsv1alpha1.CompositionDefinition{remote}, is(refGK), "", "", 0},
		{"without a chart", []compositiondefinitionsv1alpha1.CompositionDefinition{noChart}, is(refGK), "", "", 0},
		{"reconciled: it is not read again", []compositiondefinitionsv1alpha1.CompositionDefinition{reconciledOn("b", "bar", 1, schema.GroupKind{Group: refGK.Group, Kind: "Bar"}, other, "2.0.0")}, is(refGK), "", "", 0},
		{"unreadable", []compositiondefinitionsv1alpha1.CompositionDefinition{chartedCD("x", "foo", 1, other, "2.0.0"), chartedCD("w", "foo", 2, other, "2.0.0")}, broken, "", "w/foo x/foo", 2},
		{"unreadable beside one that takes them over", []compositiondefinitionsv1alpha1.CompositionDefinition{chartedCD("x", "foo", 1, other, "2.0.0"), chartedCD("b", "foo", 2, other, "2.0.0")}, broken, "b/foo", "x/foo", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			reads := 0
			cds := append([]compositiondefinitionsv1alpha1.CompositionDefinition{self}, c.others...)
			got, unread := unreadAdopter(context.Background(), cds, refGK, func(_ context.Context, _ *compositiondefinitionsv1alpha1.ChartInfo, ns string) (schema.GroupKind, error) {
				reads++
				return c.resolve(ns)
			})
			name := ""
			if got != nil {
				name = got.Namespace + "/" + got.Name
			}
			if name != c.adopter || strings.Join(unread, " ") != c.unread || reads != c.reads {
				t.Errorf("adopter %q unread %v reads %d, want %q %q %d", name, unread, reads, c.adopter, c.unread, c.reads)
			}
		})
	}
}

func TestWaitForUnread_1035(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	live := instance("one", "a", "foo", "v1-0-0")
	going := instance("two", "a", "foo", "v1-0-0")
	now := metav1.Now()
	going.SetDeletionTimestamp(&now)
	for _, c := range []struct {
		name      string
		unread    []string
		instances []unstructured.Unstructured
		waits     bool
	}{
		{"everything was read", nil, []unstructured.Unstructured{live}, false},
		{"no compositions", []string{"x/foo"}, nil, false},
		{"all of them are being deleted already", []string{"x/foo"}, []unstructured.Unstructured{going}, false},
		{"one would be uninstalled", []string{"x/foo"}, []unstructured.Unstructured{going, live}, true},
	} {
		err := waitForUnread(c.unread, c.instances, refGK)
		if (err != nil) != c.waits {
			t.Errorf("%s: %v, want waiting=%v", c.name, err, c.waits)
		}
		if err != nil {
			for _, want := range []string{"x/foo", refGK.Kind, fmt.Sprintf("the %d composition(s)", 1)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s: %q does not say %q", c.name, err, want)
				}
			}
		}
	}
}
