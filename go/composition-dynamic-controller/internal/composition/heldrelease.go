package composition

import (
	"context"
	"errors"
	"fmt"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// deleteBesideHeldRelease ends the deletion of a composition whose release name another composition holds
// (#1102). It was never let install, so there is nothing to tear down, and refusing would keep its finalizer
// for as long as the other one lives. The other one's release is not touched.
//
// refused is what stopped the teardown. It is returned as it is when it is any other error, or when this
// composition records something of its own: what that is cannot be told from the release at hand.
func (h *handler) deleteBesideHeldRelease(ctx context.Context, mg *unstructured.Unstructured, refused error, log logging.Logger) error {
	if !errors.Is(refused, ErrReleaseNameTaken) {
		return refused
	}
	children, err := recordedChildren(mg)
	if err != nil {
		return err
	}
	jobs, err := pendingHookJobs(mg)
	if err != nil {
		return err
	}
	if len(children) > 0 || len(jobs) > 0 {
		return refused
	}
	// Create writes the derived RBAC before it reads the release, so a refused composition can own some.
	dyn, err := dynamic.NewForConfig(h.kubeconfig)
	if err != nil {
		return fmt.Errorf("creating dynamic client: %w", err)
	}
	if err := h.releaseOwnedRBAC(ctx, mg, dyn); err != nil {
		return err
	}
	log.Info("Nothing to uninstall: another composition holds the release name", "why", refused.Error())
	h.eventRecorder.Event(mg, event.Normal(reasonDeleted, "Delete",
		"Nothing to uninstall, this composition never installed anything: "+refused.Error()))
	return nil
}
