//go:build envtest

package compositiondefinitions

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// core-provider#901 on a real apiserver: ControllerProfile admission, the render a profile causes, what an
// edit, a deletion and a late creation do, and a pool member. The definition is reconciled through
// provider-runtime's reconciler and the real connector (env644).

var profileGVK901 = schema.GroupVersionKind{Group: "core.krateo.io", Version: "v1alpha1", Kind: "ControllerProfile"}

func (e *env644) profile901(t *testing.T, name string, spec compositiondefinitionsv1alpha1.ControllerProfileSpec) *compositiondefinitionsv1alpha1.ControllerProfile {
	t.Helper()
	p := &compositiondefinitionsv1alpha1.ControllerProfile{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
	if err := e.c.cl.Create(context.Background(), p); err != nil {
		t.Fatalf("creating profile %s: %v", name, err)
	}
	t.Cleanup(func() { _ = e.c.cl.Delete(context.Background(), p) })
	return p
}

func (e *env644) editProfile901(t *testing.T, name string, f func(*compositiondefinitionsv1alpha1.ControllerProfileSpec)) {
	t.Helper()
	p := &compositiondefinitionsv1alpha1.ControllerProfile{}
	if err := e.c.cl.Get(context.Background(), types.NamespacedName{Name: name}, p); err != nil {
		t.Fatal(err)
	}
	f(&p.Spec)
	if err := e.c.cl.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func fromLimit901() *compositiondefinitionsv1alpha1.GoMemLimit {
	f := compositiondefinitionsv1alpha1.GoMemLimitFromLimit
	return &compositiondefinitionsv1alpha1.GoMemLimit{From: &f}
}

func spec901(timeout string, history int32, mem *compositiondefinitionsv1alpha1.GoMemLimit, resync string) compositiondefinitionsv1alpha1.ControllerProfileSpec {
	return compositiondefinitionsv1alpha1.ControllerProfileSpec{
		Helm:      &compositiondefinitionsv1alpha1.ControllerProfileHelm{Timeout: &timeout, MaxHistory: &history},
		Runtime:   &compositiondefinitionsv1alpha1.ControllerProfileRuntime{GoMemLimit: mem},
		Reconcile: &compositiondefinitionsv1alpha1.ControllerProfileReconcile{ResyncInterval: &resync},
	}
}

// controller901 is the definition's controller Deployment and env ConfigMap, as they are live.
func (d *cd644) controller901() (appsv1.Deployment, corev1.ConfigMap) {
	d.t.Helper()
	ctx := context.Background()
	cd := d.cd()
	gv, err := schema.ParseGroupVersion(cd.Status.ApiVersion)
	if err != nil {
		d.t.Fatalf("status.apiVersion %q: %v", cd.Status.ApiVersion, err)
	}
	gvr := gv.WithResource(cd.Status.Resource)
	var cm corev1.ConfigMap
	if err := d.e.c.cl.Get(ctx, types.NamespacedName{Namespace: self642NS, Name: deploy.MemberEnvConfigMapName(gvr)}, &cm); err != nil {
		d.t.Fatalf("the controller's env ConfigMap: %v", err)
	}
	var deps appsv1.DeploymentList
	if err := d.e.c.cl.List(ctx, &deps, client.InNamespace(self642NS), client.MatchingLabels{
		"app.kubernetes.io/component": "controller", "app.kubernetes.io/instance": cd.Status.Resource}); err != nil {
		d.t.Fatal(err)
	}
	if len(deps.Items) != 1 {
		d.t.Fatalf("%d controller Deployments for %s, want 1", len(deps.Items), cd.Status.Resource)
	}
	return deps.Items[0], cm
}

func envOf901(dep appsv1.Deployment, name string) (corev1.EnvVar, bool) {
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		if e.Name == name {
			return e, true
		}
	}
	return corev1.EnvVar{}, false
}

func (d *cd644) wantProfile901(when string, want cdreason.Reason) {
	d.t.Helper()
	c := d.cd().GetCondition(cdreason.TypeControllerProfileResolved)
	if !want.Is(c) {
		d.t.Fatalf("%s: ControllerProfileResolved = %s/%s (%s), want %s/%s", when, c.Status, c.Reason, c.Message, want.Status(), want)
	}
}

// The CRD is served, a valid profile is accepted, and the schema refuses what it must: an unknown key under
// strict field validation (what kubectl sends), a Kubernetes quantity or both or neither of from and size, a
// maxHistory below 2, and a bad name on the definition's reference.
func TestEnvtest_901_AdmissionOfProfilesAndTheReference(t *testing.T) {
	t.Attr("okf-feature", "controller-profile")
	e := start644(t)
	ctx := context.Background()
	e.profile901(t, "ok", spec901("30m", 2, fromLimit901(), "10m"))

	raw := func(name string, spec map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		u.SetGroupVersionKind(profileGVK901)
		u.SetName(name)
		return u
	}
	strict := client.FieldValidation("Strict")
	refuse := func(name string, spec map[string]any, opts ...client.CreateOption) {
		t.Helper()
		err := e.c.cl.Create(ctx, raw(name, spec), opts...)
		if err == nil {
			_ = e.c.cl.Delete(ctx, raw(name, spec))
			t.Errorf("%s %v was accepted", name, spec)
			return
		}
		if !apierrors.IsInvalid(err) && !apierrors.IsBadRequest(err) {
			t.Errorf("%s: refused with %v, want Invalid", name, err)
		}
	}
	refuse("unknown-key", map[string]any{"helm": map[string]any{"timeout": "1m", "bogus": "x"}}, strict)
	refuse("unknown-group", map[string]any{"bogus": map[string]any{}}, strict)
	refuse("quantity", map[string]any{"runtime": map[string]any{"goMemLimit": map[string]any{"size": "128Mi"}}})
	refuse("both", map[string]any{"runtime": map[string]any{"goMemLimit": map[string]any{"size": "1GiB", "from": "limit"}}})
	refuse("neither", map[string]any{"runtime": map[string]any{"goMemLimit": map[string]any{}}})
	refuse("from-foo", map[string]any{"runtime": map[string]any{"goMemLimit": map[string]any{"from": "foo"}}})
	refuse("history-1", map[string]any{"helm": map[string]any{"maxHistory": int64(1)}})
	refuse("timeout-0", map[string]any{"helm": map[string]any{"timeout": "0s"}})
	refuse("resync-garbage", map[string]any{"reconcile": map[string]any{"resyncInterval": "often"}})

	// Control: every accepted shape is accepted, so a refusal above is the rule's, not the client's.
	for name, spec := range map[string]map[string]any{
		"size-ok": {"runtime": map[string]any{"goMemLimit": map[string]any{"size": "384MiB"}}},
		"from-ok": {"runtime": map[string]any{"goMemLimit": map[string]any{"from": "request"}}},
		"empty":   {},
	} {
		if err := e.c.cl.Create(ctx, raw(name, spec), strict); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	// Without strict validation an unknown key is PRUNED, never stored.
	pruned := raw("pruned", map[string]any{"helm": map[string]any{"timeout": "1m", "bogus": "x"}})
	if err := e.c.cl.Create(ctx, pruned); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := unstructured.NestedString(pruned.Object, "spec", "helm", "bogus"); found {
		t.Errorf("an unknown key was stored: %v", pruned.Object["spec"])
	}

	// The reference on a definition: a DNS-1123 name; existing definitions (no reference) still validate.
	e.charts.add(t, "refs", "1.0.0", `{"type":"object"}`)
	for _, bad := range []string{"Big", "-a", "a_b", ""} {
		cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: "bad", Namespace: self642CDNS},
			Spec: compositiondefinitionsv1alpha1.CompositionDefinitionSpec{
				Chart:      &compositiondefinitionsv1alpha1.ChartInfo{Url: e.charts.url("refs", "1.0.0"), Version: "1.0.0"},
				Controller: &compositiondefinitionsv1alpha1.ControllerConfig{Profile: &bad}}}
		if err := e.c.cl.Create(ctx, cd); err == nil {
			_ = e.c.cl.Delete(ctx, cd)
			t.Errorf("profile reference %q was accepted", bad)
		}
	}
	e.define(t, "refs", "no-ref", nil)
	e.define(t, "refs", "dotted", func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Controller = &compositiondefinitionsv1alpha1.ControllerConfig{Profile: ptr.To("team-a.big")}
	})
}

