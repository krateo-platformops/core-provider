package deploy

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	contexttools "github.com/krateo-platformops/core-provider/internal/tools/context"
	kubecli "github.com/krateo-platformops/core-provider/internal/tools/kube"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// compositiondefinitions CRD, shipped as an asset so it can be projected onto a remote target
// where core-provider does NOT run (and therefore never installs its own CRDs).
//
//go:embed assets/compositiondefinitions-crd.yaml
var compositionDefinitionCRDBytes []byte

var compositionDefinitionGVR = schema.GroupVersionResource{
	Group:    "core.krateo.io",
	Version:  "v1alpha1",
	Resource: "compositiondefinitions",
}

// SeededByHubLabel marks an object the remote seed CREATED on a target. Its value is the hub's id
// (HubClusterID). The seed overwrites, and the teardown deletes, the compositiondefinitions CRD and
// the projected chart-inspector set only when they carry this label with THIS hub's id (#766): an
// object without it, or with another hub's, belongs to someone else (a Helm-installed
// core-provider-crds, a target's own core-provider, another hub) and is left as it is.
const SeededByHubLabel = "core.krateo.io/seeded-by-hub"

// ErrTargetIsHub is returned, before any write, when a remote target's server is the hub cluster
// itself. It is the same fact the KubernetesTarget reports as Ready=False/TargetIsHub.
var ErrTargetIsHub = errors.New("TargetIsHub: the target's server is this hub cluster and remote deploy to the hub is not supported; use a local definition (no spec.deploy.targetRef)")

// ErrForeignCRDUnusable is returned when the target already has a compositiondefinitions CRD the seed
// did not create and that cannot serve the shadow CompositionDefinition.
var ErrForeignCRDUnusable = errors.New("the target's compositiondefinitions.core.krateo.io CRD is not managed by this hub and cannot serve the shadow CompositionDefinition")

// ErrForeignShadowCD is returned when the target already has a CompositionDefinition with the shadow's
// namespace and name that the seed did not create. The seed neither updates nor deletes it.
var ErrForeignShadowCD = errors.New("the target already has a CompositionDefinition with this namespace and name that this hub did not seed")

// seedLog is the logger of the reconcile the seed runs in.
func seedLog(ctx context.Context) logging.Logger {
	return contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())
}

// clusterIDNamespace is the Namespace whose UID identifies a cluster: it exists in every cluster and
// is never recreated for the cluster's life.
const clusterIDNamespace = "kube-system"

// HubClusterID is the hub's id: the UID of its kube-system Namespace. An unreadable or empty UID is an
// error, never an empty id, because an empty id would match every unlabelled object.
func HubClusterID(ctx context.Context, hub client.Reader) (string, error) {
	ns := &corev1.Namespace{}
	if err := hub.Get(ctx, client.ObjectKey{Name: clusterIDNamespace}, ns); err != nil {
		return "", fmt.Errorf("reading the hub's %s Namespace to identify the hub: %w", clusterIDNamespace, err)
	}
	if ns.UID == "" {
		return "", fmt.Errorf("the hub's %s Namespace has no UID", clusterIDNamespace)
	}
	return string(ns.UID), nil
}

// TargetClusterID is the target's id, read through the spoke-swapped dynamic client (a read, never a
// write): the UID of the target's kube-system Namespace.
func TargetClusterID(ctx context.Context, dyn dynamic.Interface) (string, error) {
	u, err := dyn.Resource(namespaceGVR).Get(ctx, clusterIDNamespace, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading the target's %s Namespace to identify the target: %w", clusterIDNamespace, err)
	}
	if u.GetUID() == "" {
		return "", fmt.Errorf("the target's %s Namespace has no UID", clusterIDNamespace)
	}
	return string(u.GetUID()), nil
}

// TargetIsHub says whether the target behind dyn is the hub cluster identified by hubID.
func TargetIsHub(ctx context.Context, dyn dynamic.Interface, hubID string) (bool, error) {
	id, err := TargetClusterID(ctx, dyn)
	if err != nil {
		return false, err
	}
	return id == hubID, nil
}

// ownedByHub says whether labels carry the seed's ownership label for this hub.
func ownedByHub(labels map[string]string, hubID string) bool {
	return hubID != "" && labels[SeededByHubLabel] == hubID
}

