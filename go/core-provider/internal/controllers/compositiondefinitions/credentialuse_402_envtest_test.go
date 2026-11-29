//go:build envtest

package compositiondefinitions

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/krateo-platformops/core-provider/apis"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/controller"
	"github.com/krateo-platformops/provider-runtime/pkg/credentialuse"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/tracing"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	coordinationv1 "k8s.io/api/coordination/v1"
)

// core-provider#402, fix (2), through the production wiring: a controller-runtime manager running Setup
// with CredentialUse on, over a real apiserver, so the finalizers, the index ConfigMap, the ClusterRole and
// the reconcile spans are the ones that ship. The definitions' chart is served over HTTP, and their
// composition controller is a Deployment that the harness marks Available (start644).

const (
	cuNS      = "krateo-credential-use"
	cuOther   = "team-other"
	cuWait    = 90 * time.Second
	cuUnrel   = "example.com/keep"
	cuLimited = "cu-limited"
)

func cuFinalizer(t *testing.T) string {
	t.Helper()
	f, err := credentialuse.FinalizerName(definitionGroupKind, self642CDNS)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

type cu402 struct {
	t   *testing.T
	e   *env644
	exp *tracetest.InMemoryExporter
}

// startCU402 starts the manager. indexNS creates the index namespace first; edit changes the credential-use
// options.
func startCU402(t *testing.T, indexNS bool, edit func(*env644, *CredentialUseOptions)) *cu402 {
	t.Helper()
	return startCU402With(t, indexNS, func(e *env644) *CredentialUseOptions {
		cu := &CredentialUseOptions{
			ServiceAccount: "core-provider", ServiceAccountNamespace: self642NS,
			Resync: 300 * time.Millisecond, GrantWait: 2 * time.Second,
		}
		if edit != nil {
			edit(e, cu)
		}
		return cu
	})
}

// startCU402With is startCU402 with the options built by the caller: nil is credential-use off.
func startCU402With(t *testing.T, indexNS bool, build func(*env644) *CredentialUseOptions) *cu402 {
	t.Helper()
	_ = apis.AddToScheme(clientgoscheme.Scheme) // the event recorders build their references with it, as main.go does
	e := start644(t)
	if indexNS {
		if err := e.c.cl.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cuNS}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, ns := range []string{cuOther} {
		if err := e.c.cl.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	cfg := rest.CopyConfig(e.c.cfg)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 e.c.cl.Scheme(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&coordinationv1.Lease{}: {Namespaces: map[string]cache.Config{ns652: {}}},
		}},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	cu := build(e)
	if err := Setup(mgr, Options{
		LeaseTimings: envtestLeaseTimings,
		ControllerOptions: controller.Options{
			Logger: logging.NewNopLogger(), PollInterval: 3 * time.Second, MaxConcurrentReconciles: 2,
			GlobalRateLimiter: unlimited(),
		},
		Pluralizer:     pluralizer644{e.c.cs.Discovery()},
		CredentialUse:  cu,
		TracerProvider: tp,
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = mgr.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return &cu402{t: t, e: e, exp: exp}
}

func (c *cu402) secret(ns, name string, finalizers ...string) {
	c.t.Helper()
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Finalizers: finalizers},
		Data:       map[string][]byte{"password": []byte("pw")},
	}
	if err := c.e.c.cl.Create(context.Background(), s); err != nil {
		c.t.Fatal(err)
	}
}

func (c *cu402) getSecret(ns, name string) (*corev1.Secret, error) {
	s := &corev1.Secret{}
	err := c.e.c.cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, s)
	return s, err
}

// define creates a definition of a chart that needs credentials from the Secret ns/name.
func (c *cu402) define(name, ns, secret string) types.NamespacedName {
	c.t.Helper()
	c.e.charts.add(c.t, name, "1.0.0", `{"type":"object"}`)
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: self642CDNS}}
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: c.e.charts.url(name, "1.0.0"), Version: "1.0.0"}
	if secret != "" {
		cd.Spec.Chart.Credentials = credentialsFor(ns, secret)
	}
	if err := c.e.c.cl.Create(context.Background(), cd); err != nil {
		c.t.Fatal(err)
	}
	return client.ObjectKeyFromObject(cd)
}

func credentialsFor(ns, secret string) *compositiondefinitionsv1alpha1.Credentials {
	return &compositiondefinitionsv1alpha1.Credentials{
		Username:    "u",
		PasswordRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: secret, Namespace: ns}, Key: "password"},
	}
}

