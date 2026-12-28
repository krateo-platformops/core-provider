package deploy

import (
	"context"
	"fmt"
	"path/filepath"

	definitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	contexttools "github.com/krateo-platformops/core-provider/internal/tools/context"
	kubecli "github.com/krateo-platformops/core-provider/internal/tools/kube"
	"github.com/krateo-platformops/core-provider/internal/tools/objects"
	"github.com/krateo-platformops/core-provider/internal/tools/resolvers"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// grantGate is the answer to "may the controller be granted read of this definition's credential Secret".
type grantGate int

const (
	grantAllowed grantGate = iota
	// grantDenied: determined, from the Secret itself, that the definition has no consent (the
	// annotation is absent or lists another namespace, or the Secret is gone).
	grantDenied
	// grantUnknown: the Secret could not be read. It grants nothing and, equally, revokes nothing.
	grantUnknown
)

// pullSecretGrant decides whether the controller may be granted read of the credential Secret a definition
// of cdNamespace names. Allowed for passwordRef and for a pullSecretRef in the
// definition's own namespace. For a pullSecretRef in another namespace it is allowed only when the Secret
// lists cdNamespace in pullsecret.AllowedNamespacesAnnotation. A Secret that is not there is denied; one
// that could not be read (any other error) is unknown, which never widens access (no grant is made) and
// never destroys one (#769: a transient read failure must not revoke a grant another definition uses).
//
// A reference that a rule of pullsecret which is on refuses is denied, a passwordRef included, so no Role is made for
// it and one that exists is revoked the same way. The controller reads no Secret that core-provider refuses.
func pullSecretGrant(ctx context.Context, hub dynamic.Interface, spec *definitionsv1alpha1.ChartInfo, cdNamespace string) grantGate {
	switch refusal, err := resolvers.EnforcedChartReferenceRefusal(ctx, hub, spec, cdNamespace); {
	case err != nil:
		return grantUnknown
	case refusal != nil:
		return grantDenied
	}
	if spec == nil || spec.Credentials == nil || spec.Credentials.PullSecretRef == nil {
		return grantAllowed
	}
	r := spec.Credentials.PullSecretRef
	if r.Namespace == cdNamespace {
		return grantAllowed
	}
	u, err := hub.Resource(secretGVR).Namespace(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return grantDenied
		}
		return grantUnknown
	}
	if pullsecret.AllowedIn(r.Namespace, cdNamespace, u.GetAnnotations()) {
		return grantAllowed
	}
	return grantDenied
}

// SiblingNeedsCredentialGrant reports whether a definition of cdNamespace with spec still needs the
// credentials grant on (credNS, credName): it names that very Secret and its gate is not determinately
// denied. An unknown gate counts as needing it, so an unreadable Secret never lets a revocation delete a
// grant another definition relies on.
func SiblingNeedsCredentialGrant(ctx context.Context, hub dynamic.Interface, spec *definitionsv1alpha1.ChartInfo, cdNamespace, credNS, credName string) bool {
	ns, name, ok := spec.CredentialSecret()
	if !ok || ns != credNS || name != credName {
		return false
	}
	return pullSecretGrant(ctx, hub, spec, cdNamespace) != grantDenied
}

type grantObject struct {
	kind string
	obj  client.Object
}

// renderCredentialGrant renders the credentials Role and RoleBinding Deploy applies, for their names.
func renderCredentialGrant(opts DeployOptions, base types.NamespacedName, sa corev1.ServiceAccount, credNS, credName string) (rbacv1.Role, rbacv1.RoleBinding, error) {
	nn := getCDCrbacNN(types.NamespacedName{Namespace: credNS, Name: base.Name})
	role, rolebinding := rbacv1.Role{}, rbacv1.RoleBinding{}
	if err := objects.CreateK8sObject(&role, opts.GVR, nn, filepath.Join(opts.RBACFolderPath, "secret-role.yaml"), secretRoleValues(credName)...); err != nil {
		return role, rolebinding, fmt.Errorf("creating role: %w", err)
	}
	if err := objects.CreateK8sObject(&rolebinding, opts.GVR, nn, filepath.Join(opts.RBACFolderPath, "secret-rolebinding.yaml"), bindingValues(sa.Name, sa.Namespace)...); err != nil {
		return role, rolebinding, fmt.Errorf("creating rolebinding: %w", err)
	}
	return role, rolebinding, nil
}

// grantsOnly reports whether role grants read of the one Secret credName and nothing else, i.e. is the
// grant this definition's reference made. A Role of the same name that names another Secret was last
// written by a sibling with a different reference and is not this definition's to remove.
func grantsOnly(role *rbacv1.Role, credName string) bool {
	if len(role.Rules) != 1 {
		return false
	}
	r := role.Rules[0]
	return len(r.ResourceNames) == 1 && r.ResourceNames[0] == credName
}

