package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	kubecli "github.com/krateo-platformops/core-provider/internal/tools/kube"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"github.com/krateo-platformops/plumbing/kubeutil/objectclient"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
)

// Projected pull secrets (spec.chart.credentials.pullSecretRef on a remote definition).
//
// The Secret is copied to the target as a dockerconfigjson Secret holding ONLY the auths entry that
// serves the chart's registry host, so the cdc on the target reads what it would read on the hub and the
// Secret's other registries' credentials do not travel. Who needs the copy is recorded ON
// the copy, one label per referencing CompositionDefinition (ProjectedForLabelPrefix + a hash of its
// namespace/name, value ns.name): never a list in one value, because two definitions adding
// themselves to one value would rewrite each other on every reconcile. A definition adds and removes
// only its own label, and the copy goes when the last one does (and no shadow definition on the
// target still names it).
const (
	// ProjectedFromLabel names the hub Secret the copy came from: "<namespace>.<name>".
	ProjectedFromLabel = "krateo.io/projected-from"
	// ProjectedForLabelPrefix + hex(sha256(cdNamespace/cdName))[:16] marks "this CompositionDefinition
	// uses the copy"; the value is "<cdNamespace>.<cdName>".
	ProjectedForLabelPrefix = "projected-for.krateo.io/"

	// TargetFinalizer is held by a KubernetesTarget from the first credential projected onto it, so the
	// target cannot be deleted (and the means to remove the copies lost) while copies are live.
	TargetFinalizer = "core.krateo.io/projected-credentials"
	// AbandonProjectedCredentialsAnnotation on a KubernetesTarget releases TargetFinalizer even though
	// copies are live; the value is the operator's reason. The copies are left on the target.
	AbandonProjectedCredentialsAnnotation = "core.krateo.io/abandon-projected-credentials"
)

func projectedForLabel(cdNamespace, cdName string) (key, value string) {
	sum := sha256.Sum256([]byte(cdNamespace + "/" + cdName))
	return ProjectedForLabelPrefix + hex.EncodeToString(sum[:])[:16], labelValue(cdNamespace + "." + cdName)
}

