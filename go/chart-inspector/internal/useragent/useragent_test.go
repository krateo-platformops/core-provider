package useragent

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestFormat(t *testing.T) {
	if got, want := Shared("2.13.149"), "chart-inspector/2.13.149 (shared)"; got != want {
		t.Errorf("Shared = %q, want %q", got, want)
	}
	got := Composition("2.13.149", "composition.krateo.io", "fireworks", "demo", "fw", "mariadb-ctl/2.13.149")
	want := "chart-inspector/2.13.149 (composition=composition.krateo.io/fireworks/demo/fw; for=mariadb-ctl/2.13.149)"
	if got != want {
		t.Errorf("Composition = %q, want %q", got, want)
	}
	// CONTROL: a cdc that sends no identity reads as unknown, never empty or malformed.
	got = Composition("2.13.149", "g", "r", "ns", "n", "")
	if !strings.HasSuffix(got, "; for=unknown)") {
		t.Errorf("empty for = %q, want it to end in \"; for=unknown)\"", got)
	}
}

// A value comes from a query string and may hold anything.
func TestSanitizedAndBounded(t *testing.T) {
	hostile := "a\r\nX-Injected: 1\x00\x7f\t b);for=forged(é"
	for name, ua := range map[string]string{
		"hostile composition name": Composition("v", "g", "r", "ns", hostile, hostile),
		"hostile version":          Shared(hostile),
		"very long":                Composition("v", strings.Repeat("g", 400), strings.Repeat("r", 400), "ns", strings.Repeat("n", 400), strings.Repeat("f", 400)),
	} {
		if len(ua) > MaxLen {
			t.Errorf("%s: %d bytes, want <= %d", name, len(ua), MaxLen)
		}
		for i := 0; i < len(ua); i++ {
			if c := ua[i]; c < 0x20 || c > 0x7e {
				t.Errorf("%s: byte %#x at %d is not printable ASCII: %q", name, c, i, ua)
				break
			}
		}
		if !strings.HasSuffix(ua, ")") {
			t.Errorf("%s: %q does not end in ')'", name, ua)
		}
	}
	// `;` and `)` in a value must not let it forge the next field.
	ua := Composition("v", "g", "r", "ns", "n);for=forged", "real")
	if strings.Count(ua, "for=") != 1 || !strings.Contains(ua, "for=real)") {
		t.Errorf("a value forged a field: %q", ua)
	}
	if !strings.HasPrefix(Composition("v", "", "", "", "", ""), "chart-inspector/v (composition=_/_/_/_;") {
		t.Errorf("empty fields must not collapse the format: %q", Composition("v", "", "", "", "", ""))
	}
}

// The per-render dynamic client must not cost a connection pool per render. client-go caches the
// HTTP transport by TLS options (transport/cache.go tlsCacheKey), which does not include the
// User-Agent; this pins that against a client-go upgrade, over the wire: N clients that differ only
// in User-Agent open ONE connection.
func TestPerRenderClientsShareOneTransport(t *testing.T) {
	var conns, reqs atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"x"}}`))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()

	get := func(c *rest.Config) {
		t.Helper()
		d, err := dynamic.NewForConfig(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
			Namespace("ns").Get(context.Background(), "x", metav1.GetOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	base := &rest.Config{Host: srv.URL, TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
	const renders = 12
	for i := 0; i < renders; i++ {
		c := rest.CopyConfig(base)
		c.UserAgent = Composition("v", "g", "r", "ns", "comp-"+string(rune('a'+i)), "cdc")
		get(c)
	}
	t.Logf("%d renders with %d distinct User-Agents: %d requests over %d connection(s)", renders, renders, reqs.Load(), conns.Load())
	if reqs.Load() != renders {
		t.Fatalf("VACUOUS: %d requests reached the server, want %d", reqs.Load(), renders)
	}
	if conns.Load() != 1 {
		t.Errorf("%d connections for %d renders that differ only in User-Agent, want 1: the per-render client is not sharing the transport, so a render costs a TLS handshake and a pool", conns.Load(), renders)
	}

	// CONTROL: configs that differ in a TLS option DO get their own transport, and this instrument
	// sees it, so "1" above is a measurement and not a counter that cannot move.
	before := conns.Load()
	for _, sn := range []string{"a.invalid", "b.invalid"} {
		c := rest.CopyConfig(base)
		c.TLSClientConfig.ServerName = sn
		get(c)
	}
	if got := conns.Load() - before; got != 2 {
		t.Errorf("control: 2 configs with different TLS ServerName opened %d connection(s), want 2", got)
	}
}
