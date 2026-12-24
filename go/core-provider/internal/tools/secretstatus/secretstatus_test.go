package secretstatus

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

// Invented values: the one in the stored object, the one in the request, a wrong one.
const (
	stored  = "STORED-VALUE-aa11"
	sent    = "SENT-VALUE-bb22"
	wrong   = "WRONG-VALUE-cc33"
	keyName = "secret-key-name-dd44"
)

func TestObjectPath(t *testing.T) {
	for _, c := range []struct {
		path, res, ns, name string
		ok                  bool
	}{
		{"/api/v1/namespaces/ns1/secrets/s1", "secrets", "ns1", "s1", true},
		{"/api/v1/namespaces/ns1/secrets", "secrets", "ns1", "", true},
		{"/api/v1/secrets", "secrets", "", "", true},
		{"/api/v1/secrets/s1", "secrets", "", "s1", true},
		{"/api/v1/watch/namespaces/ns1/secrets/s1", "secrets", "ns1", "s1", true},
		{"/api/v1/watch/secrets", "secrets", "", "", true},
		{"/api/v1/namespaces/ns1/secrets/s1/status", "secrets", "ns1", "s1", true},
		{"/k8s/clusters/c-1/api/v1/namespaces/ns1/secrets/s1", "secrets", "ns1", "s1", true},
		{"/proxy/api/v1/secrets", "secrets", "", "", true},
		{"/api/v1/api/v1/namespaces/n/secrets/x", "secrets", "n", "x", true},
		{"/prefix/api/v1/namespaces/secrets/secrets/s1", "secrets", "secrets", "s1", true},
		{"/api/v1/namespaces/ns1/configmaps/secrets", "configmaps", "ns1", "secrets", true},
		{"/api/v1/namespaces/ns1/pods/secrets", "", "", "", false},
		{"/api/v1/namespaces/secrets", "", "", "", false},
		{"/api/v1/namespaces/secrets/finalize", "", "", "", false},
		{"/api/v1/namespaces/secrets/configmaps", "configmaps", "secrets", "", true},
		{"/api/v1/namespaces/secrets/pods", "", "", "", false},

		{"/apis/example.com/v1/namespaces/ns1/secrets/s1", "", "", "", false},
		{"/apis/apps/v1/namespaces/ns1/deployments/secrets", "", "", "", false},
		{"/api/v1/namespaces/ns1/secretsx/s1", "", "", "", false},
		{"/api/v1/namespaces//secrets", "", "", "", false},
		{"/api/v2/secrets", "", "", "", false},
		{"/", "", "", "", false},
		{"/api/v1/namespaces/ns1/configmaps/c1", "configmaps", "ns1", "c1", true},
		{"/api/v1/configmaps", "configmaps", "", "", true},
		{"/x/api/v1/watch/namespaces/ns1/configmaps", "configmaps", "ns1", "", true},
		{"/api/v1/namespaces/configmaps/configmaps/c1", "configmaps", "configmaps", "c1", true},
		{"/api/v1/namespaces/configmaps", "", "", "", false},
	} {
		res, ns, name, ok := ObjectPath(c.path)
		if ok != c.ok || ns != c.ns || name != c.name || res != c.res {
			t.Errorf("ObjectPath(%q) = %q, %q, %q, %v; want %q, %q, %q, %v", c.path, res, ns, name, ok, c.res, c.ns, c.name, c.ok)
		}
	}
}

