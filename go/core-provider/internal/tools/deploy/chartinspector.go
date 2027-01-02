package deploy

import (
	"context"
	"fmt"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"net/url"
	"os"
	"strconv"
	"strings"

	kubecli "github.com/krateo-platformops/core-provider/internal/tools/kube"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ChartInspectorCoords locate the core-provider chart-inspector Service that a cdc's
// URL_CHART_INSPECTOR points at. On a remote target the cdc is projected but this Service is not, so
// that URL — a management-cluster DNS name — never resolves on the spoke and package inspection
// fails. Path A / Inc 2 projects the chart-inspector onto the spoke under the SAME name/namespace so
// the baked URL resolves locally, with no cdc-config change.
type ChartInspectorCoords struct {
	Name      string
	Namespace string
	Port      int32
}

// ChartInspectorCoordsFromConfigmapTemplate reads the cdc-configmap template (mounted from the
// core-provider chart) for URL_CHART_INSPECTOR and derives the Service {name,namespace,port}. That
// URL is the single source of truth core-provider already uses to wire every cdc, so Inc 2
// introduces no new configuration — it reuses what the chart set.
//
// The file is a Go TEMPLATE (unrendered {{ }} directives), so it is NOT valid YAML — the
// URL_CHART_INSPECTOR value is a static Service DNS, extracted here by line rather than parsed.
func ChartInspectorCoordsFromConfigmapTemplate(path string) (ChartInspectorCoords, error) {
	rawURL, err := ChartInspectorURLFromConfigmapTemplate(path)
	if err != nil {
		return ChartInspectorCoords{}, err
	}
	return parseChartInspectorURL(rawURL)
}

// ChartInspectorURLFromConfigmapTemplate is the URL_CHART_INSPECTOR value itself: the exact URL every
// cdc is given, which the RBAC granter (#812) calls too, so it asks the same chart-inspector the cdc does.
func ChartInspectorURLFromConfigmapTemplate(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading cdc-configmap template %q: %w", path, err)
	}
	const key = "URL_CHART_INSPECTOR:"
	rawURL := ""
	for _, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, key) {
			rawURL = strings.Trim(strings.TrimSpace(strings.TrimPrefix(t, key)), `"'`)
			break
		}
	}
	if rawURL == "" {
		return "", fmt.Errorf("URL_CHART_INSPECTOR not found in cdc-configmap template %q", path)
	}
	return rawURL, nil
}

// parseChartInspectorURL turns http://<name>.<ns>.svc.cluster.local:8081/ into coords.
func parseChartInspectorURL(rawURL string) (ChartInspectorCoords, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ChartInspectorCoords{}, fmt.Errorf("parsing URL_CHART_INSPECTOR %q: %w", rawURL, err)
	}
	host := u.Hostname()
	parts := strings.Split(host, ".")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ChartInspectorCoords{}, fmt.Errorf("URL_CHART_INSPECTOR host %q is not a <name>.<namespace>.svc form", host)
	}
	port := int32(8081)
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return ChartInspectorCoords{}, fmt.Errorf("URL_CHART_INSPECTOR port %q is not numeric: %w", p, err)
		}
		port = int32(n)
	}
	return ChartInspectorCoords{Name: parts[0], Namespace: parts[1], Port: port}, nil
}

