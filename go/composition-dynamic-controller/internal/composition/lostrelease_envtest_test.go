//go:build envtest

package composition

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
)

const lostRelease = "lost-release"

type lostEnv struct {
	*env419
	rec *events.FakeRecorder
}

func startLost(t *testing.T) *lostEnv {
	e := &lostEnv{env419: start419(t), rec: events.NewFakeRecorder(50)}
	e.h.eventRecorder = *event.NewAPIRecorder(e.rec)
	return e
}

// events returns what was recorded since the last call.
func (e *lostEnv) events() string {
	var out []string
	for {
		select {
		case s := <-e.rec.Events:
			out = append(out, s)
		default:
			return strings.Join(out, "\n")
		}
	}
}

// child creates a ConfigMap as the release would have left it, and returns its entry of status.managed.
func (e *lostEnv) child(t *testing.T, ns, name, release, releaseNS string, more map[string]string, finalizers ...string) map[string]any {
	t.Helper()
	a := map[string]string{}
	if release != "" {
		a[helmReleaseNameAnnotation], a[helmReleaseNamespaceAnnotation] = release, releaseNS
	}
	for k, v := range more {
		a[k] = v
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: a, Finalizers: finalizers}}
	if _, err := e.kube.CoreV1().ConfigMaps(ns).Create(e.ctx, cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return ref("v1", "configmaps", ns, name)
}

func ref(apiVersion, resource, ns, name string) map[string]any {
	return map[string]any{"apiVersion": apiVersion, "resource": resource, "namespace": ns, "name": name}
}

