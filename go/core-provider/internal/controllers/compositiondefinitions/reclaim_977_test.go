package compositiondefinitions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/apis"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	"github.com/krateo-platformops/provider-runtime/pkg/resource/fake"
	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #977. A controller left after Manual -> Automatic is retired by the leaked-controller reclaim (#327), which
// runs once, right after the prune that removed its version from the CRD. The state of the issue: one
// definition, one instance already labelled at the new version, the old version just pruned.
//
// The two views of that moment are two clients here, because they are two clients in the manager: `cached`
// is e.kube (the informer cache, which has not seen the prune and still lists the old version) and `live` is
// e.apiReader (the apiserver, which has).
const (
	r977Old = "v0-3-480"
	r977New = "v0-3-484"
)

// counting is a reader that counts the Gets that reach it.
type counting977 struct {
	client.Reader
	gets atomic.Int32
	err  error
}

func (c *counting977) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets.Add(1)
	if c.err != nil {
		return c.err
	}
	return c.Reader.Get(ctx, key, obj, opts...)
}

// listCounting977 is the manager's cached client as the reclaim sees it: its Deployment lists are counted.
type listCounting977 struct {
	client.Client
	lists atomic.Int32
}

func (c *listCounting977) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	if _, ok := l.(*appsv1.DeploymentList); ok {
		c.lists.Add(1)
	}
	return c.Client.List(ctx, l, opts...)
}

type world977 struct {
	e        *external
	cached   *listCounting977
	live     *counting977
	dynLists *atomic.Int32
	cd       *compositiondefinitionsv1alpha1.CompositionDefinition
	staleCRD *apiextensionsv1.CustomResourceDefinition // the cache's copy at the moment of the prune
	// crd is the CRD a LATER Observe pass holds: the cache has caught up with the prune.
	crd        *apiextensionsv1.CustomResourceDefinition
	liveClient client.Client
}

type opt977 func(*w977cfg)

type w977cfg struct {
	cachedCRD, liveCRD *apiextensionsv1.CustomResourceDefinition
	observedCRD        *apiextensionsv1.CustomResourceDefinition // what Observe holds; the live one when unset
	deps               []*appsv1.Deployment
	comps              []*unstructured.Unstructured
	others             []client.Object
}

func withObservedCRD977(c *apiextensionsv1.CustomResourceDefinition) opt977 {
	return func(w *w977cfg) { w.observedCRD = c }
}
func withComps977(c ...*unstructured.Unstructured) opt977 { return func(w *w977cfg) { w.comps = c } }
func withDeps977(d ...*appsv1.Deployment) opt977          { return func(w *w977cfg) { w.deps = d } }
func withOthers977(o ...client.Object) opt977             { return func(w *w977cfg) { w.others = o } }
func withCRDs977(cached, live *apiextensionsv1.CustomResourceDefinition) opt977 {
	return func(w *w977cfg) { w.cachedCRD, w.liveCRD = cached, live }
}

// newWorld977 builds the issue's state: the cache still lists the old version, the apiserver does not; the
// old controller's Deployment and the current one's are there; one instance is labelled at the new version.
func newWorld977(t *testing.T, opts ...opt977) *world977 {
	t.Helper()
	prev := ManagementNamespace
	ManagementNamespace = leakNS
	t.Cleanup(func() { ManagementNamespace = prev })

	cfg := &w977cfg{
		cachedCRD: leakCRD(r977New, r977Old, "vacuum"),
		liveCRD:   leakCRD(r977New, "vacuum"),
		deps:      []*appsv1.Deployment{leakDeploy("installers-" + r977New + "-controller"), leakDeploy("installers-" + r977Old + "-controller")},
		comps:     []*unstructured.Unstructured{leakComposition("installer", r977New)},
	}
	for _, o := range opts {
		o(cfg)
	}
	build := func(crd *apiextensionsv1.CustomResourceDefinition, withDeps bool) client.Client {
		b := clientfake.NewClientBuilder().WithScheme(leakScheme(t))
		if crd != nil {
			b = b.WithObjects(crd.DeepCopy())
		}
		if withDeps {
			for _, d := range cfg.deps {
				b = b.WithObjects(d.DeepCopy())
			}
			for _, o := range cfg.others {
				b = b.WithObjects(o.DeepCopyObject().(client.Object))
			}
		}
		return b.Build()
	}
	if cfg.observedCRD == nil {
		cfg.observedCRD = cfg.liveCRD
	}
	cached := &listCounting977{Client: build(cfg.cachedCRD, true)}
	liveClient := build(cfg.liveCRD, false)
	live := &counting977{Reader: liveClient}

	dynObjs := make([]runtime.Object, 0, len(cfg.comps))
	for _, c := range cfg.comps {
		dynObjs = append(dynObjs, c.DeepCopy())
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{leakGVR(): "InstallerList"}, dynObjs...)
	var dynLists atomic.Int32
	dyn.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		dynLists.Add(1)
		return false, nil, nil
	})

	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: "installer", Namespace: leakNS}}
	cd.Status.ApiVersion = leakGroup + "/" + r977New
	cd.Status.Kind = "Installer"
	return &world977{
		e: &external{
			kube: cached, mgmt: cached, apiReader: live, dynamic: dyn,
		},
		cached: cached, live: live, dynLists: &dynLists, cd: cd, staleCRD: cfg.cachedCRD, crd: cfg.observedCRD, liveClient: liveClient,
	}
}

