package compositionmirror

import (
	"context"
	"fmt"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/labels"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// core-provider#795, attribution: a hub composition of a remote definition's Kind belongs to the one
// definition its owner labels, else its target, else its being the Kind's only definition, name.

type fixture struct {
	t      *testing.T
	hub    client.Client
	hubDyn *dynamicfake.FakeDynamicClient
	spokes map[string]*dynamicfake.FakeDynamicClient
	rec    *record.FakeRecorder
	r      *Reconciler
}

// newFixture builds a reconciler over live remote definitions (name -> default target) and hub
// compositions, with one empty fake spoke per target named by a definition or by extraTargets.
func newFixture(t *testing.T, defs map[string]string, insts []runtime.Object, extraTargets ...string) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := compositiondefinitionsv1alpha1.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	var objs []client.Object
	spokes := map[string]*dynamicfake.FakeDynamicClient{}
	for name, target := range defs {
		cd := definition(name, target)
		cd.SetFinalizers([]string{cdFinalizer})
		objs = append(objs, cd)
		spokes[target] = newFakeDyn()
	}
	for _, tg := range extraTargets {
		spokes[tg] = newFakeDyn()
	}
	f := &fixture{t: t, spokes: spokes, rec: record.NewFakeRecorder(50)}
	f.hub = fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	f.hubDyn = newFakeDyn(insts...)
	f.r = &Reconciler{
		hub: f.hub, hubDynamic: f.hubDyn, log: logging.NewNopLogger(), rec: f.rec,
		newSpoke: func(_ context.Context, _ client.Client, _, target string) (dynamic.Interface, error) {
			s, ok := f.spokes[target]
			if !ok {
				return nil, fmt.Errorf("no spoke for target %q", target)
			}
			return s, nil
		},
	}
	return f
}

func (f *fixture) reconcile(cd string) {
	f.t.Helper()
	if _, err := f.r.Reconcile(context.Background(), reconcileReq(cd, sharedNS)); err != nil {
		f.t.Fatalf("reconcile %s: %v", cd, err)
	}
}

func (f *fixture) deleteDefinition(name string) {
	f.t.Helper()
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := f.hub.Get(context.Background(), types.NamespacedName{Namespace: sharedNS, Name: name}, cd); err != nil {
		f.t.Fatalf("get %s: %v", name, err)
	}
	if err := f.hub.Delete(context.Background(), cd); err != nil {
		f.t.Fatalf("delete %s: %v", name, err)
	}
}

func (f *fixture) hubGet(name string) (*unstructured.Unstructured, bool) {
	f.t.Helper()
	got, err := f.hubDyn.Resource(testGVR).Namespace(sharedNS).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil, false
	}
	return got, true
}

func (f *fixture) mirrored(target, name string) bool {
	f.t.Helper()
	_, err := f.spokes[target].Resource(testGVR).Namespace(sharedNS).Get(context.Background(), name, metav1.GetOptions{})
	return err == nil
}

