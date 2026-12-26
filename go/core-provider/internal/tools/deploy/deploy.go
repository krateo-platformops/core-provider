package deploy

import (
	"context"
	"errors"
	"fmt"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"path/filepath"
	"strings"
	"time"

	contexttools "github.com/krateo-platformops/core-provider/internal/tools/context"
	"github.com/krateo-platformops/core-provider/internal/tools/restactionrbac"
	"github.com/krateo-platformops/plumbing/labels"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"

	"github.com/krateo-platformops/core-provider/internal/tools/kube/watcher"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	definitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	crd "github.com/krateo-platformops/core-provider/internal/tools/crd"
	deployment "github.com/krateo-platformops/core-provider/internal/tools/deployment"
	kubecli "github.com/krateo-platformops/core-provider/internal/tools/kube"
	"github.com/krateo-platformops/core-provider/internal/tools/objects"
	hasher "github.com/krateo-platformops/plumbing/kubeutil/hasher"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// Composition label keys re-exported from plumbing/labels — the single shared source of truth with
	// composition-dynamic-controller (compile-time identical, no cross-repo drift). CompositionVersionLabel
	// is the served version an instance was LAST WRITTEN THROUGH — re-stamped on every update, so it is
	// not an origin version (see policy.versionLabel for what it does and does not mean);
	// CompositionDefinitionName/NamespaceLabel
	// identify the OWNING definition, scoping per-version migration so a version bump of one definition
	// never re-stamps another definition's instances on a shared CRD/Kind.
	CompositionVersionLabel             = labels.CompositionVersionLabel
	CompositionDefinitionNameLabel      = labels.CompositionDefinitionNameLabel
	CompositionDefinitionNamespaceLabel = labels.CompositionDefinitionNamespaceLabel
	CompositionStillExistErr            = "compositions still exist"
	controllerResourceSuffix            = "-controller"
	configmapResourceSuffix             = "-configmap"
)

var (
	ErrCompositionStillExist = errors.New(CompositionStillExistErr)
)

type UndeployOptions struct {
	DiscoveryClient discovery.CachedDiscoveryInterface
	KubeClient      client.Client
	DynamicClient   dynamic.Interface
	// HubDynamicClient is the management cluster's dynamic client, where the CD's schema ConfigMap
	// lives. Nil means the same cluster as DynamicClient (a local definition).
	HubDynamicClient dynamic.Interface
	Namespace        string
	// DefinitionName is the CompositionDefinition's name: Undeploy takes this definition's marker off a
	// credentials Role it keeps for others (#778). Empty leaves markers alone.
	DefinitionName string
	// ControllerNamespace is where this version's controller ITSELF lives: its Deployment,
	// ServiceAccount, ConfigMaps and Service (#313). It is required: an empty value is an error,
	// never a fall-back to Namespace, so no caller can keep the old placement by omission.
	// Namespace keeps its other job: the namespace whose objects a namespaced grant covers.
	ControllerNamespace    string
	GVR                    schema.GroupVersionResource
	Spec                   *definitionsv1alpha1.ChartInfo
	RBACFolderPath         string
	SkipCRD                bool
	DeploymentTemplatePath string
	ServiceTemplatePath    string
	ConfigmapTemplatePath  string
	JsonSchemaTemplatePath string
	JsonSchemaBytes        []byte
	// ApiRefName mirrors DeployOptions: when set, the authn ServiceAccount mapping created on
	// deploy is removed on undeploy. AuthnNamespace is the authn operator namespace it lives in.
	ApiRefName     string
	AuthnNamespace string
	// ApiRefPerNamespace: the definition's apiRef reads are Roles in the compositions' namespaces
	// (#691), which Undeploy then removes by label. A definition without an apiRef, or a remote one,
	// has none.
	ApiRefPerNamespace bool
	// KeepApiRefRoles leaves the apiRef Roles and RoleBindings of this version in place (#885 b). It is
	// set by the version-retire path only: the Roles reconciler is the single writer of apiRef Roles and
	// removes a retired version's once the current version's are confirmed (PruneRetiredApiRefRoles).
	// Full definition teardown leaves it false, because there is no successor to wait for.
	KeepApiRefRoles bool
	// LocalPools says ControllerNamespace may hold pools (a local definition). Undeploy then stops a
	// controller a pool runs, and waits for its ownership Lease, before removing what it runs with.
	LocalPools bool
	// LeaseTimings are the ownership Lease timings the controllers run with (#660), by which that wait
	// is measured. Required with LocalPools.
	LeaseTimings OwnershipLeaseTimings
	// DrainTimeout bounds how long Undeploy waits for the retiring controller's pod to disappear, or
	// for a pool to release the controller's ownership Lease,
	// before it deletes that pod's ServiceAccount and RBAC (#263). Zero means derive it from the
	// rendered Deployment's own terminationGracePeriodSeconds plus a margin, which is what
	// production uses — the kubelet SIGKILLs at the grace period, so the pod cannot outlive it.
	//
	// Set it explicitly only to override that derivation: a cluster whose apiserver is slow to
	// reflect pod deletion may need longer, and tests use a short value so the suite does not pay
	// the full grace period per case.
	DrainTimeout time.Duration

	// KeepShared leaves in place every object another CompositionDefinition's controller for the
	// same Kind+version also uses: the cluster-scoped ClusterRole/ClusterRoleBinding and apiRef RBAC
	// (named {resource}-{apiVersion}, with no namespace in the name), and the credentials
	// Role/RoleBinding when they live outside this definition's namespace. Only the objects in
	// Namespace are removed. Set it whenever the version is still referenced by another definition:
	// deleting the shared objects would strip the surviving controller of its permissions.
	KeepShared bool

	// Relocating removes ONE PLACEMENT of a controller that is moving, not the controller (#313):
	// the objects that live with the controller in ControllerNamespace (Deployment, after it has
	// drained; ConfigMaps; Service; ServiceAccount) and its authn mapping. It keeps everything the
	// new placement shares with the old one: everything KeepShared keeps, AND the namespaced grant
	// Role/RoleBinding in Namespace, which the new placement uses under the same name. Deleting
	// those would strip the new controller of its grant until the next apply.
	Relocating bool
}

// (UndeployOptions needs no SnowplowURL: the apiRef ClusterRole + binding are deleted by name.)

