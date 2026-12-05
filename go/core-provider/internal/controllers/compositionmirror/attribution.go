package compositionmirror

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/plumbing/labels"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Attribution: which remote CompositionDefinition a hub Composition belongs to (core-provider#795).
//
// Several definitions may generate one Kind in one namespace, and a CRD serves every instance at every
// version, so the Kind alone does not say whose an instance is. The owner labels
// (krateo.io/composition-definition-name / -namespace) do, but the cdc that writes them runs on the
// spoke, not on the hub, so a hub instance carries them only once the reflector has stamped them. The
// rule, one function used by mirroring and by teardown alike:
//
//	owner labels, both present        -> that definition (a recorded identity is never re-derived)
//	exactly one of the two present    -> unattributed (never overwrite or complete a label)
//	krateo.io/target annotation       -> the one definition of the Kind in the namespace whose
//	                                     spec.deploy.targetRef.name equals it; several: unattributed; none:
//	                                     the Kind's only definition if there is exactly one (its own
//	                                     per-instance fan-out), else unattributed
//	no annotation                     -> the Kind's only remote definition in the namespace; none or
//	                                     several: unattributed
//
// "The Kind" is the generated group and kind. The version is NOT part of it: the CRD of a (group, kind)
// is shared by every definition of it, whatever chart version each generates, and its instances are
// served at every version, so two definitions at different versions are still candidates for the same
// instance, and only the target tells them apart.
//
// A remote definition of the namespace whose Kind is not known yet (its status.apiVersion / status.kind
// is not written) is an UNKNOWN candidate, not an absent one (#822): it may turn out to generate this
// Kind, and the owner stamp is permanent, so while any exists no instance without recorded owner labels
// is attributed at all. "Could not determine" is "wait": the instance is unattributed this pass, reported
// like any unattributed one, mirrored nowhere, deleted by no teardown, and judged afresh on the next pass.
// Attributing is safe only when the decision would be the same whatever Kind the unknown definitions
// turn out to have; the one rule that guarantees it is to not attribute while there is one.
//
// An attributed instance is stamped with the owner labels once, and from then on the labels decide. An
// unattributed one is not mirrored to any spoke and not deleted by any teardown.

// kindID is a generated composition Kind: the unit a CRD is shared on.
type kindID struct{ group, kind string }

func kindOfDefinition(cd *compositiondefinitionsv1alpha1.CompositionDefinition) (kindID, bool) {
	if cd.Status.ApiVersion == "" || cd.Status.Kind == "" {
		return kindID{}, false
	}
	gv, err := schema.ParseGroupVersion(cd.Status.ApiVersion)
	if err != nil {
		return kindID{}, false
	}
	return kindID{group: gv.Group, kind: cd.Status.Kind}, true
}

// candidates is what attribution knows about the remote definitions of one namespace.
type candidates struct {
	// defs are the remote definitions that generate the Kind, sorted by name.
	defs []compositiondefinitionsv1alpha1.CompositionDefinition
	// unknown are the names of the remote definitions whose Kind cannot be determined yet (#822).
	unknown []string
}

// remoteDefinitionsOfKind lists the remote definitions in ns that generate k, sorted by name, and, apart,
// the remote definitions of ns whose Kind kindOfDefinition cannot determine: they are unknown candidates,
// not absent ones (#822). A definition being deleted is included: it still owns until it is gone.
func remoteDefinitionsOfKind(ctx context.Context, hub client.Client, ns string, k kindID) (candidates, error) {
	var list compositiondefinitionsv1alpha1.CompositionDefinitionList
	if err := hub.List(ctx, &list, client.InNamespace(ns)); err != nil {
		return candidates{}, fmt.Errorf("listing CompositionDefinitions in %s: %w", ns, err)
	}
	var out candidates
	for i := range list.Items {
		cd := &list.Items[i]
		if !clusterkube.IsRemote(cd.Spec.Deploy) {
			continue
		}
		got, ok := kindOfDefinition(cd)
		switch {
		case !ok:
			out.unknown = append(out.unknown, cd.Name)
		case got == k:
			out.defs = append(out.defs, *cd)
		}
	}
	sort.Slice(out.defs, func(i, j int) bool { return out.defs[i].Name < out.defs[j].Name })
	sort.Strings(out.unknown)
	return out, nil
}

