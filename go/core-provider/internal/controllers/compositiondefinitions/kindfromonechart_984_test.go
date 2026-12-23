package compositiondefinitions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlevent "sigs.k8s.io/controller-runtime/pkg/event"
)

// core-provider#984: KindFromOneChart. Two definitions whose charts have one name share one Kind; the
// condition on the younger one says whether they are provably the same chart.

var (
	dgA984 = "sha256:" + strings.Repeat("a", 64)
	dgB984 = "sha256:" + strings.Repeat("b", 64)
)

func chartRef984(url, version string) *compositiondefinitionsv1alpha1.ChartInfo {
	return &compositiondefinitionsv1alpha1.ChartInfo{Url: url, Version: version}
}

// def984 is a definition of Kind Foo, created at created seconds, that recorded rec for the chart spec.
func def984(ns, name string, created int64, spec *compositiondefinitionsv1alpha1.ChartInfo, rec *compositiondefinitionsv1alpha1.ChartStatus) compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := compositiondefinitionsv1alpha1.CompositionDefinition{}
	cd.SetName(name)
	cd.SetNamespace(ns)
	cd.SetCreationTimestamp(metav1.NewTime(time.Unix(created, 0)))
	cd.Spec.Chart = spec
	cd.Status.Kind, cd.Status.ApiVersion = "Foo", "composition.krateo.io/v1-0-0"
	cd.Status.Chart = rec
	return cd
}

// rec984 is what a definition records after reading spec: the digest of the files, and of the reference.
func rec984(version, content string, spec *compositiondefinitionsv1alpha1.ChartInfo) *compositiondefinitionsv1alpha1.ChartStatus {
	return &compositiondefinitionsv1alpha1.ChartStatus{Version: version, ContentDigest: content, SourceDigest: chartSourceDigest(spec)}
}

func want984(t *testing.T, got rtv1.Condition, r cdreason.Reason, msg string) {
	t.Helper()
	if !r.Is(got) {
		t.Fatalf("condition = %s/%s/%s (%q), want %s/%s/%s", got.Type, got.Status, got.Reason, got.Message, r.Type(), r.Status(), r)
	}
	if msg != "" && got.Message != msg {
		t.Errorf("message:\n got %q\nwant %q", got.Message, msg)
	}
}

// The exact message of every reason is pinned: these are the strings a person reads.
func TestKindFromOneChart_ReasonsAndMessages(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	const ns = "krateo-system"
	srcA, srcB := chartRef984("oci://registry-a.example/charts/foo", "1.0.0"), chartRef984("oci://registry-b.example/charts/foo", "1.0.0")
	older := func(spec *compositiondefinitionsv1alpha1.ChartInfo, rec *compositiondefinitionsv1alpha1.ChartStatus) compositiondefinitionsv1alpha1.CompositionDefinition {
		return def984(ns, "a", 10, spec, rec)
	}
	self := func(spec *compositiondefinitionsv1alpha1.ChartInfo, rec *compositiondefinitionsv1alpha1.ChartStatus) *compositiondefinitionsv1alpha1.CompositionDefinition {
		cd := def984(ns, "b", 20, spec, rec)
		return &cd
	}

	t.Run("no older definition", func(t *testing.T) {
		s := self(srcB, rec984("1.0.0", dgB984, srcB))
		want984(t, kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{*s}),
			cdreason.KindNoEarlierDefinition, "no older CompositionDefinition produces Kind Foo")
	})
	t.Run("the oldest reads NoEarlierDefinition however many follow", func(t *testing.T) {
		o := older(srcA, rec984("1.0.0", dgA984, srcA))
		y := def984(ns, "b", 20, srcB, rec984("1.0.0", dgB984, srcB))
		want984(t, kindFromOneChartCondition(&o, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, y}),
			cdreason.KindNoEarlierDefinition, "")
	})
	t.Run("same version, same files", func(t *testing.T) {
		o := older(srcA, rec984("1.0.0", dgA984, srcA))
		s := self(srcB, rec984("1.0.0", dgA984, srcB))
		want984(t, kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s}),
			cdreason.KindSameChart, "krateo-system/a also defines Kind Foo 1.0.0 from the same chart files")
	})
	t.Run("same version, files differ", func(t *testing.T) {
		o := older(srcA, rec984("1.0.0", dgA984, srcA))
		s := self(srcB, rec984("1.0.0", dgB984, srcB))
		want984(t, kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s}),
			cdreason.KindDifferentChart,
			"krateo-system/a also defines Kind Foo 1.0.0, from a different chart: both share one CRD version, so the API server checks the compositions of both against one schema, which may not be this chart's; the chart files differ (oci://registry-b.example/charts/foo / oci://registry-a.example/charts/foo)")
	})
	t.Run("another version, same source", func(t *testing.T) {
		o := older(chartRef984("oci://registry-a.example/charts/foo/", "1.0.0"), nil)
		o.Status.Chart = rec984("1.0.0", dgA984, o.Spec.Chart)
		s := self(chartRef984("OCI://Registry-A.example/charts/foo", "2.0.0"), nil)
		s.Status.Chart = rec984("2.0.0", dgB984, s.Spec.Chart)
		want984(t, kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s}),
			cdreason.KindSameChart, "krateo-system/a also defines Kind Foo, at chart version 1.0.0, from the same source")
	})
	t.Run("another version, release folder and file name carry each definition's own version", func(t *testing.T) {
		o := older(chartRef984("https://github.com/org/repo/releases/download/1.0.0/foo-1.0.0.tgz", "1.0.0"), nil)
		o.Status.Chart = rec984("1.0.0", dgA984, o.Spec.Chart)
		s := self(chartRef984("https://github.com/org/repo/releases/download/1.1.0/foo-1.1.0.tgz", "1.1.0"), nil)
		s.Status.Chart = rec984("1.1.0", dgB984, s.Spec.Chart)
		want984(t, kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s}),
			cdreason.KindSameChart, "krateo-system/a also defines Kind Foo, at chart version 1.0.0, from the same source")
	})
	t.Run("another version, different source", func(t *testing.T) {
		o := older(srcA, rec984("1.0.0", dgA984, srcA))
		b2 := chartRef984("oci://registry-b.example/charts/foo", "2.0.0")
		s := self(b2, rec984("2.0.0", dgB984, b2))
		want984(t, kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s}),
			cdreason.KindSourcesDiffer,
			"krateo-system/a also defines Kind Foo, at chart version 1.0.0, from a different source (oci://registry-b.example/charts/foo / oci://registry-a.example/charts/foo): both feed one CRD and may be different charts that share a name; charts of different versions cannot be compared")
	})
	t.Run("the older one has not recorded its chart", func(t *testing.T) {
		o := older(srcA, nil)
		s := self(srcB, rec984("1.0.0", dgB984, srcB))
		want984(t, kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s}),
			cdreason.KindChartsNotComparable,
			"cannot tell whether krateo-system/a defines Kind Foo from the same chart: krateo-system/a has not recorded its chart (it has not been read by this core-provider version, or its files could not be hashed)")
	})
	t.Run("the older one changed its chart since it recorded it", func(t *testing.T) {
		o := older(chartRef984("oci://registry-a.example/charts/foo", "1.0.1"), rec984("1.0.0", dgA984, srcA))
		s := self(srcB, rec984("1.0.0", dgB984, srcB))
		want984(t, kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s}),
			cdreason.KindChartsNotComparable,
			"cannot tell whether krateo-system/a defines Kind Foo from the same chart: krateo-system/a has changed its chart since it recorded it and has not read it again")
	})
	t.Run("this definition's own files could not be hashed", func(t *testing.T) {
		o := older(srcA, rec984("1.0.0", dgA984, srcA))
		s := self(srcB, &compositiondefinitionsv1alpha1.ChartStatus{Version: "1.0.0"})
		want984(t, kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s}),
			cdreason.KindChartsNotComparable, "")
	})
}

