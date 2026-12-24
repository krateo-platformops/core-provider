//go:build envtest

package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/tools/crd/ownerref"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	record "k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// repairEnv has one kind that serves v1-0-0 and v2-0-0.
func repairEnv(t *testing.T) (client.Client, dynamic.Interface, discovery.DiscoveryInterface, schema.GroupVersionKind, schema.GroupVersionResource) {
	t.Helper()
	cl, dyn, cfg := startAddEnvConfig(t)
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	gvk, _, gvr, _ := buildTwoVersionCRD(t, context.Background(), cl, dyn)
	return cl, dyn, disc, gvk, gvr
}

func labelled(t *testing.T, cl client.Client, objs ...client.Object) {
	t.Helper()
	for _, o := range objs {
		o.SetLabels(map[string]string{"a": "b", sharedCompositionLabel: "true"})
		if err := cl.Update(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
}

func eventsOf(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// unreadable answers the reads of one composition with an error.
type unreadable struct {
	dynamic.Interface
	resource string
	err      error
}

func (u unreadable) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	r := u.Interface.Resource(gvr)
	if gvr.Resource != u.resource {
		return r
	}
	return unreadableNamespaceable{r, u.err}
}

type unreadableNamespaceable struct {
	dynamic.NamespaceableResourceInterface
	err error
}

func (u unreadableNamespaceable) Namespace(ns string) dynamic.ResourceInterface {
	return unreadableNamespaced{u.NamespaceableResourceInterface.Namespace(ns), u.err}
}

type unreadableNamespaced struct {
	dynamic.ResourceInterface
	err error
}

func (u unreadableNamespaced) Get(context.Context, string, metav1.GetOptions, ...string) (*unstructured.Unstructured, error) {
	return nil, u.err
}

// core-provider#1052: a reference whose version is gone already. v9-9-9 was never served, which is the same
// to the API server.
func TestEnvtest_OwnerReferencesWhoseVersionIsGoneAreRepaired(t *testing.T) {
	cl, dyn, disc, gvk, gvr := repairEnv(t)
	ctx := context.Background()
	const gone, deletedUID = "v9-9-9", types.UID("33333333-3333-3333-3333-333333333333")
	createInstance(t, ctx, dyn, gvk, gvr, "app", "v2-0-0")
	uid := uidOfInstance(t, dyn, gvr, "app")

	// The composition exists, and no label is needed. v1-0-0 is what Kubernetes watches the kind through.
	alive, aliveRB := shareOf(t, cl, gvk.Kind, gone, "app", uid)
	// Another composition had the name: labelled.
	replaced, replacedRB := shareOf(t, cl, gvk.Kind, gone, "app", deletedUID)
	labelled(t, cl, replaced, replacedRB)
	// No composition has the name: labelled.
	deleted, deletedRB := shareOf(t, cl, gvk.Kind, gone, "nobody", "44444444-4444-4444-4444-444444444444")
	labelled(t, cl, deleted, deletedRB)
	// The same without the label, a kind that is not served, and a version that is.
	unlabelled, unlabelledRB := shareOf(t, cl, gvk.Kind, gone, "nobody", "55555555-5555-5555-5555-555555555555")
	kindGone, kindGoneRB := shareOf(t, cl, "NoSuchKind", gone, "app", "66666666-6666-6666-6666-666666666666")
	labelled(t, cl, kindGone, kindGoneRB)
	healthy, healthyRB := shareOf(t, cl, gvk.Kind, "v2-0-0", "nobody", "77777777-7777-7777-7777-777777777777")
	labelled(t, cl, healthy, healthyRB)

	// Not knowing whether the composition exists changes nothing.
	for _, readErr := range []error{errRefused, notServed(t, dyn, gvr)} {
		rec := record.NewFakeRecorder(50)
		r := &ownerReferenceRepair{dyn: unreadable{dyn, gvr.Resource, readErr}, disc: disc, rec: rec, log: logging.NewNopLogger()}
		if err := r.run(ctx); !errors.Is(err, readErr) {
			t.Errorf("run = %v, want %v", err, readErr)
		}
		for _, o := range []client.Object{alive, aliveRB, replaced, replacedRB, deleted, deletedRB, unlabelled, unlabelledRB} {
			onlyMoved(t, cl, o, gone)
		}
	}

	rec := record.NewFakeRecorder(50)
	r := &ownerReferenceRepair{dyn: dyn, disc: disc, rec: rec, log: logging.NewNopLogger()}
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	for _, o := range []client.Object{alive, aliveRB, replaced, replacedRB, deleted, deletedRB} {
		onlyMoved(t, cl, o, "v1-0-0") // the UID in the reference is still the old one
	}
	for _, o := range []client.Object{unlabelled, unlabelledRB, kindGone, kindGoneRB} {
		onlyMoved(t, cl, o, gone)
	}
	onlyMoved(t, cl, healthy, "v2-0-0")
	onlyMoved(t, cl, healthyRB, "v2-0-0")
	count := map[string]int{}
	for _, e := range eventsOf(rec) {
		switch {
		case strings.Contains(e, "Normal "+eventOwnerReferenceMoved) && strings.Contains(e, "does not exist any more, so Kubernetes removes this object"):
			count["released"]++
		case strings.Contains(e, "Normal "+eventOwnerReferenceMoved):
			count["moved"]++
		case strings.Contains(e, "Warning "+eventOwnerReferenceDangling) && strings.Contains(e, "this kind is not served"):
			count["kind"]++
		case strings.Contains(e, "Warning "+eventOwnerReferenceDangling) && strings.Contains(e, "55555555-5555-5555-5555-555555555555"):
			count["owner"]++
		default:
			t.Errorf("unexpected event %q", e)
		}
	}
	if count["released"] != 4 || count["moved"] != 2 || count["kind"] != 2 || count["owner"] != 2 {
		t.Errorf("events = %v, want 4 released, 2 moved, 2 of a kind that is gone, 2 of an owner that is gone", count)
	}

	// A second run finds nothing to move, and says nothing again within the hour.
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	if e := eventsOf(rec); len(e) != 0 {
		t.Errorf("the second run says %q", e)
	}
	for k := range r.reported {
		r.reported[k] = time.Now().Add(-danglingReportEvery)
	}
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	if e := eventsOf(rec); len(e) != 4 {
		t.Errorf("an hour later the run says %q, want the four that are left", e)
	}
	// A cluster whose kinds cannot be listed is not one that serves nothing.
	if _, err := servedCompositionKinds(brokenDiscovery{disc}); !errors.Is(err, errRefused) {
		t.Errorf("servedCompositionKinds = %v, want the refusal", err)
	}
	if refs, err := ownerref.InGroup(ctx, failing{Interface: dyn, resource: "roles", verb: "list"}, compositionGroup); !errors.Is(err, errRefused) || refs != nil {
		t.Errorf("InGroup = %v (%v), want the refusal", refs, err)
	}
}

// notServed is what the API server answers for a version that it does not serve: a 404 that says nothing
// about the composition.
func notServed(t *testing.T, dyn dynamic.Interface, gvr schema.GroupVersionResource) error {
	t.Helper()
	gvr.Version = "v9-9-9"
	_, err := dyn.Resource(gvr).Namespace("default").Get(context.Background(), "app", metav1.GetOptions{})
	if err == nil {
		t.Fatal("v9-9-9 is served")
	}
	return err
}

type brokenDiscovery struct{ discovery.DiscoveryInterface }

func (brokenDiscovery) ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
	return nil, nil, &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{{Group: compositionGroup, Version: "v1-0-0"}: errRefused}}
}
