package composition

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/checkedcharts"
	"github.com/krateo-platformops/plumbing/kubeutil/errortext"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// core-provider#797: the classifier and the bound, with a fake discovery. The envtest next door
// (lookupunserved_797_envtest_test.go) runs the same through a real apiserver and Observe.

type fakeGVDiscovery struct {
	list  *metav1.APIResourceList
	err   error
	asked []string
}

func (f *fakeGVDiscovery) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	f.asked = append(f.asked, gv)
	return f.list, f.err
}

var notServed797 = apierrors.NewNotFound(schema.GroupResource{}, "") // what the discovery of an unserved group-version returns

// lookupErr797 is the chain the render error has when the chart's lookup hits err (measured in
// lookupchain_797_envtest_test.go): a template.ExecError around "error calling lookup: ..." around
// helm's "unable to get apiresource from unstructured: <gvk>" around the discovery's StatusError.
func lookupErr797(gvk string, cause error) error {
	return fmt.Errorf("reconcile: rendering target (dry-run): upgrade failed: %w",
		template.ExecError{Name: "p/templates/x.yaml", Err: fmt.Errorf(`template: x:1:10: executing "x" at <lookup>: error calling lookup: %w`,
			fmt.Errorf("unable to get apiresource from unstructured: %s: %w", gvk, cause))})
}

const gvkText797 = "composition.krateo.io/v0-6-0, Kind=IdentityLifecycle"

var gvk797 = schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v0-6-0", Kind: "IdentityLifecycle"}