// The ordering and selection rules.
func TestKindFromOneChart_SelectionAndWorstWins(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	const ns = "krateo-system"
	spec := func(host string) *compositiondefinitionsv1alpha1.ChartInfo {
		return chartRef984("oci://"+host+"/charts/foo", "1.0.0")
	}
	mk := func(name string, created int64, host, content string) compositiondefinitionsv1alpha1.CompositionDefinition {
		s := spec(host)
		return def984(ns, name, created, s, rec984("1.0.0", content, s))
	}
	self := mk("z", 50, "z.example", dgB984)

	t.Run("a younger sibling is not compared", func(t *testing.T) {
		young := mk("y", 90, "y.example", dgA984)
		want984(t, kindFromOneChartCondition(&self, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{young, self}), cdreason.KindNoEarlierDefinition, "")
	})
	t.Run("a deleting sibling is ignored", func(t *testing.T) {
		d := mk("a", 10, "a.example", dgA984)
		now := metav1.Now()
		d.SetDeletionTimestamp(&now)
		want984(t, kindFromOneChartCondition(&self, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{d, self}), cdreason.KindNoEarlierDefinition, "")
	})
	t.Run("a difference outranks a sibling that is the same and one that cannot be told", func(t *testing.T) {
		same := mk("a", 10, "a.example", dgB984)
		unknown := def984(ns, "b", 11, spec("b.example"), nil)
		diff := mk("c", 12, "c.example", dgA984)
		got := kindFromOneChartCondition(&self, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{diff, unknown, same, self})
		want984(t, got, cdreason.KindDifferentChart, "")
		if !strings.Contains(got.Message, "krateo-system/c ") || !strings.HasSuffix(got.Message, "; 2 other older definition(s) of this Kind are not named") {
			t.Errorf("the message must name the sibling that decided it and count the others: %q", got.Message)
		}
	})
	t.Run("not being able to tell outranks being the same", func(t *testing.T) {
		same := mk("a", 10, "a.example", dgB984)
		unknown := def984(ns, "b", 11, spec("b.example"), nil)
		want984(t, kindFromOneChartCondition(&self, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{same, unknown, self}), cdreason.KindChartsNotComparable, "")
	})
	t.Run("at one rank the oldest is the one named", func(t *testing.T) {
		d1, d2 := mk("m", 10, "m.example", dgA984), mk("n", 11, "n.example", dgA984)
		got := kindFromOneChartCondition(&self, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{d2, d1, self})
		if !strings.Contains(got.Message, "krateo-system/m ") {
			t.Errorf("the oldest differing definition must be named: %q", got.Message)
		}
	})
	t.Run("the message does not depend on the order of the list", func(t *testing.T) {
		a, b, c := mk("a", 10, "a.example", dgA984), mk("b", 11, "b.example", dgA984), mk("c", 12, "c.example", dgB984)
		m1 := kindFromOneChartCondition(&self, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{a, b, c, self}).Message
		m2 := kindFromOneChartCondition(&self, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{c, self, b, a}).Message
		if m1 != m2 {
			t.Errorf("order-dependent message:\n%q\n%q", m1, m2)
		}
	})
	t.Run("equal age: namespace then name decide, as for the owner", func(t *testing.T) {
		a := def984("a-ns", "x", 20, spec("a.example"), rec984("1.0.0", dgA984, spec("a.example")))
		s := def984("b-ns", "x", 20, spec("b.example"), rec984("1.0.0", dgB984, spec("b.example")))
		want984(t, kindFromOneChartCondition(&s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{a, s}), cdreason.KindDifferentChart, "")
		want984(t, kindFromOneChartCondition(&a, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{a, s}), cdreason.KindNoEarlierDefinition, "")
	})
}

