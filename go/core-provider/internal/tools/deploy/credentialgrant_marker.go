package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	contexttools "github.com/krateo-platformops/core-provider/internal/tools/context"
	kubecli "github.com/krateo-platformops/core-provider/internal/tools/kube"
	"github.com/krateo-platformops/core-provider/internal/tools/objects"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
)

// CredentialGrantForPrefix prefixes the per-definition marker on the credentials Role (#778). The Role is
// named per Kind+version, so several definitions may share one; each carries its own label
// (CredentialGrantForPrefix + a digest of its namespace/name, valued with the identity as a label value)
// and annotation (the same key, valued "<namespace>/<name>", which has no length limit). A reconcile lists
// the Roles carrying THIS definition's key and compares them with the spec: a Role it was marked on but
// the spec no longer names is a grant the definition has dropped or moved. The Role's own namespace and
// resourceNames say which Secret it was for, so the marker records only who.
const CredentialGrantForPrefix = "credentialgrant.core.krateo.io/for-"

func credentialGrantMarker(cdNamespace, cdName string) (key, labelVal, id string) {
	sum := sha256.Sum256([]byte(cdNamespace + "/" + cdName))
	return CredentialGrantForPrefix + hex.EncodeToString(sum[:])[:16], labelValue(cdNamespace + "." + cdName), cdNamespace + "/" + cdName
}

func markerKeys(m map[string]string) []string {
	var out []string
	for k := range m {
		if strings.HasPrefix(k, CredentialGrantForPrefix) {
			out = append(out, k)
		}
	}
	return out
}

// markGrant puts this definition's marker on the rendered Role. It reads nothing: the other definitions'
// markers are carried by keepOtherGrantMarkers, from the very version the write replaces. A definition
// without an identity marks nothing.
func markGrant(role *rbacv1.Role, cdNamespace, cdName string) {
	if cdName == "" {
		return
	}
	labels, annotations := map[string]string{}, map[string]string{}
	for k, v := range role.Labels {
		labels[k] = v
	}
	for k, v := range role.Annotations {
		annotations[k] = v
	}
	key, val, id := credentialGrantMarker(cdNamespace, cdName)
	labels[key], annotations[key] = val, id
	role.SetLabels(labels)
	role.SetAnnotations(annotations)
}