// labelValue is s when it is a valid label value, else a stable digest of it.
func labelValue(s string) string {
	if len(validation.IsValidLabelValue(s)) == 0 {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return "sha256-" + hex.EncodeToString(sum[:])[:20]
}

func pullSecretRefOf(chart *compositiondefinitionsv1alpha1.ChartInfo) (ns, name string, ok bool) {
	if chart == nil || chart.Credentials == nil || chart.Credentials.PullSecretRef == nil {
		return "", "", false
	}
	r := chart.Credentials.PullSecretRef
	return r.Namespace, r.Name, r.Namespace != "" && r.Name != ""
}

// forAnnotations are the per-definition identity annotations: the same key as the label, valued
// "<namespace>/<name>". The label value is a label value (63 characters, hashed when longer), so it
// selects and counts but cannot be trusted to name a definition; the annotation, which has no such
// limit, is where the identity is read from.
func forAnnotations(annotations map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range annotations {
		if strings.HasPrefix(k, ProjectedForLabelPrefix) {
			out[k] = v
		}
	}
	return out
}

func forLabels(labels map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range labels {
		if strings.HasPrefix(k, ProjectedForLabelPrefix) {
			out[k] = v
		}
	}
	return out
}

// ProjectPullSecret copies the pull secret a remote definition (cdNamespace/cdName) names onto its
// target, and records the definition as a user of the copy.
//
// Refusals, none of which write anything: the hub Secret cannot be read, is not a dockerconfigjson
// Secret, or is in a namespace other than the definition's without listing it in
// pullsecret.AllowedNamespacesAnnotation (the same rule the pull applies, so a Secret the pull would
// refuse never travels either). A Secret already on the target WITHOUT ProjectedByLabel is the
// operator's own: left alone. One WITH it but of another type (a passwordRef projection of the same
// Secret) is a conflict, named, never overwritten.
//
// A definition that no longer names a pull secret (or names another) is removed from the copies it
// used to use, so a changed reference does not leave the old copy held.
func ProjectPullSecret(ctx context.Context, hubDynamic, spokeDynamic dynamic.Interface, cdNamespace, cdName string, chart *compositiondefinitionsv1alpha1.ChartInfo) error {
	ns, name, ok := pullSecretRefOf(chart)
	if err := releaseStalePullSecrets(ctx, spokeDynamic, cdNamespace, cdName, ns, name, ok); err != nil {
		return err
	}
	if !ok {
		return nil
	}

	// A refusal means this definition may no longer hold a copy: one it holds from before (the opt-in
	// annotation was revoked, the Secret was retyped) is released with it, ref-counted as usual, so
	// revoking access removes what was already projected and not only what would be projected next.
	refuse := func(refusal error) error {
		if rerr := releasePullSecret(ctx, spokeDynamic, cdNamespace, cdName, ns, name); rerr != nil {
			return fmt.Errorf("%w; releasing the copy this definition already held also failed: %v", refusal, rerr)
		}
		return refusal
	}
	if r := pullsecret.PullSecretNamespace(ns, cdNamespace).IfOn(); r != nil {
		return refuse(r)
	}

	hub, err := hubDynamic.Resource(secretGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading pull secret %s/%s from the hub: %w", ns, name, err)
	}
	src := &corev1.Secret{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(hub.Object, src); err != nil {
		return fmt.Errorf("decoding pull secret %s/%s", ns, name)
	}
	if string(src.Type) != pullsecret.SecretType {
		return refuse(fmt.Errorf("pull secret %s/%s has type %q, want %q", ns, name, src.Type, pullsecret.SecretType))
	}
	if !pullsecret.AllowedIn(ns, cdNamespace, src.Annotations) {
		return refuse(fmt.Errorf("pull secret %s/%s is in another namespace than the CompositionDefinition (%s) and does not list it in the annotation %s: not projected",
			ns, name, cdNamespace, pullsecret.AllowedNamespacesAnnotation))
	}
	// Only the auths entry that serves the chart's registry travels: the Secret is the cluster's pull
	// secret and holds every registry's credential, and the target needs one.
	host, err := pullsecret.RegistryHost(chart.Url)
	if err != nil {
		return refuse(err)
	}
	only, err := pullsecret.OnlyHost(src, host)
	if err != nil {
		return refuse(err)
	}
	src.Data = map[string][]byte{corev1.DockerConfigJsonKey: only}

	// Created when absent, never modified when present (#768). No ownership label: the projection has
	// no hub id here and nothing deletes this namespace; the projected Secret carries its own labels.
	if err := ensureNamespace(ctx, spokeDynamic, ns, nil); err != nil {
		return fmt.Errorf("ensuring pull secret namespace %q on target: %w", ns, err)
	}

	forKey, forVal := projectedForLabel(cdNamespace, cdName)
	t := auditrec.Target{GVR: secretGVR, Kind: "Secret", Namespace: ns, Name: name, Namespaces: auditrec.LabelsFrom(spokeDynamic)}

	ctx, tries := auditrec.WithAttempts(ctx) // #1014: a conflict that is repeated is no failure record
	return tries.End(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live, err := spokeDynamic.Resource(secretGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			obj, err := projectedPullSecretObject(src, nil, nil, forKey, forVal, cdNamespace+"/"+cdName)
			if err != nil {
				return err
			}
			created, err := spokeDynamic.Resource(secretGVR).Namespace(ns).Create(ctx, obj, metav1.CreateOptions{})
			auditrec.RecordApply(ctx, auditrec.ActionSecretApply, t, objectclient.ApplyResult{Op: objectclient.ApplyCreated, After: created}, err)
			if err != nil {
				return fmt.Errorf("projecting pull secret %s/%s to target: %w", ns, name, err)
			}
			return nil
		case err != nil:
			return fmt.Errorf("reading pull secret %s/%s on target: %w", ns, name, err)
		}

		if live.GetLabels()[ProjectedByLabel] != ProjectedByValue {
			return nil // the operator's own Secret on the target: not ours to overwrite
		}
		if typ, _, _ := unstructured.NestedString(live.Object, "type"); typ != pullsecret.SecretType {
			return fmt.Errorf("the projected copy of %s/%s on the target is of type %q, from another credential form naming the same Secret: use one form per Secret", ns, name, typ)
		}
		want, err := projectedPullSecretObject(src, live.GetLabels(), live.GetAnnotations(), forKey, forVal, cdNamespace+"/"+cdName)
		if err != nil {
			return err
		}
		if sameProjection(live, want) {
			return nil // unchanged: no write
		}
		want.SetResourceVersion(live.GetResourceVersion())
		updated, err := spokeDynamic.Resource(secretGVR).Namespace(ns).Update(ctx, want, metav1.UpdateOptions{})
		auditrec.RecordUpdate(ctx, auditrec.ActionSecretApply, t, live, updated, err, true)
		if apierrors.IsConflict(err) {
			return err // retried against the fresh copy, so another definition's label is not lost
		}
		if err != nil {
			return fmt.Errorf("projecting pull secret %s/%s to target: %w", ns, name, err)
		}
		return nil
	}))
}

