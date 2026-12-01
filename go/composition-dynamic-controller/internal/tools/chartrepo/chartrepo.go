// Package chartrepo keeps the credential of a Helm chart repository on the repository's host.
//
// THIS FILE EXISTS IN TWO MODULES, byte for byte: go/core-provider/pkg/chartrepo (core-provider and
// chart-inspector) and go/composition-dynamic-controller/internal/tools/chartrepo. A test in the cdc
// fails if they differ.
//
// Why it exists. plumbing's helm/getter reads a repository's index.yaml from the repository URL, then
// fetches the chart at the index entry's URL, which may be ABSOLUTE: on any host, over any scheme,
// plain http included. The same Username/Password are sent on that request (SetBasicAuth), and the
// redirect strip that protects the rest of the getter does not apply, because it is not a redirect.
// So an index that was compromised, or that lists a CDN host, receives the credential. This holds for
// every credentialed https pull, whichever form the credential came from.
//
// Resolve reads the index itself and decides before any credential is handed to the getter: a chart
// URL that is on another scheme+host than the credentialed repository is REFUSED, never fetched
// without credentials. Refusing is fail-closed and loud: a silent downgrade to an anonymous fetch
// would make a mirror that needs the credential fail later with an unrelated 401, and would still
// send a request to a host the index author picked. A relative URL, or one on the same scheme and
// host, keeps working.
//
// Residual: a caller that gets the URL from Resolve and passes it to the getter (core-provider) pulls
// exactly what was checked. A caller that can only pass the repository URL to a library that resolves
// the index again (the helm client) checks and then lets the library fetch: an index that answers
// differently the second time defeats that check. Closing it needs the getter to apply the same rule.
package chartrepo

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/krateo-platformops/plumbing/dialguard"
	"github.com/krateo-platformops/plumbing/helm/getter/repo"
)

const maxIndexSize = 100 * 1024 * 1024

// Resolve returns the URL the chart (chartName, version) is fetched from, for a credentialed pull of
// the repository at repoURI. It returns "" and no error when the pull is not a credentialed
// repository pull (no credential, an oci:// or a direct .tgz/.tar.gz URL, or a non-http scheme):
// there is no index to resolve, and the caller proceeds as before.
//
// The credential is sent only to repoURI's host, for index.yaml. The returned URL is on that
// scheme+host, or Resolve returns the named refusal.
func Resolve(ctx context.Context, repoURI, chartName, version string, insecureSkipVerifyTLS bool, username, password string) (string, error) {
	if username == "" && password == "" {
		return "", nil
	}
	base, err := url.Parse(repoURI)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") {
		return "", nil
	}
	if strings.HasSuffix(repoURI, ".tgz") || strings.HasSuffix(repoURI, ".tar.gz") {
		return "", nil
	}

	body, err := fetchIndex(ctx, base, repoURI, insecureSkipVerifyTLS, username, password)
	if err != nil {
		return "", err
	}
	idx, err := repo.Load(body, repoURI, slog.New(slog.DiscardHandler))
	if err != nil {
		return "", fmt.Errorf("loading index.yaml of the credentialed repo %q: %w", base.Host, err)
	}
	res, err := idx.Get(chartName, version)
	if err != nil {
		return "", fmt.Errorf("chart %s@%s in the index of the credentialed repo %q: %w", chartName, version, base.Host, err)
	}
	if len(res.URLs) == 0 {
		return "", fmt.Errorf("no package url in the index of the credentialed repo %q for %s@%s", base.Host, res.Name, res.Version)
	}

	chartURL, err := url.Parse(res.URLs[0])
	if err != nil {
		return "", fmt.Errorf("invalid chart url in the index of the credentialed repo %q", base.Host)
	}
	if !chartURL.IsAbs() {
		joined, err := repo.URLJoin(repoURI, res.URLs[0])
		if err != nil {
			return "", fmt.Errorf("joining the chart url of the index of the credentialed repo %q: %w", base.Host, err)
		}
		return joined, nil
	}
	if !strings.EqualFold(chartURL.Scheme, base.Scheme) || !strings.EqualFold(chartURL.Host, base.Host) {
		// Scheme, host and path only: a query string can carry a token of its own.
		shown := chartURL.Scheme + "://" + chartURL.Host + chartURL.Path
		return "", fmt.Errorf("chart URL %q from index is on a different host than the credentialed repo %q; credentials are not sent", shown, base.Host)
	}
	return chartURL.String(), nil
}

func fetchIndex(ctx context.Context, base *url.URL, repoURI string, insecure bool, username, password string) (io.Reader, error) {
	t := dialguard.Transport()
	t.DisableCompression = true
	if insecure {
		t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // the definition's own insecureSkipVerifyTLS
	}
	client := &http.Client{
		Transport: dialguard.RoundTripper(t),
		Timeout:   60 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 0 && req.URL.Host != via[0].URL.Host {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(repoURI, "/")+"/index.yaml", nil)
	if err != nil {
		return nil, fmt.Errorf("index.yaml request for the credentialed repo %q: %w", base.Host, err)
	}
	req.SetBasicAuth(username, password)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching index.yaml of the credentialed repo %q: %w", base.Host, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching index.yaml of the credentialed repo %q: %s", base.Host, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxIndexSize))
	if err != nil {
		return nil, fmt.Errorf("reading index.yaml of the credentialed repo %q: %w", base.Host, err)
	}
	return strings.NewReader(string(b)), nil
}
