// Package authn is core-provider's client for the Kubernetes intra-service auth login strategy:
// core-provider presents its own projected (audience-bound) ServiceAccount token to authn's
// /serviceaccount/login endpoint and receives an authn-issued JWT. That JWT is the Bearer the
// restactionrbac client uses to call snowplow's GET /rbac — which is gated by the same JWT
// middleware as /call. It mirrors composition-dynamic-controller/internal/authn.
//
// Token() reads the projected SA token fresh on every miss (projected tokens rotate on disk),
// exchanges it for a JWT, and caches the JWT until shortly before its own expiry so the exchange
// is amortised across reconciles.
//
// Deployment prerequisites (chart, not code): core-provider's pod must project an authn-audience
// token at the token path, and core-provider's ServiceAccount must have an authn allowlist mapping
// so authn will perform the exchange — the same two things core-provider already provisions for the
// CDC when apiRef is set.
package authn

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"
)

// DefaultTokenPath is the conventional mount path of the projected ServiceAccount token bound to
// the authn audience.
const DefaultTokenPath = "/var/run/secrets/krateo.io/serviceaccount/token"

// refreshSkew is how long before a cached JWT's expiry we proactively re-exchange.
const refreshSkew = 60 * time.Second

// Client exchanges a projected ServiceAccount token for an authn-issued JWT and caches it.
type Client struct {
	server     string
	tokenPath  string
	httpClient *http.Client

	now func() time.Time // injectable clock for tests

	mu     sync.Mutex
	cached string
	expiry time.Time
	issued time.Time
}

// New returns an authn client for the given base URL (e.g.
// http://authn.krateo-system.svc.cluster.local:8082). tokenPath is the projected SA token file;
// if empty, DefaultTokenPath is used.
func New(server, tokenPath string) *Client {
	if tokenPath == "" {
		tokenPath = DefaultTokenPath
	}
	return &Client{
		server:     server,
		tokenPath:  tokenPath,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		now:        time.Now,
	}
}

func (c *Client) WithHTTPClient(h *http.Client) *Client { c.httpClient = h; return c }

// Token returns a valid authn JWT, exchanging the projected SA token when the cache is empty or
// near expiry.
func (c *Client) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.cached != "" && c.now().Before(c.expiry.Add(-refreshSkew)) {
		return c.cached, nil
	}

	jwt, exp, err := c.exchange(ctx)
	if err != nil {
		return "", err
	}
	c.cached = jwt
	c.expiry = exp
	c.issued = c.now()
	return jwt, nil
}

// minRejectAge keeps a token that was exchanged a moment ago: another one would be refused the same way,
// and every caller would sign in again on every request.
const minRejectAge = 30 * time.Second

// Rejected says that a server answered 401 to token: it is dropped, so that the next Token signs in again
// (#425). True when a new try can go differently: the token was dropped, or a concurrent caller already
// holds another one.
func (c *Client) Rejected(token string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached != token {
		return true
	}
	if c.now().Sub(c.issued) < minRejectAge {
		return false
	}
	c.cached = ""
	return true
}

// exchange reads the projected SA token and POSTs it to authn's /serviceaccount/login, returning
// the issued JWT and its expiry.
func (c *Client) exchange(ctx context.Context) (string, time.Time, error) {
	saToken, err := os.ReadFile(c.tokenPath)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("reading projected service account token %q: %w", c.tokenPath, err)
	}

	u, err := url.JoinPath(c.server, "/serviceaccount/login")
	if err != nil {
		return "", time.Time{}, fmt.Errorf("joining authn url: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+string(saToken))
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("calling authn: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("authn returned %d: %s", resp.StatusCode, string(body))
	}

	var out struct {
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", time.Time{}, fmt.Errorf("decoding authn response: %w", err)
	}
	if out.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("authn response carried no accessToken")
	}

	exp := jwtExpiry(out.AccessToken)
	if exp.IsZero() {
		exp = c.now().Add(5 * time.Minute)
	}
	return out.AccessToken, exp, nil
}

// jwtExpiry decodes (without verifying) the JWT payload and returns its exp claim. core-provider
// only consumes the token; the signature is irrelevant here.
func jwtExpiry(token string) time.Time {
	parts := splitJWT(token)
	if len(parts) != 3 {
		return time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}

func splitJWT(token string) []string {
	out := make([]string, 0, 3)
	start := 0
	for i := 0; i < len(token); i++ {
		if token[i] == '.' {
			out = append(out, token[start:i])
			start = i + 1
		}
	}
	out = append(out, token[start:])
	return out
}