// projectedPullSecretObject is the copy: the hub Secret's type and data as is, its allowed-namespaces
// annotation (so the cdc on the target applies the same opt-in), and the labels: the projection
// markers, the labels of the live copy's other users, and this definition's.
func projectedPullSecretObject(src *corev1.Secret, liveLabels, liveAnnotations map[string]string, forKey, forVal, forID string) (*unstructured.Unstructured, error) {
	labels := forLabels(liveLabels)
	labels[ProjectedByLabel] = ProjectedByValue
	labels[ProjectedFromLabel] = labelValue(src.Namespace + "." + src.Name)
	labels[forKey] = forVal
	dst := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Namespace: src.Namespace, Name: src.Name, Labels: labels},
		Type:       src.Type,
		Data:       src.Data,
	}
	// Each definition's identity rides on the copy as an annotation under its label's key. A copy written
	// before the annotation existed gets it on the next projection pass (sameProjection sees it missing).
	dst.Annotations = forAnnotations(liveAnnotations)
	dst.Annotations[forKey] = forID
	if v, ok := src.Annotations[pullsecret.AllowedNamespacesAnnotation]; ok {
		dst.Annotations[pullsecret.AllowedNamespacesAnnotation] = v
	}
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(dst)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: raw}, nil
}

func sameProjection(live, want *unstructured.Unstructured) bool {
	cur, desired := &corev1.Secret{}, &corev1.Secret{}
	if runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, cur) != nil ||
		runtime.DefaultUnstructuredConverter.FromUnstructured(want.Object, desired) != nil {
		return false
	}
	if len(cur.Data) != len(desired.Data) {
		return false
	}
	for k, v := range desired.Data {
		if string(cur.Data[k]) != string(v) {
			return false
		}
	}
	for k, v := range desired.Labels {
		if cur.Labels[k] != v {
			return false
		}
	}
	for k, v := range forAnnotations(desired.Annotations) {
		if cur.Annotations[k] != v {
			return false
		}
	}
	return cur.Annotations[pullsecret.AllowedNamespacesAnnotation] == desired.Annotations[pullsecret.AllowedNamespacesAnnotation]
}

// releaseStalePullSecrets removes (cdNamespace/cdName) from every copy on the target except the one it
// currently names (keepNS/keepName when keep).
func releaseStalePullSecrets(ctx context.Context, spoke dynamic.Interface, cdNamespace, cdName, keepNS, keepName string, keep bool) error {
	key, _ := projectedForLabel(cdNamespace, cdName)
	list, err := spoke.Resource(secretGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: key})
	if err != nil {
		return fmt.Errorf("listing projected pull secrets on target: %w", err)
	}
	for i := range list.Items {
		it := &list.Items[i]
		if keep && it.GetNamespace() == keepNS && it.GetName() == keepName {
			continue
		}
		if err := releasePullSecret(ctx, spoke, cdNamespace, cdName, it.GetNamespace(), it.GetName()); err != nil {
			return err
		}
	}
	return nil
}

