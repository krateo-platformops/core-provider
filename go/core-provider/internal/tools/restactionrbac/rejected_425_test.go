package restactionrbac

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// #425: 401 asks for a new token and sends the request once more; a second refusal, a refusal nobody can improve, and
// any other status are final.
func TestRejectedTokenIsReplacedOnce(t *testing.T) {
	for _, tc := range []struct {
		name            string
		status          int
		accepted        string // the token the server takes
		replaceable     bool
		requests, asked int
		ok              bool
	}{
		{"the next token is taken", 401, "t2", true, 2, 1, true},
		{"every token is refused", 401, "none", true, 2, 1, false},
		{"nobody can get a better one", 401, "t2", false, 1, 1, false},
		{"503 is not about the token", 503, "t2", true, 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests, asked, issued := 0, 0, 1
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.Header.Get("Authorization") != "Bearer "+tc.accepted {
					w.WriteHeader(tc.status)
					return
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()
			token := func(context.Context) (string, error) { return "t" + strconv.Itoa(issued), nil }
			rejected := func(tok string) bool {
				if asked++; tok != "t1" {
					t.Errorf("told about %q, want the token that was sent", tok)
				}
				if tc.replaceable {
					issued++
				}
				return tc.replaceable
			}
			_, err := New(srv.URL).WithToken(token).WithRejected(rejected).Inspect(context.Background(), Params{APIRefName: "a", APIRefNamespace: "n"})
			if (err == nil) != tc.ok || requests != tc.requests || asked != tc.asked {
				t.Errorf("err %v, %d requests, told %d times; want ok=%v, %d, %d", err, requests, asked, tc.ok, tc.requests, tc.asked)
			}
		})
	}
}
