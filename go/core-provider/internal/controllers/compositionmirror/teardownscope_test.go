package compositionmirror

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// core-provider#795: a remote CompositionDefinition's teardown deleted every hub Composition of its
// Kind in the namespace, so deleting s10-remote-b deleted s10-comp-a, which belongs to s10-remote-a.
// Several definitions may generate one Kind, and a CRD serves its instances at every version, so a
// List of the Kind is not a list of one definition's instances.

const sharedNS = testNamespace

// ownedBy labels a hub Composition as the cdc and the version admission policy leave it: the owning
// definition's name and namespace, and the served version it was last written through.
func ownedBy(u *unstructured.Unstructured, cd, version string) *unstructured.Unstructured {
	l := map[string]string{}
	if cd != "" {
		l[deploy.CompositionDefinitionNameLabel] = cd
		l[deploy.CompositionDefinitionNamespaceLabel] = sharedNS
	}
	if version != "" {
		l[deploy.CompositionVersionLabel] = version
	}
	return withLabels(u, l)
}

// withUID gives the fake object the identity a real apiserver would, so survival can be asserted by UID
// and a delete-and-recreate under the same name does not pass.
func withUID(u *unstructured.Unstructured) *unstructured.Unstructured {
	u.SetUID(types.UID("uid-" + u.GetName()))
	return u
}

func mirrorOf(name, owner string, _ string) *unstructured.Unstructured {
	m := portal(name, map[string]interface{}{}, true)
	if owner != "" {
		m = ownedBy(m, owner, testGVR.Version)
	}
	return withUID(m)
}

// s10 is the scenario from the issue, widened to the three axes that matter:
//
//	s10-remote-b (deleted)   comp-b1 (default spoke-b)  comp-b2 (annotated spoke-b2)
//	s10-remote-a (survives)  comp-a1 (same version, annotated spoke-a)
//	                         comp-a2 (the other version, v2-0-0, annotated spoke-a)
//	nobody                   comp-nolabel (no owner, no version)
//	                         comp-b-other-version (b's label, but at v0-9-0)
func s10Instances() []runtime.Object {
	return []runtime.Object{
		withUID(ownedBy(portal("comp-b1", map[string]interface{}{}, false), "s10-remote-b", "v1-0-0")),
		withUID(withTarget(ownedBy(portal("comp-b2", map[string]interface{}{}, false), "s10-remote-b", "v1-0-0"), "spoke-b2")),
		withUID(withTarget(ownedBy(portal("comp-a1", map[string]interface{}{}, false), "s10-remote-a", "v1-0-0"), "spoke-a")),
		withUID(withTarget(ownedBy(portal("comp-a2", map[string]interface{}{}, false), "s10-remote-a", "v2-0-0"), "spoke-a")),
		withUID(portal("comp-nolabel", map[string]interface{}{}, false)),
		withUID(ownedBy(portal("comp-b-other-version", map[string]interface{}{}, false), "s10-remote-b", "v0-9-0")),
	}
}

func uidOf(t *testing.T, res dynamic.ResourceInterface, name string) (types.UID, bool) {
	t.Helper()
	got, err := res.Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", false
	}
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return got.GetUID(), true
}

