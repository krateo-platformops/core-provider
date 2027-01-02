package chartinspector

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/krateo-platformops/plumbing/http/response"
	"github.com/krateo-platformops/plumbing/kubeutil/errortext"
)

// StatusError carries chart-inspector's HTTP status so a caller can tell WHOSE fault a failure is.
//
// Before this, every non-200 collapsed into a formatted string and a 422 was indistinguishable
// from a 500 — so the cdc could not act on the distinction chart-inspector had just started
// making (core-provider#265).
type StatusError struct {
	Code int
	// Body is the answer as it came. To be shown is Detail, not this.
	Body string
	// Public: the inspector announced CapabilityPublicErrors with this answer.
	Public bool
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("chart-inspector answered HTTP %d: %s", e.Code, e.Detail())
}

// Unprocessable reports a 422: the request was well-formed and chart-inspector cannot render it
// AS THINGS STAND. The canonical cause is a chart referencing an API kind the cluster does not
// serve.
//
// "AS THINGS STAND" IS THE WHOLE CONTRACT AND A CALLER MUST NOT LATCH ON IT. chart-inspector
// classifies on a REST-mapping miss, which cannot distinguish a kind that will never exist from
// one whose CRD was created moments ago and has not yet reached its RESTMapper. Treating a 422 as
// permanent would freeze a composition on a transient window — the same defect as a condition
// computed once from state nobody refreshes (#261, #273).
func (e *StatusError) Unprocessable() bool { return e.Code == http.StatusUnprocessableEntity }

// ReasonValuesSchemaViolation is the Status reason chart-inspector puts on a values-schema 400
// (#325). A CONTRACT: chart-inspector's internal/handlers/resources/get declares the same value, and
// the two modules cannot share a declaration, so each pins the literal in a test.
const ReasonValuesSchemaViolation = "ValuesSchemaViolation"

// ValuesSchemaViolation reports a 400 that chart-inspector MARKED as a values-schema violation.
//
// BY WHAT THE RESPONSE SAYS, NOT BY ELIMINATION. chart-inspector answers 400 for missing query
// parameters and a missing releaseName too, all with reason BadRequest. Classifying "any 400 this
// client could not have caused" as a schema violation would hold only while Validate and the
// server agree on every parameter, and would mislabel the next 400 cause anyone adds. A 400 without
// the reason is a refusal, and is reported as one.
func (e *StatusError) ValuesSchemaViolation() bool {
	return e.Code == http.StatusBadRequest && e.Reason() == ReasonValuesSchemaViolation
}

// Reason is the Status reason chart-inspector sent, or "" when the body is not a Status that has one.
func (e *StatusError) Reason() string {
	var st response.Status
	if err := json.Unmarshal([]byte(e.Body), &st); err != nil {
		return ""
	}
	return string(st.Reason)
}

// RefusedValue is one field that the chart's schema refused: a JSON pointer into the composition's spec, and the
// kind of fault (helm.RefusedFault).
type RefusedValue struct{ Path, Fault string }

// RefusedValues are the fields a ValuesSchemaViolation is about (#1085), in chart-inspector's order. nil when it named
// none, for any other answer, and for one that is not marked by CapabilityPublicErrors: its form is not known.
func (e *StatusError) RefusedValues() []RefusedValue {
	var st response.Status
	if !e.Public || !e.ValuesSchemaViolation() || json.Unmarshal([]byte(e.Body), &st) != nil || st.Details == nil {
		return nil
	}
	var out []RefusedValue
	for _, c := range st.Details.Causes {
		out = append(out, RefusedValue{Path: c.Field, Fault: string(c.Type)})
	}
	return out
}

// ReasonTemplateRefused is the Status reason chart-inspector puts on the 400 for a render that
// failed INSIDE the chart's templates (core-provider#583): a `fail`/`required` the chart calls, or a
// template error. A CONTRACT like ReasonValuesSchemaViolation: chart-inspector declares the same
// value, and each module pins the literal in a test.
const ReasonTemplateRefused = "TemplateRefused"

// TemplateRefused reports a 400 that chart-inspector MARKED as the chart's templates refusing the
// values. By what the response says, as for ValuesSchemaViolation.
func (e *StatusError) TemplateRefused() bool {
	return e.Code == http.StatusBadRequest && e.Reason() == ReasonTemplateRefused
}

// ReasonKindNotReadableYet is the Status reason chart-inspector puts on the 503 for a render that needs a kind it may
// not read yet (chart value chartInspector.kinds.mode on): core-provider gives it that right within seconds of the
// kind's CRD. A CONTRACT like ReasonValuesSchemaViolation: each module pins the literal in a test.
const ReasonKindNotReadableYet = "KindNotReadableYet"

