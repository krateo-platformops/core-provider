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

// TypeProjectedCredentials is the type of the second condition a KubernetesTarget carries (besides
// Ready): whether credential Secrets core-provider projected onto the target are still there. Its
// reasons are separate from Ready's; the set of each type is closed.
const TypeProjectedCredentials rtv1.ConditionType = "ProjectedCredentials"

// TypeSeedOwnership is the type of the third condition a KubernetesTarget carries: whether every
// object the remote seed would write on the target is one this hub seeded (#766).
const TypeSeedOwnership rtv1.ConditionType = "SeedOwnership"

// Reason is one row of the table. Every condition the controller writes is built from one of the
// values below with Condition.
type Reason struct {
	Name string
	// Type is the condition type the reason belongs to; empty is Ready.
	Type       rtv1.ConditionType
	Status     metav1.ConditionStatus
	Connection string
	Meaning    string
	// Action is what a PERSON does on seeing the reason: one short sentence, never empty. The portal
	// shows it as the next step; TestEveryReasonHasAnAction refuses a row without one.
	Action string
	// Since is the first core-provider release carrying the reason, or Unreleased.
	Since string
}

// The reasons. The set is CLOSED: a target's Ready condition carries exactly one of these.
var (
	Available = Reason{
		Name: "Available", Status: metav1.ConditionTrue, Connection: ConnectionHealthy,
		Meaning: "The target's API answered and its version meets the floor, or its version could not be parsed and is not judged.",
		Action:  "Nothing to do: the target's API answers and its version meets the floor.",
		Since:   "2.12.0",
	}
	CredentialsUnreadable = Reason{
		Name: "CredentialsUnreadable", Status: metav1.ConditionFalse, Connection: ConnectionDown,
		Meaning: "core-provider cannot build a client for the target, so it never called the target: the credential Secret cannot be read (not found, or the read failed), the referenced key is missing, the kubeconfig does not parse, or the Secret carries neither a kubeconfig nor token+server. The message names which.",
		Action:  "Fix the credential the message names: the Secret, its key, or a kubeconfig or token+server that parses.",
		Since:   "2.13.155",
	}
	CredentialsNotExplicit = Reason{
		Name: "CredentialsNotExplicit", Status: metav1.ConditionFalse, Connection: ConnectionDown,
		Meaning: "core-provider refused the target's kubeconfig before building any client, so it never called the target: the user of its current-context does not carry its credential in the Secret. It obtains it from an `exec` plugin or an `auth-provider`, or points at a file (`tokenFile`, `client-certificate`, `client-key`) instead of holding the value inline. Credentials must be explicit, carried in the Secret: nothing relies on a cloud metadata server, node identity or a file on the pod. The message names the field.",
		Action:  "Store the credential in the Secret itself (a token, or a client certificate and its key) and remove the field the message names.",
		Since:   "2.13.183",
	}
	SecretReferenceRefused = Reason{
		Name: "SecretReferenceRefused", Status: metav1.ConditionFalse, Connection: ConnectionDown,
		Meaning: "Only with secretReferences.namespace or secretReferences.server on: the target names a Secret, or an authn, that it may not use. With the first, spec.kubeconfigRef must be in the target's own namespace; otherwise the Secret is not read, the target is never called and connectionStatus is Down. With the second, spec.authnUrl must be https and its host must be the one in the annotation core.krateo.io/authn-host of the kubeconfig Secret; otherwise only the URL is not used: the target is probed as usual, connectionStatus is Healthy, and the controllers on it use the authn there. The message names the setting, the reference and the condition that does not hold, never a value.",
		Action:  "Correct the reference the message names: move the kubeconfig Secret into the target's namespace, or use an https authn URL whose host the Secret's annotation names.",
		Since:   "2.13.201",
	}
	AuthFailed = Reason{
		Name: "AuthFailed", Status: metav1.ConditionFalse, Connection: ConnectionDown,
		Meaning: "The target's API answered 401 or 403: the credential was read and sent, and the target refused it (an expired or revoked token, or an identity that may not read /version).",
		Action:  "Renew or replace the target's credential, and let its identity read /version and the kube-system Namespace.",
		Since:   "2.13.155",
	}
	Unreachable = Reason{
		Name: "Unreachable", Status: metav1.ConditionFalse, Connection: ConnectionDown,
		Meaning: "The call to the target's API failed for a reason other than 401 or 403: connection refused, DNS, timeout, TLS, or a 5xx answer. The message carries the underlying error.",
		Action:  "Fix the connection the message names (network, DNS, TLS or the target's API); the probe is retried.",
		Since:   "2.13.155",
	}
	VersionTooOld = Reason{
		Name: "VersionTooOld", Status: metav1.ConditionFalse, Connection: ConnectionHealthy,
		Meaning: "The target is reachable and authenticated, but runs a Kubernetes version below 1.36, the floor for a target (the composition-version MutatingAdmissionPolicy is GA from 1.36 and cannot be served below it). status.version carries the version. The connection is Healthy: only the version is wrong.",
		Action:  "Upgrade the target to the minimum Kubernetes version the message names, or point the definition at another target.",
		Since:   "2.13.155",
	}
	TargetIsHub = Reason{
		Name: "TargetIsHub", Status: metav1.ConditionFalse, Connection: ConnectionHealthy,
		Meaning: "The target's API answered, and its kube-system Namespace has the same UID as the hub's: the target's server is this hub cluster. Remote deploy to the hub is not supported, because the seed would write a shadow CompositionDefinition into the hub's own API, over the real one when namespace and name match. Use a local definition (no spec.deploy.targetRef). The connection is Healthy: only the choice of target is wrong. Nothing is written to the target.",
		Action:  "Point the definition at a different cluster, or use a local definition (no spec.deploy.targetRef).",
		Since:   "2.13.156",
	}
)