type DeployOptions struct {
	GVR             schema.GroupVersionResource
	DiscoveryClient discovery.CachedDiscoveryInterface
	KubeClient      client.Client
	DynClient       dynamic.Interface
	// HubDynClient is the management cluster's dynamic client. The definition's published schema
	// ConfigMap goes there (schemaconfigmap.go), even when DynClient is a remote target's (#251).
	// Nil means the same cluster as DynClient (a local definition).
	HubDynClient dynamic.Interface
	Namespace    string
	// ControllerNamespace is where this version's controller ITSELF lives: its Deployment,
	// ServiceAccount, ConfigMaps and Service (#313). It is required: an empty value is an error,
	// never a fall-back to Namespace, so no caller can keep the old placement by omission.
	// Namespace keeps its other job: the namespace whose objects a namespaced grant covers.
	ControllerNamespace    string
	Spec                   *definitionsv1alpha1.ChartInfo
	RBACFolderPath         string
	DeploymentTemplatePath string
	ConfigmapTemplatePath  string
	JsonSchemaTemplatePath string
	ServiceTemplatePath    string
	JsonSchemaBytes        []byte
	// StatusDataTemplate is the JSON-serialized statusDataTemplate (snowplow
	// widgetDataTemplate shape) from the CompositionDefinition, rendered into the CDC
	// ConfigMap as COMPOSITION_CONTROLLER_STATUS_DATA_TEMPLATE. Empty disables projection.
	StatusDataTemplate string
	// ApiRefName / ApiRefNamespace identify the RESTAction the CDC resolves (via snowplow)
	// each reconcile to populate the ".api" projection source. Empty disables apiRef
	// resolution. ApiRefExtras is the JSON-serialized inline extras (snowplow
	// spec.apiRef.extras), rendered alongside as COMPOSITION_CONTROLLER_API_REF_*.
	ApiRefName      string
	ApiRefNamespace string
	ApiRefExtras    string
	// ApiRefPerNamespace says the apiRef's namespaced reads are granted by Roles in the namespaces the
	// compositions' reads land in (#691), not by the ClusterRole: set for a local definition. False
	// keeps the one ClusterRole for every read.
	ApiRefPerNamespace bool
	// ApiRefCompositions is one resolved read-set per composition of the definition, from snowplow's
	// /rbac with that composition's extras. Rows still namespaceUnknown in them stay cluster-wide.
	ApiRefCompositions [][]restactionrbac.Resource
	// ApiRefKeepClusterRules says some composition's reads could not be resolved (its request was
	// refused), so what it contributed to the ClusterRole is unknown: the live rules are kept and the
	// planned ones added, never narrowed (cannot determine is not empty).
	ApiRefKeepClusterRules bool
	// ApiRefDelegation is the definition's spec.apiRef.delegation, rendered onto the controller's authn
	// mapping as spec.delegation (#405). nil renders no delegation key.
	ApiRefDelegation *definitionsv1alpha1.ApiRefDelegation
	// AuthnSupport is which optional mapping fields the installed authn CRD serves (AuthnMappingSupport),
	// resolved once per reconcile by the caller. A field it doesn't serve is not rendered.
	AuthnSupport AuthnSupport
	// AuthnNamespace is the authn operator namespace where the ServiceAccount allowlist
	// mapping is created (when ApiRefName is set). Empty defaults to "krateo-system".
	AuthnNamespace string
	// SnowplowURL is snowplow's base URL. When ApiRefName is set, core-provider calls its
	// dispatch-free GET /rbac to enumerate the RESTAction's read-set and grant it to the
	// per-composition group. Required when ApiRefName is set.
	SnowplowURL string
	// AuthnURL is the authn service base URL. snowplow's /rbac is gated by the same JWT middleware
	// as /call, so core-provider exchanges its projected SA token for an authn-issued service JWT
	// and presents it as the Bearer. Empty ⇒ the /rbac call is unauthenticated (snowplow 401).
	AuthnURL string
	// ControllerAuthnURL is the authn base URL the composition controller is given (URL_AUTHN in its
	// ConfigMap), resolved by the caller for where the controller runs (#251 item 4): a remote
	// target's KubernetesTarget.spec.authnUrl, or core-provider's own authn URL for a local one.
	// It must never be empty: the controller reads URL_AUTHN with plumbing's env.String, which returns
	// a set-but-empty value as "", not as its default, so an empty value would leave it without an
	// authn to call. The caller always resolves a default.
	ControllerAuthnURL string
	// CredentialGrantNeededElsewhere says whether ANOTHER definition still needs the credentials Role and
	// RoleBinding this one's gate no longer grants (#769). Both are named per Kind+version, so a sibling
	// on the same placement may share them. Nil, or an error, means "cannot determine", and then nothing
	// is deleted.
	// It is asked about a named Secret (the one this definition's grant was for), not only the one its spec
	// names now, so that a grant the definition has dropped (#778) is judged the same way.
	CredentialGrantNeededElsewhere func(ctx context.Context, credNS, credName string) (bool, error)
	// DefinitionName is this CompositionDefinition's name (Namespace is its namespace). It identifies the
	// definition on the credentials Role it marks (#778). Empty marks nothing and revokes nothing marked.
	DefinitionName string
	// CredentialGrantCleanupDeferred is told when the cleanup of a dropped grant was skipped because the
	// Role list or the sibling answer failed (step names which, err why). The caller surfaces it as a
	// Warning Event. Nil only logs.
	CredentialGrantCleanupDeferred func(step string, err error)
	// DryRunServer is used to determine if the deployment should be applied in dry-run mode. This is ignored in lookup mode
	DryRunServer bool
	// Controller carries this CompositionDefinition's per-Kind CDC tuning (spec.controller). Nil, or
	// nil fields within, are omitted from the Deployment template render so the template's
	// chart-global defaults apply — existing definitions render byte-identically.
	Controller *definitionsv1alpha1.ControllerConfig
	// Profile is the ControllerProfile settings this controller is rendered with (#901), nil for a
	// definition that references none. A field of Controller beats it; a pool member is rendered only
	// its per-member fields (controllerprofile.go).
	Profile *definitionsv1alpha1.ControllerProfileApplied

	// Pool is the controller pool this Kind x version's controller is a member of
	// (spec.controller.pool, docs/design/cdc-pooling.md §5c), or "" for a dedicated controller. A
	// member keeps its per-Kind x version objects (env ConfigMap, derived RBAC, Lease grant, RESTAction
	// RBAC) with the POOL's ServiceAccount as subject, and has no Deployment, ServiceAccount or Service
	// of its own; the pool's objects are applied by EnsurePool.
	Pool string
	// Pools are the pools of ControllerNamespace, when this controller runs where they do (a LOCAL
	// definition): Deploy then stops a controller a pool other than Pool runs before taking it over, and
	// ensures Pool before cutting over to it. Nil for a remote target, which has none (§5c Scope).
	Pools *PoolOptions
	// KeepLiveReplicas makes this apply leave the controller Deployment's spec.replicas as it is live,
	// for a definition that opted into scale-to-zero (#393). provider-runtime's scaletozero helper is
	// then the ONLY writer of replicas, which it requires: the apply is a full Get -> Update, and
	// rendering any value would overwrite the helper's. The live value is copied inside the update
	// loop (objectclient FromCurrent), so a 409 from the helper's concurrent scale re-reads and copies
	// again, and the kept value is never older than the object replaced. Rendering a persisted
	// decision instead left a window in which a stale 0 could be written over a controller the
	// helper had just woken (#393 design note). On create there is no live value, and the chart's
	// replicaCount is rendered. When false (not opted in, or opted out), the chart value is rendered
	// and applied, which also wakes a controller that was at 0.
	KeepLiveReplicas bool
	// KeepDigestHold is set for a definition that pins its chart by digest (#846): an apply keeps a
	// controller Deployment core-provider holds at zero for its current image held (digesthold.go), and
	// releases it when the template carries another image. Not set, the chart's replicas are rendered,
	// which also releases a hold left from before the pin was removed.
	KeepDigestHold bool
}

func resourceNamer(resourceName string, chartVersion string) string {
	return fmt.Sprintf("%s-%s", resourceName, chartVersion)
}

func createRBACResources(gvr schema.GroupVersionResource, rbacNSName, grantNSName types.NamespacedName, rbacFolderPath string) (corev1.ServiceAccount, rbacv1.ClusterRole, rbacv1.ClusterRoleBinding, rbacv1.Role, rbacv1.RoleBinding, error) {
	sa := corev1.ServiceAccount{}
	err := objects.CreateK8sObject(&sa, gvr, rbacNSName, filepath.Join(rbacFolderPath, "serviceaccount.yaml"))
	if err != nil {
		return corev1.ServiceAccount{}, rbacv1.ClusterRole{}, rbacv1.ClusterRoleBinding{}, rbacv1.Role{}, rbacv1.RoleBinding{}, err
	}

	clusterrole := rbacv1.ClusterRole{}
	err = objects.CreateK8sObject(&clusterrole, gvr, rbacNSName, filepath.Join(rbacFolderPath, "clusterrole.yaml"))
	if err != nil {
		return corev1.ServiceAccount{}, rbacv1.ClusterRole{}, rbacv1.ClusterRoleBinding{}, rbacv1.Role{}, rbacv1.RoleBinding{}, err
	}

	clusterrolebinding := rbacv1.ClusterRoleBinding{}
	err = objects.CreateK8sObject(&clusterrolebinding, gvr, rbacNSName, filepath.Join(rbacFolderPath, "clusterrolebinding.yaml"), bindingValues(sa.Name, sa.Namespace)...)
	if err != nil {
		return corev1.ServiceAccount{}, rbacv1.ClusterRole{}, rbacv1.ClusterRoleBinding{}, rbacv1.Role{}, rbacv1.RoleBinding{}, err
	}

	role := rbacv1.Role{}
	err = objects.CreateK8sObject(&role, gvr, grantNSName, filepath.Join(rbacFolderPath, "compositiondefinition-role.yaml"))
	if err != nil {
		return corev1.ServiceAccount{}, rbacv1.ClusterRole{}, rbacv1.ClusterRoleBinding{}, rbacv1.Role{}, rbacv1.RoleBinding{}, err
	}

	rolebinding := rbacv1.RoleBinding{}
	err = objects.CreateK8sObject(&rolebinding, gvr, grantNSName, filepath.Join(rbacFolderPath, "compositiondefinition-rolebinding.yaml"), bindingValues(sa.Name, sa.Namespace)...)
	if err != nil {
		return corev1.ServiceAccount{}, rbacv1.ClusterRole{}, rbacv1.ClusterRoleBinding{}, rbacv1.Role{}, rbacv1.RoleBinding{}, err
	}

	return sa, clusterrole, clusterrolebinding, role, rolebinding, nil
}