// KindNotReadableYet reports that 503.
func (e *StatusError) KindNotReadableYet() bool {
	return e.Code == http.StatusServiceUnavailable && e.Reason() == ReasonKindNotReadableYet
}

// ClientSide reports any 4xx, including the ones above.
func (e *StatusError) ClientSide() bool { return e.Code >= 400 && e.Code < 500 }

// ServerSide reports a 5xx: chart-inspector itself failed and the caller's blueprint is not
// implicated.
func (e *StatusError) ServerSide() bool { return e.Code >= 500 }

// Detail is what chart-inspector SAID, in the form a person reads it in a condition, an event or a log.
//
// Two things decide. An answer marked by CapabilityPublicErrors has a text made to be read by others: the
// `message` of plumbing's response.Status comes back as it is (a JSON body quoted verbatim would bury the
// sentence in escaped quotes, #325). Any other answer has another form (an older
// chart-inspector sent helm's own text; whatever else stands in front of it may answer anything), so
// only what is recognised in it is named: for a template failure the file and the line.
func (e *StatusError) Detail() string {
	var st response.Status
	parsed := json.Unmarshal([]byte(e.Body), &st) == nil && st.Message != ""
	if e.Public && parsed {
		return st.Message
	}
	if e.Body == "" {
		return ""
	}
	const hidden = "its text is not shown here"
	if parsed {
		if s := errortext.PublicText(errors.New(st.Message), errortext.Object{}, ""); strings.HasPrefix(s, "chart template failed at ") {
			return s
		}
	}
	if e.Public {
		return hidden + ", because it is not one of chart-inspector's answers"
	}
	return hidden + ", because this chart-inspector is of an older version"
}

// AsStatusError unwraps to a *StatusError if the chain carries one.
func AsStatusError(err error) (*StatusError, bool) {
	var se *StatusError
	if errors.As(err, &se) {
		return se, true
	}
	return nil, false
}

// MissingParameterError is Validate refusing a request chart-inspector would refuse. No request was
// sent, so a caller must not report it as chart-inspector being unreachable.
type MissingParameterError struct {
	// Name is the query parameter, spelled as chart-inspector reads it.
	Name string
}

func (e *MissingParameterError) Error() string { return e.Name + " is required" }

// MissingCapabilityError is Resources refusing to ask an inspector that does not say it can honour what
// the definition requires (core-provider#846). No render was requested: asking an inspector that predates
// the digest pin would render the chart by version and look like a success. It is version skew between
// core-provider's components, not a verdict on the blueprint.
type MissingCapabilityError struct {
	// Capability is what chart-inspector would have had to announce.
	Capability string
	// Version is the build chart-inspector reported ("" for one that reports none).
	Version string
}

func (e *MissingCapabilityError) Error() string {
	v := e.Version
	if v == "" {
		v = "none reported"
	}
	return fmt.Sprintf("chart-inspector (build %s) does not announce the %q capability", v, e.Capability)
}

// UnreachableError is a request that got NO answer from chart-inspector: the dial or the exchange
// failed (refused, timed out, reset), or the response stream was cut before its end. chart-inspector
// said nothing about the composition, so a caller must not read it as a verdict on the blueprint or
// on the composition (#577: every core-provider roll refused connections for ~35 s, and the cdc
// recorded Ready=False/Unavailable on every composition reconciling in that window).
//
// NARROWER THAN "NOT A STATUS ERROR". A 200 whose body is not the protocol's JSON is an answer, a
// wrong one, and is not this: only a stream that ENDED EARLY (io.ErrUnexpectedEOF) or failed in the
// network (net.Error) while being read counts as unreachable.
type UnreachableError struct{ Err error }

func (e *UnreachableError) Error() string { return e.Err.Error() }
func (e *UnreachableError) Unwrap() error { return e.Err }

// IsUnreachable reports whether err's chain carries an *UnreachableError.
func IsUnreachable(err error) bool {
	var ue *UnreachableError
	return errors.As(err, &ue)
}

// IsNoAssessment reports whether chart-inspector said nothing about the chart or the composition: it gave no answer
// (IsUnreachable), or it may not read a kind yet.
func IsNoAssessment(err error) bool {
	se, ok := AsStatusError(err)
	return IsUnreachable(err) || ok && se.KindNotReadableYet()
}

// streamCut reports a read error that means the transport failed mid-response, not that the
// content was wrong.
func streamCut(err error) bool {
	var ne net.Error
	return errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &ne)
}

// unreachableIfCut wraps err as UnreachableError when it is a cut stream, and leaves it alone otherwise.
func unreachableIfCut(err error) error {
	if streamCut(err) {
		return &UnreachableError{Err: err}
	}
	return err
}
