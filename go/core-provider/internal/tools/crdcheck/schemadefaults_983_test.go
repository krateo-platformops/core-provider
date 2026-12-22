package crdcheck

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
)

// writeChart writes a chart with the given values.schema.json and values.yaml ("" writes no
// values.yaml, "-" no schema).
func writeChart(t *testing.T, schemaJSON, valuesYAML string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "defaultschart")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	put := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("Chart.yaml", "apiVersion: v2\nname: defaultschart\nversion: 0.1.0\ntype: application\n")
	if schemaJSON != "-" {
		put("values.schema.json", schemaJSON)
	}
	if valuesYAML != "" {
		put("values.yaml", valuesYAML)
	}
	return dir
}

type jsonOut struct {
	Warnings       []Warning                      `json:"warnings"`
	SchemaDefaults *v1alpha1.SchemaDefaultsStatus `json:"schemaDefaults"`
}

func runJSON(t *testing.T, dir string) (int, jsonOut, string) {
	t.Helper()
	code, out, errOut := run(t, "--chart", dir, "--output", "json")
	var j jsonOut
	if err := json.Unmarshal([]byte(out), &j); err != nil {
		t.Fatalf("not JSON: %v\n%s\n%s", err, out, errOut)
	}
	return code, j, out
}

const defaultsSchema = `{"type":"object","properties":{
 "dropped":{"type":"string","default":"schema"},
 "replaced":{"type":"boolean","default":false},
 "equal":{"type":"integer","default":3},
 "rules":{"type":"array","items":{"type":"object","properties":{"verb":{"type":"string","default":"get"}}}},
 "plain":{"type":"string"}}}`

const defaultsValues = "replaced: true\nequal: 3.0\nplain: x\n"

func byPath(j jsonOut) map[string]v1alpha1.SchemaDefaultDifference {
	m := map[string]v1alpha1.SchemaDefaultDifference{}
	for _, d := range j.SchemaDefaults.Differ {
		m[d.Path] = d
	}
	return m
}

// Dropped, replaced, equal (not reported) and a default inside `items`; the exit code stays 0.
func TestCrdcheck_SchemaDefaults_DroppedReplacedEqualItems(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	t.Attr("okf-feature", "schema-defaults-from-values")
	dir := writeChart(t, defaultsSchema, defaultsValues)
	code, j, raw := runJSON(t, dir)
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0 (a warning only):\n%s", code, raw)
	}
	got := byPath(j)
	if len(got) != 3 {
		t.Fatalf("want dropped, replaced and rules[].verb only, got %v\n%s", got, raw)
	}
	if d := got["dropped"]; d.Kind != v1alpha1.SchemaDefaultWithoutValuesKey || string(d.Schema.Raw) != `"schema"` || d.Values != nil {
		t.Errorf("dropped = %+v", d)
	}
	if d := got["replaced"]; d.Kind != v1alpha1.SchemaDefaultValueDiffers || string(d.Schema.Raw) != "false" || string(d.Values.Raw) != "true" {
		t.Errorf("replaced = %+v", d)
	}
	if d := got["rules[].verb"]; d.Kind != v1alpha1.SchemaDefaultWithoutValuesKey {
		t.Errorf("items default = %+v", d)
	}
	if _, ok := got["equal"]; ok {
		t.Error("an equal default (3 and 3.0) is reported")
	}
	if j.SchemaDefaults.Dropped != 0 {
		t.Errorf("dropped = %d, the list is not capped", j.SchemaDefaults.Dropped)
	}

	_, text, _ := run(t, "--chart", dir)
	for _, want := range []string{
		"2 schema defaults do not reach the CRD (values.yaml has no such key):",
		"  dropped (schema default \"schema\")",
		"  rules[].verb",
		"1 schema defaults are replaced in the CRD by the value in values.yaml:",
		"  replaced: schema=false values.yaml=true",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "equal") {
		t.Errorf("text names the equal default:\n%s", text)
	}
}

// Nothing differs: nothing printed, the JSON object is present and empty.
func TestCrdcheck_SchemaDefaults_AlignedChartSaysNothing(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	dir := writeChart(t, `{"type":"object","properties":{"a":{"type":"string","default":"x"}}}`, "a: x\n")
	code, j, raw := runJSON(t, dir)
	if code != ExitOK || len(j.SchemaDefaults.Differ) != 0 || !strings.Contains(raw, `"differ": []`) {
		t.Fatalf("exit %d, %s", code, raw)
	}
	_, text, _ := run(t, "--chart", dir)
	if strings.Contains(text, "schema defaults") {
		t.Errorf("text reports a difference:\n%s", text)
	}
}