// staleCredentialGrant lists the credentials RoleBinding and Role that exist for a definition whose gate is
// denied and that nothing else needs: the objects to delete, binding first. Empty when there is none, when
// the live Role grants another Secret, when a sibling still needs it, or when that cannot be determined
// (never an error for that: the revoke is skipped and retried).
func staleCredentialGrant(ctx context.Context, opts DeployOptions, base types.NamespacedName, sa corev1.ServiceAccount, credNS, credName string) ([]grantObject, error) {
	role, binding, err := renderCredentialGrant(opts, base, sa, credNS, credName)
	if err != nil {
		return nil, err
	}
	live := rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: role.Namespace}}
	if err := kubecli.Get(ctx, opts.DynClient, roleGVR, &live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading the credentials role: %w", err)
	}
	if !grantsOnly(&live, credName) || opts.CredentialGrantNeededElsewhere == nil {
		return nil, nil
	}
	needed, err := opts.CredentialGrantNeededElsewhere(ctx, credNS, credName)
	if err != nil {
		// Cannot determine: skip only the revoke. The grant stays and Deploy goes on. Nothing is returned, so on
		// this pass Lookup hashes no stale-grant marker either; the next Observe calls this again, re-lists the
		// siblings, and only once that succeeds does a standing grant show up as drift and get revoked. Failing
		// here would stop every Deploy and Observe of a definition whose only fault is an unlistable sibling set.
		contexttools.LoggerFromCtx(ctx, logging.NewNopLogger()).Info("Not revoking the credentials grant: could not determine whether another definition needs it",
			"namespace", role.Namespace, "name", role.Name, "error", err.Error())
		return nil, nil
	}
	if needed {
		return nil, nil
	}
	var out []grantObject
	liveBinding := rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: binding.Name, Namespace: binding.Namespace}}
	switch err := kubecli.Get(ctx, opts.DynClient, roleBindingGVR, &liveBinding); {
	case err == nil:
		out = append(out, grantObject{kind: "RoleBinding", obj: &liveBinding})
	case !apierrors.IsNotFound(err):
		return nil, fmt.Errorf("reading the credentials rolebinding: %w", err)
	}
	return append(out, grantObject{kind: "Role", obj: &live}), nil
}

// revokeCredentialGrant deletes what staleCredentialGrant lists (#769).
func revokeCredentialGrant(ctx context.Context, opts DeployOptions, base types.NamespacedName, sa corev1.ServiceAccount, credNS, credName string) error {
	stale, err := staleCredentialGrant(ctx, opts, base, sa, credNS, credName)
	if err != nil {
		return err
	}
	for _, o := range stale {
		gvr := roleGVR
		if o.kind == "RoleBinding" {
			gvr = roleBindingGVR
		}
		if _, err := uninstallRecorded(ctx, opts.DynClient, gvr, o.kind, auditrec.ActionRBACDelete, o.obj, kubecli.UninstallOptions{}); err != nil {
			return fmt.Errorf("removing the revoked credentials %s: %w", o.kind, err)
		}
	}
	return nil
}

// RevokeRefusedCredentialGrant removes the grant of a definition whose reference is refused, for a pass that
// ends at the refusal and never gets to Deploy, which does it otherwise. The same gate decides, and the same
// question about other definitions, so it removes nothing Deploy would keep.
func RevokeRefusedCredentialGrant(ctx context.Context, opts DeployOptions) error {
	credNS, credName, ok := opts.Spec.CredentialSecret()
	if !ok || pullSecretGrant(ctx, opts.hubDyn(), opts.Spec, opts.Namespace) != grantDenied {
		return nil
	}
	base, err := controllerObjectName(opts.ControllerNamespace, opts.GVR)
	if err != nil {
		return err
	}
	sa, _, _, _, _, err := createRBACResources(opts.GVR, getCDCrbacNN(base), getCDCrbacNN(types.NamespacedName{Namespace: opts.Namespace, Name: base.Name}), opts.RBACFolderPath)
	if err != nil {
		return err
	}
	sa, _ = controllerSubject(opts, sa)
	if err := revokeCredentialGrant(ctx, opts, base, sa, credNS, credName); err != nil {
		return err
	}
	// And a grant on the Secret the definition named before this one (#778).
	plan, err := planMarkedGrantRevocations(ctx, opts, base, credNS, true)
	if err != nil {
		return err
	}
	return revokeMarkedGrants(ctx, opts, plan)
}