func (e *lostEnv) exists(t *testing.T, ns, name string) bool {
	t.Helper()
	cm, err := e.kube.CoreV1().ConfigMaps(ns).Get(e.ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return cm.DeletionTimestamp == nil
}

// installed is a composition of definition whose status records children, and which has no release.
func (e *lostEnv) installed(t *testing.T, ns, definition string, children ...any) *unstructured.Unstructured {
	t.Helper()
	comp := e.composition(t, ns, "probe", lostRelease, definitionLabels(ns, definition), nil)
	setManagedResources(comp, children)
	return comp
}

func (e *lostEnv) endNamespace(t *testing.T, ns string) {
	t.Helper()
	// envtest has no namespace controller, so the namespace stays in this state.
	if err := e.kube.CoreV1().Namespaces().Delete(e.ctx, ns, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
}

// Every composition has its own event on the definition, also when several are deleted one after the other.
func TestEnvtest_LostRelease_EveryCompositionHasItsEvent(t *testing.T) {
	e := startLost(t)
	b := events.NewBroadcaster(&events.EventSinkImpl{Interface: e.kube.EventsV1()})
	b.StartRecordingToSink(e.ctx.Done())
	e.h.eventRecorder = *event.NewAPIRecorder(b.NewRecorder(scheme.Scheme, "test"))
	const defs, out = "lost-defs", "lost-events-out"
	e.namespace(t, defs)
	e.namespace(t, out)
	e.definition(t, defs, "fireworks-app", "1.1.10")
	namespaces := []string{"lost-event-1", "lost-event-2", "lost-event-3"}
	for _, ns := range namespaces {
		e.namespace(t, ns)
		comp := e.composition(t, ns, "probe", lostRelease, definitionLabels(defs, "fireworks-app"), nil)
		setManagedResources(comp, []any{e.child(t, out, ns, lostRelease, ns, nil)})
		if err := e.h.Delete(e.ctx, comp); err != nil {
			t.Fatalf("Delete in %s: %v", ns, err)
		}
	}
	var got string
	for i := 0; i < 50; i++ {
		l, err := e.kube.EventsV1().Events(defs).List(e.ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		got = ""
		missing := false
		for _, ev := range l.Items {
			got += ev.Reason + " " + ev.Note + "\n"
		}
		for _, ns := range namespaces {
			missing = missing || !strings.Contains(got, "Composition "+ns+"/probe (FireworksApp) was deleted")
		}
		if !missing {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("the definition's events do not name every composition:\n%s", got)
}

func TestEnvtest_LostRelease_DeletesWhatIsOurs(t *testing.T) {
	e := startLost(t)
	const ns, out = "lost-own", "lost-outside"
	e.namespace(t, ns)
	e.namespace(t, out)
	e.definition(t, ns, "fireworks-app", "1.1.10")
	comp := e.installed(t, ns, "fireworks-app",
		e.child(t, out, "ours", lostRelease, ns, nil),
		e.child(t, out, "keep", lostRelease, ns, map[string]string{helmResourcePolicyAnnotation: "keep"}),
		e.child(t, out, "keep-as-helm-reads-it", lostRelease, ns, map[string]string{helmResourcePolicyAnnotation: " Keep "}),
		e.child(t, out, "another-policy", lostRelease, ns, map[string]string{helmResourcePolicyAnnotation: "x"}),
		e.child(t, out, "other-release", "somebody", ns, nil),
		e.child(t, out, "other-namespace", lostRelease, "elsewhere", nil),
		e.child(t, out, "unmarked", "", "", nil),
		e.child(t, ns, "inside", lostRelease, ns, nil),
		ref("v1", "configmaps", out, "gone"),
	)
	e.endNamespace(t, ns)

	if err := e.h.Delete(e.ctx, comp); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	for name, want := range map[string]bool{"ours": false, "keep": true, "keep-as-helm-reads-it": true, "another-policy": true, "other-release": true, "other-namespace": true, "unmarked": true} {
		if got := e.exists(t, out, name); got != want {
			t.Errorf("%s exists = %v, want %v", name, got, want)
		}
	}
	if !e.exists(t, ns, "inside") {
		t.Error("an object in the namespace being deleted was deleted: Kubernetes does that")
	}
	got := e.events()
	for _, want := range []string{"Warning ReleaseLost", "Composition " + ns + "/probe (FireworksApp) was deleted", "1 object(s) were deleted now", "3 object(s) stay, as their chart asks: configmaps " + out + "/keep",
		"3 object(s) stay, because they do not carry", out + "/other-release", out + "/other-namespace", out + "/unmarked"} {
		if !strings.Contains(got, want) {
			t.Errorf("events do not say %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "/gone") {
		t.Errorf("an object that is gone is reported:\n%s", got)
	}
}

// The release Secret can be lost without the namespace: then Kubernetes deletes nothing in it.
func TestEnvtest_LostRelease_DeletesInsideALivingNamespace(t *testing.T) {
	e := startLost(t)
	const ns = "lost-living"
	e.namespace(t, ns)
	e.definition(t, ns, "fireworks-app", "1.1.10")
	comp := e.installed(t, ns, "fireworks-app", e.child(t, ns, "inside", lostRelease, ns, nil))
	if err := e.h.Delete(e.ctx, comp); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if e.exists(t, ns, "inside") {
		t.Error("the object was left behind")
	}
	if got := e.events(); !strings.Contains(got, "Normal ReleaseLost") {
		t.Errorf("events: %s", got)
	}
}

// What a provider has to finish goes first, and the rest, which it may need, waits for it.
func TestEnvtest_LostRelease_WaitsForAProvider(t *testing.T) {
	e := startLost(t)
	const ns, out = "lost-wait", "lost-wait-outside"
	e.namespace(t, ns)
	e.namespace(t, out)
	e.definition(t, ns, "fireworks-app", "1.1.10")
	comp := e.installed(t, ns, "fireworks-app",
		e.child(t, out, "credentials", lostRelease, ns, nil),
		e.child(t, out, "remote", lostRelease, ns, nil, "example.com/provider"))
	e.endNamespace(t, ns)

	for i := 0; i < 2; i++ {
		if err := e.h.Delete(e.ctx, comp); err == nil || !strings.Contains(err.Error(), "waiting for 1 managed child") {
			t.Fatalf("pass %d: Delete = %v, want it to wait", i, err)
		}
		if e.exists(t, out, "remote") {
			t.Fatal("the provider's object was not asked to go")
		}
		if !e.exists(t, out, "credentials") {
			t.Fatal("the credentials went before the object that needs them")
		}
	}

	t.Run("past the grace the rest goes and the report names it", func(t *testing.T) {
		grace := childTeardownGrace
		childTeardownGrace = 0
		defer func() { childTeardownGrace = grace }()
		e.events()
		if err := e.h.Delete(e.ctx, comp); err != nil {
			t.Fatal(err)
		}
		if e.exists(t, out, "credentials") {
			t.Error("the rest was left behind")
		}
		if got := e.events(); !strings.Contains(got, "Warning ReleaseLost") || !strings.Contains(got, "did not finish") || !strings.Contains(got, out+"/remote") {
			t.Errorf("events: %s", got)
		}
	})
}

// A read that is refused is not "gone": the finalizer has to stay. Once the grants are released it is the end
// of a teardown that was complete, or the composition could never go.
func TestEnvtest_LostRelease_ARefusedRead(t *testing.T) {
	e := startLost(t)
	const ns, out, user = "lost-refused", "lost-refused-outside", "lost-controller"
	e.namespace(t, ns)
	e.namespace(t, out)
	e.definition(t, ns, "fireworks-app", "1.1.10")
	comp := e.installed(t, ns, "fireworks-app", e.child(t, out, "ours", lostRelease, ns, nil))

	any := func(group string, resources ...string) rbacv1.PolicyRule {
		return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: resources, Verbs: []string{"*"}}
	}
	base := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: user}, Rules: []rbacv1.PolicyRule{
		any("", "secrets", "namespaces"), any("composition.krateo.io", "*"), any("core.krateo.io", "*"),
		any("rbac.authorization.k8s.io", "roles", "rolebindings", "clusterroles", "clusterrolebindings")}}
	if _, err := e.kube.RbacV1().ClusterRoles().Create(e.ctx, base, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	bind := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: user}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: user},
		Subjects: []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: user}}}
	if _, err := e.kube.RbacV1().ClusterRoleBindings().Create(e.ctx, bind, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	owned := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "lost-owned", Labels: map[string]string{rbac.OwnerLabelKey(comp.GetUID()): "true"}}}
	if _, err := e.kube.RbacV1().ClusterRoles().Create(e.ctx, owned, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	as := rest.CopyConfig(e.cfg)
	as.Impersonate = rest.ImpersonationConfig{UserName: user}
	e.h.kubeconfig = as

	err := e.h.Delete(e.ctx, comp)
	if err == nil || !strings.Contains(err.Error(), "could not be read") || !strings.Contains(err.Error(), out+"/ours") {
		t.Fatalf("Delete = %v, want it to name the object it could not read", err)
	}
	if got := e.events(); !strings.Contains(got, "Warning ReleaseLost") || !strings.Contains(got, "is being deleted") || !strings.Contains(got, out+"/ours") {
		t.Errorf("events: %s", got)
	}
	if err := e.kube.RbacV1().ClusterRoles().Delete(e.ctx, "lost-owned", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Delete(e.ctx, comp); err != nil {
		t.Fatalf("Delete after the grants were released = %v", err)
	}
	if got := e.events(); !strings.Contains(got, "Normal ReleaseLost") || !strings.Contains(got, "could not be looked at again") || !strings.Contains(got, out+"/ours") {
		t.Errorf("what was not looked at is not named: %s", got)
	}
}

// failing lets fail answer a request instead of the API server; nil passes it on.
func (e *lostEnv) failing(fail func(*http.Request) *metav1.Status) {
	cfg := rest.CopyConfig(e.cfg)
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		return roundTripper1029(func(r *http.Request) (*http.Response, error) {
			s := fail(r)
			if s == nil {
				return rt.RoundTrip(r)
			}
			s.TypeMeta = metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}
			s.Status = metav1.StatusFailure
			b, err := json.Marshal(s)
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: int(s.Code), Status: http.StatusText(int(s.Code)), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
				Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
		})
	}
	e.h.kubeconfig = cfg
}

