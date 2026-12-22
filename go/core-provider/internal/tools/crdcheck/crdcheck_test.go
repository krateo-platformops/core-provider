package crdcheck

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type (
	chartSpec = chart.SpecSchemaResult
	gvkT      = schema.GroupVersionKind
	genT      = crdutils.Generated
	diffT     = crdutils.DefaultDifference
)

// run executes the subcommand and returns its exit code and both streams.
func run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := Main(args, &out, &errb, "test-version")
	return code, out.String(), errb.String()
}

func chartDir(name string) string { return filepath.Join("testdata", name) }

// (a) a valid chart: exit 0, the crdgen warnings and the CRD are listed.
func TestCrdcheck_ValidChart(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	code, out, _ := run(t, "--chart", chartDir("valid"))
	if code != ExitOK {
		t.Fatalf("exit = %d, out:\n%s", code, out)
	}
	for _, want := range []string{"okcharts.composition.krateo.io", "kind=StructureLoosened", "patternProperties unsupported", "cycle at #/definitions/node", "spec.tags"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// (b) an if/then under an unbounded map of unbounded arrays is over the apiserver's CEL cost budget.
func TestCrdcheck_OverBudgetChartFails(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	code, out, _ := run(t, "--chart", chartDir("unbounded"))
	if code != ExitInvalid {
		t.Fatalf("exit = %d, want %d; out:\n%s", code, ExitInvalid, out)
	}
	if !strings.Contains(out, "estimated rule cost exceeds budget") {
		t.Errorf("the apiserver's cost refusal is not printed verbatim:\n%s", out)
	}
}

// (c) the same chart with maxItems / maxProperties / maxLength passes.
func TestCrdcheck_BoundedChartPasses(t *testing.T) {
	code, out, _ := run(t, "--chart", chartDir("bounded"))
	if code != ExitOK {
		t.Fatalf("exit = %d, out:\n%s", code, out)
	}
	if !strings.Contains(out, "conditional constraint (then)") {
		t.Errorf("the generated rule is not listed:\n%s", out)
	}
}

// (d) no values.schema.json is an input error, not a validation failure.
func TestCrdcheck_MissingSchemaIsUsageError(t *testing.T) {
	code, out, _ := run(t, "--chart", chartDir("noschema"))
	if code != ExitUsage {
		t.Fatalf("exit = %d, want %d; out:\n%s", code, ExitUsage, out)
	}
	if !strings.Contains(out, "values.schema.json") {
		t.Errorf("the error does not name the missing file:\n%s", out)
	}
}

// The shape that failed on a cluster (backup-copy, 1.9x): an array with no maxItems whose items hold
// nested objects with an if/then, strings without maxLength.
func TestCrdcheck_BackupCopyShape(t *testing.T) {
	code, out, _ := run(t, "--chart", chartDir("backupcopy-unbounded"))
	if code != ExitInvalid || !strings.Contains(out, "estimated rule cost exceeds budget") {
		t.Errorf("unbounded: exit %d, want %d with the cost refusal:\n%s", code, ExitInvalid, out)
	}
	code, out, _ = run(t, "--chart", chartDir("backupcopy-bounded"))
	if code != ExitOK {
		t.Errorf("bounded: exit %d, want 0:\n%s", code, out)
	}
}

func TestCrdcheck_UsageErrors(t *testing.T) {
	for name, args := range map[string][]string{
		"no chart":       {},
		"bad output":     {"--chart", chartDir("valid"), "--output", "yaml"},
		"extra arg":      {"--chart", chartDir("valid"), "stray"},
		"unknown flag":   {"--nope"},
		"missing path":   {"--chart", chartDir("does-not-exist")},
		"not an archive": {"--chart", filepath.Join(chartDir("valid"), "Chart.yaml")},
	} {
		if code, _, _ := run(t, args...); code != ExitUsage {
			t.Errorf("%s: exit = %d, want %d", name, code, ExitUsage)
		}
	}
	if code, _, _ := run(t, "--help"); code != ExitOK {
		t.Errorf("--help exit = %d", code)
	}
}

// tgzOf packs a chart directory the way `helm package` does: one root directory in the archive.
func tgzOf(t *testing.T, dir string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	root := filepath.Base(dir)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		name := root
		if rel != "." {
			name = root + "/" + filepath.ToSlash(rel)
		}
		if d.IsDir() {
			return tw.WriteHeader(&tar.Header{Name: name + "/", Typeflag: tar.TypeDir, Mode: 0o755})
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(b))}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	out := filepath.Join(t.TempDir(), root+"-0.1.0.tgz")
	if err := os.WriteFile(out, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return out
}

// A local .tgz works with no network: the same verdicts as the unpacked directory.
func TestCrdcheck_LocalTgzNeedsNoNetwork(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	// A getter reaching for the network would fail on this proxy; a local read never dials.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	for chart, want := range map[string]int{"valid": ExitOK, "bounded": ExitOK, "unbounded": ExitInvalid, "noschema": ExitUsage} {
		dirCode, dirOut, _ := run(t, "--chart", chartDir(chart))
		tgzCode, tgzOut, _ := run(t, "--chart", tgzOf(t, chartDir(chart)))
		if dirCode != want || tgzCode != want {
			t.Errorf("%s: dir exit %d, tgz exit %d, want %d\n%s", chart, dirCode, tgzCode, want, tgzOut)
		}
		if want != ExitUsage && dirOut != tgzOut {
			t.Errorf("%s: the .tgz and the directory print different results:\n--dir--\n%s\n--tgz--\n%s", chart, dirOut, tgzOut)
		}
	}
}

// --output json: ONE object on stdout, nothing else; logs and usage go to stderr.
func TestCrdcheck_JSON(t *testing.T) {
	code, out, errOut := run(t, "--chart", tgzOf(t, chartDir("valid")), "--output", "json")
	if code != ExitOK {
		t.Fatalf("exit = %d: %s %s", code, out, errOut)
	}
	var got struct {
		CoreProviderVersion string
		Definition          struct {
			Applied      bool
			StatusFields int
		}
		CRD            string `json:"crd"`
		GVK            struct{ Group, Version, Kind string }
		Warnings       []struct{ Path, Kind, Message string }
		Rules          []struct{ Path, Rule, Message string }
		SchemaDefaults struct {
			Differ []struct {
				Path, Kind     string
				Schema, Values any
			}
			Dropped int
		} `json:"schemaDefaults"`
		Error string
	}
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, out)
	}
	if dec.More() {
		t.Errorf("more than one JSON value on stdout:\n%s", out)
	}
	if got.CRD != "okcharts.composition.krateo.io" || got.GVK.Group != "composition.krateo.io" || got.GVK.Version != "v0-1-0" || got.GVK.Kind != "Okchart" {
		t.Errorf("crd/gvk = %+v", got)
	}
	if len(got.Warnings) != 2 || got.Warnings[0].Path == "" || got.Warnings[0].Kind == "" || got.Warnings[0].Message == "" || got.Error != "" {
		t.Errorf("warnings/error = %+v", got)
	}

	code, out, _ = run(t, "--chart", chartDir("bounded"), "--output", "json")
	if code != ExitOK || !strings.Contains(out, `"rules": [`) || !strings.Contains(out, `"rule": "!(has(self.op)`) {
		t.Errorf("rules are not listed (exit %d):\n%s", code, out)
	}

	code, out, _ = run(t, "--chart", chartDir("unbounded"), "--output", "json")
	var failed struct{ Error string }
	if err := json.Unmarshal([]byte(out), &failed); err != nil || code != ExitInvalid || !strings.Contains(failed.Error, "estimated rule cost exceeds budget") {
		t.Errorf("failure json (exit %d, err %v):\n%s", code, err, out)
	}
	code, out, _ = run(t, "--chart", chartDir("noschema"), "--output", "json")
	if err := json.Unmarshal([]byte(out), &failed); err != nil || code != ExitUsage || failed.Error == "" {
		t.Errorf("usage-error json (exit %d, err %v):\n%s", code, err, out)
	}
}