// verdict is the answer of attribute.
type verdict struct {
	// owner is the owning definition when attributed.
	owner getters.DefinitionRef
	// attributed: the instance has an owner, recorded or derived.
	attributed bool
	// recorded: the owner came from the instance's own labels, so there is nothing to stamp.
	recorded bool
	// reportOn names the definitions that should say so when the instance is unattributed: the
	// candidates when several match, else every definition of the Kind.
	reportOn []string
	// waiting: unattributed only because a remote definition of the namespace has no Kind yet (#822).
	waiting bool
}

// attribute applies the rule above. c is what remoteDefinitionsOfKind returned for the instance's Kind in
// its namespace.
func attribute(inst *unstructured.Unstructured, c candidates) verdict {
	defs := c.defs
	all := make([]string, 0, len(defs))
	for i := range defs {
		all = append(all, defs[i].Name)
	}
	l := inst.GetLabels()
	n, ns := l[labels.CompositionDefinitionNameLabel], l[labels.CompositionDefinitionNamespaceLabel]
	switch {
	case n != "" && ns != "":
		return verdict{owner: getters.DefinitionRef{Name: n, Namespace: ns}, attributed: true, recorded: true}
	case n != "" || ns != "":
		return verdict{reportOn: all}
	}

	if len(c.unknown) > 0 {
		// #822: a definition whose Kind is not known yet may be the owner, so neither the target match nor
		// the single-definition fallback nor "the only definition" can be trusted: wait.
		return verdict{reportOn: all, waiting: true}
	}

	var matches []*compositiondefinitionsv1alpha1.CompositionDefinition
	if target := targetOf(inst, ""); target != "" {
		for i := range defs {
			if defs[i].Spec.Deploy.TargetRef.Name == target {
				matches = append(matches, &defs[i])
			}
		}
	} else {
		for i := range defs {
			matches = append(matches, &defs[i])
		}
	}
	if len(matches) == 0 && targetOf(inst, "") != "" && len(defs) == 1 {
		// One definition of the Kind: an annotation naming another KubernetesTarget is that definition's
		// own fan-out (design section 5.1), not a different owner. Nothing else could own it.
		matches = append(matches, &defs[0])
	}
	if len(matches) == 1 {
		return verdict{owner: getters.DefinitionRef{Name: matches[0].Name, Namespace: matches[0].Namespace}, attributed: true}
	}
	if len(matches) > 1 {
		names := make([]string, 0, len(matches))
		for _, m := range matches {
			names = append(names, m.Name)
		}
		return verdict{reportOn: names}
	}
	return verdict{reportOn: all}
}

