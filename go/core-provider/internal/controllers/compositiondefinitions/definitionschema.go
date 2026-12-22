package compositiondefinitions

import (
	"context"
	"fmt"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// EVERY DEFINITION PUBLISHES ITS SCHEMA IN ITS OWN NAMESPACE (Diego, 2026-11-16: "every CD's
// namespace"). #542 moved the ConfigMap Deploy writes into the definition's namespace, but only an
// OWNER runs Deploy. A follower, a definition whose Kind+version's controller another definition
// owns, published nothing in its own namespace, so a tenant reading it found no schema and the portal
// drew no form. A follower now writes its own copy (Update), reports it missing or stale (Observe),
// and a definition handing its controller over on delete removes its copy unless another definition
// in the same namespace publishes the same object.

// publishOwnSchema writes cr's own copy of gvr's schema, on the hub.
func (e *external) publishOwnSchema(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource, specSchemaBytes []byte) error {
	return deploy.ApplyDefinitionSchemaConfigMap(ctx, e.mgmtDynamic, gvr, cr.Namespace, JSONSchemaTemplateConfigmapPath, specSchemaBytes)
}

// ownSchemaCurrent reports whether cr's own copy exists with exactly this schema, and if not, why.
func (e *external) ownSchemaCurrent(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource, specSchemaBytes []byte) (bool, string, error) {
	return deploy.DefinitionSchemaConfigMapCurrent(ctx, e.mgmtDynamic, gvr, cr.Namespace, JSONSchemaTemplateConfigmapPath, specSchemaBytes)
}

// schemaSharer returns another live definition in cr's namespace that targets gvk, by status or by
// spec (targetsVersion), or nil. Such a definition publishes the SAME ConfigMap, same namespace and
// same derived name, so it is that one's too.
func schemaSharer(cr *compositiondefinitionsv1alpha1.CompositionDefinition, cds []compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, chart chartRef) *compositiondefinitionsv1alpha1.CompositionDefinition {
	for i := range cds {
		cd := &cds[i]
		if cd.Namespace != cr.Namespace || cd.Name == cr.Name || cd.GetDeletionTimestamp() != nil {
			continue
		}
		if targetsVersion(cd, gvk, chart) {
			return cd
		}
	}
	return nil
}

// ownSchemaSharer is schemaSharer over the live definitions in cr's namespace. A failed list is an
// error: "could not determine" is never "no one else uses it".
func (e *external) ownSchemaSharer(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind) (*compositiondefinitionsv1alpha1.CompositionDefinition, error) {
	var all compositiondefinitionsv1alpha1.CompositionDefinitionList
	if err := e.mgmt.List(ctx, &all, client.InNamespace(cr.Namespace)); err != nil {
		return nil, fmt.Errorf("error listing CompositionDefinitions in %s: %w", cr.Namespace, err)
	}
	return schemaSharer(cr, all.Items, gvk, chartRefOf(cr.Spec.Chart)), nil
}

// WHO PUBLISHES THE SCHEMA IN A NAMESPACE (#991). Definitions of one Kind and version in one namespace share
// ONE ConfigMap, and the schema the API server validates against is the CRD's, which comes from the owner's
// chart. So the ConfigMap carries the schema of the definition that publishes in that namespace, chosen by a
// rule every definition computes the same way from the objects alone:
//
//   - the definition that is not a follower (the owner, or a remote definition, which neither owns nor
//     follows), the oldest if there are several;
//   - otherwise, the oldest follower: followers whose owner is in another namespace keep publishing their own
//     copy there, as before, and two of them in one namespace do not fight over it.
//
// A follower in the owner's namespace therefore neither writes a differing schema nor reports itself out
// of date because of it, and the owner compares the content too (it only checked the object was there), so
// a ConfigMap that already holds the wrong schema is put right by the next pass after an upgrade.

// publishesSchema reports whether cr publishes the schema ConfigMap of its namespace for gvk, given the
// definitions cds of that namespace. follower is cr's role in THIS pass (cr.Status.Owner may still name a
// previous owner); every other definition's role is the one its status records.
func publishesSchema(cr *compositiondefinitionsv1alpha1.CompositionDefinition, follower bool, cds []compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind) bool {
	chart := chartRefOf(cr.Spec.Chart)
	best, bestFollower := cr, follower
	for i := range cds {
		cd := &cds[i]
		if cd.Namespace != cr.Namespace || cd.Name == cr.Name || cd.GetDeletionTimestamp() != nil || !targetsVersion(cd, gvk, chart) {
			continue
		}
		f := cd.Status.Owner != nil
		if f == bestFollower && olderDefinition(cd, best) || bestFollower && !f {
			best, bestFollower = cd, f
		}
	}
	return best == cr
}

// publishes is publishesSchema over the live definitions in cr's namespace. A failed list is an error:
// "could not determine" is never "I publish" nor "someone else does".
func (e *external) publishes(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, follower bool, gvk schema.GroupVersionKind) (bool, error) {
	var all compositiondefinitionsv1alpha1.CompositionDefinitionList
	if err := e.mgmt.List(ctx, &all, client.InNamespace(cr.Namespace)); err != nil {
		return false, fmt.Errorf("error listing CompositionDefinitions in %s: %w", cr.Namespace, err)
	}
	return publishesSchema(cr, follower, all.Items, gvk), nil
}

// publishSchemaIfMine is a follower's Update step: it writes cr's copy of the schema only when cr is the
// one that publishes it in its namespace.
func (e *external) publishSchemaIfMine(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, specSchemaBytes []byte) error {
	mine, err := e.publishes(ctx, cr, true, gvk)
	if err != nil || !mine {
		return err
	}
	return e.publishOwnSchema(ctx, cr, gvr, specSchemaBytes)
}

// schemaCurrentForPublisher is Observe's question about the schema ConfigMap: current when cr is not the one
// that publishes it (nothing of cr's to keep current), else whether it holds exactly cr's schema.
func (e *external) schemaCurrentForPublisher(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, follower bool, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, specSchemaBytes []byte) (bool, string, error) {
	mine, err := e.publishes(ctx, cr, follower, gvk)
	if err != nil || !mine {
		return true, "", err
	}
	return e.ownSchemaCurrent(ctx, cr, gvr, specSchemaBytes)
}

// removeOwnSchema removes cr's own copy on a delete that hands the controller over, a path that
// returns before Undeploy and so used to leave the copy behind. A failed list removes nothing and
// is returned, so the delete retries.
func (e *external) removeOwnSchema(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, log logging.Logger) error {
	sharer, err := e.ownSchemaSharer(ctx, cr, gvk)
	if err != nil {
		return fmt.Errorf("before removing the JSON schema ConfigMap: %w", err)
	}
	if sharer != nil {
		log.Debug("Keeping the JSON schema ConfigMap: another definition in the namespace publishes it",
			"gvr", gvr.String(), "namespace", cr.Namespace, "by", sharer.Name)
		return nil
	}
	return deploy.RemoveDefinitionSchemaConfigMap(ctx, e.mgmtDynamic, gvr, cr.Namespace)
}

// ownSchemaRemains reports whether cr's own copy still exists with nobody else in the namespace
// publishing it, i.e. whether removeOwnSchema still has something to do. handedOver asks it, so a
// definition being deleted is not reported gone (and Delete skipped) while its copy is left behind:
// the rehome integration test caught exactly that, the finalizer dropping with the copy in place.
// It is the same predicate removeOwnSchema acts on, so once Delete has run it answers false.
func (e *external) ownSchemaRemains(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource) (bool, error) {
	exists, err := deploy.DefinitionSchemaConfigMapExists(ctx, e.mgmtDynamic, gvr, cr.Namespace)
	if err != nil || !exists {
		return exists, err
	}
	sharer, err := e.ownSchemaSharer(ctx, cr, gvk)
	if err != nil {
		return false, err
	}
	return sharer == nil, nil
}