func installRBACResources(ctx context.Context, dyn dynamic.Interface, clusterrole rbacv1.ClusterRole, clusterrolebinding rbacv1.ClusterRoleBinding, role rbacv1.Role, rolebinding rbacv1.RoleBinding, sa corev1.ServiceAccount, ownSA bool, hsh *hasher.ObjectHash, applyOpts kubecli.ApplyOptions) error {
	if hsh == nil {
		return fmt.Errorf("hasher is required")
	}
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())
	_, err := applyRecorded(ctx, dyn, clusterRoleGVR, "ClusterRole", auditrec.ActionRBACApply, &clusterrole, applyOpts)
	if err != nil {
		log.Error(err, "installing clusterrole", "name", clusterrole.Name, "namespace", clusterrole.Namespace)
		return err
	}

	err = hsh.SumHash(clusterrole.ObjectMeta.Name, clusterrole.ObjectMeta.Namespace, clusterrole.Rules)
	if err != nil {
		return fmt.Errorf("error hashing clusterrole: %v", err)
	}
	log.Debug("ClusterRole successfully hashed", "name", clusterrole.Name, "namespace", clusterrole.Namespace, "digest", hsh.GetHash())

	_, err = applyRecorded(ctx, dyn, clusterRoleBindingGVR, "ClusterRoleBinding", auditrec.ActionRBACApply, &clusterrolebinding, applyOpts)
	if err != nil {
		log.Error(err, "installing clusterrolebinding", "name", clusterrolebinding.Name, "namespace", clusterrolebinding.Namespace)
		return err
	}
	err = hsh.SumHash(clusterrolebinding.ObjectMeta.Name, clusterrolebinding.ObjectMeta.Namespace, clusterrolebinding.Subjects, clusterrolebinding.RoleRef)
	if err != nil {
		return fmt.Errorf("error hashing clusterrolebinding: %v", err)
	}
	log.Debug("ClusterRoleBinding successfully installed", "name", clusterrolebinding.Name, "namespace", clusterrolebinding.Namespace, "digest", hsh.GetHash())

	_, err = applyRecorded(ctx, dyn, roleGVR, "Role", auditrec.ActionRBACApply, &role, applyOpts)
	if err != nil {
		log.Error(err, "installing role", "name", role.Name, "namespace", role.Namespace)
		return err
	}
	err = hsh.SumHash(role.ObjectMeta.Name, role.ObjectMeta.Namespace, role.Rules)
	if err != nil {
		return fmt.Errorf("error hashing role: %v", err)
	}
	log.Debug("Role successfully installed", "name", role.Name, "namespace", role.Namespace, "digest", hsh.GetHash())

	_, err = applyRecorded(ctx, dyn, roleBindingGVR, "RoleBinding", auditrec.ActionRBACApply, &rolebinding, applyOpts)
	if err != nil {
		log.Error(err, "installing rolebinding", "name", rolebinding.Name, "namespace", rolebinding.Namespace)
		return err
	}
	err = hsh.SumHash(rolebinding.ObjectMeta.Name, rolebinding.ObjectMeta.Namespace, rolebinding.Subjects, rolebinding.RoleRef)
	if err != nil {
		return fmt.Errorf("error hashing rolebinding: %v", err)
	}

	log.Debug("RoleBinding successfully installed", "name", rolebinding.Name, "namespace", rolebinding.Namespace, "digest", hsh.GetHash())

	// A pool member's subject is the pool's ServiceAccount, applied by EnsurePool: only hashed here,
	// as lookupRBACResources hashes it, so the two digests agree (docs/design/cdc-pooling.md §5c).
	if ownSA {
		_, err = applyRecorded(ctx, dyn, serviceAccountGVR, "ServiceAccount", auditrec.ActionRBACApply, &sa, applyOpts)
		if err != nil {
			log.Error(err, "installing serviceaccount", "name", sa.Name, "namespace", sa.Namespace)
			return err
		}
	}
	err = hsh.SumHash(sa.ObjectMeta.Name, sa.ObjectMeta.Namespace)
	if err != nil {
		return fmt.Errorf("error hashing serviceaccount: %v", err)
	}
	log.Debug("ServiceAccount successfully installed", "name", sa.Name, "namespace", sa.Namespace, "digest", hsh.GetHash())

	return nil
}

func lookupRBACResources(ctx context.Context, dyn dynamic.Interface, clusterrole rbacv1.ClusterRole, clusterrolebinding rbacv1.ClusterRoleBinding, role rbacv1.Role, rolebinding rbacv1.RoleBinding, sa corev1.ServiceAccount, ownSA bool, hsh *hasher.ObjectHash) error {
	if hsh == nil {
		return fmt.Errorf("hasher is required")
	}
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())

	err := kubecli.Get(ctx, dyn, clusterRoleGVR, &clusterrole)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Debug("ClusterRole not found", "name", clusterrole.Name, "namespace", clusterrole.Namespace)
			clusterrole = rbacv1.ClusterRole{}
		} else {
			return fmt.Errorf("error getting clusterrole: %w", err)
		}
	}
	err = hsh.SumHash(clusterrole.ObjectMeta.Name, clusterrole.ObjectMeta.Namespace, clusterrole.Rules)
	if err != nil {
		return fmt.Errorf("error hashing clusterrole: %v", err)
	}
	log.Debug("ClusterRole successfully fetched", "name", clusterrole.Name, "namespace", clusterrole.Namespace, "digest", hsh.GetHash())

	err = kubecli.Get(ctx, dyn, clusterRoleBindingGVR, &clusterrolebinding)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Debug("ClusterRoleBinding not found", "name", clusterrolebinding.Name, "namespace", clusterrolebinding.Namespace)
			clusterrolebinding = rbacv1.ClusterRoleBinding{}
		} else {
			return fmt.Errorf("error getting clusterrolebinding: %w", err)
		}
	}
	err = hsh.SumHash(clusterrolebinding.ObjectMeta.Name, clusterrolebinding.ObjectMeta.Namespace, clusterrolebinding.Subjects, clusterrolebinding.RoleRef)
	if err != nil {
		return fmt.Errorf("error hashing clusterrolebinding: %v", err)
	}
	log.Debug("ClusterRoleBinding successfully fetched", "name", clusterrolebinding.Name, "namespace", clusterrolebinding.Namespace, "digest", hsh.GetHash())

	err = kubecli.Get(ctx, dyn, roleGVR, &role)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Debug("Role not found", "name", role.Name, "namespace", role.Namespace)
			role = rbacv1.Role{}
		} else {
			return fmt.Errorf("error getting role: %w", err)
		}
	}
	err = hsh.SumHash(role.ObjectMeta.Name, role.ObjectMeta.Namespace, role.Rules)
	if err != nil {
		return fmt.Errorf("error hashing role: %v", err)
	}
	log.Debug("Role successfully fetched", "name", role.Name, "namespace", role.Namespace, "digest", hsh.GetHash())

	err = kubecli.Get(ctx, dyn, roleBindingGVR, &rolebinding)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Debug("RoleBinding not found", "name", rolebinding.Name, "namespace", rolebinding.Namespace)
			rolebinding = rbacv1.RoleBinding{}
		} else {
			return fmt.Errorf("error getting rolebinding: %w", err)
		}
	}
	err = hsh.SumHash(rolebinding.ObjectMeta.Name, rolebinding.ObjectMeta.Namespace, rolebinding.Subjects, rolebinding.RoleRef)
	if err != nil {
		return fmt.Errorf("error hashing rolebinding: %v", err)
	}
	log.Debug("RoleBinding successfully fetched", "name", rolebinding.Name, "namespace", rolebinding.Namespace, "digest", hsh.GetHash())

	if ownSA {
		err = kubecli.Get(ctx, dyn, serviceAccountGVR, &sa)
		if err != nil {
			if apierrors.IsNotFound(err) {
				log.Debug("ServiceAccount not found", "name", sa.Name, "namespace", sa.Namespace)
				sa = corev1.ServiceAccount{}
			} else {
				return fmt.Errorf("error getting serviceaccount: %w", err)
			}
		}
	}
	err = hsh.SumHash(sa.ObjectMeta.Name, sa.ObjectMeta.Namespace)
	if err != nil {
		return fmt.Errorf("error hashing serviceaccount: %v", err)
	}
	log.Debug("ServiceAccount successfully fetched", "name", sa.Name, "namespace", sa.Namespace, "digest", hsh.GetHash())

	return nil
}

func uninstallRBACResources(ctx context.Context, dyn dynamic.Interface, clusterrole rbacv1.ClusterRole, clusterrolebinding rbacv1.ClusterRoleBinding, role rbacv1.Role, rolebinding rbacv1.RoleBinding, sa corev1.ServiceAccount, keepClusterScoped bool, keepGrant bool) error {
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())

	if keepClusterScoped {
		log.Debug("Keeping shared cluster-scoped RBAC: another definition still uses this controller version",
			"clusterrole", clusterrole.Name, "clusterrolebinding", clusterrolebinding.Name)
	} else {
		_, err := uninstallRecorded(ctx, dyn, clusterRoleGVR, "ClusterRole", auditrec.ActionRBACDelete, &clusterrole, kubecli.UninstallOptions{})
		if err != nil {
			log.Error(err, "Error uninstalling clusterrole", "name", clusterrole.Name, "namespace", clusterrole.Namespace)
			return err
		}
		log.Debug("ClusterRole successfully uninstalled", "name", clusterrole.Name, "namespace", clusterrole.Namespace)

		_, err = uninstallRecorded(ctx, dyn, clusterRoleBindingGVR, "ClusterRoleBinding", auditrec.ActionRBACDelete, &clusterrolebinding, kubecli.UninstallOptions{})
		if err != nil {
			log.Error(err, "Error uninstalling clusterrolebinding", "name", clusterrolebinding.Name, "namespace", clusterrolebinding.Namespace)
			return err
		}
		log.Debug("ClusterRoleBinding successfully uninstalled", "name", clusterrolebinding.Name, "namespace", clusterrolebinding.Namespace)
	}

	var err error
	if !keepGrant {
		_, err = uninstallRecorded(ctx, dyn, roleGVR, "Role", auditrec.ActionRBACDelete, &role, kubecli.UninstallOptions{})
		if err != nil {
			log.Error(err, "uninstalling role", "name", role.Name, "namespace", role.Namespace)
			return err
		}
		log.Debug("Role successfully uninstalled", "name", role.Name, "namespace", role.Namespace)

		_, err = uninstallRecorded(ctx, dyn, roleBindingGVR, "RoleBinding", auditrec.ActionRBACDelete, &rolebinding, kubecli.UninstallOptions{})
		if err != nil {
			log.Error(err, "uninstalling rolebinding", "name", rolebinding.Name, "namespace", rolebinding.Namespace)
			return err
		}
		log.Debug("RoleBinding successfully uninstalled", "name", rolebinding.Name, "namespace", rolebinding.Namespace)
	}

	_, err = uninstallRecorded(ctx, dyn, serviceAccountGVR, "ServiceAccount", auditrec.ActionRBACDelete, &sa, kubecli.UninstallOptions{})
	if err != nil {
		log.Error(err, "uninstalling serviceaccount", "name", sa.Name, "namespace", sa.Namespace)
		return err
	}
	log.Debug("ServiceAccount successfully uninstalled", "name", sa.Name, "namespace", sa.Namespace)

	return nil
}