func (f *fixture) events() []string {
	var out []string
	for {
		select {
		case e := <-f.rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func inst(name, target string) *unstructured.Unstructured {
	// The version label is what the hub's admission policy stamps on every write.
	u := withUID(withLabels(portal(name, map[string]interface{}{"v": name}, false), map[string]string{labels.CompositionVersionLabel: testGVR.Version}))
	if target != "" {
		withTarget(u, target)
	}
	return u
}

func ownerOf(u *unstructured.Unstructured) string {
	l := u.GetLabels()
	if l[labels.CompositionDefinitionNameLabel] == "" {
		return ""
	}
	return l[labels.CompositionDefinitionNamespaceLabel] + "/" + l[labels.CompositionDefinitionNameLabel]
}

// The S10 shape: two definitions, one Kind and version, one namespace, each composition annotated with
// its own target. Each is stamped with its own definition and mirrored only to its own spoke, and
// deleting one definition deletes only its composition and tears down only its spoke.
func TestAttribution_S10(t *testing.T) {
	f := newFixture(t,
		map[string]string{"s10-remote-a": "s10-target-a", "s10-remote-b": "s10-target-b"},
		[]runtime.Object{inst("s10-comp-a", "s10-target-a"), inst("s10-comp-b", "s10-target-b")})

	f.reconcile("s10-remote-a")
	f.reconcile("s10-remote-b")

	for name, want := range map[string]string{"s10-comp-a": sharedNS + "/s10-remote-a", "s10-comp-b": sharedNS + "/s10-remote-b"} {
		got, ok := f.hubGet(name)
		if !ok {
			t.Fatalf("%s vanished", name)
		}
		if ownerOf(got) != want {
			t.Errorf("%s stamped with owner %q, want %q", name, ownerOf(got), want)
		}
	}
	if !f.mirrored("s10-target-a", "s10-comp-a") || !f.mirrored("s10-target-b", "s10-comp-b") {
		t.Errorf("each composition must reach its own spoke")
	}
	if f.mirrored("s10-target-b", "s10-comp-a") || f.mirrored("s10-target-a", "s10-comp-b") {
		t.Errorf("a composition must never reach the other definition's spoke")
	}
	if ev := f.events(); len(ev) != 0 {
		t.Errorf("an unambiguous namespace must raise no Event, got %v", ev)
	}

	// A second pass changes nothing and does not collect the other definition's mirror.
	f.reconcile("s10-remote-a")
	f.reconcile("s10-remote-b")
	if !f.mirrored("s10-target-a", "s10-comp-a") || !f.mirrored("s10-target-b", "s10-comp-b") {
		t.Errorf("a resync must not garbage-collect a mirror its owner keeps")
	}

	a0, _ := f.hubGet("s10-comp-a")
	f.deleteDefinition("s10-remote-b")
	f.reconcile("s10-remote-b")
	if _, ok := f.hubGet("s10-comp-b"); ok {
		t.Errorf("s10-comp-b belongs to the deleted s10-remote-b and must be deleted")
	}
	a1, ok := f.hubGet("s10-comp-a")
	if !ok || a1.GetUID() != a0.GetUID() {
		t.Errorf("s10-comp-a (uid %s) belongs to s10-remote-a and must survive the deletion of s10-remote-b", a0.GetUID())
	}
	if f.mirrored("s10-target-b", "s10-comp-b") {
		t.Errorf("spoke b's mirror must be torn down")
	}
	if !f.mirrored("s10-target-a", "s10-comp-a") {
		t.Errorf("spoke a's mirror must survive")
	}
}

// With no annotation and two definitions of the Kind nothing says whose the composition is: it is not
// mirrored to any spoke, not deleted by either teardown, and each definition says so.
func TestAttribution_NoAnnotationTwoDefinitions(t *testing.T) {
	f := newFixture(t,
		map[string]string{"def-a": "target-a", "def-b": "target-b"},
		[]runtime.Object{inst("orphan", "")})

	f.reconcile("def-a")
	f.reconcile("def-b")

	if f.mirrored("target-a", "orphan") || f.mirrored("target-b", "orphan") {
		t.Errorf("an unattributed composition must not be mirrored to any spoke")
	}
	got, _ := f.hubGet("orphan")
	if ownerOf(got) != "" {
		t.Errorf("an unattributed composition must not be stamped, got owner %q", ownerOf(got))
	}
	ev := strings.Join(f.events(), "\n")
	if strings.Count(ev, reasonCompositionsKept) != 2 || !strings.Contains(ev, "orphan") {
		t.Errorf("each of the two definitions should report the composition, got:\n%s", ev)
	}

	f.deleteDefinition("def-b")
	f.reconcile("def-b")
	if _, ok := f.hubGet("orphan"); !ok {
		t.Errorf("an unattributed composition must not be deleted by a teardown")
	}
}

// Two definitions sharing a target cannot be told apart by it.
func TestAttribution_TwoDefinitionsShareATarget(t *testing.T) {
	f := newFixture(t,
		map[string]string{"def-a": "shared", "def-b": "shared"},
		[]runtime.Object{inst("c", "shared")})
	f.reconcile("def-a")
	f.reconcile("def-b")
	if f.mirrored("shared", "c") {
		t.Errorf("a composition two definitions could own must not be mirrored")
	}
	if got, _ := f.hubGet("c"); ownerOf(got) != "" {
		t.Errorf("must not be stamped, got %q", ownerOf(got))
	}
	if ev := strings.Join(f.events(), "\n"); strings.Count(ev, reasonCompositionsKept) != 2 {
		t.Errorf("both candidates should report it, got:\n%s", ev)
	}
}

// A recorded owner is never re-derived or overwritten: the target says def-a, the labels say def-b.
func TestAttribution_RecordedOwnerWins(t *testing.T) {
	c := withUID(withLabels(withTarget(portal("c", map[string]interface{}{}, false), "target-a"),
		map[string]string{labels.CompositionDefinitionNameLabel: "def-b", labels.CompositionDefinitionNamespaceLabel: sharedNS}))
	f := newFixture(t, map[string]string{"def-a": "target-a", "def-b": "target-b"}, []runtime.Object{c})

	f.reconcile("def-a")
	if f.mirrored("target-a", "c") || f.mirrored("target-b", "c") {
		t.Errorf("def-a must not mirror a composition recorded as def-b's")
	}
	f.reconcile("def-b")
	got, _ := f.hubGet("c")
	if ownerOf(got) != sharedNS+"/def-b" {
		t.Errorf("owner label changed to %q; a recorded owner is never overwritten", ownerOf(got))
	}
	if !f.mirrored("target-a", "c") {
		t.Errorf("def-b owns it and mirrors it where its annotation says (target-a)")
	}
	f.reconcile("def-a")
	if !f.mirrored("target-a", "c") {
		t.Errorf("def-a's pass must not garbage-collect def-b's mirror on its spoke")
	}
	if ev := f.events(); len(ev) != 0 {
		t.Errorf("no Event expected, got %v", ev)
	}
}

// One label of the two is not an identity: it is neither completed nor overwritten.
func TestAttribution_HalfLabelledIsUnattributed(t *testing.T) {
	c := withUID(withLabels(portal("c", map[string]interface{}{}, false), map[string]string{labels.CompositionDefinitionNameLabel: "def-x"}))
	f := newFixture(t, map[string]string{"def-a": "target-a"}, []runtime.Object{c})
	f.reconcile("def-a")
	if f.mirrored("target-a", "c") {
		t.Errorf("a half-labelled composition must not be mirrored")
	}
	got, _ := f.hubGet("c")
	if got.GetLabels()[labels.CompositionDefinitionNamespaceLabel] != "" || got.GetLabels()[labels.CompositionDefinitionNameLabel] != "def-x" {
		t.Errorf("labels must be left as they were, got %v", got.GetLabels())
	}
}

// Migration: a live cluster's compositions carry no owner labels. With one definition of the Kind every
// one is stamped on the first pass, mirrored exactly where it was before (including a per-instance
// fan-out to another target), with no Event, and a teardown deletes all of them.
func TestAttribution_SingleDefinitionBehavesAsBefore(t *testing.T) {
	f := newFixture(t, map[string]string{"only": "default"},
		[]runtime.Object{inst("plain", ""), inst("fanned", "tenant"), inst("plain2", "default")}, "tenant")

	f.reconcile("only")

	for _, n := range []string{"plain", "fanned", "plain2"} {
		got, ok := f.hubGet(n)
		if !ok || ownerOf(got) != sharedNS+"/only" {
			t.Errorf("%s: want stamped with %s/only, got %q (present=%v)", n, sharedNS, ownerOf(got), ok)
		}
	}
	if !f.mirrored("default", "plain") || !f.mirrored("default", "plain2") || !f.mirrored("tenant", "fanned") || f.mirrored("default", "fanned") {
		t.Errorf("mirroring must be what it was: unannotated and default-annotated to the default target, the other annotation to its target")
	}
	if ev := f.events(); len(ev) != 0 {
		t.Errorf("the one-definition case must raise no Event, got %v", ev)
	}

	f.deleteDefinition("only")
	f.reconcile("only")
	for _, n := range []string{"plain", "fanned", "plain2"} {
		if _, ok := f.hubGet(n); ok {
			t.Errorf("%s must be deleted by the teardown of the only definition", n)
		}
	}
	for _, tc := range [][2]string{{"default", "plain"}, {"default", "plain2"}, {"tenant", "fanned"}} {
		if f.mirrored(tc[0], tc[1]) {
			t.Errorf("mirror %s on %s must be torn down", tc[1], tc[0])
		}
	}
}

// Teardown attributes unlabelled compositions by the same function: the unambiguous one is deleted
// before it was ever stamped, the ambiguous one is kept.
func TestAttribution_TeardownOfUnstampedInstances(t *testing.T) {
	f := newFixture(t, map[string]string{"def-a": "target-a", "def-b": "target-b"},
		[]runtime.Object{inst("of-b", "target-b"), inst("of-a", "target-a"), inst("nobody", "")})
	f.deleteDefinition("def-b")
	f.reconcile("def-b")
	if _, ok := f.hubGet("of-b"); ok {
		t.Errorf("of-b is attributed to def-b by its target and must be deleted")
	}
	for _, n := range []string{"of-a", "nobody"} {
		if _, ok := f.hubGet(n); !ok {
			t.Errorf("%s is not def-b's and must survive", n)
		}
	}
}

// setStatus writes (written) or clears (not written) the generated Kind on a definition's status.
func (f *fixture) setStatus(name string, written bool) {
	f.t.Helper()
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := f.hub.Get(context.Background(), types.NamespacedName{Namespace: sharedNS, Name: name}, cd); err != nil {
		f.t.Fatalf("get %s: %v", name, err)
	}
	if written {
		cd.Status.ApiVersion, cd.Status.Kind, cd.Status.Resource = testAPIVersion, testKind, "portals"
	} else {
		cd.Status.ApiVersion, cd.Status.Kind, cd.Status.Resource = "", "", ""
	}
	if err := f.hub.Update(context.Background(), cd); err != nil {
		f.t.Fatalf("update %s: %v", name, err)
	}
}

// core-provider#822: b exists but its status is not written yet, so a's view of the Kind lists a alone.
// The single-definition fallback ("one definition of the Kind: an annotation naming another target is its
// own fan-out") then credited b's composition to a, and the stamp is permanent. A definition whose Kind is
// not known is an unknown candidate, not an absent one: the instance waits, is reported, and is credited
// to b once b's status appears.
func TestAttribution_822_UnknownDefinitionMeansWait(t *testing.T) {
	f := newFixture(t,
		map[string]string{"s10-remote-a": "s10-target-a", "s10-remote-b": "s10-target-b"},
		[]runtime.Object{inst("s10-comp-a", "s10-target-a"), inst("s10-comp-b", "s10-target-b")})
	f.setStatus("s10-remote-b", false)

	res, err := f.r.Reconcile(context.Background(), reconcileReq("s10-remote-a", sharedNS))
	if err != nil {
		t.Fatalf("reconcile a: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Errorf("an unattributed instance must be retried: no requeue")
	}
	for _, name := range []string{"s10-comp-a", "s10-comp-b"} {
		got, _ := f.hubGet(name)
		if o := ownerOf(got); o != "" {
			t.Errorf("%s must stay unattributed while s10-remote-b has no Kind, got owner %q", name, o)
		}
	}
	if f.mirrored("s10-target-a", "s10-comp-b") || f.mirrored("s10-target-b", "s10-comp-b") || f.mirrored("s10-target-a", "s10-comp-a") {
		t.Errorf("an unattributed composition must not be mirrored anywhere")
	}
	ev := strings.Join(f.events(), "\n")
	if !strings.Contains(ev, reasonCompositionsKept) || !strings.Contains(ev, "s10-comp-b") ||
		!strings.Contains(ev, "remote definition(s) "+sharedNS+"/s10-remote-b have no status.kind yet, so the owner cannot be determined") {
		t.Errorf("the unattributed composition must be reported like any other, got:\n%s", ev)
	}

	// b's status appears: both are credited, each to its own definition.
	f.setStatus("s10-remote-b", true)
	f.reconcile("s10-remote-a")
	f.reconcile("s10-remote-b")
	for name, want := range map[string]string{"s10-comp-a": sharedNS + "/s10-remote-a", "s10-comp-b": sharedNS + "/s10-remote-b"} {
		got, _ := f.hubGet(name)
		if ownerOf(got) != want {
			t.Errorf("%s owner %q, want %q once both definitions have a Kind", name, ownerOf(got), want)
		}
	}
	if !f.mirrored("s10-target-b", "s10-comp-b") || f.mirrored("s10-target-a", "s10-comp-b") {
		t.Errorf("s10-comp-b must reach spoke b only")
	}
}

// A teardown has the same incomplete view: with an unknown definition in the namespace an unlabelled
// instance is not provably the deleted definition's, so it is kept.
func TestAttribution_822_TeardownKeepsWhileUnknown(t *testing.T) {
	f := newFixture(t,
		map[string]string{"def-a": "target-a", "def-b": "target-b"},
		[]runtime.Object{inst("comp-a", "target-a")})
	f.setStatus("def-b", false)
	f.deleteDefinition("def-a")
	f.reconcile("def-a")
	if _, ok := f.hubGet("comp-a"); !ok {
		t.Errorf("an unlabelled composition must not be deleted by a teardown while another definition's Kind is unknown")
	}
}

// core-provider#822: each instance is reported under its own cause. A half-labelled one (one owner label
// of two) keeps the message of an unattributable instance while an unknown definition exists, and the
// unlabelled one that waits names the definition with no Kind.
func TestAttribution_822_ReportSplitsByCause(t *testing.T) {
	half := inst("half", "target-a")
	half.SetLabels(map[string]string{
		labels.CompositionVersionLabel:        testGVR.Version,
		labels.CompositionDefinitionNameLabel: "def-a",
	})
	f := newFixture(t,
		map[string]string{"def-a": "target-a", "def-b": "target-b"},
		[]runtime.Object{half, inst("plain", "target-a")})
	f.setStatus("def-b", false)
	f.reconcile("def-a")

	var waiting, other []string
	for _, e := range f.events() {
		switch {
		case strings.Contains(e, "waiting: remote definition(s) "+sharedNS+"/def-b have no status.kind yet"):
			waiting = append(waiting, e)
		case strings.Contains(e, "have no attributable owner"):
			other = append(other, e)
		}
	}
	if len(waiting) != 1 || !strings.Contains(waiting[0], "(plain)") || strings.Contains(waiting[0], "half") {
		t.Errorf("the unlabelled instance must be reported as waiting, alone, got %v", waiting)
	}
	if len(other) != 1 || !strings.Contains(other[0], "(half)") || strings.Contains(other[0], "plain") {
		t.Errorf("the half-labelled instance must keep its own message, alone, got %v", other)
	}
}
