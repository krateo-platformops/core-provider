package authn

import (
	"testing"
	"time"
)

// #425: a refused token is dropped once, a token from a moment ago is not, and a concurrent caller that was refused
// the previous token uses the one already there.
func TestRejected(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	c := New("http://authn.invalid", "")
	c.now = func() time.Time { return now }
	c.cached, c.expiry, c.issued = "old", now.Add(time.Hour), now.Add(-minRejectAge)

	if !c.Rejected("old") || c.cached != "" {
		t.Fatalf("a refused token has to go: cached %q", c.cached)
	}
	c.cached, c.issued = "new", now
	if !c.Rejected("old") || c.cached != "new" {
		t.Errorf("the token another caller got meanwhile has to stay and be tried: cached %q", c.cached)
	}
	if c.Rejected("new") || c.cached != "new" {
		t.Errorf("a token from a moment ago is refused for another reason, and has to stay: cached %q", c.cached)
	}
}