func (w *world977) gvk() schema.GroupVersionKind { return leakGVK(r977New) }

func (w *world977) retireRecorder(failOn ...string) (func(context.Context, schema.GroupVersionResource) error, *[]string) {
	var got []string
	return func(ctx context.Context, g schema.GroupVersionResource) error {
		got = append(got, g.Version)
		if slices.Contains(failOn, g.Version) {
			return errors.New("drain timed out")
		}
		// What retirement does to the world Observe reads: the Deployment goes.
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "installers-" + g.Version + "-controller", Namespace: leakNS}}
		return client.IgnoreNotFound(w.cached.Delete(ctx, d))
	}, &got
}

// THE REPRODUCTION. The reclaim decides against the CRD it reads. Through the cache that CRD still lists the
// pruned version, so the old controller is kept as version-still-on-crd and nothing retires it. Read live,
// the same call retires it.
//
// The differential is the point: the SAME world, the SAME call, and only the reader differs. With no
// apiReader the reclaim reads e.kube, which is what it did before #977 (and what a remote definition's
// direct client is).
func TestReclaim977_StaleCachedCRDKeepsTheOldController(t *testing.T) {
	ctx := context.Background()

	t.Run("read through the stale cache: kept, nothing retired (the defect)", func(t *testing.T) {
		w := newWorld977(t)
		w.e.apiReader = nil
		retire, calls := w.retireRecorder()
		reclaimed, failed, kept, err := w.e.reclaimLeakedControllers(ctx, w.gvk(), leakGVR(), "installer", leakNS, []string{leakNS}, retire)
		if err != nil || len(failed) != 0 {
			t.Fatalf("err=%v failed=%v", err, failed)
		}
		if len(*calls) != 0 || len(reclaimed) != 0 {
			t.Fatalf("retired %v: the premise is that the stale copy hides the prune", *calls)
		}
		if !slices.Contains(kept, r977Old+":version-still-on-crd") {
			t.Fatalf("kept = %v, want %s:version-still-on-crd: the stale copy must be the reason, or this reproduces nothing", kept, r977Old)
		}
	})

	t.Run("read live: the old controller is retired, the current one is not", func(t *testing.T) {
		w := newWorld977(t)
		retire, calls := w.retireRecorder()
		reclaimed, failed, _, err := w.e.reclaimLeakedControllers(ctx, w.gvk(), leakGVR(), "installer", leakNS, []string{leakNS}, retire)
		if err != nil || len(failed) != 0 {
			t.Fatalf("err=%v failed=%v", err, failed)
		}
		if !slices.Equal(*calls, []string{r977Old}) || !slices.Equal(reclaimed, []string{"installers-" + r977Old + "-controller"}) {
			t.Fatalf("retired %v reclaimed %v, want exactly %s", *calls, reclaimed, r977Old)
		}
	})

	// A remote definition's e.kube is already a direct client to the target; its apiReader is the HUB's
	// reader and must not be consulted for the target's CRD.
	t.Run("a remote definition reads e.kube, never the hub's reader", func(t *testing.T) {
		w := newWorld977(t)
		w.e.remote = true
		w.e.mgmtDynamic = nil
		retire, calls := w.retireRecorder()
		_, _, kept, err := w.e.reclaimLeakedControllers(ctx, w.gvk(), leakGVR(), "installer", leakNS, []string{leakNS}, retire)
		if err != nil || len(*calls) != 0 || !slices.Contains(kept, r977Old+":version-still-on-crd") {
			t.Fatalf("err=%v retired=%v kept=%v: a remote definition must read its own e.kube", err, *calls, kept)
		}
		if w.live.gets.Load() != 0 {
			t.Fatalf("the hub's reader was asked %d times for the target's CRD", w.live.gets.Load())
		}
	})
}