// A source is printed without credentials or a query, and the message is bounded.
func TestKindFromOneChart_MessageIsBoundedAndKeepsNoCredentials(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	long := "oci://" + strings.Repeat("h", 400) + ".example/charts/foo"
	o := def984("ns", "a", 10, chartRef984("https://user:s3cret@charts.example/foo?token=abc#frag", "1.0.0"), nil)
	o.Status.Chart = rec984("1.0.0", dgA984, o.Spec.Chart)
	s := def984("ns", "b", 20, chartRef984(long, "1.0.0"), nil)
	s.Status.Chart = rec984("1.0.0", dgB984, s.Spec.Chart)
	got := kindFromOneChartCondition(&s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, s})
	want984(t, got, cdreason.KindDifferentChart, "")
	for _, leak := range []string{"s3cret", "user:", "token=abc", "frag"} {
		if strings.Contains(got.Message, leak) {
			t.Errorf("the message carries %q: %s", leak, got.Message)
		}
	}
	if len(got.Message) > maxKindFromOneChartMessage {
		t.Errorf("message is %d bytes, over the bound %d", len(got.Message), maxKindFromOneChartMessage)
	}
	if !strings.Contains(got.Message, "...") {
		t.Errorf("the long source must be cut with an ellipsis: %s", got.Message)
	}
}

// The other definition's chart source is printed only when it is in this definition's namespace: a reader
// of one namespace must not learn a registry address from a definition of another.
func TestKindFromOneChart_AnotherNamespacesSourceIsNotPrinted(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	secret := chartRef984("https://secret-registry.internal.example:5000/private/path/foo-1.0.0.tgz", "1.0.0")
	secret.Repo = "private-repo-name"
	mine := chartRef984("oci://registry-b.example/charts/foo", "1.0.0")
	mine2 := chartRef984("oci://registry-b.example/charts/foo", "2.0.0")
	leaks := []string{"secret-registry", "internal.example", "5000", "private/path", "foo-1.0.0.tgz", "private-repo-name", "/private"}
	pair := func(otherNS string, otherSpec, selfSpec *compositiondefinitionsv1alpha1.ChartInfo, selfDigest string) (compositiondefinitionsv1alpha1.CompositionDefinition, *compositiondefinitionsv1alpha1.CompositionDefinition) {
		o := def984(otherNS, "a", 10, otherSpec, rec984(otherSpec.Version, dgA984, otherSpec))
		sd := def984("team-b", "b", 20, selfSpec, rec984(selfSpec.Version, selfDigest, selfSpec))
		return o, &sd
	}
	noLeak := func(t *testing.T, msg string) {
		t.Helper()
		for _, l := range leaks {
			if strings.Contains(msg, l) {
				t.Errorf("the message carries %q of another namespace's source: %s", l, msg)
			}
		}
	}
	t.Run("DifferentChart, another namespace", func(t *testing.T) {
		o, s := pair("team-a", secret, mine, dgB984)
		got := kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s})
		want984(t, got, cdreason.KindDifferentChart,
			"team-a/a also defines Kind Foo 1.0.0, from a different chart: both share one CRD version, so the API server checks the compositions of both against one schema, which may not be this chart's; the chart files differ (this definition: oci://registry-b.example/charts/foo; the other's source is in its own spec.chart)")
		noLeak(t, got.Message)
	})
	t.Run("DifferentChart, same namespace shows both", func(t *testing.T) {
		o, s := pair("team-b", secret, mine, dgB984)
		o.Name = "a"
		want984(t, kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s}),
			cdreason.KindDifferentChart,
			"team-b/a also defines Kind Foo 1.0.0, from a different chart: both share one CRD version, so the API server checks the compositions of both against one schema, which may not be this chart's; the chart files differ (oci://registry-b.example/charts/foo / https://secret-registry.internal.example:5000/private/path/foo-1.0.0.tgz (repo private-repo-name))")
	})
	t.Run("SourcesDiffer, another namespace", func(t *testing.T) {
		o, s := pair("team-a", secret, mine2, dgB984)
		got := kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s})
		want984(t, got, cdreason.KindSourcesDiffer,
			"team-a/a also defines Kind Foo, at chart version 1.0.0, from a different source (this definition: oci://registry-b.example/charts/foo; the other's source is in its own spec.chart): both feed one CRD and may be different charts that share a name; charts of different versions cannot be compared")
		noLeak(t, got.Message)
	})
	t.Run("SourcesDiffer, same namespace shows both", func(t *testing.T) {
		o, s := pair("team-b", secret, mine2, dgB984)
		want984(t, kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s}),
			cdreason.KindSourcesDiffer,
			"team-b/a also defines Kind Foo, at chart version 1.0.0, from a different source (oci://registry-b.example/charts/foo / https://secret-registry.internal.example:5000/private/path/foo-1.0.0.tgz (repo private-repo-name)): both feed one CRD and may be different charts that share a name; charts of different versions cannot be compared")
	})
	t.Run("SameChart and ChartsNotComparable print no source at all", func(t *testing.T) {
		o, s := pair("team-a", secret, mine, dgA984)
		same := kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s})
		want984(t, same, cdreason.KindSameChart, "team-a/a also defines Kind Foo 1.0.0 from the same chart files")
		noLeak(t, same.Message)
		o.Status.Chart = nil
		nc := kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s})
		want984(t, nc, cdreason.KindChartsNotComparable, "")
		noLeak(t, nc.Message)
		o, s = pair("team-a", secret, mine2, dgB984)
		o.Spec.Chart = chartRef984("https://other.example/changed", "1.0.0")
		nc = kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s})
		want984(t, nc, cdreason.KindChartsNotComparable, "")
		noLeak(t, nc.Message)
		if strings.Contains(nc.Message, "other.example") {
			t.Errorf("a changed spec is not printed either: %s", nc.Message)
		}
	})
	t.Run("a very long source of another namespace is not printed, not even cut", func(t *testing.T) {
		long := chartRef984("oci://"+strings.Repeat("h", 400)+".example/charts/foo", "1.0.0")
		long.Repo = "long-private-repo"
		o, s := pair("team-a", long, mine, dgB984)
		got := kindFromOneChartCondition(s, "Foo", []compositiondefinitionsv1alpha1.CompositionDefinition{o, *s})
		want984(t, got, cdreason.KindDifferentChart, "")
		for _, l := range []string{"hhhh", "long-private-repo", "..."} {
			if strings.Contains(got.Message, l) {
				t.Errorf("the message carries %q: %s", l, got.Message)
			}
		}
	})
}

