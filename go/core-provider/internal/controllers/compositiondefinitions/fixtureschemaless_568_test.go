package compositiondefinitions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/core-provider/internal/tools/chart/chartfs"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"github.com/krateo-platformops/plumbing/valuesschema"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #568 child 7 (D1): the inference tests exercise the SAME artifact the portal check uses, the purpose-built
// fixture chart that is published, by hand, as
// oci://ghcr.io/krateo-platformops/test-charts/core-provider-fixture-schemaless:0.1.0
// (.github/workflows/publish-fixture-chart.yaml). It is loaded from its source directory and packaged
// in-test: no network.
const fixtureChartDir = "../../../testdata/charts/core-provider-fixture-schemaless"

// The fixture exists so the inferred schema stays small and readable (the etcd size class a large chart hit).
// The inferred spec schema is what the fixture controls, so it gets the tight bound. The whole CRD is
// dominated by the generator's fixed envelope (status, conditions, metadata schemas), which can grow
// harmlessly, so it only gets a coarse etcd-safety bound, far from the 1.5 MB request limit.
const (
	maxFixtureSchemaBytes = 4096
	maxFixtureCRDBytes    = 64 * 1024
)

// fixtureChartTGZ packages the fixture's source directory as helm would (one top-level directory named
// after the chart).
func fixtureChartTGZ(t *testing.T) []byte {
	t.Helper()
	root, err := filepath.Abs(fixtureChartDir)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := 0
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files++
		if err := tw.WriteHeader(&tar.Header{Name: "core-provider-fixture-schemaless/" + filepath.ToSlash(rel), Mode: 0o644, Size: int64(len(body))}); err != nil {
			return err
		}
		_, err = tw.Write(body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 4 { // Chart.yaml, values.yaml, README.md, templates/configmap.yaml: zero would be a vacuous pass
		t.Fatalf("packaged %d files from %s, want the whole chart", files, root)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func fixtureSpecSchema(t *testing.T, infer bool) (chart.SpecSchemaResult, *chartfs.ChartFS, error) {
	t.Helper()
	pkg, err := chartfs.FromReader(bytes.NewReader(fixtureChartTGZ(t)), "test://core-provider-fixture-schemaless-0.1.0.tgz")
	if err != nil {
		t.Fatal(err)
	}
	s, err := chart.SpecSchema(pkg.FS(), pkg.RootDir(), infer)
	return s, pkg, err
}

func TestFixtureSchemaless_ObserveWithoutAndWithTheOptIn(t *testing.T) {
	t.Attr("okf-feature", "values-schema-inference")
	observe := func(annotations map[string]string) *compositiondefinitionsv1alpha1.CompositionDefinition {
		tgz := fixtureChartTGZ(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tgz) }))
		t.Cleanup(srv.Close)
		cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
		cd.SetName("fixture-schemaless")
		cd.SetNamespace("krateo-system")
		cd.SetAnnotations(annotations)
		cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: srv.URL + "/core-provider-fixture-schemaless-0.1.0.tgz", Version: "0.1.0"}
		kc := clientfake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(cd).WithStatusSubresource(cd).Build()
		e := &external{
			kube: kc, mgmt: kc, apiReader: kc,
			mgmtDynamic: dynfake.NewSimpleDynamicClient(scheme(t)),
			client:      k8sfake.NewSimpleClientset(),
			log:         logging.NewNopLogger(),
			pluralizer:  notFoundPluralizer{},
		}
		if _, err := e.Observe(context.Background(), cd); err != nil {
			t.Logf("Observe returned %v", err)
		}
		return cd
	}

	t.Run("without the annotation: Ready=False/ValuesSchemaMissing", func(t *testing.T) {
		got := observe(nil).GetCondition(rtv1.TypeReady)
		if !cdreason.ValuesSchemaMissing.Is(got) {
			t.Fatalf("Ready = %s/%s (%q), want False/ValuesSchemaMissing", got.Status, got.Reason, got.Message)
		}
	})

	t.Run("with krateo.io/values-schema: infer: the schema is read, not ValuesSchemaMissing", func(t *testing.T) {
		got := observe(map[string]string{chart.ValuesSchemaAnnotation: chart.ValuesSchemaInfer}).GetCondition(rtv1.TypeReady)
		if cdreason.ValuesSchemaMissing.Is(got) || !strings.Contains(got.Message, "does not exists yet") {
			t.Fatalf("Ready = %s/%s (%q), want the CRD-not-found return that follows a read schema", got.Status, got.Reason, got.Message)
		}
	})
}

