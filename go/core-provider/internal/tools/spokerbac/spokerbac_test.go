package spokerbac

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// spokeCall is one request core-provider sends to a spoke (a client built from clusterkube.Remote), as
// enumerated by reading the code at 2.13.159 and main 925a2be. file:line are at main 925a2be unless noted.
type spokeCall struct {
	group, resource, verb string
	site                  string
}

// spokeCalls is the enumeration. It is maintained by hand, so it is the WEAKER half of the guard: the
// envtests next to the compositionmirror and in the deploy package run the real code against a real
// apiserver as an identity bound to the documented role (the mirror, the remote seed and teardown, the
// projections, Deploy, Lookup, Undeploy, the CRD create and version add, the prune's storedVersions write,
// ProjectChartInspector, both admission policies). This table also names the calls those do not reach
// (the authn mapping, the leaked-controller scan, the dangling-binding sweep, the composition version
// migration) and only proves that the role NAMES each verb, not that the code sends it. Kubernetes objects
// applied through kubecli.Apply are Get then Create or Update; kubecli.Uninstall is Get then Delete
// (plumbing kubeutil/objectclient).
var spokeCalls = []spokeCall{
	// composition.krateo.io: the mirror, the migration and the instance teardown.
	{"composition.krateo.io", "*", "create", "compositionmirror/compositionmirror.go mirrorDown (Create)"},
	{"composition.krateo.io", "*", "update", "compositionmirror/compositionmirror.go mirrorDown (Update); getters.go UpdateCompositionsVersion"},
	{"composition.krateo.io", "*", "get", "compositionmirror.go mirrorDown, mirrorStatusUp; kube.Uninstall"},
	{"composition.krateo.io", "*", "list", "compositionmirror.go garbageCollectWhere; getters.go GetCompositions"},
	{"composition.krateo.io", "*", "delete", "compositionmirror.go garbageCollectWhere; kube.Uninstall"},
	// core.krateo.io: the remote seed's shadow CompositionDefinition.
	{"core.krateo.io", "compositiondefinitions", "get", "deploy/remoteseed.go SeedRemoteTarget, ownedShadow"},
	{"core.krateo.io", "compositiondefinitions", "list", "deploy/remoteseed.go TeardownRemoteSeed; remotecredential.go; remotepullsecret.go"},
	{"core.krateo.io", "compositiondefinitions", "create", "deploy/remoteseed.go SeedRemoteTarget"},
	{"core.krateo.io", "compositiondefinitions", "update", "deploy/remoteseed.go SeedRemoteTarget"},
	{"core.krateo.io", "compositiondefinitions", "delete", "deploy/remoteseed.go TeardownRemoteSeed"},
	{"core.krateo.io", "compositiondefinitions/status", "update", "deploy/remoteseed.go SeedRemoteTarget (UpdateStatus); compositiondefinitions/retry.go"},
	// CRDs.
	{"apiextensions.k8s.io", "customresourcedefinitions", "create", "crd/fromcurrent.go ApplyProjected; deploy/remoteseed.go ensureSeedCRD"},
	{"apiextensions.k8s.io", "customresourcedefinitions", "get", "crd/crd.go Get, Lookup, Uninstall; deploy/remoteseed.go"},
	{"apiextensions.k8s.io", "customresourcedefinitions", "update", "crd/fromcurrent.go ApplyProjected"},
	{"apiextensions.k8s.io", "customresourcedefinitions", "delete", "crd/crd.go Uninstall; deploy/remoteseed.go TeardownRemoteSeed"},
	{"apiextensions.k8s.io", "customresourcedefinitions", "watch", "crd/crd.go ApplyOrUpdateCRDDropping (waits for Established)"},
	{"apiextensions.k8s.io", "customresourcedefinitions/status", "update", "crd/dropversions.go TrimStoredVersions (Status().Update)"},
	// The composition-dynamic-controller workload.
	{"apps", "deployments", "create", "deploy/deploy.go Deploy (Apply); chartinspector.go"},
	{"apps", "deployments", "get", "deploy/deploy.go Lookup; compositiondefinitions/retire.go, controllerowner.go"},
	{"apps", "deployments", "list", "compositiondefinitions/reclaimleaked.go findLeakedControllers"},
	{"apps", "deployments", "update", "deploy/deploy.go Deploy (Apply)"},
	{"apps", "deployments", "delete", "deploy/deploy.go Undeploy (Uninstall)"},
	{"apps", "deployments", "watch", "deploy/deploy.go Deploy (waits for the Deployment to be ready)"},
	// core/v1.
	{"", "namespaces", "get", "auditrec LabelsFrom; deploy/remoteseed.go TargetClusterID, ensureNamespace"},
	{"", "namespaces", "create", "deploy/remoteseed.go ensureNamespace"},
	{"", "serviceaccounts", "create", "deploy/deploy.go installRBACResources (Apply)"},
	{"", "serviceaccounts", "get", "deploy/deploy.go lookupRBACResources"},
	{"", "serviceaccounts", "update", "deploy/deploy.go installRBACResources (Apply)"},
	{"", "serviceaccounts", "delete", "deploy/deploy.go uninstallRBACResources"},
	{"", "configmaps", "create", "deploy/deploy.go Deploy (Apply); chartinspector.go projectPodRefs"},
	{"", "configmaps", "get", "deploy/deploy.go Lookup"},
	{"", "configmaps", "update", "deploy/deploy.go Deploy (Apply)"},
	{"", "configmaps", "delete", "deploy/deploy.go Undeploy (Uninstall)"},
	{"", "services", "create", "deploy/deploy.go Deploy (Apply); chartinspector.go"},
	{"", "services", "get", "deploy/deploy.go Lookup"},
	{"", "services", "update", "deploy/deploy.go Deploy (Apply)"},
	{"", "services", "delete", "deploy/deploy.go Undeploy (Uninstall)"},
	{"", "secrets", "create", "deploy/remotecredential.go, remotepullsecret.go"},
	{"", "secrets", "get", "deploy/remotecredential.go, remotepullsecret.go"},
	{"", "secrets", "list", "crd/releaseref/releaseref.go ReferencingReleases; deploy/remotepullsecret.go"},
	{"", "secrets", "update", "deploy/remotepullsecret.go"},
	{"", "secrets", "delete", "deploy/remotecredential.go, remotepullsecret.go"},
	{"", "pods", "list", "deploy/deploy.go waitForControllerDrained"},
	// RBAC the controller runs as; bind and escalate because the chart-derived grants may exceed ours.
	{"rbac.authorization.k8s.io", "roles", "create", "deploy/deploy.go installRBACResources (Apply)"},
	{"rbac.authorization.k8s.io", "roles", "get", "deploy/deploy.go lookupRBACResources; danglingrbac.go"},
	{"rbac.authorization.k8s.io", "roles", "list", "deploy/danglingrbac.go FindDanglingControllerBindings"},
	{"rbac.authorization.k8s.io", "roles", "update", "deploy/deploy.go installRBACResources (Apply)"},
	{"rbac.authorization.k8s.io", "roles", "delete", "deploy/deploy.go uninstallRBACResources"},
	{"rbac.authorization.k8s.io", "roles", "bind", "Kubernetes privilege-escalation prevention on creating a Role"},
	{"rbac.authorization.k8s.io", "roles", "escalate", "Kubernetes privilege-escalation prevention on creating a Role"},
	{"rbac.authorization.k8s.io", "clusterroles", "create", "deploy/deploy.go installRBACResources; chartinspector.go"},
	{"rbac.authorization.k8s.io", "clusterroles", "get", "deploy/deploy.go lookupRBACResources"},
	{"rbac.authorization.k8s.io", "clusterroles", "list", "deploy/danglingrbac.go"},
	{"rbac.authorization.k8s.io", "clusterroles", "update", "deploy/deploy.go installRBACResources (Apply)"},
	{"rbac.authorization.k8s.io", "clusterroles", "delete", "deploy/deploy.go uninstallRBACResources; chartinspector.go"},
	{"rbac.authorization.k8s.io", "clusterroles", "bind", "Kubernetes privilege-escalation prevention"},
	{"rbac.authorization.k8s.io", "clusterroles", "escalate", "Kubernetes privilege-escalation prevention"},
	{"rbac.authorization.k8s.io", "rolebindings", "create", "deploy/deploy.go installRBACResources"},
	{"rbac.authorization.k8s.io", "rolebindings", "get", "deploy/deploy.go lookupRBACResources"},
	{"rbac.authorization.k8s.io", "rolebindings", "list", "deploy/danglingrbac.go"},
	{"rbac.authorization.k8s.io", "rolebindings", "update", "deploy/deploy.go installRBACResources (Apply)"},
	{"rbac.authorization.k8s.io", "rolebindings", "delete", "deploy/deploy.go uninstallRBACResources; danglingrbac.go"},
	{"rbac.authorization.k8s.io", "clusterrolebindings", "create", "deploy/deploy.go installRBACResources; chartinspector.go"},
	{"rbac.authorization.k8s.io", "clusterrolebindings", "get", "deploy/deploy.go lookupRBACResources"},
	{"rbac.authorization.k8s.io", "clusterrolebindings", "list", "deploy/danglingrbac.go"},
	{"rbac.authorization.k8s.io", "clusterrolebindings", "update", "deploy/deploy.go installRBACResources (Apply)"},
	{"rbac.authorization.k8s.io", "clusterrolebindings", "delete", "deploy/deploy.go uninstallRBACResources; danglingrbac.go; chartinspector.go"},
	// The composition-version MutatingAdmissionPolicy and its binding.
	{"admissionregistration.k8s.io", "mutatingadmissionpolicies", "create", "policy/policy.go EnsureCompositionVersionPolicy"},
	{"admissionregistration.k8s.io", "mutatingadmissionpolicies", "get", "policy/policy.go upgradeLegacyPolicy"},
	{"admissionregistration.k8s.io", "mutatingadmissionpolicies", "update", "policy/policy.go upgradeLegacyPolicy"},
	{"admissionregistration.k8s.io", "mutatingadmissionpolicybindings", "create", "policy/policy.go EnsureCompositionVersionPolicy"},
	{"admissionregistration.k8s.io", "mutatingadmissionpolicybindings", "get", "policy/policy.go upgradeLegacyPolicy"},
	{"admissionregistration.k8s.io", "mutatingadmissionpolicybindings", "update", "policy/policy.go upgradeLegacyPolicy"},
	// The number|string ValidatingAdmissionPolicy and its binding.
	{"admissionregistration.k8s.io", "validatingadmissionpolicies", "create", "policy/numberorstring.go EnsureNumberOrString"},
	{"admissionregistration.k8s.io", "validatingadmissionpolicies", "get", "policy/numberorstring.go EnsureNumberOrString, NumberOrStringInSync, TypeCheckWarnings"},
	{"admissionregistration.k8s.io", "validatingadmissionpolicies", "list", "policy/numberorstring.go listOurs (SweepNumberOrString, DeleteNumberOrString*, NumberOrStringInSync, EnsureNumberOrString stale cleanup)"},
	{"admissionregistration.k8s.io", "validatingadmissionpolicies", "update", "policy/numberorstring.go EnsureNumberOrString"},
	{"admissionregistration.k8s.io", "validatingadmissionpolicies", "delete", "policy/numberorstring.go deleteItems (SweepNumberOrString, DeleteNumberOrString*, EnsureNumberOrString stale cleanup)"},
	{"admissionregistration.k8s.io", "validatingadmissionpolicybindings", "create", "policy/numberorstring.go EnsureNumberOrString"},
	{"admissionregistration.k8s.io", "validatingadmissionpolicybindings", "get", "policy/numberorstring.go EnsureNumberOrString, NumberOrStringInSync"},
	{"admissionregistration.k8s.io", "validatingadmissionpolicybindings", "list", "policy/numberorstring.go listOurs (SweepNumberOrString, DeleteNumberOrString*, NumberOrStringInSync, EnsureNumberOrString stale cleanup)"},
	{"admissionregistration.k8s.io", "validatingadmissionpolicybindings", "update", "policy/numberorstring.go EnsureNumberOrString"},
	{"admissionregistration.k8s.io", "validatingadmissionpolicybindings", "delete", "policy/numberorstring.go deleteItems (SweepNumberOrString, DeleteNumberOrString*, EnsureNumberOrString stale cleanup)"},
	// Only when the spoke runs krateo authn.
	{"serviceaccount.authn.krateo.io", "serviceaccounts", "create", "deploy/authnmapping.go applyAuthnServiceAccountMapping (Apply), only when the authn CRD exists"},
	{"serviceaccount.authn.krateo.io", "serviceaccounts", "get", "deploy/authnmapping.go (Apply), only when the authn CRD exists"},
	{"serviceaccount.authn.krateo.io", "serviceaccounts", "update", "deploy/authnmapping.go (Apply), only when the authn CRD exists"},
	{"serviceaccount.authn.krateo.io", "serviceaccounts", "delete", "deploy/deploy.go Undeploy, only when the authn CRD exists"},
}