// DeleteProjectedPullSecret removes a definition from the copy it used when the definition goes away.
// The copy is deleted with its last user: no per-definition label left, and no other non-terminating
// shadow definition on the target naming it (a label lost to a conflicting write must not delete a
// Secret a definition still pulls with).
//
// "Could not determine" never deletes and is an error: an unreachable target fails the call, so the
// definition's teardown stays pending and is retried, not dropped.
func DeleteProjectedPullSecret(ctx context.Context, spokeDynamic dynamic.Interface, cdNamespace, cdName string, chart *compositiondefinitionsv1alpha1.ChartInfo) error {
	ns, name, ok := pullSecretRefOf(chart)
	if !ok {
		return releaseStalePullSecrets(ctx, spokeDynamic, cdNamespace, cdName, "", "", false)
	}
	if err := releasePullSecret(ctx, spokeDynamic, cdNamespace, cdName, ns, name); err != nil {
		return err
	}
	return releaseStalePullSecrets(ctx, spokeDynamic, cdNamespace, cdName, "", "", false)
}

// releasePullSecret takes (cdNamespace/cdName)'s label off ns/name and deletes the copy when that was
// the last user.
func releasePullSecret(ctx context.Context, spoke dynamic.Interface, cdNamespace, cdName, ns, name string) error {
	forKey, _ := projectedForLabel(cdNamespace, cdName)
	t := auditrec.Target{GVR: secretGVR, Kind: "Secret", Namespace: ns, Name: name, Namespaces: auditrec.LabelsFrom(spoke)}
	ctx, tries := auditrec.WithAttempts(ctx) // #1014: a conflict that is repeated is no failure record
	return tries.End(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live, err := spoke.Resource(secretGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading projected pull secret %s/%s on target: %w", ns, name, err)
		}
		if live.GetLabels()[ProjectedByLabel] != ProjectedByValue {
			return nil // the operator's own Secret: never ours to touch
		}
		labels := live.GetLabels()
		_, had := labels[forKey]
		annotations := live.GetAnnotations()
		if _, ok := annotations[forKey]; ok {
			had = true
			delete(annotations, forKey)
		}
		delete(labels, forKey)

		if len(forLabels(labels)) == 0 {
			used, err := namedByOtherShadow(ctx, spoke, cdNamespace, cdName, ns, name)
			if err != nil {
				return err
			}
			if !used {
				sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: live.GetUID()}}
				if _, err := uninstallRecorded(ctx, spoke, secretGVR, "Secret", auditrec.ActionSecretDelete, sec, kubecli.UninstallOptions{}); err != nil {
					return fmt.Errorf("deleting projected pull secret %s/%s on target: %w", ns, name, err)
				}
				return nil
			}
		}
		if !had {
			return nil
		}
		live.SetLabels(labels)
		live.SetAnnotations(annotations)
		updated, err := spoke.Resource(secretGVR).Namespace(ns).Update(ctx, live, metav1.UpdateOptions{})
		auditrec.RecordUpdate(ctx, auditrec.ActionSecretApply, t, nil, updated, err, true)
		if apierrors.IsConflict(err) {
			return err
		}
		if err != nil {
			return fmt.Errorf("releasing projected pull secret %s/%s on target: %w", ns, name, err)
		}
		return nil
	}))
}

// shadowsOnTarget lists the shadow CompositionDefinitions on the target. A missing CRD means there are
// none; any other failure is an error.
func shadowsOnTarget(ctx context.Context, spoke dynamic.Interface) ([]unstructured.Unstructured, error) {
	list, err := spoke.Resource(compositionDefinitionGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("listing shadow CompositionDefinitions on target: %w", err)
	}
	return list.Items, nil
}

func shadowCredentialSecret(it *unstructured.Unstructured) (ns, name string) {
	for _, form := range []string{"pullSecretRef", "passwordRef"} {
		n, _, _ := unstructured.NestedString(it.Object, "spec", "chart", "credentials", form, "name")
		s, _, _ := unstructured.NestedString(it.Object, "spec", "chart", "credentials", form, "namespace")
		if n != "" && s != "" {
			return s, n
		}
	}
	return "", ""
}