// crdcheck reaches the CRD through the controller's chart-to-CRD function and no other.
func TestCrdcheck_UsesTheControllersFunction(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	orig := Generate
	t.Cleanup(func() { Generate = orig })
	called := 0
	Generate = func(spec chartSpec, gvk gvkT) (genT, []diffT, error) {
		called++
		return orig(spec, gvk)
	}
	if code, _, _ := run(t, "--chart", chartDir("valid")); code != ExitOK || called != 1 {
		t.Errorf("exit %d, generator calls %d", code, called)
	}
}

func defn(name string) string { return filepath.Join("testdata", "definitions", name+".yaml") }

// --definition: the statusDataTemplate entries are injected and counted; always reported.
func TestCrdcheck_DefinitionApplied(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	code, out, _ := run(t, "--chart", chartDir("bounded"), "--definition", defn("ok"), "--output", "json")
	var got struct {
		CoreProviderVersion string
		Definition          struct {
			Applied      bool
			StatusFields int
		}
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != ExitOK {
		t.Fatalf("exit %d, %v:\n%s", code, err, out)
	}
	if !got.Definition.Applied || got.Definition.StatusFields != 2 || got.CoreProviderVersion != "test-version" {
		t.Errorf("got %+v, want applied=true statusFields=2", got)
	}
	// Without --definition: present, false and 0.
	_, out, _ = run(t, "--chart", chartDir("bounded"), "--output", "json")
	if !strings.Contains(out, `"definition": {`) || !strings.Contains(out, `"applied": false`) || !strings.Contains(out, `"statusFields": 0`) {
		t.Errorf("definition field missing without --definition:\n%s", out)
	}
	_, out, _ = run(t, "--chart", chartDir("bounded"), "--definition", defn("ok"))
	if !strings.Contains(out, "definition: applied=true statusFields=2") || !strings.Contains(out, "core-provider: test-version") {
		t.Errorf("text header:\n%s", out)
	}
}

// A CEL rule in a statusDataTemplate schema counts toward the CRD's cost: unbounded fails, bounded passes.
func TestCrdcheck_StatusRuleCost(t *testing.T) {
	code, out, _ := run(t, "--chart", chartDir("bounded"), "--definition", defn("expensive"))
	if code != ExitInvalid || !strings.Contains(out, "estimated rule cost exceeds budget") || !strings.Contains(out, "properties[status]") {
		t.Errorf("unbounded: exit %d:\n%s", code, out)
	}
	if code, out, _ := run(t, "--chart", chartDir("bounded"), "--definition", defn("boundedrule")); code != ExitOK {
		t.Errorf("bounded: exit %d:\n%s", code, out)
	}
	// The same chart without the definition has no status fields to cost.
	if code, _, _ := run(t, "--chart", chartDir("bounded")); code != ExitOK {
		t.Errorf("no definition: exit %d", code)
	}
}

// The definition must name the chart it is checked with; nothing passes silently.
func TestCrdcheck_DefinitionMustMatchChart(t *testing.T) {
	for name, tc := range map[string]struct {
		file string
		code int
		msg  string
	}{
		"match":            {"ok", ExitOK, ""},
		"match by repo":    {"repo-name", ExitOK, ""},
		"match by tgz url": {"tgz", ExitOK, ""},
		"version mismatch": {"version-mismatch", ExitUsage, `"9.9.9"`},
		"name mismatch":    {"name-mismatch", ExitUsage, `"otherchart"`},
		"no version":       {"no-version", ExitUsage, "cannot verify"},
		"wrong kind":       {"wrong-kind", ExitUsage, "not a CompositionDefinition"},
		"unparsable":       {"unparsable", ExitUsage, "does not parse"},
		"missing file":     {"absent", ExitUsage, "--definition"},
	} {
		code, out, _ := run(t, "--chart", chartDir("bounded"), "--definition", defn(tc.file))
		if code != tc.code || !strings.Contains(out, tc.msg) {
			t.Errorf("%s: exit %d, want %d, want %q in:\n%s", name, code, tc.code, tc.msg, out)
		}
	}
	// Both sides are named.
	_, out, _ := run(t, "--chart", chartDir("bounded"), "--definition", defn("version-mismatch"))
	if !strings.Contains(out, `"0.1.0"`) {
		t.Errorf("the chart's version is not named:\n%s", out)
	}
	_, out, _ = run(t, "--chart", chartDir("bounded"), "--definition", defn("name-mismatch"))
	if !strings.Contains(out, `"boundedchart"`) {
		t.Errorf("the chart's name is not named:\n%s", out)
	}
}