// The reasons of the ProjectedCredentials condition (docs/design: a KubernetesTarget's deletion is
// refused while credential copies core-provider projected onto it are live). They do not touch
// status.connectionStatus, which is why Connection is empty.
var (
	NoProjectedCredentials = Reason{
		Name: "NoProjectedCredentials", Type: TypeProjectedCredentials, Status: metav1.ConditionTrue,
		Meaning: "No credential Secret that core-provider projected onto the target is there: the target can be deleted without leaving credentials behind.",
		Action:  "Nothing to do: no projected credential Secret is left, so the target can be deleted.",
		Since:   "2.13.156",
	}
	ProjectedCredentialsLive = Reason{
		Name: "ProjectedCredentialsLive", Type: TypeProjectedCredentials, Status: metav1.ConditionFalse,
		Meaning: "Credential Secrets that core-provider projected onto the target are still there (the message lists each as namespace/name with the CompositionDefinitions using it, never a value). While any is, deleting the KubernetesTarget is refused: remove or retarget the definitions, or annotate the target core.krateo.io/abandon-projected-credentials with a reason to leave the copies behind.",
		Action:  "Remove or retarget the definitions the message lists, or annotate the target core.krateo.io/abandon-projected-credentials with a reason to leave the copies behind.",
		Since:   "2.13.156",
	}
	ProjectedCredentialsUnknown = Reason{
		Name: "ProjectedCredentialsUnknown", Type: TypeProjectedCredentials, Status: metav1.ConditionUnknown,
		Meaning: "core-provider could not list the credential copies on the target (it is unreachable, or refused the read), so it cannot tell whether any are left. A deletion of the target is refused until it can, or until the abandon annotation is set.",
		Action:  "Restore the target's reachability or read access so the copies can be listed, or set core.krateo.io/abandon-projected-credentials with a reason to delete anyway.",
		Since:   "2.13.156",
	}
	ProjectedCredentialsAbandoned = Reason{
		Name: "ProjectedCredentialsAbandoned", Type: TypeProjectedCredentials, Status: metav1.ConditionTrue,
		Meaning: "The target was deleted under the core.krateo.io/abandon-projected-credentials annotation: the message records the operator's reason and which copies (namespace/name) were left on the target, or that they could not be listed.",
		Action:  "Nothing required: the target was deleted; the message lists the copies left on it, which an admin can remove by hand.",
		Since:   "2.13.156",
	}
)