// A definition with a profile is rendered with the profile's values; the definition's own field beats it;
// an edit of the profile re-renders the controller; a deletion reports NotFound and leaves the controller
// exactly as it was, also across an update of the definition.
func TestEnvtest_901_ProfileRendersEditsAndDeletion(t *testing.T) {
	t.Attr("okf-feature", "controller-profile")
	e := start644(t)
	e.charts.add(t, "profiled", "1.0.0", `{"type":"object"}`)
	e.profile901(t, "large", spec901("30m", 4, fromLimit901(), "10m"))
	d := e.define(t, "profiled", "profiled", func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Controller = &compositiondefinitionsv1alpha1.ControllerConfig{Profile: ptr.To("large")}
	})
	d.rest(8)

	d.wantProfile901("after the first deploy", cdreason.ControllerProfileResolved)
	dep, cm := d.controller901()
	if got := resyncOf901(dep); got != "10m" {
		t.Errorf("-resync-interval = %q, want the profile's 10m", got)
	}
	if g, ok := envOf901(dep, "GOMEMLIMIT"); !ok || g.ValueFrom == nil || g.ValueFrom.ResourceFieldRef.Resource != "limits.memory" {
		t.Errorf("GOMEMLIMIT = %+v (%v), want a reference to limits.memory", g, ok)
	}
	if cm.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"] != "30m" || cm.Data["HELM_MAX_HISTORY"] != "4" {
		t.Errorf("helm settings = %q / %q, want 30m / 4", cm.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"], cm.Data["HELM_MAX_HISTORY"])
	}
	if rec := d.cd().Status.AppliedControllerProfile; rec == nil || rec.Name != "large" || rec.HelmMaxHistory != 4 {
		t.Errorf("status.appliedControllerProfile = %+v", rec)
	}

	// Edit: a size instead of from, a new timeout. The controller is re-rendered.
	before := dep.Generation
	e.editProfile901(t, "large", func(s *compositiondefinitionsv1alpha1.ControllerProfileSpec) {
		s.Helm.Timeout = ptr.To("45m")
		s.Runtime.GoMemLimit = &compositiondefinitionsv1alpha1.GoMemLimit{Size: ptr.To("384MiB")}
	})
	d.rest(8)
	dep, cm = d.controller901()
	if g, ok := envOf901(dep, "GOMEMLIMIT"); !ok || g.Value != "384MiB" {
		t.Errorf("after the edit GOMEMLIMIT = %+v (%v), want 384MiB", g, ok)
	}
	if cm.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"] != "45m" {
		t.Errorf("after the edit the helm timeout = %q, want 45m", cm.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"])
	}
	if dep.Generation == before {
		t.Errorf("the Deployment was not re-rendered by the profile edit (generation %d)", dep.Generation)
	}
	d.wantProfile901("after the edit", cdreason.ControllerProfileResolved)

	// Precedence: the definition's own resyncInterval beats the profile's.
	d.edit(func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Controller.ResyncInterval = ptr.To("2m")
	})
	d.rest(8)
	dep, _ = d.controller901()
	if got := resyncOf901(dep); got != "2m" {
		t.Errorf("-resync-interval = %q, want the definition's own 2m over the profile's 10m", got)
	}
	d.edit(func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Controller.ResyncInterval = nil
	})
	d.rest(8)

	// Deletion: NotFound, present, and the controller is untouched.
	held, heldCM := d.controller901()
	if err := e.c.cl.Delete(context.Background(), &compositiondefinitionsv1alpha1.ControllerProfile{ObjectMeta: metav1.ObjectMeta{Name: "large"}}); err != nil {
		t.Fatal(err)
	}
	for range 3 { // every pass, not only the first one
		if _, err := d.pass(); err != nil {
			t.Fatal(err)
		}
		d.wantProfile901("after the profile is deleted", cdreason.ControllerProfileNotFound)
	}
	now, nowCM := d.controller901()
	if now.Generation != held.Generation || !reflect.DeepEqual(now.Spec.Template, held.Spec.Template) || !reflect.DeepEqual(nowCM.Data, heldCM.Data) {
		t.Errorf("a deleted profile re-rendered the controller (generation %d -> %d)", held.Generation, now.Generation)
	}
	if got := d.cond("Ready"); got != "True/Available" {
		t.Errorf("Ready = %s: the profile condition must not feed Ready", got)
	}

	// An edit of the definition while the profile is gone still holds the profile's last settings.
	d.edit(func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Controller.Workers = ptr.To(int32(3))
	})
	d.rest(8)
	again, againCM := d.controller901()
	if g, _ := envOf901(again, "GOMEMLIMIT"); g.Value != "384MiB" || againCM.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"] != "45m" {
		t.Errorf("an update with the profile gone dropped its settings: GOMEMLIMIT %+v, timeout %q", g, againCM.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"])
	}
	d.wantProfile901("after the definition changed", cdreason.ControllerProfileNotFound)

	// The profile comes back (Invalid cannot be reached here: the CRD's schema refuses what Validate
	// refuses, and the unit tests hold the Invalid arm).
	e.profile901(t, "large", spec901("50m", 4, nil, "10m"))
	d.rest(8)
	d.wantProfile901("recreated", cdreason.ControllerProfileResolved)
	if _, c := d.controller901(); c.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"] != "50m" {
		t.Errorf("the recreated profile's timeout = %q, want 50m", c.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"])
	}
}

