package v1alpha1

import (
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:object:root=true
type CompositionDefinitionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []CompositionDefinition `json:"items"`
}

// GetItems of this CompositionDefinitionList.
func (l *CompositionDefinitionList) GetItems() []resource.Managed {
	items := make([]resource.Managed, len(l.Items))
	for i := range l.Items {
		items[i] = &l.Items[i]
	}
	return items
}

// PullSecretReference names a kubernetes.io/dockerconfigjson Secret (the cluster's image pull secret).
type PullSecretReference struct {
	// Name of the Secret. Required.
	// ---
	// Name of the Secret.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Namespace of the Secret. Required. A Secret in another namespace than this definition's can only be used if its annotation core.krateo.io/chart-credential-allowed-namespaces lists this definition's namespace.
	// ---
	// Namespace of the Secret. A Secret in the CompositionDefinition's own namespace is usable as is;
	// a Secret in another namespace is usable only when it carries the annotation
	// core.krateo.io/chart-credential-allowed-namespaces listing the CompositionDefinition's namespace.
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
}

// Credentials is the chart registry credential: EITHER username + passwordRef OR pullSecretRef.
//
// +kubebuilder:validation:XValidation:rule="!has(self.pullSecretRef) || (!has(self.username) && !has(self.passwordRef))",message="credentials.pullSecretRef is mutually exclusive with username and passwordRef: set one form"
// +kubebuilder:validation:XValidation:rule="has(self.pullSecretRef) || (has(self.username) && has(self.passwordRef))",message="credentials needs either pullSecretRef, or both username and passwordRef"
type Credentials struct {
	// User name for the private chart source. Set it together with passwordRef; not with pullSecretRef.
	// ---
	// Username: username for private repo (with passwordRef; not with pullSecretRef)
	// +optional
	Username string `json:"username,omitempty"`
	// Reads the registry login from a kubernetes.io/dockerconfigjson Secret, such as the cluster's image pull secret. Its auths entry must name exactly the registry host of url (ghcr.io, not ghcr.io/org; no wildcards). Only for oci:// and https:// urls, never with insecureSkipVerifyTLS. Set it instead of username and passwordRef.
	// ---
	// PullSecretRef: the chart credential is read from a kubernetes.io/dockerconfigjson Secret, so a
	// chart and the images it deploys can share the cluster's one pull secret. Mutually exclusive with
	// username and passwordRef (refused at admission when mixed within one definition; different
	// definitions may use different forms).
	//
	// MATCHING IS BY HOST ONLY. The registry host of spec.chart.url (oci://HOST/... or https://HOST/...)
	// must EXACTLY equal an `auths` key, after the key's scheme and trailing slash are dropped
	// (`https://ghcr.io/` and `ghcr.io` both mean `ghcr.io`). There is no wildcard, suffix match,
	// default entry or docker.io alias. A key that carries a PATH (`ghcr.io/some-org`) does not match:
	// its credential was scoped to a path and is never widened to the whole host. To separate
	// repositories on ONE host, use username + passwordRef.
	//
	// Only oci:// and https:// charts are served, and spec.chart.insecureSkipVerifyTLS must be false:
	// the credential is never sent over plain HTTP or to an unverified endpoint. The credential is
	// not forwarded across a redirect to another host.
	//
	// The Secret must be type kubernetes.io/dockerconfigjson. It is read in its own namespace; a
	// namespace other than the CompositionDefinition's own works only if the Secret carries
	// core.krateo.io/chart-credential-allowed-namespaces: "<ns>[,<ns>...]" naming the definition's
	// namespace (no wildcard). For a remote definition (spec.deploy.targetRef) the Secret is copied
	// to the target, holding only the auths entry that serves the chart's registry; revoking the opt-in
	// annotation removes that copy.
	// +optional
	PullSecretRef *PullSecretReference `json:"pullSecretRef,omitempty"`
	// The Secret key that holds the password for username. The Secret may be in any namespace and core-provider reads it with its own permissions, without checking that you may read it; the password is sent to whatever url says. So the right to create or edit definitions is as powerful as the right to read Secrets in the whole cluster: grant it accordingly.
	// ---
	// PasswordRef: reference to secret containing password for private repo.
	//
	// PRIVILEGE BOUNDARY, stated here because this is where someone writing a
	// CompositionDefinition will read it. The namespace is caller-supplied and is NOT confined to
	// the CompositionDefinition's own namespace: the referenced Secret is read with
	// core-provider's ServiceAccount, which can read Secrets cluster-wide, and nothing checks that
	// the author of this object was entitled to that Secret.
	//
	// So the credential named here travels to whatever `spec.chart.url` says. Granting create or
	// update on compositiondefinitions is therefore equivalent to granting cluster-wide Secret
	// READ, and should be treated as a privileged grant when writing RBAC — scope it the way you
	// would scope secrets access, not the way you would scope an application CR.
	//
	// THIS IS INTENDED AND WAS RULED ON, not an oversight (core-provider#306; Diego,
	// 2026-11-04). Cross-namespace references are a supported capability — deploy.go detects the
	// cross-namespace case and provisions a Role in the Secret's namespace so the fetch works, and
	// the equivalent surface in snowplow measured 23 of 26 references as cross-namespace. The
	// alternative considered was an RBAC check for a `use` verb against the requesting user, as
	// snowplow#1168 rules for its own endpoint Secrets. core-provider has no requesting user on a
	// reconcile: there is no SubjectAccessReview, UserInfo, impersonation or admission webhook
	// anywhere in this repo, so a reconcile sees this object and nothing about who wrote it. A
	// ServiceAccount substituted for the absent user would be a confused deputy with an
	// authorization check bolted on, which reads as authorised while being nothing of the kind.
	// The control therefore lives on who may write a CompositionDefinition at all.
	//
	// What is NOT in scope of that decision, and is fixed separately: the DESTINATION. A
	// credentialed fetch refuses link-local (including the cloud metadata service at
	// 169.254.169.254), unspecified and multicast addresses, checked at dial time on the resolved
	// address (plumbing dialguard, snowplow#1131).
	// +optional
	PasswordRef *rtv1.SecretKeySelector `json:"passwordRef,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(oldSelf.version) || has(self.version)", message="Version is required once set"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.repo) || has(self.repo)", message="Repo is required once set"
// +kubebuilder:validation:XValidation:rule="!has(self.digest) || self.url.startsWith('oci://')", message="spec.chart.digest is valid only with an oci:// url: a digest names an OCI manifest"
type ChartInfo struct {
	// Where to fetch the chart from: an OCI reference (oci://host/path/chart), the address of a Helm repository (https://host/charts, with the chart's name in repo), or the address of a chart archive ending in .tgz or .tar.gz. Required.
	// ---
	// Url: oci or tgz full url
	Url string `json:"url"`
	// The chart version to use, such as 1.2.3. Empty means the newest stable version (the highest version tag for an OCI chart, the highest version in the index for a Helm repository; versions with a suffix such as -rc1 are skipped), so the definition follows new releases by itself. For a Helm repository it may also be a range such as 1.x. Ignored for archives. Once set it cannot be removed.
	// ---
	// Version: desired chart version, needed for oci charts and for helm repo urls
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=64
	Version string `json:"version,omitempty"`
	// The chart's name inside a Helm repository. Required when url is a Helm repository address. For an OCI chart it is added to the end of the url path, so give either the full path in url and leave this empty, or the registry path in url and the chart name here. Ignored for archives.
	// ---
	// Repo: Helm repo name
	// Should be set only for helm repo urls
	// If specified with OCI registries, it will be used as the repository name, instead the URL should contain the full path to the chart.
	// This is ignored for tgz archives
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=256
	Repo string `json:"repo,omitempty"`

	// Pins the chart to one exact build: the sha256 digest of its OCI manifest, written sha256: followed by 64 hex characters. The chart is then fetched by digest only and refused if the registry returns anything else, so a moved tag cannot change what is installed. Only for oci:// urls. If version is also set, it must equal the version declared in the chart.
	// ---
	// Digest pins the chart to one build: the sha256 digest of its OCI manifest. With it set, every
	// fetch of this chart is by digest, never by tag, and the received manifest must hash to it,
	// so a tag moved in the registry cannot change what is installed. Valid only with an oci:// url.
	// spec.chart.version stays the chart's declared version and must equal the Chart.yaml version of
	// the chart the digest names. Optional and mutable: adding, changing or removing it is allowed
	// (whether a definition must carry one is the approval policy's decision, not the CRD's).
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	Digest string `json:"digest,omitempty"`

	// Skips checking the TLS certificate of the chart source. Default false. Use it only for a test registry with a self-signed certificate. It cannot be combined with credentials.pullSecretRef, because a pull secret is never sent to an unverified endpoint.
	// ---
	// InsecureSkipVerifyTLS: skip tls verification
	// +optional
	InsecureSkipVerifyTLS bool `json:"insecureSkipVerifyTLS,omitempty"`

	// Login for a private chart source. Set either username with passwordRef, or pullSecretRef, not both. Leave out for a public chart.
	// ---
	// Credentials: credentials for private repos
	// +optional
	Credentials *Credentials `json:"credentials,omitempty"`
}

type ChartInfoProps struct {
	// Where to fetch the chart from: an OCI reference (oci://host/path/chart), the address of a Helm repository (https://host/charts, with the chart's name in repo), or the address of a chart archive ending in .tgz or .tar.gz. Required.
	// ---
	// Url: oci or tgz full url
	Url string `json:"url"`
	// The chart version to use, such as 1.2.3. Empty means the newest stable version (the highest version tag for an OCI chart, the highest version in the index for a Helm repository; versions with a suffix such as -rc1 are skipped), so the definition follows new releases by itself. For a Helm repository it may also be a range such as 1.x. Ignored for archives. Once set it cannot be removed.
	// ---
	// Version: desired chart version, needed for oci charts and for helm repo urls
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=64
	Version string `json:"version,omitempty"`
	// The chart's name inside a Helm repository. Required when url is a Helm repository address. For an OCI chart it is added to the end of the url path, so give either the full path in url and leave this empty, or the registry path in url and the chart name here. Ignored for archives.
	// ---
	// Repo: helm repo name (for helm repo urls only)
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=256
	Repo string `json:"repo,omitempty"`

	// Pins the chart to one exact build: the sha256 digest of its OCI manifest, written sha256: followed by 64 hex characters. The chart is then fetched by digest only and refused if the registry returns anything else, so a moved tag cannot change what is installed. Only for oci:// urls. If version is also set, it must equal the version declared in the chart.
	// ---
	// Digest pins the chart to one build: the sha256 digest of its OCI manifest. With it set, every
	// fetch of this chart is by digest, never by tag, and the received manifest must hash to it,
	// so a tag moved in the registry cannot change what is installed. Valid only with an oci:// url.
	// spec.chart.version stays the chart's declared version and must equal the Chart.yaml version of
	// the chart the digest names. Optional and mutable: adding, changing or removing it is allowed
	// (whether a definition must carry one is the approval policy's decision, not the CRD's).
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	Digest string `json:"digest,omitempty"`

	// Skips checking the TLS certificate of the chart source. Default false. Use it only for a test registry with a self-signed certificate. It cannot be combined with credentials.pullSecretRef, because a pull secret is never sent to an unverified endpoint.
	// ---
	// InsecureSkipVerifyTLS: skip tls verification
	// +optional
	InsecureSkipVerifyTLS bool `json:"insecureSkipVerifyTLS,omitempty"`

	// Login for a private chart source. Set either username with passwordRef, or pullSecretRef, not both. Leave out for a public chart.
	// ---
	// Credentials: credentials for private repos
	// +optional
	Credentials *Credentials `json:"credentials,omitempty"`
}

// DeploymentMode is the (status-only) classification of where the
// composition-dynamic-controller is deployed.
type DeploymentMode string

const (
	// DeploymentModeLocal: deployed into the management cluster (the default when no
	// target is referenced).
	DeploymentModeLocal DeploymentMode = "Local"
	// DeploymentModeRemote: deployed into a remote target cluster.
	DeploymentModeRemote DeploymentMode = "Remote"
)

// TargetReference references a namespaced KubernetesTarget by name. The target is always
// resolved in the referencing CompositionDefinition's OWN namespace, so no namespace field
// is carried here.
type TargetReference struct {
	// Name of the KubernetesTarget, in the same namespace as this definition. Required.
	// ---
	// Name of the KubernetesTarget, resolved in the referencing object's own namespace.
	Name string `json:"name"`
}

// DeploymentTarget selects where the composition-dynamic-controller, the generated CRD
// and its RBAC are deployed. With no targetRef, deployment is local (the management
// cluster).
type DeploymentTarget struct {
	// The KubernetesTarget that describes the remote cluster to deploy to, in the same namespace as this definition. Leave out to deploy in this cluster.
	// ---
	// TargetRef references a KubernetesTarget (resolved in this object's own namespace)
	// describing the remote cluster to deploy to. When omitted, deployment is local.
	// +optional
	TargetRef *TargetReference `json:"targetRef,omitempty"`
}

// Scale-to-zero is local-only in this release (#393, Diego 2026-11-11): a remote definition's controller
// and its instances live on the spoke, which needs spoke watches and spoke RBAC (core-provider#442).
// Rejected at admission so nobody believes the opt-in is active when it is not. (No quote characters in
// the rule: gofmt's doc-comment formatter rewrites two single quotes into a typographic quote.)
// +kubebuilder:validation:XValidation:rule="!(has(self.controller) && has(self.controller.scaleToZero) && self.controller.scaleToZero) || !(has(self.deploy) && has(self.deploy.targetRef) && size(self.deploy.targetRef.name) > 0)",message="spec.controller.scaleToZero is supported for local definitions only; for a remote spec.deploy.targetRef see core-provider#442"
// A pool is local-only and excludes scale-to-zero (docs/design/cdc-pooling.md §5c, Diego 2026-11-16).
// A remote definition's controller runs on its spoke, where a pool in the management namespace would
// span clusters; and a pool's process is shared, so one member scaling to zero would stop the others.
// +kubebuilder:validation:XValidation:rule="!(has(self.controller) && has(self.controller.pool)) || !(has(self.deploy) && has(self.deploy.targetRef) && size(self.deploy.targetRef.name) > 0)",message="spec.controller.pool is supported for local definitions only (docs/design/cdc-pooling.md §5c)"
// +kubebuilder:validation:XValidation:rule="!(has(self.controller) && has(self.controller.pool) && has(self.controller.scaleToZero) && self.controller.scaleToZero)",message="spec.controller.pool and spec.controller.scaleToZero are mutually exclusive: a pool's process is shared by every member"
type CompositionDefinitionSpec struct {
	// The Helm chart to publish and where to fetch it from. Not marked required in the schema, but a definition without a chart cannot be read and reports an error.
	// ---
	// rtv1.ManagedSpec `json:",inline"`
	Chart *ChartInfo `json:"chart,omitempty"`

	// Where the blueprint is installed: in this cluster (the default) or in a remote cluster named by targetRef. It decides where the controller, the generated API and its permissions are deployed.
	// ---
	// Deploy: selects whether the composition-dynamic-controller (and the generated
	// CRD and RBAC) are deployed locally in the management cluster (the default) or to
	// a remote target cluster referenced by a KubernetesTarget. When omitted, deployment
	// is local.
	// +optional
	Deploy *DeploymentTarget `json:"deploy,omitempty"`

	// A RESTAction that is resolved on every reconcile. Its results are available to statusDataTemplate expressions under .api, keyed by call name. Leave out if the status needs no data from other APIs.
	// ---
	// ApiRef references a RESTAction whose calls are resolved (via snowplow, under an
	// authn-issued scoped service identity) each reconcile; results are keyed by call name
	// under ".api" in the projection root. Shape copied from snowplow's spec.apiRef
	// (name/namespace + inline extras).
	// +optional
	ApiRef *ApiReference `json:"apiRef,omitempty"`

	// Extra fields to add to the status of every composition. Each entry evaluates an expression and writes the result at forPath under status, refreshed on every reconcile. The forPath values must be unique.
	// ---
	// StatusDataTemplate declares extra fields projected onto the generated Composition
	// CRD's status and populated by the controller each reconcile (snowplow
	// widgetDataTemplate shape). Each entry's ${ jq } Expression is evaluated over the
	// combined source root (built-in self/spec/status, helm, and api) and written under
	// .status at ForPath.
	// +optional
	// +listType=map
	// +listMapKey=forPath
	StatusDataTemplate []StatusFieldMapping `json:"statusDataTemplate,omitempty"`

	// What happens to existing compositions when this definition moves to a new chart version. Automatic (default) moves all of them to it. Manual keeps them on their version until you set the annotation krateo.io/upgrade-to-version on this CompositionDefinition to the new version, written like v2-0-0; that moves all of them. Paused does not move them.
	// ---
	// UpgradePolicy governs whether existing composition instances are migrated onto a newly
	// served chart version:
	//   - Automatic (default): eagerly self-heal every owned instance onto the current version
	//     (retire the old version's controller once nothing references it). Backward-compatible
	//     with the pre-policy behavior.
	//   - Manual: keep existing instances on their current version (the new version is still served,
	//     so coexistence holds); migrate only when the krateo.io/upgrade-to-version annotation names
	//     the current served version.
	//   - Paused: never migrate; freeze existing instances on their version.
	// Under Manual/Paused the old version's controller is kept so coexisting instances are not
	// orphaned; served-version pruning still keeps any version an instance's label references.
	// +optional
	// +kubebuilder:validation:Enum=Automatic;Manual;Paused
	// +kubebuilder:default=Automatic
	UpgradePolicy UpgradePolicy `json:"upgradePolicy,omitempty"`

	// Tunes the controller that runs the compositions of this blueprint. Every field is optional; what you leave out takes the installation's default, so most definitions set nothing here.
	// ---
	// Controller tunes the composition-dynamic-controller (CDC) Deployment for THIS definition's
	// Kind. It is the per-Kind escape hatch from the otherwise-uniform, cluster-wide CDC template:
	// a Kind with many instances can raise reconcile concurrency and lengthen its resync without
	// touching — or restarting — any other controller. Omitted fields fall back to the chart-global
	// defaults, so existing definitions render byte-identically.
	// +optional
	Controller *ControllerConfig `json:"controller,omitempty"`
}

// ControllerConfig carries per-CompositionDefinition tuning for the composition-dynamic-controller.
// Every field is optional and, when unset, inherits the chart-global default baked into the CDC
// Deployment template. Note: replicas is deliberately NOT exposed here — running more than one CDC
// replica for a Kind is unsafe until sharding or leader election exists (two replicas both reconcile
// every instance and double-drive the same Helm release). Use Workers for in-process concurrency.
type ControllerConfig struct {
	// How many compositions the controller reconciles at the same time, from 1 to 512. Raise it for a blueprint with many compositions. Default: the installation's value (10 in the chart as shipped). In a pool it is this member's share of the pool's workers.
	// ---
	// Workers is the number of concurrent reconcile workers inside the CDC process (the CDC's
	// -workers flag; one shared work queue feeds them). It is the primary lever for reconcile
	// throughput on a Kind with many instances. Defaults to the chart-global value (1) when unset.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=512
	Workers *int32 `json:"workers,omitempty"`

	// How often the controller re-checks every composition to correct drift, as a duration such as 30m or 1h; it must be positive. A short interval on a blueprint with many compositions keeps the controller busy all the time. Default: the installation's value (60s in the chart as shipped).
	// ---
	// ResyncInterval is how often the CDC re-lists and re-observes every instance of the Kind to
	// correct drift (the CDC's -resync-interval flag). On a Kind with many instances a short resync
	// makes the controller re-enqueue the whole population continuously; lengthening it lets steady
	// state ride watch events instead of full sweeps. Defaults to the chart-global value (3m) when
	// unset. A Go duration string (e.g. "30m", "1h"); it is passed verbatim to the CDC's
	// -resync-interval flag. Typed as string (not metav1.Duration) deliberately: core-provider runs
	// no admission webhook, so the CRD schema is the only gate, and a plain string always decodes —
	// a bad value can never fail the typed informer's atomic list-decode and stall every
	// CompositionDefinition. The Pattern + CEL rules then reject unit-less/garbage values and
	// non-positive durations ("0s"/negative would crash the CDC's ticker) at admission.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="resyncInterval must be a positive Go duration such as 30m or 1h"
	ResyncInterval *string `json:"resyncInterval,omitempty"`

	// Runs this blueprint's controller in a shared pool instead of in a Deployment of its own, to save resources. Pool members share one process and the union of their permissions. Local definitions only; not with scaleToZero; ignored while chart.digest is set. Up to 54 characters: lower-case letters, digits and -.
	// ---
	// Pool names a shared controller pool this Kind's controller runs in (docs/design/cdc-pooling.md §5c).
	// Absent, the definition has its own dedicated controller, exactly as before. Set, its controller is
	// a member of the pool cdc-pool-<pool> in the management namespace, which holds the union of its
	// members' permissions; names let Kinds with similar permissions share one. Local definitions only,
	// and not with scaleToZero. At most 54 characters, so the pool's object names (cdc-pool-<pool>) stay
	// valid DNS-1123 labels.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=54
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Pool *string `json:"pool,omitempty"`

	// Stops this blueprint's controller while no composition of it exists and starts it again when the first one appears. Default false. Local definitions only. It costs one lightweight watch on the compositions. A controller shared by several definitions stops only when all of them set this.
	// ---
	// ScaleToZero runs this Kind's controller at zero replicas while no instance of it exists, and
	// wakes it when the first one appears (#393). Off when unset: the controller runs at the chart's
	// replica count, as before. Opting in costs one metadata watch on this Kind's instances, which is
	// what wakes it, so it is per definition rather than global. While idle the definition reports
	// Ready=True and ControllerActive=False, both with reason ScaledToZero (plumbing conditions, the
	// strings shared with oasgen-provider).
	// +optional
	ScaleToZero *bool `json:"scaleToZero,omitempty"`

	// How long the blueprint must have no compositions before its controller is stopped, so that deleting and re-creating one does not bounce it. Default 10m. A duration such as 30m or 1h; it must be positive.
	// ---
	// ScaleToZeroHoldDown is how long the Kind must have no instances before its controller is scaled
	// to zero, so a delete followed by a re-create does not bounce it. Defaults to 10m. A Go duration
	// string, typed as a string for the same reason as ResyncInterval.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="scaleToZeroHoldDown must be a positive Go duration"
	ScaleToZeroHoldDown *string `json:"scaleToZeroHoldDown,omitempty"`

	// CPU and memory requests and limits of the controller's container. Default: the installation's value (in the chart as shipped: requests of 50m CPU and 128Mi memory, a memory limit of 512Mi). Raise the requests for a blueprint with many compositions.
	// ---
	// Resources sets the CDC container's compute resource requests/limits for this Kind. The shared
	// template ships resources:{} (no requests), which is bad practice and makes the CDC
	// unschedulable-aware and impossible to autoscale; set requests here for a Kind whose CDC needs
	// a memory/CPU floor (e.g. one caching many instances). When unset, the chart-global default
	// (cdc.resources) applies, so existing definitions render byte-identically.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// Name of a ControllerProfile whose settings (helm timeout and history, memory limit, resync interval) this blueprint's controller takes. A value set on this definition beats the profile, which beats the installation's default. A missing or invalid profile does not restart the controller: it keeps its last settings and the ControllerProfileResolved condition says why.
	// ---
	// Profile names a cluster-scoped ControllerProfile (#901) whose settings this Kind's controller
	// takes: the helm timeout and max history, GOMEMLIMIT and the resync interval. A field set on this
	// object (resyncInterval) beats the profile, which beats the chart's value. Absent, nothing changes. A
	// profile that does not exist or is invalid does not roll the controller: it keeps its last settings
	// and the ControllerProfileResolved condition says why. For a pool member, only the resync interval
	// applies; the process-wide fields are refused (ControllerProfileResolved=False/NotApplicableInPool).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Profile *string `json:"profile,omitempty"`
}

// UpgradePolicy selects the composition-instance migration strategy on a chart-version bump.
type UpgradePolicy string

const (
	// UpgradePolicyAutomatic eagerly migrates every owned instance onto the current version.
	UpgradePolicyAutomatic UpgradePolicy = "Automatic"
	// UpgradePolicyManual migrates only when the upgrade-to-version annotation approves it.
	UpgradePolicyManual UpgradePolicy = "Manual"
	// UpgradePolicyPaused freezes migration entirely.
	UpgradePolicyPaused UpgradePolicy = "Paused"

	// AnnotationKeyUpgradeToVersion, on a CompositionDefinition with UpgradePolicy=Manual, approves
	// migrating its instances onto the named served version (typically the current one).
	AnnotationKeyUpgradeToVersion = "krateo.io/upgrade-to-version"
)

// MigrationApproved reports whether the controller should migrate existing instances onto
// targetVersion given the definition's UpgradePolicy (and, for Manual, the upgrade-to-version
// annotation). An empty policy is treated as Automatic for backward compatibility.
func (cd *CompositionDefinition) MigrationApproved(targetVersion string) bool {
	switch cd.Spec.UpgradePolicy {
	case UpgradePolicyPaused:
		return false
	case UpgradePolicyManual:
		return cd.GetAnnotations()[AnnotationKeyUpgradeToVersion] == targetVersion
	default: // Automatic or unset
		return true
	}
}

// ApiReference references a RESTAction to resolve for status projection. It mirrors
// snowplow's spec.apiRef: a name/namespace plus an inline, free-form extras map.
type ApiReference struct {
	// Name of the RESTAction. Required.
	// ---
	// Name of the referenced RESTAction.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Namespace of the RESTAction. Required.
	// ---
	// Namespace of the referenced RESTAction.
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`

	// Fixed values passed to the RESTAction as extras. They are inputs only and never appear in the status. The controller adds values of its own for each composition (such as compositionId and namespace), which take precedence over these.
	// ---
	// Extras are author-declared STATIC values merged into the RESTAction's jq root
	// (snowplow spec.apiRef.extras). Input-only — they never surface in status. The
	// controller additionally injects per-instance context (compositionId, namespace, …)
	// which merges over these (request-wins).
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Extras *apiextensionsv1.JSON `json:"extras,omitempty"`

	// Lets this definition's controller act on behalf of a caller through the authentication service's delegation endpoint. Leave out for no delegation, which that service then refuses. The limits are the authentication service's own. Turning it on is a platform decision, not a default.
	// ---
	// Delegation lets this definition's composition controller act on behalf of a caller through
	// authn's POST /delegate (#405). It is rendered onto the controller's authn ServiceAccount mapping
	// (spec.delegation) on every apply; a value set by hand on the mapping is replaced. Absent means no
	// delegation key on the mapping at all, which authn answers with 403 DelegationNotAllowed.
	//
	// The bounds are authn's own (serviceaccounts.serviceaccount.authn.krateo.io): if this field
	// accepted more, the apiserver would reject the mapping's update instead, far from this object.
	// Enabling it on a real definition is a platform decision, not a default.
	// +optional
	Delegation *ApiRefDelegation `json:"delegation,omitempty"`
}

