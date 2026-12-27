package deploy

import (
	"context"
	"fmt"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	kubecli "github.com/krateo-platformops/core-provider/internal/tools/kube"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
)

// Projected-object identification (#759). The label marks a Secret core-provider copied onto a spoke,
// so it is collectable and so a teardown never deletes a Secret the operator provided itself (ESO, a
// manual create). There is deliberately no owning-definition label: a credential can be shared by
// several definitions on one spoke, and an owner that flaps between writers would make every
// reconcile a write. Who still needs the copy is read from the shadow CompositionDefinitions on the
// spoke, which carry spec.chart.credentials.passwordRef.
const (
	ProjectedByLabel = "krateo.io/projected-by"
	ProjectedByValue = "core-provider"
)

// chartCredentialRef returns the passwordRef a chart spec names, and whether it names one.
func chartCredentialRef(chart *compositiondefinitionsv1alpha1.ChartInfo) (ns, name, key string, ok bool) {
	if chart == nil || chart.Credentials == nil {
		return "", "", "", false
	}
	r := chart.Credentials.PasswordRef
	if r == nil || r.Name == "" || r.Namespace == "" || r.Key == "" {
		return "", "", "", false
	}
	return r.Namespace, r.Name, r.Key, true
}

// ProjectChartCredential copies the chart credential a remote definition names onto its target.
//
// The cdc of a remote definition runs on the spoke and reads spec.chart.credentials.passwordRef
// there (cdc internal/tools/archive/getter.go), where core-provider has never put the Secret, so
// every install or upgrade of a private chart failed (#759). The Secret is read from the hub
// (hubDynamic, the same read chartfs.ForSpec does) and applied to the spoke under the same
// name/namespace.
//
// Only the referenced key is copied, as an Opaque Secret: the getter reads that one key, so the rest
// of a hub Secret (other keys, e.g. a token for another registry) does not travel to the spoke, and
// the type is not copied because it is immutable on update (a hub Secret retyped would otherwise
// make every apply fail).
//
// A hub Secret that cannot be read is an error and nothing is written. A Secret already on the spoke
// WITHOUT our label was provided by the operator: it is left alone (not overwritten, not an error).
// Nothing is written when the copy already holds the same data.
//
// While pullsecret.ServerRule is not off, the Secret's pullsecret.ChartRegistryAnnotation travels with it: the
// controller on the target finds it there when the rule goes from report to on. A reference that a rule which is on
// refuses is not copied, and a copy made before is removed unless another definition on the target still uses it.
func ProjectChartCredential(ctx context.Context, hubDynamic, spokeDynamic dynamic.Interface, cdNamespace, cdName string, chart *compositiondefinitionsv1alpha1.ChartInfo) error {
	ns, name, key, ok := chartCredentialRef(chart)
	if !ok {
		return nil
	}
	refuse := func(refusal *pullsecret.Refusal, annotations map[string]string) error {
		if err := releaseChartCredential(ctx, spokeDynamic, cdNamespace, cdName, chart, annotations); err != nil {
			return fmt.Errorf("%w; removing the copy on the target also failed: %v", refusal, err)
		}
		return refusal
	}
	if r := pullsecret.PasswordNamespace(ns, cdNamespace).IfOn(); r != nil {
		return refuse(r, nil)
	}
	if r := pullsecret.PasswordAddress(chart.Url, chart.InsecureSkipVerifyTLS).IfOn(); r != nil {
		return refuse(r, nil)
	}

	hub, err := hubDynamic.Resource(secretGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading chart credential Secret %s/%s from the hub: %w", ns, name, err)
	}
	src := &corev1.Secret{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(hub.Object, src); err != nil {
		return fmt.Errorf("decoding chart credential Secret %s/%s: %w", ns, name, err)
	}
	registry, hasRegistry := src.Annotations[pullsecret.ChartRegistryAnnotation]
	if r := pullsecret.PasswordRegistry(src.Annotations, chart.Url).IfOn(); r != nil {
		// Never nil: the Secret was read, so another definition is judged by what it says too.
		return refuse(r, map[string]string{pullsecret.ChartRegistryAnnotation: registry})
	}
	if pullsecret.ServerRule.Mode() == pullsecret.ModeOff {
		registry, hasRegistry = "", false
	}
	val, found := src.Data[key]
	if !found {
		return fmt.Errorf("chart credential Secret %s/%s has no key %q on the hub", ns, name, key)
	}

	// Created when absent, never modified when present (#768). No ownership label: the projection has
	// no hub id here and nothing deletes this namespace; the projected Secret carries its own labels.
	if err := ensureNamespace(ctx, spokeDynamic, ns, nil); err != nil {
		return fmt.Errorf("ensuring chart credential namespace %q on target: %w", ns, err)
	}

	live, err := spokeDynamic.Resource(secretGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		if live.GetLabels()[ProjectedByLabel] != ProjectedByValue {
			return nil // the operator's own Secret on the target: not ours to overwrite
		}
		cur := &corev1.Secret{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, cur); err != nil {
			return fmt.Errorf("decoding projected chart credential Secret %s/%s on target: %w", ns, name, err)
		}
		curRegistry, curHas := cur.Annotations[pullsecret.ChartRegistryAnnotation]
		if len(cur.Data) == 1 && string(cur.Data[key]) == string(val) && curRegistry == registry && curHas == hasRegistry {
			return nil // unchanged: no write
		}
	case apierrors.IsNotFound(err):
	default:
		return fmt.Errorf("reading chart credential Secret %s/%s on target: %w", ns, name, err)
	}

	dst := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: name,
			Labels: map[string]string{ProjectedByLabel: ProjectedByValue},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{key: val},
	}
	if hasRegistry {
		dst.Annotations = map[string]string{pullsecret.ChartRegistryAnnotation: registry}
	}
	if _, err := applyRecorded(ctx, spokeDynamic, secretGVR, "Secret", auditrec.ActionSecretApply, dst, kubecli.ApplyOptions{}); err != nil {
		return fmt.Errorf("projecting chart credential Secret %s/%s to target: %w", ns, name, err)
	}
	return nil
}