// ProjectChartInspector reads the running chart-inspector workload from the management cluster
// (mgmt) by name and applies a sanitized copy onto the remote target (spoke) under the same
// name/namespace, so a projected cdc's URL_CHART_INSPECTOR resolves locally (Path A, Inc 2).
//
// READ-FROM-HUB: the projection uses the real running spec (image, args, RBAC) rather than embedded
// assets, so it tracks the chart automatically — a chart bump to the chart-inspector image/RBAC
// needs no code change here. Idempotent; every object is applied create-or-update through the
// spoke-swapped client.
//
// Ownership (#766): every object the projection creates is labelled SeededByHubLabel=hubID. An object
// of the same name that already exists on the spoke WITHOUT that label for this hub (a spoke running
// its own chart-inspector) is not the projection's: it is neither updated nor, later, deleted.
func ProjectChartInspector(ctx context.Context, mgmt client.Client, spoke client.Client, spokeDynamic dynamic.Interface, coords ChartInspectorCoords, hubID string) error {
	if hubID == "" {
		return fmt.Errorf("projecting the chart-inspector needs the hub's id")
	}
	// target namespace on the spoke (the chart-inspector Service DNS lives in it).
	// Created when absent (labelled like the rest of the projection), never modified when present (#768).
	if err := ensureNamespace(ctx, spokeDynamic, coords.Namespace, map[string]string{SeededByHubLabel: hubID}); err != nil {
		return fmt.Errorf("ensuring chart-inspector namespace %q on target: %w", coords.Namespace, err)
	}

	// ServiceAccount (referenced by the Deployment; Secrets are cluster-local, drop them).
	sa := &corev1.ServiceAccount{}
	if err := mgmt.Get(ctx, client.ObjectKey{Namespace: coords.Namespace, Name: coords.Name}, sa); err != nil {
		return fmt.Errorf("reading chart-inspector ServiceAccount %q from hub: %w", coords.Name, err)
	}
	sa.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}
	stripServerMetadata(&sa.ObjectMeta)
	sa.Secrets = nil
	sa.ImagePullSecrets = nil
	if err := applyOwned(ctx, spokeDynamic, serviceAccountGVR, sa, hubID, func() error {
		_, err := applyRecorded(ctx, spokeDynamic, serviceAccountGVR, "ServiceAccount", auditrec.ActionRBACApply, sa, kubecli.ApplyOptions{})
		return err
	}); err != nil {
		return fmt.Errorf("projecting chart-inspector ServiceAccount: %w", err)
	}

	// Cluster RBAC bound to that SA (if any — chart-inspector reads charts, not necessarily the API).
	crb, err := findChartInspectorCRB(ctx, mgmt, coords)
	if err != nil {
		return err
	}
	if crb != nil {
		cr := &rbacv1.ClusterRole{}
		if err := mgmt.Get(ctx, client.ObjectKey{Name: crb.RoleRef.Name}, cr); err != nil {
			return fmt.Errorf("reading chart-inspector ClusterRole %q from hub: %w", crb.RoleRef.Name, err)
		}
		cr.TypeMeta = metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole"}
		stripServerMetadata(&cr.ObjectMeta)
		if cr.Labels[chartInspectorRoleLabel] == chartInspectorRoleListed {
			// The hub's list lacks the kinds of CRDs, which core-provider keeps in a second role for the hub's CRDs
			// only. Nobody keeps one for the target's, so the copy there reads every kind, as with mode off.
			delete(cr.Labels, chartInspectorRoleLabel)
			cr.Rules = []rbacv1.PolicyRule{{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"get", "list", "watch"}}}
		}
		if err := applyOwned(ctx, spokeDynamic, clusterRoleGVR, cr, hubID, func() error {
			_, err := applyRecorded(ctx, spokeDynamic, clusterRoleGVR, "ClusterRole", auditrec.ActionRBACApply, cr, kubecli.ApplyOptions{})
			return err
		}); err != nil {
			return fmt.Errorf("projecting chart-inspector ClusterRole: %w", err)
		}
		crb.TypeMeta = metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRoleBinding"}
		stripServerMetadata(&crb.ObjectMeta)
		if err := applyOwned(ctx, spokeDynamic, clusterRoleBindingGVR, crb, hubID, func() error {
			_, err := applyRecorded(ctx, spokeDynamic, clusterRoleBindingGVR, "ClusterRoleBinding", auditrec.ActionRBACApply, crb, kubecli.ApplyOptions{})
			return err
		}); err != nil {
			return fmt.Errorf("projecting chart-inspector ClusterRoleBinding: %w", err)
		}
	}

	// Deployment (the workload behind the Service).
	dep := &appsv1.Deployment{}
	if err := mgmt.Get(ctx, client.ObjectKey{Namespace: coords.Namespace, Name: coords.Name}, dep); err != nil {
		return fmt.Errorf("reading chart-inspector Deployment %q from hub: %w", coords.Name, err)
	}
	// Project the ConfigMaps/Secrets the pod references (envFrom/env/volumes/imagePullSecrets) FIRST,
	// else its pods fail with CreateContainerConfigError on the spoke (the chart-inspector reads its
	// HOME / KRATEO_NAMESPACE from an envFrom ConfigMap).
	if err := projectPodRefs(ctx, mgmt, spoke, spokeDynamic, coords.Namespace, &dep.Spec.Template.Spec, hubID); err != nil {
		return err
	}
	dep.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}
	stripServerMetadata(&dep.ObjectMeta)
	dep.Status = appsv1.DeploymentStatus{}
	if err := applyOwned(ctx, spokeDynamic, deploymentGVR, dep, hubID, func() error {
		return applyDeployment(ctx, spokeDynamic, dep, kubecli.ApplyOptions{})
	}); err != nil {
		return fmt.Errorf("projecting chart-inspector Deployment: %w", err)
	}

	// Service — the DNS name the cdc's URL_CHART_INSPECTOR resolves to. Clear cluster-assigned
	// fields so the spoke's apiserver allocates its own.
	svc := &corev1.Service{}
	if err := mgmt.Get(ctx, client.ObjectKey{Namespace: coords.Namespace, Name: coords.Name}, svc); err != nil {
		return fmt.Errorf("reading chart-inspector Service %q from hub: %w", coords.Name, err)
	}
	svc.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Service"}
	stripServerMetadata(&svc.ObjectMeta)
	svc.Spec.ClusterIP = ""
	svc.Spec.ClusterIPs = nil
	svc.Status = corev1.ServiceStatus{}
	for i := range svc.Spec.Ports {
		svc.Spec.Ports[i].NodePort = 0
	}
	if err := applyOwned(ctx, spokeDynamic, serviceGVR, svc, hubID, func() error {
		_, err := kubecli.Apply(ctx, spokeDynamic, serviceGVR, svc, kubecli.ApplyOptions{})
		return err
	}); err != nil {
		return fmt.Errorf("projecting chart-inspector Service: %w", err)
	}
	return nil
}

