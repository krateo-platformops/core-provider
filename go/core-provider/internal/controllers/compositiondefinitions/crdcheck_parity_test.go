package compositiondefinitions

// The offline `crdcheck` subcommand must judge the CRD this controller writes, byte for byte. Each
// chart is read here the way Observe reads one (a chart archive through chartfs, chart.SpecSchema,
// chartfs.GroupVersionKind, then the controller's crdFromChart / generatedCRDToWrite) and crdcheck is
// pointed at the same chart.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	chartpkg "github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/core-provider/internal/tools/chart/chartfs"
	"github.com/krateo-platformops/core-provider/internal/tools/crdcheck"
	"sigs.k8s.io/yaml"
)

func tgzFromDir(t *testing.T, dir string) []byte {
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
	return buf.Bytes()
}

func TestCrdcheckProducesTheControllersCRD(t *testing.T) {
	for _, name := range []string{"valid", "bounded", "valuesdiff"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join("..", "..", "tools", "crdcheck", "testdata", name)
			archive := filepath.Join(t.TempDir(), name+"-0.1.0.tgz")
			if err := os.WriteFile(archive, tgzFromDir(t, dir), 0o600); err != nil {
				t.Fatal(err)
			}

			// The controller's side.
			pkg, err := chartfs.FromReader(bytes.NewReader(tgzFromDir(t, dir)), archive)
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
			want, err := generatedCRDToWrite(&v1alpha1.CompositionDefinition{}, spec, gvk)
			if err != nil {
				t.Fatal(err)
			}
			wantYAML, _ := yaml.Marshal(want)

			// crdcheck's side, for the archive and for the unpacked directory.
			for _, ref := range []string{archive, dir} {
				res, got := crdcheck.CheckCRD(context.Background(), ref, "")
				if res.ExitCode != crdcheck.ExitOK || got == nil {
					t.Fatalf("%s: %+v", ref, res)
				}
				gotYAML, _ := yaml.Marshal(got)
				if !bytes.Equal(gotYAML, wantYAML) {
					t.Errorf("%s: crdcheck's CRD differs from the controller's:\n--- crdcheck\n%s\n--- controller\n%s", ref, gotYAML, wantYAML)
				}
			}
		})
	}
}

// With --definition, crdcheck's CRD equals the one the controller writes for that definition,
// statusDataTemplate fields included.
func TestCrdcheckWithDefinitionProducesTheControllersCRD(t *testing.T) {
	dir := filepath.Join("..", "..", "tools", "crdcheck", "testdata", "bounded")
	defFile := filepath.Join("..", "..", "tools", "crdcheck", "testdata", "definitions", "ok.yaml")
	raw, err := os.ReadFile(defFile)
	if err != nil {
		t.Fatal(err)
	}
	cd := &v1alpha1.CompositionDefinition{}
	if err := yaml.UnmarshalStrict(raw, cd); err != nil || len(cd.Spec.StatusDataTemplate) != 2 {
		t.Fatalf("definition: %v (%d entries)", err, len(cd.Spec.StatusDataTemplate))
	}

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
	want, err := generatedCRDToWrite(cd, spec, gvk)
	if err != nil {
		t.Fatal(err)
	}
	wantYAML, _ := yaml.Marshal(want)

	res, got := crdcheck.CheckCRDWith(context.Background(), crdcheck.Options{Chart: dir, Definition: defFile})
	if res.ExitCode != crdcheck.ExitOK || got == nil || res.Definition.StatusFields != 2 {
		t.Fatalf("%+v", res)
	}
	gotYAML, _ := yaml.Marshal(got)
	if !bytes.Equal(gotYAML, wantYAML) {
		t.Errorf("crdcheck's CRD differs from the controller's:\n--- crdcheck\n%s\n--- controller\n%s", gotYAML, wantYAML)
	}
	if !bytes.Contains(gotYAML, []byte("endpoint:")) {
		t.Errorf("the declared status fields are not in the CRD:\n%s", gotYAML)
	}
}
