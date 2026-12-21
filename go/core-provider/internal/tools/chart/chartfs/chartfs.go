package chartfs

import (
	"context"
	"fmt"
	"io"
	"io/fs"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/core-provider/internal/tools/resolvers"
	"github.com/krateo-platformops/core-provider/internal/tools/tgzfs"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"k8s.io/client-go/dynamic"
)

func FromReader(in io.Reader, pkgurl string) (*ChartFS, error) {
	pkg, err := tgzfs.New(in)
	if err != nil {
		return nil, err
	}

	all, err := fs.ReadDir(pkg, ".")
	if err != nil {
		return nil, err
	}

	dirs := []string{}
	for _, el := range all {
		if el.IsDir() {
			dirs = append(dirs, el.Name())
		}
	}

	if len(dirs) != 1 {
		return nil, fmt.Errorf("archive should contain only one root dir")
	}

	return &ChartFS{
		packageURL: pkgurl,
		rootdir:    dirs[0],
		fs:         pkg,
	}, nil
}

// New is a ChartFS over an already-opened chart: fsys holds the chart's files under rootDir.
func New(fsys fs.FS, rootDir, pkgURL string) *ChartFS {
	return &ChartFS{packageURL: pkgURL, rootdir: rootDir, fs: fsys}
}

// ForSpec fetches the chart nfo names. cdNamespace is the CompositionDefinition's own namespace (see
// chart.ChartInfoFromSpec).
func ForSpec(ctx context.Context, dyn dynamic.Interface, nfo *v1alpha1.ChartInfo, cdNamespace string) (*ChartFS, error) {
	if nfo == nil {
		return nil, fmt.Errorf("chart infos cannot be nil")
	}

	opts := []getter.Option{
		getter.WithRepo(nfo.Repo),
		getter.WithVersion(nfo.Version),
		getter.WithInsecureSkipVerifyTLS(nfo.InsecureSkipVerifyTLS),
	}
	// core-provider#846: a chart pinned by spec.chart.digest is fetched by digest, never by tag.
	opts = append(opts, chart.PinnedOptions(nfo.Digest)...)
	credOpts, err := resolvers.ChartCredentialOptions(ctx, dyn, nfo, cdNamespace)
	if err != nil {
		return nil, err
	}
	opts = append(opts, credOpts...)
	res, err := chartGetter(ctx, nfo.Url, opts...)
	if err != nil {
		return nil, chart.ClassifyPinned(nfo.Digest, err)
	}
	if err := chart.VerifyManifestDigest(nfo.Digest, res.ManifestDigest); err != nil {
		return nil, err
	}

	pkg, err := FromReader(res.Reader, res.ResolvedURI)
	if err != nil {
		return nil, err
	}
	if err := chart.VerifyPinnedVersion(pkg.fs, pkg.rootdir, nfo.Digest, nfo.Version); err != nil {
		return nil, err
	}
	return pkg, nil
}

// chartGetter is the chart fetch: plumbing's getter.GetResolved, which reports the OCI manifest digest
// the chart came from (core-provider#846). A variable so a test can stand in for the registry.
var chartGetter = getter.GetResolved

var _ fs.FS = (*ChartFS)(nil)

type ChartFS struct {
	packageURL string
	rootdir    string
	fs         fs.FS
}

func (c *ChartFS) PackageURL() string {
	return c.packageURL
}

func (c *ChartFS) Open(name string) (fs.File, error) {
	return c.fs.Open(name)
}

func (c *ChartFS) RootDir() string {
	return c.rootdir
}

func (c *ChartFS) FS() fs.FS {
	return c.fs
}