func TestFixtureSchemaless_InferredSchemaMarkerPathsAndEnforcement(t *testing.T) {
	t.Attr("okf-feature", "values-schema-inference")
	// Control: the same chart without the opt-in has no schema to read.
	if _, _, err := fixtureSpecSchema(t, false); err == nil || !strings.Contains(err.Error(), fs.ErrNotExist.Error()) {
		t.Fatalf("no opt-in: err = %v, want a file-does-not-exist error (the chart ships no values.schema.json)", err)
	}

	s, _, err := fixtureSpecSchema(t, true)
	if err != nil {
		t.Fatalf("SpecSchema: %v", err)
	}
	if s.Source != chart.SchemaInferred || s.Report == nil {
		t.Fatalf("Source = %q, report %v; want an inferred schema with its report", s.Source, s.Report)
	}

	var doc struct {
		Marker     map[string]any            `json:"x-krateo-values-schema"`
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(s.Bytes, &doc); err != nil {
		t.Fatal(err)
	}

	// #617: the marker is core-provider's, present exactly when the schema was inferred; the portal keys its
	// banner on this root keyword. The key is read from plumbing's constant AND spelled out, so a rename of
	// either is caught.
	if valuesschema.MarkerKey != "x-krateo-values-schema" {
		t.Fatalf("valuesschema.MarkerKey = %q; the portal reads x-krateo-values-schema", valuesschema.MarkerKey)
	}
	if doc.Marker == nil || doc.Marker["source"] != "inferred" {
		t.Fatalf("inferred schema root marker = %v, want {source: inferred, ...}\n%s", doc.Marker, s.Bytes)
	}

	paths := make([]string, 0, len(doc.Properties))
	for p := range doc.Properties {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	// "global" is added by inference itself (a GlobalOpen finding), not a fixture value.
	if got, want := strings.Join(paths, ","), "enabled,global,greeting,note,replicas,service,tags"; got != want {
		t.Fatalf("inferred top-level paths = %s, want %s\n%s", got, want, s.Bytes)
	}
	// Rules v1 types a string or integer leaf int-or-string with the values.yaml default; a boolean is boolean.
	for _, p := range []string{"greeting", "replicas"} {
		if doc.Properties[p]["x-kubernetes-int-or-string"] != true || doc.Properties[p]["default"] == nil {
			t.Errorf("%s: %v, want int-or-string with a default", p, doc.Properties[p])
		}
	}
	if doc.Properties["enabled"]["type"] != "boolean" || doc.Properties["enabled"]["default"] != true {
		t.Errorf("enabled: %v, want boolean defaulting to true", doc.Properties["enabled"])
	}
	if doc.Properties["service"]["type"] != "object" || doc.Properties["service"]["properties"] == nil {
		t.Errorf("service: %v, want a typed object with properties", doc.Properties["service"])
	}
	if doc.Properties["tags"]["type"] != "array" || doc.Properties["tags"]["items"] == nil {
		t.Errorf("tags: %v, want an array with items", doc.Properties["tags"])
	}
	for _, p := range paths {
		t.Logf("inferred %-9s %v", p, doc.Properties[p])
	}
	if _, typed := doc.Properties["note"]["type"]; typed {
		t.Errorf("note (null in values.yaml): inferred as typed %v, want untyped", doc.Properties["note"]["type"])
	}
	untyped := false
	for _, f := range s.Report.Findings {
		if f.Kind == valuesschema.KindUntyped && f.Path == "note" {
			untyped = true
		}
	}
	if !untyped {
		t.Errorf("report has no Untyped finding for note: %+v", s.Report.Findings)
	}

	// #568 D6: an inferred definition never reads SchemaFullyEnforced=True.
	conds := schemaSourceConditions(s, nil)
	if !cdreason.SchemaInferred.Is(conds[0]) {
		t.Errorf("SchemaFullyEnforced = %s/%s, want Unknown/SchemaInferred, never True", conds[0].Status, conds[0].Reason)
	}
	if cdreason.SchemaFullyEnforced.Is(conds[0]) {
		t.Error("an inferred schema read SchemaFullyEnforced=True")
	}
	if !cdreason.ValuesSchemaInferred.Is(conds[1]) {
		t.Errorf("ValuesSchemaAuthored = %s/%s, want False/InferredFromValues", conds[1].Status, conds[1].Reason)
	}
}

func TestFixtureSchemaless_GeneratedCRDIsSmall(t *testing.T) {
	s, pkg, err := fixtureSpecSchema(t, true)
	if err != nil {
		t.Fatal(err)
	}
	gvk, err := chart.ChartGroupVersionKind(pkg.FS(), pkg.RootDir())
	if err != nil {
		t.Fatal(err)
	}
	gen, err := crdutils.GenerateCRDWithWarnings(s.Bytes, gvk)
	if err != nil || gen.CRD == nil {
		t.Fatalf("generating the CRD: %v", err)
	}
	for _, w := range gen.Warnings {
		if w.Kind.LosesEnforcement() {
			t.Errorf("the fixture's inferred schema lost a constraint it never had: %+v", w)
		}
	}
	b, err := json.Marshal(gen.CRD)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("inferred spec schema: %d bytes (limit %d); generated CRD for %s: %d bytes as JSON (limit %d)", len(s.Bytes), maxFixtureSchemaBytes, gvk.Kind, len(b), maxFixtureCRDBytes)
	if len(s.Bytes) == 0 || len(s.Bytes) >= maxFixtureSchemaBytes {
		t.Errorf("inferred spec schema is %d bytes, want 0 < size < %d", len(s.Bytes), maxFixtureSchemaBytes)
	}
	if len(b) == 0 || len(b) >= maxFixtureCRDBytes {
		t.Errorf("generated CRD is %d bytes, want 0 < size < %d", len(b), maxFixtureCRDBytes)
	}
}