// keepOtherGrantMarkers is objectclient.ApplyOptions.FromCurrent for the credentials Role: it copies every
// marker the CURRENT Role carries onto the Role about to replace it. objectclient reads the Role, calls
// this, and Updates with that read's resourceVersion; a concurrent write answers 409, and the next attempt
// re-reads and calls this again, so a sibling's marker written in between is carried, never erased. That
// is optimistic concurrency without a second read: the markers and the resourceVersion come from one read.
func keepOtherGrantMarkers(current, desired *unstructured.Unstructured) error {
	labels, annotations := desired.GetLabels(), desired.GetAnnotations()
	if labels == nil {
		labels = map[string]string{}
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	for _, k := range markerKeys(current.GetLabels()) {
		if _, mine := labels[k]; !mine {
			labels[k] = current.GetLabels()[k]
		}
	}
	for _, k := range markerKeys(current.GetAnnotations()) {
		if _, mine := annotations[k]; !mine {
			annotations[k] = current.GetAnnotations()[k]
		}
	}
	desired.SetLabels(labels)
	desired.SetAnnotations(annotations)
	return nil
}

// grantMarkedFor is "this live Role carries this definition's marker" (hashed by Lookup: an unmarked
// legacy grant is drift, so the next Update marks it).
func grantMarkedFor(role *rbacv1.Role, cdNamespace, cdName string) bool {
	if cdName == "" {
		return false
	}
	key, _, _ := credentialGrantMarker(cdNamespace, cdName)
	_, ok := role.Labels[key]
	return ok
}

type markedGrantAction int

const (
	// dropMarker: another reference remains, so only this definition's marker comes off.
	dropMarker markedGrantAction = iota
	// deleteGrant: no reference remains; the RoleBinding and Role go.
	deleteGrant
)

type markedGrant struct {
	role   rbacv1.Role
	action markedGrantAction
}

// planMarkedGrantRevocations lists the grants this definition marked and the spec no longer names. The Role
// name for this Kind+version is rendered from base; credNS/hasCred is the spec's current credential namespace.
//
// Only a Role of THIS Kind+version's name is considered (another name is another version's grant, whose
// siblings this definition's sibling answer does not describe), and not one in the current credential
// namespace (the same object Deploy is about to overwrite with the current Secret). Unmarked Roles are
// never listed: a grant that predates the marker is left alone until its definition reconciles and marks
// it (Deploy marks every grant it applies, and Lookup hashes a missing marker as drift). A Role that does
// not grant exactly one Secret is not read as a grant this definition made. Another definition's marker
// on it keeps it (only this one's is dropped); with none left the sibling answer (#777's) decides, and an
// error or nil answer plans nothing. A failed list also plans nothing.
func planMarkedGrantRevocations(ctx context.Context, opts DeployOptions, base types.NamespacedName, credNS string, hasCred bool) ([]markedGrant, error) {
	if opts.DefinitionName == "" {
		return nil, nil
	}
	// The Role's name, from the template that names it (per Kind+version).
	var tmpl rbacv1.Role
	if err := objects.CreateK8sObject(&tmpl, opts.GVR, getCDCrbacNN(types.NamespacedName{Namespace: credNS, Name: base.Name}),
		filepath.Join(opts.RBACFolderPath, "secret-role.yaml"), secretRoleValues("-")...); err != nil {
		return nil, fmt.Errorf("rendering the credentials role name: %w", err)
	}
	roleName := tmpl.Name
	key, _, _ := credentialGrantMarker(opts.Namespace, opts.DefinitionName)
	list, err := opts.DynClient.Resource(roleGVR).List(ctx, metav1.ListOptions{LabelSelector: key})
	if err != nil {
		deferCleanup(ctx, opts, "listing the Roles marked for this definition", err)
		return nil, nil
	}
	var out []markedGrant
	for i := range list.Items {
		var role rbacv1.Role
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(list.Items[i].Object, &role); err != nil {
			continue
		}
		if _, mine := role.Labels[key]; !mine || role.Name != roleName || (hasCred && role.Namespace == credNS) {
			continue
		}
		if len(role.Rules) != 1 || len(role.Rules[0].ResourceNames) != 1 {
			continue
		}
		others := false
		for _, k := range markerKeys(role.Labels) {
			if k != key {
				others = true
			}
		}
		if others {
			out = append(out, markedGrant{role: role, action: dropMarker})
			continue
		}
		if opts.CredentialGrantNeededElsewhere == nil {
			continue
		}
		needed, err := opts.CredentialGrantNeededElsewhere(ctx, role.Namespace, role.Rules[0].ResourceNames[0])
		if err != nil {
			deferCleanup(ctx, opts, "asking whether another definition needs the grant on "+role.Namespace+"/"+role.Rules[0].ResourceNames[0], err)
			continue
		}
		if needed {
			out = append(out, markedGrant{role: role, action: dropMarker})
		} else {
			out = append(out, markedGrant{role: role, action: deleteGrant})
		}
	}
	return out, nil
}

// deferCleanup reports that a dropped grant's cleanup was skipped because something could not be determined.
// It is not silent: a failure that persists leaves a stale grant in place, so it is a Warning in the log and
// a Warning Event on the definition (opts.CredentialGrantCleanupDeferred), repeated on every pass that hits it.
func deferCleanup(ctx context.Context, opts DeployOptions, step string, err error) {
	contexttools.LoggerFromCtx(ctx, logging.NewNopLogger()).Warn("Deferring the cleanup of a dropped credentials grant: "+step+" failed; nothing is deleted",
		"error", err.Error())
	if opts.CredentialGrantCleanupDeferred != nil {
		opts.CredentialGrantCleanupDeferred(step, err)
	}
}

// revokeMarkedGrants performs the plan: the RoleBinding then the Role for a deleteGrant, this definition's
// marker off the Role for a dropMarker.
func revokeMarkedGrants(ctx context.Context, opts DeployOptions, plan []markedGrant) error {
	for _, g := range plan {
		switch g.action {
		case deleteGrant:
			// The Role first, with the version the plan read: a marker a sibling added since makes this a 409
			// (the next reconcile re-plans) and the sibling's RoleBinding is still there. A binding left behind
			// by a failure after the Role is gone grants nothing.
			role := g.role
			rv := role.ResourceVersion
			if _, err := uninstallRecorded(ctx, opts.DynClient, roleGVR, "Role", auditrec.ActionRBACDelete, &role, kubecli.UninstallOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &rv}}); err != nil {
				return fmt.Errorf("removing the dropped credentials Role: %w", err)
			}
			live := rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: g.role.Name, Namespace: g.role.Namespace}}
			switch err := kubecli.Get(ctx, opts.DynClient, roleBindingGVR, &live); {
			case err == nil:
				if _, err := uninstallRecorded(ctx, opts.DynClient, roleBindingGVR, "RoleBinding", auditrec.ActionRBACDelete, &live, kubecli.UninstallOptions{}); err != nil {
					return fmt.Errorf("removing the dropped credentials RoleBinding: %w", err)
				}
			case !apierrors.IsNotFound(err):
				return fmt.Errorf("reading the dropped credentials rolebinding: %w", err)
			}
		case dropMarker:
			if err := dropGrantMarker(ctx, opts.DynClient, g.role.Namespace, g.role.Name, opts.Namespace, opts.DefinitionName); err != nil {
				return err
			}
		}
	}
	return nil
}

// dropGrantMarker takes (cdNamespace/cdName)'s marker off the Role, leaving every other definition's.
func dropGrantMarker(ctx context.Context, dyn dynamic.Interface, ns, name, cdNamespace, cdName string) error {
	if cdName == "" {
		return nil
	}
	key, _, _ := credentialGrantMarker(cdNamespace, cdName)
	ctx, tries := auditrec.WithAttempts(ctx) // #1014: a conflict that is repeated is no failure record
	defer tries.End()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		tries.Begin()
		live, err := dyn.Resource(roleGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading the credentials role to drop a marker: %w", err)
		}
		labels, annotations := live.GetLabels(), live.GetAnnotations()
		_, hadL := labels[key]
		_, hadA := annotations[key]
		if !hadL && !hadA {
			return nil
		}
		delete(labels, key)
		delete(annotations, key)
		live.SetLabels(labels)
		live.SetAnnotations(annotations)
		updated, err := dyn.Resource(roleGVR).Namespace(ns).Update(ctx, live, metav1.UpdateOptions{})
		auditrec.RecordUpdate(ctx, auditrec.ActionRBACApply, auditrec.Target{GVR: roleGVR, Kind: "Role", Namespace: ns, Name: name, Namespaces: auditrec.LabelsFrom(dyn)}, nil, updated, err, true)
		if apierrors.IsConflict(err) {
			return err
		}
		if err != nil {
			return fmt.Errorf("dropping this definition's marker from the credentials role: %w", err)
		}
		return nil
	})
}