func Deploy(ctx context.Context, kube client.Client, opts DeployOptions) (digest string, err error) {
	applyOpts := kubecli.ApplyOptions{}

	namespacedName, err := controllerObjectName(opts.ControllerNamespace, opts.GVR)
	if err != nil {
		return "", err
	}

	if opts.DryRunServer {
		applyOpts.DryRun = []string{"All"}
	}

	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())

	// A controller leaving a pool (for a dedicated Deployment, or for another pool) is stopped there
	// first: everything below re-subjects what it runs with to another identity (#652).
	leaseGuarded := false
	if opts.Pools != nil && !opts.DryRunServer {
		if _, err := releasePoolMember(ctx, opts.DynClient, opts.ControllerNamespace, opts.GVR, opts.Pool, 0, opts.Pools.LeaseTimings); err != nil {
			return "", fmt.Errorf("leaving the pool that ran this controller: %w", err)
		}
		if leaseGuarded, err = deployedWithLease(ctx, opts.DynClient, opts.ControllerNamespace, opts.GVR); err != nil {
			return "", err
		}
	}

	sa, clusterrole, clusterrolebinding, role, rolebinding, err := createRBACResources(opts.GVR, getCDCrbacNN(namespacedName), getCDCrbacNN(types.NamespacedName{Namespace: opts.Namespace, Name: namespacedName.Name}), opts.RBACFolderPath)
	if err != nil {
		return "", err
	}
	// A pool member binds the pool's ServiceAccount, not its own (docs/design/cdc-pooling.md §5c).
	dedicatedSA := sa
	sa, ownSA := controllerSubject(opts, sa)
	if !ownSA {
		repointBindings(sa, &clusterrolebinding.Subjects, &rolebinding.Subjects)
	}

	hsh := hasher.NewFNVObjectHash()
	credNS, credName, hasCred := opts.Spec.CredentialSecret()
	// A pullSecretRef in another namespace is granted nothing until its Secret opts in (the same rule the pull
	// applies): the Role would otherwise let the controller read a Secret the pull refuses to use.
	gate := grantAllowed
	if hasCred {
		gate = pullSecretGrant(ctx, opts.hubDyn(), opts.Spec, opts.Namespace)
	}
	// A denied gate also REMOVES a grant made while the opt-in stood (#769). A dry run only previews.
	if hasCred && gate == grantDenied && !opts.DryRunServer {
		if err = revokeCredentialGrant(ctx, opts, namespacedName, sa, credNS, credName); err != nil {
			return "", err
		}
	}
	// A grant this definition marked and its spec no longer names (the block removed, or another Secret or
	// namespace) is revoked or released too (#778). A dry run only previews.
	if !opts.DryRunServer {
		plan, perr := planMarkedGrantRevocations(ctx, opts, namespacedName, credNS, hasCred)
		if perr != nil {
			return "", perr
		}
		if err = revokeMarkedGrants(ctx, opts, plan); err != nil {
			return "", err
		}
	}
	hasCred = hasCred && gate == grantAllowed
	if hasCred {
		role := rbacv1.Role{}
		err = objects.CreateK8sObject(&role,
			opts.GVR,
			getCDCrbacNN(types.NamespacedName{Namespace: credNS, Name: namespacedName.Name}),
			filepath.Join(opts.RBACFolderPath, "secret-role.yaml"),
			secretRoleValues(credName)...)
		if err != nil {
			log.Error(err, "creating role")
			return "", err
		}
		// Mark the grant as this definition's (and keep every sibling's marker): the record a later
		// reconcile reads to find a grant the spec no longer names (#778).
		markGrant(&role, opts.Namespace, opts.DefinitionName)
		roleOpts := applyOpts
		roleOpts.FromCurrent = keepOtherGrantMarkers

		_, err = applyRecorded(ctx, opts.DynClient, roleGVR, "Role", auditrec.ActionRBACApply, &role, roleOpts)
		if err != nil {
			log.Error(err, "installing role")
			return "", err
		}
		err = hsh.SumHash(role.ObjectMeta.Name, role.ObjectMeta.Namespace, role.Rules, grantMarkedFor(&role, opts.Namespace, opts.DefinitionName))
		if err != nil {
			return "", fmt.Errorf("error hashing role: %v", err)
		}

		log.Debug("Role successfully hashed", "gvr", opts.GVR.String(), "name", role.Name, "namespace", role.Namespace, "digest", hsh.GetHash())

		rolebinding := rbacv1.RoleBinding{}
		err := objects.CreateK8sObject(&rolebinding,
			opts.GVR,
			getCDCrbacNN(types.NamespacedName{Namespace: credNS, Name: namespacedName.Name}),
			filepath.Join(opts.RBACFolderPath, "secret-rolebinding.yaml"),
			bindingValues(sa.Name, sa.Namespace)...)
		if err != nil {
			log.Error(err, "creating rolebinding")
			return "", err
		}

		_, err = applyRecorded(ctx, opts.DynClient, roleBindingGVR, "RoleBinding", auditrec.ActionRBACApply, &rolebinding, applyOpts)
		if err != nil {
			log.Error(err, "installing rolebinding")
			return "", err
		}
		err = hsh.SumHash(rolebinding.ObjectMeta.Name, rolebinding.ObjectMeta.Namespace, rolebinding.Subjects, rolebinding.RoleRef)
		if err != nil {
			return "", fmt.Errorf("error hashing rolebinding: %v", err)
		}
		log.Debug("RoleBinding successfully installed", "gvr", opts.GVR.String(), "name", rolebinding.Name, "namespace", rolebinding.Namespace, "digest", hsh.GetHash())
	}

	err = installRBACResources(ctx, opts.DynClient, clusterrole, clusterrolebinding, role, rolebinding, sa, ownSA, &hsh, applyOpts)
	if err != nil {
		return "", err
	}

	// The ownership Lease grant (cdc-pooling step 2), beside the ServiceAccount it is for.
	leaseRole, leaseBinding, err := renderLeaseRBAC(opts.GVR, getCDCrbacNN(namespacedName), opts.RBACFolderPath, sa.Name, sa.Namespace)
	if err != nil {
		return "", err
	}
	if err = installLeaseRBAC(ctx, opts.DynClient, leaseRole, leaseBinding, &hsh, applyOpts); err != nil {
		return "", err
	}

	// The controller's authn mapping, on the cluster it runs in (DynClient: a remote target's for a
	// remote definition, #251), so it can exchange its projected token for a service JWT. core-provider's
	// OWN mapping is not written here but ensured by the caller, before Deploy (EnsureSelfAuthnMapping).
	err = applyAuthnServiceAccountMapping(ctx, opts.DynClient, opts, sa.Name, sa.Namespace, &hsh, applyOpts)
	if err != nil {
		return "", err
	}

	// ...and grant the per-composition group exactly the in-cluster reads the referenced
	// RESTAction performs (snowplow GET /rbac). A read-set that cannot be fetched returns before
	// anything is written, and the controller reports its cause as ApiRefRBACComplete=False.
	err = applyRestActionRBAC(ctx, opts.DynClient, opts, sa.Name, &hsh, applyOpts)
	if err != nil {
		return "", err
	}

	// The CD's published schema: in the CD's own namespace, on the hub (schemaconfigmap.go).
	jsonSchemaConfigmap, err := applySchemaConfigMap(ctx, opts, namespacedName, applyOpts, log)
	if err != nil {
		return "", err
	}
	err = hsh.SumHash(jsonSchemaConfigmap.ObjectMeta.Name, jsonSchemaConfigmap.ObjectMeta.Namespace)
	if err != nil {
		return "", fmt.Errorf("error hashing JSON schema configmap: %v", err)
	}
	log.Debug("JSON Schema ConfigMap successfully installed", "gvr", opts.GVR.String(), "name", jsonSchemaConfigmap.Name, "namespace", jsonSchemaConfigmap.Namespace, "digest", hsh.GetHash())

	cm := corev1.ConfigMap{}
	err = objects.CreateK8sObject(&cm, opts.GVR, getCDCConfigmapNN(namespacedName), opts.ConfigmapTemplatePath,
		envConfigMapValues(sa.Name, sa.Namespace, opts)...)
	if err != nil {
		return "", err
	}
	// The label is the membership (pool_index.go): from here on, any recomputation of the pool's index
	// lists this controller, so a dedicated one that cannot hold the Lease is retired before it.
	if opts.poolMember() {
		if !opts.DryRunServer && !leaseGuarded {
			if err := cutoverToPool(ctx, opts, namespacedName, dedicatedSA); err != nil {
				return "", err
			}
		}
		if cm.Labels == nil {
			cm.Labels = map[string]string{}
		}
		cm.Labels[PoolLabel] = opts.Pool
	}
	_, err = kubecli.Apply(ctx, opts.DynClient, configMapGVR, &cm, applyOpts)
	if err != nil {
		log.Error(err, "installing configmap")
		return "", err
	}
	err = hsh.SumHash(cm.ObjectMeta.Name, cm.ObjectMeta.Namespace, cm.Data)
	if err != nil {
		return "", fmt.Errorf("error hashing configmap: %v", err)
	}
	log.Debug("Configmap successfully installed", "gvr", opts.GVR.String(), "name", cm.Name, "namespace", cm.Namespace, "digest", hsh.GetHash())

	// A pool member has no Deployment, ServiceAccount or Service of its own (docs/design/cdc-pooling.md
	// §5c): the pool's process runs it, from the env ConfigMap above. Joining the pool retires the
	// dedicated controller, stop-before-start by the ownership Lease. Lookup stops at the same point, so
	// the digests agree.
	if opts.poolMember() {
		if !opts.DryRunServer {
			if err := joinPool(ctx, opts, namespacedName, dedicatedSA); err != nil {
				return "", err
			}
		}
		return hsh.GetHash(), nil
	}

	dep := appsv1.Deployment{}
	depValues, err := cdcDeploymentValues(sa.Name, opts, cm.Data)
	if err != nil {
		return "", err
	}
	err = objects.CreateK8sObject(
		&dep,
		opts.GVR,
		getCDCDeploymentNN(namespacedName),
		opts.DeploymentTemplatePath,
		depValues...)
	if err != nil {
		return "", err
	}
	_, err = kubecli.Apply(ctx, opts.DynClient, deploymentGVR, &dep, deploymentApplyOptions(applyOpts, opts))
	if err != nil {
		log.Error(err, "installing deployment")
		return "", err
	}

	deployment.CleanFromRestartAnnotation(&dep)

	err = hsh.SumHash(dep.ObjectMeta.Name, dep.ObjectMeta.Namespace, dep.Spec)
	if err != nil {
		return "", fmt.Errorf("error hashing deployment spec: %v", err)
	}
	log.Debug("Deployment successfully installed", "gvr", opts.GVR.String(), "name", dep.Name, "namespace", dep.Namespace, "digest", hsh.GetHash())

	service, err := serviceTemplateMounted(opts.ServiceTemplatePath)
	if err != nil {
		return "", err
	}
	if service {
		svc := corev1.Service{}
		err = objects.CreateK8sObject(&svc, opts.GVR, getCDCDeploymentNN(namespacedName), opts.ServiceTemplatePath)
		if err != nil {
			log.Error(err, "creating service")
			return "", err
		}

		_, err = kubecli.Apply(ctx, opts.DynClient, serviceGVR, &svc, applyOpts)
		if err != nil {
			log.Error(err, "installing service")
			return "", err
		}
		err = hsh.SumHash(svc.ObjectMeta.Name, svc.ObjectMeta.Namespace, svc.Spec)
		if err != nil {
			return "", fmt.Errorf("error hashing service: %v", err)
		}
		log.Debug("Service successfully installed", "gvr", opts.GVR.String(), "name", svc.Name, "namespace", svc.Namespace, "digest", hsh.GetHash())
	}

	if !opts.DryRunServer {
		// Wait for deployment to be ready after creation
		err := watcher.NewWatcher(opts.DynClient,
			appsv1.SchemeGroupVersion.WithResource("deployments"),
			1*time.Minute,
			deployment.IsReady).WatchResource(ctx, dep.GetNamespace(), dep.GetName())
		if err != nil {
			log.Error(err, "waiting for deployment to be ready")
			return "", fmt.Errorf("error waiting for deployment to be ready: %w", err)
		}

		// NO RESTART HERE (#391). This used to patch kubectl.kubernetes.io/restartedAt after the apply
		// so the controller re-read its env ConfigMap. That was a SECOND template write: when the
		// deployment controller synced between the two, every Update rolled the cdc twice (43 of 68
		// cdcs on 2.13.75's roll on krateo-057). The env ConfigMap's checksum is now in the pod
		// template (cdcDeploymentValues), so a ConfigMap change rolls the pod in the same write.
	}

	return hsh.GetHash(), nil
}

