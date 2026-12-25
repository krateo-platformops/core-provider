package chartinspector

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

type Resource struct {
	Group     string `json:"group"`
	Version   string `json:"version"`
	Resource  string `json:"resource"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// Verbs to grant on this resource. Set by chart-inspector's tracer: [get,list,watch] for a
	// collection read (Helm `lookup` of a set), ["*"] for a named observation. Absent (older
	// inspector) is treated as ["*"] by rbacgen — backward-compatible.
	Verbs []string `json:"verbs,omitempty"`
}

type Parameters struct {
	CompositionName                string `json:"compositionName"`                // The name of the composition. Required.
	CompositionNamespace           string `json:"compositionNamespace"`           // The namespace of the composition. Required.
	CompositionGroup               string `json:"compositionGroup"`               // The group of the composition. Optional, defaults to "composition.krateo.io"
	CompositionVersion             string `json:"compositionVersion"`             // The version of the composition. Required.
	CompositionResource            string `json:"compositionResource"`            // The resource name of the composition. Required.
	CompositionDefinitionName      string `json:"compositionDefinitionName"`      // The name of the composition definition. Required.
	CompositionDefinitionNamespace string `json:"compositionDefinitionNamespace"` // The namespace of the composition definition. Required.
	CompositionDefinitionGroup     string `json:"compositionDefinitionGroup"`     // The group of the composition definition. Optional, defaults to "core.krateo.io"
	CompositionDefinitionVersion   string `json:"compositionDefinitionVersion"`   // The version of the composition definition. Optional, defaults to "v1alpha1"
	CompositionDefinitionResource  string `json:"compositionDefinitionResource"`  // The resource name of the composition definition. Optional, defaults to "compositiondefinitions"

	// ReleaseName is the helm release name the CALLER has resolved for this composition. REQUIRED.
	//
	// It is sent because chart-inspector used to re-derive it from the composition's
	// krateo.io/release-name LABEL, read off the live object it fetches itself — and the caller's
	// value is not always on the live object yet. #303's adoption path is exactly that case: a
	// recreated CR has no label (its absence is what triggers adoption), the cdc resolves the
	// adopted name in memory, and Observe is a pure read that must not persist it (#110, #130). So
	// chart-inspector dry-ran an install with release name "" and helm answered "no name provided",
	// which failed Observe, which meant the runtime never reached Update — the only phase that
	// would have written the label. A deadlock, retried forever (#329).
	//
	// Found by the openstack-ironic-operator-kog session, who constructed the precondition on a
	// throwaway chart and then confirmed the cause by setting the label by hand and changing
	// nothing else: the composition went from a permanent retry loop to Synced=True at revision 3.
	//
	// THE CALLER KNOWS THE NAME. A callee that re-derives what the caller already computed is
	// coupled to the caller's persistence schedule, which is not a thing a callee can see.
	ReleaseName string `json:"releaseName"`

	// RequireChartDigest: the chart is pinned by spec.chart.digest (core-provider#846). chart-inspector
	// reads the definition itself, so an inspector that predates the pin renders by version and says
	// nothing. Resources therefore asks, before the render, whether it announces CapabilityChartDigest,
	// and refuses with *MissingCapabilityError when it does not. Not sent as a query parameter.
	RequireChartDigest bool `json:"-"`
}

// ForQueryParam is the query parameter naming the cdc that asks, so chart-inspector can put it in
// the User-Agent of every Kubernetes request it makes for the render and an API server audit log
// can attribute a read to the composition AND the controller that caused it. OPTIONAL: an older cdc
// sends none and chart-inspector reads that as "unknown". A CONTRACT WITH chart-inspector
// (internal/handlers/resources/get); each module pins the literal in a test.
const ForQueryParam = "for"

var callerIdentity string

// SetCallerIdentity records who this process is, as "<deployment>/<version>", once at startup. Every
// Resources call sends it as ForQueryParam. Empty sends nothing.
func SetCallerIdentity(deployment, version string) {
	switch {
	case deployment == "":
		callerIdentity = ""
	case version == "":
		callerIdentity = deployment
	default:
		callerIdentity = deployment + "/" + version
	}
}

type ChartInspectorInterface interface {
	Resources(ctx context.Context, params Parameters) ([]Resource, error)
}

// VersionHeader is the response header chart-inspector sets to its build version on every response
// (core-provider#697). A CONTRACT WITH chart-inspector (internal/handlers.VersionHeader); the two
// modules cannot share a declaration, so each pins the literal in a test. An inspector that predates
// it sends none, and that is the version "".
const VersionHeader = "X-Chart-Inspector-Version"

// CapabilitiesHeader is the response header chart-inspector sets, on every response, to the
// comma-separated list of what it can do (core-provider#846). A CONTRACT WITH chart-inspector
// (internal/handlers.CapabilitiesHeader), pinned by a test on each side. An inspector that predates it
// sends none, which reads as no capability.
const CapabilitiesHeader = "X-Chart-Inspector-Capabilities"

// CapabilityChartDigest: chart-inspector renders a chart pinned by spec.chart.digest by digest, never
// by tag, and refuses one it cannot fetch that way.
const CapabilityChartDigest = "chart-digest"

// CapabilityPublicErrors: the error text of every answer of this chart-inspector is worded there and
// made to be shown (handlers.CapabilityPublicErrors there, pinned by a test on
// each side). Without it StatusError.Detail shows only what happened.
const CapabilityPublicErrors = "public-errors"

type ChartInspector struct {
	server     string
	httpClient *http.Client
	// onVersion, when set, is told the version header of every response Resources receives, "" for
	// a response without one.
	onVersion func(string)
}

// WithVersionObserver makes Resources report the VersionHeader of each response it receives.
func (c *ChartInspector) WithVersionObserver(f func(string)) { c.onVersion = f }

// Version asks chart-inspector for its build version through /healthz, which sets the header like
// every other response and costs no render. "" is the version of an inspector that sends none.
func (c *ChartInspector) Version(ctx context.Context) (string, error) {
	u, err := url.JoinPath(c.server, "/healthz")
	if err != nil {
		return "", fmt.Errorf("joining server url: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", fmt.Errorf("creating request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", &UnreachableError{Err: fmt.Errorf("getting chartinspector: %w", err)}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Header.Get(VersionHeader), nil
}

var _ ChartInspectorInterface = &ChartInspector{}

func NewChartInspector(server string) ChartInspector {
	// Wrap the default transport with otelhttp so the outbound request to
	// chart-inspector injects the W3C traceparent header (continuing the active
	// reconcile span) and emits a client span. When no global tracer provider /
	// propagator is registered this transport is a cheap pass-through, so the
	// off-path stays byte-identical; the unstructured-runtime installs the W3C
	// propagator unconditionally, so the active reconcile span always propagates.
	httpcli := &http.Client{
		// Rendering a large umbrella (the installer) is a helm dry-run install + a whole-cluster
		// Pass-B lookup; on a fully-deployed cluster it takes ~1 min. At 60s this client timed out and
		// the version upgrade wedged (D9, 2026-07-08). 300s matches chart-inspector's WriteTimeout.
		Timeout:   300 * time.Second,
		Transport: otelhttp.NewTransport(http.DefaultTransport),
	}

	return ChartInspector{server: server, httpClient: httpcli}
}

func (c *ChartInspector) WithHTTPClient(httpClient *http.Client) {
	c.httpClient = httpClient
}

func (c *ChartInspector) WithServer(server string) {
	c.server = server
}

// Validate refuses, before it is sent, every request chart-inspector's parameter checks would
// refuse.
//
// The set is chart-inspector's own: its /resources handler answers 400 when any of the first six is
// empty ("missing required query parameters") and, separately, when releaseName is (#329).
// ReleaseName was documented REQUIRED on Parameters and was not checked here, so an empty one went
// over the wire and came back as a 400.
//
// An incomplete request is a cdc defect, and refusing it here reports it as one (a
// *MissingParameterError, classified by type and not as "could not reach") instead of a round trip
// that comes back as an anonymous 400. The schema 400 is told apart by its own Status reason
// (StatusError.ValuesSchemaViolation, #325), not by this check.
func (c *ChartInspector) Validate(params Parameters) error {
	for _, p := range []struct{ name, value string }{
		{"compositionName", params.CompositionName},
		{"compositionNamespace", params.CompositionNamespace},
		{"compositionVersion", params.CompositionVersion},
		{"compositionResource", params.CompositionResource},
		{"compositionDefinitionName", params.CompositionDefinitionName},
		{"compositionDefinitionNamespace", params.CompositionDefinitionNamespace},
		{"releaseName", params.ReleaseName},
	} {
		if p.value == "" {
			return &MissingParameterError{Name: p.name}
		}
	}
	return nil
}

// Capabilities asks chart-inspector what it can do through /healthz, which sets CapabilitiesHeader like
// every other response and costs no render, with the build version it reported. An inspector that sends
// no header has no capability: the list is empty, which is not an error.
func (c *ChartInspector) Capabilities(ctx context.Context) (capabilities []string, version string, err error) {
	u, err := url.JoinPath(c.server, "/healthz")
	if err != nil {
		return nil, "", fmt.Errorf("joining server url: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", fmt.Errorf("creating request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", &UnreachableError{Err: fmt.Errorf("getting chartinspector: %w", err)}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return announced(resp.Header), resp.Header.Get(VersionHeader), nil
}

// announced is the list in CapabilitiesHeader.
func announced(h http.Header) (capabilities []string) {
	for _, f := range strings.Split(h.Get(CapabilitiesHeader), ",") {
		if f = strings.TrimSpace(f); f != "" {
			capabilities = append(capabilities, f)
		}
	}
	return capabilities
}

func (c *ChartInspector) Resources(ctx context.Context, params Parameters) ([]Resource, error) {
	if err := c.Validate(params); err != nil {
		return nil, fmt.Errorf("validating parameters: %w", err)
	}
	if params.RequireChartDigest {
		caps, version, err := c.Capabilities(ctx)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(caps, CapabilityChartDigest) {
			return nil, &MissingCapabilityError{Capability: CapabilityChartDigest, Version: version}
		}
	}
	u, err := url.JoinPath(c.server, "/resources")
	if err != nil {
		return nil, fmt.Errorf("joining server url: %w", err)
	}
	// Use the reconcile ctx so the otelhttp transport injects the traceparent
	// header from the active span, linking the chart-inspector server span.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	query := req.URL.Query()
	setQueryIfNotEmpty(&query, "compositionName", params.CompositionName)
	setQueryIfNotEmpty(&query, "compositionNamespace", params.CompositionNamespace)
	setQueryIfNotEmpty(&query, "compositionDefinitionName", params.CompositionDefinitionName)
	setQueryIfNotEmpty(&query, "compositionDefinitionNamespace", params.CompositionDefinitionNamespace)
	setQueryIfNotEmpty(&query, "compositionDefinitionGroup", params.CompositionDefinitionGroup)
	setQueryIfNotEmpty(&query, "compositionDefinitionVersion", params.CompositionDefinitionVersion)
	setQueryIfNotEmpty(&query, "compositionDefinitionResource", params.CompositionDefinitionResource)
	setQueryIfNotEmpty(&query, "compositionGroup", params.CompositionGroup)
	setQueryIfNotEmpty(&query, "compositionVersion", params.CompositionVersion)
	setQueryIfNotEmpty(&query, "compositionResource", params.CompositionResource)
	setQueryIfNotEmpty(&query, "releaseName", params.ReleaseName)
	setQueryIfNotEmpty(&query, ForQueryParam, callerIdentity)

	req.URL.RawQuery = query.Encode()

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, &UnreachableError{Err: fmt.Errorf("getting chartinspector: %w", err)}
	}
	if c.onVersion != nil {
		c.onVersion(resp.Header.Get(VersionHeader))
	}
	// Closed on EVERY path, as http.Client requires of a caller. This defer used to sit below the
	// non-200 return, so a refused or failed request's body was never closed.
	//
	// WHAT THAT COST IS NARROWER THAN "A LEAK", and it is stated here so nobody repeats the larger
	// claim. The non-200 arm reads the body with io.ReadAll, and both layers under this client
	// release on a read that reaches io.EOF, without a Close: net/http's bodyEOFSignal hands the
	// connection back to the pool (transport.go, readLoop's waitForBodyRead), and otelhttp's
	// wrappedBody ends the client span (otelhttp v0.70.0 transport.go). So the default transport
	// did not lose a connection per non-200. What it relied on was how two implementations behave,
	// not what their contract promises (net/http asks for the body to be read to EOF AND closed),
	// plus the arm happening to read to EOF; a transport that releases only on Close would have held
	// one per refused request.
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bbody, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, unreachableIfCut(fmt.Errorf("reading response body: %w", err))
		}

		return nil, &StatusError{Code: resp.StatusCode, Body: string(bbody), Public: slices.Contains(announced(resp.Header), CapabilityPublicErrors)}
	}

	dec := json.NewDecoder(resp.Body)

	// If inspector returns an array: stream each element
	var resources []Resource
	// expect a JSON array
	tok, err := dec.Token()
	if err != nil {
		return nil, unreachableIfCut(fmt.Errorf("decoding chartinspector response: %w", err))
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		// fall back to decode whole payload
		if err := dec.Decode(&resources); err != nil {
			return nil, unreachableIfCut(fmt.Errorf("decoding chartinspector response: %w", err))
		}
	} else {
		for dec.More() {
			var r Resource
			if err := dec.Decode(&r); err != nil {
				return nil, unreachableIfCut(fmt.Errorf("decoding chartinspector element: %w", err))
			}
			resources = append(resources, r)
		}
		// The closing ']' is REQUIRED. dec.More() is also false when the stream ends early, so without
		// this a response cut between two elements returned the elements before the cut as the whole
		// answer, and the cdc would generate RBAC from a partial list (#577).
		end, err := dec.Token()
		if err != nil {
			return nil, unreachableIfCut(fmt.Errorf("decoding chartinspector response: the array did not end: %w", err))
		}
		if delim, ok := end.(json.Delim); !ok || delim != ']' {
			return nil, fmt.Errorf("decoding chartinspector response: the array ended with %v, not ']'", end)
		}
	}

	return resources, nil
}

func setQueryIfNotEmpty(query *url.Values, key, value string) {
	if value != "" {
		query.Set(key, value)
	}
}