func TestPublicField(t *testing.T) {
	for in, want := range map[string]string{
		"data":                    "data",
		"data[" + keyName + "]":   "data",
		".data." + keyName:        "data",
		"data." + keyName:         "data",
		"stringData[x]":           "stringData",
		"type":                    "type",
		"immutable":               "immutable",
		"metadata.name":           "metadata",
		"metadata.annotations[a]": "metadata",
		"patch":                   "patch",
		"pasword":                 "", // a mistyped top-level name: something a person typed in
		"[" + keyName + "]":       "",
		"":                        "",
		"Data":                    "",
	} {
		if got := PublicField("Secret", in); got != want {
			t.Errorf("PublicField(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestConfigMapFieldsAndMessage(t *testing.T) {
	for in, want := range map[string]string{"data[k]": "data", "binaryData.k": "binaryData", "stringData": "", "type": "", "immutable": "immutable", "metadata": "metadata", "patch": "patch"} {
		if got := PublicField("ConfigMap", in); got != want {
			t.Errorf("PublicField(ConfigMap, %q) = %q, want %q", in, got, want)
		}
	}
	out := Public(&metav1.Status{Code: 409, Reason: "Conflict"}, "update", "ConfigMap", "ns1", "c1")
	want := `update of ConfigMap "ns1/c1" was refused: Conflict (409); details withheld, the object is a ConfigMap`
	if out.Message != want || out.Details.Kind != "configmaps" {
		t.Fatalf("%q %+v", out.Message, out.Details)
	}
}

func TestPublicKeepsWhatCallersDispatchOn(t *testing.T) {
	in := &metav1.Status{
		Status: "Failure", Code: 422, Reason: metav1.StatusReasonInvalid,
		Message: `Secret "s1" is invalid: data[` + keyName + `]: Invalid value: "` + wrong + `"`,
		Details: &metav1.StatusDetails{Name: "s1", Group: "", Kind: "Secret", UID: types.UID("u-1"), RetryAfterSeconds: 7,
			Causes: []metav1.StatusCause{{Type: metav1.CauseTypeFieldValueInvalid, Field: "data[" + keyName + "]", Message: "Invalid value: " + wrong}, {Type: "FieldValueRequired", Field: "typo"}}},
	}
	out := Public(in, "patch", "Secret", "ns1", "s1")
	if out.Code != 422 || out.Reason != metav1.StatusReasonInvalid || out.Status != "Failure" {
		t.Fatalf("code/reason/status lost: %+v", out)
	}
	d := out.Details
	if d.Name != "s1" || d.Kind != "Secret" || d.UID != "u-1" || d.RetryAfterSeconds != 7 {
		t.Fatalf("details lost: %+v", d)
	}
	if len(d.Causes) != 2 || d.Causes[0] != (metav1.StatusCause{Type: "FieldValueInvalid", Field: "data"}) || d.Causes[1] != (metav1.StatusCause{Type: "FieldValueRequired", Field: ""}) {
		t.Fatalf("causes: %+v", d.Causes)
	}
	want := `patch of Secret "ns1/s1" was refused: Invalid (422); details withheld, the object is a Secret`
	if out.Message != want {
		t.Fatalf("message %q, want %q", out.Message, want)
	}
	b, _ := json.Marshal(out)
	for _, s := range []string{wrong, keyName} {
		if strings.Contains(string(b), s) {
			t.Fatalf("%q survived in %s", s, b)
		}
	}
}

func TestPublicFillsEmptyDetails(t *testing.T) {
	out := Public(&metav1.Status{Code: 409}, "create", "Secret", "", "s9")
	if out.Reason != "" || out.Details.Kind != "secrets" || out.Details.Name != "s9" {
		t.Fatalf("%+v %+v", out, out.Details)
	}
}

// ---- the transport ----

type answer struct {
	code        int
	contentType string
	body        []byte
	header      http.Header
}

type fake struct {
	a    answer
	seen *http.Request
}

func (f *fake) RoundTrip(r *http.Request) (*http.Response, error) {
	f.seen = r
	h := http.Header{}
	for k, v := range f.a.header {
		h[k] = v
	}
	h.Set("Content-Type", f.a.contentType)
	return &http.Response{StatusCode: f.a.code, Header: h, Body: io.NopCloser(bytes.NewReader(f.a.body)),
		ContentLength: int64(len(f.a.body)), Request: r}, nil
}

// quoting is a Status as the API server makes it for a refused patch: it repeats the object.
func quoting(code int32, reason metav1.StatusReason) *metav1.Status {
	return &metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: "Failure", Code: code, Reason: reason,
		Message: `Secret "s1" is invalid: patch: Invalid value: "{\"data\":{\"` + keyName + `\":\"` + wrong + `\"},\"stringData\":{\"p\":\"` + sent + `\"}}": ` + stored,
		Details: &metav1.StatusDetails{Name: "s1", Kind: "Secret", Causes: []metav1.StatusCause{
			{Type: "FieldValueInvalid", Field: "data[" + keyName + "]", Message: "Invalid value: " + wrong}}}}
}

func jsonBody(t *testing.T, st *metav1.Status) []byte {
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func protoBody(t *testing.T, st *metav1.Status) []byte {
	var buf bytes.Buffer
	if err := protobuf.NewSerializer(scheme.Scheme, scheme.Scheme).Encode(st, &buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func do(t *testing.T, method, path string, a answer) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "https://api.example.invalid"+path, strings.NewReader("{}"))
	resp, err := (&Transport{Next: &fake{a: a}}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func notThere(t *testing.T, s string) {
	t.Helper()
	for _, v := range []string{stored, sent, wrong, keyName} {
		if strings.Contains(s, v) {
			t.Errorf("%q still in %s", v, s)
		}
	}
}

func TestTransportReplacesRefusals(t *testing.T) {
	st := quoting(422, metav1.StatusReasonInvalid)
	for _, c := range []struct {
		name, method, path string
		a                  answer
	}{
		{"merge patch", "PATCH", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 422, contentType: "application/json", body: jsonBody(t, st)}},
		{"strategic patch", "PATCH", "/api/v1/namespaces/ns1/secrets/s1?dryRun=All", answer{code: 422, contentType: "application/json", body: jsonBody(t, st)}},
		{"put", "PUT", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 422, contentType: "application/json", body: jsonBody(t, st)}},
		{"post", "POST", "/api/v1/namespaces/ns1/secrets", answer{code: 422, contentType: "application/json", body: jsonBody(t, st)}},
		{"delete collection", "DELETE", "/api/v1/namespaces/ns1/secrets", answer{code: 422, contentType: "application/json", body: jsonBody(t, st)}},
		{"read", "GET", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 422, contentType: "application/json", body: jsonBody(t, st)}},
		{"base path", "PATCH", "/k8s/clusters/c-1/api/v1/namespaces/ns1/secrets/s1", answer{code: 422, contentType: "application/json", body: jsonBody(t, st)}},
		{"protobuf", "PATCH", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 422, contentType: "application/vnd.kubernetes.protobuf", body: protoBody(t, st)}},
		{"not a Status", "PATCH", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 422, contentType: "text/html", body: []byte("<html>" + stored + sent + wrong + keyName + "</html>")}},
		{"garbage json", "PUT", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 422, contentType: "application/json", body: []byte(`{"data":"` + stored + wrong + keyName + sent)}},
		{"empty", "PUT", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 422, contentType: "application/json"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp, body := do(t, c.method, c.path, c.a)
			notThere(t, body)
			if resp.StatusCode != 422 || resp.Header.Get("Content-Type") != "application/json" || resp.ContentLength != int64(len(body)) || resp.Header.Get("Content-Length") != itoa(len(body)) {
				t.Errorf("response framing: %d %q %d %q (body %d)", resp.StatusCode, resp.Header.Get("Content-Type"), resp.ContentLength, resp.Header.Get("Content-Length"), len(body))
			}
			var got metav1.Status
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatal(err)
			}
			if got.Reason != metav1.StatusReasonInvalid || got.Code != 422 || got.Kind != "Status" {
				t.Errorf("status: %+v", got)
			}
			wantVerb := map[string]string{"merge patch": "patch", "strategic patch": "patch", "put": "update", "post": "create", "delete collection": "deletecollection", "read": "get", "base path": "patch", "protobuf": "patch", "not a Status": "patch", "garbage json": "update", "empty": "update"}[c.name]
			if !strings.HasPrefix(got.Message, wantVerb+" of Secret ") {
				t.Errorf("message %q does not start with the verb %q", got.Message, wantVerb)
			}
			if got.Details == nil || got.Details.Kind == "" {
				t.Errorf("details.kind lost: %+v", got.Details)
			}
			if !strings.Contains(got.Message, "details withheld, the object is a Secret") {
				t.Errorf("message %q", got.Message)
			}
		})
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestTransportKeepsCausesAsTypes(t *testing.T) {
	_, body := do(t, "PATCH", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 422, contentType: "application/json", body: jsonBody(t, quoting(422, metav1.StatusReasonInvalid))})
	var got metav1.Status
	_ = json.Unmarshal([]byte(body), &got)
	if got.Details == nil || len(got.Details.Causes) != 1 || got.Details.Causes[0].Type != "FieldValueInvalid" || got.Details.Causes[0].Field != "data" || got.Details.Causes[0].Message != "" {
		t.Fatalf("causes: %+v", got.Details)
	}
}

