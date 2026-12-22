package compositiondefinitions

// #983: `crdcheck` lists the schema defaults that do not reach the CRD with the function that fills
// status.schemaDefaults, so on the same chart the two lists are the same list: the status is the first
// 10 of crdcheck's, with the rest counted in dropped. The same for the warnings: ParentDefaulted comes
// from one place, so crdcheck and the controller print the same ones.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	chartpkg "github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/core-provider/internal/tools/chart/chartfs"
	"github.com/krateo-platformops/core-provider/internal/tools/crdcheck"
)

func parityChart(t *testing.T, nDefaults int, values string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "paritychart")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var props []string
	for i := 0; i < nDefaults; i++ {
		props = append(props, fmt.Sprintf(`"p%02d":{"type":"string","default":"d"}`, i))
	}
	props = append(props,
		`"changed":{"type":"boolean","default":false}`,
		`"absentParent":{"type":"object","properties":{"inner":{"type":"string","default":"schema"}}}`)
	files := map[string]string{
		"Chart.yaml":         "apiVersion: v2\nname: paritychart\nversion: 0.1.0\ntype: application\n",
		"values.schema.json": `{"type":"object","properties":{` + strings.Join(props, ",") + `}}`,
	}
	if values != "" {
		files["values.yaml"] = values
	}
	for n, b := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCrdcheckSchemaDefaultsAreTheStatusList(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	t.Attr("okf-feature", "schema-defaults-from-values")
	for name, tc := range map[string]struct {
		n      int
		values string
	}{
		"few (all fit in the status)":        {3, "changed: true\n"},
		"many (the status cuts at 10)":       {14, "changed: true\n"},
		"no values.yaml":                     {12, ""},
		"values.yaml with a value that fits": {2, "p00: d\nchanged: false\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := parityChart(t, tc.n, tc.values)

			// The controller's side, read the way Observe reads a chart.
			pkg, err := chartfs.FromReader(bytes.NewReader(tgzFromDir(t, dir)), "x")
			if err != nil {
				t.Fatal(err)
			}
			gvk, err := chartfs.GroupVersionKind(pkg)
			if err != nil {
				t.Fatal(err)
			}
			spec, err := chartpkg.SpecSchema(pkg.FS(), pkg.RootDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			g, invalid, err := generatedFromChart(spec, gvk)
			if err != nil {
				t.Fatal(err)
			}
			_, status := schemaDefaultsCondition(spec, invalid)
			if status == nil {
				t.Fatal("the chart has differences and the status has none")
			}

			res, _ := crdcheck.CheckCRD(context.Background(), dir, "")
			if res.ExitCode != crdcheck.ExitOK {
				t.Fatalf("%+v", res)
			}
			full := res.SchemaDefaults
			if full.Dropped != 0 {
				t.Errorf("crdcheck cut its list: dropped = %d", full.Dropped)
			}
			if len(full.Differ) != status.Dropped+len(status.Differ) {
				t.Fatalf("crdcheck lists %d, the status %d + %d dropped", len(full.Differ), len(status.Differ), status.Dropped)
			}
			for i, want := range status.Differ {
				a, _ := json.Marshal(full.Differ[i])
				b, _ := json.Marshal(want)
				if !bytes.Equal(a, b) {
					t.Errorf("entry %d: crdcheck %s, status %s", i, a, b)
				}
			}
			if tc.n > 10 && status.Dropped == 0 {
				t.Errorf("the status was expected to cut the list")
			}

			// The warnings come from the same place: the same list, none for the absent parent.
			var got, want []string
			for _, w := range res.Warnings {
				got = append(got, w.Kind+" "+w.Path)
			}
			for _, w := range g.Warnings {
				want = append(want, string(w.Kind)+" "+w.Path)
			}
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("warnings: crdcheck %v, controller %v", got, want)
			}
			for _, w := range got {
				if strings.Contains(w, "ParentDefaulted") {
					t.Errorf("a ParentDefaulted warning for an object with no default {} in the final CRD: %v", got)
				}
			}
		})
	}
}

// Aligned: the controller's status is absent and crdcheck's list is empty.
func TestCrdcheckSchemaDefaultsAlignedMatchesAbsentStatus(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	dir := filepath.Join(t.TempDir(), "alignedchart")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for n, b := range map[string]string{
		"Chart.yaml":         "apiVersion: v2\nname: alignedchart\nversion: 0.1.0\ntype: application\n",
		"values.schema.json": `{"type":"object","properties":{"a":{"type":"string","default":"x"}}}`,
		"values.yaml":        "a: x\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pkg, err := chartfs.FromReader(bytes.NewReader(tgzFromDir(t, dir)), "x")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := chartpkg.SpecSchema(pkg.FS(), pkg.RootDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	_, status := schemaDefaultsCondition(spec, nil)
	res, _ := crdcheck.CheckCRD(context.Background(), dir, "")
	if status != nil || res.SchemaDefaults == nil || len(res.SchemaDefaults.Differ) != 0 {
		t.Fatalf("status %v, crdcheck %+v", status, res.SchemaDefaults)
	}

}

// A chart with no values.schema.json: the controller infers one from values.yaml when the definition opts
// in; crdcheck never infers (the controller refuses the chart without the opt-in), so it is an input error
// whose schemaDefaults is present and empty. The inferred schema's own defaults are values.yaml's, so the
// controller's list for it is empty too: neither side invents a difference.
func TestCrdcheckSchemaDefaultsWithoutASchema(t *testing.T) {
	t.Attr("okf-feature", "crdcheck")
	dir := filepath.Join(t.TempDir(), "inferredchart")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for n, b := range map[string]string{
		"Chart.yaml":  "apiVersion: v2\nname: inferredchart\nversion: 0.1.0\ntype: application\n",
		"values.yaml": "replicas: 2\nname: web\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, _ := crdcheck.CheckCRD(context.Background(), dir, "")
	if res.ExitCode != crdcheck.ExitUsage || res.SchemaDefaults == nil || len(res.SchemaDefaults.Differ) != 0 {
		t.Fatalf("%+v", res)
	}
	pkg, err := chartfs.FromReader(bytes.NewReader(tgzFromDir(t, dir)), "x")
	if err != nil {
		t.Fatal(err)
	}
	gvk, err := chartfs.GroupVersionKind(pkg)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := chartpkg.SpecSchema(pkg.FS(), pkg.RootDir(), true)
	if err != nil || spec.Source != chartpkg.SchemaInferred {
		t.Fatalf("source %v, err %v", spec.Source, err)
	}
	_, invalid, err := generatedFromChart(spec, gvk)
	if err != nil {
		t.Fatal(err)
	}
	if _, status := schemaDefaultsCondition(spec, invalid); status != nil {
		t.Errorf("an inferred schema reports differences: %+v", status)
	}
}