// A live read that fails retires nothing, and says so as an error (Update logs it): "could not read" is not
// "the version is gone".
func TestReclaim977_ALiveReadErrorRetiresNothing(t *testing.T) {
	w := newWorld977(t)
	w.live.err = errors.New("apiserver unavailable")
	retire, calls := w.retireRecorder()
	_, _, _, err := w.e.reclaimLeakedControllers(context.Background(), w.gvk(), leakGVR(), "installer", leakNS, []string{leakNS}, retire)
	if err == nil || !strings.Contains(err.Error(), "apiserver unavailable") {
		t.Fatalf("err = %v, want the read error", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("retired %v after a failed read", *calls)
	}
}

// Observe drives the reclaim: not up to date while Update would retire something, up to date after Update has.
func TestObserveLeftover977_DrivesTheReclaimToCompletion(t *testing.T) {
	ctx := context.Background()
	w := newWorld977(t)
	if !w.e.observeLeftoverController(ctx, w.cd, w.gvk(), leakGVR(), w.crd) {
		t.Fatal("a leftover controller for a pruned version must report not up to date")
	}
	// Update's reclaim, the predicate Observe asked, retires it.
	retire, calls := w.retireRecorder()
	if _, _, _, err := w.e.reclaimLeakedControllers(ctx, w.gvk(), leakGVR(), "installer", leakNS, []string{leakNS}, retire); err != nil || !slices.Equal(*calls, []string{r977Old}) {
		t.Fatalf("Update's reclaim retired %v (err %v), want [%s]", *calls, err, r977Old)
	}
	if w.e.observeLeftoverController(ctx, w.cd, w.gvk(), leakGVR(), w.crd) {
		t.Fatal("after Update retired it, Observe must report up to date")
	}
}

// Every refusal of the predicate holds through the Observe path: a refused leftover leaves the definition up
// to date, so Observe never re-drives an Update that would retire nothing.
func TestObserveLeftover977_EveryRefusalHolds(t *testing.T) {
	ctx := context.Background()
	foreign := argsDeploy("installers-"+r977Old+"-controller", "-group=github.ogen.krateo.io", "-resource=repoes", "-version=v1alpha1")
	other := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "elsewhere"}}
	other.Status.ApiVersion = leakGroup + "/" + r977Old
	other.Status.Kind = "Installer"
	current := leakDeploy("installers-" + r977New + "-controller")

	for _, tc := range []struct {
		name string
		opts []opt977
	}{
		{"an instance no version label accounts for", []opt977{withComps977(leakComposition("installer", r977New), leakComposition("straggler", r977Old))}},
		{"an instance with no version label", []opt977{withComps977(leakComposition("installer", r977New), leakComposition("mystery", ""))}},
		// Observe's cached copy lags the OTHER way here (it lacks the version the apiserver still has), so a
		// candidate exists and only the live read can refuse it.
		{"a version still on the live CRD", []opt977{withCRDs977(leakCRD(r977New, "vacuum"), leakCRD(r977New, r977Old, "vacuum")), withObservedCRD977(leakCRD(r977New, "vacuum"))}},
		{"a version another definition references", []opt977{withOthers977(other)}},
		{"a Deployment that is another owner's", []opt977{withDeps977(current, foreign)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld977(t, tc.opts...)
			if w.e.observeLeftoverController(ctx, w.cd, w.gvk(), leakGVR(), w.crd) {
				t.Fatalf("Observe drove a reclaim the predicate refuses")
			}
			// The same world through the predicate itself: it retires nothing, so Observe and Update agree.
			retire, calls := w.retireRecorder()
			if _, _, _, err := w.e.reclaimLeakedControllers(ctx, w.gvk(), leakGVR(), "installer", leakNS, []string{leakNS}, retire); err != nil || len(*calls) != 0 {
				t.Fatalf("Update's reclaim retired %v (err %v) where Observe saw nothing to retire", *calls, err)
			}
		})
	}

	// The control: the same refusing worlds minus their refusal DO drive, so the cases above are not
	// passing because Observe never drives at all (TestObserveLeftover977_DrivesTheReclaimToCompletion).
}

