package compositiondefinitions

import "strings"

// chartSource is where a chart comes from, without its version: two specs with equal chartSources
// name the same chart. It follows the getter (plumbing helm/getter), which for an OCI registry joins
// url and repo into one reference and for an archive ignores repo. Comparing the two fields as they are
// written took {url: oci://h/charts/foo} and {url: oci://h/charts, repo: foo} for two charts (#1035).
type chartSource struct{ url, repo string }

func chartSourceOf(rawURL, repo string) chartSource {
	switch {
	case strings.HasPrefix(rawURL, "oci://"):
		u := strings.TrimRight(rawURL, "/")
		if r := strings.Trim(repo, "/"); r != "" {
			u += "/" + r
		}
		return chartSource{url: u}
	case isChartArchive(rawURL):
		return chartSource{url: rawURL}
	}
	// A Helm repository: repo is the chart's name in its index, not a part of the address.
	return chartSource{url: strings.TrimRight(rawURL, "/"), repo: repo}
}

// isChartArchive is the getter's isTGZ: the address of one chart archive.
func isChartArchive(rawURL string) bool {
	return strings.HasSuffix(rawURL, ".tgz") || strings.HasSuffix(rawURL, ".tar.gz")
}
