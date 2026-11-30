// Package useragent builds the User-Agent chart-inspector puts on every Kubernetes API request, so
// an API server audit log can say WHOSE work a request is. It is a measurement aid: it changes no
// identity, no RBAC and no request.
//
// Two classes, and the difference between them is the point:
//
//	chart-inspector/<version> (shared)
//	    Clients built ONCE at startup and reused by every render: the discovery client and RESTMapper
//	    helm reuses, and the CRD informer. They cannot carry a per-render label, so the label says
//	    whose CLIENT it is, not that no render caused the read. Two kinds of read arrive under it: the
//	    informer's CRD watch and mapper Resets after a CRD event or a stale-mapping retry (not caused
//	    by a render), and helm's capability check, which invalidates the shared discovery cache and
//	    refetches GET /version, /api and /apis ONCE PER RENDER (helm pkg/action/action.go
//	    getCapabilities). The second kind scales with the render rate.
//
//	chart-inspector/<version> (composition=<group>/<resource>/<namespace>/<name>; for=<cdc>)
//	    Work done for one render: the composition, CompositionDefinition and password-Secret GETs,
//	    helm's kube client and storage driver, and the chart's `lookup` calls. <cdc> is
//	    "<deployment>/<version>" as the cdc sent it, or "unknown" for a cdc that sends nothing.
package useragent

import "strings"

// MaxLen bounds the whole header value.
const MaxLen = 256

// Unknown is the `for` of a request from a cdc that does not say who it is.
const Unknown = "unknown"

// Shared is the User-Agent of every process-lifetime client.
func Shared(version string) string {
	return bound("chart-inspector/" + field(version) + " (shared)")
}

// Composition is the User-Agent of the clients built for one render. forCDC "" reads as Unknown.
func Composition(version, group, resource, namespace, name, forCDC string) string {
	if forCDC == "" {
		forCDC = Unknown
	}
	return bound("chart-inspector/" + field(version) +
		" (composition=" + field(group) + "/" + field(resource) + "/" + field(namespace) + "/" + field(name) +
		"; for=" + field(forCDC) + ")")
}

// field replaces everything outside printable ASCII, and the three characters that delimit the
// format, with '_'. A value comes from a query string and may hold anything: a newline would split
// the header, and `;` or `)` would let one field forge another.
func field(s string) string {
	if s == "" {
		return "_"
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x21 || c > 0x7e || c == ';' || c == '(' || c == ')' || c == '=' {
			b.WriteByte('_')
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// bound keeps s at or under MaxLen bytes. A longer value is cut and closed with ')' so the format
// stays well formed. s is printable ASCII by construction, so a byte cut cannot split a rune.
func bound(s string) string {
	if len(s) <= MaxLen {
		return s
	}
	return s[:MaxLen-1] + ")"
}
