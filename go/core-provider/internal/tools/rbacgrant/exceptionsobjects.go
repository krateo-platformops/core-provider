package rbacgrant

import (
	"strings"

	"k8s.io/apimachinery/pkg/types"
)

// The exception grant's own objects (#942).
//
// What an approved exception grants (Exceptions.Grant: `escalate`, and later `bind`, name scoped to the
// excepted object) is NOT written into the shared <release>-krateo-rbac objects. Those carry one
// provenance claim per composition, written by BOTH the granter and the cdc, and at settle a single-owner
// object's rules become exactly the settling writer's set (provenance.go, Plan). The cdc's derivation has
// no escalate rule, so an escalate rule there is removed by one writer and added back by the other, every
// pass. The exception grant therefore lives in objects of its own, which exactly one writer (the granter)
// computes, from configuration alone:
//
//	ClusterRole + ClusterRoleBinding   <release>-krateo-rbac-exceptions        (for ClusterRole exceptions)
//	Role + RoleBinding, per namespace  <release>-krateo-rbac-exceptions        (for Role exceptions)
//
// They carry no provenance annotation and no owner key of the shared objects: #814's prune never reads or
// writes them. Their rules are EXACTLY the current grant (written, not unioned), and the objects are deleted
// when the grant is empty.
const (
	// ExceptionsNameSuffix is appended to the release name. It is not "-krateo-rbac", so OwnedName (the
	// predicate of every delete #814 and the shared revoke make) is false for these objects, and it cannot
	// equal any <release>-krateo-rbac name: the suffix ends in "-exceptions".
	ExceptionsNameSuffix = "-krateo-rbac-exceptions"

	// ExceptionsOwnerLabelPrefix marks an exception object as the granter's, per composition: the key is
	// the prefix plus the composition's UID, the value "true". It is not the shared OwnerLabelPrefix, so
	// nothing that revokes or prunes by the shared key can see these objects. Two compositions of one
	// release name (different namespaces) share the objects, as they share the shared ones.
	ExceptionsOwnerLabelPrefix = "exceptions.rbac.krateo.io/"
)

// ExceptionsObjectName is the name of every exception-grant object of a release.
func ExceptionsObjectName(release string) string { return release + ExceptionsNameSuffix }

// OwnedExceptionsName reports whether name is one the granter generates for an exception grant. Like
// OwnedName it is the safety predicate of every delete made on these objects.
func OwnedExceptionsName(name string) bool {
	return strings.HasSuffix(name, ExceptionsNameSuffix) && len(name) > len(ExceptionsNameSuffix)
}

// ExceptionsOwnerLabelKey is the label key recording uid as an owner of the exception objects.
func ExceptionsOwnerLabelKey(uid types.UID) string { return ExceptionsOwnerLabelPrefix + string(uid) }

// HasExceptionsOwner reports whether labels carry any exception-owner key: the mark of an object the
// granter wrote as an exception object.
func HasExceptionsOwner(labels map[string]string) bool {
	for k := range labels {
		if strings.HasPrefix(k, ExceptionsOwnerLabelPrefix) {
			return true
		}
	}
	return false
}

// OtherExceptionsOwners counts the exception-owner keys on labels other than uid's.
func OtherExceptionsOwners(labels map[string]string, uid types.UID) int {
	own := ExceptionsOwnerLabelKey(uid)
	n := 0
	for k := range labels {
		if strings.HasPrefix(k, ExceptionsOwnerLabelPrefix) && k != own {
			n++
		}
	}
	return n
}