func (v verdict) ownedBy(owner getters.DefinitionRef) bool { return v.attributed && v.owner == owner }

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// stampOwner writes the owner labels onto a hub instance attributed to owner, once: a merge patch of the
// two labels (and the resourceVersion that was read, so it applies only to the object judged), through
// the endpoint of the instance's own version label, because the apiserver prunes a write against the
// REQUEST version's schema, metadata-only patches included (#188; the same reason adoption writes at the
// instance's version). The version admission policy re-stamps krateo.io/composition-version from the
// request version, which is the version the instance already carries, so it changes nothing.
// A conflict is not an error: the instance is judged afresh next pass.
func (r *Reconciler) stampOwner(ctx context.Context, gvr schema.GroupVersionResource, inst *unstructured.Unstructured, owner getters.DefinitionRef) error {
	meta := map[string]any{"labels": map[string]string{
		labels.CompositionDefinitionNameLabel:      owner.Name,
		labels.CompositionDefinitionNamespaceLabel: owner.Namespace,
	}}
	if rv := inst.GetResourceVersion(); rv != "" {
		meta["resourceVersion"] = rv
	}
	patch, err := json.Marshal(map[string]any{"metadata": meta})
	if err != nil {
		return err
	}
	at := gvr
	if v := inst.GetLabels()[labels.CompositionVersionLabel]; v != "" {
		at.Version = v
	}
	out, err := r.hubDynamic.Resource(at).Namespace(inst.GetNamespace()).Patch(ctx, inst.GetName(), types.MergePatchType, patch, metav1.PatchOptions{})
	// core-provider#795: composition.owner.stamp, verb update.
	auditrec.RecordUpdate(ctx, auditrec.ActionCompositionOwnerStamp,
		auditrec.Target{GVR: at, Kind: inst.GetKind(), Namespace: inst.GetNamespace(), Name: inst.GetName(), Namespaces: auditrec.LabelsFrom(r.hubDynamic)},
		inst.DeepCopy(), out, err, false)
	if err != nil {
		return err
	}
	r.log.Info("compositionmirror: stamped the owner of a hub composition",
		"composition", inst.GetNamespace()+"/"+inst.GetName(), "owner", owner.Namespace+"/"+owner.Name)
	l := inst.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	l[labels.CompositionDefinitionNameLabel] = owner.Name
	l[labels.CompositionDefinitionNamespaceLabel] = owner.Namespace
	inst.SetLabels(l)
	return nil
}

// claimer returns the reflectInstances filter for cd: it claims the hub instances owned by cd, stamping
// the owner labels on those attributed but not yet labelled, and refuses everything else. The names of
// instances nobody owns and that cd should report are appended to unattributed, by cause.
func (r *Reconciler) claimer(cd *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource, defs candidates, unattributed *notAttributed) func(context.Context, *unstructured.Unstructured) bool {
	me := getters.DefinitionRef{Name: cd.Name, Namespace: cd.Namespace}
	return func(ctx context.Context, inst *unstructured.Unstructured) bool {
		v := attribute(inst, defs)
		if !v.attributed {
			if contains(v.reportOn, cd.Name) {
				if v.waiting {
					unattributed.waiting = append(unattributed.waiting, inst.GetName())
				} else {
					unattributed.other = append(unattributed.other, inst.GetName())
				}
			}
			return false
		}
		if v.owner != me {
			return false
		}
		if !v.recorded {
			if err := r.stampOwner(ctx, gvr, inst, me); err != nil {
				// The attribution is deterministic, so the instance is still ours to mirror this pass;
				// the stamp is retried on the next one.
				r.log.Info("compositionmirror: stamping the owner failed, retrying next pass",
					"composition", inst.GetNamespace()+"/"+inst.GetName(), "error", err)
			}
		}
		return true
	}
}

// notAttributed collects, per cause, the instances a definition should report as unattributed (#795, #822).
type notAttributed struct {
	// other: several definitions match, none does, or the instance is half-labelled.
	other []string
	// waiting: a remote definition of the namespace has no Kind yet, so the owner cannot be determined.
	waiting []string
}

