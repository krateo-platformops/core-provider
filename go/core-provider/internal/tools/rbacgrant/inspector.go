package rbacgrant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// This file is core-provider's client of chart-inspector's GET /resources, with the SAME request shape
// the composition-dynamic-controller sends today
// (go/composition-dynamic-controller/internal/chartinspector): the same query parameters, the same
// response. The cdc's package is internal to another module, so the shape is copied, and
// inspector_test.go pins every query key to the handler that reads it
// (go/chart-inspector/internal/handlers/resources/get). The trigger carries no values: chart-inspector
// itself GETs the composition and renders its values, so nothing a cdc could shape reaches the granter.

// Resource is one observed (group, resource, namespace) with the verbs chart-inspector's tracer stamps.
type Resource struct {
	Group     string   `json:"group"`
	Version   string   `json:"version"`
	Resource  string   `json:"resource"`
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"`
	Verbs     []string `json:"verbs,omitempty"`
	// RoleRef is the role a RoleBinding or ClusterRoleBinding names (#942), set by chart-inspector from the
	// rendered manifest for those two kinds only. Nil means unknown (an older inspector, or not a
	// binding): the granter then grants nothing for the binding and does not guess.
	RoleRef *RoleRef `json:"roleRef,omitempty"`
}

// RoleRef is a binding's roleRef as chart-inspector reports it.
type RoleRef struct {
	APIGroup string `json:"apiGroup,omitempty"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
}

// Parameters is the /resources query. Every field but the three Definition GVR parts and
// CompositionGroup is required by chart-inspector.
type Parameters struct {
	CompositionName                string
	CompositionNamespace           string
	CompositionGroup               string
	CompositionVersion             string
	CompositionResource            string
	CompositionDefinitionName      string
	CompositionDefinitionNamespace string
	CompositionDefinitionGroup     string
	CompositionDefinitionVersion   string
	CompositionDefinitionResource  string
	// ReleaseName is the helm release name; required (#329).
	ReleaseName string
}

// CallerIdentity is what the granter sends as chart-inspector's `for` parameter (audit-only: it goes in
// the User-Agent of chart-inspector's Kubernetes requests).
const CallerIdentity = "core-provider-granter"

// Query is the parameter set, in the names chart-inspector reads.
func (p Parameters) Query() url.Values {
	q := url.Values{}
	set := func(k, v string) {
		if v != "" {
			q.Set(k, v)
		}
	}
	set("compositionName", p.CompositionName)
	set("compositionNamespace", p.CompositionNamespace)
	set("compositionDefinitionName", p.CompositionDefinitionName)
	set("compositionDefinitionNamespace", p.CompositionDefinitionNamespace)
	set("compositionDefinitionGroup", p.CompositionDefinitionGroup)
	set("compositionDefinitionVersion", p.CompositionDefinitionVersion)
	set("compositionDefinitionResource", p.CompositionDefinitionResource)
	set("compositionGroup", p.CompositionGroup)
	set("compositionVersion", p.CompositionVersion)
	set("compositionResource", p.CompositionResource)
	set("releaseName", p.ReleaseName)
	set("for", CallerIdentity)
	return q
}

// Validate refuses a request chart-inspector would refuse, before it is sent.
func (p Parameters) Validate() error {
	for _, f := range []struct{ name, value string }{
		{"compositionName", p.CompositionName},
		{"compositionNamespace", p.CompositionNamespace},
		{"compositionVersion", p.CompositionVersion},
		{"compositionResource", p.CompositionResource},
		{"compositionDefinitionName", p.CompositionDefinitionName},
		{"compositionDefinitionNamespace", p.CompositionDefinitionNamespace},
		{"releaseName", p.ReleaseName},
	} {
		if f.value == "" {
			return &MissingParameterError{Name: f.name}
		}
	}
	return nil
}

// MissingParameterError is Validate refusing a request; nothing was sent.
type MissingParameterError struct{ Name string }

func (e *MissingParameterError) Error() string { return e.Name + " is required" }

// StatusError is a non-200 answer: chart-inspector said something about this composition.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("chart-inspector answered %d: %s", e.Code, e.Body)
}

// UnreachableError is no answer at all (dial failed, timed out, stream cut). It is not a verdict on
// the composition.
type UnreachableError struct{ Err error }

func (e *UnreachableError) Error() string { return e.Err.Error() }
func (e *UnreachableError) Unwrap() error { return e.Err }

// IsUnreachable reports whether err's chain carries an *UnreachableError.
func IsUnreachable(err error) bool {
	var ue *UnreachableError
	return errors.As(err, &ue)
}

// Inspector is the chart-inspector client the granter calls.
type Inspector interface {
	Resources(ctx context.Context, p Parameters) ([]Resource, error)
}

// HTTPInspector is the production Inspector.
type HTTPInspector struct {
	Server string
	Client *http.Client
}

// NewHTTPInspector builds the client with the cdc's 300 s timeout (chart-inspector's WriteTimeout; an
// umbrella chart's render takes about a minute).
func NewHTTPInspector(server string) *HTTPInspector {
	return &HTTPInspector{Server: server, Client: &http.Client{Timeout: 300 * time.Second}}
}

var _ Inspector = (*HTTPInspector)(nil)

// Resources asks chart-inspector for the resources the composition's release touches.
func (c *HTTPInspector) Resources(ctx context.Context, p Parameters) ([]Resource, error) {
	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("validating parameters: %w", err)
	}
	u, err := url.JoinPath(c.Server, "/resources")
	if err != nil {
		return nil, fmt.Errorf("joining server url: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.URL.RawQuery = p.Query().Encode()
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, &UnreachableError{Err: fmt.Errorf("getting chart-inspector: %w", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, cutAsUnreachable(fmt.Errorf("reading response body: %w", err))
		}
		return nil, &StatusError{Code: resp.StatusCode, Body: string(b)}
	}
	// The whole array, and its closing ']' REQUIRED: a response cut between two elements must not be
	// taken as the whole answer (the cdc's #577), because a partial rule set read as complete would be
	// compared as if it were.
	dec := json.NewDecoder(resp.Body)
	tok, err := dec.Token()
	if err != nil {
		return nil, cutAsUnreachable(fmt.Errorf("decoding chart-inspector response: %w", err))
	}
	var out []Resource
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, fmt.Errorf("decoding chart-inspector response: expected an array, got %v", tok)
	}
	for dec.More() {
		var r Resource
		if err := dec.Decode(&r); err != nil {
			return nil, cutAsUnreachable(fmt.Errorf("decoding chart-inspector element: %w", err))
		}
		out = append(out, r)
	}
	end, err := dec.Token()
	if err != nil {
		return nil, cutAsUnreachable(fmt.Errorf("decoding chart-inspector response: the array did not end: %w", err))
	}
	if d, ok := end.(json.Delim); !ok || d != ']' {
		return nil, fmt.Errorf("decoding chart-inspector response: the array ended with %v, not ']'", end)
	}
	return out, nil
}

func cutAsUnreachable(err error) error {
	var ne net.Error
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &ne) {
		return &UnreachableError{Err: err}
	}
	return err
}
