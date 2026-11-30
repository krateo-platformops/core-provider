package chartinspector

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

// refusedURL724 is an address that refuses connections by construction: port 9 is privileged, so no
// unprivileged test server can be given it. A closed httptest server's ephemeral port is free again
// at once and a later httptest server in the same process can take it and answer (#724). The premise
// is checked, not assumed: the address is dialled once and the test fails unless it is refused.
func refusedURL724(t testing.TB) string {
	t.Helper()
	const addr = "127.0.0.1:9"
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err == nil {
		c.Close()
		t.Fatalf("refusedURL724 premise broken: %s accepted a connection", addr)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("refusedURL724 premise broken: dialling %s failed with %v, want connection refused", addr, err)
	}
	return "http://" + addr
}
