package handlers

import "net/http"

// VersionHeader carries this chart-inspector's build version on every response (core-provider#697).
//
// The composition controller keys its cache of derived RBAC on it: the answer is a function of this
// binary's logic as well as of the chart, so an upgrade of chart-inspector must read as a change.
// An inspector that predates the header sends none, which the controller reads as the version "".
// Set on /healthz and /readyz as well, so the controller can learn a new version without a render.
const VersionHeader = "X-Chart-Inspector-Version"

// CapabilitiesHeader carries what this chart-inspector can do, comma separated, on every response
// (core-provider#846). The composition controller reads it before asking for a render of a chart pinned
// by spec.chart.digest: an inspector that predates the pin renders by version, and the controller must
// not take that for the pinned build. A CONTRACT WITH the cdc (chartinspector.CapabilitiesHeader).
const CapabilitiesHeader = "X-Chart-Inspector-Capabilities"

// CapabilityChartDigest: this inspector renders a chart pinned by spec.chart.digest by digest, never by
// tag (ActionConfig.Digest), and refuses the render when it cannot.
const CapabilityChartDigest = "chart-digest"

// CapabilityPublicErrors: the error text of every answer of this inspector is worded here and made to be
// shown. The cdc shows the text of an inspector that says so, and of an
// older one only what happened. A CONTRACT WITH the cdc (chartinspector.CapabilityPublicErrors).
const CapabilityPublicErrors = "public-errors"

// Capabilities is what this build announces.
const Capabilities = CapabilityChartDigest + "," + CapabilityPublicErrors

// WithVersionHeader sets VersionHeader to version on every response next handler writes.
func WithVersionHeader(version string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(VersionHeader, version)
		w.Header().Set(CapabilitiesHeader, Capabilities)
		next.ServeHTTP(w, r)
	})
}
