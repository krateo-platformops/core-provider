// Package secretstatus gives a refused request on a Secret or a ConfigMap one fixed error text.
//
// Install puts a RoundTripper on a rest.Config. For a request on core/v1 secrets or configmaps (any method, any
// namespace, name, collection or subresource, dry-run included) whose response status is >= 400, it
// replaces the body with a fresh metav1.Status that keeps what a caller dispatches on (code, reason,
// details kind/name/group/uid, retryAfterSeconds, for each cause its type and a top-level field name,
// the name of the admission webhook that denied the request, and that a field is not declared) and no other text. It works on the
// request path because the error does not say which kind it is about. Every other response passes through
// untouched and unbuffered.
//
// This package is a byte-for-byte twin in the three Go modules (they share no code). A test compares the files.
package secretstatus

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

// maxBody is how much of an original body is read to find its Status. A longer body is not parsed.
const maxBody = 8 << 20

// Install wraps cfg's transport. It composes with any wrapper already set (the new one is the inner
// one, closest to the network, so everything above it sees the public Status only).
func Install(cfg *rest.Config) {
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper { return &Transport{Next: rt} })
}

// Transport is the RoundTripper Install adds.
type Transport struct{ Next http.RoundTripper }

// RoundTrip passes the request on and replaces the body of a refusal on Secrets.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	next := t.Next
	if next == nil {
		next = http.DefaultTransport
	}
	resp, err := next.RoundTrip(req)
	if err != nil || resp == nil || resp.StatusCode < 400 {
		return resp, err
	}
	resource, ns, name, ok := ObjectPath(req.URL.Path)
	if !ok {
		return resp, err
	}
	return replace(req.Method, resource, ns, name, resp), nil
}

func replace(method, resource, ns, name string, resp *http.Response) *http.Response {
	var st *metav1.Status
	if resp.Body != nil {
		raw := resp.Body
		var r io.Reader = io.LimitReader(raw, maxBody+1)
		readable := true
		switch strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))) {
		case "", "identity":
		case "gzip":
			if zr, err := gzip.NewReader(r); err == nil {
				r = io.LimitReader(zr, maxBody+1)
			} else {
				readable = false
			}
		default:
			readable = false // an encoding that is not decoded here: the code alone tells
		}
		var b []byte
		var err error
		if readable {
			b, err = io.ReadAll(r)
		}
		_ = raw.Close()
		if !readable {
			err = io.ErrUnexpectedEOF
		}
		if err == nil && len(b) <= maxBody {
			st = parseStatus(b)
		}
	}
	if st == nil {
		st = &metav1.Status{Code: int32(resp.StatusCode), Reason: ReasonForCode(resp.StatusCode)} // unreadable: the code alone tells
	}
	if st.Code == 0 {
		st.Code = int32(resp.StatusCode)
	}
	if st.Details == nil || st.Details.RetryAfterSeconds == 0 {
		if n, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("Retry-After")), 10, 32); err == nil && n > 0 {
			d := &metav1.StatusDetails{}
			if st.Details != nil {
				*d = *st.Details
			}
			d.RetryAfterSeconds = int32(n)
			st.Details = d
		}
	}
	pub := Public(st, Verb(method, name), KindOf(resource), ns, name)
	body := mustJSON(pub)
	h := resp.Header.Clone()
	if h == nil {
		h = http.Header{}
	}
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Del("Content-Encoding")
	out := *resp
	out.Header = h
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))
	out.TransferEncoding = nil
	out.Uncompressed = true
	return &out
}

// parseStatus reads a Status from a JSON or protobuf body; nil when it is not one.
func parseStatus(b []byte) *metav1.Status {
	obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(b, nil, nil)
	if err != nil {
		return nil
	}
	st, ok := obj.(*metav1.Status)
	if !ok {
		return nil
	}
	return st
}