// Every enumerated spoke call is granted by the documented role.
func TestEverySpokeCallIsGranted(t *testing.T) {
	role, err := DocsRole()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range spokeCalls {
		if !Grants(role, c.group, c.resource, c.verb) {
			t.Errorf("docs/how-to/remote-target-rbac.yaml does not grant %s on %s/%s, which core-provider sends (%s)", c.verb, c.group, c.resource, c.site)
		}
	}
}

// The role grants nothing the enumeration does not use: a verb added to the document without a call
// that needs it fails here, so the document stays the tightest practical role rather than collecting
// grants. (Equality with the enumeration, not with the code: see spokeCalls.)
func TestTheRoleGrantsNoMoreThanTheSpokeCalls(t *testing.T) {
	role, err := DocsRole()
	if err != nil {
		t.Fatal(err)
	}
	called := map[string]bool{}
	for _, c := range spokeCalls {
		called[fmt.Sprintf("%s|%s|%s", c.group, c.resource, c.verb)] = true
	}
	var extra []string
	for _, r := range role.Rules {
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				for _, v := range r.Verbs {
					if !called[fmt.Sprintf("%s|%s|%s", g, res, v)] {
						extra = append(extra, fmt.Sprintf("%s on %s/%s", v, g, res))
					}
				}
			}
		}
	}
	sort.Strings(extra)
	if len(extra) > 0 {
		t.Errorf("the documented role grants verbs no enumerated spoke call uses: %s", strings.Join(extra, "; "))
	}
}

// Control for the two tests above: they must be able to fail. The role as documented at 2.13.159 lacks
// the verbs the mirror needs, and the table must say so.
func TestTheTableCatchesTheRoleDocumentedAt2_13_159(t *testing.T) {
	old, err := OldRole()
	if err != nil {
		t.Fatal(err)
	}
	var missing []string
	for _, c := range spokeCalls {
		if !Grants(old, c.group, c.resource, c.verb) {
			missing = append(missing, c.verb+" on "+c.group+"/"+c.resource)
		}
	}
	for _, want := range []string{"create on composition.krateo.io/*", "update on composition.krateo.io/*"} {
		found := false
		for _, m := range missing {
			if m == want {
				found = true
			}
		}
		if !found {
			t.Errorf("the 2.13.159 role was not reported as missing %q (reported: %v)", want, missing)
		}
	}
}
