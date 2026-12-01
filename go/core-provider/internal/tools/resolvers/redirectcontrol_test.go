package resolvers

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Control for the two redirect tests: the instrument CAN see a forwarded Authorization. A plain Go
// client with the header set by hand and a same-hostname redirect (the shape a default leaks) hands
// the header to the redirect target, and blobHost records it.
func TestRedirectInstrumentSeesALeak(t *testing.T) {
	blob := newBlobHost(t, func() []byte { return []byte("x") })
	_, bport := hostPort(t, blob.URL)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "http://localhost:"+bport+"/b", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(front.Close)
	_, fport := hostPort(t, front.URL)
	req, _ := http.NewRequest(http.MethodGet, "http://localhost:"+fport+"/a", nil)
	req.SetBasicAuth("svc", planted)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	blob.mu.Lock()
	defer blob.mu.Unlock()
	if len(blob.headers) != 1 {
		t.Fatalf("control: the redirect target saw %d Authorization headers, want 1: the instrument cannot detect a leak", len(blob.headers))
	}
}
