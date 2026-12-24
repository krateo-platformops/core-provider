package chart

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"time"

	"github.com/gobuffalo/flect"
	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/chart/chartmeta"
	contexttools "github.com/krateo-platformops/core-provider/internal/tools/context"
	"github.com/krateo-platformops/core-provider/internal/tools/resolvers"
	"github.com/krateo-platformops/core-provider/internal/tools/retry"
	"github.com/krateo-platformops/core-provider/internal/tools/strutil"
	"github.com/krateo-platformops/core-provider/internal/tools/tgzfs"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"github.com/krateo-platformops/plumbing/versionname"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"sigs.k8s.io/yaml"
)

const (
	defaultGroup = "composition.krateo.io"

	chartRetryAttempts     = 5
	chartRetryInitialDelay = 250 * time.Millisecond
	chartRetryMaximumDelay = 2 * time.Second
)

// chartGetter is the chart fetch: plumbing's getter.GetResolved, which also reports the OCI manifest
// digest the chart came from (core-provider#534, plumbing#263).
var chartGetter = getter.GetResolved
var chartRetryWait = retry.Wait

// cdNamespace is the CompositionDefinition's own namespace: a pullSecretRef in another namespace is
// usable only when that Secret lists it.
func ChartInfoFromSpec(ctx context.Context, dyn dynamic.Interface, nfo *v1alpha1.ChartInfo, cdNamespace string) (pkg fs.FS, rootDir string, err error) {
	f, err := ChartFromSpec(ctx, dyn, nfo, cdNamespace)
	if err != nil {
		return nil, "", err
	}
	return f.FS, f.RootDir, nil
}

// FetchedChart is a chart read from its spec, and what the fetch resolved it to.
type FetchedChart struct {
	// FS and RootDir are the chart's files, as ChartInfoFromSpec returns them.
	FS      fs.FS
	RootDir string
	// ManifestDigest is the sha256 digest of the OCI manifest the bytes came from, from the SAME fetch
	// as FS. Empty for a chart not fetched from an OCI registry (a chart repository or a .tgz URL).
	ManifestDigest string
}

// ChartFromSpec is ChartInfoFromSpec that also reports the manifest digest of the fetch (#534).
func ChartFromSpec(ctx context.Context, dyn dynamic.Interface, nfo *v1alpha1.ChartInfo, cdNamespace string) (*FetchedChart, error) {
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())

	if nfo == nil {
		return nil, fmt.Errorf("chart infos cannot be nil")
	}
	opts := []getter.Option{
		getter.WithRepo(nfo.Repo),
		getter.WithVersion(nfo.Version),
		getter.WithInsecureSkipVerifyTLS(nfo.InsecureSkipVerifyTLS),
	}
	// core-provider#846: a chart pinned by spec.chart.digest is fetched by digest, never by tag.
	opts = append(opts, PinnedOptions(nfo.Digest)...)
	credOpts, err := resolvers.ChartCredentialOptions(ctx, dyn, nfo, cdNamespace)
	if err != nil {
		return nil, err
	}
	opts = append(opts, credOpts...)
	got, err := chartBytesFromSpecWithRetry(ctx, nfo.Url, opts, log)
	if err != nil {
		return nil, ClassifyPinned(nfo.Digest, err)
	}
	if err := VerifyManifestDigest(nfo.Digest, got.manifestDigest); err != nil {
		return nil, err
	}

	pkg, rootDir, err := ChartInfoFromBytes(ctx, got.data)
	if err != nil {
		return nil, err
	}
	if err := VerifyPinnedVersion(pkg, rootDir, nfo.Digest, nfo.Version); err != nil {
		return nil, err
	}
	return &FetchedChart{FS: pkg, RootDir: rootDir, ManifestDigest: got.manifestDigest}, nil
}

// fetchedBytes is a chart archive and the manifest digest its fetch reported.
type fetchedBytes struct {
	data           []byte
	manifestDigest string
}

func chartBytesFromSpecWithRetry(ctx context.Context, uri string, opts []getter.Option, log logging.Logger) (fetchedBytes, error) {
	got, err := retry.Do[fetchedBytes](ctx, retry.Config[fetchedBytes]{
		Attempts:     chartRetryAttempts,
		InitialDelay: chartRetryInitialDelay,
		MaximumDelay: chartRetryMaximumDelay,
		Wait:         chartRetryWait,
		Retryable:    isRetryableChartError,
		OnRetry: func(attempt int, nextDelay time.Duration, err error) {
			log.Warn("Retrying chart fetch", "uri", uri, "attempt", attempt, "next_delay", nextDelay, "error", err)
		},
	}, func(context.Context) (fetchedBytes, error) {
		res, err := chartGetter(ctx, uri, opts...)
		if err != nil {
			return fetchedBytes{}, fmt.Errorf("failed to get chart: %w", err)
		}
		if res == nil || res.Reader == nil {
			return fetchedBytes{}, fmt.Errorf("failed to get chart: empty response reader")
		}

		bData, err := io.ReadAll(res.Reader)
		if err != nil {
			return fetchedBytes{}, fmt.Errorf("failed to read chart: %w", err)
		}

		return fetchedBytes{data: bData, manifestDigest: res.ManifestDigest}, nil
	})
	if err != nil {
		return fetchedBytes{}, fmt.Errorf("failed to get chart after %d attempts: %w", chartRetryAttempts, err)
	}

	return got, nil
}