func (c *cu402) repoint(nn types.NamespacedName, ns, secret string) {
	c.t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
		if err := c.e.c.cl.Get(context.Background(), nn, cd); err != nil {
			return err
		}
		cd.Spec.Chart.Credentials = credentialsFor(ns, secret)
		return c.e.c.cl.Update(context.Background(), cd)
	})
	if err != nil {
		c.t.Fatal(err)
	}
}

func (c *cu402) until(what string, f func() bool) {
	c.t.Helper()
	c.untilFor(cuWait, what, f)
}

func (c *cu402) untilFor(d time.Duration, what string, f func() bool) {
	c.t.Helper()
	deadline := time.Now().Add(d)
	for !f() {
		if time.Now().After(deadline) {
			c.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (c *cu402) held(ns, name string) bool {
	s, err := c.getSecret(ns, name)
	return err == nil && slices.Contains(s.Finalizers, cuFinalizer(c.t))
}

func (c *cu402) established(nn types.NamespacedName) bool {
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	return c.e.c.cl.Get(context.Background(), nn, cd) == nil && len(cd.Finalizers) > 0
}

func (c *cu402) roleNames() []string {
	role := &rbacv1.ClusterRole{}
	if err := c.e.c.cl.Get(context.Background(), types.NamespacedName{Name: CredentialUseRoleName}, role); err != nil {
		return nil
	}
	return grantedNames(role)
}

// outcomes are the credentialuse.acquire outcomes recorded on reconcile ROOT spans since t0.
func (c *cu402) outcomes(t0 time.Time) []string {
	var out []string
	for _, s := range c.exp.GetSpans() {
		if s.Parent.IsValid() {
			continue
		}
		for _, ev := range s.Events {
			if ev.Name != tracing.EventCredentialUseAcquire || ev.Time.Before(t0) {
				continue
			}
			for _, a := range ev.Attributes {
				if a.Key == attribute.Key(tracing.AttrCredentialUseOutcome) {
					out = append(out, a.Value.AsString())
				}
			}
		}
	}
	return out
}

func (c *cu402) wantOutcome(when string, t0 time.Time, want string) {
	c.t.Helper()
	c.until(when+": a reconcile root span with credentialuse.acquire outcome="+want, func() bool {
		return slices.Contains(c.outcomes(t0), want)
	})
}

// degradedEvent reports whether provider-runtime recorded CredentialUseDegraded on the definition.
func (c *cu402) degradedEvent(nn types.NamespacedName) bool {
	var l eventsv1.EventList
	if err := c.e.c.cl.List(context.Background(), &l); err != nil {
		return false
	}
	for _, ev := range l.Items {
		if ev.Reason == credentialuse.EventDegraded && ev.Regarding.Name == nn.Name {
			return true
		}
	}
	return false
}

// rvLog records, from a watch started before anything happens, the resourceVersion at which each state
// first appeared. resourceVersions are one etcd revision sequence, so they order writes across kinds.
type rvLog struct {
	mu    sync.Mutex
	first map[string]uint64
}

func (l *rvLog) mark(key string, rv string) {
	n, err := strconv.ParseUint(rv, 10, 64)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.first[key]; !ok {
		l.first[key] = n
	}
}

func (l *rvLog) get(key string) (uint64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, ok := l.first[key]
	return n, ok
}

func (c *cu402) watchRVs(secretNS, secretName string) *rvLog {
	c.t.Helper()
	l := &rvLog{first: map[string]uint64{}}
	ctx, cancel := context.WithCancel(context.Background())
	c.t.Cleanup(cancel)
	cl := c.e.c.cs
	rw, err := cl.RbacV1().ClusterRoles().Watch(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + CredentialUseRoleName})
	if err != nil {
		c.t.Fatal(err)
	}
	sw, err := cl.CoreV1().Secrets(secretNS).Watch(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + secretName})
	if err != nil {
		c.t.Fatal(err)
	}
	fin := cuFinalizer(c.t)
	go func() {
		for ev := range rw.ResultChan() {
			if role, ok := ev.Object.(*rbacv1.ClusterRole); ok && ev.Type != watch.Error {
				if slices.Contains(grantedNames(role), secretName) {
					l.mark("role-has-name", role.ResourceVersion)
				} else {
					l.mark("role-lacks-name", role.ResourceVersion)
					if _, had := l.get("role-has-name"); had {
						l.mark("role-lost-name", role.ResourceVersion)
					}
				}
			}
		}
	}()
	go func() {
		for ev := range sw.ResultChan() {
			if s, ok := ev.Object.(*corev1.Secret); ok && ev.Type != watch.Error {
				if slices.Contains(s.Finalizers, fin) {
					l.mark("secret-held", s.ResourceVersion)
				} else if _, had := l.get("secret-held"); had {
					l.mark("secret-released", s.ResourceVersion)
				}
			}
		}
	}()
	return l
}

func (c *cu402) indexHas(ns, name string) bool {
	cm := &corev1.ConfigMap{}
	if err := c.e.c.cl.Get(context.Background(), types.NamespacedName{Namespace: cuNS, Name: credentialuse.IndexName(definitionGroupKind)}, cm); err != nil {
		return false
	}
	for _, id := range credentialuse.IndexIDs(cm.Data) {
		if id.Namespace == ns && id.Name == name && id.Kind == "Secret" {
			return true
		}
	}
	return false
}

// A definition naming a Secret: the name is in the ClusterRole BEFORE the finalizer is on the Secret, and
// the index has its line. Deleting the definition removes the finalizer, and only then the name. A Secret
// no definition names (installer's <user>-clientconfig, say) never gets the finalizer or a grant.
func TestEnvtest_402_HoldOrderAndRelease(t *testing.T) {
	c := startCU402(t, true, nil)
	c.secret(self642CDNS, "chart-pw")
	c.secret(self642CDNS, "alice-clientconfig") // named by no definition
	rv := c.watchRVs(self642CDNS, "chart-pw")

	nn := c.define("held", self642CDNS, "chart-pw")
	c.until("the Secret is held", func() bool { return c.held(self642CDNS, "chart-pw") })
	c.until("the definition is established", func() bool { return c.established(nn) })

	has, ok1 := rv.get("role-has-name")
	held, ok2 := rv.get("secret-held")
	if !ok1 || !ok2 || has >= held {
		t.Fatalf("the name must be in the ClusterRole before the finalizer is on the Secret: role at %d (seen %v), finalizer at %d (seen %v)", has, ok1, held, ok2)
	}
	c.until("the index line", func() bool { return c.indexHas(self642CDNS, "chart-pw") })
	if got := c.roleNames(); !slices.Equal(got, []string{"chart-pw"}) {
		t.Fatalf("the ClusterRole lists %v, want exactly [chart-pw]", got)
	}

	// Delete the definition: the finalizer goes (so does the Secret, which was deleting), then the name.
	if err := c.e.c.cl.Delete(context.Background(), &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: nn.Namespace, Name: nn.Name}}); err != nil {
		t.Fatal(err)
	}
	c.until("the Secret is released", func() bool {
		s, err := c.getSecret(self642CDNS, "chart-pw")
		return apierrors.IsNotFound(err) || (err == nil && !slices.Contains(s.Finalizers, cuFinalizer(t)))
	})
	// The index line is pruned only after provider-runtime's quiet period at the write loops' start
	// (TimeoutBound + the landing margin, about 5.5 minutes here), and the name leaves only after that.
	c.untilFor(10*time.Minute, "the name leaves the ClusterRole", func() bool { return len(c.roleNames()) == 0 })
	rel, okR := rv.get("secret-released")
	lost, okL := rv.get("role-lost-name")
	if !okR || !okL || rel >= lost {
		t.Fatalf("the finalizer must go before the name: finalizer removed at %d (seen %v), name removed at %d (seen %v)", rel, okR, lost, okL)
	}

	if d, err := c.getSecret(self642CDNS, "alice-clientconfig"); err != nil || len(d.Finalizers) != 0 {
		t.Fatalf("a Secret no definition names must never carry a finalizer: %v %v", err, d.Finalizers)
	}
}