func mustJSON(st *metav1.Status) []byte {
	b, err := jsonEncode(st)
	if err != nil { // cannot happen for a Status of plain strings and numbers
		return []byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"InternalError","code":500}`)
	}
	return b
}

// Verb is the request verb a method and name stand for, for the message.
func Verb(method, name string) string {
	switch strings.ToUpper(method) {
	case http.MethodPost:
		return "create"
	case http.MethodPut:
		return "update"
	case http.MethodPatch:
		return "patch"
	case http.MethodDelete:
		if name == "" {
			return "deletecollection"
		}
		return "delete"
	default:
		if name == "" {
			return "list"
		}
		return "get"
	}
}

// ReasonForCode is the Status reason of an HTTP code, for a body that is not a readable Status.
func ReasonForCode(code int) metav1.StatusReason {
	switch code {
	case 400:
		return metav1.StatusReasonBadRequest
	case 401:
		return metav1.StatusReasonUnauthorized
	case 403:
		return metav1.StatusReasonForbidden
	case 404:
		return metav1.StatusReasonNotFound
	case 405:
		return metav1.StatusReasonMethodNotAllowed
	case 406:
		return metav1.StatusReasonNotAcceptable
	case 409:
		return metav1.StatusReasonConflict
	case 410:
		return metav1.StatusReasonGone
	case 413:
		return metav1.StatusReasonRequestEntityTooLarge
	case 415:
		return metav1.StatusReasonUnsupportedMediaType
	case 422:
		return metav1.StatusReasonInvalid
	case 429:
		return metav1.StatusReasonTooManyRequests
	case 500:
		return metav1.StatusReasonInternalError
	case 503:
		return metav1.StatusReasonServiceUnavailable
	case 504:
		return metav1.StatusReasonTimeout
	}
	return metav1.StatusReasonUnknown
}

// allowedFields are the top-level names of each kind (and of a patch to one) a cause's field may keep.
var allowedFields = map[string]map[string]bool{
	"Secret":    {"data": true, "stringData": true, "type": true, "immutable": true, "metadata": true, "patch": true},
	"ConfigMap": {"data": true, "binaryData": true, "immutable": true, "metadata": true, "patch": true},
}

// KindOf is the kind of a resource ObjectPath returns.
func KindOf(resource string) string {
	if resource == "configmaps" {
		return "ConfigMap"
	}
	return "Secret"
}

// PublicField reduces a cause's field to its first path segment ("data" for "data[key]" and
// ".data.key"), and to "" unless that is a name of a top-level field of the kind.
func PublicField(kind, f string) string {
	f = strings.TrimPrefix(f, ".")
	if i := strings.IndexAny(f, ".["); i >= 0 {
		f = f[:i]
	}
	if allowedFields[kind][f] {
		return f
	}
	return ""
}

// knownReasons and knownCauseTypes are the values apimachinery names (metav1.StatusReason and
// metav1.CauseType constants, and corev1.NamespaceTerminatingCause). Anything else can be free text of a
// webhook and is left out. A test fails when apimachinery gains a constant these lack.
var knownReasons = map[metav1.StatusReason]bool{
	"": true, "Unauthorized": true, "Forbidden": true, "NotFound": true, "AlreadyExists": true, "Conflict": true,
	"Gone": true, "Invalid": true, "ServerTimeout": true, "StorageReadError": true, "Timeout": true,
	"TooManyRequests": true, "BadRequest": true, "MethodNotAllowed": true, "NotAcceptable": true,
	"RequestEntityTooLarge": true, "UnsupportedMediaType": true, "InternalError": true, "Expired": true,
	"ServiceUnavailable": true,
}

var knownCauseTypes = map[metav1.CauseType]bool{
	"": true, "FieldValueNotFound": true, "FieldValueRequired": true, "FieldValueDuplicate": true,
	"FieldValueInvalid": true, "FieldValueNotSupported": true, "FieldValueForbidden": true,
	"FieldValueTooLong": true, "FieldValueTooMany": true, "InternalError": true, "FieldValueTypeInvalid": true,
	"UnexpectedServerResponse": true, "FieldManagerConflict": true, "ResourceVersionTooLarge": true,
	"NamespaceTerminating": true,
}

func publicType(t metav1.CauseType) metav1.CauseType {
	if knownCauseTypes[t] {
		return t
	}
	return ""
}

func publicReason(r metav1.StatusReason) metav1.StatusReason {
	if knownReasons[r] {
		return r
	}
	return ""
}

// Public is the Status to hand to callers for a refusal st of a request with the given verb on the
// Secret namespace/name (either may be empty). It is built from st's code, reason, details
// kind/group/name/uid, retryAfterSeconds and each cause's type and (reduced) field; nothing else of st
// is carried over, and the message is a fixed text.
func Public(st *metav1.Status, verb, kind, namespace, name string) *metav1.Status {
	code := st.Code
	reason := publicReason(st.Reason) // an empty reason of a readable Status stays empty: callers' helpers read it
	out := &metav1.Status{
		Status: metav1.StatusFailure,
		Code:   code,
		Reason: reason,
	}
	out.Kind, out.APIVersion = "Status", "v1"
	d := &metav1.StatusDetails{Kind: strings.ToLower(kind) + "s", Name: name}
	if st.Details != nil {
		if st.Details.Kind != "" {
			d.Kind = st.Details.Kind
		}
		if st.Details.Name != "" {
			d.Name = st.Details.Name
		}
		d.Group, d.UID, d.RetryAfterSeconds = st.Details.Group, st.Details.UID, st.Details.RetryAfterSeconds
		for _, c := range st.Details.Causes {
			d.Causes = append(d.Causes, metav1.StatusCause{Type: publicType(c.Type), Field: PublicField(kind, c.Field)})
		}
	}
	out.Details = d
	ref := name
	if d.Name != "" {
		ref = d.Name
	}
	if namespace != "" {
		ref = namespace + "/" + ref
	}
	why := ""
	if reason != "" {
		why = ": " + string(reason)
	}
	out.Message = fmt.Sprintf("%s of %s %q was refused%s (%d); details withheld, the object is a %s", verb, kind, ref, why, code, kind)
	if m := webhookDenial.FindString(st.Message); m != "" {
		out.Message = m + ": " + out.Message
	}
	out.Message += undeclaredFields(kind, st.Message)
	return out
}

// undeclaredFields keeps that a server-side apply was refused for a field the kind does not have, in the
// server's own words, which are all there is to recognise it by. The name of the field came from the sender: only a
// top-level field of the kind is named.
func undeclaredFields(kind, message string) string {
	out := ""
	for _, m := range undeclaredField.FindAllStringSubmatch(message, -1) {
		path := ".(name-withheld)"
		if f := PublicField(kind, m[1]); f != "" {
			path = "." + f + path
		}
		if s := "; " + path + ": field not declared in schema"; !strings.Contains(out, s) {
			out += s
		}
	}
	return out
}

var undeclaredField = regexp.MustCompile(`(\.[^\s:]+): field not declared in schema`)

// webhookDenial is how the API server begins the message of a request an admission webhook denied; what
// follows is the webhook's own text. The beginning is kept: it names who refused, and plumbing's dry-run
// reconcile recognises a denial by it (helm/v3 admissionDenial), since such a Status has no reason.
var webhookDenial = regexp.MustCompile(`^admission webhook "[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?" denied the request`)

// ObjectPath tells whether a request path addresses core/v1 secrets or configmaps, and with which
// resource, namespace and name (namespace and name may be empty). It follows the API server's
// request-info rules after any prefix in front of "/api/v1" (a proxy or virtual cluster in
// rest.Config.Host): optionally the old "watch" segment, then "<resource>" or "namespaces/<ns>/<resource>",
// then an optional name and subresource. A namespace or another resource that happens to be named
// "secrets" does not match. Where the prefix itself holds "api/v1", every position is tried.
func ObjectPath(p string) (resource, ns, name string, ok bool) {
	seg := strings.Split(strings.Trim(p, "/"), "/")
	for i := 0; i+2 <= len(seg); i++ {
		if seg[i] != "api" || seg[i+1] != "v1" {
			continue
		}
		t := seg[i+2:]
		if len(t) > 0 && t[0] == "watch" {
			t = t[1:]
		}
		ns = ""
		if len(t) >= 3 && t[0] == "namespaces" && t[1] != "" && isObjectResource(t[2]) {
			ns, t = t[1], t[2:]
		} else if !(len(t) >= 1 && isObjectResource(t[0])) {
			continue
		}
		// t[0] is the resource; t[1] the name, t[2:] a subresource.
		if len(t) > 1 {
			name = t[1]
		}
		return t[0], ns, name, true
	}
	return "", "", "", false
}

func isObjectResource(r string) bool { return r == "secrets" || r == "configmaps" }

func jsonEncode(st *metav1.Status) ([]byte, error) { return json.Marshal(st) }