func answer(code int32, reason metav1.StatusReason) *metav1.Status {
	return &metav1.Status{Code: code, Reason: reason, Message: "made up for the test"}
}

// Whatever cannot be read or decided keeps the finalizer, and nothing is deleted on a guess.
func TestEnvtest_LostRelease_EveryFailureKeepsTheFinalizer(t *testing.T) {
	e := startLost(t)
	is := func(r *http.Request, method, suffix string) bool {
		return r.Method == method && strings.HasSuffix(r.URL.Path, suffix)
	}
	for name, tc := range map[string]struct {
		fail  func(ns string) func(*http.Request) *metav1.Status
		wants string
		stays bool // "a" too
	}{
		// None of these compositions has a grant, so what is Forbidden is let go. The other one is not.
		"one forbidden first, then one that times out": {func(string) func(*http.Request) *metav1.Status {
			return func(r *http.Request) *metav1.Status {
				switch {
				case is(r, http.MethodGet, "/b"):
					return answer(http.StatusForbidden, metav1.StatusReasonForbidden)
				case is(r, http.MethodGet, "/c"):
					return answer(http.StatusGatewayTimeout, metav1.StatusReasonTimeout)
				}
				return nil
			}
		}, "1 object(s) it installed could not be read", false},
		"a conversion that fails": {func(string) func(*http.Request) *metav1.Status {
			return func(r *http.Request) *metav1.Status {
				if is(r, http.MethodGet, "/b") {
					return answer(http.StatusInternalServerError, metav1.StatusReasonInternalError)
				}
				return nil
			}
		}, "could not be read", false},
		"a deletion that is refused": {func(string) func(*http.Request) *metav1.Status {
			return func(r *http.Request) *metav1.Status {
				if is(r, http.MethodDelete, "/a") {
					return answer(http.StatusForbidden, metav1.StatusReasonForbidden)
				}
				return nil
			}
		}, "could not be deleted", true},
		"the namespace cannot be read": {func(ns string) func(*http.Request) *metav1.Status {
			return func(r *http.Request) *metav1.Status {
				if is(r, http.MethodGet, "/namespaces/"+ns) {
					return answer(http.StatusInternalServerError, metav1.StatusReasonInternalError)
				}
				return nil
			}
		}, "is being deleted", true},
		"the compositions cannot be listed": {func(string) func(*http.Request) *metav1.Status {
			return func(r *http.Request) *metav1.Status {
				if is(r, http.MethodGet, "/fireworksapps") {
					return answer(http.StatusInternalServerError, metav1.StatusReasonInternalError)
				}
				return nil
			}
		}, "looking for another composition", true},
	} {
		t.Run(name, func(t *testing.T) {
			ns := "f-" + strings.NewReplacer(" ", "-", ",", "").Replace(name)
			e.namespace(t, ns)
			e.namespace(t, ns+"-out")
			e.definition(t, ns, "fireworks-app", "1.1.10")
			comp := e.installed(t, ns, "fireworks-app", e.child(t, ns+"-out", "b", lostRelease, ns, nil),
				e.child(t, ns+"-out", "c", lostRelease, ns, nil), e.child(t, ns+"-out", "a", lostRelease, ns, nil))
			good := e.h.kubeconfig
			e.failing(tc.fail(ns))
			err := e.h.Delete(e.ctx, comp)
			e.h.kubeconfig = good
			if err == nil || !strings.Contains(err.Error(), tc.wants) {
				t.Fatalf("Delete = %v, want an error with %q", err, tc.wants)
			}
			if e.exists(t, ns+"-out", "a") != tc.stays {
				t.Errorf("a exists = %v", !tc.stays)
			}
			if !strings.Contains(name, "deletion") && !e.exists(t, ns+"-out", "b") {
				t.Error("an object that was not read was deleted")
			}
			if err := e.h.Delete(e.ctx, comp); err != nil {
				t.Fatalf("the next pass, without the failure: %v", err)
			}
			for _, n := range []string{"a", "b", "c"} {
				if e.exists(t, ns+"-out", n) {
					t.Errorf("%s was left behind", n)
				}
			}
		})
	}
}