// ApiRefDelegation mirrors authn's ServiceAccount mapping spec.delegation, with its bounds.
type ApiRefDelegation struct {
	// Turns delegation on. Required whenever delegation is set.
	// ---
	// Allowed enables delegation for the controller's identity. Required whenever delegation is set.
	Allowed bool `json:"allowed"`

	// How many delegation hops are allowed, from 1 to 8. Unset uses the authentication service's own default (3).
	// ---
	// MaxDepth limits how deep a delegation chain may go. Unset leaves authn's own default (3, applied
	// in authn's code, not by its CRD), so it is rendered only when set.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8
	MaxDepth *int32 `json:"maxDepth,omitempty"`
}

// One extra status field: the expression to evaluate and the path to write its result to.
// ---
// StatusFieldMapping is one projected status field (snowplow widgetDataTemplate item).
type StatusFieldMapping struct {
	// Where to write the value under status, as a dotted path such as endpoint or network.host. Required and unique in the list. Names the controller uses for its own status fields are refused.
	// ---
	// ForPath is the dotted path under .status to write, e.g. "endpoint" or "network.host".
	// +kubebuilder:validation:MinLength=1
	ForPath string `json:"forPath"`

	// What to write: a ${ jq } program evaluated over spec, status, the helm release (helm) and the apiRef results (api). Text without ${ } is written as it is. Required.
	// ---
	// Expression is a ${ jq } program evaluated over the projection root; a bare path is
	// the trivial copy. Plain literals (no ${ } wrapper) are written verbatim.
	// +kubebuilder:validation:MinLength=1
	Expression string `json:"expression"`

	// The JSON type of the value: string (the default), integer, number or boolean. object and array keep any structure. Cannot be combined with schema or preserveUnknownFields.
	// ---
	// Type optionally pins the generated status property's scalar JSON-schema type. For
	// complex (object/array) outputs use Schema or PreserveUnknownFields instead.
	// +optional
	// +kubebuilder:validation:Enum=string;integer;number;boolean;object;array
	Type string `json:"type,omitempty"`

	// The full JSON schema of the value, for an object or list whose structure should be enforced. Cannot be combined with type or preserveUnknownFields.
	// ---
	// Schema optionally supplies the full JSON-schema for a complex output (object, array,
	// array of objects). Mutually exclusive with PreserveUnknownFields.
	// +optional
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	Schema *apiextensionsv1.JSONSchemaProps `json:"schema,omitempty"`

	// Keeps whatever structure the expression returns under this path, without checking it. Cannot be combined with type or schema.
	// ---
	// PreserveUnknownFields generates the status node with
	// x-kubernetes-preserve-unknown-fields: true, retaining an arbitrary structure without
	// pruning. Mutually exclusive with Type/Schema.
	// +optional
	PreserveUnknownFields bool `json:"preserveUnknownFields,omitempty"`
}