// The "Deleting" arm and the negatives, on one manager so that the degraded assertion cannot pass for the
// wrong reason: the same established definition is re-pointed at a Secret that is Missing (outcome ok), at
// one that was held and then deleted (outcome ok, it stays), and at one that is Terminating under an
// unrelated finalizer (the finalizer patch is refused with 422: outcome degraded).
func TestEnvtest_402_DegradedWhenTheSecretIsDeleting(t *testing.T) {
	c := startCU402(t, true, nil)
	c.secret(self642CDNS, "first-pw")
	nn := c.define("dep", self642CDNS, "first-pw")
	c.until("established and held", func() bool { return c.established(nn) && c.held(self642CDNS, "first-pw") })

	// Already held, then deleted: the hold keeps it, the pass is a no-op acquire, outcome ok.
	t0 := time.Now()
	if err := c.e.c.cl.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: self642CDNS, Name: "first-pw"}}); err != nil {
		t.Fatal(err)
	}
	c.wantOutcome("held then deleted", t0, "ok")
	time.Sleep(time.Second)
	if s, err := c.getSecret(self642CDNS, "first-pw"); err != nil || s.DeletionTimestamp == nil || !c.held(self642CDNS, "first-pw") {
		t.Fatalf("a held Secret must survive its deletion: %v", err)
	}
	if got := c.outcomes(t0); slices.Contains(got, "degraded") {
		t.Fatalf("an already held Secret is not Degraded: %v", got)
	}

	// Missing: NotFound is not a failure.
	t1 := time.Now()
	c.repoint(nn, self642CDNS, "not-created-yet")
	c.wantOutcome("missing", t1, "ok")
	if got := c.outcomes(t1); slices.Contains(got, "degraded") {
		t.Fatalf("a Missing Secret is not Degraded: %v", got)
	}

	// Deleting under an unrelated finalizer, never held: 422 on the finalizer patch.
	c.secret(self642CDNS, "stuck-pw", cuUnrel)
	if err := c.e.c.cl.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: self642CDNS, Name: "stuck-pw"}}); err != nil {
		t.Fatal(err)
	}
	if s, err := c.getSecret(self642CDNS, "stuck-pw"); err != nil || s.DeletionTimestamp == nil {
		t.Fatalf("premise: the Secret must be Terminating: %v", err)
	}
	t2 := time.Now()
	c.repoint(nn, self642CDNS, "stuck-pw")
	c.wantOutcome("deleting", t2, "degraded")
	c.until("provider-runtime's CredentialUseDegraded event on the definition", func() bool { return c.degradedEvent(nn) })
	if c.held(self642CDNS, "stuck-pw") {
		t.Fatal("a Terminating Secret cannot be given a new finalizer")
	}
	if !c.established(nn) {
		t.Fatal("an established definition proceeds when its hold is Degraded")
	}
}