func Undeploy(ctx context.Context, kube client.Client, opts UndeployOptions) error {
	namespacedName, err := controllerObjectName(opts.ControllerNamespace, opts.GVR)
	if err != nil {
		return err
	}

	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())

	// Safety net: when this teardown will delete the CRD (!SkipCRD), never proceed while
	// live composition instances still exist. The controller drains instances per-version
	// using the krateo.io/composition-version label (stamped by a MutatingAdmissionPolicy);
	// if that policy is absent in the target the label-filtered drain is a silent no-op, so
	// guard here with an UNFILTERED list before tearing anything down. Refusing up front
	// keeps the CDC alive to finalize those instances instead of orphaning them, and
	// prevents the CRD deletion from cascade-garbage-collecting every instance.
	if !opts.SkipCRD {
		remaining, err := opts.DynamicClient.Resource(opts.GVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("error listing composition instances before teardown: %w", err)
		}
		if len(remaining.Items) > 0 {
			log.Debug("Refusing to undeploy while composition instances still exist",
				"gvr", opts.GVR.String(), "count", len(remaining.Items))
			return ErrCompositionStillExist
		}
	}

	sa, clusterrole, clusterrolebinding, role, rolebinding, err := createRBACResources(opts.GVR, getCDCrbacNN(namespacedName), getCDCrbacNN(types.NamespacedName{Namespace: opts.Namespace, Name: namespacedName.Name}), opts.RBACFolderPath)
	if err != nil {
		return err
	}

	jsonSchemaConfigmap := corev1.ConfigMap{}
	hub := hubOr(opts.HubDynamicClient, opts.DynamicClient)
	schemaNN := schemaConfigMapNN(opts.Namespace, namespacedName)
	err = objects.CreateK8sObject(&jsonSchemaConfigmap, opts.GVR, schemaNN, opts.JsonSchemaTemplatePath,
		schemaConfigMapValues(string(opts.JsonSchemaBytes))...)
	if err != nil {
		return fmt.Errorf("error creating ConfigMap for JSON schema: %w", err)
	}
	_, err = kubecli.Uninstall(ctx, hub, configMapGVR, &jsonSchemaConfigmap, kubecli.UninstallOptions{})
	if err != nil {
		log.Error(err, "Error uninstalling ConfigMap for JSON schema")
		return err
	}
	// The legacy controller-namespace copy, under the same guard as Deploy.
	if legacy := getJsonSchemaConfigmapNN(namespacedName); legacy != schemaNN {
		if ok, _ := legacySchemaConfigMapRemovable(ctx, hub, opts.ControllerNamespace, opts.Namespace, opts.GVR); ok {
			if err := removeLegacySchemaConfigMap(ctx, hub, legacy); err != nil {
				return err
			}
		}
	}
	log.Debug("JSON Schema ConfigMap successfully uninstalled", "gvr", opts.GVR.String(), "name", jsonSchemaConfigmap.Name, "namespace", jsonSchemaConfigmap.Namespace)

	dep := appsv1.Deployment{}
	err = objects.CreateK8sObject(
		&dep,
		opts.GVR,
		getCDCDeploymentNN(namespacedName),
		opts.DeploymentTemplatePath,
		// Undeploy renders the Deployment only to delete it by name; the token volume is
		// irrelevant here.
		deploymentIdentityValues(sa.Name, "")...)
	if err != nil {
		return err
	}

	_, err = kubecli.Uninstall(ctx, opts.DynamicClient, deploymentGVR, &dep, kubecli.UninstallOptions{})
	if err != nil {
		log.Error(err, "Error uninstalling deployment", "gvr", opts.GVR.String(), "name", dep.Name, "namespace", dep.Namespace)
		return err
	}
	log.Debug("Deployment successfully uninstalled", "gvr", opts.GVR.String(), "name", dep.Name, "namespace", dep.Namespace)

	// #263. The Uninstall above returns when the apiserver ACCEPTS the delete. The pod is then
	// Terminating and has begun its graceful-shutdown drain — unstructured-runtime keeps it alive
	// for GracefulShutdownTimeout (30s by default) precisely so an in-flight reconcile can finish.
	// Everything below this point deletes that pod's ServiceAccount, RBAC and authn mapping, so
	// without this wait the drain window survives and the IDENTITY does not: the controller spends
	// 30s unable to read or write anything, and whatever it still owed is lost.
	//
	// That is how a composition ends up recording a resource the release no longer renders. A
	// version migration killed the outgoing controller between its helm upgrade and its status
	// write, and status.managed kept the old name (#261).
	//
	// Two protections already existed and neither covers this. The runtime's drain window is one;
	// the chart's cdc.terminationGracePeriodSeconds (45s) is the other, and its comment says it
	// "must exceed the graceful-shutdown drain window so the kubelet does not SIGKILL mid-drain".
	// Both are correct. They defend against the KUBELET. Nothing defended against the controller
	// that requested the deletion revoking the identity the drain depends on.
	if err := waitForControllerDrained(ctx, opts.KubeClient, &dep, opts.DrainTimeout); err != nil {
		// Deliberately fatal rather than falling through. "I could not confirm the pod is gone" is
		// exactly the unverifiable case where proceeding is the destructive choice: revoking an
		// identity from under a controller that is still reconciling loses writes, while leaving a
		// ServiceAccount behind costs nothing and the next reconcile retries idempotently.
		if errors.Is(err, ErrDrainUnobservable) {
			// #270. The capability to observe the drain is missing, which no retry fixes. Decline
			// to revoke the identity -- so no in-flight write can be lost -- and RETURN SUCCESS so
			// the migration completes. The ServiceAccount and its RBAC are deliberately left
			// behind; they are harmless and a later reconcile reclaims them once the grant exists.
			log.Error(err, "Cannot observe the retiring controller's drain, so its identity will "+
				"NOT be revoked and will be left in place. Grant the controller 'list' on core/v1 "+
				"pods; the migration is completing without the drain guarantee",
				"gvr", opts.GVR.String(), "name", dep.Name, "namespace", dep.Namespace)
			return nil
		}
		log.Error(err, "Refusing to revoke the retiring controller's identity before it has drained",
			"gvr", opts.GVR.String(), "name", dep.Name, "namespace", dep.Namespace)
		return fmt.Errorf("waiting for retiring controller to drain: %w", err)
	}

	// The same for a controller a pool runs: it has no Deployment, and its pod is the pool's. It is
	// dropped from the pool's index, and its ownership Lease says when it has stopped (#652).
	if opts.LocalPools {
		if _, err := releasePoolMember(ctx, opts.DynamicClient, opts.ControllerNamespace, opts.GVR, "", opts.DrainTimeout, opts.LeaseTimings); err != nil {
			if errors.Is(err, ErrDrainUnobservable) {
				log.Error(err, "Cannot observe the retiring pool member's drain, so its identity will "+
					"NOT be revoked and will be left in place. Grant the controller 'get' on "+
					"coordination.k8s.io/v1 leases; the migration is completing without the drain guarantee",
					"gvr", opts.GVR.String(), "namespace", opts.ControllerNamespace)
				return nil
			}
			log.Error(err, "Refusing to revoke the retiring controller's identity before its pool has stopped it", "gvr", opts.GVR.String())
			return fmt.Errorf("waiting for the retiring controller's pool to stop it: %w", err)
		}
	}

	cm := corev1.ConfigMap{}
	err = objects.CreateK8sObject(&cm, opts.GVR, getCDCConfigmapNN(namespacedName), opts.ConfigmapTemplatePath,
		envConfigMapValues(sa.Name, sa.Namespace, DeployOptions{})...)
	if err != nil {
		return err
	}

	_, err = kubecli.Uninstall(ctx, opts.DynamicClient, configMapGVR, &cm, kubecli.UninstallOptions{})
	if err != nil {
		log.Error(err, "uninstalling configmap")
		return err
	}
	log.Debug("Configmap successfully uninstalled", "gvr", opts.GVR.String(), "name", cm.Name, "namespace", cm.Namespace)

	err = uninstallRBACResources(ctx, opts.DynamicClient, clusterrole, clusterrolebinding, role, rolebinding, sa, opts.keepShared(), opts.Relocating)
	if err != nil {
		return err
	}

	// The ownership Lease grant goes with the ServiceAccount it was for (deleted just above), after
	// the drain. The Lease object itself is owned by that Role (the controller sets it, #1076), so
	// Kubernetes removes it. One that a controller before 2.13.197 left has no owner and stays: it names only a
	// holder that no longer exists, and the next controller for this Kind x version takes it over.
	leaseRole, leaseBinding, err := renderLeaseRBAC(opts.GVR, getCDCrbacNN(namespacedName), opts.RBACFolderPath, sa.Name, sa.Namespace)
	if err != nil {
		return err
	}
	if err = uninstallLeaseRBAC(ctx, opts.DynamicClient, leaseRole, leaseBinding); err != nil {
		return err
	}

	// Remove the authn allowlist mapping (no-op if absent / authn CRD not installed). Done
	// unconditionally so it is cleaned up even if apiRef was removed before undeploy.
	err = deleteAuthnServiceAccountMapping(ctx, opts.KubeClient, opts.AuthnNamespace, sa.Namespace, sa.Name)
	if err != nil {
		return err
	}

	// NOT deleted here: authn's clientconfig Secret for this identity. core-provider never creates it
	// (authn issues it at the identity's first login), and 2.13.77 deleting it on every Undeploy was a
	// 403 (core-provider's ClusterRole grants secrets only get/list/watch). Because it ran LAST, after
	// the real teardown, every Undeploy that was re-run (a re-triggered retirement, a definition
	// delete) wedged on it (#416). Deleting another component's object would need delete on every
	// Secret in that scope for one cleanup core-provider doesn't own, so the lifecycle belongs to
	// authn (Diego, 2026-11-09): authn 0.40.0 sets an ownerReference from the Secret to the mapping,
	// which core-provider still deletes, so the garbage collector removes it.

	// Remove the apiRef RBAC (ClusterRole + binding) by name; not-found is tolerated. Its name has
	// no namespace in it, so it is shared with any other definition on this Kind+version.
	if !opts.keepShared() {
		err = deleteRestActionRBAC(ctx, opts.KubeClient, sa.Name)
		if err != nil {
			return err
		}
		// ...and the Roles that grant its namespaced reads, found by label across every namespace. A
		// failed LIST is an error here, never "none".
		if opts.ApiRefPerNamespace && !opts.KeepApiRefRoles {
			if err = DeleteApiRefRoles(ctx, opts.DynamicClient, restActionRBACName(sa.Name)); err != nil {
				return err
			}
		}
	}

	service, err := serviceTemplateMounted(opts.ServiceTemplatePath)
	if err != nil {
		return err
	}
	if service {
		svc := corev1.Service{}
		err = objects.CreateK8sObject(&svc, opts.GVR, getCDCDeploymentNN(namespacedName), opts.ServiceTemplatePath)
		if err != nil {
			log.Error(err, "creating service")
			return err
		}

		_, err = kubecli.Uninstall(ctx, opts.DynamicClient, serviceGVR, &svc, kubecli.UninstallOptions{})
		if err != nil {
			log.Error(err, "uninstalling service")
			return err
		}
		log.Debug("Service successfully uninstalled", "gvr", opts.GVR.String(), "name", svc.Name, "namespace", svc.Namespace)
	}

	// The credentials Role/RoleBinding live in the Secret's namespace under the shared
	// {resource}-{apiVersion} name; outside this definition's namespace another definition on the
	// same version may be using them.
	credNS, credName, hasCred := opts.Spec.CredentialSecret()
	keepCredentialsRBAC := opts.keepShared() && hasCred &&
		credNS != opts.Namespace
	if hasCred && keepCredentialsRBAC && !opts.Relocating {
		// The Role stays for the definitions that share it; this one's reference to it does not (#778).
		kept := rbacv1.Role{}
		err = objects.CreateK8sObject(&kept, opts.GVR, getCDCrbacNN(types.NamespacedName{Namespace: credNS, Name: namespacedName.Name}), filepath.Join(opts.RBACFolderPath, "secret-role.yaml"), secretRoleValues(credName)...)
		if err != nil {
			log.Error(err, "creating role")
			return err
		}
		if err = dropGrantMarker(ctx, opts.DynamicClient, kept.Namespace, kept.Name, opts.Namespace, opts.DefinitionName); err != nil {
			return err
		}
	}
	if hasCred && !keepCredentialsRBAC {
		role := rbacv1.Role{}
		err = objects.CreateK8sObject(&role, opts.GVR, getCDCrbacNN(types.NamespacedName{Namespace: credNS, Name: namespacedName.Name}), filepath.Join(opts.RBACFolderPath, "secret-role.yaml"), secretRoleValues(credName)...)
		if err != nil {
			log.Error(err, "creating role")
			return err
		}

		_, err = uninstallRecorded(ctx, opts.DynamicClient, roleGVR, "Role", auditrec.ActionRBACDelete, &role, kubecli.UninstallOptions{})
		if err != nil {
			log.Error(err, "uninstalling role")
			return err
		}
		log.Debug("Role successfully uninstalled", "gvr", opts.GVR.String(), "name", role.Name, "namespace", role.Namespace)

		rolebinding := rbacv1.RoleBinding{}
		err = objects.CreateK8sObject(&rolebinding, opts.GVR, getCDCrbacNN(types.NamespacedName{Namespace: credNS, Name: namespacedName.Name}), filepath.Join(opts.RBACFolderPath, "secret-rolebinding.yaml"), bindingValues(sa.Name, sa.Namespace)...)
		if err != nil {
			log.Error(err, "creating rolebinding")
			return err
		}

		_, err = uninstallRecorded(ctx, opts.DynamicClient, roleBindingGVR, "RoleBinding", auditrec.ActionRBACDelete, &rolebinding, kubecli.UninstallOptions{})
		if err != nil {
			log.Error(err, "uninstalling rolebinding")
			return err
		}
		log.Debug("RoleBinding successfully uninstalled", "gvr", opts.GVR.String(), "name", rolebinding.Name, "namespace", rolebinding.Namespace)
	}

	log.Debug("RBAC resources successfully uninstalled", "gvr", opts.GVR.String())

	if !opts.SkipCRD {
		err := crd.Uninstall(ctx, opts.KubeClient, opts.GVR.GroupResource())
		if err != nil {
			log.Debug("Error uninstalling CRD", "name", opts.GVR.GroupResource().String(), "error", err)
			return err
		}
		log.Debug("CRD successfully uninstalled", "name", opts.GVR.GroupResource().String())
	}

	return nil
}

