package rbacgrant

import (
	"fmt"
	"time"
)

// EnvMode is the cdc's environment variable that switches the wait-for-grant path on. Its only value
// that does anything is ModeWait; unset, empty or any other value is ModeSelf, today's behaviour.
// core-provider renders it per target: a remote target's controller never gets ModeWait, because no
// granter runs on the spoke (#812 stage-2 decision 1).
const EnvMode = "COMPOSITION_CONTROLLER_RBAC_GRANT"

const (
	// ModeSelf: the controller derives and applies its own RBAC (the behaviour before #812 stage 2).
	ModeSelf = "self"
	// ModeWait: the controller applies no RBAC; it waits for core-provider's marker.
	ModeWait = "wait"
)

// ParseMode maps the variable's value to ModeSelf or ModeWait.
func ParseMode(v string) string {
	if v == ModeWait {
		return ModeWait
	}
	return ModeSelf
}

const (
	// PendingWindow is how long a grant may be pending before it reads GrantorUnavailable (#812 stage-2
	// decision, technical defaults).
	PendingWindow = 2 * time.Minute
	// DefaultHeartbeatFreshness is how fresh a heartbeat Lease with no leaseDurationSeconds must be.
	DefaultHeartbeatFreshness = 30 * time.Second
)

// Marker is what the cdc read on ClusterRole "<release>-krateo-rbac".
type Marker struct {
	Found   bool // the ClusterRole exists
	State   string
	Digest  string
	Message string
}

// Heartbeat is what the cdc read on the granter's Lease.
type Heartbeat struct {
	Found     bool
	RenewTime time.Time // zero: never renewed
	// Duration is the Lease's leaseDurationSeconds; zero: DefaultHeartbeatFreshness.
	Duration time.Duration
}

// Fresh reports whether the granter renewed its Lease within its own duration of now.
func (h Heartbeat) Fresh(now time.Time) bool {
	if !h.Found || h.RenewTime.IsZero() {
		return false
	}
	d := h.Duration
	if d <= 0 {
		d = DefaultHeartbeatFreshness
	}
	return !now.After(h.RenewTime.Add(d))
}

// Outcome is what the cdc does with a pass.
type Outcome int

const (
	// Proceed: the marker is Granted for exactly these inputs.
	Proceed Outcome = iota
	// Pending: no grant for these inputs yet, and a granter is alive.
	Pending
	// Refused: the granter refused these inputs.
	Refused
	// Unavailable: no grant, and no live granter or no answer within PendingWindow.
	Unavailable
)

func (o Outcome) String() string {
	return [...]string{"Proceed", "Pending", "Refused", "Unavailable"}[o]
}

// Decision is an Outcome and the words that go with it.
type Decision struct {
	Outcome Outcome
	// Message is for people; the contract is the reason, never this text.
	Message string
}

// Decide is the whole wait rule. expected is Digest of the inputs the cdc computed this pass.
// pendingSince is when this composition was first not granted (the stored RBACComplete condition's
// transition), or the zero time on the first such pass.
//
//   - Granted and the digest is expected: Proceed, whatever the heartbeat says (grants in place keep working).
//   - Refused for these inputs (the marker's digest is expected, or it carries none): Refused. A refusal
//     is a verdict on the inputs it was computed from, so one for other inputs is a stale marker.
//   - Anything else (no marker, another state, or another digest) is not granted: Unavailable when the
//     heartbeat is stale, or the grant has been pending longer than PendingWindow; otherwise Pending.
func Decide(m Marker, hb Heartbeat, expected string, now, pendingSince time.Time) Decision {
	if m.Found && ValidDigest(expected) {
		switch {
		case m.State == GrantStateGranted && m.Digest == expected:
			return Decision{Outcome: Proceed, Message: "core-provider granted the RBAC the chart needs"}
		case m.State == GrantStateRefused && (m.Digest == "" || m.Digest == expected):
			msg := m.Message
			if msg == "" {
				msg = "core-provider refused to grant the RBAC the chart needs (no reason recorded)"
			}
			return Decision{Outcome: Refused, Message: msg}
		}
	}
	what := "no grant has been recorded yet"
	if m.Found && m.Digest != "" && m.Digest != expected {
		what = "the recorded grant is for other inputs (the values, chart or definition changed since)"
	}
	if !hb.Fresh(now) {
		if !hb.Found {
			return Decision{Outcome: Unavailable, Message: what + "; core-provider's RBAC granter has not renewed its heartbeat (no heartbeat Lease)"}
		}
		return Decision{Outcome: Unavailable, Message: fmt.Sprintf("%s; core-provider's RBAC granter's heartbeat is stale (last renewed %s)", what, renewed(hb))}
	}
	if !pendingSince.IsZero() && now.Sub(pendingSince) > PendingWindow {
		return Decision{Outcome: Unavailable, Message: fmt.Sprintf("%s; still pending after %s since %s although the granter's heartbeat is fresh", what, PendingWindow, pendingSince.UTC().Format(time.RFC3339))}
	}
	since := now
	if !pendingSince.IsZero() {
		since = pendingSince
	}
	return Decision{Outcome: Pending, Message: fmt.Sprintf("waiting for core-provider to grant the RBAC the chart needs since %s: %s; no release is installed or upgraded until it does (reads GrantorUnavailable after %s)", since.UTC().Format(time.RFC3339), what, PendingWindow)}
}

func renewed(h Heartbeat) string {
	if h.RenewTime.IsZero() {
		return "never"
	}
	return h.RenewTime.UTC().Format(time.RFC3339)
}
