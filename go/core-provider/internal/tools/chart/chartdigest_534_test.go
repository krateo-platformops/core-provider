package chart

import (
	"bytes"
	"context"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/helm/getter"
)

// The manifest digest the fetch reported reaches the caller, from the same fetch as the chart's files;
// a chart with none (not OCI) reports none.
func TestChartFromSpec_ReportsTheFetchsManifestDigest(t *testing.T) {
	orig := chartGetter
	t.Cleanup(func() { chartGetter = orig })
	archive := mustChartArchive(t, "demo-chart")
	const want = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	for name, digest := range map[string]string{"oci": want, "not oci": ""} {
		chartGetter = func(context.Context, string, ...getter.Option) (*getter.Result, error) {
			return &getter.Result{Reader: bytes.NewReader(archive), ManifestDigest: digest}, nil
		}
		f, err := ChartFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://example.invalid/chart"}, "")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if f.ManifestDigest != digest || f.FS == nil || f.RootDir == "" {
			t.Errorf("%s: manifestDigest=%q (want %q) rootDir=%q", name, f.ManifestDigest, digest, f.RootDir)
		}
	}
}