// The "A2 refused" arm: the tracker's identity may not patch the Secret (RBAC 403). The definition is
// established on a Secret it may patch, then re-pointed at one it may not.
func TestEnvtest_402_DegradedWhenTheFinalizerPatchIsForbidden(t *testing.T) {
	var limited *rest.Config
	c := startCU402(t, true, func(e *env644, o *CredentialUseOptions) {
		ctx := context.Background()
		rule := func(groups, resources, verbs []string, names ...string) rbacv1.PolicyRule {
			return rbacv1.PolicyRule{APIGroups: groups, Resources: resources, Verbs: verbs, ResourceNames: names}
		}
		role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: cuLimited}, Rules: []rbacv1.PolicyRule{
			rule([]string{""}, []string{"namespaces"}, []string{"get", "list", "watch"}),
			rule([]string{""}, []string{"secrets"}, []string{"get", "list", "watch"}),
			// The only Secret the identity may patch.
			rule([]string{""}, []string{"secrets"}, []string{"patch"}, "ok-pw"),
			rule([]string{""}, []string{"configmaps"}, []string{"get", "list", "watch", "create", "update", "patch"}),
			rule([]string{"core.krateo.io"}, []string{"compositiondefinitions"}, []string{"get", "list", "watch", "patch", "update"}),
			rule([]string{"apiextensions.k8s.io"}, []string{"customresourcedefinitions"}, []string{"get", "list", "watch", "patch"}),
			rule([]string{"", "events.k8s.io"}, []string{"events"}, []string{"create", "patch"}),
		}}
		bind := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: cuLimited},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: cuLimited},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: cuLimited}},
		}
		for _, o := range []client.Object{role, bind} {
			if err := e.c.cl.Create(ctx, o); err != nil {
				t.Fatal(err)
			}
		}
		limited = rest.CopyConfig(e.c.cfg)
		limited.Impersonate = rest.ImpersonationConfig{UserName: cuLimited, Groups: []string{"system:authenticated"}}
		o.RestConfig = limited
	})
	c.secret(self642CDNS, "ok-pw")
	c.secret(self642CDNS, "forbidden-pw")
	c.secret(self642CDNS, "alice-clientconfig")

	nn := c.define("dep403", self642CDNS, "ok-pw")
	c.until("established and held, as the identity may patch it", func() bool { return c.established(nn) && c.held(self642CDNS, "ok-pw") })

	t0 := time.Now()
	c.repoint(nn, self642CDNS, "forbidden-pw")
	c.wantOutcome("A2 refused", t0, "degraded")
	c.until("provider-runtime's CredentialUseDegraded event on the definition", func() bool { return c.degradedEvent(nn) })
	if c.held(self642CDNS, "forbidden-pw") {
		t.Fatal("the patch was refused: nothing is held")
	}
	if !c.established(nn) {
		t.Fatal("an established definition proceeds when its hold is Degraded")
	}

	// The bound is RBAC too: the identity cannot put a finalizer on a Secret it was not granted, whatever
	// the code asks.
	cs, err := kubernetesFor(limited)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cs.CoreV1().Secrets(self642CDNS).Patch(context.Background(), "alice-clientconfig", types.MergePatchType,
		[]byte(`{"metadata":{"finalizers":["x/y"]}}`), metav1.PatchOptions{})
	if !apierrors.IsForbidden(err) {
		t.Fatalf("patching a Secret outside the grant must be forbidden, got %v", err)
	}
}