func TestLookupOnUnservedKind_797(t *testing.T) {
	served := &metav1.APIResourceList{APIResources: []metav1.APIResource{{Kind: "IdentityLifecycle"}}}
	otherKinds := &metav1.APIResourceList{APIResources: []metav1.APIResource{{Kind: "Something"}}}

	t.Run("an unserved group-version is transient", func(t *testing.T) {
		d := &fakeGVDiscovery{err: notServed797}
		gvk, servedNow, ok := lookupOnUnservedKind(lookupErr797(gvkText797, notServed797), d)
		if !ok || servedNow || gvk != gvk797 {
			t.Fatalf("gvk %v servedNow %v ok %v", gvk, servedNow, ok)
		}
		if len(d.asked) != 1 || d.asked[0] != "composition.krateo.io/v0-6-0" {
			t.Fatalf("discovery asked %v: the re-check must ask for the group-version the render asked about", d.asked)
		}
	})
	t.Run("the error of a pass, whose text does not repeat helm's", func(t *testing.T) {
		err := fmt.Errorf("reconciling helm chart: %w", errortext.NewError("The blueprint refused these values", lookupErr797(gvkText797, notServed797)))
		if gvk, _, ok := lookupOnUnservedKind(err, &fakeGVDiscovery{err: notServed797}); !ok || gvk != gvk797 {
			t.Fatalf("gvk %v ok %v", gvk, ok)
		}
	})
	t.Run("a served group-version without the kind is transient", func(t *testing.T) {
		if _, servedNow, ok := lookupOnUnservedKind(lookupErr797(gvkText797, notServed797), &fakeGVDiscovery{list: otherKinds}); !ok || servedNow {
			t.Fatalf("servedNow %v ok %v", servedNow, ok)
		}
	})
	t.Run("served now is transient too: the add race (installer#1150)", func(t *testing.T) {
		if _, servedNow, ok := lookupOnUnservedKind(lookupErr797(gvkText797, notServed797), &fakeGVDiscovery{list: served}); !ok || !servedNow {
			t.Fatalf("servedNow %v ok %v: the render saw NotFound, so a kind that is served by now means the served set changed", servedNow, ok)
		}
	})
	t.Run("a discovery that does not answer is not evidence", func(t *testing.T) {
		for _, derr := range []error{apierrors.NewInternalError(errors.New("boom")), apierrors.NewServiceUnavailable("down"), errors.New("connection refused")} {
			if _, _, ok := lookupOnUnservedKind(lookupErr797(gvkText797, notServed797), &fakeGVDiscovery{err: derr}); ok {
				t.Fatalf("a discovery failure (%v) must leave the error on today's path", derr)
			}
		}
	})
	t.Run("not transient: the chain has no NotFound", func(t *testing.T) {
		forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "", errors.New("no"))
		d := &fakeGVDiscovery{err: notServed797}
		if _, _, ok := lookupOnUnservedKind(lookupErr797(gvkText797, forbidden), d); ok {
			t.Fatal("a lookup refused by RBAC is a real error")
		}
		if len(d.asked) != 0 {
			t.Fatalf("discovery asked %v for an error that is not typed NotFound", d.asked)
		}
	})
	t.Run("not transient: a template fail", func(t *testing.T) {
		err := fmt.Errorf("upgrade failed: %w: %w", errors.New("the chart's templates failed on these values"), errors.New(`execution error at (p/templates/x.yaml:1:3): boom`))
		d := &fakeGVDiscovery{err: notServed797}
		if _, _, ok := lookupOnUnservedKind(err, d); ok || len(d.asked) != 0 {
			t.Fatalf("a chart's own fail is not a lookup: ok %v asked %v", ok, d.asked)
		}
	})
	t.Run("not transient: NotFound outside a template error", func(t *testing.T) {
		if _, _, ok := lookupOnUnservedKind(fmt.Errorf("unable to get apiresource from unstructured: %s: %w", gvkText797, notServed797), &fakeGVDiscovery{err: notServed797}); ok {
			t.Fatal("the gate is a template.ExecError AND NotFound")
		}
	})
	t.Run("not transient, and not repeated: a text that has not the form of a kind", func(t *testing.T) {
		for _, s := range []string{"v1, Kind=s3cret/part", "v1, Kind=lower", "Pass Word/v1, Kind=Thing"} {
			err := lookupErr797(s, notServed797)
			if _, _, ok := lookupOnUnservedKind(err, &fakeGVDiscovery{err: notServed797}); ok {
				t.Errorf("%q was read as a kind", s)
			}
			if got := (*checkedcharts.List)(nil).TemplateRefused(err, "", "", "", nil); strings.Contains(got, "s3cret") || strings.Contains(got, "Pass Word") {
				t.Errorf("repeated: %s", got)
			}
		}
	})
	t.Run("the text names the kind", func(t *testing.T) {
		got := (*checkedcharts.List)(nil).TemplateRefused(lookupErr797(gvkText797, notServed797), "", "", "", nil)
		if want := "The blueprint looks up a kind this cluster does not serve: " + gvkText797; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("not transient: the message does not carry a GVK", func(t *testing.T) {
		err := fmt.Errorf("upgrade failed: %w", template.ExecError{Name: "x", Err: fmt.Errorf("error calling lookup: %w", notServed797)})
		d := &fakeGVDiscovery{err: notServed797}
		if _, _, ok := lookupOnUnservedKind(err, d); ok || len(d.asked) != 0 {
			t.Fatalf("no GVK, no verdict: ok %v asked %v", ok, d.asked)
		}
	})
	t.Run("a core group has no group part", func(t *testing.T) {
		gvk, _, ok := lookupOnUnservedKind(lookupErr797("/v9, Kind=Thing", notServed797), &fakeGVDiscovery{err: notServed797})
		if !ok || gvk.Group != "" || gvk.Version != "v9" || gvk.Kind != "Thing" {
			t.Fatalf("%v %v", gvk, ok)
		}
	})
}

func TestLookupGrace_797_BoundsTheTransientTreatment(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	g := &lookupGrace{now: func() time.Time { return now }}
	other := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v0-7-0", Kind: "Other"}

	if _, in := g.within("uid-1", gvk797); !in {
		t.Fatal("the first failure is inside the bound")
	}
	now = now.Add(lookupUnservedBound - time.Second)
	if since, in := g.within("uid-1", gvk797); !in || since != lookupUnservedBound-time.Second {
		t.Fatalf("just under the bound: since %v inside %v", since, in)
	}
	if _, in := g.within("uid-1", other); !in {
		t.Fatal("another kind has its own clock")
	}
	if _, in := g.within("uid-2", gvk797); !in {
		t.Fatal("another composition has its own clock")
	}
	now = now.Add(2 * time.Second)
	if since, in := g.within("uid-1", gvk797); in || since < lookupUnservedBound {
		t.Fatalf("past the bound: since %v inside %v", since, in)
	}
	g.clear("uid-1")
	if _, in := g.within("uid-1", gvk797); !in {
		t.Fatal("a successful render clears the grace: the next failure starts a new one")
	}
	if _, in := g.within("uid-2", gvk797); !in {
		t.Fatal("uid-2 is only just inside: it started 2s ago")
	}
}

func TestDeferOnTransientLookup_797(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	h := &handler{lookupDiscoveryOverride: &fakeGVDiscovery{err: notServed797}}
	h.lookupGrace.now = func() time.Time { return now }
	log := logging.NewNopLogger()
	renderErr := lookupErr797(gvkText797, notServed797)

	err, ok := h.deferOnTransientLookup(log, "uid-1", renderErr)
	if !ok {
		t.Fatal("a lookup on an unserved kind is deferred")
	}
	after, isReq := controller.IsRequeueAfter(err)
	if !isReq || after != lookupUnservedRecheck {
		t.Fatalf("the answer must be controller.RequeueAfter(%s), got %v (%v)", lookupUnservedRecheck, err, isReq)
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("the render error stays reachable through the requeue: %v", err)
	}

	now = now.Add(lookupUnservedBound + time.Second)
	if err, ok := h.deferOnTransientLookup(log, "uid-1", renderErr); ok || err != nil {
		t.Fatalf("past the bound the failure is reported as today: %v %v", err, ok)
	}
	if _, ok := h.deferOnTransientLookup(log, "uid-1", errors.New("something else")); ok {
		t.Fatal("control: an unrelated error is never deferred")
	}
}
