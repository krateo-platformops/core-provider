//go:build envtest

package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/crd/ownerref"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	record "k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// repairEnv has one kind that serves v1-0-0 and v2-0-0.
func repairEnv(t *testing.T) (client.Client, dynamic.Interface, metadata.Interface, discovery.DiscoveryInterface, schema.GroupVersionKind, schema.GroupVersionResource) {
	t.Helper()
	cl, dyn, cfg := startAddEnvConfig(t)
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	md, err := metadata.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	gvk, _, gvr, _ := buildTwoVersionCRD(t, context.Background(), cl, dyn)
	return cl, dyn, md, disc, gvk, gvr
}

// soleOwner leaves o with the composition as its only owner.
func soleOwner(t *testing.T, cl client.Client, objs ...client.Object) {
	t.Helper()
	for _, o := range objs {
		o.SetOwnerReferences(o.GetOwnerReferences()[1:])
		if err := cl.Update(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
}

func unchanged(t *testing.T, cl client.Client, objs ...client.Object) {
	t.Helper()
	for _, was := range objs {
		now := was.DeepCopyObject().(client.Object)
		if err := cl.Get(context.Background(), client.ObjectKeyFromObject(was), now); err != nil {
			t.Errorf("%T %s: %v", was, was.GetName(), err)
		} else if now.GetResourceVersion() != was.GetResourceVersion() {
			t.Errorf("%T %s was written", was, was.GetName())
		}
	}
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

// core-provider#1052, #1061: a reference whose version is gone already. v9-9-9 was never served, which is the
// same to the API server.
func TestEnvtest_OwnerReferencesWhoseVersionIsGoneAreRepaired(t *testing.T) {
	cl, dyn, md, disc, gvk, gvr := repairEnv(t)
	ctx := context.Background()
	const gone = "v9-9-9"
	createInstance(t, ctx, dyn, gvk, gvr, "app", "v2-0-0")
	uid := uidOfInstance(t, dyn, gvr, "app")

	// The composition exists, and no label is needed. v1-0-0 is what Kubernetes watches the kind through.
	alive, aliveRB := shareOf(t, cl, gvk.Kind, gone, "app", uid)
	// Access to a composition that does not exist: another one has the name, none has it, and the version is served.
	var shares []client.Object
	for _, c := range []struct{ version, name, uid string }{
		{gone, "app", "33333333-3333-3333-3333-333333333333"},
		{gone, "nobody", "44444444-4444-4444-4444-444444444444"},
		{"v2-0-0", "nobody", "77777777-7777-7777-7777-777777777777"},
	} {
		role, rb := shareOf(t, cl, gvk.Kind, c.version, c.name, types.UID(c.uid))
		labelled(t, cl, role, rb)
		soleOwner(t, cl, role, rb)
		shares = append(shares, role, rb)
	}
	// Access to a composition that exists.
	living, livingRB := shareOf(t, cl, gvk.Kind, "v2-0-0", "app", "99999999-9999-9999-9999-999999999999")
	for _, o := range []client.Object{living, livingRB} { // shareOf names its objects after the UID, and alive has this one
		o.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: compositionGroup + "/v2-0-0", Kind: gvk.Kind, Name: "app", UID: uid}})
	}
	labelled(t, cl, living, livingRB)
	// What stays: without the label, with another owner, of a kind that is not served.
	unlabelled, unlabelledRB := shareOf(t, cl, gvk.Kind, gone, "nobody", "55555555-5555-5555-5555-555555555555")
	soleOwner(t, cl, unlabelled, unlabelledRB)
	owned, ownedRB := shareOf(t, cl, gvk.Kind, gone, "nobody", "88888888-8888-8888-8888-888888888888")
	labelled(t, cl, owned, ownedRB)
	kindGone, kindGoneRB := shareOf(t, cl, "NoSuchKind", gone, "app", "66666666-6666-6666-6666-666666666666")
	labelled(t, cl, kindGone, kindGoneRB)
	soleOwner(t, cl, kindGone, kindGoneRB)
	// Access to every composition of the kind has the label too, and no owner.
	all, allRB := shareOf(t, cl, gvk.Kind, gone, "app", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	all.OwnerReferences, allRB.OwnerReferences = nil, nil
	labelled(t, cl, all, allRB)
	// A composition that is being deleted still exists.
	going, err := dyn.Resource(gvr).Namespace("default").Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": compositionGroup + "/" + gvr.Version, "kind": gvk.Kind,
		"metadata": map[string]any{"name": "going", "finalizers": []any{"test.example.org/wait"}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := dyn.Resource(gvr).Namespace("default").Delete(ctx, "going", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	ending, endingRB := shareOf(t, cl, gvk.Kind, "v2-0-0", "going", going.GetUID())
	labelled(t, cl, ending, endingRB)
	soleOwner(t, cl, ending, endingRB)
	kept := []client.Object{living, livingRB, all, allRB, ending, endingRB, unlabelled, unlabelledRB, owned, ownedRB, kindGone, kindGoneRB}

	// Not knowing whether the composition exists changes nothing, however often it happens.
	for _, readErr := range []error{errRefused, notServed(t, dyn, gvr)} {
		rec := record.NewFakeRecorder(50)
		r := &ownerReferenceRepair{dyn: unreadable{dyn, gvr.Resource, readErr}, meta: md, disc: disc, rec: rec, log: logging.NewNopLogger()}
		for range 2 {
			if err := r.run(ctx); !errors.Is(err, readErr) {
				t.Errorf("run = %v, want %v", err, readErr)
			}
			if len(r.missing) != 0 {
				t.Errorf("missing = %v after reads that failed", r.missing)
			}
		}
		unchanged(t, cl, append([]client.Object{alive, aliveRB}, append(shares, kept...)...)...)
	}

	rec := record.NewFakeRecorder(50)
	r := &ownerReferenceRepair{dyn: dyn, meta: md, disc: disc, rec: rec, log: logging.NewNopLogger()}
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	onlyMoved(t, cl, alive, "v1-0-0")
	onlyMoved(t, cl, aliveRB, "v1-0-0")
	unchanged(t, cl, append(shares, kept...)...) // one look is not enough
	if got := countEvents(t, eventsOf(rec)); got != "dangling=6 moved=2 removed=0" {
		t.Errorf("events: %s", got)
	}

	// Shortly afterwards it is still too early.
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	unchanged(t, cl, append(shares, kept...)...)

	if len(r.missing) != len(shares) {
		t.Errorf("missing = %v, want the %d shares", r.missing, len(shares))
	}
	longGone := func() {
		for k := range r.missing {
			r.missing[k] = time.Now().Add(-goneFor)
		}
	}

	// A look that fails in between starts the time again: the kind cannot be listed, or its compositions not read.
	for _, broken := range []*ownerReferenceRepair{
		{dyn: unreadable{dyn, gvr.Resource, errRefused}, meta: md, disc: disc},
		{dyn: failing{Interface: dyn, resource: "roles", verb: "list"}, meta: md, disc: disc},
		{dyn: dyn, meta: md, disc: brokenDiscovery{disc}},
		{dyn: failing{Interface: dyn, resource: "compositiondefinitions", verb: "list"}, meta: md, disc: disc},
	} {
		longGone()
		r.dyn, r.disc = broken.dyn, broken.disc
		if err := r.run(ctx); !errors.Is(err, errRefused) && !strings.Contains(fmt.Sprint(err), "listing the served kinds") {
			t.Errorf("run = %v, want the refusal", err)
		}
		r.dyn, r.disc = dyn, disc
		if err := r.run(ctx); err != nil {
			t.Fatal(err)
		}
		unchanged(t, cl, append(shares, kept...)...)
	}
	// The compositions cannot be listed: nothing is known about the shares at a served version.
	longGone()
	r.meta = brokenMetadata{}
	if err := r.run(ctx); !errors.Is(err, errRefused) {
		t.Errorf("run = %v, want the refusal", err)
	}
	unchanged(t, cl, shares[4], shares[5])
	for _, o := range shares[4:] {
		if _, ok := r.missing[string(o.GetUID())+"/77777777-7777-7777-7777-777777777777"]; ok {
			t.Errorf("%T %s still counts as missing", o, o.GetName())
		}
	}
	r.meta = md
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	unchanged(t, cl, shares[4], shares[5])
	early := countEvents(t, eventsOf(rec)) // the four at a version that is gone needed no list
	if early != "dangling=0 moved=0 removed=4" {
		t.Errorf("events: %s", early)
	}

	longGone()
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	for _, o := range shares {
		if err := cl.Get(ctx, client.ObjectKeyFromObject(o), o.DeepCopyObject().(client.Object)); !apierrors.IsNotFound(err) {
			t.Errorf("%T %s is still there (%v)", o, o.GetName(), err)
		}
	}
	unchanged(t, cl, kept...)
	onlyMoved(t, cl, alive, "v1-0-0")
	events := eventsOf(rec)
	if got := countEvents(t, events); got != "dangling=0 moved=0 removed=2" {
		t.Errorf("events: %s", got)
	}
	// The binding first: a role alone gives nobody anything.
	if len(events) > 0 && !strings.Contains(events[0], "rolebindings default/") {
		t.Errorf("first removed: %q, want a RoleBinding", events[0])
	}

	// What is left is reported again after an hour.
	for k := range r.reported {
		r.reported[k] = time.Now().Add(-danglingReportEvery)
	}
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := countEvents(t, eventsOf(rec)); got != "dangling=6 moved=0 removed=0" {
		t.Errorf("events an hour later: %s", got)
	}
	// A cluster whose kinds cannot be listed is not one that serves nothing.
	if _, err := servedCompositionKinds(brokenDiscovery{disc}); !errors.Is(err, errRefused) {
		t.Errorf("servedCompositionKinds = %v, want the refusal", err)
	}
	if refs, err := ownerref.InGroup(ctx, failing{Interface: dyn, resource: "roles", verb: "list"}, compositionGroup); !errors.Is(err, errRefused) || refs != nil {
		t.Errorf("InGroup = %v (%v), want the refusal", refs, err)
	}
}

func countEvents(t *testing.T, events []string) string {
	t.Helper()
	var dangling, moved, removed int
	for _, e := range events {
		switch {
		case strings.HasPrefix(e, "Warning "+eventOwnerReferenceDangling+" "):
			dangling++
		case strings.HasPrefix(e, "Normal "+eventOwnerReferenceMoved+" "):
			moved++
		case strings.HasPrefix(e, "Normal "+eventSharedAccessRemoved+" ") && strings.Contains(e, "which does not exist any more"):
			removed++
		default:
			t.Errorf("unexpected event %q", e)
		}
	}
	return fmt.Sprintf("dangling=%d moved=%d removed=%d", dangling, moved, removed)
}

// A version that is about to be removed is not one to move to (#1061), and a share that was changed after it was
// read is not deleted.
func TestEnvtest_OwnerReferencesDoNotMoveToAVersionThatIsAboutToGo(t *testing.T) {
	cl, dyn, md, disc, gvk, gvr := repairEnv(t)
	ctx := context.Background()
	createInstance(t, ctx, dyn, gvk, gvr, "app", "v2-0-0")
	role, rb := shareOf(t, cl, gvk.Kind, "v9-9-9", "app", uidOfInstance(t, dyn, gvr, "app"))
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: "def", Namespace: "default"},
		Spec: compositiondefinitionsv1alpha1.CompositionDefinitionSpec{Chart: &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example.org/charts/app", Version: "2.0.0"}}}
	if err := cl.Create(ctx, cd); err != nil {
		t.Fatal(err)
	}
	cd.Status.Kind = gvk.Kind
	cd.Status.ServedVersionsPendingPrune = []compositiondefinitionsv1alpha1.PendingPrune{{Version: "v1-0-0", EligibleSince: metav1.Now()}}
	if err := cl.Status().Update(ctx, cd); err != nil {
		t.Fatal(err)
	}
	r := &ownerReferenceRepair{dyn: failing{Interface: dyn, resource: "compositiondefinitions", verb: "list"}, meta: md, disc: disc, rec: record.NewFakeRecorder(50), log: logging.NewNopLogger()}
	if err := r.run(ctx); !errors.Is(err, errRefused) {
		t.Errorf("run = %v, want the refusal", err)
	}
	unchanged(t, cl, role, rb)
	r.dyn = dyn
	if err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	onlyMoved(t, cl, role, "v2-0-0")
	onlyMoved(t, cl, rb, "v2-0-0")

	refs, err := ownerref.InGroup(ctx, dyn, compositionGroup)
	if err != nil || len(refs) != 2 {
		t.Fatalf("InGroup = %v (%v), want two", refs, err)
	}
	labelled(t, cl, freshOf(t, cl, role), freshOf(t, cl, rb))
	for _, ref := range refs {
		if err := ref.Delete(ctx, dyn); !apierrors.IsConflict(err) {
			t.Errorf("Delete of what was changed in between = %v, want a conflict", err)
		}
	}
}

func freshOf(t *testing.T, cl client.Client, o client.Object) client.Object {
	t.Helper()
	now := o.DeepCopyObject().(client.Object)
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(o), now); err != nil {
		t.Fatal(err)
	}
	return now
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

type brokenMetadata struct{}

func (brokenMetadata) Resource(schema.GroupVersionResource) metadata.Getter {
	return brokenMetadataGetter{}
}

type brokenMetadataGetter struct{ metadata.Getter }

func (brokenMetadataGetter) List(context.Context, metav1.ListOptions) (*metav1.PartialObjectMetadataList, error) {
	return nil, errRefused
}

type brokenDiscovery struct{ discovery.DiscoveryInterface }

func (brokenDiscovery) ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
	return nil, nil, &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{{Group: compositionGroup, Version: "v1-0-0"}: errRefused}}
}