// The same gates as Update: a definition Update would not act on is not driven.
func TestObserveLeftover977_GatesMatchUpdate(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		shape func(*world977)
	}{
		{"remote", func(w *world977) { w.e.remote = true }},
		{"paused", func(w *world977) { w.cd.SetAnnotations(map[string]string{"krateo.io/paused": "true"}) }},
		{"management policy without update", func(w *world977) { w.cd.SetAnnotations(map[string]string{"krateo.io/management-policy": "observe"}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld977(t)
			tc.shape(w)
			if w.e.observeLeftoverController(ctx, w.cd, w.gvk(), leakGVR(), w.crd) {
				t.Fatal("driven where Update would not act")
			}
			if w.live.gets.Load() != 0 || w.dynLists.Load() != 0 {
				t.Fatalf("a gated definition made live calls: crd gets %d, instance lists %d", w.live.gets.Load(), w.dynLists.Load())
			}
		})
	}
}

// Cheap first: a definition with nothing left over makes no live call at all, and only the cached Deployment
// list. A candidate Deployment is what buys the live CRD read and the instance list.
func TestObserveLeftover977_NothingLeftOverCostsNoLiveCall(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		opts []opt977
	}{
		{"only the current controller", []opt977{withDeps977(leakDeploy("installers-" + r977New + "-controller")), withCRDs977(leakCRD(r977New, "vacuum"), leakCRD(r977New, "vacuum"))}},
		{"an old controller whose version the CRD still carries", []opt977{withCRDs977(leakCRD(r977New, r977Old, "vacuum"), leakCRD(r977New, r977Old, "vacuum"))}},
		{"no controller at all", []opt977{withDeps977()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld977(t, tc.opts...)
			if w.e.observeLeftoverController(ctx, w.cd, w.gvk(), leakGVR(), w.crd) {
				t.Fatal("nothing to retire, yet not up to date")
			}
			if g, l := w.live.gets.Load(), w.dynLists.Load(); g != 0 || l != 0 {
				t.Fatalf("live calls with nothing left over: CRD gets %d, instance lists %d, want 0 and 0", g, l)
			}
			if w.cached.lists.Load() == 0 {
				t.Fatal("the cheap check did not even look at the Deployments: the zero above is an instrument that sees nothing")
			}
		})
	}

	t.Run("control: a candidate Deployment is what buys the live reads", func(t *testing.T) {
		w := newWorld977(t)
		if !w.e.observeLeftoverController(ctx, w.cd, w.gvk(), leakGVR(), w.crd) {
			t.Fatal("premise: this world has a leftover")
		}
		if g, l := w.live.gets.Load(), w.dynLists.Load(); g != 1 || l < 1 {
			t.Fatalf("CRD gets %d (want 1), instance lists %d (want >= 1): the counters do not see the live calls", g, l)
		}
	})
}

// Observe's own CRD is the cache's. While it still lists the pruned version there is no candidate, no live
// call and no drive; the pass after the cache catches up drives it. That is the convergence #977 adds.
func TestObserveLeftover977_AStaleObservedCRDWaitsForTheCacheToCatchUp(t *testing.T) {
	ctx := context.Background()
	w := newWorld977(t, withObservedCRD977(leakCRD(r977New, r977Old, "vacuum")))
	if w.e.observeLeftoverController(ctx, w.cd, w.gvk(), leakGVR(), w.crd) {
		t.Fatal("driven off a CRD that still lists the version")
	}
	if g, l := w.live.gets.Load(), w.dynLists.Load(); g != 0 || l != 0 {
		t.Fatalf("live calls while the cached CRD still lists the version: CRD gets %d, instance lists %d", g, l)
	}
	if !w.e.observeLeftoverController(ctx, w.cd, w.gvk(), leakGVR(), w.liveCRDNow()) {
		t.Fatal("the pass after the cache caught up must drive the reclaim")
	}
}

func (w *world977) liveCRDNow() *apiextensionsv1.CustomResourceDefinition {
	return leakCRD(r977New, "vacuum")
}

// A check that cannot be made changes nothing: the pass is not failed and the answer is "up to date", so Ready
// is untouched; the next pass asks again.
func TestObserveLeftover977_AFailedCheckIsNotAFailedPass(t *testing.T) {
	w := newWorld977(t)
	w.live.err = errors.New("apiserver unavailable")
	if w.e.observeLeftoverController(context.Background(), w.cd, w.gvk(), leakGVR(), w.crd) {
		t.Fatal("an unreadable CRD must not drive a retirement")
	}
}