// Without consent a Secret in another namespace is not held, and the reconcile proceeds. With the
// annotation on the Secret it is held.
func TestEnvtest_402_CrossNamespaceNeedsConsent(t *testing.T) {
	c := startCU402(t, true, nil)
	c.secret(cuOther, "shared-pw")
	t0 := time.Now()
	nn := c.define("xns", cuOther, "shared-pw")
	c.until("established without a hold", func() bool { return c.established(nn) })
	c.wantOutcome("no consent", t0, "ok")
	time.Sleep(2 * time.Second)
	if c.held(cuOther, "shared-pw") {
		t.Fatal("a Secret in another namespace is held only with consent")
	}
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := c.e.c.cl.Get(context.Background(), nn, cd); err != nil {
		t.Fatal(err)
	}
	if cd.Annotations[credentialuse.AnnotationUnheld] == "" || !strings.Contains(cd.Annotations[credentialuse.AnnotationUnheld], "NotConsented") {
		t.Fatalf("the unheld annotation should say NotConsented: %q", cd.Annotations[credentialuse.AnnotationUnheld])
	}

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		s, err := c.getSecret(cuOther, "shared-pw")
		if err != nil {
			return err
		}
		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		s.Annotations[credentialuse.AnnotationAllowHoldersFrom] = self642CDNS
		return c.e.c.cl.Update(context.Background(), s)
	})
	if err != nil {
		t.Fatal(err)
	}
	c.until("held once the Secret consents", func() bool { return c.held(cuOther, "shared-pw") })
}

// Without the index namespace credential-use is OFF, said so in a Warning event on each definition that
// names a Secret, and the definition reconciles as before.
func TestEnvtest_402_WithoutTheIndexNamespace(t *testing.T) {
	c := startCU402(t, false, nil)
	c.secret(self642CDNS, "chart-pw")
	nn := c.define("off", self642CDNS, "chart-pw")
	c.until("established", func() bool { return c.established(nn) })
	c.until("the CredentialUseUnavailable event on the definition", func() bool {
		var l eventsv1.EventList
		if err := c.e.c.cl.List(context.Background(), &l); err != nil {
			return false
		}
		for _, ev := range l.Items {
			if ev.Reason == EventReasonCredentialUseUnavailable && ev.Regarding.Name == nn.Name {
				return strings.Contains(ev.Note, cuNS) && strings.Contains(ev.Note, "chart-pw")
			}
		}
		return false
	})
	if c.held(self642CDNS, "chart-pw") {
		t.Fatal("credential-use is off: nothing may be held")
	}
	if got := c.roleNames(); len(got) != 0 {
		t.Fatalf("credential-use is off: no grant may be written, got %v", got)
	}
}

func kubernetesFor(cfg *rest.Config) (kubernetes.Interface, error) {
	return kubernetes.NewForConfig(cfg)
}

// kubectl delete secret on a held Secret: the finalizer keeps it, Terminating, for as long as the
// definition uses it; deleting the definition releases it, and the Secret then goes.
func TestEnvtest_402_DeleteOfAHeldSecret(t *testing.T) {
	c := startCU402(t, true, nil)
	c.secret(self642CDNS, "chart-pw")
	nn := c.define("held-del", self642CDNS, "chart-pw")
	c.until("the Secret is held", func() bool { return c.held(self642CDNS, "chart-pw") })
	c.until("the definition is established", func() bool { return c.established(nn) })
	// kubectl delete secret: the finalizer keeps it while the definition uses it.
	if err := c.e.c.cl.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: self642CDNS, Name: "chart-pw"}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	s, err := c.getSecret(self642CDNS, "chart-pw")
	if err != nil || s.DeletionTimestamp == nil || !slices.Contains(s.Finalizers, cuFinalizer(t)) {
		t.Fatalf("a held Secret that is deleted must stay, Terminating, with the finalizer: err=%v %+v", err, s.ObjectMeta)
	}

	if err := c.e.c.cl.Delete(context.Background(), &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: nn.Namespace, Name: nn.Name}}); err != nil {
		t.Fatal(err)
	}
	c.until("the Secret goes with the hold", func() bool {
		_, err := c.getSecret(self642CDNS, "chart-pw")
		return apierrors.IsNotFound(err)
	})
}