// What "the same source" means across versions.
func TestChartSourceKey(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	k := func(url, repo string, versions ...string) string {
		return chartSourceKey(&compositiondefinitionsv1alpha1.ChartInfo{Url: url, Repo: repo}, versions...)
	}
	// each case: two URLs, the own version of the first, the own version of the second.
	type c struct{ a, b, va, vb string }
	same := []c{
		{"oci://r.example/charts/foo", "oci://R.example/charts/foo/", "", ""},
		{"https://c.example/repo/foo-1.0.0.tgz", "https://c.example/repo/foo-2.0.0.tgz", "1.0.0", "2.0.0"},
		{"https://c.example/foo", "https://u:p@c.example/foo?x=1", "", ""},
		{"https://github.com/org/repo/releases/download/1.0.0/foo-1.0.0.tgz", "https://github.com/org/repo/releases/download/1.1.0/foo-1.1.0.tgz", "1.0.0", "1.1.0"},
		{"https://github.com/org/repo/releases/download/v1.0.0/foo-1.0.0.tgz", "https://github.com/org/repo/releases/download/v1.1.0/foo-1.1.0.tgz", "1.0.0", "1.1.0"},
		{"https://c.example/foo-1.0.0/chart", "https://c.example/foo-2.0.0/chart", "1.0.0", "2.0.0"},
		{"oci://r.example/charts/foo:1.0.0", "oci://r.example/charts/foo:2.0.0", "1.0.0", "2.0.0"},
		{"oci://r.example/charts/foo:1.0.0", "oci://r.example/charts/foo", "1.0.0", "2.0.0"},
		{"oci://r.example/charts/foo@sha256:" + strings.Repeat("a", 64), "oci://r.example/charts/foo@sha256:" + strings.Repeat("b", 64), "1.0.0", "2.0.0"},
		{"https://c.example/1.0/foo.tgz", "https://c.example/1.1/foo.tgz", "1.0", "1.1"},
	}
	for _, p := range same {
		if k(p.a, "", p.va) != k(p.b, "", p.vb) {
			t.Errorf("%s (%s) and %s (%s) must be one source", p.a, p.va, p.b, p.vb)
		}
	}
	diff := []c{
		{"oci://r.example/charts/foo", "oci://r.example/other/foo", "", ""},
		{"https://c.example/repo-a/foo-1.0.0.tgz", "https://c.example/repo-b/foo-1.0.0.tgz", "1.0.0", "1.0.0"},
		{"oci://r.example/charts", "oci://s.example/charts", "", ""},
		// a segment is the version only when it carries the definition's OWN version
		{"https://c.example/releases/1.0.5/foo.tgz", "https://c.example/releases/1.0/foo.tgz", "1.0", "1.0"},
		{"https://c.example/releases/1.0.5/foo.tgz", "https://c.example/releases/1.0.6/foo.tgz", "1.0", "1.0"},
		{"https://c.example/releases/1.0.5/foo.tgz", "https://c.example/releases/1.0.6/foo.tgz", "", ""},
		{"https://c.example/a-1.0.5/foo.tgz", "https://c.example/b-1.0.5/foo.tgz", "1.0.5", "1.0.5"},
		{"https://c.example/foo1.0/chart", "https://c.example/foo1.1/chart", "1.0", "1.1"},
		{"https://c.example/team-a/foo.tgz", "https://c.example/team-b/foo.tgz", "1.0.0", "1.0.0"},
		{"oci://r.example/charts/foo:1.0.5", "oci://r.example/charts/foo:1.0.6", "1.0", "1.0"},
		{"oci://r.example/a/foo:1.0.0", "oci://r.example/b/foo:1.0.0", "1.0.0", "1.0.0"},
	}
	for _, p := range diff {
		if k(p.a, "", p.va) == k(p.b, "", p.vb) {
			t.Errorf("%s (%s) and %s (%s) must be two sources", p.a, p.va, p.b, p.vb)
		}
	}
	if k("https://c.example/foo", "a") == k("https://c.example/foo", "b") {
		t.Error("the repo is part of the source")
	}
	if chartSourceKey(nil) != "" || chartSourceDigest(nil) != "" {
		t.Error("no chart: no source")
	}
}

