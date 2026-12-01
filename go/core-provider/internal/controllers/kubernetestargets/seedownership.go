package kubernetestargets

import (
	"context"
	"sort"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/targetreason"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ownershipUnknown records that the scan could not run. The message names the step and the error, which
// is an API error and carries no object content.
func (r *Reconciler) ownershipUnknown(kt *compositiondefinitionsv1alpha1.KubernetesTarget, step string, err error) {
	msg := step
	if err != nil {
		msg = step + ": " + err.Error()
	}
	r.log.Info("SeedOwnership could not be assessed", "target", kt.Name, "detail", msg)
	kt.Status.SetConditions(targetreason.SeedOwnershipUnknown.Condition(msg))
}

// maxListedUnowned caps how many objects the SeedOwnership message names.
const maxListedUnowned = 20

// recordSeedOwnership writes the SeedOwnership condition (#766): whether every object the remote seed
// would write on this target is absent or seeded by this hub. It lists what is not, by kind and
// namespace/name, and logs the same. A target no definition deploys to has nothing seeded, so it is
// SeedObjectsOwned. A scan that cannot run is SeedOwnershipUnknown, never the previous verdict: a
// stale False or True would report what was recorded, not what is on the target.
func (r *Reconciler) recordSeedOwnership(ctx context.Context, kt *compositiondefinitionsv1alpha1.KubernetesTarget, spoke dynamic.Interface, hubID string) {
	list := &compositiondefinitionsv1alpha1.CompositionDefinitionList{}
	if err := r.client.List(ctx, list, client.InNamespace(kt.Namespace)); err != nil {
		r.ownershipUnknown(kt, "cannot list the definitions using the target", err)
		// The same list fails in record, which then returns before it writes status: persist the verdict
		// here, or the earlier one stands.
		if uerr := r.client.Status().Update(ctx, kt); uerr != nil {
			r.log.Info("cannot persist SeedOwnership", "target", kt.Name, "error", uerr.Error())
		}
		return
	}
	var shadows []types.NamespacedName
	for i := range list.Items {
		if targetOf(&list.Items[i]) == kt.Name {
			shadows = append(shadows, types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name})
		}
	}
	if len(shadows) == 0 {
		kt.Status.SetConditions(targetreason.SeedObjectsOwned.Condition("no definition deploys to this target, so nothing is seeded on it"))
		return
	}
	sort.Slice(shadows, func(i, j int) bool { return shadows[i].String() < shadows[j].String() })

	var coords deploy.ChartInspectorCoords
	if r.inspector != nil {
		c, err := r.inspector()
		if err != nil {
			r.ownershipUnknown(kt, "cannot resolve where the chart-inspector lives", err)
			return
		}
		coords = c
	}
	unowned, err := deploy.UnownedSeedObjects(ctx, spoke, hubID, coords, shadows)
	if err != nil {
		r.ownershipUnknown(kt, "cannot read the target's seeded objects", err)
		return
	}
	if len(unowned) == 0 {
		kt.Status.SetConditions(targetreason.SeedObjectsOwned.Condition(""))
		return
	}
	msg := "not seeded by this hub, left as they are: " + deploy.DescribeUnowned(unowned, maxListedUnowned) +
		"; to adopt one you know is a seed of this hub: kubectl label <kind> <name> [-n <namespace>] " + deploy.SeededByHubLabel + "=<hub kube-system UID>"
	for _, o := range unowned {
		r.log.Info("object on the target is not seeded by this hub", "target", kt.Name, "kind", o.Kind, "namespace", o.Namespace, "name", o.Name)
	}
	kt.Status.SetConditions(targetreason.SeedObjectsNotOwned.Condition(msg))
}