func TestTransportReasonFromCodeWhenNotAStatus(t *testing.T) {
	for code, want := range map[int]metav1.StatusReason{409: "Conflict", 403: "Forbidden", 404: "NotFound", 429: "TooManyRequests", 500: "InternalError", 422: "Invalid"} {
		_, body := do(t, "PATCH", "/api/v1/namespaces/ns1/secrets/s1", answer{code: code, contentType: "text/plain", body: []byte(wrong)})
		var got metav1.Status
		_ = json.Unmarshal([]byte(body), &got)
		if got.Reason != want || int(got.Code) != code {
			t.Errorf("code %d: %+v", code, got)
		}
	}
}

func TestTransportKeepsRetryAfter(t *testing.T) {
	resp, body := do(t, "PATCH", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 429, contentType: "text/plain", body: []byte(wrong), header: http.Header{"Retry-After": {"9"}}})
	var got metav1.Status
	_ = json.Unmarshal([]byte(body), &got)
	if resp.Header.Get("Retry-After") != "9" || got.Details == nil || got.Details.RetryAfterSeconds != 9 {
		t.Fatalf("retry-after: header %q details %+v", resp.Header.Get("Retry-After"), got.Details)
	}
	// A number the Status field cannot hold is left out of it, never cut to another number (4294967301 would read 5).
	for _, v := range []string{"4294967301", "2147483648", "-3", "soon"} {
		_, body := do(t, "PATCH", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 429, contentType: "text/plain", body: []byte(wrong), header: http.Header{"Retry-After": {v}}})
		var got metav1.Status
		if err := json.Unmarshal([]byte(body), &got); err != nil || got.Details == nil || got.Details.RetryAfterSeconds != 0 {
			t.Errorf("Retry-After %q: %v, details %+v, want no delay", v, err, got.Details)
		}
	}
}