// The reference digest covers url, repo, version and the pin, and never the credentials.
func TestChartSourceDigest_CoversTheReferenceNotTheCredentials(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	base := compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://r/x", Repo: "r", Version: "1.0.0", Digest: dgA984}
	d := chartSourceDigest(&base)
	for name, mut := range map[string]func(*compositiondefinitionsv1alpha1.ChartInfo){
		"url": func(c *compositiondefinitionsv1alpha1.ChartInfo) { c.Url += "y" }, "repo": func(c *compositiondefinitionsv1alpha1.ChartInfo) { c.Repo = "q" },
		"version": func(c *compositiondefinitionsv1alpha1.ChartInfo) { c.Version = "1.0.1" }, "pin": func(c *compositiondefinitionsv1alpha1.ChartInfo) { c.Digest = dgB984 },
	} {
		c := base
		mut(&c)
		if chartSourceDigest(&c) == d {
			t.Errorf("a changed %s must change the digest", name)
		}
	}
	c := base
	c.InsecureSkipVerifyTLS = true
	c.Credentials = &compositiondefinitionsv1alpha1.Credentials{Username: "u"}
	if chartSourceDigest(&c) != d {
		t.Error("credentials and TLS flags must not change the digest of the reference")
	}
}

// A chart whose files cannot be hashed leaves the digests empty and never fails.
type erroringFS984 struct{ fstest.MapFS }

func (erroringFS984) Open(name string) (fs.File, error) { return nil, errors.New("boom") }

func TestStampChartDigests_AnUnreadableChartLeavesThemEmpty(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	info := &compositiondefinitionsv1alpha1.ChartStatus{Version: "1.0.0"}
	stampChartDigests(info, erroringFS984{}, "foo", chartRef984("oci://r/x", "1.0.0"), logging.NewNopLogger())
	if info.ContentDigest != "" || info.SourceDigest != "" {
		t.Errorf("digests = %q/%q, want none: a partial digest would compare equal to another partial one", info.ContentDigest, info.SourceDigest)
	}
	ok := fstest.MapFS{"foo/Chart.yaml": &fstest.MapFile{Data: []byte("x")}}
	stampChartDigests(info, ok, "foo", chartRef984("oci://r/x", "1.0.0"), logging.NewNopLogger())
	if info.ContentDigest == "" || info.SourceDigest == "" {
		t.Errorf("digests = %q/%q, want both", info.ContentDigest, info.SourceDigest)
	}
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	cd.Status.Chart = info
	clearChartDigests(cd)
	if cd.Status.Chart.ContentDigest != "" || cd.Status.Chart.SourceDigest != "" || cd.Status.Chart.Version != "1.0.0" {
		t.Errorf("clearChartDigests must drop the digests and keep the rest: %+v", cd.Status.Chart)
	}
	clearChartDigests(&compositiondefinitionsv1alpha1.CompositionDefinition{}) // nil status.chart: no panic
}