// KubernetesTargetSpec describes how to reach a remote target cluster.
type KubernetesTargetSpec struct {
	// The Secret key that holds the kubeconfig of the remote cluster. Rotate the credential by updating the Secret (for example with External Secrets Operator). The kubeconfig must carry its credential itself, as a token or client certificate data: exec plugins, auth providers and file paths are refused. Required.
	// ---
	// KubeconfigRef: reference to a Kubernetes Secret key holding the kubeconfig of the
	// target cluster. The Secret is the credential rotation seam - populate and rotate
	// it via External Secrets Operator.
	KubeconfigRef rtv1.SecretKeySelector `json:"kubeconfigRef"`

	// The address of the authentication service inside the remote cluster, which the composition controller running there uses to sign in. Leave empty for http://authn.<namespace>.svc.cluster.local:8082, with the namespace core-provider is configured to write the controller's authentication mapping into. Set it if that service has another name, namespace or port. Must start with http:// or https://.
	// ---
	// AuthnURL is the base URL of the authn service INSIDE the target cluster, which a composition
	// controller running there calls to exchange its projected ServiceAccount token for a JWT
	// (definitions with an apiRef). That token is minted by the target's apiserver, so only an authn
	// in the same target can validate it. Optional: when empty, the controller is given
	// http://authn.<authn namespace>.svc.cluster.local:8082, where the authn namespace is the one
	// core-provider writes the controller's authn mapping into (COMPOSITION_AUTHN_NAMESPACE).
	// Set it when the target's authn Service has another name, namespace or port (#251).
	// +optional
	// +kubebuilder:validation:Pattern=`^https?://[^\s]+$`
	AuthnURL string `json:"authnUrl,omitempty"`
}

// KubernetesTargetStatus reports the observed reachability of the target cluster, refreshed by the
// KubernetesTarget reachability reconciler. It turns the passive reference into a registered spoke
// with lifecycle: a Ready condition, the reported Kubernetes version, and the credential the last
// probe used (for rotation traceability).
type KubernetesTargetStatus struct {
	rtv1.ConditionedStatus `json:",inline"`

	// Healthy when the remote cluster's API is reachable, Down otherwise.
	// ---
	// ConnectionStatus is Healthy when the target cluster's API is reachable, Down otherwise.
	// +optional
	ConnectionStatus string `json:"connectionStatus,omitempty"`

	// The Kubernetes version the remote cluster reported on the last successful check.
	// ---
	// Version is the Kubernetes version reported by the target cluster on the last successful probe.
	// +optional
	Version string `json:"version,omitempty"`

	// The resourceVersion of the kubeconfig Secret used by the last successful check, to trace credential rotation.
	// ---
	// KubeconfigSecretResourceVersion is the resourceVersion of the kubeconfig Secret used by the
	// last successful probe, for rotation traceability.
	// +optional
	KubeconfigSecretResourceVersion string `json:"kubeconfigSecretResourceVersion,omitempty"`

	// When the reachability of the remote cluster was last checked.
	// ---
	// LastProbeTime is when the target's reachability was last checked.
	// +optional
	LastProbeTime *metav1.Time `json:"lastProbeTime,omitempty"`

	// The value of the annotation core.krateo.io/probe-requested-at as read by the check that lastProbeTime records. To check now and read the result: write a new value to the annotation, wait until this field equals it, then read lastProbeTime, connectionStatus and the Ready reason. The value is an opaque token (a timestamp is a good choice). Absent when the annotation was absent.
	// ---
	// LastProbeRequest echoes the value of the annotation core.krateo.io/probe-requested-at as read by
	// the reconcile whose probe was most recently recorded. It is written in the same status write as
	// lastProbeTime, on every probe outcome (Available and every failure reason), and is absent when the
	// annotation was absent on that pass. Consumer protocol, to probe now and read that probe's result:
	// write a new value V to the annotation; wait until status.lastProbeRequest == V; then read
	// lastProbeTime, connectionStatus and the Ready reason and message as that probe's result. It is
	// never a timestamp comparison: V is an opaque token (an RFC3339 timestamp is recommended), and the
	// periodic poll cannot be mistaken for the requested probe.
	// +optional
	LastProbeRequest string `json:"lastProbeRequest,omitempty"`

	// Identifies the cluster, not this object: the UID of its kube-system namespace. Two targets that report the same value point at the same cluster. Absent when the last check could not read it: read that as unknown, never as a different cluster.
	// ---
	// ClusterID identifies the target CLUSTER, not this object: the UID of its kube-system Namespace,
	// which exists in every cluster and is never recreated for the cluster's life. Two KubernetesTargets
	// (in different namespaces, say) that report the same clusterID point at the same cluster. Written by
	// the KubernetesTarget reconciler on every probe that reads it, and absent when the last probe could
	// not (unreachable, unauthorised, no UID): a consumer must read absence as "unknown", never as "a
	// different cluster". core-provider uses it to decide which definitions share a credentials Role on
	// one target (#769). Not a secret, and not stable across a re-created cluster.
	// +optional
	ClusterID string `json:"clusterID,omitempty"`

	// The definitions that deploy to this target. Absent until the first reconcile has computed it; once present, a definitionCount of 0 means no definition in this namespace uses the target.
	// ---
	// UsedBy names the CompositionDefinitions that target this cluster. It is computed by the
	// KubernetesTarget reconciler, the only writer of this status (docs/design/placement-status.md,
	// section 4). Absent until the first reconcile that computed it; once present, a definitionCount
	// of 0 means no CompositionDefinition in this namespace references the target.
	// +optional
	UsedBy *KubernetesTargetUsage `json:"usedBy,omitempty"`

	// The credential Secrets core-provider copied onto this target and the definitions that use each; never the Secrets' data or keys. Absent when none were copied. If the copies could not be listed (the ProjectedCredentials condition says ProjectedCredentialsUnknown), this holds the last list that could be read.
	// ---
	// ProjectedCredentials lists the credential Secrets core-provider projected onto this target and the
	// CompositionDefinitions using each, written by the same code that sets the ProjectedCredentials
	// condition, so a consumer (the portal) never parses the condition's message. Absent when the
	// condition is NoProjectedCredentials, and on a target that never had a credential projected.
	// Never carries a Secret's data or its keys. When the condition is ProjectedCredentialsUnknown the
	// copies could not be listed and this holds the last list that could be: read the condition's reason
	// before this.
	// +optional
	ProjectedCredentials *ProjectedCredentialsStatus `json:"projectedCredentials,omitempty"`
}

// MaxProjectedSecrets caps ProjectedCredentialsStatus.Secrets. The count stays exact past the cap.
const MaxProjectedSecrets = 100

// ProjectedCredentialsStatus is the set of credential copies on a target.
type ProjectedCredentialsStatus struct {
	// How many credential Secrets were copied onto the target. Exact, even when secrets is capped.
	// ---
	// Count is the number of projected credential Secrets on the target. It is exact, even when Secrets is capped.
	Count int `json:"count"`

	// The copied Secrets, sorted by namespace and name, at most 100.
	// ---
	// Secrets lists the copies sorted by namespace then name, capped at 100.
	// +optional
	// +kubebuilder:validation:MaxItems=100
	Secrets []ProjectedSecret `json:"secrets,omitempty"`

	// True when secrets was capped and count is larger than its length.
	// ---
	// Truncated is true when Secrets was capped and Count is larger than its length.
	Truncated bool `json:"truncated"`
}