// This function is used to lookup the current state of the deployment and return the hash of the current state
// This is used to determine if the deployment needs to be updated or not
func Lookup(ctx context.Context, kube client.Client, opts DeployOptions) (digest string, err error) {
	namespacedName, err := controllerObjectName(opts.ControllerNamespace, opts.GVR)
	if err != nil {
		return "", err
	}

	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())

	sa, clusterrole, clusterrolebinding, role, rolebinding, err := createRBACResources(opts.GVR, getCDCrbacNN(namespacedName), getCDCrbacNN(types.NamespacedName{Namespace: opts.Namespace, Name: namespacedName.Name}), opts.RBACFolderPath)
	if err != nil {
		return "", err
	}
	// A pool member binds the pool's ServiceAccount, not its own (docs/design/cdc-pooling.md §5c).
	sa, ownSA := controllerSubject(opts, sa)
	if !ownSA {
		repointBindings(sa, &clusterrolebinding.Subjects, &rolebinding.Subjects)
	}

	hsh := hasher.NewFNVObjectHash()
	credNS, credName, hasCred := opts.Spec.CredentialSecret()
	// A pullSecretRef in another namespace is granted nothing until its Secret opts in (the same rule the pull
	// applies): the Role would otherwise let the controller read a Secret the pull refuses to use.
	gate := grantAllowed
	if hasCred {
		gate = pullSecretGrant(ctx, opts.hubDyn(), opts.Spec, opts.Namespace)
	}
	// Deploy (not a dry run) deletes a grant a denied gate leaves behind (#769), so one still standing is
	// drift: it is hashed, where a revoked-and-removed grant is not, and Observe then runs Update.
	if hasCred && gate == grantDenied {
		stale, serr := staleCredentialGrant(ctx, opts, namespacedName, sa, credNS, credName)
		if serr != nil {
			return "", serr
		}
		for _, o := range stale {
			if err = hsh.SumHash("stale-credential-grant", o.kind, o.obj.GetNamespace(), o.obj.GetName()); err != nil {
				return "", fmt.Errorf("error hashing stale credential grant: %v", err)
			}
		}
	}
	// ...and a marked grant the spec no longer names, which Deploy revokes or releases (#778), likewise.
	dropped, perr := planMarkedGrantRevocations(ctx, opts, namespacedName, credNS, hasCred)
	if perr != nil {
		return "", perr
	}
	for _, g := range dropped {
		if err = hsh.SumHash("dropped-credential-grant", g.role.Namespace, g.role.Name, int(g.action)); err != nil {
			return "", fmt.Errorf("error hashing dropped credential grant: %v", err)
		}
	}
	hasCred = hasCred && gate == grantAllowed
	if hasCred {
		role := rbacv1.Role{}
		err = objects.CreateK8sObject(&role, opts.GVR, getCDCrbacNN(types.NamespacedName{Namespace: credNS, Name: namespacedName.Name}), filepath.Join(opts.RBACFolderPath, "secret-role.yaml"), secretRoleValues(credName)...)
		if err != nil {
			log.Error(err, "creating role")
			return "", err
		}

		err = kubecli.Get(ctx, opts.DynClient, roleGVR, &role)
		if apierrors.IsNotFound(err) {
			// Lost, like any other object below: it hashes as empty, so Observe sees drift and Update writes it
			// again. An error here would end the Observe before that, on every pass.
			log.Debug("Role not found", "gvr", opts.GVR.String(), "name", role.Name, "namespace", role.Namespace)
			role = rbacv1.Role{}
		} else if err != nil {
			log.Error(err, "fetching role")
			return "", err
		}
		err = hsh.SumHash(role.ObjectMeta.Name, role.ObjectMeta.Namespace, role.Rules, grantMarkedFor(&role, opts.Namespace, opts.DefinitionName))
		if err != nil {
			return "", fmt.Errorf("error hashing role: %v", err)
		}
		log.Debug("Role successfully fetched", "gvr", opts.GVR.String(), "name", role.Name, "namespace", role.Namespace, "digest", hsh.GetHash())

		rolebinding := rbacv1.RoleBinding{}
		err = objects.CreateK8sObject(&rolebinding, opts.GVR, getCDCrbacNN(types.NamespacedName{Namespace: credNS, Name: namespacedName.Name}), filepath.Join(opts.RBACFolderPath, "secret-rolebinding.yaml"), bindingValues(sa.Name, sa.Namespace)...)
		if err != nil {
			log.Error(err, "creating rolebinding")
			return "", err
		}

		err = kubecli.Get(ctx, opts.DynClient, roleBindingGVR, &rolebinding)
		if apierrors.IsNotFound(err) {
			log.Debug("RoleBinding not found", "gvr", opts.GVR.String(), "name", rolebinding.Name, "namespace", rolebinding.Namespace)
			rolebinding = rbacv1.RoleBinding{}
		} else if err != nil {
			log.Error(err, "fetching rolebinding")
			return "", err
		}
		err = hsh.SumHash(rolebinding.ObjectMeta.Name, rolebinding.ObjectMeta.Namespace, rolebinding.Subjects, rolebinding.RoleRef)
		if err != nil {
			return "", fmt.Errorf("error hashing rolebinding: %v", err)
		}
		log.Debug("RoleBinding successfully fetched", "gvr", opts.GVR.String(), "name", rolebinding.Name, "namespace", rolebinding.Namespace, "digest", hsh.GetHash())
	}

	err = lookupRBACResources(ctx, opts.DynClient, clusterrole, clusterrolebinding, role, rolebinding, sa, ownSA, &hsh)
	if err != nil {
		return "", err
	}

	// Same position in the digest as Deploy's installLeaseRBAC.
	leaseRole, leaseBinding, err := renderLeaseRBAC(opts.GVR, getCDCrbacNN(namespacedName), opts.RBACFolderPath, sa.Name, sa.Namespace)
	if err != nil {
		return "", err
	}
	if err = lookupLeaseRBAC(ctx, opts.DynClient, leaseRole, leaseBinding, &hsh); err != nil {
		return "", err
	}

	// Contribute the authn mapping to the digest (deterministically) so it matches Deploy. The
	// rendered fields come from opts.AuthnSupport, the same served-CRD read Deploy uses (#405).
	if err = hashAuthnServiceAccountMapping(opts, sa.Name, &hsh); err != nil {
		return "", fmt.Errorf("error hashing authn ServiceAccount mapping: %v", err)
	}

	// Live apiRef RBAC contribution — read the ClusterRole + binding and hash, mirroring the
	// rendered-side applyRestActionRBAC so a deleted/edited grant surfaces as drift. No snowplow
	// call here; only Deploy queries /rbac.
	if err = lookupRestActionRBAC(ctx, opts.KubeClient, opts, &hsh); err != nil {
		return "", fmt.Errorf("error hashing apiRef RBAC: %v", err)
	}

	jsonSchemaConfigmap := corev1.ConfigMap{}
	err = objects.CreateK8sObject(&jsonSchemaConfigmap, opts.GVR, schemaConfigMapNN(opts.Namespace, namespacedName), opts.JsonSchemaTemplatePath,
		schemaConfigMapValues(string(opts.JsonSchemaBytes))...)
	if err != nil {
		return "", fmt.Errorf("error creating ConfigMap for JSON schema: %w", err)
	}
	err = kubecli.Get(ctx, hubOr(opts.HubDynClient, opts.DynClient), configMapGVR, &jsonSchemaConfigmap)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Debug("JSON Schema ConfigMap not found", "gvr", opts.GVR.String(), "name", jsonSchemaConfigmap.Name, "namespace", jsonSchemaConfigmap.Namespace)
			jsonSchemaConfigmap = corev1.ConfigMap{}
		} else {
			log.Error(err, "fetching ConfigMap for JSON schema")
			return "", fmt.Errorf("error fetching ConfigMap for JSON schema: %w", err)
		}
	}
	err = hsh.SumHash(jsonSchemaConfigmap.ObjectMeta.Name, jsonSchemaConfigmap.ObjectMeta.Namespace)
	if err != nil {
		return "", fmt.Errorf("error hashing JSON schema configmap: %v", err)
	}
	log.Debug("JSON Schema ConfigMap successfully fetched", "gvr", opts.GVR.String(), "name", jsonSchemaConfigmap.Name, "namespace", jsonSchemaConfigmap.Namespace, "digest", hsh.GetHash())

	cm := corev1.ConfigMap{}
	err = objects.CreateK8sObject(&cm, opts.GVR, getCDCConfigmapNN(namespacedName), opts.ConfigmapTemplatePath,
		envConfigMapValues(sa.Name, sa.Namespace, opts)...)
	if err != nil {
		return "", err
	}
	err = kubecli.Get(ctx, opts.DynClient, configMapGVR, &cm)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Debug("Configmap not found", "gvr", opts.GVR.String(), "name", cm.Name, "namespace", cm.Namespace)
			cm = corev1.ConfigMap{}
		} else {
			log.Error(err, "fetching configmap")
			return "", fmt.Errorf("error fetching configmap: %w", err)
		}
	}
	err = hsh.SumHash(cm.ObjectMeta.Name, cm.ObjectMeta.Namespace, cm.Data)
	if err != nil {
		return "", fmt.Errorf("error hashing configmap: %v", err)
	}
	log.Debug("Configmap successfully fetched", "gvr", opts.GVR.String(), "name", cm.Name, "namespace", cm.Namespace, "digest", hsh.GetHash())

	// A pool member has no Deployment or Service of its own; Deploy stops at the same point (§5c).
	if opts.poolMember() {
		return hsh.GetHash(), nil
	}
	dep := appsv1.Deployment{}
	err = objects.CreateK8sObject(
		&dep,
		opts.GVR,
		getCDCDeploymentNN(namespacedName),
		opts.DeploymentTemplatePath,
		deploymentIdentityValues(sa.Name, opts.ApiRefName)...)
	if err != nil {
		return "", err
	}

	err = kubecli.Get(ctx, opts.DynClient, deploymentGVR, &dep)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Debug("Deployment not found", "gvr", opts.GVR.String(), "name", dep.Name, "namespace", dep.Namespace)
			dep = appsv1.Deployment{}
		} else {
			log.Error(err, "fetching deployment")
			return "", fmt.Errorf("error fetching deployment: %w", err)
		}
	}

	deployment.CleanFromRestartAnnotation(&dep)

	err = hsh.SumHash(dep.ObjectMeta.Name, dep.ObjectMeta.Namespace, dep.Spec)
	if err != nil {
		return "", fmt.Errorf("error hashing deployment spec: %v", err)
	}
	log.Debug("Deployment successfully fetched", "gvr", opts.GVR.String(), "name", dep.Name, "namespace", dep.Namespace, "digest", hsh.GetHash())

	service, err := serviceTemplateMounted(opts.ServiceTemplatePath)
	if err != nil {
		return "", err
	}
	if service {
		svc := corev1.Service{}
		err = objects.CreateK8sObject(&svc, opts.GVR, getCDCDeploymentNN(namespacedName), opts.ServiceTemplatePath)
		if err != nil {
			log.Error(err, "creating service")
			return "", err
		}
		err = kubecli.Get(ctx, opts.DynClient, serviceGVR, &svc)
		if err != nil {
			if apierrors.IsNotFound(err) {
				log.Debug("Service not found", "gvr", opts.GVR.String(), "name", svc.Name, "namespace", svc.Namespace)
				svc = corev1.Service{}
			} else {
				log.Error(err, "fetching service")
				return "", fmt.Errorf("error fetching service: %w", err)
			}
		}
		err = hsh.SumHash(svc.ObjectMeta.Name, svc.ObjectMeta.Namespace, svc.Spec)
		if err != nil {
			return "", fmt.Errorf("error hashing service: %v", err)
		}
		log.Debug("Service successfully fetched", "gvr", opts.GVR.String(), "name", svc.Name, "namespace", svc.Namespace, "digest", hsh.GetHash())
	}

	return hsh.GetHash(), nil
}