// The wake-up: a sibling is woken when another definition's recorded digests change, and by nothing a
// reconcile of its own writes (its conditions).
func TestSiblingHandoverPredicate_WakesOnDigestChangeOnly(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	p := siblingHandoverPredicate()
	mk := func(rec *compositiondefinitionsv1alpha1.ChartStatus) *compositiondefinitionsv1alpha1.CompositionDefinition {
		cd := def984("ns", "a", 10, chartRef984("oci://r/x", "1.0.0"), rec)
		return &cd
	}
	ev := func(o, n *compositiondefinitionsv1alpha1.CompositionDefinition) bool {
		return p.Update(ctrlevent.UpdateEvent{ObjectOld: o, ObjectNew: n})
	}
	base := rec984("1.0.0", dgA984, chartRef984("oci://r/x", "1.0.0"))
	if ev(mk(base), mk(base.DeepCopy())) {
		t.Error("an unchanged definition must wake no one")
	}
	changed := base.DeepCopy()
	changed.ContentDigest = dgB984
	if !ev(mk(base), mk(changed)) {
		t.Error("a changed content digest must wake the siblings")
	}
	moved := base.DeepCopy()
	moved.SourceDigest = dgB984
	if !ev(mk(base), mk(moved)) {
		t.Error("a changed source digest must wake the siblings")
	}
	first := mk(base)
	if !ev(mk(&compositiondefinitionsv1alpha1.ChartStatus{Version: "1.0.0"}), first) {
		t.Error("the first record of the digests must wake the siblings: they were waiting for it")
	}
	// A write of the condition alone, the definition's own reconcile, wakes no one.
	withCond := mk(base)
	withCond.SetConditions(cdreason.KindDifferentChart.WithMessage("x"))
	if ev(mk(base), withCond) {
		t.Error("a KindFromOneChart write must not wake the siblings: that would be a ping-pong")
	}
	// An apiserver that does not know the fields prunes them: old and new both read as having none.
	pruned := mk(&compositiondefinitionsv1alpha1.ChartStatus{Version: "1.0.0"})
	pruned2 := pruned.DeepCopy()
	if ev(pruned, pruned2) {
		t.Error("a status whose digests were pruned by an older CRD must read as unchanged")
	}
}

// A pass over a definition whose stored status has no digests (an older CRD pruned them) records them
// in memory, the apiserver prunes them again, and the pair the predicate compares is unchanged: no
// event, so no wake-up and no loop.
func TestPrunedDigests_ReadAsUnchanged(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	stored := def984("ns", "a", 10, chartRef984("oci://r/x", "1.0.0"), &compositiondefinitionsv1alpha1.ChartStatus{Version: "1.0.0"})
	pass := stored.DeepCopy()
	info := &compositiondefinitionsv1alpha1.ChartStatus{Version: "1.0.0"}
	stampChartDigests(info, fstest.MapFS{"foo/Chart.yaml": &fstest.MapFile{Data: []byte("x")}}, "foo", pass.Spec.Chart, logging.NewNopLogger())
	recordChartInfo(pass, info)
	if pass.Status.Chart.ContentDigest == "" {
		t.Fatal("control: the pass must have recorded the digests in memory")
	}
	written := pass.DeepCopy()
	written.Status.Chart.ContentDigest, written.Status.Chart.SourceDigest = "", "" // what an old CRD serves back
	if chartDigestsOf(&stored) != chartDigestsOf(written) {
		t.Fatal("the pruned write must read as unchanged")
	}
	if siblingHandoverPredicate().Update(ctrlevent.UpdateEvent{ObjectOld: &stored, ObjectNew: written}) {
		t.Error("a pruned write woke the siblings")
	}
}

// --- Observe -----------------------------------------------------------------------------------

// kindChartTGZ is a chart named name at version whose values.schema.json is schema and whose one
// template is tmpl. The archive's root directory is root: the same files under another root, or in
// another order, are the same chart.
func kindChartTGZ(t *testing.T, root, name, version, schema, tmpl string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for f, body := range map[string]string{
		"Chart.yaml":         "apiVersion: v2\nname: " + name + "\nversion: " + version + "\n",
		"values.yaml":        "{}\n",
		"values.schema.json": schema,
		"templates/t.yaml":   tmpl,
	} {
		if err := tw.WriteHeader(&tar.Header{Name: root + "/" + f, Mode: 0o644, Size: int64(len(body)), ModTime: time.Unix(int64(len(root)), 0)}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// recordOf984 is status.chart as a definition that read tgz from spec would record it.
func recordOf984(t *testing.T, tgz []byte, spec *compositiondefinitionsv1alpha1.ChartInfo) *compositiondefinitionsv1alpha1.ChartStatus {
	t.Helper()
	pkg, root, err := chart.ChartInfoFromBytes(context.Background(), tgz)
	if err != nil {
		t.Fatal(err)
	}
	info, err := chart.Info(pkg, root)
	if err != nil {
		t.Fatal(err)
	}
	stampChartDigests(info, pkg, root, spec, logging.NewNopLogger())
	return info
}

// observe984 runs the real Observe on self, whose chart is served at its spec url (a 404 when tgz is
// nil), with the siblings in the cluster.
func observe984(t *testing.T, self *compositiondefinitionsv1alpha1.CompositionDefinition, tgz []byte, siblings ...compositiondefinitionsv1alpha1.CompositionDefinition) *compositiondefinitionsv1alpha1.CompositionDefinition {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if tgz == nil {
			http.NotFound(w, nil)
			return
		}
		_, _ = w.Write(tgz)
	}))
	t.Cleanup(srv.Close)
	self.Spec.Chart.Url = srv.URL + self.Spec.Chart.Url
	b := clientfake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(self).WithStatusSubresource(self)
	for i := range siblings {
		s := siblings[i].DeepCopy()
		b = b.WithObjects(s).WithStatusSubresource(s)
	}
	kc := b.Build()
	e := &external{kube: kc, mgmt: kc, apiReader: kc, mgmtDynamic: dynfake.NewSimpleDynamicClient(scheme(t)),
		client: k8sfake.NewSimpleClientset(), log: logging.NewNopLogger(), pluralizer: notFoundPluralizer{}}
	_, _ = e.Observe(context.Background(), self)
	return self
}