func TestTransportGzip(t *testing.T) {
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	// AlreadyExists with a uid: what the code (409) alone would not say, so only a decoded body gives it.
	st := quoting(409, metav1.StatusReasonAlreadyExists)
	st.Details.UID = "uid-gz-1"
	_, _ = w.Write(jsonBody(t, st))
	_ = w.Close()
	resp, body := do(t, "PUT", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 409, contentType: "application/json", body: z.Bytes(), header: http.Header{"Content-Encoding": {"gzip"}}})
	notThere(t, body)
	var got metav1.Status
	if err := json.Unmarshal([]byte(body), &got); err != nil || got.Reason != "AlreadyExists" || got.Details == nil || got.Details.UID != "uid-gz-1" || resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("%v %+v %q", err, got, resp.Header.Get("Content-Encoding"))
	}
}

type closing struct {
	io.Reader
	closed bool
}

func (c *closing) Close() error { c.closed = true; return nil }

func TestTransportClosesTheOriginalBody(t *testing.T) {
	orig := &closing{Reader: bytes.NewReader(jsonBody(t, quoting(409, "Conflict")))}
	rt := &Transport{Next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 409, Header: http.Header{}, Body: orig}, nil
	})}
	req, _ := http.NewRequest("PUT", "https://x.invalid/api/v1/namespaces/n/secrets/s", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if !orig.closed {
		t.Fatal("the original body was not closed")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTransportLeavesTheRestUntouched(t *testing.T) {
	q := jsonBody(t, quoting(422, "Invalid"))
	// refusals on other resources, look-alike paths
	for _, p := range []string{
		"/api/v1/namespaces/ns1/pods/secrets", "/api/v1/namespaces/secrets",
		"/apis/example.com/v1/namespaces/ns1/things/s1", "/api/v1/namespaces/secrets/pods/x",
	} {
		_, body := do(t, "PATCH", p, answer{code: 422, contentType: "application/json", body: q})
		if body != string(q) {
			t.Errorf("%s was rewritten: %s", p, body)
		}
	}
	// success, reads and watches: the very same response, its body not read
	for _, m := range []string{"GET", "POST", "PATCH", "PUT", "DELETE"} {
		for _, code := range []int{200, 201, 204, 304} {
			body := &closing{Reader: strings.NewReader("stream")}
			orig := &http.Response{StatusCode: code, Header: http.Header{}, Body: body}
			rt := &Transport{Next: roundTripFunc(func(*http.Request) (*http.Response, error) { return orig, nil })}
			req, _ := http.NewRequest(m, "https://x.invalid/api/v1/namespaces/n/secrets/s?watch=true", nil)
			got, err := rt.RoundTrip(req)
			if err != nil || got != orig || got.Body != io.ReadCloser(body) {
				t.Fatalf("%s %d: response replaced (%v)", m, code, err)
			}
			if body.closed {
				t.Fatalf("%s %d: body closed by the wrapper", m, code)
			}
		}
	}
}

func TestTransportPassesErrors(t *testing.T) {
	rt := &Transport{Next: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })}
	req, _ := http.NewRequest("GET", "https://x.invalid/api/v1/secrets", nil)
	if _, err := rt.RoundTrip(req); err != io.ErrUnexpectedEOF {
		t.Fatalf("%v", err)
	}
}

