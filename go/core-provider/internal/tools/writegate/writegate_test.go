package writegate

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

func TestGate_RefusesAfterShutAndWaitsForWhatHadBegun(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	g := New()
	first, err := g.Enter()
	if err != nil {
		t.Fatal(err)
	}
	second, err := g.Enter()
	if err != nil {
		t.Fatal(err)
	}
	g.Shut()
	g.Shut() // a second time changes nothing
	if _, err := g.Enter(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Enter after Shut = %v, want ErrClosed", err)
	}
	first()
	first() // only the first call counts
	if g.Wait(20 * time.Millisecond) {
		t.Fatal("Wait says that all work ended, and one is still running")
	}
	time.AfterFunc(20*time.Millisecond, second)
	if !g.Wait(20 * time.Second) {
		t.Fatal("Wait does not see that the work ended")
	}
	if idle := New(); func() bool { idle.Shut(); return !idle.Wait(20 * time.Second) }() {
		t.Error("a Gate with no work must have nothing to wait for")
	}
}

func TestGate_NilIsAlwaysOpen(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	var g *Gate
	g.Shut()
	leave, err := g.Enter()
	if err != nil {
		t.Fatal(err)
	}
	leave()
	if !g.Wait(0) {
		t.Error("a nil Gate has nothing to wait for")
	}
}

// Through a client of the config: reads always pass; what can change something passes only while the Gate is open,
// also with a context that has not ended.
func TestInstall_RefusesOnlyChanges(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	var got atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { got.Add(1) }))
	defer srv.Close()
	g := New()
	cfg := &rest.Config{Host: srv.URL}
	g.Install(cfg)
	client, err := rest.HTTPClientFor(rest.CopyConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	send := func(method string) error {
		req, err := http.NewRequestWithContext(context.Background(), method, srv.URL, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		return err
	}
	changes := []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
	for _, m := range append([]string{http.MethodGet}, changes...) {
		if err := send(m); err != nil {
			t.Errorf("%s while the Gate is open: %v", m, err)
		}
	}
	g.Shut()
	if !g.Wait(20 * time.Second) {
		t.Fatal("an answered request still counts as running")
	}
	before := got.Load()
	for _, m := range changes {
		if err := send(m); !errors.Is(err, ErrClosed) {
			t.Errorf("%s after Shut: %v, want ErrClosed", m, err)
		}
	}
	if n := got.Load() - before; n != 0 {
		t.Errorf("%d changes reached the server after Shut", n)
	}
	if err := send(http.MethodGet); err != nil {
		t.Errorf("a read after Shut: %v", err)
	}
}

// The two controllers share no code, and the file is the same in both.
func TestTheTwinIsIdentical(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	const twin = "../../../../composition-dynamic-controller/internal/tools/writegate/writegate.go"
	a, err := os.ReadFile("writegate.go")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(twin)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Errorf("writegate.go and %s differ", twin)
	}
}