func getCDCConfigmapNN(nn types.NamespacedName) types.NamespacedName {
	return types.NamespacedName{
		Namespace: nn.Namespace,
		Name:      nn.Name + configmapResourceSuffix,
	}
}

func getCDCDeploymentNN(nn types.NamespacedName) types.NamespacedName {
	return types.NamespacedName{
		Namespace: nn.Namespace,
		Name:      nn.Name + controllerResourceSuffix,
	}
}
func getCDCrbacNN(nn types.NamespacedName) types.NamespacedName {
	return types.NamespacedName{
		Namespace: nn.Namespace,
		Name:      nn.Name + controllerResourceSuffix,
	}
}
func getJsonSchemaConfigmapNN(nn types.NamespacedName) types.NamespacedName {
	return types.NamespacedName{
		Namespace: nn.Namespace,
		Name:      nn.Name + "-jsonschema" + configmapResourceSuffix,
	}
}

func getServiceNN(nn types.NamespacedName) types.NamespacedName {
	return types.NamespacedName{
		Namespace: nn.Namespace,
		Name:      nn.Name + "-service",
	}
}

// ControllerDeploymentKey is the namespace/name of the composition-dynamic-controller Deployment
// Deploy creates for gvr in namespace.
func ControllerDeploymentKey(namespace string, gvr schema.GroupVersionResource) types.NamespacedName {
	return getCDCDeploymentNN(types.NamespacedName{
		Namespace: namespace,
		Name:      resourceNamer(gvr.Resource, gvr.Version),
	})
}