// applyOwned runs write on obj only when the spoke does not already hold an object of that name that
// someone else owns. Absent, or present with SeededByHubLabel=hubID: obj is labelled and written.
// Present otherwise: nothing is written. A failed read is an error, never "absent".
func applyOwned(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource, obj client.Object, hubID string, write func() error) error {
	live, err := dyn.Resource(gvr).Namespace(obj.GetNamespace()).Get(ctx, obj.GetName(), metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("reading %s %q on target to see who owns it: %w", gvr.Resource, obj.GetName(), err)
	case !ownedByHub(live.GetLabels(), hubID):
		seedLog(ctx).Info("not updating an object on the target that this hub did not seed", "kind", obj.GetObjectKind().GroupVersionKind().Kind, "namespace", obj.GetNamespace(), "name", obj.GetName())
		return nil
	}
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[SeededByHubLabel] = hubID
	obj.SetLabels(labels)
	return write()
}

// stripServerMetadata clears server-owned metadata so an object read from one cluster can be applied
// to another (kubecli.Apply resolves the target resourceVersion on update).
func stripServerMetadata(m *metav1.ObjectMeta) {
	m.ResourceVersion = ""
	m.UID = ""
	m.Generation = 0
	m.CreationTimestamp = metav1.Time{}
	m.ManagedFields = nil
	m.OwnerReferences = nil
	m.SelfLink = ""
	m.DeletionTimestamp = nil
	if m.Annotations != nil {
		delete(m.Annotations, "kubectl.kubernetes.io/last-applied-configuration")
		delete(m.Annotations, "deployment.kubernetes.io/revision")
	}
}