func namedByOtherShadow(ctx context.Context, spoke dynamic.Interface, cdNamespace, cdName, ns, name string) (bool, error) {
	items, err := shadowsOnTarget(ctx, spoke)
	if err != nil {
		return false, err
	}
	for i := range items {
		it := &items[i]
		if (it.GetNamespace() == cdNamespace && it.GetName() == cdName) || it.GetDeletionTimestamp() != nil {
			continue
		}
		if sns, sname := shadowCredentialSecret(it); sns == ns && sname == name && !shadowRefused(it, nil) {
			return true, nil
		}
	}
	return false, nil
}

// ProjectedCopy is one credential Secret core-provider projected onto a target, and who uses it.
// Never a value.
type ProjectedCopy struct {
	Namespace   string
	Name        string
	Definitions []DefinitionRef
}

// DefinitionRef names a CompositionDefinition.
type DefinitionRef struct{ Namespace, Name string }

func (d DefinitionRef) String() string { return d.Namespace + "." + d.Name }

func (c ProjectedCopy) String() string {
	if len(c.Definitions) == 0 {
		return c.Namespace + "/" + c.Name
	}
	defs := make([]string, len(c.Definitions))
	for i, d := range c.Definitions {
		defs[i] = d.String()
	}
	return fmt.Sprintf("%s/%s (used by %s)", c.Namespace, c.Name, strings.Join(defs, ", "))
}

// ListProjectedCopies lists the credential copies on a target: every Secret labelled ProjectedByLabel,
// whichever credential form put it there, with the definitions using it (the per-definition labels
// and the shadow definitions naming it). An error is returned for anything it could not read: an
// empty list must mean "no copies", never "could not look".
func ListProjectedCopies(ctx context.Context, spoke dynamic.Interface) ([]ProjectedCopy, error) {
	list, err := spoke.Resource(secretGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		LabelSelector: ProjectedByLabel + "=" + ProjectedByValue,
	})
	if err != nil {
		return nil, fmt.Errorf("listing projected credentials on target: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, nil
	}
	shadows, err := shadowsOnTarget(ctx, spoke)
	if err != nil {
		return nil, err
	}
	var out []ProjectedCopy
	for i := range list.Items {
		it := &list.Items[i]
		set := map[DefinitionRef]bool{}
		// The identity is read from the annotation ("<namespace>/<name>", no length limit). A label
		// value is a label value: hashed when long, so it cannot name the definition.
		for _, v := range forAnnotations(it.GetAnnotations()) {
			if ns, name, ok := strings.Cut(v, "/"); ok && ns != "" && name != "" {
				set[DefinitionRef{ns, name}] = true
			}
		}
		// A copy not yet migrated (label only): its short label values still name their definition; the
		// next projection pass writes the annotation. A hashed value cannot be read and is skipped.
		for k, v := range forLabels(it.GetLabels()) {
			if _, annotated := it.GetAnnotations()[k]; annotated {
				continue
			}
			if ns, name, ok := strings.Cut(v, "."); ok && ns != "" && name != "" && !strings.HasPrefix(v, "sha256-") {
				set[DefinitionRef{ns, name}] = true
			}
		}
		for j := range shadows {
			if sns, sname := shadowCredentialSecret(&shadows[j]); sns == it.GetNamespace() && sname == it.GetName() {
				set[DefinitionRef{shadows[j].GetNamespace(), shadows[j].GetName()}] = true
			}
		}
		defs := make([]DefinitionRef, 0, len(set))
		for d := range set {
			defs = append(defs, d)
		}
		sort.Slice(defs, func(a, b int) bool {
			if defs[a].Namespace != defs[b].Namespace {
				return defs[a].Namespace < defs[b].Namespace
			}
			return defs[a].Name < defs[b].Name
		})
		out = append(out, ProjectedCopy{Namespace: it.GetNamespace(), Name: it.GetName(), Definitions: defs})
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Namespace != out[b].Namespace {
			return out[a].Namespace < out[b].Namespace
		}
		return out[a].Name < out[b].Name
	})
	return out, nil
}