// ControllerServiceAccount is the ServiceAccount Deploy renders for gvr's dedicated controller in
// namespace, from the templates in rbacFolderPath, by the same call Deploy makes. Its name is
// <resource>-<version> with NO -controller suffix (the Deployment's name has one; the ServiceAccount's
// does not), and the Deployment runs as it. The cdc-RBAC admission policies (#812) match that username,
// so their tests take it from here rather than spelling it (#875).
func ControllerServiceAccount(namespace string, gvr schema.GroupVersionResource, rbacFolderPath string) (corev1.ServiceAccount, error) {
	nn, err := controllerObjectName(namespace, gvr)
	if err != nil {
		return corev1.ServiceAccount{}, err
	}
	sa, _, _, _, _, err := createRBACResources(gvr, getCDCrbacNN(nn), getCDCrbacNN(types.NamespacedName{Namespace: namespace, Name: nn.Name}), rbacFolderPath)
	return sa, err
}

// ErrDrainUnobservable reports that the retiring controller's pods could not be LISTED at all,
// as distinct from being listed and still present. #270: the two demand opposite responses.
//
// Not-drained-yet is transient and waiting is correct. Cannot-observe, when the cause is a missing
// RBAC rule, NEVER resolves by waiting — and #263 shipped in 2.13.45 with exactly that gap, so
// every CompositionDefinition version bump failed its reconcile, retried, and failed again. A
// permanent migration outage is strictly worse than the occasional lost status write #263 set out
// to prevent, which is the trade the original fail-closed branch got wrong.
//
// The response to this error is to SKIP the identity deletion and let the reconcile converge:
// nothing is revoked, so no in-flight write can be lost, and a leftover ServiceAccount costs
// nothing and is reclaimed by a later reconcile once the permission exists. Fail-safe in both
// directions rather than choosing which way to be unsafe.
var ErrDrainUnobservable = errors.New("retiring controller's pods cannot be observed")

// drainPollInterval is how often waitForControllerDrained re-lists the retiring controller's pods.
// A migration is rare and operator-initiated, so a tight poll costs nothing and shortens the
// common case — a controller with nothing in flight exits in well under a second.
const drainPollInterval = 500 * time.Millisecond

// drainTimeoutMargin is added to the pod's own terminationGracePeriodSeconds to bound the wait.
// The kubelet SIGKILLs at the grace period, so a pod cannot outlive it; the margin only covers
// the kubelet noticing, the container exiting and the API reflecting the deletion.
const drainTimeoutMargin = 15 * time.Second

// defaultDrainGracePeriod is the wait bound when the rendered Deployment carries no explicit
// terminationGracePeriodSeconds, matching Kubernetes' own default for a pod that omits it.
const defaultDrainGracePeriod = 30 * time.Second

// waitForControllerDrained blocks until no pod of the just-deleted controller Deployment remains,
// so its ServiceAccount and RBAC can be deleted without cutting the identity out from under a
// reconcile that is still running (#263).
//
// It waits on POD ABSENCE rather than on the Deployment's own disappearance. The Deployment object
// is typically gone within milliseconds while its pod is still draining, so waiting for the
// Deployment would return immediately and prove nothing — the question is whether the PROCESS has
// exited, and only the pod answers that.
//
// Not implemented as a sleep. A sleep long enough to be safe (the full grace period) would be paid
// by every retirement including the overwhelming majority with nothing in flight, and a sleep short
// enough to tolerate would still race.
func waitForControllerDrained(ctx context.Context, kube client.Client, dep *appsv1.Deployment, timeout time.Duration) error {
	if kube == nil {
		return fmt.Errorf("no kube client to confirm the retiring controller has drained")
	}

	// The selector is the only thing that identifies the pods, so an empty one must FAIL rather
	// than match everything. client.MatchingLabels{} selects every pod in the namespace, which
	// would make the wait pass as soon as the namespace happened to be empty of pods and block
	// forever otherwise — in both directions an answer about the wrong question.
	if dep.Spec.Selector == nil || len(dep.Spec.Selector.MatchLabels) == 0 {
		return fmt.Errorf("rendered controller Deployment %s/%s has no label selector, so its pods "+
			"cannot be identified", dep.Namespace, dep.Name)
	}

	if timeout <= 0 {
		timeout = defaultDrainGracePeriod
		if g := dep.Spec.Template.Spec.TerminationGracePeriodSeconds; g != nil && *g > 0 {
			timeout = time.Duration(*g) * time.Second
		}
		timeout += drainTimeoutMargin
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		var pods corev1.PodList
		if err := kube.List(ctx, &pods,
			client.InNamespace(dep.Namespace),
			client.MatchingLabels(dep.Spec.Selector.MatchLabels),
		); err != nil {
			// A failed LIST is still not evidence of absence -- returning nil here would be the
			// list-failure-as-zero mistake, revoking the identity because we could not see the pod,
			// which is precisely when we must not.
			//
			// But FORBIDDEN is not a failed observation, it is an absent capability: no amount of
			// retrying produces the permission, so treating it like a transient error wedges every
			// migration forever (#270). It gets its own error so the caller can decline to revoke
			// WITHOUT declining to converge.
			if apierrors.IsForbidden(err) {
				return fmt.Errorf("%w: %s/%s: %w", ErrDrainUnobservable, dep.Namespace, dep.Name, err)
			}
			return fmt.Errorf("listing pods of retiring controller %s/%s: %w", dep.Namespace, dep.Name, err)
		}
		if len(pods.Items) == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			names := make([]string, 0, len(pods.Items))
			for i := range pods.Items {
				names = append(names, pods.Items[i].Name)
			}
			return fmt.Errorf("controller %s/%s still has %d pod(s) after %s: %s",
				dep.Namespace, dep.Name, len(pods.Items), timeout, strings.Join(names, ", "))
		case <-time.After(drainPollInterval):
		}
	}
}

// errNoControllerNamespace is returned when a caller leaves ControllerNamespace empty. #313 made
// where the controller lives a separate, required input; defaulting it to Namespace would let a
// forgotten call site keep the old placement silently.
var errNoControllerNamespace = errors.New("deploy: ControllerNamespace is required (where the controller itself lives, #313)")

// controllerObjectName is the name every one of this version's controller objects is derived from.
func controllerObjectName(controllerNamespace string, gvr schema.GroupVersionResource) (types.NamespacedName, error) {
	if controllerNamespace == "" {
		return types.NamespacedName{}, errNoControllerNamespace
	}
	return types.NamespacedName{Namespace: controllerNamespace, Name: resourceNamer(gvr.Resource, gvr.Version)}, nil
}

// keepShared reports whether Undeploy must leave the objects shared with another placement or
// definition. Relocating implies it: a moving controller keeps every shared object.
func (o UndeployOptions) keepShared() bool { return o.KeepShared || o.Relocating }

// hubDyn is the management cluster's dynamic client: HubDynClient, or DynClient when the definition
// is local (the two are then the same cluster).
func (o DeployOptions) hubDyn() dynamic.Interface {
	if o.HubDynClient != nil {
		return o.HubDynClient
	}
	return o.DynClient
}
