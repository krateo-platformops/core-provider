// Package targetreason is the registry of the Ready reasons the KubernetesTarget reachability
// controller writes. Consumers (the portal, installer) key on the reason, never on the free-text
// message, so every reason is declared here once, with its status, what it means, and the
// status.connectionStatus it comes with. docs/kubernetestarget-reasons.{md,json} are generated from
// Table(), and TestKubernetesTargetReasonTableIsCurrent refuses a doc that disagrees with it.
//
// It mirrors internal/cdreason: a reason added since the last release says `Since: Unreleased`, the
// release step (docs/release.md) replaces that with the tag and records the reason in
// testdata/released-reasons.txt, and a released reason may not be removed or renamed, because
// consumers key on the string.
package targetreason

import (
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Unreleased is the Since of a reason no release carries yet; write it as `Since: Unreleased`.
const Unreleased = "unreleased"

// Values of status.connectionStatus. They mean connectivity only: Healthy says the target's API
// answered, whatever the answer said about its version.
const (
	ConnectionHealthy = "Healthy"
	ConnectionDown    = "Down"
)

// The lowest Kubernetes version a target may run: the floor documented in helm/target-chart/Chart.yaml
// (kubeVersion ">=1.36.0-0"). TestFloorMatchesTargetChart keeps the two equal.
const (
	MinMajor = 1
	MinMinor = 36
)

// Reason is one row of the table. Every Ready condition the controller writes is built from one of
// the values below with Condition.
type Reason struct {
	Name       string
	Status     metav1.ConditionStatus
	Connection string
	Meaning    string
	// Since is the first core-provider release carrying the reason, or Unreleased.
	Since string
}

// The reasons. The set is CLOSED: a target's Ready condition carries exactly one of these.
var (
	Available = Reason{
		Name: "Available", Status: metav1.ConditionTrue, Connection: ConnectionHealthy,
		Meaning: "The target's API answered and its version meets the floor, or its version could not be parsed and is not judged.",
		Since:   "2.12.0",
	}
	CredentialsUnreadable = Reason{
		Name: "CredentialsUnreadable", Status: metav1.ConditionFalse, Connection: ConnectionDown,
		Meaning: "core-provider cannot build a client for the target, so it never called the target: the credential Secret cannot be read (not found, or the read failed), the referenced key is missing, the kubeconfig does not parse, or the Secret carries neither a kubeconfig nor token+server. The message names which.",
		Since:   "2.13.155",
	}
	AuthFailed = Reason{
		Name: "AuthFailed", Status: metav1.ConditionFalse, Connection: ConnectionDown,
		Meaning: "The target's API answered 401 or 403: the credential was read and sent, and the target refused it (an expired or revoked token, or an identity that may not read /version).",
		Since:   "2.13.155",
	}
	Unreachable = Reason{
		Name: "Unreachable", Status: metav1.ConditionFalse, Connection: ConnectionDown,
		Meaning: "The call to the target's API failed for a reason other than 401 or 403: connection refused, DNS, timeout, TLS, or a 5xx answer. The message carries the underlying error.",
		Since:   "2.13.155",
	}
	VersionTooOld = Reason{
		Name: "VersionTooOld", Status: metav1.ConditionFalse, Connection: ConnectionHealthy,
		Meaning: "The target is reachable and authenticated, but runs a Kubernetes version below 1.36, the floor for a target (the composition-version MutatingAdmissionPolicy is GA from 1.36 and cannot be served below it). status.version carries the version. The connection is Healthy: only the version is wrong.",
		Since:   "2.13.155",
	}
	TargetIsHub = Reason{
		Name: "TargetIsHub", Status: metav1.ConditionFalse, Connection: ConnectionHealthy,
		Meaning: "The target's API answered, and its kube-system Namespace has the same UID as the hub's: the target's server is this hub cluster. Remote deploy to the hub is not supported, because the seed would write a shadow CompositionDefinition into the hub's own API, over the real one when namespace and name match. Use a local definition (no spec.deploy.targetRef). The connection is Healthy: only the choice of target is wrong. Nothing is written to the target.",
		Since:   Unreleased,
	}
)

// Table is every reason, in the order the docs list them.
func Table() []Reason {
	return []Reason{Available, CredentialsUnreadable, AuthFailed, Unreachable, VersionTooOld, TargetIsHub}
}

func (r Reason) String() string { return r.Name }

// Condition is the Ready condition carrying this reason, with msg as its message.
func (r Reason) Condition(msg string) rtv1.Condition {
	return rtv1.Condition{
		Type:               rtv1.TypeReady,
		Status:             r.Status,
		LastTransitionTime: metav1.Now(),
		Reason:             rtv1.ConditionReason(r.Name),
		Message:            msg,
	}
}