// One credential Secret copied onto the target.
// ---
// ProjectedSecret is one credential Secret copied onto a target.
type ProjectedSecret struct {
	// Namespace of the Secret on the target.
	// ---
	// Namespace of the Secret on the target.
	Namespace string `json:"namespace"`
	// Name of the Secret on the target.
	// ---
	// Name of the Secret on the target.
	Name string `json:"name"`
	// The definitions that use this copy, sorted by namespace and name.
	// ---
	// Definitions are the CompositionDefinitions using the copy, sorted by namespace then name.
	// +optional
	Definitions []ProjectedSecretDefinition `json:"definitions,omitempty"`
}

// A CompositionDefinition, by namespace and name.
// ---
// ProjectedSecretDefinition names a CompositionDefinition.
type ProjectedSecretDefinition struct {
	// Namespace of the definition.
	Namespace string `json:"namespace"`
	// Name of the definition.
	Name string `json:"name"`
}

// MaxUsedByDefinitions caps KubernetesTargetUsage.Definitions. The count stays exact past the cap.
const MaxUsedByDefinitions = 100

// KubernetesTargetUsage is the set of CompositionDefinitions whose spec.deploy.targetRef names a
// KubernetesTarget. Compositions are not counted (docs/design/placement-status.md, Q4).
type KubernetesTargetUsage struct {
	// How many definitions in the target's namespace use this target. Exact, even when definitions is capped.
	// ---
	// DefinitionCount is the number of CompositionDefinitions in the target's namespace whose
	// spec.deploy.targetRef.name equals the target's name. It is exact, even when Definitions is capped.
	DefinitionCount int `json:"definitionCount"`

	// The definitions that use this target, sorted by name, at most 100. They are in the target's own namespace.
	// ---
	// Definitions lists those CompositionDefinitions sorted by name, capped at 100. They are in the
	// target's own namespace, because a targetRef resolves in the referencing object's namespace.
	// +optional
	// +kubebuilder:validation:MaxItems=100
	Definitions []UsedByDefinition `json:"definitions,omitempty"`

	// True when definitions was capped and definitionCount is larger than its length.
	// ---
	// Truncated is true when Definitions was capped and DefinitionCount is larger than its length.
	Truncated bool `json:"truncated"`

	// When this list was computed.
	// ---
	// ObservedAt is when the set was computed.
	ObservedAt metav1.Time `json:"observedAt"`
}