// projectPodRefs projects every ConfigMap and Secret a pod spec references (envFrom, env valueFrom,
// volumes, imagePullSecrets) from the hub onto the spoke, in the given namespace. A referenced object
// that is absent on the hub is skipped (it may be optional or auto-created, e.g. kube-root-ca.crt).
func projectPodRefs(ctx context.Context, mgmt client.Client, spoke client.Client, spokeDynamic dynamic.Interface, namespace string, ps *corev1.PodSpec, hubID string) error {
	cms, secrets := referencedConfig(ps)
	for _, name := range cms {
		cm := &corev1.ConfigMap{}
		if err := mgmt.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, cm); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("reading referenced ConfigMap %q from hub: %w", name, err)
		}
		cm.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}
		stripServerMetadata(&cm.ObjectMeta)
		if err := applyOwned(ctx, spokeDynamic, configMapGVR, cm, hubID, func() error {
			_, err := kubecli.Apply(ctx, spokeDynamic, configMapGVR, cm, kubecli.ApplyOptions{})
			return err
		}); err != nil {
			return fmt.Errorf("projecting referenced ConfigMap %q: %w", name, err)
		}
	}
	for _, name := range secrets {
		sec := &corev1.Secret{}
		if err := mgmt.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, sec); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("reading referenced Secret %q from hub: %w", name, err)
		}
		sec.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
		stripServerMetadata(&sec.ObjectMeta)
		if err := applyOwned(ctx, spokeDynamic, secretGVR, sec, hubID, func() error {
			_, err := applyRecorded(ctx, spokeDynamic, secretGVR, "Secret", auditrec.ActionSecretApply, sec, kubecli.ApplyOptions{})
			return err
		}); err != nil {
			return fmt.Errorf("projecting referenced Secret %q: %w", name, err)
		}
	}
	return nil
}

// referencedConfig returns the ConfigMap and Secret names a pod spec depends on, deduplicated.
func referencedConfig(ps *corev1.PodSpec) (cms []string, secrets []string) {
	seen := map[string]bool{}
	addCM := func(n string) {
		if n != "" && !seen["cm/"+n] {
			seen["cm/"+n] = true
			cms = append(cms, n)
		}
	}
	addSecret := func(n string) {
		if n != "" && !seen["s/"+n] {
			seen["s/"+n] = true
			secrets = append(secrets, n)
		}
	}
	for _, ips := range ps.ImagePullSecrets {
		addSecret(ips.Name)
	}
	containers := append(append([]corev1.Container{}, ps.InitContainers...), ps.Containers...)
	for i := range containers {
		for _, ef := range containers[i].EnvFrom {
			if ef.ConfigMapRef != nil {
				addCM(ef.ConfigMapRef.Name)
			}
			if ef.SecretRef != nil {
				addSecret(ef.SecretRef.Name)
			}
		}
		for _, e := range containers[i].Env {
			if e.ValueFrom == nil {
				continue
			}
			if e.ValueFrom.ConfigMapKeyRef != nil {
				addCM(e.ValueFrom.ConfigMapKeyRef.Name)
			}
			if e.ValueFrom.SecretKeyRef != nil {
				addSecret(e.ValueFrom.SecretKeyRef.Name)
			}
		}
	}
	for _, v := range ps.Volumes {
		if v.ConfigMap != nil {
			addCM(v.ConfigMap.Name)
		}
		if v.Secret != nil {
			addSecret(v.Secret.SecretName)
		}
		if v.Projected != nil {
			for _, s := range v.Projected.Sources {
				if s.ConfigMap != nil {
					addCM(s.ConfigMap.Name)
				}
				if s.Secret != nil {
					addSecret(s.Secret.Name)
				}
			}
		}
	}
	return cms, secrets
}

