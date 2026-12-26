package checkedcharts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
)

const planted = "PLANTED-value-7Q"

func list(t *testing.T, lines ...string) *List {
	t.Helper()
	l, errs := Parse(lines)
	if len(errs) > 0 {
		t.Fatalf("Parse: %v", errs)
	}
	return l
}

func TestAllows(t *testing.T) {
	const a = "oci://ghcr.io/example/charts/web"
	for _, tc := range []struct {
		name               string
		line               string
		url, repo, version string
		values             map[string]any
		incomplete         bool
		want               bool
	}{
		{name: "no lower limit", line: a + upTo9, url: a, version: "1.2.3", want: true},
		{name: "within", line: a + " >=1.2.0 <=1.2.3", url: a, version: "1.2.3", want: true},
		{name: "above", line: a + " >=1.2.0 <=1.2.3", url: a, version: "1.2.4"},
		{name: "below", line: a + " >=1.2.0 <=1.2.3", url: a, version: "1.1.9"},
		{name: "open limits", line: a + " >1.2.0 <1.3.0", url: a, version: "1.2.0"},
		{name: "open limits, inside", line: a + " >1.2.0 <1.3.0", url: a, version: "1.2.1", want: true},
		{name: "address in two parts", line: a + upTo9, url: "oci://ghcr.io/example/charts", repo: "web", version: "1.2.3", want: true},
		{name: "address in two parts, slash", line: a + upTo9, url: "oci://ghcr.io/example/charts/", repo: "web", version: "1.2.3", want: true},
		{name: "another chart", line: a + upTo9, url: a + "-extra", version: "1.2.3"},
		{name: "another registry", line: a + upTo9, url: "oci://ghcr.io.example.test/example/charts/web", version: "1.2.3"},
		{name: "a Helm repository of that name", line: a + upTo9, url: "https://ghcr.io/example/charts", repo: "web", version: "1.2.3"},
		{name: "a pre-release within the range", line: a + " >=1.2.0 <=1.3.0", url: a, version: "1.2.5-rc.1"},
		{name: "a pre-release, no lower limit", line: a + upTo9, url: a, version: "1.2.5-rc.1"},
		{name: "a pre-release named exactly", line: a + " =1.2.5-rc.1", url: a, version: "1.2.5-rc.1", want: true},
		{name: "another pre-release", line: a + " =1.2.5-rc.1", url: a, version: "1.2.5-rc.2"},
		{name: "build metadata within the range", line: a + " >=1.2.0 <=1.3.0", url: a, version: "1.2.5+local"},
		{name: "build metadata, the release named", line: a + " =1.2.5", url: a, version: "1.2.5+local"},
		{name: "not a version", line: a + upTo9, url: a, version: "latest"},
		{name: "no version", line: a + upTo9, url: a},
		{name: "helm's marker in a value", line: a + upTo9, url: a, version: "1.2.3", values: map[string]any{"a": []any{map[string]any{"b": "x HELM_ERR_START y"}}}},
		{name: "helm's marker in a key", line: a + upTo9, url: a, version: "1.2.3", values: map[string]any{"HELM_ERR_END": 1}},
		{name: "template text does not matter here", line: a + upTo9, url: a, version: "1.2.3", values: map[string]any{"a": "{{ .Values.b }}"}, want: true},
		{name: "tpl chart, plain values", line: a + upTo9 + " values-without-templates", url: a, version: "1.2.3", values: map[string]any{"a": "b", "n": 1.5, "l": []any{true, nil, json.Number("3")}}, want: true},
		{name: "tpl chart, template text in a value", line: a + upTo9 + " values-without-templates", url: a, version: "1.2.3", values: map[string]any{"a": []any{"{{ .Values.b }}"}}},
		{name: "tpl chart, template text in a key", line: a + upTo9 + " values-without-templates", url: a, version: "1.2.3", values: map[string]any{"{{ .x }}": "b"}},
		{name: "tpl chart, values not known", line: a + upTo9 + " values-without-templates", url: a, version: "1.2.3", incomplete: true},
		{name: "tpl chart, a type nobody expects", line: a + upTo9 + " values-without-templates", url: a, version: "1.2.3", values: map[string]any{"a": struct{ s string }{"{{"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := list(t, tc.line).Allows(tc.url, tc.repo, tc.version, tc.values, !tc.incomplete); got != tc.want {
				t.Errorf("Allows = %v, want %v", got, tc.want)
			}
		})
	}
	var none *List
	if none.Allows(a, "", "1.2.3", nil, true) || (&List{}).Allows(a, "", "1.2.3", nil, true) || none.Len() != 0 {
		t.Error("no list allows a chart")
	}
	// Several lines for one address are alternatives.
	two := list(t, a+" >=0.5.2 <=0.5.2", "", "# a remark", a+" >=0.6.0 <=0.6.0")
	for v, want := range map[string]bool{"0.5.2": true, "0.5.9": false, "0.6.0": true} {
		if got := two.Allows(a, "", v, nil, true); got != want {
			t.Errorf("%s: %v, want %v", v, got, want)
		}
	}
	if two.Len() != 2 {
		t.Errorf("Len = %d, want 2", two.Len())
	}
}

// upTo9 ends an entry at 9.0.0.
const upTo9 = " <=9.0.0"

func TestParseLeavesOutWhatItCannotRead(t *testing.T) {
	for _, bad := range []string{
		"oci://ghcr.io/example/charts/*", "ghcr.io/example/charts/web", "https://example.test/charts/web", "oci://ghcr.io", "oci://ghcr.io/",
		"oci://ghcr.io/example/charts/web:1.2.3", "oci://user:" + planted + "@ghcr.io/example/charts/web", "oci://ghcr.io/example/charts/web 1.2.3",
		"oci://ghcr.io/example/charts/web >=1.2", "oci://ghcr.io/example/charts/web >=1.x.0", "oci://ghcr.io/example/charts/web >= 1.2.0",
		"oci://ghcr.io/example/charts/web values-without-templates <=1.2.0", "oci://ghcr.io/example/charts/web <=1.2.0 values-without-templats",
		// an entry ends at a version somebody has read
		"oci://ghcr.io/example/charts/web", "oci://ghcr.io/example/charts/web values-without-templates", "oci://ghcr.io/example/charts/web >=1.2.0",
		"oci://ghcr.io/example/charts/web >1.2.0 >=1.3.0 values-without-templates",
	} {
		l, errs := Parse([]string{"oci://ghcr.io/example/charts/good <=9.0.0", bad})
		if len(errs) != 1 || l.Len() != 1 {
			t.Errorf("%q: %d errors, %d entries, want 1 and 1", bad, len(errs), l.Len())
			continue
		}
		if s := errs[0].Error(); !strings.HasPrefix(s, "line 2: ") || strings.Contains(s, planted) {
			t.Errorf("%q: error %q", bad, s)
		}
		if !l.Allows("oci://ghcr.io/example/charts/good", "", "1.0.0", nil, true) {
			t.Errorf("%q: the good line does not count any more", bad)
		}
	}
	many := make([]string, maxEntries+1)
	for i := range many {
		many[i] = fmt.Sprintf("oci://ghcr.io/example/charts/c%d <=9.0.0", i)
	}
	if l, errs := Parse(many); l.Len() != 0 || len(errs) != 1 || l.Allows("oci://ghcr.io/example/charts/c1", "", "1.0.0", nil, true) {
		t.Error("a list that is too long still counts")
	}
	if l, errs := Parse(many[:maxEntries]); l.Len() != maxEntries || len(errs) != 0 {
		t.Error("the longest allowed list does not count")
	}
}

func TestFromFile(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"", filepath.Join(dir, "missing")} {
		if l, errs := FromFile(p); l.Len() != 0 || len(errs) != 0 {
			t.Errorf("%q: %d entries, %v", p, l.Len(), errs)
		}
	}
	if l, errs := FromFile(dir); l.Len() != 0 || len(errs) != 1 || strings.Contains(errs[0].Error(), dir) {
		t.Errorf("a folder: %d entries, %v", l.Len(), errs)
	}
	p := filepath.Join(dir, "list")
	for i, text := range []string{"oci://ghcr.io/example/charts/web >=1.0.0 <=9.0.0\n", "# nothing\n"} {
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if l, errs := FromFile(p); l.Len() != 1-i || len(errs) != 0 {
			t.Errorf("after write %d: %d entries, %v", i, l.Len(), errs)
		}
	}
}

