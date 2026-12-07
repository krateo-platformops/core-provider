package composition

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"github.com/krateo-platformops/plumbing/helm/getter/cache"
)

// The two inputs of chart-inspector's answer that the derived-RBAC cache (#697) takes from outside the
// pass: whether the chart reads cluster state with `lookup`, and which chart-inspector build answers.

// ---- chart-inspector's version -------------------------------------------------------------------

// inspectorVersions knows the build version chart-inspector last reported. Every render response
// reports it (chartinspector.WithVersionObserver), and current() asks /healthz when none has been
// seen for `every`, so an upgrade is noticed without a render. "" is the version of an inspector that
// sends no header, which is how an older one keys.
type inspectorVersions struct {
	mu      sync.Mutex
	version string
	probed  time.Time
	every   time.Duration
}

// current returns the last known version, asking chart-inspector first when the last probe is older
// than every. A failed probe keeps the last known version: an unreachable inspector is not an upgraded
// one, and the render that does reach it reports the truth. A nil tracker reads "".
func (v *inspectorVersions) current(ctx context.Context, server string) string {
	if v == nil {
		return ""
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.probed.IsZero() || time.Since(v.probed) >= v.every {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ci := chartinspector.NewChartInspector(server)
		if got, err := ci.Version(pctx); err == nil {
			v.version = got
		}
		cancel()
		v.probed = time.Now()
	}
	return v.version
}

// observe records the version a render response carried.
func (v *inspectorVersions) observe(version string) {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.version = version
	v.mu.Unlock()
}

// ---- `lookup` in the chart -----------------------------------------------------------------------

// chartIdent is a chart's identity as the cache sees it: where it comes from and which version.
// (Credentials do not change what the archive is, so they are not part of it.)
//
// Digest is the chart's pinned manifest digest ("" when unpinned): the digest is part of the identity,
// so a chart read by tag is never taken for the build a digest names (core-provider#846).
type chartIdent struct{ URL, Repo, Version, Digest string }

// chartLookupScanner says whether a chart calls `lookup` (a CALL in a parsed template, not the word:
// see lookupcall.go), once per chart identity. The archive comes
// from the same disk cache the helm client reads (plumbing's default directory), which is the chart
// helm's Reconcile loads, so a chart already fetched is not fetched again; the first pass that needs
// a chart not yet cached fetches it once, and the Reconcile that follows finds it there.
//
// The identity has no archive digest: reading the archive on every pass to digest it is the cost this
// avoids. A chart republished under the same version is as stale to helm's own cache.
type chartLookupScanner struct {
	mu   sync.Mutex
	memo map[chartIdent]chartFacts
	// scan decides one chart. Replaced in tests.
	scan func(ctx context.Context, id chartIdent, auth *archive.Auth, insecureTLS bool) (chartFacts, error)

	once sync.Once
	disk *cache.DiskCache
	derr error
}

func newChartLookupScanner() *chartLookupScanner {
	s := &chartLookupScanner{memo: map[chartIdent]chartFacts{}}
	s.scan = s.scanArchive
	return s
}

// usesLookup reports whether this composition's RBAC is derived from a render that calls `lookup`: any
// chart it is derived from (the cdc renders the chart recorded for its own version (#461) and
// chart-inspector the definition's current one, so both are scanned when they differ) or, when a chart
// renders strings with `tpl`, a value of the composition (valuesJSON) that holds template text calling
// it. An error means unknown, which the caller must not read as "no".
func (s *chartLookupScanner) usesLookup(ctx context.Context, pkg *archive.Info, valuesJSON []byte) (bool, error) {
	if s == nil || s.scan == nil {
		return false, fmt.Errorf("no chart scanner")
	}
	ids := []chartIdent{{pkg.URL, pkg.Repo, pkg.Version, pkg.ChartDigest}}
	if pkg.DefinitionVersion != "" && pkg.DefinitionVersion != pkg.Version {
		ids = append(ids, chartIdent{pkg.URL, pkg.Repo, pkg.DefinitionVersion, pkg.DefinitionChartDigest})
	}
	var all chartFacts
	for _, id := range ids {
		s.mu.Lock()
		f, known := s.memo[id]
		s.mu.Unlock()
		if !known {
			var err error
			f, err = s.scan(ctx, id, pkg.Auth, pkg.InsecureSkipTLSverify)
			if err != nil {
				return false, fmt.Errorf("scanning chart %s@%s: %w", id.URL, id.Version, err)
			}
			s.mu.Lock()
			s.memo[id] = f
			s.mu.Unlock()
		}
		all.Lookup = all.Lookup || f.Lookup
		all.Tpl = all.Tpl || f.Tpl
	}
	if all.Lookup {
		return true, nil
	}
	if all.Tpl {
		return valuesCallLookup(valuesJSON), nil
	}
	return false, nil
}

func (s *chartLookupScanner) scanArchive(ctx context.Context, id chartIdent, auth *archive.Auth, insecureTLS bool) (chartFacts, error) {
	s.once.Do(func() { s.disk, s.derr = cache.NewDiskCache() })
	if s.derr != nil {
		return chartFacts{}, s.derr
	}
	opts := []getter.Option{
		getter.WithVersion(id.Version),
		getter.WithRepo(id.Repo),
		getter.WithCache(s.disk),
		getter.WithInsecureSkipVerifyTLS(insecureTLS),
	}
	if id.Digest != "" {
		// core-provider#846: a pinned chart is fetched by its manifest digest, never by tag, and a digest
		// the getter cannot honour is an error here, never a read by version.
		opts = append(opts, getter.WithDigest(id.Digest))
	}
	if auth != nil {
		opts = append(opts, getter.WithCredentials(auth.Username, auth.Password))
	}
	r, _, err := getter.Get(ctx, id.URL, opts...)
	if err != nil {
		return chartFacts{}, err
	}
	if c, ok := r.(io.Closer); ok {
		defer c.Close()
	}
	return archiveFacts(r)
}