// isRetryableChartError is the INNER retry's verdict (chartRetryAttempts tries, ~2 s apart at most) on
// a failure of the getter or of reading its body. Only getter errors reach it (the credentials are
// resolved before the retry, so no Kubernetes API error does; the apierrors checks that stood here
// could never match and are gone).
//
//   - getter.ErrChartNotFound and getter.ErrUnauthorized (plumbing >= v1.128.0) never retry: the
//     answer is final, and retrying a 404 or 401 five times only delays the verdict.
//   - getter.ErrResponseTooLarge (plumbing >= v1.149.0: a chart or index above 100 MiB) never retries.
//   - a typed HTTP status (*getter.HTTPStatusError, oras *errcode.ErrorResponse) retries 5xx and 429
//     only; every other 4xx is the server's final answer.
//   - a deadline or timeout retries.
//   - UNKNOWN errors DO retry here, unlike the outer grace (retryableChartFetch), which does not hold
//     them. The inner loop is cheap and bounded, and what reaches it untyped is mostly transient: a
//     body truncated mid-read (io.ErrUnexpectedEOF), an empty reader, a connection dropped in a way
//     the net package did not type. The verdict on the definition is the outer grace's, not this loop's:
//     an error that survives these attempts is classified there.
func isRetryableChartError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, context.Canceled) {
		return false
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	if errors.Is(err, getter.ErrChartNotFound) || errors.Is(err, getter.ErrUnauthorized) {
		return false
	}

	// As large on every try, and each try downloads up to the limit.
	if errors.Is(err, getter.ErrResponseTooLarge) {
		return false
	}

	// core-provider#846: a pin the getter refuses, or content that does not hash to it, is the same
	// answer on every try. Retrying five times only delays the verdict, and a registry serving other
	// bytes is not a transient failure.
	if errors.Is(err, getter.ErrDigestMismatch) || errors.Is(err, getter.ErrInvalidDigest) ||
		errors.Is(err, getter.ErrDigestConflict) || errors.Is(err, getter.ErrDigestUnsupported) {
		return false
	}

	var resp *errcode.ErrorResponse
	if errors.As(err, &resp) {
		return resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError
	}
	var httpErr *getter.HTTPStatusError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode == http.StatusTooManyRequests || httpErr.StatusCode >= http.StatusInternalServerError
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	return true
}

func ChartInfoFromBytes(ctx context.Context, bin []byte) (pkg fs.FS, rootDir string, err error) {
	pkg, err = tgzfs.New(bytes.NewBuffer(bin))
	if err != nil {
		return nil, "", err
	}

	all, err := fs.ReadDir(pkg, ".")
	if err != nil {
		return nil, "", err
	}

	if len(all) != 1 {
		return nil, "", fmt.Errorf("tgz archive should contain only one root dir")
	}

	rootDir = all[0].Name()

	return pkg, rootDir, nil
}

func ChartGroupVersionKind(tgzFS fs.FS, rootDir string) (schema.GroupVersionKind, error) {
	fin, err := tgzFS.Open(rootDir + "/Chart.yaml")
	if err != nil {
		return schema.GroupVersionKind{}, err
	}
	defer fin.Close()

	din, err := io.ReadAll(fin)
	if err != nil {
		return schema.GroupVersionKind{}, err
	}

	res := map[string]any{}
	if err := yaml.Unmarshal(din, &res); err != nil {
		return schema.GroupVersionKind{}, err
	}

	// Via chartmeta rather than res["version"].(string): the assertion PANICS, and sigs.k8s.io/yaml
	// resolves YAML 1.1 just as yaml.v2 does (measured), so `name: y` / `no` / `on` / `off` arrive as
	// bools and `version: 1.0` as a float64. All are valid Helm chart names, and a panic in a
	// reconcile loop is a crash loop rather than a failed reconcile.
	version, err := chartmeta.StringField(res, "version", rootDir+"/Chart.yaml")
	if err != nil {
		return schema.GroupVersionKind{}, err
	}
	name, err := chartmeta.StringField(res, "name", rootDir+"/Chart.yaml")
	if err != nil {
		return schema.GroupVersionKind{}, err
	}

	return schema.GroupVersionKind{
		Group:   defaultGroup,
		Version: versionname.ForChart(version), // #591: the version the CRD serves
		Kind:    flect.Pascalize(strutil.ToGolangName(name)),
	}, nil
}

func ChartJsonSchema(tgzFS fs.FS, rootDir string) ([]byte, error) {
	fin, err := tgzFS.Open(rootDir + "/values.schema.json")
	if err != nil {
		return nil, err
	}
	defer fin.Close()

	return io.ReadAll(fin)
}