// Through a real client: every patch type, and the helpers callers use.
func TestClientErrors(t *testing.T) {
	for _, c := range []struct {
		code   int32
		reason metav1.StatusReason
		is     func(error) bool
	}{
		{409, metav1.StatusReasonConflict, apierrors.IsConflict},
		{422, metav1.StatusReasonInvalid, apierrors.IsInvalid},
		{403, metav1.StatusReasonForbidden, apierrors.IsForbidden},
		{404, metav1.StatusReasonNotFound, apierrors.IsNotFound},
		{409, metav1.StatusReasonAlreadyExists, apierrors.IsAlreadyExists},
		{429, metav1.StatusReasonTooManyRequests, apierrors.IsTooManyRequests},
	} {
		for _, proto := range []bool{false, true} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				st := quoting(c.code, c.reason)
				if proto {
					w.Header().Set("Content-Type", "application/vnd.kubernetes.protobuf")
					w.WriteHeader(int(c.code))
					_, _ = w.Write(protoBody(t, st))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(int(c.code))
				_, _ = w.Write(jsonBody(t, st))
			}))
			cfg := &rest.Config{Host: srv.URL + "/some/prefix"}
			Install(cfg)
			cs := kubernetes.NewForConfigOrDie(cfg)
			s := cs.CoreV1().Secrets("ns1")
			ctx := context.Background()
			var errs []error
			for _, pt := range []types.PatchType{types.JSONPatchType, types.MergePatchType, types.StrategicMergePatchType, types.ApplyPatchType} {
				_, err := s.Patch(ctx, "s1", pt, []byte(`{"stringData":{"p":"`+sent+`"}}`), metav1.PatchOptions{})
				errs = append(errs, err)
			}
			_, err := s.Update(ctx, nil2(), metav1.UpdateOptions{})
			errs = append(errs, err)
			_, err = s.Create(ctx, nil2(), metav1.CreateOptions{})
			errs = append(errs, err)
			errs = append(errs, s.Delete(ctx, "s1", metav1.DeleteOptions{}), s.DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{}))
			_, err = s.Get(ctx, "s1", metav1.GetOptions{})
			errs = append(errs, err)
			for i, err := range errs {
				if err == nil {
					t.Fatalf("%s proto=%v #%d: no error", c.reason, proto, i)
				}
				notThere(t, err.Error())
				if !c.is(err) {
					t.Errorf("%s proto=%v #%d: helper false for %v", c.reason, proto, i, err)
				}
			}
			srv.Close()
		}
	}
}

func nil2() *corev1.Secret { return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s1"}} }

func TestVerb(t *testing.T) {
	for _, c := range []struct{ m, n, want string }{
		{"POST", "", "create"}, {"PUT", "s", "update"}, {"PATCH", "s", "patch"}, {"DELETE", "s", "delete"},
		{"DELETE", "", "deletecollection"}, {"GET", "s", "get"}, {"GET", "", "list"},
	} {
		if got := Verb(c.m, c.n); got != c.want {
			t.Errorf("Verb(%s, %q) = %q, want %q", c.m, c.n, got, c.want)
		}
	}
}

// A body the wrapper cannot decode is never passed on, and the answer never claims an encoding.
func TestTransportUndecodableEncodings(t *testing.T) {
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	_, _ = w.Write(jsonBody(t, quoting(409, metav1.StatusReasonConflict)))
	_ = w.Close()
	for name, c := range map[string]struct {
		enc  string
		body []byte
	}{
		"gzip":            {"gzip", z.Bytes()},
		"gzip, uppercase": {"GZIP", z.Bytes()},
		"broken gzip":     {"gzip", []byte("not gzip " + wrong + stored)},
		"deflate":         {"deflate", jsonBody(t, quoting(409, metav1.StatusReasonConflict))},
		"br":              {"br", []byte(wrong + sent)},
		"identity":        {"identity", jsonBody(t, quoting(409, metav1.StatusReasonConflict))},
	} {
		t.Run(name, func(t *testing.T) {
			resp, body := do(t, "PUT", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 409, contentType: "application/json", body: c.body, header: http.Header{"Content-Encoding": {c.enc}, "Content-Length": {"7"}}})
			notThere(t, body)
			var got metav1.Status
			if err := json.Unmarshal([]byte(body), &got); err != nil || got.Reason != "Conflict" || got.Code != 409 {
				t.Fatalf("%v %s", err, body)
			}
			if resp.Header.Get("Content-Encoding") != "" || resp.Header.Get("Content-Length") != itoa(len(body)) ||
				resp.ContentLength != int64(len(body)) || len(resp.TransferEncoding) != 0 || !resp.Uncompressed {
				t.Errorf("framing: enc %q len %q/%d te %v unc %v (body %d)", resp.Header.Get("Content-Encoding"), resp.Header.Get("Content-Length"), resp.ContentLength, resp.TransferEncoding, resp.Uncompressed, len(body))
			}
		})
	}
}

