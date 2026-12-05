// Package rbacgrant is the CONTRACT between core-provider's RBAC granter and the composition-dynamic-
// controller's wait path (core-provider#812 stage 2): the names and formats of the commit marker the
// granter writes on the cluster-scoped ClusterRole "<release>-krateo-rbac", and of the heartbeat Lease.
//
// The cdc's wait path (#812 PR 4, internal/composition/grantwait.go, behind COMPOSITION_CONTROLLER_RBAC_GRANT=wait)
// READS the marker and the heartbeat and never writes either; the granter (#812 PR 2/3) writes them. This
// package is the one definition both are written against: the names here, the digest (digest.go) and the
// wait rule (wait.go).
// core-provider cannot import this package (a separate module, and an internal path), so it mirrors
// the literals in the PR that adds the granter, and a test there reads docs/design/rbac-grant-contract.md
// as this package's test does. The document is the shared source; TestContractMatchesTheDocument pins
// these constants to it.
package rbacgrant

import "regexp"

const (
	// AnnotationGrantDigest is the digest of the grant inputs the granter computed the grant from.
	AnnotationGrantDigest = "rbac.krateo.io/grant-digest"
	// AnnotationGrantState is GrantStateGranted or GrantStateRefused.
	AnnotationGrantState = "rbac.krateo.io/grant-state"
	// AnnotationGrantMessage is the human-readable reason; set with GrantStateRefused, and the message of
	// the RBACComplete=False/GrantRefused condition.
	AnnotationGrantMessage = "rbac.krateo.io/grant-message"
)

const (
	GrantStateGranted = "Granted"
	GrantStateRefused = "Refused"
)

// HeartbeatLeaseName is the coordination Lease the granter renews in core-provider's namespace. A stale
// renewTime is what makes RBACComplete read GrantorUnavailable rather than GrantPending.
const HeartbeatLeaseName = "core-provider-rbac-granter"

// MarkerClusterRoleSuffix is appended to the release name: the marker lives on ClusterRole
// "<release>-krateo-rbac". It is NOT on a RoleBinding, because an older cdc replaces a RoleBinding from
// its desired copy and would erase the annotations on every pass.
const MarkerClusterRoleSuffix = "-krateo-rbac"

// DigestFormat describes the digest value: lowercase hexadecimal SHA-256, 64 characters, no prefix.
const DigestFormat = "lowercase hex SHA-256, 64 characters"

var digestRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidDigest reports whether s is a digest in DigestFormat.
func ValidDigest(s string) bool { return digestRE.MatchString(s) }

// ValidState reports whether s is one of the two grant states.
func ValidState(s string) bool { return s == GrantStateGranted || s == GrantStateRefused }