// The reasons of the SeedOwnership condition (#766). They do not touch status.connectionStatus.
var (
	SeedObjectsOwned = Reason{
		Name: "SeedObjectsOwned", Type: TypeSeedOwnership, Status: metav1.ConditionTrue,
		Meaning: "Every object the remote seed writes on the target (the compositiondefinitions CRD, the shadow CompositionDefinitions, the chart-inspector set) is either absent or carries core.krateo.io/seeded-by-hub with this hub's id, or no definition deploys to the target.",
		Action:  "Nothing to do: every object the remote seed writes on the target is this hub's own or absent.",
		Since:   "2.13.156",
	}
	SeedObjectsNotOwned = Reason{
		Name: "SeedObjectsNotOwned", Type: TypeSeedOwnership, Status: metav1.ConditionFalse,
		Meaning: "Objects the remote seed would write on the target exist without core.krateo.io/seeded-by-hub set to this hub's id (the message lists each as kind and namespace/name). The seed leaves them as they are and never deletes them. A same-name CompositionDefinition is refused (ErrForeignShadowCD); a foreign compositiondefinitions CRD is used as it is when it can serve the shadow; foreign chart-inspector objects are not updated. An object that an older core-provider seeded is in this list: if you know it is a seed of this hub, adopt it with kubectl label (docs/kubernetestarget-reasons.md).",
		Action:  "Remove the objects the message lists from the target, or, if they are this hub's own seed, adopt them as docs/kubernetestarget-reasons.md describes.",
		Since:   "2.13.156",
	}
)

// SeedOwnershipUnknown is the third SeedOwnership reason: the scan could not run.
var SeedOwnershipUnknown = Reason{
	Name: "SeedOwnershipUnknown", Type: TypeSeedOwnership, Status: metav1.ConditionUnknown,
	Meaning: "core-provider could not tell whether the objects the remote seed writes on the target are its own: it could not list the definitions using the target, resolve where the chart-inspector lives, or read the target's objects. The message says which step failed and why, never any object content. The previous verdict is not kept, because it may no longer be true.",
	Action:  "Fix the step the message names; the scan runs again and the verdict is recorded.",
	Since:   "2.13.156",
}

// Table is every reason, in the order the docs list them: the Ready reasons, then the
// ProjectedCredentials reasons.
func Table() []Reason {
	return []Reason{Available, CredentialsUnreadable, CredentialsNotExplicit, SecretReferenceRefused, AuthFailed, Unreachable, VersionTooOld, TargetIsHub,
		NoProjectedCredentials, ProjectedCredentialsLive, ProjectedCredentialsUnknown, ProjectedCredentialsAbandoned,
		SeedObjectsOwned, SeedObjectsNotOwned, SeedOwnershipUnknown}
}

// TypeName is the condition type the reason is written under.
func (r Reason) TypeName() string {
	if r.Type == "" {
		return string(rtv1.TypeReady)
	}
	return string(r.Type)
}

func (r Reason) String() string { return r.Name }

// Condition is the Ready condition carrying this reason, with msg as its message.
func (r Reason) Condition(msg string) rtv1.Condition {
	typ := r.Type
	if typ == "" {
		typ = rtv1.TypeReady
	}
	return rtv1.Condition{
		Type:               typ,
		Status:             r.Status,
		LastTransitionTime: metav1.Now(),
		Reason:             rtv1.ConditionReason(r.Name),
		Message:            msg,
	}
}