// A compressed body of a gzip bomb size is not read past the limit.
func TestTransportBodyLimit(t *testing.T) {
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	_, _ = w.Write(bytes.Repeat([]byte("a"), maxBody+10))
	_ = w.Close()
	_, body := do(t, "PUT", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 500, contentType: "application/json", body: z.Bytes(), header: http.Header{"Content-Encoding": {"gzip"}}})
	if len(body) > 1000 || !strings.Contains(body, "InternalError") {
		t.Fatalf("%d bytes: %.200s", len(body), body)
	}
}

// What a caller dispatches on survives through a real client: kind, code, reason, the retry delay.
func TestClientKeepsDetailsAndRetryDelay(t *testing.T) {
	st := quoting(429, metav1.StatusReasonTooManyRequests)
	st.Details.RetryAfterSeconds = 3
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		_, _ = w.Write(jsonBody(t, st))
	}))
	defer srv.Close()
	cfg := &rest.Config{Host: srv.URL}
	Install(cfg)
	cfg.QPS, cfg.Burst = -1, -1
	cs := kubernetes.NewForConfigOrDie(cfg)
	_, err := cs.CoreV1().Secrets("ns1").Patch(context.Background(), "s1", types.MergePatchType, []byte(`{}`), metav1.PatchOptions{})
	if !apierrors.IsTooManyRequests(err) {
		t.Fatalf("%v", err)
	}
	if secs, ok := apierrors.SuggestsClientDelay(err); !ok || secs != 3 {
		t.Fatalf("delay %d %v", secs, ok)
	}
	if s := err.(apierrors.APIStatus).Status(); s.Code != 429 || s.Details == nil || s.Details.Kind != "Secret" || s.Details.Name != "s1" {
		t.Fatalf("%+v", s)
	}
}

// A watch is delivered event by event: the first event reaches the client while the stream stays open.
func TestWatchIsNotBuffered(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"type":"ADDED","object":{"kind":"Secret","apiVersion":"v1","metadata":{"name":"s1","namespace":"ns1","resourceVersion":"1"}}}` + "\n"))
		w.(http.Flusher).Flush()
		<-release // the stream stays open until the test has seen the first event
	}))
	defer srv.Close()
	defer close(release)
	cfg := &rest.Config{Host: srv.URL}
	Install(cfg)
	cs := kubernetes.NewForConfigOrDie(cfg)
	w, err := cs.CoreV1().Secrets("ns1").Watch(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	select {
	case ev := <-w.ResultChan():
		if ev.Type != "ADDED" {
			t.Fatalf("%+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event while the stream is open: the body is buffered")
	}
}

func TestTransportCoversConfigMaps(t *testing.T) {
	st := quoting(409, metav1.StatusReasonConflict)
	for _, m := range []string{"GET", "PUT", "PATCH", "POST", "DELETE"} {
		_, body := do(t, m, "/api/v1/namespaces/ns1/configmaps/c1", answer{code: 409, contentType: "application/json", body: jsonBody(t, st)})
		notThere(t, body)
		var got metav1.Status
		if err := json.Unmarshal([]byte(body), &got); err != nil || got.Reason != "Conflict" || !strings.HasSuffix(got.Message, "the object is a ConfigMap") {
			t.Errorf("%s: %v %+v", m, err, got)
		}
	}
}

// The lists of known values are complete: apimachinery's own constants are read from its source.
func TestKnownValuesCoverApimachinery(t *testing.T) {
	out, err := exec.Command("go", "list", "-f", "{{.Dir}}", "k8s.io/apimachinery/pkg/apis/meta/v1").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	dir := strings.TrimSpace(string(out))
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, dir+"/types.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var reasons, causes []string
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, sp := range g.Specs {
			vs := sp.(*ast.ValueSpec)
			id, ok := vs.Type.(*ast.Ident)
			if !ok || len(vs.Values) != 1 {
				continue
			}
			lit, ok := vs.Values[0].(*ast.BasicLit)
			if !ok {
				continue
			}
			v := strings.Trim(lit.Value, `"`)
			switch id.Name {
			case "StatusReason":
				reasons = append(reasons, v)
			case "CauseType":
				causes = append(causes, v)
			}
		}
	}
	if len(reasons) < 15 || len(causes) < 10 {
		t.Fatalf("read %d reasons and %d cause types from %s/types.go: the parse found too few", len(reasons), len(causes), dir)
	}
	for _, r := range reasons {
		if !knownReasons[metav1.StatusReason(r)] {
			t.Errorf("apimachinery has the reason %q; knownReasons lacks it", r)
		}
	}
	for _, c := range causes {
		if !knownCauseTypes[metav1.CauseType(c)] {
			t.Errorf("apimachinery has the cause type %q; knownCauseTypes lacks it", c)
		}
	}
	if !knownCauseTypes[corev1.NamespaceTerminatingCause] {
		t.Error("NamespaceTerminatingCause is not known")
	}
}

