package chart

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/helm/getter"
)

const pinDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// optionsOf applies the getter options a fetch was given, so a test reads what the getter would see.
func optionsOf(t *testing.T, opts []getter.Option) getter.GetOptions {
	t.Helper()
	var o getter.GetOptions
	for _, opt := range opts {
		if err := opt(&o); err != nil {
			t.Fatal(err)
		}
	}
	return o
}

func stubPinnedGetter(t *testing.T, fn func(opts getter.GetOptions) (*getter.Result, error)) *int {
	t.Helper()
	orig, origWait := chartGetter, chartRetryWait
	t.Cleanup(func() { chartGetter, chartRetryWait = orig, origWait })
	chartRetryWait = func(context.Context, time.Duration) error { return nil }
	calls := 0
	chartGetter = func(_ context.Context, _ string, opts ...getter.Option) (*getter.Result, error) {
		calls++
		return fn(optionsOf(t, opts))
	}
	return &calls
}

// #846, site 1 (ChartFromSpec: Observe, Update, Delete): a definition that pins its chart fetches it by
// digest, once.
func TestChartFromSpec_PinnedIsFetchedByDigest(t *testing.T) {
	t.Attr("okf-feature", "chart-digest-pin")
	archive := mustChartArchive(t, "demo-chart")
	var seen getter.GetOptions
	calls := stubPinnedGetter(t, func(o getter.GetOptions) (*getter.Result, error) {
		seen = o
		return &getter.Result{Reader: bytes.NewReader(archive), ManifestDigest: pinDigest}, nil
	})
	f, err := ChartFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://example.invalid/chart", Version: "1.2.3", Digest: pinDigest}, "")
	if err != nil {
		t.Fatal(err)
	}
	if seen.Digest != pinDigest || *calls != 1 || f.ManifestDigest != pinDigest {
		t.Errorf("digest option %q, %d fetches, manifest %q: want %q once", seen.Digest, *calls, f.ManifestDigest, pinDigest)
	}
}

// Control: an unpinned definition is fetched exactly as before, with no digest.
func TestChartFromSpec_UnpinnedCarriesNoDigest(t *testing.T) {
	archive := mustChartArchive(t, "demo-chart")
	var seen getter.GetOptions
	stubPinnedGetter(t, func(o getter.GetOptions) (*getter.Result, error) {
		seen = o
		return &getter.Result{Reader: bytes.NewReader(archive)}, nil
	})
	if _, err := ChartFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://example.invalid/chart", Version: "9.9.9"}, ""); err != nil {
		t.Fatal(err)
	}
	if seen.Digest != "" {
		t.Errorf("an unpinned fetch carried digest %q", seen.Digest)
	}
}

// A mismatch is refused as a DigestMismatchError, is not retried (the answer is the same every time),
// and never falls back to a fetch without the digest.
func TestChartFromSpec_PinnedMismatchIsRefusedNotRetriedNotFallenBack(t *testing.T) {
	t.Attr("okf-feature", "chart-digest-pin")
	calls := stubPinnedGetter(t, func(o getter.GetOptions) (*getter.Result, error) {
		if o.Digest == "" {
			t.Error("fell back to a fetch with no digest")
			return &getter.Result{Reader: bytes.NewReader(mustChartArchive(t, "demo-chart"))}, nil
		}
		return nil, fmt.Errorf("failed to get oci://x: %w: manifest hashes to sha256:ff, want %s", getter.ErrDigestMismatch, o.Digest)
	})
	_, err := ChartFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://example.invalid/chart", Version: "1.2.3", Digest: pinDigest}, "")
	m, ok := IsDigestMismatch(err)
	if !ok || m.Want != pinDigest {
		t.Fatalf("err = %v, want a DigestMismatchError for %s", err, pinDigest)
	}
	if *calls != 1 {
		t.Errorf("a digest mismatch was fetched %d times, want 1 (no retry, no fallback)", *calls)
	}
}