// A values.yaml value the CRD schema refuses is listed with its own kind.
func TestCrdcheck_SchemaDefaults_InvalidValue(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	dir := writeChart(t, `{"type":"object","properties":{"count":{"type":"integer","default":1}}}`, "count: notanumber\n")
	code, j, raw := runJSON(t, dir)
	if code != ExitOK {
		t.Fatalf("exit %d\n%s", code, raw)
	}
	if d := byPath(j)["count"]; d.Kind != v1alpha1.SchemaDefaultValuesInvalid || string(d.Values.Raw) != `"notanumber"` {
		t.Errorf("count = %+v\n%s", d, raw)
	}
	_, text, _ := run(t, "--chart", dir)
	// Exact: the path is listed once, under the refused heading, never as "replaced".
	const want = "1 values.yaml values are refused by the CRD schema, so the CRD has no default for them:\n" +
		"  count: schema=1 values.yaml=\"notanumber\"\n"
	if !strings.Contains(text, want) || strings.Contains(text, "replaced") || strings.Count(text, "count") != 1 {
		t.Errorf("text:\n%s", text)
	}
	if strings.Contains(text, "do not reach the CRD") {
		t.Errorf("a path with a values.yaml key is listed as dropped:\n%s", text)
	}
}

// The list is complete, not cut at the status's 10.
func TestCrdcheck_SchemaDefaults_ListIsNotCapped(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	var props []string
	for i := 0; i < 25; i++ {
		props = append(props, fmt.Sprintf(`"p%02d":{"type":"string","default":"d"}`, i))
	}
	dir := writeChart(t, `{"type":"object","properties":{`+strings.Join(props, ",")+`}}`, "other: 1\n")
	_, j, _ := runJSON(t, dir)
	if len(j.SchemaDefaults.Differ) != 25 || j.SchemaDefaults.Dropped != 0 {
		t.Fatalf("listed %d, dropped %d; want 25 and 0", len(j.SchemaDefaults.Differ), j.SchemaDefaults.Dropped)
	}
	_, text, _ := run(t, "--chart", dir)
	if !strings.Contains(text, "25 schema defaults do not reach the CRD") || !strings.Contains(text, "  p24 ") {
		t.Errorf("text is cut:\n%s", text)
	}
}

// A chart without a values.yaml: helm has no defaults either, so every schema default is dropped.
func TestCrdcheck_SchemaDefaults_NoValuesYaml(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	dir := writeChart(t, `{"type":"object","properties":{"a":{"type":"string","default":"x"},"b":{"type":"string"}}}`, "")
	code, j, raw := runJSON(t, dir)
	if code != ExitOK || len(j.SchemaDefaults.Differ) != 1 || j.SchemaDefaults.Differ[0].Kind != v1alpha1.SchemaDefaultWithoutValuesKey {
		t.Fatalf("exit %d\n%s", code, raw)
	}
}

// A chart without a values.schema.json is not inferred by crdcheck (the controller refuses it too): an
// input error, with the object present and empty, and nothing claimed about defaults.
func TestCrdcheck_SchemaDefaults_NoSchema(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	dir := writeChart(t, "-", "a: x\n")
	code, j, raw := runJSON(t, dir)
	if code != ExitUsage || j.SchemaDefaults == nil || len(j.SchemaDefaults.Differ) != 0 {
		t.Fatalf("exit %d\n%s", code, raw)
	}
	if _, text, _ := run(t, "--chart", dir); strings.Contains(text, "schema defaults") {
		t.Errorf("text claims a defaults result:\n%s", text)
	}
}

func parentDefaulted(j jsonOut) []string {
	var out []string
	for _, w := range j.Warnings {
		if w.Kind == "ParentDefaulted" {
			out = append(out, w.Path)
		}
	}
	return out
}

// ParentDefaulted is reported only for an object that still has `default: {}` in the final CRD.
func TestCrdcheck_ParentDefaulted_OnlyWhenTheDefaultSurvives(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	const sch = `{"type":"object","properties":{
 "parentAbsent":{"type":"object","properties":{"ex":{"type":"string","default":"schema"}}},
 "parentPresent":{"type":"object","properties":{"why":{"type":"string","default":"schema"}}}}}`

	// parentAbsent is not in values.yaml: its nested default is removed, and so is its `default: {}`.
	_, j, raw := runJSON(t, writeChart(t, sch, "parentPresent:\n  why: fromvalues\n"))
	if got := parentDefaulted(j); len(got) != 1 || got[0] != "spec.parentPresent" {
		t.Errorf("ParentDefaulted = %v, want only spec.parentPresent\n%s", got, raw)
	}
	// With neither in values.yaml no `default: {}` survives anywhere.
	_, j, raw = runJSON(t, writeChart(t, sch, ""))
	if got := parentDefaulted(j); len(got) != 0 {
		t.Errorf("ParentDefaulted = %v, want none\n%s", got, raw)
	}
}