// render returns the error of helm's own engine for one template.
func render(t *testing.T, tmpl string, values map[string]any, more ...*chart.File) error {
	t.Helper()
	c := &chart.Chart{Metadata: &chart.Metadata{Name: "web", Version: "1.0.0", APIVersion: "v2"}, Templates: append([]*chart.File{{Name: "templates/x.yaml", Data: []byte(tmpl)}}, more...)}
	v, err := chartutil.ToRenderValues(c, values, chartutil.ReleaseOptions{Name: "r", Namespace: "n"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = engine.Engine{}.Render(c, v)
	if err == nil {
		t.Fatal("premise: the template rendered")
	}
	return err
}

func TestSentenceFromHelmsOwnErrors(t *testing.T) {
	v := map[string]any{"a": planted, "t": "{{ fail \"" + planted + "\" }}", "bad": "{{ " + planted}
	helper := &chart.File{Name: "templates/_h.tpl", Data: []byte(`{{- define "check" }}{{ fail "from a helper" }}{{ end }}`)}
	for _, tc := range []struct {
		name, tmpl, want, line string
	}{
		{"fail", "a: b\n{{ fail \"choose a size: small or large\" }}", "choose a size: small or large", "2"},
		{"required", `{{ required "a name is needed" .Values.none }}`, "a name is needed", "1"},
		{"fail in a helper", `{{ include "check" . }}`, "from a helper", "1"},
		{"several lines", `{{ fail "one\ntwo" }}`, "one\ntwo", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// As plumbing hands it over, and once more wrapped.
			err := fmt.Errorf("install: %w", fmt.Errorf("%w: %w", errors.New("the chart's templates failed on these values"), render(t, tc.tmpl, v, helper)))
			s, file, line, ok := Sentence(err)
			if !ok || s != tc.want || file != "web/templates/x.yaml" || line != tc.line {
				t.Errorf("Sentence = %q, %q, %q, %v", s, file, line, ok)
			}
		})
	}
	// None of these is an author's sentence.
	for name, tmpl := range map[string]string{
		"a parser":             `{{ (mustFromJson .Values.a).x }}`,
		"a value of the wrong": `{{ index .Values.a "x" }}`,
		"tpl cannot parse":     `{{ tpl .Values.bad . }}`,
	} {
		t.Run(name, func(t *testing.T) {
			err := render(t, tmpl, v)
			if s, _, _, ok := Sentence(err); ok {
				t.Errorf("Sentence = %q", s)
			}
		})
	}
	t.Run("the words inside another error's text", func(t *testing.T) {
		for _, err := range []error{
			fmt.Errorf("Invalid value: %q", "execution error at (web/templates/x.yaml:1:2): "+planted),
			errors.New("values: execution error at (web/templates/x.yaml:1:2): " + planted),
			errors.New("execution error at (web/templates/x.yaml): " + planted), nil,
		} {
			if s, _, _, ok := Sentence(err); ok {
				t.Errorf("%v: Sentence = %q", err, s)
			}
		}
	})
	t.Run("a sentence without end is cut", func(t *testing.T) {
		s, _, _, ok := Sentence(render(t, `{{ fail (repeat 5000 "ä") }}`, v))
		if !ok || len(s) > maxSentence+4 || !strings.HasSuffix(s, " ...") || strings.ContainsRune(s, '\uFFFD') {
			t.Errorf("%d bytes, ok %v", len(s), ok)
		}
	})
}

// What makes the word values-without-templates necessary: tpl runs a value as a template, and its fail is an
// author's sentence like any other to helm.
func TestTplOfAValueLooksLikeAnAuthorsSentence(t *testing.T) {
	values := map[string]any{"t": "{{ fail \"" + planted + "\" }}"}
	s, _, _, ok := Sentence(render(t, `{{ tpl .Values.t . }}`, values))
	if !ok || !strings.Contains(s, planted) {
		t.Skipf("helm no longer hands it over like that (%q, %v)", s, ok)
	}
	const a = "oci://ghcr.io/example/charts/web"
	if list(t, a+upTo9+" values-without-templates").Allows(a, "", "1.0.0", values, true) {
		t.Error("the sentence of a value would be shown")
	}
}

// The chart-inspector and the composition-dynamic-controller are separate modules and both need this package.
func TestBothCopiesAreEqual(t *testing.T) {
	const pkg = "internal/checkedcharts"
	for _, f := range []string{"checkedcharts.go", "checkedcharts_test.go"} {
		var first []byte
		for _, m := range []string{"chart-inspector", "composition-dynamic-controller"} {
			b, err := os.ReadFile(filepath.Join("..", "..", "..", m, pkg, f))
			if err != nil {
				t.Fatal(err)
			}
			if first == nil {
				first = b
			} else if !bytes.Equal(first, b) {
				t.Errorf("%s differs between the two modules: change both", f)
			}
		}
	}
}

// The lines helm 3.22.2 writes with an error in them (pkg/action, pkg/kube), and those without one.
func TestHelmsOwnLogRepeatsNoValue(t *testing.T) {
	refused := fmt.Errorf("cannot patch %q: %w", "web", errors.New(`Deployment.apps "web" is invalid: spec.replicas: Invalid value: "`+planted+`": must be an integer`))
	for _, tc := range []struct {
		format string
		args   []interface{}
		keeps  string
	}{
		{"error updating the resource %q:\n\t %v", []interface{}{"web", refused}, `error updating the resource "web"`},
		{"warning: %s", []interface{}{fmt.Sprintf("Upgrade %q failed: %s", "web", refused)}, "warning: "},
		{refused.Error(), nil, "helm"},
		{planted + ": not a line of helm's", nil, "helm"},
		{"uninstall: Failed to delete release: %s", []interface{}{[]error{refused}}, "uninstall: Failed to delete release: "},
	} {
		got := HelmLine(tc.format, tc.args...)
		if strings.Contains(got, planted) || !strings.Contains(got, tc.keeps) {
			t.Errorf("%q\n got %q\nwant it to hold %q and not the value", tc.format, got, tc.keeps)
		}
	}
	for want, got := range map[string]string{
		"creating upgraded release for web":                    HelmLine("creating upgraded release for %s", "web"),
		"rolling back web (current: v3, target: v2)":           HelmLine("rolling back %s (current: v%d, target: v%d)", "web", 3, 2),
		"Resource cleanup complete":                            HelmLine("Resource cleanup complete"),
		`Deleting resource "web-0" in namespace "default"`:     HelmLine("Deleting resource %q in namespace %q", "web-0", "default"),
		"beginning wait for 3 resources with timeout of 15m0s": HelmLine("beginning wait for %d resources with timeout of %v", 3, 15*time.Minute),
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