// Dormant by default: with the switch at its default, a definition naming a Secret produces NOTHING of
// credential-use, with the index namespace present (so only the switch can be the reason), and reconciles
// exactly as before.
func TestEnvtest_402_DormantByDefault(t *testing.T) {
	c := startCU402With(t, true, func(*env644) *CredentialUseOptions {
		return CredentialUseFor(CredentialUseDefault, cuNS, "core-provider", self642NS)
	})
	c.secret(self642CDNS, "chart-pw")
	nn := c.define("dormant", self642CDNS, "chart-pw")
	c.until("established", func() bool { return c.established(nn) })
	c.until("Ready", func() bool {
		cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
		return c.e.c.cl.Get(context.Background(), nn, cd) == nil && cd.GetCondition(rtv1.TypeReady).Status == metav1.ConditionTrue
	})
	// Several poll intervals (3s): whatever a tracker would have written by now, it would have.
	time.Sleep(10 * time.Second)

	ctx := context.Background()
	if s, err := c.getSecret(self642CDNS, "chart-pw"); err != nil || len(s.Finalizers) != 0 || s.Labels[credentialuse.LabelHeld] != "" {
		t.Errorf("the Secret must be untouched: %v finalizers=%v labels=%v", err, s.Finalizers, s.Labels)
	}
	if err := c.e.c.cl.Get(ctx, types.NamespacedName{Name: CredentialUseRoleName}, &rbacv1.ClusterRole{}); !apierrors.IsNotFound(err) {
		t.Errorf("no ClusterRole %s may exist: %v", CredentialUseRoleName, err)
	}
	if err := c.e.c.cl.Get(ctx, types.NamespacedName{Name: CredentialUseRoleName}, &rbacv1.ClusterRoleBinding{}); !apierrors.IsNotFound(err) {
		t.Errorf("no ClusterRoleBinding %s may exist: %v", CredentialUseRoleName, err)
	}
	hasCU := func(m map[string]string) []string {
		var out []string
		for k := range m {
			if strings.HasPrefix(k, credentialuse.Domain+"/") || strings.HasPrefix(k, "credential-use.") {
				out = append(out, k)
			}
		}
		return out
	}
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := c.e.c.cl.Get(ctx, nn, cd); err != nil {
		t.Fatal(err)
	}
	if got := hasCU(cd.Annotations); len(got) != 0 {
		t.Errorf("the definition carries credential-use annotations: %v", got)
	}
	for _, f := range cd.Finalizers {
		if strings.HasPrefix(f, "credential-use.") {
			t.Errorf("the definition carries %s", f)
		}
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := c.e.c.cl.Get(ctx, types.NamespacedName{Name: "compositiondefinitions.core.krateo.io"}, crd); err != nil {
		t.Fatal(err)
	}
	if got := hasCU(crd.Annotations); len(got) != 0 {
		t.Errorf("the CRD carries credential-use annotations: %v", got)
	}
	var l corev1.ConfigMapList
	if err := c.e.c.cl.List(ctx, &l, client.InNamespace(cuNS)); err != nil {
		t.Fatal(err)
	}
	for _, cm := range l.Items {
		if cm.Name != "kube-root-ca.crt" {
			t.Errorf("no index ConfigMap may exist: found %s in %s", cm.Name, cuNS)
		}
	}
	var evs eventsv1.EventList
	if err := c.e.c.cl.List(ctx, &evs); err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs.Items {
		if ev.Reason == EventReasonCredentialUseUnavailable || strings.HasPrefix(ev.Reason, "Credential") {
			t.Errorf("unexpected credential-use event %s on %s", ev.Reason, ev.Regarding.Name)
		}
	}
	if got := c.outcomes(time.Time{}); len(got) != 0 {
		t.Errorf("no credentialuse.acquire span event may exist: %v", got)
	}
}