func fooSelf984(name string, created int64, path, version string) *compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := def984("krateo-system", name, created, chartRef984(path, version), nil)
	cd.Status = compositiondefinitionsv1alpha1.CompositionDefinitionStatus{}
	return &cd
}

// REPRODUCTION, case 1 of the issue: the same chart version from two sources whose files differ. Before
// the change nothing said so; the younger definition now reads False/DifferentChart, and its Ready is
// what it is without the older one.
func TestObserve_SameVersionDifferentChartIsReported(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	a := kindChartTGZ(t, "foo", "foo", "1.0.0", `{"type":"object"}`, "kind: A\n")
	b := kindChartTGZ(t, "foo", "foo", "1.0.0", `{"type":"object","properties":{"x":{"type":"string"}}}`, "kind: B\n")
	aSpec := chartRef984("https://charts-a.example/foo-1.0.0.tgz", "1.0.0")
	older := def984("krateo-system", "a", 10, aSpec, recordOf984(t, a, aSpec))

	self := observe984(t, fooSelf984("b", 20, "/foo-1.0.0.tgz", "1.0.0"), b, older)
	got := self.GetCondition(cdreason.TypeKindFromOneChart)
	want984(t, got, cdreason.KindDifferentChart, "")
	for _, s := range []string{"krateo-system/a also defines Kind Foo 1.0.0, from a different chart", "the chart files differ", "https://charts-a.example/foo-1.0.0.tgz"} {
		if !strings.Contains(got.Message, s) {
			t.Errorf("message lacks %q: %s", s, got.Message)
		}
	}
	// Ready is the same with and without the older definition: the condition changes nothing else.
	alone := observe984(t, fooSelf984("b", 20, "/foo-1.0.0.tgz", "1.0.0"), b)
	want984(t, alone.GetCondition(cdreason.TypeKindFromOneChart), cdreason.KindNoEarlierDefinition, "")
	r1, r2 := self.GetCondition(rtv1.TypeReady), alone.GetCondition(rtv1.TypeReady)
	if r1.Status != r2.Status || r1.Reason != r2.Reason {
		t.Errorf("Ready changed with the sibling: %s/%s vs %s/%s", r1.Status, r1.Reason, r2.Status, r2.Reason)
	}
}

// REPRODUCTION, case 2: two versions of the one name, from the same source and from different ones.
func TestObserve_AnotherVersionIsComparedBySourceOnly(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	a := kindChartTGZ(t, "foo", "foo", "1.0.0", `{"type":"object"}`, "kind: A\n")
	b := kindChartTGZ(t, "foo", "foo", "2.0.0", `{"type":"object","properties":{"y":{"type":"string"}}}`, "kind: B\n")
	aSpec := chartRef984("https://charts-a.example/repo/foo-1.0.0.tgz", "1.0.0")
	older := def984("krateo-system", "a", 10, aSpec, recordOf984(t, a, aSpec))

	// A different source: the sources are all that can be compared, and they differ.
	self := observe984(t, fooSelf984("b", 20, "/other/foo-2.0.0.tgz", "2.0.0"), b, older)
	want984(t, self.GetCondition(cdreason.TypeKindFromOneChart), cdreason.KindSourcesDiffer, "")
}

// The same files in another archive (another root directory, other modification times and order) are
// one chart: a mirror or a re-package must read SameChart.
func TestObserve_ARepackagedChartIsTheSameChart(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	a := kindChartTGZ(t, "foo", "foo", "1.0.0", `{"type":"object"}`, "kind: A\n")
	repacked := kindChartTGZ(t, "foo-mirror-root", "foo", "1.0.0", `{"type":"object"}`, "kind: A\n")
	aSpec := chartRef984("oci://registry-a.example/charts/foo", "1.0.0")
	older := def984("krateo-system", "a", 10, aSpec, recordOf984(t, a, aSpec))
	self := observe984(t, fooSelf984("b", 20, "/foo-1.0.0.tgz", "1.0.0"), repacked, older)
	want984(t, self.GetCondition(cdreason.TypeKindFromOneChart), cdreason.KindSameChart, "")
}

// The older definition reads NoEarlierDefinition: a newcomer never turns it False.
func TestObserve_TheOldestIsNeverFlaggedByANewcomer(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	a := kindChartTGZ(t, "foo", "foo", "1.0.0", `{"type":"object"}`, "kind: A\n")
	b := kindChartTGZ(t, "foo", "foo", "1.0.0", `{"type":"object"}`, "kind: B\n")
	bSpec := chartRef984("https://charts-b.example/foo-1.0.0.tgz", "1.0.0")
	younger := def984("krateo-system", "b", 20, bSpec, recordOf984(t, b, bSpec))
	self := observe984(t, fooSelf984("a", 10, "/foo-1.0.0.tgz", "1.0.0"), a, younger)
	want984(t, self.GetCondition(cdreason.TypeKindFromOneChart), cdreason.KindNoEarlierDefinition, "")
}