// DeleteProjectedChartCredential removes the credential copy ProjectChartCredential put on a spoke,
// when the definition (ns/cdName) goes away. It keeps the copy while any OTHER, non-terminating
// shadow CompositionDefinition on the spoke names the same Secret (a shared credential), and it
// removes only a Secret that carries ProjectedByLabel. Call it BEFORE the definition's own shadow is
// deleted; the own shadow is excluded by name either way.
//
// "Could not determine" never deletes: a failed LIST of the shadows or a failed read of the Secret is
// an error. A missing shadow CRD is determinable (there are no shadows), so it counts as none.
func DeleteProjectedChartCredential(ctx context.Context, spokeDynamic dynamic.Interface, namespace, cdName string, chart *compositiondefinitionsv1alpha1.ChartInfo) error {
	return releaseChartCredential(ctx, spokeDynamic, namespace, cdName, chart, nil)
}

// releaseChartCredential is DeleteProjectedChartCredential. annotations are those of the Secret on the hub, nil
// when they were not read. A definition whose own reference is refused does not hold the
// copy: two refused ones would otherwise hold it for each other for ever.
func releaseChartCredential(ctx context.Context, spokeDynamic dynamic.Interface, namespace, cdName string, chart *compositiondefinitionsv1alpha1.ChartInfo, annotations map[string]string) error {
	ns, name, _, ok := chartCredentialRef(chart)
	if !ok {
		return nil
	}

	list, err := spokeDynamic.Resource(compositionDefinitionGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("listing shadow CompositionDefinitions on target to decide whether chart credential %s/%s is still used: %w", ns, name, err)
	}
	if err == nil {
		for i := range list.Items {
			it := &list.Items[i]
			if it.GetNamespace() == namespace && it.GetName() == cdName {
				continue
			}
			if it.GetDeletionTimestamp() != nil {
				continue
			}
			rn, _, _ := unstructured.NestedString(it.Object, "spec", "chart", "credentials", "passwordRef", "name")
			rns, _, _ := unstructured.NestedString(it.Object, "spec", "chart", "credentials", "passwordRef", "namespace")
			if rn == name && rns == ns && !shadowRefused(it, annotations) {
				return nil // another remote definition on this spoke still pulls with it
			}
		}
	}

	live, err := spokeDynamic.Resource(secretGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading chart credential Secret %s/%s on target: %w", ns, name, err)
	}
	if live.GetLabels()[ProjectedByLabel] != ProjectedByValue {
		return nil // the operator's own Secret: never ours to delete
	}
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: live.GetUID()}}
	if _, err := uninstallRecorded(ctx, spokeDynamic, secretGVR, "Secret", auditrec.ActionSecretDelete, sec, kubecli.UninstallOptions{}); err != nil {
		return fmt.Errorf("deleting projected chart credential Secret %s/%s on target: %w", ns, name, err)
	}
	return nil
}

// shadowRefused reports whether a rule of pullsecret that is on refuses the Secret reference of a shadow definition.
// annotations are the Secret's, nil when they are not known: then only what needs no Secret is judged, and the
// definition counts as a user.
func shadowRefused(it *unstructured.Unstructured, annotations map[string]string) bool {
	chartURL, _, _ := unstructured.NestedString(it.Object, "spec", "chart", "url")
	insecure, _, _ := unstructured.NestedBool(it.Object, "spec", "chart", "insecureSkipVerifyTLS")
	if ns, _, _ := unstructured.NestedString(it.Object, "spec", "chart", "credentials", "pullSecretRef", "namespace"); ns != "" {
		return pullsecret.PullSecretNamespace(ns, it.GetNamespace()).IfOn() != nil
	}
	ns, _, _ := unstructured.NestedString(it.Object, "spec", "chart", "credentials", "passwordRef", "namespace")
	return pullsecret.PasswordNamespace(ns, it.GetNamespace()).IfOn() != nil ||
		pullsecret.PasswordAddress(chartURL, insecure).IfOn() != nil ||
		(annotations != nil && pullsecret.PasswordRegistry(annotations, chartURL).IfOn() != nil)
}