// A CompositionDefinition that deploys to this target.
// ---
// UsedByDefinition names one CompositionDefinition that targets a KubernetesTarget.
type UsedByDefinition struct {
	// Name of the definition, in the target's namespace.
	// ---
	// Name of the CompositionDefinition, in the KubernetesTarget's namespace.
	Name string `json:"name"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:scope=Namespaced,categories={krateo,core}
//+kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
//+kubebuilder:printcolumn:name="CONNECTION",type="string",JSONPath=".status.connectionStatus"
//+kubebuilder:printcolumn:name="USED-BY",type="integer",JSONPath=".status.usedBy.definitionCount"
//+kubebuilder:printcolumn:name="VERSION",type="string",JSONPath=".status.version"
//+kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"

// A remote cluster that definitions can deploy their compositions to. A CompositionDefinition names it in spec.deploy.targetRef, from the same namespace. It records how to reach the cluster and, in its status, whether it can be reached.
// ---
// KubernetesTarget is a namespaced reference to a remote cluster, used by a
// CompositionDefinition's spec.deploy.targetRef (resolved in the CompositionDefinition's
// own namespace) to deploy compositions remotely. It is namespaced so per-namespace
// writes through snowplow /call (which force-namespaces every write) can create it.
type KubernetesTarget struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// How to reach the remote cluster.
	Spec KubernetesTargetSpec `json:"spec,omitempty"`
	// Whether the remote cluster can be reached and what core-provider has put on it. Refreshed by a periodic check.
	// +optional
	Status KubernetesTargetStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// KubernetesTargetList is a list of KubernetesTarget.
type KubernetesTargetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []KubernetesTarget `json:"items"`
}

// One version of the generated API.
type VersionDetail struct {
	// The version name, derived from the chart version: chart 1.2.3 is served as v1-2-3.
	// ---
	// Version: the version of the chart that is served. It is the version of the CRD.
	// +optional
	Version string `json:"version"`

	// Whether this version is served by the API.
	// ---
	// Served: whether the version is served
	// +optional
	Served bool `json:"served"`

	// Whether this version is the one stored in etcd.
	// ---
	// Stored: whether the version is stored
	// +optional
	Stored bool `json:"stored"`

	// The chart this version was generated from. Once a version stops being the current one, this stays as it was while that version was current.
	// ---
	// Chart: the chart information
	// +optional
	Chart *ChartInfoProps `json:"chart"`
}

type Managed struct {
	// The versions of the generated API and the chart each one was generated from.
	// ---
	// VersionInfo: the version information of the chart
	// +optional
	VersionInfo []VersionDetail `json:"versionInfo,omitempty"`

	// The API group of the generated composition API.
	// ---
	// Group: the generated custom resource Group
	// +optional
	Group string `json:"group,omitempty"`

	// The kind of the generated composition API.
	// ---
	// Kind: the generated custom resource Kind
	// +optional
	Kind string `json:"kind,omitempty"`
}

// ControllerMode says whether a definition's controller runs in its own Deployment or in a pool.
// +kubebuilder:validation:Enum=Dedicated;Pool
type ControllerMode string

const (
	// ControllerModeDedicated: the Kind x version's own Deployment, <resource>-<version>-controller.
	ControllerModeDedicated ControllerMode = "Dedicated"
	// ControllerModePool: a member of pool spec.controller.pool, run by cdc-pool-<pool>
	// (docs/design/cdc-pooling.md section 5c).
	ControllerModePool ControllerMode = "Pool"
)

// ControllerStatus names the Deployment that runs this definition's controller (core-provider#580):
// the supported way to find it, instead of deriving <resource>-<version>-controller, which a pooled
// Kind does not have. A follower (another definition owns its Kind x version) names its owner's
// controller, which is the one that reconciles its instances. Recorded when the definition's
// deployment is observed up to date, so it describes what is deployed, not what the spec asks for;
// Ready and ControllerActive say whether that Deployment is running.
type ControllerStatus struct {
	// Dedicated (a Deployment of its own) or Pool (a member of a shared pool).
	// ---
	// Mode: Dedicated or Pool.
	Mode ControllerMode `json:"mode"`

	// Namespace of the Deployment, on the cluster that status.target names.
	// ---
	// Namespace: where the Deployment is, on the cluster status.target names.
	Namespace string `json:"namespace"`

	// Name of the Deployment that runs the controller.
	// ---
	// Deployment: the name of the Deployment that runs the controller.
	Deployment string `json:"deployment"`

	// Name of the pool, when the mode is Pool.
	// ---
	// Pool: the pool's name, for mode Pool.
	// +optional
	Pool string `json:"pool,omitempty"`
}

// TargetStatus reports the cluster the composition-dynamic-controller (and the
// generated CRD and RBAC) are deployed to.
type TargetStatus struct {
	// Where the controller is deployed: Local or Remote.
	// ---
	// Mode: where the controller is deployed (Local or Remote).
	// +optional
	Mode string `json:"mode,omitempty"`

	// Healthy when the target cluster is reachable, Down otherwise.
	// ---
	// ConnectionStatus: Healthy when the target cluster is reachable, Down otherwise.
	// +optional
	ConnectionStatus string `json:"connectionStatus,omitempty"`

	// The Kubernetes version the target cluster reported.
	// ---
	// Version: the Kubernetes version reported by the target cluster.
	// +optional
	Version string `json:"version,omitempty"`

	// The resourceVersion of the kubeconfig Secret last used to reach a remote target, to trace credential rotation.
	// ---
	// KubeconfigSecretResourceVersion: the resourceVersion of the kubeconfig Secret last
	// used to reach a remote target, for credential-rotation traceability.
	// +optional
	KubeconfigSecretResourceVersion string `json:"kubeconfigSecretResourceVersion,omitempty"`
}

// DefinitionReference names a CompositionDefinition (core-provider#616).
type DefinitionReference struct {
	// Namespace of the definition.
	// ---
	// Namespace: the referenced definition's namespace.
	Namespace string `json:"namespace"`

	// Name of the definition.
	// ---
	// Name: the referenced definition's name.
	Name string `json:"name"`
}

// MigratedValuesMaxInstances bounds MigratedValues.Refused and MigratedValues.Unchecked, and the
// instances the MigratedValuesValid message names. The CRD's maxItems on both lists must equal it.
const MigratedValuesMaxInstances = 10

// MigratedValuesMaxFields bounds MigratedValuesRefusedInstance.Fields, and the fields the
// MigratedValuesValid message names per instance. The CRD's maxItems on Fields must equal it.
const MigratedValuesMaxFields = 5

// MigratedValues is the structured form of the MigratedValuesValid condition (core-provider#623).
type MigratedValues struct {
	// The served version the compositions were checked against.
	// ---
	// Version: the served version the instances were checked against.
	Version string `json:"version"`

	// How many compositions that version refuses. Not capped, so it can be larger than the refused list.
	// ---
	// RefusedCount: how many instances that version refuses. Not capped: it can exceed len(refused).
	// +kubebuilder:validation:Minimum=0
	RefusedCount int `json:"refusedCount"`

	// How many compositions could not be checked because the version's schema or rules could not be evaluated for them. Not capped, so it can be larger than the unchecked list.
	// ---
	// UncheckedCount: how many instances could not be judged (the served version's schema or CEL rules
	// could not be evaluated for them). Not capped: it can exceed len(unchecked).
	// +kubebuilder:validation:Minimum=0
	UncheckedCount int `json:"uncheckedCount"`

	// The first refused compositions, at most 10, in the order the condition's message names them.
	// ---
	// Refused: the first refused instances, at most MigratedValuesMaxInstances, in the order the
	// condition's message names them.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	Refused []MigratedValuesRefusedInstance `json:"refused,omitempty"`

	// The first compositions that could not be checked, at most 10, in the order the condition's message names them.
	// ---
	// Unchecked: the first instances that could not be judged, at most MigratedValuesMaxInstances, in
	// the order the condition's message names them.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	Unchecked []MigratedValuesInstance `json:"unchecked,omitempty"`
}

// A composition, by namespace and name.
// ---
// MigratedValuesInstance names a composition instance.
type MigratedValuesInstance struct {
	// Namespace of the composition.
	// ---
	// Namespace: the instance's namespace.
	Namespace string `json:"namespace"`

	// Name of the composition.
	// ---
	// Name: the instance's name.
	Name string `json:"name"`
}

// A composition that the served version refuses, with the spec fields it names.
// ---
// MigratedValuesRefusedInstance is an instance the served version refuses, with the spec fields it
// names.
type MigratedValuesRefusedInstance struct {
	// Namespace of the composition.
	// ---
	// Namespace: the instance's namespace.
	Namespace string `json:"namespace"`

	// Name of the composition.
	// ---
	// Name: the instance's name.
	Name string `json:"name"`

	// The spec field paths the API server refuses, sorted, at most 5.
	// ---
	// Fields: the spec field paths the apiserver refuses, sorted, at most MigratedValuesMaxFields.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=5
	Fields []string `json:"fields"`

	// How many fields are refused. Not capped, so it can be larger than the fields list.
	// ---
	// FieldCount: how many fields the apiserver refuses. Not capped: it can exceed len(fields).
	// +kubebuilder:validation:Minimum=1
	FieldCount int `json:"fieldCount"`
}

// CompositionDefinitionStatus is the status of a CompositionDefinition.
type CompositionDefinitionStatus struct {
	rtv1.ConditionedStatus `json:",inline"`

	// The generation of the definition that the Ready condition describes. Lower than metadata.generation means Ready still describes an earlier spec: the change has not been reconciled yet. Absent when no reconcile has decided Ready yet, or the definition was last written by an older core-provider.
	// ---
	// ObservedGeneration: the metadata.generation the Ready condition beside it was determined from
	// (core-provider#644; written by provider-runtime since #855, which Observe tells through
	// ExternalObservation.GenerationNotObserved: never while the definition is being deleted, never for a
	// pass built for another target, never where Observe keeps an earlier Ready). Lower than metadata.generation, Ready is about an EARLIER spec: the definition
	// has not been reconciled since the spec changed, the pass failed before it could determine Ready, its
	// update is withheld by policy, or an update is in progress and Ready is kept from before it. A PAUSED
	// definition (krateo.io/paused) whose spec changed after Ready was decided is not behind: the pause is
	// that spec's verdict, Ready is Unknown/ReconcilePaused and observedGeneration equals the generation
	// (provider-runtime v1.31.0, the rule decided for compositions in #836); paused with no spec change
	// pending keeps Ready and the field as they were. Equal to it with Ready=True, the spec is applied: status.apiVersion is the version its
	// chart yields. ABSENT says nothing: the writer does not report it (an older core-provider), or no
	// pass has determined Ready yet. It does not advance once the definition is being deleted.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// A digest of the annotations (such as krateo.io/paused) that were taken into account when Ready was decided. Editing an annotation does not change the generation, so a reader compares this with the digest of the live annotations; a difference means Ready does not reflect the edit yet. Absent for an older core-provider.
	// ---
	// ObservedAnnotationsDigest: the digest of the judged annotations (krateo.io/paused,
	// krateo.io/management-policy, krateo.io/deletion-policy and the rest of plumbing's closed list,
	// conditions.JudgedAnnotationsDigest) the Ready condition beside it was decided with
	// (core-provider#855, provider-runtime v1.31.0). An annotation edit does not bump
	// metadata.generation, so observedGeneration cannot tell a reader that Ready postdates it: a
	// reader compares this field with the digest of the live annotations, and a different one means
	// the verdict is still to come. ABSENT means the readers' rules from before: an older core-provider,
	// or a Ready that changed without a verdict (the write cleared it). Written by provider-runtime
	// only, in the same write as Ready.
	// +optional
	ObservedAnnotationsDigest string `json:"observedAnnotationsDigest,omitempty"`

	// The cluster the controller is deployed to.
	// ---
	// Target: information about the cluster the controller is deployed to.
	// +optional
	Target *TargetStatus `json:"target,omitempty"`

	// The Deployment that runs this definition's controller. Use it instead of guessing the name, which differs for a pooled blueprint. A definition that shares its Kind with another one names the controller of the definition that owns the Kind. It is recorded when the Deployment is observed up to date; Ready and ControllerActive say whether it is running.
	// ---
	// Controller: the Deployment that runs this definition's controller (core-provider#580).
	// +optional
	Controller *ControllerStatus `json:"controller,omitempty"`

	// Set when another definition owns the Kind and version this one targets: that definition generated the CRD and runs the controller that reconciles this one's compositions. Absent on the owner itself and when nothing is shared. It describes the last successful observation.
	// ---
	// Owner: the definition that owns this one's Kind x version (core-provider#616). Set only on a
	// follower: another definition targets the same Kind and version, generated its CRD and runs the
	// controller that reconciles this definition's instances. Absent on the owner itself and on a
	// definition with no follower relation, and cleared when this definition becomes the owner.
	// Recorded each time the definition is observed, from the same election that names the owner in
	// its conditions' messages. It describes the last successful observation: a definition being
	// deleted, or one whose observation stopped on an error before the election, keeps the value it
	// last recorded until its next successful observation.
	// +optional
	Owner *DefinitionReference `json:"owner,omitempty"`

	// The compositions that a version migration left holding values the new version refuses, as data: the same compositions, in the same order, as the MigratedValuesValid condition names. Absent while that condition is absent or when the compositions could not be listed; cleared when the condition becomes True.
	// ---
	// MigratedValues: the instances a version migration left holding values the served version
	// refuses, as structured data (core-provider#623). It is built from the same check, in the same
	// call, as the MigratedValuesValid condition, so the two always agree: the instances named here are
	// the ones its message names, in the same order. Absent while that condition is absent (no
	// migration has moved an instance yet) and when the instance list itself could not be read (the
	// condition is Unknown and says why); cleared when the condition becomes True.
	// +optional
	MigratedValues *MigratedValues `json:"migratedValues,omitempty"`

	// The kind of the generated composition API, as last applied.
	// ---
	// Kind: the kind of the custom resource - Last applied kind
	Kind string `json:"kind,omitempty"`

	// The resource name of the generated composition API, as last applied.
	// ---
	// Resource: the resource of the custom resource - Last applied resource
	Resource string `json:"resource,omitempty"`

	// The version of the generated composition API, as last applied. It is the version a blueprint has to name.
	// ---
	// ApiVersion: the api version of the custom resource - Last applied apiVersion
	ApiVersion string `json:"apiVersion,omitempty"`

	// The generated composition API: its group, kind and the versions it serves.
	// ---
	// Managed: information about the managed resources
	Managed Managed `json:"managed,omitempty"`

	// The address the chart package was fetched from (an archive or an OCI reference).
	// ---
	// PackageURL: .tgz or oci chart direct url
	// +optional
	PackageURL string `json:"packageUrl,omitempty"`

	// A fingerprint of the resources core-provider manages for this definition, used to tell whether anything changed since the last pass.
	// ---
	// Digest: the digest of the managed resources
	// +optional
	Digest string `json:"digest,omitempty"`

	// The settings of the ControllerProfile the controller was last started with. If the profile later goes missing or invalid, the controller keeps these instead of falling back to the installation's values. Absent when no profile was applied.
	// ---
	// AppliedControllerProfile is the profile settings the controller was last rendered with (#901),
	// recorded with Digest. A profile that is missing or invalid holds these: the controller is not
	// re-rendered with the chart's values. Absent: no profile was applied.
	// +optional
	AppliedControllerProfile *ControllerProfileApplied `json:"appliedControllerProfile,omitempty"`

	// What the chart installs at its default values: the kinds of objects and how many of each. It is for display and never affects Ready. A composition's own values can change the counts.
	// ---
	// Contents is what the chart renders at its DEFAULT values: the kinds, and how many objects of
	// each, of the release manifest helm would install (core-provider#599). It is for display (the
	// portal's blueprint page); it never affects Ready. A composition's own values can change the
	// counts, which is why Values is "default" (or "default+render-values", see ChartContents.Values).
	// +optional
	Contents *ChartContents `json:"contents,omitempty"`

	// The container images the chart renders at its default values, for matching running pods to approved charts. It never affects Ready. Absent means not recorded (the ChartImagesRecorded condition says why) or an older core-provider: read it as unknown, never as no images.
	// ---
	// ChartImages is the container images the chart renders at its DEFAULT values: the input to a
	// host-side map from a running pod's containerStatuses.imageID to the approved chart that renders
	// that image. Written from the same render as Contents, never from a second fetch, and only when
	// the chart (url, version or digest) changes: an unchanged chart writes no status change. It never
	// affects Ready; the ChartImagesRecorded condition says whether it is recorded. ABSENT: not recorded
	// (the condition says why: the chart renders more than ChartImagesMax distinct images, or does not
	// render at its defaults), or this core-provider is older than the field. A reader treats absent as
	// "unknown", never as "no images".
	// +optional
	ChartImages *ChartImages `json:"chartImages,omitempty"`

	// What core-provider read from the chart's own Chart.yaml: the chart version and who maintains it. Absent when Chart.yaml could not be read, which is not the same as the chart having no maintainers.
	// ---
	// Chart is what core-provider read from the chart's own Chart.yaml when it read the chart for
	// Contents (core-provider#671): who maintains the blueprint, and the chart version that was read.
	// Written on the same pass and from the same loaded chart as Contents, never from a second fetch
	// and never fabricated. ABSENT: this core-provider could not read the chart's Chart.yaml, or it is
	// older than this field; a reader treats absent as "chart unread", not as "no maintainers".
	// +optional
	Chart *ChartStatus `json:"chart,omitempty"`

	// Where the chart's values.schema.json declares a default that its values.yaml disagrees with: the data behind the SchemaDefaultsMatchValues condition, which you should read instead of that condition's message. Absent when they agree, when another definition owns the Kind (its status carries it), and for an older core-provider.
	// ---
	// SchemaDefaults is the machine-readable list behind the SchemaDefaultsMatchValues condition
	// (core-provider#686): where the chart's values.schema.json declares a default that its values.yaml
	// disagrees with. The condition's MESSAGE is human text and is not a contract; read this field
	// instead. Set in the same pass, from the same computed differences and in the same order as the
	// message, so the two cannot disagree. ABSENT when the condition is Aligned, when it is
	// OwnedByAnotherDefinition (the owner's status carries it), and from a core-provider older than this
	// field: absent is never "differences unknown" and never an empty object.
	// +optional
	SchemaDefaults *SchemaDefaultsStatus `json:"schemaDefaults,omitempty"`

	// Every warning from generating this definition's CRD from the chart, of every kind. The SchemaFullyEnforced condition counts only those that lose enforcement and names at most 10; this field is the complete list. Recomputed on every reconcile. An empty list means a clean schema. Absent when the definition does not generate its CRD (the owner's status carries it).
	// ---
	// SchemaWarnings is every warning crdgen reported for the CURRENT render of this definition's CRD
	// (core-provider#919), of every kind: the ones that lose enforcement (ConstraintDropped,
	// StructureLoosened, the ones SchemaFullyEnforced counts) and the others (AcceptanceNarrowed,
	// DefaultDropped, ParentDefaulted, DefaultContradictsSchema, ConventionConflict, and whatever kind a
	// later crdgen adds). The SchemaFullyEnforced condition message and its Event name at most 10 of the
	// losing ones; this field is the complete list. Read it instead of that message.
	//
	// Recomputed on EVERY Observe, in the same place and from the same warnings as SchemaFullyEnforced,
	// de-duplicated on the exact (path, kind, message) triple and sorted by path, kind, message.
	// PRESENT with warnings [] and dropped 0 means the render produced no warning (a clean schema, never
	// null). ABSENT on a definition that does not generate its CRD (SchemaEnforcedOwnedElsewhere: the
	// owner's status carries it), and from a core-provider older than this field. For an inferred schema
	// (SchemaFullyEnforced is Unknown/SchemaInferred) it still lists what crdgen reported.
	// +optional
	SchemaWarnings *SchemaWarningsStatus `json:"schemaWarnings,omitempty"`

	// The state of the scale-to-zero decision for a definition that set scaleToZero. Absent otherwise.
	// ---
	// ScaleToZero is the scale-to-zero reconciler's state for a definition that opted in (#393).
	// Absent otherwise. Written ONLY by that reconciler, with a merge patch on this field; the
	// definition's main reconciler reads it to report Ready and ControllerActive.
	// +optional
	ScaleToZero *ScaleToZeroStatus `json:"scaleToZero,omitempty"`

	// Where this definition's apiRef read permissions are granted: in the namespaces that hold compositions, or cluster-wide when a read's namespace is only known from an earlier stage's output. Set while the definition has an apiRef on a local cluster. Read it instead of the ApiRefRBACComplete condition's message.
	// ---
	// ApiRefRBAC says where this definition's apiRef read grants are, and which stay cluster-wide
	// (core-provider#691). Set while the definition declares an apiRef on a local cluster, in the same
	// pass that sets ApiRefRBACComplete; read it instead of that condition's message. Absent without an
	// apiRef, and from a core-provider older than this field.
	// +optional
	ApiRefRBAC *ApiRefRBACStatus `json:"apiRefRBAC,omitempty"`

	// The served versions of the generated API that nothing uses any more and that wait out a grace period before being removed, each with the time it became removable. A version that is used again is dropped from the list.
	// ---
	// ServedVersionsPendingPrune records, per served version of this definition's CRD that has
	// become prune-eligible (no definition references it, no instance is labelled with it, no stored
	// helm revision names it), when it first became so (#454). A version is pruned only after it has
	// stayed eligible for the grace window, so a render that read the CRD before the prune never
	// looks the version up after it. Each version has its own clock: a batch released at once by a
	// helm history rotation is N independent windows. A version that stops being eligible is
	// dropped from the list. Written by the definition's own reconciler, in Observe.
	// +optional
	ServedVersionsPendingPrune []PendingPrune `json:"servedVersionsPendingPrune,omitempty"`

	// The served versions that are kept, and why: another definition references it, compositions carry its label, a helm revision names it, or it is named by an ownerReference of a Role or RoleBinding that cannot be moved to the composition's current version. The current and the stored version are never listed. Empty when nothing is held.
	// ---
	// ServedVersionsHeld lists, per served version of this definition's CRD that is NOT prune-eligible
	// (other than the current version and the storage version, which are never pruned), why it is
	// held: another definition references it, instances carry its label, or a helm revision that helm
	// will read names it (#471), or a Role or RoleBinding has an ownerReference to it that cannot be moved
	// (#1052). Without it a held version was visible only in a log line, and
	// servedVersionsPendingPrune read empty while a version stayed served indefinitely. Recomputed on
	// every Observe; empty when nothing is held. Written by the definition's own reconciler.
	// +optional
	ServedVersionsHeld []HeldVersion `json:"servedVersionsHeld,omitempty"`

	// A run of consecutive chart fetch failures that may pass by themselves (a timeout, a connection reset or refusal, a DNS failure, or HTTP 5xx or 429), during which Ready keeps its value. After 3 failures or 2 minutes Ready becomes False/Unavailable. Absent when the last fetch worked or failed for a lasting reason (401, 403, 404, an invalid chart).
	// ---
	// ChartFetch is the run of consecutive RETRYABLE chart-fetch failures the definition is holding its
	// Ready through (core-provider#773): a timeout, a connection reset or refused, a DNS temporary
	// failure, or an HTTP 5xx or 429 from the registry. While the run is shorter than 3 failures and
	// younger than 2 minutes, Ready keeps the value it had; past either bound Ready is
	// False/Unavailable, as for a chart that cannot be read. Kept on status so a controller restart
	// does not restart the clock. ABSENT whenever the last chart read succeeded or failed with a
	// non-retryable error (401, 403, 404, an invalid chart): absent is "no run in progress".
	// +optional
	ChartFetch *ChartFetchStatus `json:"chartFetch,omitempty"`

	// A run of reconcile passes that found the controller's Deployment unavailable after its rollout had completed (a lost pod, an eviction, a node drain). Ready is False/Unavailable at first, and False/ControllerNotRunning once the run holds 3 passes and 2 minutes. Absent when the Deployment is available, rolling out, or gave up rolling out.
	// ---
	// ControllerAvailability is the run of consecutive reconcile passes that found the controller's
	// Deployment unavailable AFTER a completed rollout (a lost pod, an eviction, a node drain). Ready is
	// False/Unavailable (transient: converging) for the first passes, and False/ControllerNotRunning
	// (failed) once the run holds 3 consecutive passes AND 2 minutes have gone by since the first. Kept on
	// status so a controller restart does not restart the count. ABSENT whenever the Deployment is
	// available, being rolled out, or gave up its rollout: absent is "no run in progress".
	// +optional
	ControllerAvailability *ControllerAvailabilityStatus `json:"controllerAvailability,omitempty"`

	// The core-provider build that made the last status write; its version is the release to read the documentation of. A condition that write did not rewrite can still carry the text of an earlier build. Absent when an older core-provider wrote the status.
	// ---
	// WrittenBy: the binary that made this definition's last status write (core-provider#669). Its
	// name is "core-provider", whose conditions are listed in docs/cd-ready-reasons.json, and its
	// version is the core-provider repository tag to read that table at. It names the LAST status
	// write only: a condition that write did not rewrite (a type a newer version no longer writes) can
	// still carry an earlier binary's text. Set on the object the pass is about to write anyway, never
	// a reason for a write, so a pass that changes nothing else writes nothing; a pass that ends before
	// core-provider's own code runs (a paused definition) leaves it as it was. ABSENT: the last status
	// write came from a core-provider older than this field.
	// +optional
	WrittenBy *WrittenBy `json:"writtenBy,omitempty"`
}

// ChartStatus is what was read from a chart's Chart.yaml (core-provider#671).
type ChartStatus struct {
	// The Chart.yaml version the maintainers were read from. It can differ from spec.chart.version. Written even when the chart lists no maintainers.
	// ---
	// Version is the chart version the maintainers were read from (Chart.yaml version), so a
	// consumer can say "owner as of chart X" when it differs from spec.chart.version. Written even
	// when the chart declares no maintainers: it states what was read.
	Version string `json:"version"`

	// The maintainers listed in Chart.yaml, with name and url only (email is left out on purpose). Absent when the chart lists none, or when it could not be read.
	// ---
	// Maintainers is Chart.yaml's maintainers list, exactly helm's shape and nothing added. ABSENT
	// (never an empty list) when the chart declares none, so "no maintainers" and "an older
	// core-provider" both read as absent: the owner is unknown. A maintainer with no name is not
	// listed (helm's own shape requires one).
	// +optional
	// +listType=atomic
	Maintainers []ChartMaintainer `json:"maintainers,omitempty"`

	// A sha256 over every file of the chart this definition read, independent of how it was packaged, so a mirror or repackaged copy of the same files gives the same value. It is used to tell whether definitions that generate the same Kind use the same chart. Absent when the files could not be hashed: read that as not comparable.
	// ---
	// ContentDigest is the sha256 (as "sha256:<hex>") over every file of the chart this definition read,
	// path by path in sorted order (core-provider#984). It ignores how the chart was packaged, so a
	// mirror or a re-packaged archive of the same files gives the same value, and it exists for sources
	// that have no manifest digest (a chart repository, a .tgz URL). Written on the same pass and from
	// the same loaded chart as Version, never from a second fetch. The KindFromOneChart condition of a
	// definition that shares its generated Kind compares it with the other definitions'. ABSENT: the
	// chart's files could not be hashed, or this core-provider is older than the field; a reader treats
	// absent as "not comparable", never as "same" or "different".
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	ContentDigest string `json:"contentDigest,omitempty"`

	// A sha256 of the chart reference that contentDigest was read from (url, repo, version and digest, without credentials). If another definition's current reference hashes differently, its contentDigest is out of date. Absent exactly when contentDigest is.
	// ---
	// SourceDigest is the sha256 (as "sha256:<hex>") of the chart reference ContentDigest was read from:
	// spec.chart's url, repo, version and digest, without credentials. A reader that hashes another
	// definition's CURRENT spec.chart the same way and finds a different value knows that definition has
	// changed its chart since and has not read it again, so its ContentDigest is stale. Absent exactly
	// when ContentDigest is.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	SourceDigest string `json:"sourceDigest,omitempty"`
}

// A maintainer listed in the chart: name and, if given, url.
// ---
// ChartMaintainer is a Chart.yaml maintainer reduced to name and url. helm's chart.Maintainer also
// has an email; it is intentionally not copied: cluster status is dumped wholesale into snapshots,
// telemetry and support bundles, so PII-shaped data does not enter it. The contact is in the chart.
type ChartMaintainer struct {
	// The maintainer's name.
	// ---
	// Name is the maintainer's name. Required, as in helm.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// The maintainer's URL. Omitted when the chart gives none.
	// ---
	// URL is the maintainer's URL. Omitted when the chart gives none.
	// +optional
	URL string `json:"url,omitempty"`
}

// WrittenBy names a binary by its build stamp (core-provider#669).
type WrittenBy struct {
	// The program that wrote the status: core-provider on a CompositionDefinition.
	// ---
	// Name is the binary: "core-provider" on a CompositionDefinition.
	Name string `json:"name"`
	// The build's release version (such as 2.13.135), or dev for a build that was not stamped.
	// ---
	// Version is the binary's build version: the bare core-provider repository tag on a release
	// build (e.g. 2.13.135), "dev" on a build that was not stamped. Written as the build carries it.
	Version string `json:"version"`
	// The commit the build was made from, or unknown for a build that was not stamped.
	// ---
	// Commit is the commit the binary was built from, "unknown" on a build that was not stamped.
	Commit string `json:"commit"`
}

// One served version that is kept, with the reason.
// ---
// HeldVersion is one served version the prune keeps, with the reason (#471).
type HeldVersion struct {
	// The served version, such as v0-3-49; * when every version is kept because a composition carries no usable version label.
	// ---
	// Version is the served version, e.g. v0-3-49; "*" when every version is held because an instance
	// carries no usable version label (the prune then refuses to remove anything).
	Version string `json:"version"`
	// Why the version is kept, such as referenced, instances=3 or the helm revision that names it.
	// ---
	// Reason is the prune's keep reason, as logged in "served-version prune evaluation", e.g.
	// "release-revisions=1:[openstack/umbrella(rev 4, ...)]", "instances=3", "referenced".
	Reason string `json:"reason"`
}

// One served version waiting out the grace period before it is removed.
// ---
// PendingPrune is one served version waiting out the prune grace window (#454).
type PendingPrune struct {
	// The served version, such as v0-1-42.
	// ---
	// Version is the served version, e.g. v0-1-42.
	Version string `json:"version"`
	// When the version was first seen as removable.
	// ---
	// EligibleSince is when this reconciler first saw the version prune-eligible.
	EligibleSince metav1.Time `json:"eligibleSince"`
}

// ScaleToZeroStatus records what provider-runtime's scaletozero helper last decided for this
// definition's controller.
type ScaleToZeroStatus struct {
	// When a composition of this blueprint was last seen. The hold-down counts from it.
	// ---
	// LastSeen is when an instance of the Kind was last seen; the hold-down counts from it. It is the
	// helper's Result.LastSeen, persisted because the helper keeps no state.
	// +optional
	LastSeen *metav1.Time `json:"lastSeen,omitempty"`

	// How many replicas the controller has after the last decision: 0 while idle.
	// ---
	// Replicas is the controller Deployment's replicas after the last decision: 0 when idle.
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Why the last decision was taken: Active, IdleHoldDown, Idle or Unknown.
	// ---
	// Reason is the helper's reason for that decision: Active, IdleHoldDown, Idle or Unknown.
	// +optional
	Reason string `json:"reason,omitempty"`

	// The definitions that share this controller and have not set scaleToZero. While any is listed, the shared controller keeps running.
	// ---
	// HeldBy names the live definitions that share this controller and have NOT opted in. While it is
	// non-empty the shared controller is kept running (Diego, 2026-11-11: every sharing definition
	// must opt in).
	// +optional
	HeldBy []string `json:"heldBy,omitempty"`

	// Since when compositions of this blueprint have waited for a controller that has no available pod. Absent when none waits.
	// ---
	// WaitingSince is when a pass first found instances of the Kind while the controller had no available
	// pod. It does not change while that lasts, and is removed when a pod is available, no instance is left
	// or the definition opts out (#1064).
	// +optional
	WaitingSince *metav1.Time `json:"waitingSince,omitempty"`
}

// ApiRefRBACStatus is where a definition's apiRef reads are granted. A read that a composition's
// extras place in a namespace is granted by a Role in that namespace; only a read whose namespace
// no composition can resolve (it comes from a prior stage's output) is cluster-wide.
type ApiRefRBACStatus struct {
	// The namespaces that hold a Role and RoleBinding for the apiRef reads, sorted. Complete, not capped.
	// ---
	// Namespaces are the namespaces holding a Role and RoleBinding for this definition's apiRef reads
	// (one per namespace a composition's reads land in), sorted. NOT capped: it is complete.
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`

	// The reads kept cluster-wide because their namespace comes from an earlier stage's output, so no composition can place them. Sorted, complete: one entry per group, resource and verb. Cluster-scoped resources are not listed.
	// ---
	// ClusterWide are the reads kept in the definition's ClusterRole because their namespace is
	// resolved from a prior stage's output, so no composition can place them. Sorted. NOT capped: it is
	// complete (one entry per group, resource and verb of the RESTAction). Cluster-scoped resources are
	// not listed: they are cluster-wide by nature.
	// +optional
	ClusterWide []ApiRefClusterWideRow `json:"clusterWide,omitempty"`

	// The compositions whose apiRef request was refused as too large or invalid, sorted by namespace and name, at most 20. Their reads are not granted by this pass and their existing grants are kept. One composition never fails the definition.
	// ---
	// UnresolvedCompositions are the compositions whose apiRef request snowplow refused (reason
	// ExtrasTooLarge: HTTP 431, or InvalidApiRef: 400), sorted by namespace/name and capped at 20
	// (UnresolvedDropped counts the rest). Their
	// reads are not granted by this pass and their existing grants are kept: the Roles are only added to
	// while any is listed. One composition never fails the definition.
	// +optional
	UnresolvedCompositions []ApiRefUnresolvedComposition `json:"unresolvedCompositions,omitempty"`

	// How many more refused compositions exist beyond those listed; 0 when all are listed.
	// ---
	// UnresolvedDropped is how many more refused compositions exist beyond those listed in
	// UnresolvedCompositions; 0 when all are listed. Always present with apiRefRBAC, so a list that is
	// complete reads differently from one that was cut: the list and this count add up to the total.
	UnresolvedDropped int `json:"unresolvedDropped"`

	// The RESTAction stages whose reads could not be worked out, each with a short reason, sorted by stage, at most 20. The reads of the other stages are granted, but grants are only added to, never removed, while any stage is listed.
	// ---
	// UnresolvedStages are the RESTAction's stages snowplow could not enumerate (a 422 from snowplow
	// 1.12.81 or later), each with snowplow's stable reason token (never its prose message), sorted by
	// stage and capped at 20 (UnresolvedStagesDropped counts the rest). The rows of the stages that
	// WERE enumerated are granted, but the Roles and ClusterRole are only added to while any stage is
	// listed: what the missing stage reads may already be granted. A stage whose only reason is
	// retryable (discoveryFailed) is not listed: it says nothing about the stage and is retried.
	// +optional
	UnresolvedStages []ApiRefUnresolvedStage `json:"unresolvedStages,omitempty"`

	// How many more unresolved stages exist beyond those listed; 0 when all are listed.
	// ---
	// UnresolvedStagesDropped is how many more unresolved stages exist beyond those listed in
	// UnresolvedStages; 0 when all are listed. Always present with apiRefRBAC, as UnresolvedDropped is.
	UnresolvedStagesDropped int `json:"unresolvedStagesDropped"`
}