// A definition whose chart cannot be read on this pass keeps its condition, and no digest is computed.
func TestObserve_AnUnreadableChartKeepsTheCondition(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	a := kindChartTGZ(t, "foo", "foo", "1.0.0", `{"type":"object"}`, "kind: A\n")
	aSpec := chartRef984("https://charts-a.example/foo-1.0.0.tgz", "1.0.0")
	older := def984("krateo-system", "a", 10, aSpec, recordOf984(t, a, aSpec))

	self := fooSelf984("b", 20, "/foo-1.0.0.tgz", "1.0.0")
	prev := rec984("1.0.0", dgA984, chartRef984("x", "1.0.0"))
	self.Status.Chart = prev.DeepCopy()
	self.Status.Conditions = []rtv1.Condition{cdreason.KindSameChart.WithMessage("kept")}
	got := observe984(t, self, nil, older)
	want984(t, got.GetCondition(cdreason.TypeKindFromOneChart), cdreason.KindSameChart, "kept")
	if !reflect.DeepEqual(got.Status.Chart, prev) {
		t.Errorf("status.chart = %+v, want it kept as %+v: no digest is computed for a chart that was not fetched", got.Status.Chart, prev)
	}
}

// A definition being deleted records and judges nothing.
func TestObserve_ADefinitionBeingDeletedWritesNoKindCondition(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	a := kindChartTGZ(t, "foo", "foo", "1.0.0", `{"type":"object"}`, "kind: A\n")
	self := fooSelf984("b", 20, "/foo-1.0.0.tgz", "1.0.0")
	now := metav1.Now()
	self.SetDeletionTimestamp(&now)
	self.SetFinalizers([]string{"managedresource.krateo.io/finalizer"})
	got := observe984(t, self, a)
	if c := got.GetCondition(cdreason.TypeKindFromOneChart); c.Reason != "" {
		t.Errorf("a definition being deleted wrote %+v", c)
	}
	if got.Status.Chart != nil && got.Status.Chart.ContentDigest != "" {
		t.Errorf("a definition being deleted recorded digests: %+v", got.Status.Chart)
	}
}

// Observe records the digests next to the version, from the chart it read.
func TestObserve_RecordsTheDigestsOfTheChartItRead(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	a := kindChartTGZ(t, "foo", "foo", "1.0.0", `{"type":"object"}`, "kind: A\n")
	self := observe984(t, fooSelf984("a", 10, "/foo-1.0.0.tgz", "1.0.0"), a)
	c := self.Status.Chart
	if c == nil || c.Version != "1.0.0" {
		t.Fatalf("status.chart = %+v", c)
	}
	want := recordOf984(t, a, self.Spec.Chart)
	if c.ContentDigest != want.ContentDigest || c.ContentDigest == "" {
		t.Errorf("contentDigest = %q, want %q", c.ContentDigest, want.ContentDigest)
	}
	if c.SourceDigest != chartSourceDigest(self.Spec.Chart) {
		t.Errorf("sourceDigest = %q, want the digest of the reference", c.SourceDigest)
	}
}

// A chart whose Kind can be derived but whose Chart.yaml helm's own metadata cannot read (a `maintainers`
// that is not a list) cannot be described: status.chart keeps what it was, but its digests must
// not, or a stale pair of them would say "same" about a chart that was not read. The definition then
// reads ChartsNotComparable against an older one, never SameChart or DifferentChart.
func TestObserve_AChartThatCannotBeDescribedLosesItsDigests(t *testing.T) {
	t.Attr("okf-feature", "shared-kind-warning")
	a := kindChartTGZ(t, "foo", "foo", "1.0.0", `{"type":"object"}`, "kind: A\n")
	aSpec := chartRef984("https://charts-a.example/foo-1.0.0.tgz", "1.0.0")
	older := def984("krateo-system", "a", 10, aSpec, recordOf984(t, a, aSpec))

	// maintainers must be a list: helm's metadata reader refuses it, the generic Chart.yaml read that derives the Kind does not.
	unreadable := kindChartTGZ(t, "foo", "foo", "1.0.0\nmaintainers: not-a-list", `{"type":"object"}`, "kind: A\n")
	if pkg, root, err := chart.ChartInfoFromBytes(context.Background(), unreadable); err != nil {
		t.Fatal(err)
	} else if _, err := chart.Info(pkg, root); err == nil {
		t.Fatal("control: chart.Info must fail on this Chart.yaml, or the test exercises nothing")
	}
	self := fooSelf984("b", 20, "/foo-1.0.0.tgz", "1.0.0")
	self.Status.Chart = rec984("0.9.0", dgA984, chartRef984("x", "0.9.0")) // digests recorded by an earlier pass
	got := observe984(t, self, unreadable, older)
	if c := got.Status.Chart; c == nil || c.Version != "0.9.0" || c.ContentDigest != "" || c.SourceDigest != "" {
		t.Fatalf("status.chart = %+v, want the version kept and both digests cleared", c)
	}
	want984(t, got.GetCondition(cdreason.TypeKindFromOneChart), cdreason.KindChartsNotComparable, "")
}