// Deleting one of two definitions of one Kind in one namespace removes only its instances and only its
// spoke mirrors, whatever the version, and keeps what it cannot attribute.
func TestReconcile_DeleteTouchesOnlyThisDefinitionsInstances(t *testing.T) {
	ctx := context.Background()
	ktA := &compositiondefinitionsv1alpha1.KubernetesTarget{ObjectMeta: metav1.ObjectMeta{Name: "spoke-a", Namespace: sharedNS}}
	ktB2 := &compositiondefinitionsv1alpha1.KubernetesTarget{ObjectMeta: metav1.ObjectMeta{Name: "spoke-b2", Namespace: sharedNS}}
	hub := deletingCD(t, "s10-remote-b", "spoke-b", ktA, ktB2, definition("s10-remote-a", "spoke-a"))
	hubDyn := newFakeDyn(s10Instances()...)

	// spoke-b: b's default spoke, SHARED with a: it also holds a's mirror of comp-a1. spoke-b2: b's
	// annotated spoke. spoke-a: a's own spoke, swept as a namespace target.
	spokeB := newFakeDyn(mirrorOf("comp-b1", "s10-remote-b", ""), mirrorOf("comp-a1", "s10-remote-a", ""))
	spokeB2 := newFakeDyn(mirrorOf("comp-b2", "s10-remote-b", ""))
	spokeA := newFakeDyn(mirrorOf("comp-a1", "s10-remote-a", ""), mirrorOf("comp-a2", "s10-remote-a", ""))
	spokes := map[string]dynamic.Interface{"spoke-b": spokeB, "spoke-b2": spokeB2, "spoke-a": spokeA}
	rec := record.NewFakeRecorder(10)

	r := &Reconciler{
		hub: hub, hubDynamic: hubDyn, log: logging.NewNopLogger(), rec: rec,
		newSpoke: func(_ context.Context, _ client.Client, _, target string) (dynamic.Interface, error) {
			dyn, ok := spokes[target]
			if !ok {
				return nil, fmt.Errorf("no spoke for target %q", target)
			}
			return dyn, nil
		},
	}
	hubRes := hubDyn.Resource(testGVR).Namespace(sharedNS)
	before := map[string]types.UID{}
	for _, n := range []string{"comp-a1", "comp-a2", "comp-nolabel", "comp-b-other-version", "comp-b1", "comp-b2"} {
		uid, ok := uidOf(t, hubRes, n)
		if !ok {
			t.Fatalf("setup: %s missing", n)
		}
		before[n] = uid
	}

	if _, err := r.Reconcile(ctx, reconcileReq("s10-remote-b", sharedNS)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	// The deleted definition's instances are gone.
	for _, n := range []string{"comp-b1", "comp-b2"} {
		if uid, ok := uidOf(t, hubRes, n); ok {
			t.Errorf("hub composition %s (uid %s) belongs to the deleted definition s10-remote-b and must be deleted", n, uid)
		}
	}
	// Everyone else's survive, by UID: another definition's, at the same version (comp-a1) and at
	// another (comp-a2); and the two this definition cannot attribute.
	for _, n := range []string{"comp-a1", "comp-a2", "comp-nolabel", "comp-b-other-version"} {
		uid, ok := uidOf(t, hubRes, n)
		if !ok {
			t.Errorf("hub composition %s (uid %s) must SURVIVE the deletion of s10-remote-b, but it was deleted", n, before[n])
			continue
		}
		if uid != before[n] {
			t.Errorf("hub composition %s was replaced: uid %s, was %s", n, uid, before[n])
		}
	}

	// Spoke teardown: only the deleted definition's mirrors.
	for _, tc := range []struct {
		spoke dynamic.Interface
		name  string
		gone  bool
	}{
		{spokeB, "comp-b1", true},
		{spokeB2, "comp-b2", true},
		{spokeB, "comp-a1", false}, // a's mirror on a spoke b shares
		{spokeA, "comp-a1", false},
		{spokeA, "comp-a2", false},
	} {
		_, ok := uidOf(t, tc.spoke.Resource(testGVR).Namespace(sharedNS), tc.name)
		if tc.gone && ok {
			t.Errorf("spoke mirror %s of the deleted definition should be removed", tc.name)
		}
		if !tc.gone && !ok {
			t.Errorf("spoke mirror %s belongs to another definition and must survive", tc.name)
		}
	}

	// The kept ones are reported: one Event naming the count and the instances.
	select {
	case ev := <-rec.Events:
		for _, want := range []string{"Warning", reasonCompositionsKept, "2 hub composition(s)", "comp-nolabel", "comp-b-other-version"} {
			if !strings.Contains(ev, want) {
				t.Errorf("event %q lacks %q", ev, want)
			}
		}
		for _, notWant := range []string{"comp-a1", "comp-a2"} {
			if strings.Contains(ev, notWant) {
				t.Errorf("event %q names %s, which is another definition's and no finding", ev, notWant)
			}
		}
	default:
		t.Errorf("no Event recorded for the two compositions the teardown kept")
	}
	if found, present := hasCDFinalizer(t, hub, "s10-remote-b"); found && present {
		t.Errorf("finalizer should be released: teardown of what is its own is complete")
	}
}

// Only this definition's targets are torn down: another definition's annotation names a spoke this
// teardown has no business reaching.
func TestMirrorTargets_OnlyThisDefinitionsTargets(t *testing.T) {
	ctx := context.Background()
	hubDyn := newFakeDyn(s10Instances()...)
	owner := getters.DefinitionRef{Name: "s10-remote-b", Namespace: sharedNS}

	targets, names, err := mirrorTargets(ctx, hubDyn, testGVR, sharedNS, "spoke-b", ownership{owner: owner, versions: []string{"v1-0-0"}})
	if err != nil {
		t.Fatalf("mirrorTargets: %v", err)
	}
	sort.Strings(targets)
	if got, want := strings.Join(targets, ","), "spoke-b,spoke-b2"; got != want {
		t.Errorf("targets = %s, want %s (spoke-a is s10-remote-a's)", got, want)
	}
	var ns []string
	for n := range names {
		ns = append(ns, n)
	}
	sort.Strings(ns)
	if got, want := strings.Join(ns, ","), "comp-b1,comp-b2"; got != want {
		t.Errorf("owned names = %s, want %s", got, want)
	}
}

// The split itself: owned needs the owner AND the version; another definition's is not a finding; the
// rest is undetermined.
func TestTeardownInstances_Classification(t *testing.T) {
	ctx := context.Background()
	hubDyn := newFakeDyn(append(s10Instances(),
		// one owner label of two names no one: not "another definition's".
		withUID(withLabels(portal("comp-half-owner", map[string]interface{}{}, false), map[string]string{deploy.CompositionDefinitionNameLabel: "s10-remote-a", deploy.CompositionVersionLabel: "v1-0-0"})),
		// owned by b, no version label at all (the policy never stamped it).
		withUID(ownedBy(portal("comp-b-noversion", map[string]interface{}{}, false), "s10-remote-b", "")),
	)...)
	set, err := teardownInstances(ctx, hubDyn, testGVR, sharedNS, ownership{owner: getters.DefinitionRef{Name: "s10-remote-b", Namespace: sharedNS}, versions: []string{"v1-0-0"}})
	if err != nil {
		t.Fatalf("teardownInstances: %v", err)
	}
	names := func(us []unstructured.Unstructured) string {
		var ns []string
		for i := range us {
			ns = append(ns, us[i].GetName())
		}
		sort.Strings(ns)
		return strings.Join(ns, ",")
	}
	if got, want := names(set.owned), "comp-b1,comp-b2"; got != want {
		t.Errorf("owned = %s, want %s", got, want)
	}
	if got, want := names(set.undetermined), "comp-b-noversion,comp-b-other-version,comp-half-owner,comp-nolabel"; got != want {
		t.Errorf("undetermined = %s, want %s", got, want)
	}
}

// A definition with nothing it can attribute deletes nothing, however many instances the Kind has.
func TestDeleteOwnedHubCompositions_NothingOwnedDeletesNothing(t *testing.T) {
	ctx := context.Background()
	hubDyn := newFakeDyn(withUID(portal("a", nil, false)), withUID(portal("b", nil, false)))
	set, err := deleteOwnedHubCompositions(ctx, hubDyn, testGVR, testNamespace, ownership{owner: getters.DefinitionRef{Name: "cd", Namespace: testNamespace}, versions: []string{"v1-0-0"}})
	if err != nil {
		t.Fatalf("deleteOwnedHubCompositions: %v", err)
	}
	list, err := hubDyn.Resource(testGVR).Namespace(testNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list.Items) != 2 {
		t.Errorf("unlabelled instances must not be deleted by one definition's teardown; %d of 2 remain", len(list.Items))
	}
	if len(set.undetermined) != 2 {
		t.Errorf("both unlabelled instances should be reported, got %d", len(set.undetermined))
	}
}

// definition is a live remote CompositionDefinition of the test Kind in the shared namespace.
func definition(name, target string) *compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := remoteCD(name, sharedNS, target)
	cd.Status.ApiVersion = testAPIVersion
	cd.Status.Kind = testKind
	cd.Status.Resource = "portals"
	return cd
}