// Between the read and the deletion somebody deletes the object and creates another of the same name.
func TestEnvtest_LostRelease_AReplacedObjectStays(t *testing.T) {
	e := startLost(t)
	const ns, out = "lost-replaced", "lost-replaced-outside"
	e.namespace(t, ns)
	e.namespace(t, out)
	e.definition(t, ns, "fireworks-app", "1.1.10")
	comp := e.installed(t, ns, "fireworks-app", e.child(t, out, "a", lostRelease, ns, nil))
	good, done := e.h.kubeconfig, false
	e.failing(func(r *http.Request) *metav1.Status {
		if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/a") && !done {
			done = true
			if err := e.kube.CoreV1().ConfigMaps(out).Delete(e.ctx, "a", metav1.DeleteOptions{}); err != nil {
				t.Error(err)
			}
			e.child(t, out, "a", "somebody", out, nil)
		}
		return nil
	})
	if err := e.h.Delete(e.ctx, comp); err == nil || !done {
		t.Errorf("Delete = %v (replaced=%v), want it to look again", err, done)
	}
	if !e.exists(t, out, "a") {
		t.Fatal("somebody else's object was deleted")
	}
	e.h.kubeconfig = good
	e.events()
	if err := e.h.Delete(e.ctx, comp); err != nil {
		t.Fatal(err)
	}
	if got := e.events(); !e.exists(t, out, "a") || !strings.Contains(got, "do not carry this release's marks") {
		t.Errorf("the next pass: %s", got)
	}
}

