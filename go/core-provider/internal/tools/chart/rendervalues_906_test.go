package chart

import (
	"strings"
	"testing"
)

// core-provider#906: the root chart's Chart.yaml annotation krateo.io/render-values names a file of
// the chart whose values are the user values of the offline render.

const rv906Schema = `{"type":"object","required":["instanceName"],"properties":{"instanceName":{"type":"string","minLength":2}}}`

const rv906Deploy = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Values.instanceName }}
spec:
  template:
    spec:
      containers:
      - name: c
        image: reg/app:{{ .Values.instanceName }}
`

func rv906Chart(annotation string, extra map[string]string) map[string]string {
	ch := "apiVersion: v2\nname: c\nversion: 1.2.3\n"
	if annotation != "" {
		ch += "annotations:\n  krateo.io/render-values: " + annotation + "\n"
	}
	m := map[string]string{
		"Chart.yaml":         ch,
		"values.yaml":        "{}\n",
		"values.schema.json": rv906Schema,
		"templates/d.yaml":   rv906Deploy,
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestRenderValues_906(t *testing.T) {
	ok := map[string]string{"ci/render-values.yaml": "instanceName: demo\n"}
	subIgnored := "apiVersion: v2\nname: sub\nversion: 0.1.0\nannotations:\n  krateo.io/render-values: ci/r.yaml\n"
	for name, tc := range map[string]struct {
		files      map[string]string
		unknown    string // substring of Unknown; "" means it renders
		image      string
		wantImages string
		wantValues string
	}{
		"no annotation, required input without default": {
			files: rv906Chart("", ok), unknown: "the chart's default values are not valid for it: ",
			wantImages: "defaults", wantValues: "default",
		},
		"annotation and a valid file": {
			files: rv906Chart("ci/render-values.yaml", ok), image: "reg/app:demo",
			wantImages: "defaults+render-values", wantValues: "default+render-values",
		},
		"annotation path is cleaned": {
			files: rv906Chart("./ci/../ci/render-values.yaml", ok), image: "reg/app:demo",
			wantImages: "defaults+render-values", wantValues: "default+render-values",
		},
		"missing file": {
			files: rv906Chart("ci/nope.yaml", ok), unknown: "krateo.io/render-values: the file \"ci/nope.yaml\" does not exist",
			wantImages: "defaults", wantValues: "default",
		},
		"absolute path": {
			files: rv906Chart("/etc/passwd", ok), unknown: "krateo.io/render-values: the path \"/etc/passwd\" must be a relative",
			wantImages: "defaults", wantValues: "default",
		},
		"dot-dot path": {
			files: rv906Chart("../x", ok), unknown: "krateo.io/render-values: the path \"../x\" must not contain",
			wantImages: "defaults", wantValues: "default",
		},
		"dot-dot after a directory": {
			files: rv906Chart("ci/../../x", ok), unknown: "must not contain",
			wantImages: "defaults", wantValues: "default",
		},
		"file is a YAML list": {
			files:      rv906Chart("ci/render-values.yaml", map[string]string{"ci/render-values.yaml": "- a\n- b\n"}),
			unknown:    "krateo.io/render-values: the file \"ci/render-values.yaml\" is not a YAML map",
			wantImages: "defaults", wantValues: "default",
		},
		"render values violate the schema": {
			files:   rv906Chart("ci/render-values.yaml", map[string]string{"ci/render-values.yaml": "instanceName: x\n"}),
			unknown: "the chart's default values with its render values (ci/render-values.yaml) are not valid for it: ", wantImages: "defaults", wantValues: "default+render-values",
		},
		"render values miss the required input": {
			files:   rv906Chart("ci/render-values.yaml", map[string]string{"ci/render-values.yaml": "other: 1\n"}),
			unknown: "the chart's default values with its render values (ci/render-values.yaml) are not valid for it: ", wantImages: "defaults", wantValues: "default+render-values",
		},
		"subchart annotation is ignored": {
			files: rv906Chart("", map[string]string{
				"charts/sub/Chart.yaml":                 subIgnored,
				"charts/sub/ci/r.yaml":                  "instanceName: demo\n",
				"charts/sub/templates/placeholder.yaml": "",
			}),
			unknown: "the chart's default values are not valid for it: ", wantImages: "defaults", wantValues: "default",
		},
		"root annotation ok, subchart annotation naming a missing file is not read": {
			files: rv906Chart("ci/render-values.yaml", map[string]string{
				"ci/render-values.yaml":                 "instanceName: demo\n",
				"charts/sub/Chart.yaml":                 subIgnored,
				"charts/sub/templates/placeholder.yaml": "",
			}),
			image: "reg/app:demo", wantImages: "defaults+render-values", wantValues: "default+render-values",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := Render(fixture(tc.files), "c")
			if tc.unknown != "" {
				if !strings.Contains(r.Contents.Unknown, tc.unknown) {
					t.Fatalf("contents unknown = %q, want %q", r.Contents.Unknown, tc.unknown)
				}
				if r.Images.Unknown != r.Contents.Unknown {
					t.Errorf("images unknown = %q", r.Images.Unknown)
				}
				if BuildChartImages(r.Images, "") != nil {
					t.Errorf("images recorded for an unknown render")
				}
			} else {
				if r.Contents.Unknown != "" {
					t.Fatalf("unknown = %q", r.Contents.Unknown)
				}
				if got := refs(r.Images); len(got) != 1 || got[0] != tc.image {
					t.Fatalf("images = %v, want %s", got, tc.image)
				}
				if got := kinds(r.Contents); got != "apps/v1/Deployment=1" {
					t.Errorf("kinds = %s", got)
				}
				ci := BuildChartImages(r.Images, "")
				if ci == nil || ci.RenderedWith != tc.wantImages {
					t.Errorf("chartImages = %+v, want renderedWith %s", ci, tc.wantImages)
				}
			}
			if r.Contents.Values != tc.wantValues {
				t.Errorf("contents.values = %q, want %q", r.Contents.Values, tc.wantValues)
			}
		})
	}
}

// No annotation: the render is what it was before #906, with "defaults" / "default".
func TestRenderValues_906_NoAnnotationUnchanged(t *testing.T) {
	r := Render(fixture(map[string]string{
		"values.yaml":      "tag: v1\n",
		"templates/d.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: d\nspec:\n  template:\n    spec:\n      containers:\n      - name: c\n        image: reg/app:{{ .Values.tag }}\n",
	}), "c")
	if r.Contents.Unknown != "" || r.Contents.Values != "default" || kinds(r.Contents) != "apps/v1/Deployment=1" {
		t.Fatalf("contents = %+v", r.Contents)
	}
	ci := BuildChartImages(r.Images, "")
	if ci == nil || ci.RenderedWith != "defaults" || len(ci.Images) != 1 || ci.Images[0].Ref != "reg/app:v1" {
		t.Fatalf("chartImages = %+v", ci)
	}
}

// Changing only the render values file changes the result: the cache key hashes every file, so a
// stale render is never served, and the values really reach the render.
func TestRenderValues_906_OnlyTheFileChanges(t *testing.T) {
	f1 := fixture(rv906Chart("ci/render-values.yaml", map[string]string{"ci/render-values.yaml": "instanceName: first\n"}))
	f2 := fixture(rv906Chart("ci/render-values.yaml", map[string]string{"ci/render-values.yaml": "instanceName: second\n"}))
	a, b := Render(f1, "c"), Render(f2, "c")
	ra, rb := refs(a.Images), refs(b.Images)
	if len(ra) != 1 || len(rb) != 1 || ra[0] != "reg/app:first" || rb[0] != "reg/app:second" {
		t.Fatalf("images %v then %v", ra, rb)
	}
	_, k1, _ := chartFiles(f1, "c")
	_, k2, _ := chartFiles(f2, "c")
	if k1 == k2 {
		t.Fatal("cache key unchanged by the render values file")
	}
}

// ProcessDependenciesWithMerge gets the render values, as helm install gives it the user values: a
// dependency's condition set in the render values file decides whether the subchart renders.
func TestRenderValues_906_DependencyConditionSeesRenderValues(t *testing.T) {
	files := map[string]string{
		"Chart.yaml":                   "apiVersion: v2\nname: c\nversion: 1.2.3\nannotations:\n  krateo.io/render-values: ci/rv.yaml\ndependencies:\n- name: sub\n  version: 0.1.0\n  condition: sub.enabled\n",
		"values.yaml":                  "sub:\n  enabled: false\n",
		"ci/rv.yaml":                   "sub:\n  enabled: true\n",
		"charts/sub/Chart.yaml":        "apiVersion: v2\nname: sub\nversion: 0.1.0\n",
		"charts/sub/templates/cm.yaml": cm("fromsub"),
	}
	r := Render(fixture(files), "c")
	if r.Contents.Unknown != "" || kinds(r.Contents) != "v1/ConfigMap=1" {
		t.Fatalf("with the annotation: %q %s", r.Contents.Unknown, kinds(r.Contents))
	}
	files["Chart.yaml"] = strings.Replace(files["Chart.yaml"], "annotations:\n  krateo.io/render-values: ci/rv.yaml\n", "", 1)
	r = Render(fixture(files), "c")
	if r.Contents.Unknown != "" || kinds(r.Contents) != "" {
		t.Fatalf("control without the annotation: %q %s", r.Contents.Unknown, kinds(r.Contents))
	}
}
