package chartfs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/plumbing/helm/getter"
)

const pinDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func archiveOf(t *testing.T, version string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := fmt.Sprintf("apiVersion: v2\nname: demo\nversion: %s\n", version)
	if err := tw.WriteHeader(&tar.Header{Name: "demo/Chart.yaml", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func stub(t *testing.T, fn func(o getter.GetOptions) (*getter.Result, error)) *int {
	t.Helper()
	orig := chartGetter
	t.Cleanup(func() { chartGetter = orig })
	calls := 0
	chartGetter = func(_ context.Context, _ string, opts ...getter.Option) (*getter.Result, error) {
		calls++
		var o getter.GetOptions
		for _, opt := range opts {
			if err := opt(&o); err != nil {
				t.Fatal(err)
			}
		}
		return fn(o)
	}
	return &calls
}

// #846, site 2 (ForSpec: Observe's second read, Update, the remote seed's package URL): a pinned
// definition is fetched by digest.
func TestForSpec_PinnedIsFetchedByDigest(t *testing.T) {
	var seen getter.GetOptions
	stub(t, func(o getter.GetOptions) (*getter.Result, error) {
		seen = o
		return &getter.Result{Reader: bytes.NewReader(archiveOf(t, "1.2.3")), ManifestDigest: pinDigest, ResolvedURI: "oci://x/demo:1.2.3"}, nil
	})
	fs, err := ForSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://x/demo", Version: "1.2.3", Digest: pinDigest}, "")
	if err != nil {
		t.Fatal(err)
	}
	if seen.Digest != pinDigest || fs.PackageURL() != "oci://x/demo:1.2.3" {
		t.Errorf("digest %q, package url %q", seen.Digest, fs.PackageURL())
	}
}

func TestForSpec_UnpinnedCarriesNoDigest(t *testing.T) {
	var seen getter.GetOptions
	stub(t, func(o getter.GetOptions) (*getter.Result, error) {
		seen = o
		return &getter.Result{Reader: bytes.NewReader(archiveOf(t, "1.2.3"))}, nil
	})
	if _, err := ForSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://x/demo", Version: "1.2.3"}, ""); err != nil {
		t.Fatal(err)
	}
	if seen.Digest != "" {
		t.Errorf("an unpinned fetch carried digest %q", seen.Digest)
	}
}

func TestForSpec_PinnedMismatchIsRefusedWithoutFallback(t *testing.T) {
	t.Attr("okf-feature", "chart-digest-pin")
	calls := stub(t, func(o getter.GetOptions) (*getter.Result, error) {
		if o.Digest == "" {
			t.Error("fell back to a fetch with no digest")
		}
		return nil, fmt.Errorf("%w: chart layer hashes to sha256:ff", getter.ErrDigestMismatch)
	})
	_, err := ForSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://x/demo", Version: "1.2.3", Digest: pinDigest}, "")
	if _, ok := chart.IsDigestMismatch(err); !ok {
		t.Fatalf("err = %v, want a DigestMismatchError", err)
	}
	if *calls != 1 {
		t.Errorf("%d fetches, want 1", *calls)
	}
}

func TestForSpec_PinnedUnsupportedIsRefusedWithoutFallback(t *testing.T) {
	stub(t, func(o getter.GetOptions) (*getter.Result, error) {
		if o.Digest == "" {
			t.Error("fell back to a version fetch")
		}
		return nil, getter.ErrDigestUnsupported
	})
	_, err := ForSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "https://x/demo.tgz", Version: "1.2.3", Digest: pinDigest}, "")
	if !errors.Is(err, getter.ErrDigestUnsupported) {
		t.Fatalf("err = %v", err)
	}
}

func TestForSpec_PinnedOtherManifestAndOtherVersionAreRefused(t *testing.T) {
	stub(t, func(o getter.GetOptions) (*getter.Result, error) {
		return &getter.Result{Reader: bytes.NewReader(archiveOf(t, "1.2.3")), ManifestDigest: "sha256:" + string(bytes.Repeat([]byte("b"), 64))}, nil
	})
	if _, err := ForSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://x/demo", Version: "1.2.3", Digest: pinDigest}, ""); err == nil {
		t.Error("a fetch that reports another manifest was accepted")
	} else if _, ok := chart.IsDigestMismatch(err); !ok {
		t.Errorf("err = %v, want a DigestMismatchError", err)
	}
	stub(t, func(o getter.GetOptions) (*getter.Result, error) {
		return &getter.Result{Reader: bytes.NewReader(archiveOf(t, "1.2.3")), ManifestDigest: pinDigest}, nil
	})
	if _, err := ForSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://x/demo", Version: "2.0.0", Digest: pinDigest}, ""); err == nil {
		t.Error("a chart whose Chart.yaml version differs from spec.chart.version was accepted")
	} else if _, ok := chart.IsVersionMismatch(err); !ok {
		t.Errorf("err = %v, want a VersionMismatchError", err)
	}
}