// RemoteSeedOptions is what a spoke needs so a projected cdc can resolve a package locally. The
// composition coordinates (APIVersion/Kind/Resource) are the GENERATED composition's (e.g.
// composition.krateo.io/v0-1-0, DemoApp, demoapps) — the same values RefreshCompositionDefinitionStatus
// records on the hub CR.
type RemoteSeedOptions struct {
	// HubID is the hub's id (HubClusterID). Required: it is compared with the target's, and it is the
	// value of the ownership label on what the seed creates.
	HubID      string
	Namespace  string
	CDName     string
	Chart      *compositiondefinitionsv1alpha1.ChartInfo
	PackageURL string
	APIVersion string
	Kind       string
	Resource   string
	// WrittenBy is core-provider's stamp (#669), put on the shadow's status: core-provider is the
	// only writer of it. Zero leaves status.writtenBy as it is.
	WrittenBy compositiondefinitionsv1alpha1.WrittenBy
}

// SeedRemoteTarget makes a spoke self-sufficient for a projected cdc (Path A, Inc 1). The projected
// cdc resolves a package by LISTING compositiondefinitions.core.krateo.io in its OWN cluster and
// reading status.packageUrl (cdc internal/tools/archive/getter.go). core-provider does not run on
// the spoke, so nothing puts that CRD or a CR there — this does:
//
//	(B) ensure the target namespace,
//	(C) install the compositiondefinitions CRD, then create a status-only "shadow"
//	    CompositionDefinition carrying exactly what the getter reads.
//
// Idempotent; applied through the spoke-swapped clients. The shadow is bait for the getter — on a
// spoke without its own core-provider no controller reconciles it, so its status persists (a spoke
// that runs core-provider would reconcile it, which is why that CRD is never taken over, below).
// Deliberately NOT part of the composition deploy digest (it is target infrastructure, not
// per-composition state).
//
// Ownership (#766). Before any write the target's kube-system Namespace UID is compared with the
// hub's: equal means the target IS the hub, and the seed refuses (ErrTargetIsHub). The CRD is created
// with SeededByHubLabel; a CRD that already exists without the label for this hub is not applied over,
// it is used if it can serve the shadow and refused with ErrForeignCRDUnusable otherwise.
func SeedRemoteTarget(ctx context.Context, kube client.Client, dyn dynamic.Interface, opts RemoteSeedOptions) error {
	if opts.HubID == "" {
		return errors.New("remote seed needs the hub's id (RemoteSeedOptions.HubID)")
	}
	isHub, err := TargetIsHub(ctx, dyn, opts.HubID)
	if err != nil {
		return err
	}
	if isHub {
		return ErrTargetIsHub
	}

	// A same-name CompositionDefinition this hub did not seed is a refusal before the first write.
	if _, err := ownedShadow(ctx, dyn, opts.Namespace, opts.CDName, opts.HubID); err != nil {
		return err
	}

	// B — target namespace: created when absent, never modified when present (#768).
	if err := ensureNamespace(ctx, dyn, opts.Namespace, map[string]string{SeededByHubLabel: opts.HubID}); err != nil {
		return err
	}

	// C.1 — the compositiondefinitions CRD, then wait until the API is served.
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.Unmarshal(compositionDefinitionCRDBytes, crd); err != nil {
		return fmt.Errorf("decoding embedded compositiondefinitions CRD: %w", err)
	}
	if err := ensureSeedCRD(ctx, dyn, crd, opts.HubID); err != nil {
		return err
	}
	if err := waitCRDServed(ctx, dyn, compositionDefinitionGVR, 30*time.Second); err != nil {
		return fmt.Errorf("waiting for compositiondefinitions CRD to be served on target: %w", err)
	}

	// C.2 — the shadow CompositionDefinition: spec mirrors the chart, status carries what the
	// getter reads (packageUrl + the composition apiVersion/kind/resource).
	chartMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(opts.Chart)
	if err != nil {
		return fmt.Errorf("encoding chart spec for shadow CompositionDefinition: %w", err)
	}

	res := dyn.Resource(compositionDefinitionGVR).Namespace(opts.Namespace)
	live, err := res.Get(ctx, opts.CDName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		shadow := &unstructured.Unstructured{}
		shadow.SetAPIVersion("core.krateo.io/v1alpha1")
		shadow.SetKind("CompositionDefinition")
		shadow.SetNamespace(opts.Namespace)
		shadow.SetName(opts.CDName)
		shadow.SetLabels(map[string]string{SeededByHubLabel: opts.HubID})
		if err := unstructured.SetNestedMap(shadow.Object, chartMap, "spec", "chart"); err != nil {
			return fmt.Errorf("building shadow CompositionDefinition spec: %w", err)
		}
		if live, err = res.Create(ctx, shadow, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("creating shadow CompositionDefinition: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("reading shadow CompositionDefinition: %w", err)
	} else {
		// The same check as the one before the first write: one function decides ownership.
		if _, err := ownedShadow(ctx, dyn, opts.Namespace, opts.CDName, opts.HubID); err != nil {
			return err
		}
		if err := unstructured.SetNestedMap(live.Object, chartMap, "spec", "chart"); err != nil {
			return fmt.Errorf("updating shadow CompositionDefinition spec: %w", err)
		}
		if live, err = res.Update(ctx, live, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("updating shadow CompositionDefinition: %w", err)
		}
	}

	// status subresource — the fields the cdc getter reads.
	_ = unstructured.SetNestedField(live.Object, opts.PackageURL, "status", "packageUrl")
	_ = unstructured.SetNestedField(live.Object, opts.APIVersion, "status", "apiVersion")
	_ = unstructured.SetNestedField(live.Object, opts.Kind, "status", "kind")
	_ = unstructured.SetNestedField(live.Object, opts.Resource, "status", "resource")
	if w := opts.WrittenBy; w != (compositiondefinitionsv1alpha1.WrittenBy{}) {
		_ = unstructured.SetNestedStringMap(live.Object, map[string]string{"name": w.Name, "version": w.Version, "commit": w.Commit}, "status", "writtenBy")
	}
	if _, err := res.UpdateStatus(ctx, live, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("setting shadow CompositionDefinition status: %w", err)
	}
	return nil
}

// ensureNamespace makes sure a namespace exists on a target. Absent: created with labels (nil for
// none). Present: not touched at all. kubecli.Apply is a Get followed by a full Update of the object it
// is given, so applying a bare Namespace over an existing one replaces its metadata and strips the
// labels and annotations the target's operators put there (Pod Security Admission, GitOps ownership,
// #768). A failed read is an error, never "absent". A Create that loses a race (AlreadyExists) means
// it exists. Every writer of a target namespace goes through here.
func ensureNamespace(ctx context.Context, dyn dynamic.Interface, name string, labels map[string]string) error {
	res := dyn.Resource(namespaceGVR)
	_, err := res.Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		return nil
	case !apierrors.IsNotFound(err):
		return fmt.Errorf("reading target namespace %q: %w", name, err)
	}
	ns := &unstructured.Unstructured{}
	ns.SetAPIVersion("v1")
	ns.SetKind("Namespace")
	ns.SetName(name)
	if len(labels) > 0 {
		ns.SetLabels(labels)
	}
	if _, err := res.Create(ctx, ns, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating target namespace %q: %w", name, err)
	}
	return nil
}

// ensureSeedCRD creates or refreshes the compositiondefinitions CRD on the target only when the seed
// owns it. Absent: created with the ownership label. Present and labelled for this hub: applied as
// before. Present otherwise: untouched (no write at all), and checked for being usable.
func ensureSeedCRD(ctx context.Context, dyn dynamic.Interface, crd *apiextensionsv1.CustomResourceDefinition, hubID string) error {
	live, err := dyn.Resource(crdGVR).Get(ctx, crd.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		// create, labelled below
	case err != nil:
		return fmt.Errorf("reading compositiondefinitions CRD on target: %w", err)
	case !ownedByHub(live.GetLabels(), hubID):
		err := foreignCRDUsable(live)
		if err == nil {
			seedLog(ctx).Info("using a compositiondefinitions CRD on the target that this hub did not seed, and leaving it as it is", "kind", "CustomResourceDefinition", "name", crd.Name)
		}
		return err
	}
	if crd.Labels == nil {
		crd.Labels = map[string]string{}
	}
	crd.Labels[SeededByHubLabel] = hubID
	if _, err := kubecli.Apply(ctx, dyn, crdGVR, crd, kubecli.ApplyOptions{}); err != nil {
		return fmt.Errorf("installing compositiondefinitions CRD on target: %w", err)
	}
	return nil
}

// ownedShadow reads the shadow CompositionDefinition ns/name on the target. Absent (the CRD may not be
// there yet) is (nil, nil); present and seeded by this hub is (live, nil); present otherwise is
// ErrForeignShadowCD, naming it.
func ownedShadow(ctx context.Context, dyn dynamic.Interface, ns, name, hubID string) (*unstructured.Unstructured, error) {
	live, err := dyn.Resource(compositionDefinitionGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("reading shadow CompositionDefinition: %w", err)
	case !ownedByHub(live.GetLabels(), hubID):
		seedLog(ctx).Info("a CompositionDefinition on the target has the shadow's name and this hub did not seed it: not touching it", "kind", "CompositionDefinition", "namespace", ns, "name", name)
		return nil, fmt.Errorf("%w: %s/%s", ErrForeignShadowCD, ns, name)
	}
	return live, nil
}

// shadowStatusFields are the status fields the cdc getter reads from the shadow.
var shadowStatusFields = []string{"packageUrl", "apiVersion", "kind", "resource"}

// foreignCRDUsable accepts a CRD the seed does not own when it serves v1alpha1 and its status schema
// declares every field the getter reads (an apiserver prunes undeclared status fields). It names what
// is missing otherwise.
func foreignCRDUsable(live *unstructured.Unstructured) error {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, crd); err != nil {
		return fmt.Errorf("%w: cannot decode it: %v", ErrForeignCRDUnusable, err)
	}
	for _, v := range crd.Spec.Versions {
		if v.Name != compositionDefinitionGVR.Version {
			continue
		}
		if !v.Served {
			return fmt.Errorf("%w: version %s is not served", ErrForeignCRDUnusable, v.Name)
		}
		var status map[string]apiextensionsv1.JSONSchemaProps
		if v.Schema != nil && v.Schema.OpenAPIV3Schema != nil {
			status = v.Schema.OpenAPIV3Schema.Properties["status"].Properties
		}
		var missing []string
		for _, f := range shadowStatusFields {
			if _, ok := status[f]; !ok {
				missing = append(missing, f)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("%w: its %s status schema lacks %v", ErrForeignCRDUnusable, v.Name, missing)
		}
		return nil
	}
	return fmt.Errorf("%w: it does not serve %s", ErrForeignCRDUnusable, compositionDefinitionGVR.Version)
}

// RemoteSeedTeardownOptions is what a spoke teardown needs: which shadow CompositionDefinition to
// remove, and where the shared chart-inspector lives so it can be removed once no shadow CDs remain.
type RemoteSeedTeardownOptions struct {
	// HubID is the hub's id (HubClusterID). Required: the CRD and the chart-inspector set are deleted
	// only when they carry SeededByHubLabel with this value.
	HubID          string
	Namespace      string
	CDName         string
	ChartInspector ChartInspectorCoords
}

// TeardownRemoteSeed reverses SeedRemoteTarget + ProjectChartInspector when a remote hub CR is
// deleted. It always removes this CD's shadow CompositionDefinition; then, ref-counted by the shadow
// CDs still present on the spoke, it removes the SHARED chart-inspector set and the
// compositiondefinitions CRD when this was the last remote composition on the target. Idempotent —
// NotFound (incl. the CRD already gone) is treated as success. Applied through the spoke-swapped
// clients.
func TeardownRemoteSeed(ctx context.Context, kube client.Client, dyn dynamic.Interface, opts RemoteSeedTeardownOptions) error {
	if opts.HubID == "" {
		return errors.New("remote teardown needs the hub's id (RemoteSeedTeardownOptions.HubID)")
	}
	// A target that is the hub was never seeded (SeedRemoteTarget refuses it): delete nothing. The
	// ownership checks below are not enough on their own, because an operator who runs the adoption
	// step (kubectl label ... seeded-by-hub=<UID>) on the hub with the hub's own UID makes the hub's
	// objects look owned.
	if isHub, err := TargetIsHub(ctx, dyn, opts.HubID); err != nil || isHub {
		return err
	}
	res := dyn.Resource(compositionDefinitionGVR)

	// 1 — this CD's shadow CompositionDefinition, only if this hub seeded it (#766): a same-name
	// definition that is the spoke's own is not ours to delete, and then it is not "gone" below.
	ownShadowGone := true
	owned, err := ownedShadow(ctx, dyn, opts.Namespace, opts.CDName, opts.HubID)
	switch {
	case errors.Is(err, ErrForeignShadowCD):
		ownShadowGone = false
	case err != nil:
		return err
	case owned != nil:
		// The UID of the object that proved ownership is the delete's precondition: a same-name
		// definition created between the read and the delete is not the one that was read.
		uid := owned.GetUID()
		err := res.Namespace(opts.Namespace).Delete(ctx, opts.CDName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		switch {
		case apierrors.IsConflict(err):
			// Replaced since the read: not ours, left alone (and so not "gone" for the count below).
			seedLog(ctx).Info("not deleting a CompositionDefinition on the target that was replaced while tearing down", "kind", "CompositionDefinition", "namespace", opts.Namespace, "name", opts.CDName)
			ownShadowGone = false
		case err != nil && !apierrors.IsNotFound(err):
			if meta.IsNoMatchError(err) {
				return nil // the CRD is already gone, so nothing to tear down
			}
			return fmt.Errorf("deleting shadow CompositionDefinition %q: %w", opts.CDName, err)
		}
	}

	// 2 — ref-count. The chart-inspector + CD CRD stay while ANY OTHER remote composition still has a
	// shadow CD on the spoke. Exclude THIS CD's own shadow (whether or not the delete above is yet
	// visible to the list) and any already-terminating shadow — otherwise the last-one-out cleanup
	// races our own delete: on the reconcile that removes the finalizer, a list that still shows our
	// just-deleted shadow would wrongly keep the shared infra, and no further reconcile retries.
	list, err := res.Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("listing shadow CompositionDefinitions on target: %w", err)
	}
	// Accepted risk: the list above and the CRD delete below are not atomic. A definition created on the
	// target between them is deleted with the CRD. That window predates this change; counting every
	// definition on the CRD (anyLeft) narrows it to what is created in those few calls, and no
	// precondition can close it, because a CRD delete takes its CRs with it by design.
	// Two counts (#766). The chart-inspector set serves only shadows this hub seeded, so only those
	// keep it. The CRD is deleted only when it is owned AND no CompositionDefinition at all remains:
	// deleting a CRD cascades to every CR of its kind, so an owned CRD that still holds the spoke's own
	// definitions must not go, however few shadows are left.
	var ownedLeft, anyLeft int
	for i := range list.Items {
		it := &list.Items[i]
		if ownShadowGone && it.GetNamespace() == opts.Namespace && it.GetName() == opts.CDName {
			continue // this CD's own shadow (the delete above may not be visible yet)
		}
		if it.GetDeletionTimestamp() != nil {
			continue // already terminating
		}
		anyLeft++
		if ownedByHub(it.GetLabels(), opts.HubID) {
			ownedLeft++
		}
	}
	if ownedLeft > 0 {
		return nil // another remote composition still needs the chart-inspector + CD CRD
	}

	// 3 — last one out: remove the shared chart-inspector set and the compositiondefinitions CRD,
	// each only if the seed created it (#766). Deleting a CRD cascades to every CR of its kind, so a
	// CRD this hub did not create is never deleted, and neither is one that still holds a definition
	// this hub did not seed; only this CD's shadow (step 1) is removed.
	if err := DeleteProjectedChartInspector(ctx, kube, opts.ChartInspector, opts.HubID); err != nil {
		return err
	}
	if anyLeft > 0 {
		return nil
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	err = kube.Get(ctx, client.ObjectKey{Name: compositionDefinitionGVR.Resource + "." + compositionDefinitionGVR.Group}, crd)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading compositiondefinitions CRD on target: %w", err)
	}
	if !ownedByHub(crd.Labels, opts.HubID) {
		return nil
	}
	var del []client.DeleteOption
	if uid := crd.GetUID(); uid != "" {
		del = append(del, client.Preconditions{UID: &uid}) // the CRD that was read, not a same-name one made since
	}
	if err := kube.Delete(ctx, crd, del...); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return fmt.Errorf("deleting compositiondefinitions CRD on target: %w", err)
	}
	return nil
}

// waitCRDServed polls until the given resource is served by the target API (the CRD is Established),
// so the subsequent shadow-CR create does not race CRD registration.
func waitCRDServed(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		_, err := dyn.Resource(gvr).Namespace("").List(ctx, metav1.ListOptions{Limit: 1})
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