// One RESTAction stage whose reads could not be worked out.
// ---
// ApiRefUnresolvedStage is one RESTAction stage whose reads could not be enumerated.
type ApiRefUnresolvedStage struct {
	// Name of the stage.
	// ---
	// Stage is the api[] stage's name.
	Stage string `json:"stage"`
	// A short reason token for why the stage could not be worked out, such as unrenderedTemplate.
	// ---
	// Reason is snowplow's stable token for why it could not be enumerated, such as unrenderedTemplate.
	Reason string `json:"reason"`
}

// One composition whose apiRef reads could not be resolved.
// ---
// ApiRefUnresolvedComposition is one composition whose reads could not be resolved.
type ApiRefUnresolvedComposition struct {
	// Namespace of the composition.
	Namespace string `json:"namespace"`
	// Name of the composition.
	Name string `json:"name"`
	// Why the request was refused: ExtrasTooLarge or InvalidApiRef.
	Reason string `json:"reason"`
}

// One namespaced read that is granted cluster-wide.
// ---
// ApiRefClusterWideRow is one namespaced read granted cluster-wide.
type ApiRefClusterWideRow struct {
	// API group of the resource.
	Group string `json:"group"`
	// The resource that is read.
	Resource string `json:"resource"`
	// The verb that is granted.
	Verb string `json:"verb"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:scope=Namespaced,categories={krateo,defs,core}
//+kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
//+kubebuilder:printcolumn:name="READY",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
//+kubebuilder:printcolumn:name="SYNCED",type="string",JSONPath=".status.conditions[?(@.type=='Synced')].status"
//+kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
//+kubebuilder:printcolumn:name="API VERSION",type="string",JSONPath=".status.apiVersion",priority=10
//+kubebuilder:printcolumn:name="KIND",type="string",JSONPath=".status.kind",priority=10
//+kubebuilder:printcolumn:name="PACKAGE URL",type="string",JSONPath=".status.packageUrl",priority=10
//+kubebuilder:printcolumn:name="TARGET",type="string",JSONPath=".status.target.mode",priority=10
//+kubebuilder:printcolumn:name="CONNECTION",type="string",JSONPath=".status.target.connectionStatus",priority=10
//+kubebuilder:printcolumn:name="GENERATION",type="integer",JSONPath=".metadata.generation",priority=10
//+kubebuilder:printcolumn:name="OBSERVED",type="integer",JSONPath=".status.observedGeneration",priority=10

// Publishes a Helm chart as a blueprint. core-provider turns the chart into a Kubernetes API and runs a controller that installs each composition created from it as a Helm release.
// ---
// CompositionDefinition is a definition type with a spec and a status.
type CompositionDefinition struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Publishes a Helm chart as a blueprint. The chart's values become the fields of its form, and each composition created from it is installed as a Helm release.
	Spec CompositionDefinitionSpec `json:"spec,omitempty"`
	// What core-provider observed and did for this definition: whether it is ready, the API it generated from the chart and the controller that serves it.
	Status CompositionDefinitionStatus `json:"status,omitempty"`

	// PassReadyAsserted is in-memory only (never serialised, and an exported field because the unstructured converter refuses an unexported one): whether SetConditions was given a Ready condition since
	// ResetReadyAsserted. Observe uses it to stamp status.writtenBy only on a pass that decided Ready.
	PassReadyAsserted bool `json:"-"`
}

// ResetReadyAsserted starts the "was Ready decided on this pass" record.
func (mg *CompositionDefinition) ResetReadyAsserted() { mg.PassReadyAsserted = false }

// ReadyAsserted reports whether a Ready condition was set since ResetReadyAsserted.
func (mg *CompositionDefinition) ReadyAsserted() bool { return mg.PassReadyAsserted }

// SetConditions of this CompositionDefinition.
func (mg *CompositionDefinition) SetConditions(c ...rtv1.Condition) {
	for _, cond := range c {
		if cond.Type == rtv1.TypeReady {
			mg.PassReadyAsserted = true
		}
	}
	mg.Status.SetConditions(c...)
}

// GetCondition of this CompositionDefinition.
func (mg *CompositionDefinition) GetCondition(ct rtv1.ConditionType) rtv1.Condition {
	return mg.Status.GetCondition(ct)
}

// ChartContentsMaxKinds bounds ChartContents.Kinds; the kinds beyond it are counted in Omitted.
const ChartContentsMaxKinds = 50

// ChartContentsUnknownMaxLength bounds ChartContents.Unknown, in bytes (the CRD MaxLength above).
const ChartContentsUnknownMaxLength = 1024

// ChartContents is what a definition's chart renders at its default values (core-provider#599).
//
// It is the release MANIFEST, as `helm get manifest` would show it after an install at default
// values: rendered templates only. Hooks are excluded (helm keeps them out of the manifest and
// deletes most of them after they run), and so are the files in crds/ (helm installs them apart
// from the release and never tracks them). Objects rendered by subcharts are included.
//
// Exactly one of Kinds and Unknown is set. Unknown names why the chart could not be rendered at its
// defaults (a value the chart requires, a values.schema.json the defaults violate, a missing
// dependency), so an empty Kinds is never read as "creates nothing".
type ChartContents struct {
	// The chart version this list was rendered from. After a chart version change it still names the previous version until the new render is written.
	// ---
	// ChartVersion is the version of the chart this was rendered from. After a chart version
	// change it still names the previous version until the new render is written.
	ChartVersion string `json:"chartVersion"`

	// What the render used: default (the chart's own default values) or default+render-values (those plus the values file that the chart's krateo.io/render-values annotation names). Never a composition's values.
	// ---
	// Values says what the render used: "default" is the chart's own default values, no composition's;
	// "default+render-values" is those defaults plus the values file the root chart's Chart.yaml names
	// in the krateo.io/render-values annotation (core-provider#906). Never a composition's values.
	// +kubebuilder:validation:Enum=default;default+render-values
	Values string `json:"values"`

	// Each kind the chart installs with its number of objects, largest count first, at most 50 entries.
	// ---
	// Kinds lists each kind the release manifest contains with its object count, by count
	// descending, then apiVersion, then kind. At most ChartContentsMaxKinds entries.
	// +optional
	// +kubebuilder:validation:MaxItems=50
	// +listType=atomic
	Kinds []ChartContentsKind `json:"kinds,omitempty"`

	// How many kinds are not listed because the list is capped. Absent when the list is complete.
	// ---
	// Omitted is the number of kinds not listed because Kinds is capped. ABSENT (omitempty) when the
	// list is complete, never a literal 0: a reader treats absent as 0.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Omitted int `json:"omitted,omitempty"`

	// Why the chart could not be rendered at its default values, for example a required value without a default. The kinds are then empty, which does not mean the chart creates nothing. Shortened to 1024 characters.
	// ---
	// Unknown, when set, says why the chart could not be rendered at its default values; Kinds is
	// then empty. It is helm's error from an OFFLINE render (no cluster client), so it carries no
	// apiserver text; its content comes from the chart's own files and default values. At most
	// ChartContentsUnknownMaxLength bytes, truncated with a " ... (truncated)" mark.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Unknown string `json:"unknown,omitempty"`
}

// One kind in the chart's release and how many objects of it.
// ---
// ChartContentsKind is one kind of the rendered release manifest and how many objects of it.
//
// The length bounds are ENFORCED HERE, at admission, not only by the writer (installer, reviewing
// #605: "a bound that lives in the writer is a bound a different writer does not have"). They are the
// Kubernetes name limits, generous on purpose: a cap tighter than a valid name would make the
// definition's status write fail. apiVersion: a DNS-1123 subdomain group (253) + "/" + a DNS-1123
// label version (63) = 317. kind: 253, an upper bound no valid kind exceeds.
type ChartContentsKind struct {
	// The apiVersion of the kind.
	// +kubebuilder:validation:MaxLength=317
	APIVersion string `json:"apiVersion"`
	// The kind.
	// +kubebuilder:validation:MaxLength=253
	Kind string `json:"kind"`
	// How many objects of this kind the release contains.
	// +kubebuilder:validation:Minimum=1
	Count int `json:"count"`
}

// ChartImagesMax bounds ChartImages.Images, the CRD MaxItems below, and is the number the
// ChartImagesRecorded=False/TooManyImages message names. It is a FIXED cap: a constant, not
// configurable. Over it the list is REFUSED, never truncated, and NOTHING is recorded (a list from an
// earlier chart version is cleared, never kept): a truncated list would be read as complete and an
// image left out of it would be billed as unapproved.
//
// 256 because the largest charts that Krateo ships or umbrella-wraps render well under 100 distinct
// images, so the cap is a bound on a runaway chart (a template that emits one image per generated
// item), not one a real chart meets; and because it bounds the status written on every definition: at
// the field's length limits (ref 512 bytes, digest 71) the list is at most about 150 KB, a tenth of
// etcd's 1.5 MiB object limit, and a typical chart's few dozen refs are a few KB.
const ChartImagesMax = 256

// ChartImageRefMaxLength bounds ChartImage.Ref in bytes. A valid image reference is at most 255 bytes of
// name (domain included), a 128-byte tag and a 71-byte digest, 456 with the separators; 512 leaves room
// and is the CRD MaxLength. A longer reference is not a reference: the render is then NotRendered.
const ChartImageRefMaxLength = 512

// ChartImages is the images a definition's chart renders at its default values.
//
// Rendered with the chart's own default values only (RenderedWith is "defaults", or "defaults+render-values" when the root chart's Chart.yaml names a render values file in its krateo.io/render-values annotation): a composition's
// values can change an image, which is why a running pod may use an image not listed here.
//
// Included: the containers, the initContainers and the image volumes (volumes[].image.reference, which
// the kubelet pulls) of every pod-bearing kind in the render, that is
// Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob (its jobTemplate) and a bare Pod, hooks
// among them (a hook's pod runs, so its image is an image the chart runs). NOT included:
// ephemeralContainers, which are added to a running pod by a person debugging it and are never
// rendered by a chart.
type ChartImages struct {
	// The OCI manifest digest of the chart the images were read from. Omitted for a chart that is not fetched from an OCI registry, which has no manifest digest.
	// ---
	// ChartDigest is the manifest digest (sha256:...) of the OCI chart the images were rendered from,
	// as the registry returned it for the fetch the render used. OMITTED for a chart that is not
	// fetched from an OCI registry (a chart repository or a .tgz URL has no manifest digest): such a
	// chart cannot be indexed by digest, and approval of a chart for billing is by OCI digest.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	ChartDigest string `json:"chartDigest,omitempty"`

	// What the render used: defaults (the chart's own default values) or defaults+render-values (those plus the values file that the chart's krateo.io/render-values annotation names).
	// ---
	// RenderedWith says what the render used: "defaults" is the chart's own default values, no
	// composition's; "defaults+render-values" is those defaults plus the values file the root chart's
	// Chart.yaml names in the krateo.io/render-values annotation (core-provider#906).
	// +kubebuilder:validation:Enum=defaults;defaults+render-values
	RenderedWith string `json:"renderedWith"`

	// The cluster APIs the render could see. A template that tests for an API renders only what was served, so check that unavailableGroups is empty before treating the image list as complete.
	// ---
	// Capabilities is the cluster API surface the render saw as .Capabilities (core-provider#909): a
	// template gated on .Capabilities.APIVersions.Has "<group>/<version>" renders only what that surface
	// served, so the list below is the list FOR that surface. A reader that needs a complete list checks
	// that capabilities.unavailableGroups is empty.
	// +optional
	Capabilities *RenderCapabilities `json:"capabilities,omitempty"`

	// The distinct image references in the render, as rendered, without duplicates, sorted by reference. At most 256; above that nothing is recorded.
	// ---
	// Images is the distinct image references the render contains, as rendered, deduplicated by
	// reference and sorted by reference (byte order), so an unchanged chart yields an identical list.
	// At most ChartImagesMax entries; over it nothing is recorded (see ChartImagesMax).
	// +kubebuilder:validation:MaxItems=256
	// +listType=atomic
	Images []ChartImage `json:"images"`
}

// RenderCapabilitiesSourceCluster is RenderCapabilities.Source when the render's .Capabilities came from
// the discovery of the cluster the definition deploys to (the management cluster, or the remote target).
const RenderCapabilitiesSourceCluster = "cluster"

// RenderCapabilitiesSourceDefault is RenderCapabilities.Source when no cluster was asked: helm's own
// built-in list of Kubernetes' built-in APIs and a fixed Kubernetes version. A template gated on a custom
// resource's API is then always false.
const RenderCapabilitiesSourceDefault = "default"

// RenderCapabilitiesMaxUnavailable bounds the failed groups RenderCapabilities names; when more failed the
// list ends with "...". The CRD MaxItems is one more.
const RenderCapabilitiesMaxUnavailable = 255

// RenderCapabilities records the .Capabilities one render used (core-provider#909).
type RenderCapabilities struct {
	// Where the capabilities came from: cluster (the discovery of the cluster the definition deploys to) or default (helm's built-in list, used only when no cluster was available, so objects gated on a custom resource are missing).
	// ---
	// Source says where the capabilities came from: "cluster" is the discovery of the cluster the
	// definition deploys to (the remote target's own discovery for a remote definition); "default" is
	// helm's built-in list, used only when no cluster client was available, so an object gated on a
	// custom resource is absent from the render.
	// +kubebuilder:validation:Enum=cluster;default
	Source string `json:"source"`

	// The Kubernetes version the render saw.
	// ---
	// KubeVersion is the Kubernetes version the render saw as .Capabilities.KubeVersion (the server's
	// gitVersion for "cluster").
	// +kubebuilder:validation:MaxLength=64
	KubeVersion string `json:"kubeVersion"`

	// A sha256 of the sorted API versions the cluster served when this image list was first rendered. It stays as it is while the rest of chartImages does.
	// ---
	// APIVersionsDigest is the sha256 of the sorted set of API versions the render saw as
	// .Capabilities.APIVersions ("group/version" and "group/version/Kind", as helm builds it, one per
	// line). A later render that saw other APIs and gave the same list leaves it as it is: otherwise any
	// CRD that came or went would write every definition.
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	APIVersionsDigest string `json:"apiVersionsDigest"`

	// The API groups whose discovery failed (an aggregated API that is registered but not answering), sorted. When not empty, the image list may be incomplete. A final ... means more failed than listed.
	// ---
	// UnavailableGroups is the group-versions whose discovery FAILED (an aggregated API that is
	// registered but not answering), sorted. The render used what the rest of the discovery returned, so
	// an object gated on a capability of one of these groups may be missing from the list: when this is
	// not empty the list may be incomplete. At most RenderCapabilitiesMaxUnavailable; "..." ends the
	// list when more failed.
	// +optional
	// +kubebuilder:validation:MaxItems=256
	// +listType=atomic
	UnavailableGroups []string `json:"unavailableGroups,omitempty"`
}

// One image the chart renders.
// ---
// ChartImage is one image the chart renders.
type ChartImage struct {
	// The image reference exactly as the chart renders it (registry/name:tag, registry/name@digest or registry/name:tag@digest).
	// ---
	// Ref is the image reference exactly as the chart renders it (registry/name:tag, registry/name@digest
	// or registry/name:tag@digest), not normalised.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Ref string `json:"ref"`

	// The sha256 digest the reference itself pins (the part after @). Omitted when the reference is not pinned, because a tag names no content.
	// ---
	// Digest is the sha256 digest the reference itself pins (the part after "@"). OMITTED when the
	// rendered reference is not pinned: a tag names no content, so no digest is inferred for it.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	Digest string `json:"digest,omitempty"`
}

// SchemaDefaultKind says how one default of a chart's values.schema.json relates to its values.yaml.
type SchemaDefaultKind string

const (
	// SchemaDefaultValueDiffers: the schema declares a default and values.yaml has a different value
	// at the path. The generated CRD defaults to values.yaml's value.
	SchemaDefaultValueDiffers SchemaDefaultKind = "valueDiffers"
	// SchemaDefaultWithoutValuesKey: the schema declares a default and values.yaml has no key (or a
	// null) at the path, so the generated CRD has no default there; helm applies none either.
	SchemaDefaultWithoutValuesKey SchemaDefaultKind = "schemaDefaultWithoutValuesKey"
	// SchemaDefaultValuesInvalid: values.yaml has a value at the path that the schema's own
	// constraints refuse, so it was not made a CRD default.
	SchemaDefaultValuesInvalid SchemaDefaultKind = "valuesValueInvalid"
)

// SchemaWarningsStatus is crdgen's complete warning list for the current render (core-provider#919),
// at most 256 entries, sorted by path, kind, message.
type SchemaWarningsStatus struct {
	// The warnings, without duplicates, sorted by path, kind and message. At most 256.
	// ---
	// Warnings is the listed warnings, de-duplicated on (path, kind, message) and sorted by path, then
	// kind, then message. At most 256; Dropped counts the rest. Empty (never null) when the render
	// produced none.
	// +listType=atomic
	Warnings []SchemaWarning `json:"warnings"`

	// How many more warnings exist beyond those listed. A reader that needs the complete list must treat anything above 0 as incomplete.
	// ---
	// Dropped is how many more warnings exist beyond those listed in Warnings; 0 when all are listed. A
	// reader that gates on the list being complete must treat Dropped > 0 as incomplete.
	Dropped int `json:"dropped"`
}

// One thing the CRD generator could not carry over from the chart faithfully, or did on the chart's behalf.
// ---
// SchemaWarning is one thing crdgen could not carry faithfully, or did on the caller's behalf.
type SchemaWarning struct {
	// Where the warning applies, such as spec.image.tag; empty for the CRD as a whole.
	// ---
	// Path is crdgen's location for the warning (e.g. "spec.image.tag"); "" for a warning about the CRD
	// as a whole.
	Path string `json:"path"`

	// The kind of warning. ConstraintDropped and StructureLoosened lose enforcement; AcceptanceNarrowed, DefaultDropped, ParentDefaulted, DefaultContradictsSchema and ConventionConflict do not. A kind you do not know is better treated as losing enforcement.
	// ---
	// Kind is crdgen's WarningKind, verbatim. Known values: ConstraintDropped, StructureLoosened (these
	// two lose enforcement), AcceptanceNarrowed, DefaultDropped, ParentDefaulted,
	// DefaultContradictsSchema, ConventionConflict. Deliberately not an enum, so a kind a later crdgen
	// adds never makes a status write fail. A reader that gates on enforcement treats a kind it does not
	// recognise as losing enforcement until it knows otherwise: LosesEnforcement is true for exactly
	// ConstraintDropped and StructureLoosened as of plumbing v1.134.0.
	Kind string `json:"kind"`

	// The warning text, without the path.
	// ---
	// Message is crdgen's message WITHOUT the "path: " prefix (Path carries it).
	Message string `json:"message"`
}

// SchemaDefaultsStatus lists the differences between a chart's values.schema.json defaults and its
// values.yaml (core-provider#686), at most 10 of them, sorted by path.
type SchemaDefaultsStatus struct {
	// The differences, sorted by path, in the order the condition message names them. At most 10.
	// ---
	// Differ is the listed differences, sorted by path, in the order the condition message names them.
	// At most 10; Dropped counts the rest.
	// +listType=atomic
	Differ []SchemaDefaultDifference `json:"differ"`

	// How many more differences exist beyond those listed; 0 when all are listed.
	// ---
	// Dropped is how many more differences exist beyond those listed in Differ; 0 when all are listed.
	Dropped int `json:"dropped"`
}

// One path where the chart's values.schema.json and values.yaml disagree.
// ---
// SchemaDefaultDifference is one path where the chart's values.schema.json and values.yaml disagree.
// Schema and Values are JSON values (apiextensionsv1.JSON: a boolean, number, string, array or
// object exactly as the chart wrote it, not a string holding JSON), which round-trips through the CRD
// as an untyped field.
type SchemaDefaultDifference struct {
	// The dotted path of the value (such as restdefinitions.quota.enabled). [] marks the items of a list and .* the values of a map.
	// ---
	// Path is the dotted values path ("restdefinitions.quota.enabled"), the spelling the condition
	// message uses; "[]" marks an array's items and ".*" a map's values.
	Path string `json:"path"`

	// The default the schema declares at the path. Absent for valuesValueInvalid.
	// ---
	// Schema is the default the schema declares at Path. Absent for valuesValueInvalid, where the
	// difference is not between two defaults.
	// +optional
	Schema *apiextensionsv1.JSON `json:"schema,omitempty"`

	// The value values.yaml has at the path. Absent for schemaDefaultWithoutValuesKey.
	// ---
	// Values is values.yaml's value at Path. Absent for schemaDefaultWithoutValuesKey.
	// +optional
	Values *apiextensionsv1.JSON `json:"values,omitempty"`

	// valueDiffers (values.yaml has another value), schemaDefaultWithoutValuesKey (values.yaml has no value, so the generated CRD has no default) or valuesValueInvalid (values.yaml has a value the schema refuses).
	// ---
	// Kind is valueDiffers, schemaDefaultWithoutValuesKey or valuesValueInvalid.
	// +kubebuilder:validation:Enum=valueDiffers;schemaDefaultWithoutValuesKey;valuesValueInvalid
	Kind SchemaDefaultKind `json:"kind"`
}

// ControllerAvailabilityStatus is the run of consecutive passes that found the controller unavailable
// after a completed rollout.
type ControllerAvailabilityStatus struct {
	// When the first pass of the run found the controller unavailable.
	// ---
	// FirstAt: when the first pass of the run observed the controller unavailable.
	FirstAt metav1.Time `json:"firstAt"`

	// How many consecutive passes the run holds, the first included.
	// ---
	// Count: how many consecutive passes the run holds, the first included.
	// +kubebuilder:validation:Minimum=1
	Count int `json:"count"`
}

// ChartFetchStatus is the run of consecutive retryable chart-fetch failures (core-provider#773).
type ChartFetchStatus struct {
	// When the first failure of the run happened.
	// ---
	// FirstFailureAt: when the first failure of the run happened.
	FirstFailureAt metav1.Time `json:"firstFailureAt"`

	// How many failures the run holds, the first included.
	// ---
	// ConsecutiveFailures: how many retryable failures the run holds, the first included.
	// +kubebuilder:validation:Minimum=1
	ConsecutiveFailures int `json:"consecutiveFailures"`
}

// GetObservedGeneration implements resource.GenerationObserver (provider-runtime v1.30.0).
func (mg *CompositionDefinition) GetObservedGeneration() int64 { return mg.Status.ObservedGeneration }

// SetObservedGeneration implements resource.GenerationObserver.
func (mg *CompositionDefinition) SetObservedGeneration(g int64) { mg.Status.ObservedGeneration = g }

// GetObservedAnnotationsDigest implements resource.AnnotationsDigestObserver (provider-runtime v1.31.0).
func (mg *CompositionDefinition) GetObservedAnnotationsDigest() string {
	return mg.Status.ObservedAnnotationsDigest
}

// SetObservedAnnotationsDigest implements resource.AnnotationsDigestObserver.
func (mg *CompositionDefinition) SetObservedAnnotationsDigest(d string) {
	mg.Status.ObservedAnnotationsDigest = d
}
