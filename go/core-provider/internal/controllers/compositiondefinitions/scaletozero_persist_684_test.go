package compositiondefinitions

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/krateo-platformops/core-provider/apis"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
)

type patchCount684 struct {
	client.Client
	n *atomic.Int32
}

func (c patchCount684) Status() client.SubResourceWriter {
	return patchWriter684{SubResourceWriter: c.Client.Status(), n: c.n}
}

type patchWriter684 struct {
	client.SubResourceWriter
	n *atomic.Int32
}

func (w patchWriter684) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	w.n.Add(1)
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

// core-provider#684: persist wrote on every pass, because reflect.DeepEqual called a stored lastSeen
// (decoded into the Local location) different from the same instant built with .UTC(). It runs
// without envtest: a fake client keeps the object as JSON, so what it returns is decoded as the
// apiserver's is.
func TestScaleToZeroPersistWritesOnlyOnChange684(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := apis.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "krateo-system"}}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cd).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.CompositionDefinition{}).Build()
	var patches atomic.Int32
	r := &scaleToZeroReconciler{kube: patchCount684{Client: base, n: &patches}}

	seen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	decision := func(reason string, replicas int32, withSeen bool, heldBy ...string) *compositiondefinitionsv1alpha1.ScaleToZeroStatus {
		st := &compositiondefinitionsv1alpha1.ScaleToZeroStatus{Replicas: ptr.To(replicas), Reason: reason, HeldBy: heldBy}
		if withSeen {
			lt := metav1.NewTime(seen.UTC().Truncate(time.Second))
			st.LastSeen = &lt
		}
		return st
	}
	pass := func(st *compositiondefinitionsv1alpha1.ScaleToZeroStatus) int32 {
		t.Helper()
		got := &compositiondefinitionsv1alpha1.CompositionDefinition{}
		if err := base.Get(ctx, client.ObjectKeyFromObject(cd), got); err != nil {
			t.Fatal(err)
		}
		patches.Store(0)
		if err := r.persist(ctx, got, st); err != nil {
			t.Fatal(err)
		}
		return patches.Load()
	}

	for _, c := range []struct {
		name string
		st   *compositiondefinitionsv1alpha1.ScaleToZeroStatus
	}{
		{"hold-down, with a lastSeen", decision("IdleHoldDown", 1, true)},
		{"active, no lastSeen", decision("Active", 1, false)},
		{"held by a sibling", decision("Active", 1, false, "krateo-system/b")},
	} {
		t.Run(c.name, func(t *testing.T) {
			// control: the pass that changes the decision writes exactly once.
			if n := pass(c.st); n != 1 {
				t.Fatalf("control: a changed decision sent %d status patches, want 1", n)
			}
			for i := 0; i < 5; i++ {
				if n := pass(c.st.DeepCopy()); n != 0 {
					t.Fatalf("identical pass %d sent %d status patches, want 0", i+1, n)
				}
			}
		})
	}

	t.Run("each field that changes is written", func(t *testing.T) {
		pass(decision("IdleHoldDown", 1, true))
		later := decision("IdleHoldDown", 1, true)
		lt := metav1.NewTime(seen.Add(time.Minute))
		later.LastSeen = &lt
		for name, st := range map[string]*compositiondefinitionsv1alpha1.ScaleToZeroStatus{
			"lastSeen moved": later,
			"lastSeen gone":  decision("IdleHoldDown", 1, false),
			"replicas":       decision("IdleHoldDown", 0, true),
			"reason":         decision("Idle", 1, true),
			"heldBy":         decision("IdleHoldDown", 1, true, "krateo-system/b"),
			"block removed":  nil,
		} {
			pass(decision("IdleHoldDown", 1, true)) // reset to the stored baseline
			if n := pass(st); n != 1 {
				t.Errorf("%s: %d status patches, want 1", name, n)
			}
		}
	})
}