// A pin the getter cannot honour (a non-OCI url) is an error, once, and never a read by version.
func TestChartFromSpec_PinnedUnsupportedIsRefusedNotFallenBack(t *testing.T) {
	t.Attr("okf-feature", "chart-digest-pin")
	calls := stubPinnedGetter(t, func(o getter.GetOptions) (*getter.Result, error) {
		if o.Digest == "" {
			t.Error("fell back to a version fetch for a pin the getter refused")
			return &getter.Result{Reader: bytes.NewReader(mustChartArchive(t, "demo-chart"))}, nil
		}
		return nil, fmt.Errorf("%w: uri 'https://x'", getter.ErrDigestUnsupported)
	})
	_, err := ChartFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "https://example.invalid/chart.tgz", Version: "1.2.3", Digest: pinDigest}, "")
	if !errors.Is(err, getter.ErrDigestUnsupported) {
		t.Fatalf("err = %v, want ErrDigestUnsupported", err)
	}
	if _, ok := IsDigestMismatch(err); ok {
		t.Error("an unsupported pin was reported as a digest mismatch")
	}
	if *calls != 1 {
		t.Errorf("fetched %d times, want 1", *calls)
	}
}

// A getter that reports another manifest than the pin, with no error, is still refused.
func TestChartFromSpec_PinnedOtherManifestIsRefused(t *testing.T) {
	stubPinnedGetter(t, func(o getter.GetOptions) (*getter.Result, error) {
		return &getter.Result{Reader: bytes.NewReader(mustChartArchive(t, "demo-chart")), ManifestDigest: "sha256:" + string(bytes.Repeat([]byte("a"), 64))}, nil
	})
	_, err := ChartFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://example.invalid/chart", Version: "1.2.3", Digest: pinDigest}, "")
	if _, ok := IsDigestMismatch(err); !ok {
		t.Fatalf("err = %v, want a DigestMismatchError", err)
	}
}

// ChartVersionMismatch: the digest is right, the declared version is not that build's.
func TestChartFromSpec_PinnedVersionMustMatchChartYAML(t *testing.T) {
	archive := mustChartArchive(t, "demo-chart") // Chart.yaml version 1.2.3
	stubPinnedGetter(t, func(o getter.GetOptions) (*getter.Result, error) {
		return &getter.Result{Reader: bytes.NewReader(archive), ManifestDigest: pinDigest}, nil
	})
	_, err := ChartFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://example.invalid/chart", Version: "1.2.4", Digest: pinDigest}, "")
	m, ok := IsVersionMismatch(err)
	if !ok || m.Want != "1.2.4" || m.Got != "1.2.3" {
		t.Fatalf("err = %v, want a VersionMismatchError 1.2.4 vs 1.2.3", err)
	}
	// Controls: the matching version passes; so does an unpinned definition whose version differs (the
	// check is for the pinned build only).
	if _, err := ChartFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://example.invalid/chart", Version: "1.2.3", Digest: pinDigest}, ""); err != nil {
		t.Errorf("matching version refused: %v", err)
	}
	if _, err := ChartFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://example.invalid/chart", Version: "1.2.4"}, ""); err != nil {
		t.Errorf("an unpinned definition was held to the Chart.yaml version: %v", err)
	}
}

func TestSameChartVersion(t *testing.T) {
	for _, c := range []struct {
		spec, chart string
		want        bool
	}{
		{"1.2.3", "1.2.3", true},
		{"1.2.3_build5", "1.2.3+build5", true}, // helm writes a "+" as "_" in an OCI tag
		{"1.2.3", "1.2.4", false},
		{"v1.2.3", "1.2.3", false},
	} {
		if got := sameChartVersion(c.spec, c.chart); got != c.want {
			t.Errorf("sameChartVersion(%q, %q) = %v, want %v", c.spec, c.chart, got, c.want)
		}
	}
}