func TestEnvtest_LostRelease_LeavesASuccessorsObjects(t *testing.T) {
	e := startLost(t)
	const out = "lost-next-outside"
	e.namespace(t, out)

	t.Run("another composition has the release name", func(t *testing.T) {
		const ns = "lost-next"
		e.namespace(t, ns)
		e.definition(t, ns, "fireworks-app", "1.1.10")
		e.composition(t, ns, "other", lostRelease, definitionLabels(ns, "fireworks-app"), nil)
		comp := e.installed(t, ns, "fireworks-app", e.child(t, out, "shared", lostRelease, ns, nil), e.child(t, out, "unread", lostRelease, ns, nil))
		good := e.h.kubeconfig
		e.failing(func(r *http.Request) *metav1.Status {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/unread") {
				return answer(http.StatusGatewayTimeout, metav1.StatusReasonTimeout)
			}
			return nil
		})
		err := e.h.Delete(e.ctx, comp)
		e.h.kubeconfig = good
		if err != nil {
			t.Fatal(err)
		}
		if !e.exists(t, out, "unread") {
			t.Error("deleted an object that was not read")
		}
		if !e.exists(t, out, "shared") {
			t.Error("deleted an object of another living composition")
		}
		if got := e.events(); !strings.Contains(got, "composition other has the same release name") {
			t.Errorf("events: %s", got)
		} else if !strings.Contains(got, "Its 2 object(s) stay") {
			t.Errorf("the object that was not read is not counted: %s", got)
		}
	})

	// Its parent renders it. A cluster restored without the release records looks like this: both are missing.
	for _, c := range []struct {
		name, version, parentNS string
		stays                   bool
	}{
		{"replaced, and where the parent was is not known", "1.1.11", "", true},
		{"replaced, and the parent's record is missing too", "1.1.11", "lost-parent", true},
		{"not replaced, and the parent's record is missing too", "1.1.10", "lost-parent", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ns := strings.ToLower(strings.NewReplacer(" ", "-", ",", "", "'", "").Replace(c.name))
			e.namespace(t, ns)
			e.definition(t, ns, "fireworks-app", c.version)
			a := map[string]string{compositionMeta.AnnotationKeyHelmReleaseName: "umbrella", compositionMeta.AnnotationKeyOriginVersion: fireGVR419.Version}
			if c.parentNS != "" {
				a[compositionMeta.AnnotationKeyHelmReleaseNamespace] = c.parentNS
			}
			comp := e.composition(t, ns, "probe", lostRelease, definitionLabels(ns, "fireworks-app"), a)
			setManagedResources(comp, []any{e.child(t, out, ns, lostRelease, ns, nil)})
			if err := e.h.Delete(e.ctx, comp); err != nil {
				t.Fatal(err)
			}
			if got := e.exists(t, out, ns); got != c.stays {
				t.Errorf("the object exists = %v, want %v", got, c.stays)
			}
			if got := e.events(); strings.Contains(got, "Warning ReleaseLost") != c.stays || strings.Contains(got, out+"/"+ns) != c.stays {
				t.Errorf("events: %s", got)
			}
		})
	}
}