func TestFreeTextReasonAndCauseTypeAreDropped(t *testing.T) {
	out := Public(&metav1.Status{Code: 403, Reason: "denied by policy " + wrong, Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: metav1.CauseType("free " + sent), Field: "data"}}}}, "update", "Secret", "n", "s")
	b, _ := json.Marshal(out)
	notThere(t, string(b))
	if out.Reason != "" || out.Details.Causes[0].Type != "" || out.Details.Causes[0].Field != "data" {
		t.Fatalf("%+v", out)
	}
}

// Every helper callers use answers the same on the public Status as on the original, for every known
// reason with every code, with and without the namespace-terminating cause.
func TestHelpersAnswerTheSame(t *testing.T) {
	helpers := map[string]func(error) bool{
		"NotFound": apierrors.IsNotFound, "AlreadyExists": apierrors.IsAlreadyExists, "Conflict": apierrors.IsConflict,
		"Invalid": apierrors.IsInvalid, "Forbidden": apierrors.IsForbidden, "Unauthorized": apierrors.IsUnauthorized,
		"TooManyRequests": apierrors.IsTooManyRequests, "ServiceUnavailable": apierrors.IsServiceUnavailable,
		"Timeout": apierrors.IsTimeout, "ServerTimeout": apierrors.IsServerTimeout, "Gone": apierrors.IsGone,
		"Expired": apierrors.IsResourceExpired, "Internal": apierrors.IsInternalError, "BadRequest": apierrors.IsBadRequest,
		"MethodNotSupported": apierrors.IsMethodNotSupported, "NotAcceptable": apierrors.IsNotAcceptable,
		"TooLarge": apierrors.IsRequestEntityTooLargeError, "UnsupportedMedia": apierrors.IsUnsupportedMediaType,
		"UnexpectedServer": apierrors.IsUnexpectedServerError, "StoreRead": apierrors.IsStoreReadError,
		"Terminating": func(err error) bool { return apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) },
		"Delay":       func(err error) bool { s, ok := apierrors.SuggestsClientDelay(err); return ok && s == 4 },
	}
	n := 0
	for r := range knownReasons {
		for _, code := range []int32{400, 401, 403, 404, 405, 406, 409, 410, 413, 415, 422, 429, 500, 503, 504} {
			for _, term := range []bool{false, true} {
				st := &metav1.Status{Status: "Failure", Code: code, Reason: r, Message: wrong, Details: &metav1.StatusDetails{Name: "s", Kind: "Secret", RetryAfterSeconds: 4}}
				if term {
					st.Details.Causes = []metav1.StatusCause{{Type: corev1.NamespaceTerminatingCause, Message: wrong}}
				}
				before := apierrors.FromObject(st)
				after := apierrors.FromObject(Public(st, "update", "Secret", "n", "s"))
				for name, h := range helpers {
					n++
					if h(before) != h(after) {
						t.Errorf("Is%s differs for reason %q code %d terminating=%v: before %v after %v", name, r, code, term, h(before), h(after))
					}
				}
			}
		}
	}
	if n == 0 {
		t.Fatal("nothing compared")
	}
}

