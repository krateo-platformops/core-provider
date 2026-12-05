// Package rbacgrant is core-provider's side of the RBAC grant contract of #812 stage 2: the names and
// formats of the commit marker the granter writes on the cluster-scoped ClusterRole
// "<release>-krateo-rbac" and of the heartbeat Lease, and the granter's pure logic (compute, clamp,
// digest, compare).
//
// core-provider and the composition-dynamic-controller are separate Go modules and neither imports the
// other, so these literals mirror go/composition-dynamic-controller/internal/rbacgrant, and BOTH modules
// pin theirs to docs/design/rbac-grant-contract.md, the shared source (contract_test.go here,
// TestContractMatchesTheDocument there).
//
// In SHADOW mode (PR 2) nothing in this package is written to a cluster: the marker constants only NAME
// what a later mode will write, and the heartbeat is constructed only in a write mode (heartbeat.go).
package rbacgrant

import "regexp"

const (
	// AnnotationGrantDigest is the digest of the grant inputs the granter computed the grant from.
	AnnotationGrantDigest = "rbac.krateo.io/grant-digest"
	// AnnotationGrantState is GrantStateGranted or GrantStateRefused.
	AnnotationGrantState = "rbac.krateo.io/grant-state"
	// AnnotationGrantMessage is the human-readable reason; set with GrantStateRefused.
	AnnotationGrantMessage = "rbac.krateo.io/grant-message"
)

const (
	GrantStateGranted = "Granted"
	GrantStateRefused = "Refused"
)

// HeartbeatLeaseName is the coordination Lease the granter renews in core-provider's namespace.
const HeartbeatLeaseName = "core-provider-rbac-granter"

// MarkerClusterRoleSuffix is appended to the release name: the marker lives on ClusterRole
// "<release>-krateo-rbac", never on a RoleBinding.
const MarkerClusterRoleSuffix = "-krateo-rbac"

// DigestFormat describes the digest value: lowercase hexadecimal SHA-256, 64 characters, no prefix.
const DigestFormat = "lowercase hex SHA-256, 64 characters"

var digestRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidDigest reports whether s is a digest in DigestFormat.
func ValidDigest(s string) bool { return digestRE.MatchString(s) }

// ValidState reports whether s is one of the two grant states.
func ValidState(s string) bool { return s == GrantStateGranted || s == GrantStateRefused }

// ObjectName is the name of every RBAC object the granter (and today the cdc) generates for a release.
func ObjectName(release string) string { return release + MarkerClusterRoleSuffix }