func resyncOf901(dep appsv1.Deployment) string {
	for _, a := range dep.Spec.Template.Spec.Containers[0].Args {
		if len(a) > len("-resync-interval=") && a[:len("-resync-interval=")] == "-resync-interval=" {
			return a[len("-resync-interval="):]
		}
	}
	return ""
}

// A definition whose profile does not exist when its controller is first rendered is deployed with the
// chart's values and reports NotFound; creating the profile afterwards is seen by a watch that delivers
// CREATE, wakes the definition with no edit of it, and the next pass renders the controller with the
// profile's values and clears the condition. The sources are the real ones (definitionControllerBuilder,
// IndexControllerProfiles) against a recording reconciler.
func TestEnvtest_901_AProfileCreatedAfterItsDefinitionWakesIt(t *testing.T) {
	e := start644(t)
	e.charts.add(t, "late", "1.0.0", `{"type":"object"}`)
	d := e.define(t, "late", "late", func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Controller = &compositiondefinitionsv1alpha1.ControllerConfig{Profile: ptr.To("later")}
	})
	d.rest(8)
	d.wantProfile901("first deploy, profile missing", cdreason.ControllerProfileNotFound)
	dep, cm := d.controller901()
	if _, ok := cm.Data["HELM_MAX_HISTORY"]; ok || cm.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"] != "15m" {
		t.Fatalf("first deploy with a missing profile: %v, want the chart's values", cm.Data)
	}
	if g, _ := envOf901(dep, "GOMEMLIMIT"); g.ValueFrom == nil || g.ValueFrom.ResourceFieldRef.Resource != "requests.memory" {
		t.Fatalf("first deploy GOMEMLIMIT = %+v, want the chart's request", g)
	}
	if d.cd().Status.AppliedControllerProfile != nil {
		t.Fatalf("status.appliedControllerProfile = %+v with nothing applied", d.cd().Status.AppliedControllerProfile)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr, err := ctrl.NewManager(e.c.cfg, ctrl.Options{Scheme: scheme885b(t), Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	woken := 0
	rec := reconcile.Func(func(_ context.Context, r reconcile.Request) (reconcile.Result, error) {
		if r.NamespacedName == d.key {
			mu.Lock()
			woken++
			mu.Unlock()
		}
		return reconcile.Result{}, nil
	})
	count := func() int { mu.Lock(); defer mu.Unlock(); return woken }
	if err := IndexControllerProfiles(ctx, mgr); err != nil {
		t.Fatal(err)
	}
	leases := newLeaseClock(nil, deploy.OwnershipLeaseTimings{Duration: 30 * time.Second, RenewDeadline: 20 * time.Second, RetryPeriod: 5 * time.Second})
	if err := definitionControllerBuilder(mgr, "cd-wake-901", Options{}, mgr.GetClient(), leases).Complete(rec); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("cache did not sync")
	}
	eventually691(t, "the definition's initial reconcile", func() bool { return count() >= 1 })
	time.Sleep(2 * time.Second)
	before := count()

	e.profile901(t, "later", spec901("40m", 5, nil, "7m"))
	eventually691(t, "a profile created after its definition wakes the definition (no poll runs here)", func() bool { return count() > before })

	// The woken pass: no edit of the definition, and the controller follows the profile.
	generation := d.cd().Generation
	d.rest(8)
	d.wantProfile901("after the profile was created", cdreason.ControllerProfileResolved)
	dep, cm = d.controller901()
	if cm.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"] != "40m" || cm.Data["HELM_MAX_HISTORY"] != "5" || resyncOf901(dep) != "7m" {
		t.Errorf("the controller was not rendered with the late profile: %v, resync %q", cm.Data, resyncOf901(dep))
	}
	if got := d.cd().Generation; got != generation {
		t.Errorf("the definition was edited (generation %d -> %d)", generation, got)
	}

	// A deletion and an edit wake it too.
	before = count()
	e.editProfile901(t, "later", func(s *compositiondefinitionsv1alpha1.ControllerProfileSpec) { s.Helm.Timeout = ptr.To("41m") })
	eventually691(t, "a profile edit wakes the definition", func() bool { return count() > before })
	before = count()
	if err := e.c.cl.Delete(ctx, &compositiondefinitionsv1alpha1.ControllerProfile{ObjectMeta: metav1.ObjectMeta{Name: "later"}}); err != nil {
		t.Fatal(err)
	}
	eventually691(t, "a profile deletion wakes the definition", func() bool { return count() > before })
}