// A readable Status with an empty reason (server-side apply answers 500 so) keeps it empty; a body that
// is not a Status gets the reason of its code. A webhook's refusal carries its free text in message.
func TestEmptyReasonAndWebhookText(t *testing.T) {
	st := &metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: "Failure", Code: 500, Message: `failed to create typed patch object: .data.password: expected string, got ` + wrong}
	_, body := do(t, "PATCH", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 500, contentType: "application/json", body: jsonBody(t, st)})
	notThere(t, body)
	var got metav1.Status
	_ = json.Unmarshal([]byte(body), &got)
	if got.Reason != "" || got.Code != 500 || got.Message != `patch of Secret "ns1/s1" was refused (500); details withheld, the object is a Secret` {
		t.Fatalf("%+v", got)
	}
	wh := &metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: "Failure", Code: 403, Reason: metav1.StatusReasonForbidden,
		Message: `admission webhook "x.example" denied the request: value ` + stored + ` is not allowed`}
	_, body = do(t, "PUT", "/api/v1/namespaces/ns1/secrets/s1", answer{code: 403, contentType: "application/json", body: jsonBody(t, wh)})
	notThere(t, body)
	_ = json.Unmarshal([]byte(body), &got)
	if got.Reason != "Forbidden" || got.Message != `admission webhook "x.example" denied the request: update of Secret "ns1/s1" was refused: Forbidden (403); details withheld, the object is a Secret` {
		t.Fatalf("%+v", got)
	}
}

// details.kind and name come from the request when the server's details are empty (merge and JSON patch).
func TestDetailsFromTheRequestPath(t *testing.T) {
	st := quoting(422, metav1.StatusReasonInvalid)
	st.Details = &metav1.StatusDetails{Causes: st.Details.Causes}
	_, body := do(t, "PATCH", "/api/v1/namespaces/ns1/secrets/s7", answer{code: 422, contentType: "application/json", body: jsonBody(t, st)})
	var got metav1.Status
	_ = json.Unmarshal([]byte(body), &got)
	if got.Details == nil || got.Details.Kind != "secrets" || got.Details.Name != "s7" || got.Details.Group != "" {
		t.Fatalf("%+v", got.Details)
	}
	notThere(t, body)
}

// The API server's own words in front of a webhook's text name the webhook and stay; the webhook's text,
// and anything that only resembles that beginning, does not.
func TestWebhookDenialKeepsTheWebhooksName(t *testing.T) {
	const begin = `admission webhook "validate.kyverno.svc-fail" denied the request`
	for _, c := range []struct {
		name, message string
		want          bool
	}{
		{"denial", begin + ": password " + sent + " is too short", true},
		{"denial without a text", begin, true},
		{"not at the beginning", sent + " " + begin, false},
		{"a name that is not one", `admission webhook "` + sent + `" denied the request: no`, false},
		{"a policy", `secrets "s1" is forbidden: ValidatingAdmissionPolicy 'p' denied request: ` + sent, false},
	} {
		got := Public(&metav1.Status{Code: 403, Message: c.message}, "patch", "Secret", "ns1", "s1").Message
		if strings.Contains(got, sent) {
			t.Errorf("%s: %q repeats a value", c.name, got)
		}
		if strings.HasPrefix(got, begin+": ") != c.want {
			t.Errorf("%s: got %q, webhook named: want %v", c.name, got, c.want)
		}
		if !strings.Contains(got, "details withheld, the object is a Secret") {
			t.Errorf("%s: %q lacks the fixed text", c.name, got)
		}
	}
}

// A server-side apply with a field the kind does not have answers 500 with no reason: the words are what
// callers recognise it by. The field's name can be a mistyped value.
func TestAnUndeclaredFieldStaysRecognisable(t *testing.T) {
	st := &metav1.Status{Code: 500, Message: "failed to create typed patch object (ns1/s1; /v1, Kind=Secret): errors:\n  .hunter2: field not declared in schema\n" +
		"  .hunter3: field not declared in schema\n  .metadata.hunter4: field not declared in schema"}
	got := Public(st, "patch", "Secret", "ns1", "s1").Message
	want := `patch of Secret "ns1/s1" was refused (500); details withheld, the object is a Secret; .(name-withheld): field not declared in schema; .metadata.(name-withheld): field not declared in schema`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
