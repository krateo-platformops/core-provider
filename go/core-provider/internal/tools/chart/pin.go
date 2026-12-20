package chart

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/krateo-platformops/core-provider/internal/tools/chart/chartmeta"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"sigs.k8s.io/yaml"
)

// A chart pinned by spec.chart.digest (core-provider#846) is fetched by that digest at EVERY site that
// fetches the chart, never by tag, and a site that cannot honour the pin returns an error: there is no
// path from a pinned definition to a read by version. The getter does the verification (plumbing
// getter.WithDigest: the manifest must hash to the digest, the layer to its descriptor); this file maps
// what it says onto the two things a caller decides on.

// PinnedOptions is the getter options that pin a fetch to digest: none when digest is "" (an unpinned
// definition is fetched exactly as before).
func PinnedOptions(digest string) []getter.Option {
	if digest == "" {
		return nil
	}
	return []getter.Option{getter.WithDigest(digest)}
}

// DigestMismatchError is a fetch by spec.chart.digest that returned something the digest does not
// name: the manifest does not hash to it, or the chart layer to the descriptor the manifest carries, or
// the fetch reported a manifest other than the one asked for. Want is spec.chart.digest.
type DigestMismatchError struct {
	Want string
	Err  error
}

func (e *DigestMismatchError) Error() string {
	return fmt.Sprintf("the chart pinned by spec.chart.digest %s was not returned: %v", e.Want, e.Err)
}

func (e *DigestMismatchError) Unwrap() error { return e.Err }

// VersionMismatchError is a chart fetched by spec.chart.digest whose Chart.yaml version is not
// spec.chart.version: the digest is right, the declared version is not that build's.
type VersionMismatchError struct {
	Digest string
	// Want is spec.chart.version, Got the Chart.yaml version of the chart the digest names.
	Want, Got string
}

func (e *VersionMismatchError) Error() string {
	return fmt.Sprintf("spec.chart.version is %q but the chart spec.chart.digest %s names declares version %q", e.Want, e.Digest, e.Got)
}

// ClassifyPinned wraps the getter's digest-mismatch in a *DigestMismatchError, and leaves every other
// error as it is (ErrInvalidDigest, ErrDigestConflict and ErrDigestUnsupported are refusals of the pin,
// not of the content, and read as an unreadable chart).
func ClassifyPinned(digest string, err error) error {
	if err != nil && digest != "" && errors.Is(err, getter.ErrDigestMismatch) {
		return &DigestMismatchError{Want: digest, Err: err}
	}
	return err
}

// VerifyManifestDigest is the caller's own check, beside the getter's, that the fetch reports the
// manifest the pin names. A getter that returned another manifest with no error would otherwise pass.
func VerifyManifestDigest(digest, got string) error {
	if digest == "" || got == digest {
		return nil
	}
	return &DigestMismatchError{Want: digest, Err: fmt.Errorf("the fetch reports manifest %q", got)}
}

// VerifyPinnedVersion checks that the chart in pkg (rooted at rootDir), fetched by digest, declares
// the version spec.chart.version says. An unset digest or an unset version checks nothing: an unpinned
// definition is as before, and a definition with no version has no declared version to hold the build to.
func VerifyPinnedVersion(pkg fs.FS, rootDir, digest, version string) error {
	if digest == "" || version == "" {
		return nil
	}
	got, err := chartYAMLVersion(pkg, rootDir)
	if err != nil {
		return err
	}
	if !sameChartVersion(version, got) {
		return &VersionMismatchError{Digest: digest, Want: version, Got: got}
	}
	return nil
}

func chartYAMLVersion(pkg fs.FS, rootDir string) (string, error) {
	f, err := pkg.Open(rootDir + "/Chart.yaml")
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	res := map[string]any{}
	if err := yaml.Unmarshal(b, &res); err != nil {
		return "", err
	}
	return chartmeta.StringField(res, "version", rootDir+"/Chart.yaml")
}

// SameChartVersion is sameChartVersion for callers outside the package.
func SameChartVersion(specVersion, chartVersion string) bool {
	return sameChartVersion(specVersion, chartVersion)
}

// sameChartVersion: spec.chart.version is an OCI tag, where helm writes a "+" of the chart's own version
// as "_", so the two spellings name one version.
func sameChartVersion(specVersion, chartVersion string) bool {
	return specVersion == chartVersion || strings.ReplaceAll(chartVersion, "+", "_") == specVersion
}

// IsDigestMismatch and IsVersionMismatch say which of the two a fetch error is.
func IsDigestMismatch(err error) (*DigestMismatchError, bool) {
	var m *DigestMismatchError
	return m, errors.As(err, &m)
}

func IsVersionMismatch(err error) (*VersionMismatchError, bool) {
	var m *VersionMismatchError
	return m, errors.As(err, &m)
}
