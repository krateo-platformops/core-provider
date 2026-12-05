package rbacgrant

import "fmt"

// Mode is the granter's operating mode (rbacGranter.mode in the chart, CORE_PROVIDER_RBAC_GRANTER_MODE).
//
// The set is an enum that PR 3 extends with a write mode. ParseMode is the ONLY way a mode enters the
// process, and it refuses everything it does not know, so an unknown or future value can never be read
// as "on": the process fails to start instead.
type Mode string

const (
	// ModeOff does nothing: no controller is registered, no watch is started, no call is made.
	ModeOff Mode = "off"
	// ModeShadow computes what the granter would grant and compares it with the live objects. It writes
	// NOTHING to the cluster: no Role, binding, marker or Lease.
	ModeShadow Mode = "shadow"

	// modeWrite is PR 3's mode. It is declared so the heartbeat gate has a positive case to be tested
	// against; ParseMode does not accept it yet.
	modeWrite Mode = "write"
)

// ParseMode maps the configured string to a Mode. The empty string is off (an unset env var).
func ParseMode(s string) (Mode, error) {
	switch Mode(s) {
	case "", ModeOff:
		return ModeOff, nil
	case ModeShadow:
		return ModeShadow, nil
	}
	return ModeOff, fmt.Errorf("rbac granter mode %q is not one of: off, shadow", s)
}

// Enabled reports whether the granter runs at all.
func (m Mode) Enabled() bool { return m != ModeOff && m != "" }

// Writes reports whether the mode writes to the cluster. Shadow does not. This is the single gate the
// heartbeat (and, in PR 3, every write) goes through, and it is an allow-list: a mode is read-only
// unless it is named here.
func (m Mode) Writes() bool { return m == modeWrite }