// reportUnattributed says, on the log (Warning, with the names) and as an Event on the definition, which
// hub instances nobody owns: they are neither mirrored nor deleted (#795). Each instance is listed under
// its own cause: unknown names the definitions with no Kind yet (#822), so an operator can find them.
func (r *Reconciler) reportUnattributed(cd *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource, n notAttributed, unknown []string) {
	if len(n.other) > 0 {
		names := n.other
		sort.Strings(names)
		list := strings.Join(names, ", ")
		r.log.Warn("compositionmirror: hub compositions with no attributable owner are neither mirrored nor deleted",
			"cd", cd.Namespace+"/"+cd.Name, "gvr", gvr.String(), "count", len(names), "names", strings.Join(names, ","))
		if r.rec != nil {
			r.rec.Eventf(cd, corev1.EventTypeWarning, reasonCompositionsKept,
				"%d hub composition(s) of %s in %s have no attributable owner and are neither mirrored nor deleted: several definitions of this Kind match them, or none does (%s)",
				len(names), gvr.Resource, cd.Namespace, list)
		}
	}
	if len(n.waiting) > 0 {
		names := n.waiting
		sort.Strings(names)
		list := strings.Join(names, ", ")
		qualified := make([]string, 0, len(unknown))
		for _, u := range unknown {
			qualified = append(qualified, cd.Namespace+"/"+u)
		}
		r.log.Warn("compositionmirror: hub compositions are not attributed while a remote definition has no Kind yet",
			"cd", cd.Namespace+"/"+cd.Name, "gvr", gvr.String(), "count", len(names), "names", strings.Join(names, ","),
			"unknownDefinitions", strings.Join(qualified, ","))
		if r.rec != nil {
			r.rec.Eventf(cd, corev1.EventTypeWarning, reasonCompositionsKept,
				"%d hub composition(s) of %s in %s are not attributed, waiting: remote definition(s) %s have no status.kind yet, so the owner cannot be determined; they are neither mirrored nor deleted (%s)",
				len(names), gvr.Resource, cd.Namespace, strings.Join(qualified, ", "), list)
		}
	}
}

// ownership is what a teardown needs to tell this definition's instances from the rest.
type ownership struct {
	owner getters.DefinitionRef
	// versions are the composition-version labels this definition generated: the current one and every
	// version on its status. A labelled instance of this definition at any other version is not
	// attributed to it by its own recorded identity alone and is kept.
	versions []string
	// defs are the remote definitions of the Kind in the namespace, and the unknown ones, for attributing
	// unlabelled instances.
	defs candidates
}

func ownershipOf(cd *compositiondefinitionsv1alpha1.CompositionDefinition, current string, defs candidates) ownership {
	seen := map[string]struct{}{current: {}}
	versions := []string{current}
	for _, vi := range cd.Status.Managed.VersionInfo {
		if vi.Version == "" {
			continue
		}
		if _, ok := seen[vi.Version]; ok {
			continue
		}
		seen[vi.Version] = struct{}{}
		versions = append(versions, vi.Version)
	}
	return ownership{owner: getters.DefinitionRef{Name: cd.Name, Namespace: cd.Namespace}, versions: versions, defs: defs}
}

// OwnsSpokeInstance returns the predicate that says which instances of gvr on a spoke are cd's to remove
// when cd is deleted while another definition of the same Kind shares that spoke (#802). It is the rule
// the reflector's own teardown applies to cd's mirrors (ownsMirror): an instance that mirrors one of the
// hub compositions cd owns (by name), or that carries cd's owner labels. The owned hub compositions are
// selected by teardownInstances, the rule #795 gave the hub teardown, so the hub and the spoke cannot
// disagree about whose an instance is. An instance neither names cd nor is mirrored from cd's is another
// definition's, or its owner cannot be told, and stays.
//
// An error (the hub cannot be listed) is returned, never an empty predicate: an empty one would say
// nothing is owned, and the caller would then keep everything or, worse, be tempted to take everything.
func OwnsSpokeInstance(ctx context.Context, hub client.Client, hubDyn dynamic.Interface, cd *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource, gk schema.GroupKind) (func(*unstructured.Unstructured) bool, error) {
	defs, err := remoteDefinitionsOfKind(ctx, hub, cd.Namespace, kindID{group: gk.Group, kind: gk.Kind})
	if err != nil {
		return nil, err
	}
	own := ownershipOf(cd, gvr.Version, defs)
	set, err := teardownInstances(ctx, hubDyn, gvr, cd.Namespace, own)
	if err != nil {
		return nil, err
	}
	names := make(map[string]struct{}, len(set.owned))
	for i := range set.owned {
		names[set.owned[i].GetName()] = struct{}{}
	}
	return ownsMirror(own.owner, names), nil
}
