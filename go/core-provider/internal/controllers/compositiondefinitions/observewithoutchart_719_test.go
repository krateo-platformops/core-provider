package compositiondefinitions

import (
	"context"
	"errors"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// #719: a definition being deleted whose chart is unreadable asks the same hand-over question the
// readable path asks (handedOver), so a Kind kept by a sibling, with this definition's own controller
// gone, reads ResourceExists=false and the runtime removes the finalizer. Before, it answered from the
// CRD alone: Delete skipped the shared CRD, returned nil, and the next Observe said "exists" again.
func TestObserveWithoutChart_DeletingAppliesTheHandoverCheck(t *testing.T) {
	sc := scheme(t)
	if err := appsv1.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	onKind := func(cd compositiondefinitionsv1alpha1.CompositionDefinition) *compositiondefinitionsv1alpha1.CompositionDefinition {
		cd.Status.ApiVersion = "composition.krateo.io/v1-0-0"
		cd.Status.Kind = "FireworksApp"
		cd.Status.Resource = "fireworksapps"
		return &cd
	}
	leaving := func(deleting bool) *compositiondefinitionsv1alpha1.CompositionDefinition {
		cd := onKind(ownerCD("krateo-system", "fw", 0))
		if deleting {
			now := metav1.NewTime(time.Now())
			cd.DeletionTimestamp = &now
			cd.Finalizers = []string{"finalizer.managedresource.krateo.io"}
		}
		return cd
	}
	sibling := func() *compositiondefinitionsv1alpha1.CompositionDefinition {
		return onKind(ownerCD("krateo-bp-fw", "fw", 1))
	}
	ownController := &appsv1.Deployment{}
	ownController.SetNamespace("krateo-system")
	ownController.SetName("fireworksapps-v1-0-0-controller")
	crd := generatedCRD("fireworksapps", "composition.krateo.io", "v1-0-0")

	// observe runs observeWithoutChart for lv over objs. listErr makes the definitions LIST fail.
	observe := func(t *testing.T, lv *compositiondefinitionsv1alpha1.CompositionDefinition, listErr error, objs ...client.Object) (bool, error) {
		t.Helper()
		all := append([]client.Object{lv, crd}, objs...)
		b := clientfake.NewClientBuilder().WithScheme(sc).WithObjects(all...).WithStatusSubresource(lv)
		if listErr != nil {
			b = b.WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, o ...client.ListOption) error {
				if _, ok := l.(*compositiondefinitionsv1alpha1.CompositionDefinitionList); ok {
					return listErr
				}
				return c.List(ctx, l, o...)
			}})
		}
		cli := b.Build()
		var cds []runtime.Object
		for _, o := range all {
			cd, ok := o.(*compositiondefinitionsv1alpha1.CompositionDefinition)
			if !ok {
				continue
			}
			u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cd)
			if err != nil {
				t.Fatal(err)
			}
			obj := &unstructured.Unstructured{Object: u}
			obj.SetGroupVersionKind(schema.GroupVersionKind{Group: compositionDefinitionsGVR.Group, Version: compositionDefinitionsGVR.Version, Kind: "CompositionDefinition"})
			cds = append(cds, obj)
		}
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{compositionDefinitionsGVR: "CompositionDefinitionList"}, cds...)
		e := &external{mgmt: cli, kube: cli, mgmtDynamic: dyn}
		obs, err := e.observeWithoutChart(context.Background(), lv, errors.New("chart gone"), logging.NewNopLogger())
		return obs.ResourceExists, err
	}

	t.Run("deleting, a sibling keeps the Kind, own controller gone: absent so the finalizer drops", func(t *testing.T) {
		exists, err := observe(t, leaving(true), nil, sibling())
		if err != nil || exists {
			t.Fatalf("exists=%v err=%v; want absent with no error", exists, err)
		}
	})
	t.Run("control: deleting, a sibling, but own controller still running: still exists", func(t *testing.T) {
		exists, err := observe(t, leaving(true), nil, sibling(), ownController)
		if err != nil || !exists {
			t.Fatalf("exists=%v err=%v; want exists (Delete must still remove the controller)", exists, err)
		}
	})
	t.Run("deleting, no sibling: unchanged, the CRD exists so Delete runs", func(t *testing.T) {
		exists, err := observe(t, leaving(true), nil)
		if err != nil || !exists {
			t.Fatalf("exists=%v err=%v; want exists", exists, err)
		}
	})
	t.Run("control: not deleting, a sibling: unchanged, exists", func(t *testing.T) {
		exists, err := observe(t, leaving(false), nil, sibling())
		if err != nil || !exists {
			t.Fatalf("exists=%v err=%v; want exists", exists, err)
		}
	})
	t.Run("deleting, the hand-over check cannot read the definitions: an error, never absent", func(t *testing.T) {
		exists, err := observe(t, leaving(true), errors.New("apiserver unavailable"), sibling())
		if err == nil || exists {
			t.Fatalf("exists=%v err=%v; want an error and not absent", exists, err)
		}
	})
}