// A pool member is reported NotApplicableInPool for the process-wide fields, naming them; the pool's
// Deployment and process ConfigMap are unchanged; the per-member resync interval is applied through the
// member's own key.
func TestEnvtest_901_PoolMemberGetsOnlyPerMemberFields(t *testing.T) {
	e := start652(t)
	ctx := context.Background()
	m := e.member("alpha", "web")
	e.settle(1, 2)
	e.instance(m, v1)
	e.profile901(t, "large", spec901("30m", 4, fromLimit901(), "10m"))

	names := deploy.PoolNames("web")
	snapshot := func() (appsv1.Deployment, corev1.ConfigMap) {
		var dep appsv1.Deployment
		var cm corev1.ConfigMap
		if err := e.c.cl.Get(ctx, types.NamespacedName{Namespace: ns652, Name: names.Workload}, &dep); err != nil {
			t.Fatal(err)
		}
		if err := e.c.cl.Get(ctx, types.NamespacedName{Namespace: ns652, Name: names.EnvConfigMap}, &cm); err != nil {
			t.Fatal(err)
		}
		return dep, cm
	}
	depBefore, cmBefore := snapshot()

	m.edit(func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Controller.Profile = ptr.To("large")
	})
	for range 3 {
		if _, err := m.pass(); err != nil {
			t.Fatal(err)
		}
	}
	m.wantProfile901("a pool member", cdreason.ControllerProfileNotApplicableInPool)
	msg := m.message("ControllerProfileResolved")
	for _, f := range []string{"helm.timeout", "helm.maxHistory", "runtime.goMemLimit"} {
		if !contains901(msg, f) {
			t.Errorf("message %q does not name %s", msg, f)
		}
	}
	if contains901(msg, "resyncInterval, a per-member field, still is") == false {
		t.Errorf("message %q does not say the per-member field applies", msg)
	}
	depAfter, cmAfter := snapshot()
	if depAfter.Generation != depBefore.Generation || !reflect.DeepEqual(depAfter.Spec.Template, depBefore.Spec.Template) || !reflect.DeepEqual(cmAfter.Data, cmBefore.Data) {
		t.Errorf("the pool's Deployment or process ConfigMap changed (generation %d -> %d)", depBefore.Generation, depAfter.Generation)
	}
	var member corev1.ConfigMap
	gvr := e.gvr(m, v1)
	if err := e.c.cl.Get(ctx, types.NamespacedName{Namespace: ns652, Name: deploy.MemberEnvConfigMapName(gvr)}, &member); err != nil {
		t.Fatal(err)
	}
	if member.Data["KRATEO_POOL_MEMBER_RESYNC_INTERVAL"] != "10m" {
		t.Errorf("the member's resync = %q, want the profile's 10m", member.Data["KRATEO_POOL_MEMBER_RESYNC_INTERVAL"])
	}
	if v, ok := member.Data["HELM_MAX_HISTORY"]; ok {
		t.Errorf("the member's ConfigMap carries HELM_MAX_HISTORY=%s", v)
	}
	if member.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"] == "30m" {
		t.Errorf("the member's ConfigMap carries the profile's helm timeout")
	}
	e.done()
}

func contains901(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
