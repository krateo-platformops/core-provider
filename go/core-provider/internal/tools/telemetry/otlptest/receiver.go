// Package otlptest is a real OTLP/HTTP logs receiver for tests (httptest): it decodes what the
// exporter sends and counts the log records that arrive. Used by tests only.
package otlptest

import (
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"
)

// Receiver answers OTLP/HTTP log exports. Its behaviour is switched at any time with SetStatus,
// SetPartial and Block/Unblock; the default is 200 with nothing rejected.
type Receiver struct {
	Server *httptest.Server

	mu       sync.Mutex
	status   int
	rejected int64
	gate     chan struct{} // non-nil: requests wait here until Unblock
	requests int
	records  []Record
}

// Record is one log record that arrived.
type Record struct {
	EventName string
	Body      string
	Attrs     map[string]string
}

// New starts a receiver, closed with the test.
func New(t testing.TB) *Receiver { return NewAt(t, "127.0.0.1:0") }

// NewAt is New at addr: a receiver that comes back where another one was.
func NewAt(t testing.TB, addr string) *Receiver {
	t.Helper()
	r := &Receiver{status: http.StatusOK}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	r.Server = httptest.NewUnstartedServer(http.HandlerFunc(r.serve))
	_ = r.Server.Listener.Close()
	r.Server.Listener = l
	r.Server.Start()
	t.Cleanup(func() {
		r.Unblock()
		r.Server.Close()
	})
	return r
}

// URL is the receiver's base address (use it as OTEL_EXPORTER_OTLP_ENDPOINT).
func (r *Receiver) URL() string { return r.Server.URL }

// SetStatus makes every following export answer with code (200 accepts).
func (r *Receiver) SetStatus(code int) { r.mu.Lock(); r.status = code; r.mu.Unlock() }

// SetPartial makes every following successful export answer a partial success rejecting n records.
func (r *Receiver) SetPartial(n int64) { r.mu.Lock(); r.rejected = n; r.mu.Unlock() }

// Block makes every following request wait until Unblock (or the end of the test).
func (r *Receiver) Block() {
	r.mu.Lock()
	if r.gate == nil {
		r.gate = make(chan struct{})
	}
	r.mu.Unlock()
}

// Unblock releases the requests waiting since Block.
func (r *Receiver) Unblock() {
	r.mu.Lock()
	g := r.gate
	r.gate = nil
	r.mu.Unlock()
	if g != nil {
		close(g)
	}
}

// Requests is the number of export requests received, answered or not.
func (r *Receiver) Requests() int { r.mu.Lock(); defer r.mu.Unlock(); return r.requests }

// Records are the log records that arrived in requests the receiver accepted.
func (r *Receiver) Records() []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Record(nil), r.records...)
}

// Count is the number of records that arrived whose EventName is name ("" counts all).
func (r *Receiver) Count(name string) int {
	n := 0
	for _, rec := range r.Records() {
		if name == "" || rec.EventName == name {
			n++
		}
	}
	return n
}

func (r *Receiver) serve(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests++
	gate := r.gate
	r.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-req.Context().Done():
			return
		}
	}
	var body io.Reader = req.Body
	if req.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(req.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		body = zr
	}
	raw, _ := io.ReadAll(body)
	r.mu.Lock()
	status, rejected := r.status, r.rejected
	r.mu.Unlock()
	if status != http.StatusOK {
		http.Error(w, "no logs pipeline here", status)
		return
	}
	in := &collogspb.ExportLogsServiceRequest{}
	if err := proto.Unmarshal(raw, in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	for _, rl := range in.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			for _, lr := range sl.GetLogRecords() {
				rec := Record{EventName: lr.GetEventName(), Body: lr.GetBody().GetStringValue(), Attrs: map[string]string{}}
				for _, kv := range lr.GetAttributes() {
					rec.Attrs[kv.GetKey()] = kv.GetValue().GetStringValue()
				}
				r.records = append(r.records, rec)
			}
		}
	}
	r.mu.Unlock()
	resp := &collogspb.ExportLogsServiceResponse{}
	if rejected > 0 {
		resp.PartialSuccess = &collogspb.ExportLogsPartialSuccess{RejectedLogRecords: rejected, ErrorMessage: "the receiver kept only some records"}
	}
	out, _ := proto.Marshal(resp)
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}
