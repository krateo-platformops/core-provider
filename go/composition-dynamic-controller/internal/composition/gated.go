package composition

import (
	"context"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/writegate"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// gatedHandler is the handler of a process that has a writegate.Gate: a pass begins only while the Gate is open,
// and the Gate knows until when it runs. Everything else is the handler's, the optional interfaces the runtime asks
// for included.
type gatedHandler struct {
	*handler
	gate *writegate.Gate
}

func (g *gatedHandler) Observe(ctx context.Context, mg *unstructured.Unstructured) (controller.ExternalObservation, error) {
	leave, err := g.gate.Enter()
	if err != nil {
		return controller.ExternalObservation{}, err
	}
	defer leave()
	return g.handler.Observe(ctx, mg)
}

func (g *gatedHandler) Create(ctx context.Context, mg *unstructured.Unstructured) error {
	leave, err := g.gate.Enter()
	if err != nil {
		return controller.CreateNotCommitted(err)
	}
	defer leave()
	return g.handler.Create(ctx, mg)
}

func (g *gatedHandler) CreateWithResult(ctx context.Context, mg *unstructured.Unstructured) (controller.CreateResult, error) {
	leave, err := g.gate.Enter()
	if err != nil {
		return controller.CreateResult{Requested: true}, controller.CreateNotCommitted(err)
	}
	defer leave()
	return g.handler.CreateWithResult(ctx, mg)
}

func (g *gatedHandler) Update(ctx context.Context, mg *unstructured.Unstructured) error {
	leave, err := g.gate.Enter()
	if err != nil {
		return err
	}
	defer leave()
	return g.handler.Update(ctx, mg)
}

func (g *gatedHandler) Delete(ctx context.Context, mg *unstructured.Unstructured) error {
	leave, err := g.gate.Enter()
	if err != nil {
		return err
	}
	defer leave()
	return g.handler.Delete(ctx, mg)
}

var (
	_ controller.ResultCreator    = (*gatedHandler)(nil)
	_ controller.ExistenceChecker = (*gatedHandler)(nil)
)