// The wiring of the drive onto Observe's verdict: observeControllerAndLeftover only ever turns an up-to-date
// answer into a not-up-to-date one, and leaves Ready exactly as observeController set it.
func TestObserveControllerAndLeftover977_ReadyIsUntouched(t *testing.T) {
	ctx := context.Background()
	run := func(w *world977) (reconciler.ExternalObservation, rtv1.Condition) {
		t.Helper()
		// The current controller must be a Deployment observeController can judge: one that is not rolling out.
		cur := &appsv1.Deployment{}
		if err := w.cached.Get(ctx, types.NamespacedName{Namespace: leakNS, Name: "installers-" + r977New + "-controller"}, cur); err != nil {
			t.Fatal(err)
		}
		obs, err := w.e.observeControllerAndLeftover(ctx, w.cd, w.gvk(), leakGVR(), w.crd, compositiondefinitionsv1alpha1.ControllerStatus{Namespace: leakNS})
		if err != nil {
			t.Fatalf("observeControllerAndLeftover: %v", err)
		}
		return obs, w.cd.GetCondition(rtv1.TypeReady)
	}

	with := newWorld977(t)
	obsWith, readyWith := run(with)
	without := newWorld977(t, withDeps977(leakDeploy("installers-"+r977New+"-controller")), withCRDs977(leakCRD(r977New, "vacuum"), leakCRD(r977New, "vacuum")))
	obsWithout, readyWithout := run(without)

	if !obsWithout.ResourceUpToDate {
		t.Skipf("premise: the bare controller must judge up to date for this to say anything (Ready %v)", readyWithout)
	}
	if obsWith.ResourceUpToDate {
		t.Fatal("a leftover controller must make the pass not up to date")
	}
	if readyWith.Status != readyWithout.Status || readyWith.Reason != readyWithout.Reason || readyWith.Message != readyWithout.Message {
		t.Fatalf("Ready changed because of a leftover controller:\n with:    %+v\n without: %+v", readyWith, readyWithout)
	}
}

// A retirement that fails every time is paced by the runtime, not by a loop of ours. Update's reclaim never
// returns the failure (it is logged), so the runtime sees a successful Update and requeues after the poll
// interval; an error would instead take the rate-limited backoff. Run against the REAL reconciler, with the
// real predicate on Observe's side and a retirement that always fails on Update's: one Reconcile is one
// Observe and one Update, and the next pass is a poll interval away.
func TestObserveLeftover977_AFailingRetirementIsPacedByThePollInterval(t *testing.T) {
	const poll = 7 * time.Minute
	w := newWorld977(t)
	s := runtime.NewScheme()
	if err := apis.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "installer", Namespace: leakNS, Finalizers: []string{reconciler.QualifiedFinalizerName}},
	}
	cd.Status.ApiVersion = leakGroup + "/" + r977New
	cd.Status.Kind = "Installer"
	cli := clientfake.NewClientBuilder().WithScheme(s).WithObjects(cd).WithStatusSubresource(cd).Build()

	var observes, updates, retries atomic.Int32
	r := reconciler.NewReconciler(&fake.Manager{Client: cli, Scheme: s},
		resource.ManagedKind(compositiondefinitionsv1alpha1.CompositionDefinitionGroupVersionKind),
		reconciler.WithPollInterval(poll),
		reconciler.WithExternalConnecter(reconciler.ExternalConnectorFn(func(context.Context, resource.Managed) (reconciler.ExternalClient, error) {
			return reconciler.ExternalClientFns{
				ObserveFn: func(ctx context.Context, mg resource.Managed) (reconciler.ExternalObservation, error) {
					observes.Add(1)
					c := mg.(*compositiondefinitionsv1alpha1.CompositionDefinition)
					return reconciler.ExternalObservation{ResourceExists: true,
						ResourceUpToDate: !w.e.observeLeftoverController(ctx, c, w.gvk(), leakGVR(), w.crd)}, nil
				},
				UpdateFn: func(ctx context.Context, _ resource.Managed) error {
					updates.Add(1)
					// Update's reclaim: a failing retirement is reported in `failed`, never returned.
					_, failed, _, err := w.e.reclaimLeakedControllers(ctx, w.gvk(), leakGVR(), "installer", leakNS, []string{leakNS},
						func(context.Context, schema.GroupVersionResource) error {
							retries.Add(1)
							return errors.New("drain timed out")
						})
					if err != nil || len(failed) != 1 {
						t.Errorf("reclaim: err=%v failed=%v, want one failed retirement and no error", err, failed)
					}
					return nil
				},
			}, nil
		})),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: leakNS, Name: "installer"}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if observes.Load() != 1 || updates.Load() != 1 || retries.Load() != 1 {
		t.Fatalf("observes=%d updates=%d retries=%d, want 1 of each: the failing retirement must not loop inside a pass", observes.Load(), updates.Load(), retries.Load())
	}
	if res.RequeueAfter != poll {
		t.Fatalf("RequeueAfter=%s, want the poll interval %s: nothing else may bring the next attempt sooner", res.RequeueAfter, poll)
	}
}