// DeleteProjectedChartInspector removes the chart-inspector set projected onto a spoke (the reverse
// of ProjectChartInspector). Call it only once the last remote composition on the spoke is gone
// (the caller ref-counts). Idempotent — a NotFound on any object is ignored. The referenced
// ConfigMap shares the chart-inspector name, so it is removed with the namespaced set.
//
// Only what the projection created is deleted (#766): an object is deleted when it carries
// SeededByHubLabel=hubID, and left alone when it does not (it is the spoke's own).
func DeleteProjectedChartInspector(ctx context.Context, spoke client.Client, coords ChartInspectorCoords, hubID string) error {
	if hubID == "" {
		return fmt.Errorf("deleting the projected chart-inspector needs the hub's id")
	}
	// core-provider#423: the RBAC kinds of the set are recorded (rbac.delete); the Service,
	// Deployment and ConfigMap are not in AUDIT-4's scope.
	rbacGVR := map[string]schema.GroupVersionResource{
		"ClusterRole": clusterRoleGVR, "ClusterRoleBinding": clusterRoleBindingGVR, "ServiceAccount": serviceAccountGVR,
	}
	del := func(obj client.Object, what string) error {
		live := obj.DeepCopyObject().(client.Object)
		if err := spoke.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("reading chart-inspector %s to see who owns it: %w", what, err)
		}
		if !ownedByHub(live.GetLabels(), hubID) {
			seedLog(ctx).Info("not deleting an object on the target that this hub did not seed", "kind", what, "namespace", obj.GetNamespace(), "name", obj.GetName())
			return nil
		}
		// The UID of the object that proved ownership is the precondition: a same-name object created
		// since the read is not the one that was read. A conflict is "not ours now": left alone.
		var opts []client.DeleteOption
		if uid := live.GetUID(); uid != "" {
			opts = append(opts, client.Preconditions{UID: &uid})
		}
		err := spoke.Delete(ctx, obj, opts...)
		if gvr, ok := rbacGVR[what]; ok {
			auditrec.RecordDeleteSent(ctx, auditrec.ActionRBACDelete, auditrec.Target{GVR: gvr, Kind: what, Namespace: obj.GetNamespace(), Name: obj.GetName(), Namespaces: auditrec.LabelsFromClient(spoke)}, string(live.GetUID()), err)
		}
		if apierrors.IsConflict(err) {
			seedLog(ctx).Info("not deleting an object on the target that was replaced while tearing down", "kind", what, "namespace", obj.GetNamespace(), "name", obj.GetName())
			return nil
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting chart-inspector %s: %w", what, err)
		}
		return nil
	}

	// cluster-scoped RBAC first (found by the SA it binds).
	if crb, err := findChartInspectorCRB(ctx, spoke, coords); err != nil {
		return err
	} else if crb != nil {
		cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: crb.RoleRef.Name}}
		if err := del(cr, "ClusterRole"); err != nil {
			return err
		}
		b := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: crb.Name}}
		if err := del(b, "ClusterRoleBinding"); err != nil {
			return err
		}
	}

	nn := metav1.ObjectMeta{Name: coords.Name, Namespace: coords.Namespace}
	for _, o := range []struct {
		obj  client.Object
		what string
	}{
		{&corev1.Service{ObjectMeta: nn}, "Service"},
		{&appsv1.Deployment{ObjectMeta: nn}, "Deployment"},
		{&corev1.ConfigMap{ObjectMeta: nn}, "ConfigMap"},
		{&corev1.ServiceAccount{ObjectMeta: nn}, "ServiceAccount"},
	} {
		if err := del(o.obj, o.what); err != nil {
			return err
		}
	}
	return nil
}

// The label the chart puts on chart-inspector's role when it is a list (chartInspector.kinds.mode on), and on the
// binding to the role core-provider keeps for the kinds of CRDs (inspectorkinds.RoleLabel).
const (
	chartInspectorRoleLabel  = "core.krateo.io/chart-inspector-role"
	chartInspectorRoleListed = "listed"
	chartInspectorRoleCRDs   = "crds"
)

// findChartInspectorCRB returns the ClusterRoleBinding whose subjects include the chart-inspector
// ServiceAccount, or nil when the chart-inspector needs no cluster RBAC. The binding for the kinds of CRDs is
// another one and stays on its own cluster.
func findChartInspectorCRB(ctx context.Context, mgmt client.Client, coords ChartInspectorCoords) (*rbacv1.ClusterRoleBinding, error) {
	var list rbacv1.ClusterRoleBindingList
	if err := mgmt.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("listing ClusterRoleBindings on hub: %w", err)
	}
	for i := range list.Items {
		if list.Items[i].Labels[chartInspectorRoleLabel] == chartInspectorRoleCRDs {
			continue
		}
		for _, s := range list.Items[i].Subjects {
			if s.Kind == "ServiceAccount" && s.Name == coords.Name && s.Namespace == coords.Namespace {
				return &list.Items[i], nil
			}
		}
	}
	return nil, nil
}