// A version that is not served says nothing about the object; a kind that does not exist does.
func TestEnvtest_LostRelease_UnservedVersions(t *testing.T) {
	e := startLost(t)
	const ns, out = "lost-served", "lost-served-outside"
	e.namespace(t, ns)
	e.namespace(t, out)
	e.definition(t, ns, "fireworks-app", "1.1.10")
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "ours", Annotations: map[string]string{
		helmReleaseNameAnnotation: lostRelease, helmReleaseNamespaceAnnotation: ns}}}
	if _, err := e.kube.RbacV1().Roles(out).Create(e.ctx, role, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	comp := e.installed(t, ns, "fireworks-app",
		ref("rbac.authorization.k8s.io/v1beta1", "roles", out, "ours"),
		ref("gone.example.com/v1", "things", out, "ours"))
	if err := e.h.Delete(e.ctx, comp); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := e.kube.RbacV1().Roles(out).Get(e.ctx, "ours", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the object recorded at a version that is no longer served: %v, want it deleted", err)
	}
}

// Our own uninstall, repeated because the finalizer could not be removed: no definition, no report.
func TestEnvtest_LostRelease_AFinishedTeardownNeedsNoDefinition(t *testing.T) {
	e := startLost(t)
	const ns = "lost-finished"
	e.namespace(t, ns)
	comp := e.installed(t, ns, "not-there", ref("v1", "configmaps", ns, "gone"))
	if err := e.h.Delete(e.ctx, comp); err != nil {
		t.Fatal(err)
	}
	if got := e.events(); strings.Contains(got, "ReleaseLost") {
		t.Errorf("events: %s", got)
	}
}

// The release is there when the pass begins and gone when helm looks: helm then deletes nothing and says so to
// nobody.
func TestEnvtest_LostRelease_LostBeforeTheUninstall(t *testing.T) {
	e := startLost(t)
	const ns, out = "lost-race", "lost-race-outside"
	e.namespace(t, ns)
	e.namespace(t, out)
	e.definition(t, ns, "fireworks-app", "1.1.10")
	comp := e.composition(t, ns, "probe", lostRelease, definitionLabels(ns, "fireworks-app"), nil)
	comp.SetFinalizers([]string{"example.com/test"})
	comp, err := e.dyn.Resource(fireGVR419).Namespace(ns).Update(e.ctx, comp, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	setManagedResources(comp, []any{e.child(t, out, "ours", lostRelease, ns, nil)})
	if comp, err = e.dyn.Resource(fireGVR419).Namespace(ns).UpdateStatus(e.ctx, comp, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.install(t, ns, lostRelease)

	// The record of the operation is the last write before the uninstall. The release goes with it.
	taken := false
	cfg := rest.CopyConfig(e.cfg)
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		return roundTripper1029(func(r *http.Request) (*http.Response, error) {
			resp, err := rt.RoundTrip(r)
			if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/fireworksapps/probe") && !taken {
				taken = true
				if derr := e.kube.CoreV1().Secrets(ns).DeleteCollection(e.ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: "owner=helm"}); derr != nil {
					t.Error(derr)
				}
			}
			return resp, err
		})
	}
	e.h.kubeconfig = cfg
	if err := e.h.Delete(e.ctx, comp); err != nil {
		t.Fatal(err)
	}
	if !taken {
		t.Fatal("premise: the release was never taken away")
	}
	if e.exists(t, out, "ours") {
		t.Error("the object was left behind")
	}
}
