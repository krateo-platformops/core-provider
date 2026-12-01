package kubernetestargets

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/targetreason"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// A target API that serves /version and the Secret list, over real HTTP, so the target controller's
// own clients (not a stub) do the listing. The Secret list answers what the test sets.
type targetAPI struct {
	*httptest.Server
	mu     sync.Mutex
	copies []corev1.Secret
}

func newTargetAPI(t *testing.T) *targetAPI {
	a := &targetAPI{}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			_, _ = w.Write([]byte(`{"major":"1","minor":"36","gitVersion":"v1.36.1"}`))
		case "/api/v1/namespaces/kube-system":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"target-uid"}}`))
		case "/api/v1/secrets":
			a.mu.Lock()
			defer a.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "SecretList", "items": a.copies})
		default: // no shadow CompositionDefinition CRD on this target
			http.Error(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *targetAPI) set(copies ...corev1.Secret) {
	a.mu.Lock()
	a.copies = copies
	a.mu.Unlock()
}

func projectedCopy(ns, name, cd string) corev1.Secret {
	return corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: map[string]string{
			deploy.ProjectedByLabel:                   deploy.ProjectedByValue,
			deploy.ProjectedForLabelPrefix + "abcdef": cd,
		}},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"r":{"auth":"planted-xxxxxxxxxxxx"}}}`)},
	}
}

type finalizeEnv struct {
	r   *Reconciler
	cl  client.Client
	rec *record.FakeRecorder
	api *targetAPI
}

// newFinalizeEnv builds a target that holds the projected-credentials finalizer (and `hold`, a second
// finalizer standing for another controller's, so the object stays readable after ours is released)
// and is being deleted.
func newFinalizeEnv(t *testing.T, annotations map[string]string, closed bool) *finalizeEnv {
	t.Helper()
	api := newTargetAPI(t)
	url := api.URL
	if closed {
		api.Close()
	}
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{
			Name: "spoke", Namespace: "krateo-system", Annotations: annotations,
			Finalizers: []string{deploy.TargetFinalizer, "test.io/hold"},
		},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"}, Key: "kubeconfig"},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, tokenSecret(url), hubNamespace()).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).Build()
	if err := cl.Delete(context.Background(), kt); err != nil {
		t.Fatal(err)
	}
	rec := record.NewFakeRecorder(10)
	return &finalizeEnv{r: &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval, rec: rec}, cl: cl, rec: rec, api: api}
}

func (e *finalizeEnv) reconcile(t *testing.T) reconcile.Result {
	t.Helper()
	res, err := e.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (e *finalizeEnv) get(t *testing.T) *compositiondefinitionsv1alpha1.KubernetesTarget {
	t.Helper()
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := e.cl.Get(context.Background(), types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}, kt); err != nil {
		t.Fatal(err)
	}
	return kt
}

func hasFinalizer(kt *compositiondefinitionsv1alpha1.KubernetesTarget) bool {
	for _, f := range kt.Finalizers {
		if f == deploy.TargetFinalizer {
			return true
		}
	}
	return false
}

// Requirement 10: deletion is REFUSED while a projected credential is live. The condition lists the
// copy and the definition using it, and no value; once the copy is gone the deletion completes by
// itself.
func TestFinalize_DeletionRefusedWhileProjectedCredentialsLive(t *testing.T) {
	e := newFinalizeEnv(t, nil, false)
	e.api.set(projectedCopy("creds", "ghcr-pull", "team.app"))

	res := e.reconcile(t)
	kt := e.get(t)
	if !hasFinalizer(kt) {
		t.Fatal("the finalizer was released while a projected credential is live")
	}
	if res.RequeueAfter == 0 {
		t.Error("a refused deletion must be re-checked, so it completes once the copies are removed")
	}
	c := kt.Status.GetCondition(targetreason.TypeProjectedCredentials)
	if string(c.Reason) != targetreason.ProjectedCredentialsLive.Name || c.Status != metav1.ConditionFalse {
		t.Fatalf("condition = %s/%s (%q)", c.Status, c.Reason, c.Message)
	}
	for _, want := range []string{"creds/ghcr-pull", "team.app", deploy.AbandonProjectedCredentialsAnnotation} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("condition message %q lacks %q", c.Message, want)
		}
	}
	if strings.Contains(c.Message, "planted-xxxx") {
		t.Errorf("the condition carries a credential value: %q", c.Message)
	}

	// The copies are removed: the next reconcile releases the finalizer.
	e.api.set()
	e.reconcile(t)
	if hasFinalizer(e.get(t)) {
		t.Fatal("the finalizer was not released once no copy was left")
	}
}

// Requirement 10: the abandon annotation (with a reason) releases the finalizer, leaves the copies,
// and records both in the condition and in an event. An annotation with an empty reason does not.
func TestFinalize_AbandonAnnotationReleasesAndRecordsWhatWasLeft(t *testing.T) {
	e := newFinalizeEnv(t, map[string]string{deploy.AbandonProjectedCredentialsAnnotation: "spoke cluster was decommissioned"}, false)
	e.api.set(projectedCopy("creds", "ghcr-pull", "team.app"))

	e.reconcile(t)
	kt := e.get(t)
	if hasFinalizer(kt) {
		t.Fatal("the abandon annotation did not release the finalizer")
	}
	c := kt.Status.GetCondition(targetreason.TypeProjectedCredentials)
	if string(c.Reason) != targetreason.ProjectedCredentialsAbandoned.Name {
		t.Fatalf("reason = %q", c.Reason)
	}
	for _, want := range []string{"spoke cluster was decommissioned", "creds/ghcr-pull", "team.app"} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("condition message %q lacks %q", c.Message, want)
		}
	}
	select {
	case ev := <-e.rec.Events:
		if !strings.Contains(ev, targetreason.ProjectedCredentialsAbandoned.Name) || strings.Contains(ev, "planted-xxxx") {
			t.Errorf("event = %q", ev)
		}
	default:
		t.Error("no event recorded for the abandoned credentials")
	}

	empty := newFinalizeEnv(t, map[string]string{deploy.AbandonProjectedCredentialsAnnotation: "  "}, false)
	empty.api.set(projectedCopy("creds", "ghcr-pull", "team.app"))
	empty.reconcile(t)
	if !hasFinalizer(empty.get(t)) {
		t.Fatal("an abandon annotation with no reason released the finalizer")
	}
}

// "Could not list" never releases: an unreachable target keeps the deletion refused (Unknown), and
// only the abandon annotation gets past it, recording that the copies could not be listed.
func TestFinalize_UnreachableTargetKeepsDeletionRefused(t *testing.T) {
	e := newFinalizeEnv(t, nil, true)
	res := e.reconcile(t)
	kt := e.get(t)
	if !hasFinalizer(kt) {
		t.Fatal("an unreachable target released the finalizer: 'could not list' was read as 'none'")
	}
	if res.RequeueAfter == 0 {
		t.Error("an unreachable target's refused deletion must be retried")
	}
	c := kt.Status.GetCondition(targetreason.TypeProjectedCredentials)
	if string(c.Reason) != targetreason.ProjectedCredentialsUnknown.Name || c.Status != metav1.ConditionUnknown {
		t.Fatalf("condition = %s/%s", c.Status, c.Reason)
	}

	ab := newFinalizeEnv(t, map[string]string{deploy.AbandonProjectedCredentialsAnnotation: "gone"}, true)
	ab.reconcile(t)
	kt = ab.get(t)
	if hasFinalizer(kt) {
		t.Fatal("the abandon annotation did not release an unreachable target")
	}
	c = kt.Status.GetCondition(targetreason.TypeProjectedCredentials)
	if !strings.Contains(c.Message, "could not be listed") {
		t.Errorf("the abandoned condition must say the copies could not be listed: %q", c.Message)
	}
}

// A target with no finalizer is not touched by the credential logic: it is not listed, and there is
// no ProjectedCredentials condition (control for the live-target test below).
func TestReconcile_NoFinalizerNoCredentialCondition(t *testing.T) {
	api := newTargetAPI(t)
	api.set(projectedCopy("creds", "ghcr-pull", "team.app"))
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "krateo-system"},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"}, Key: "kubeconfig"},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, tokenSecret(api.URL), hubNamespace()).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).Build()
	r := &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}}); err != nil {
		t.Fatal(err)
	}
	got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}, got); err != nil {
		t.Fatal(err)
	}
	for _, c := range got.Status.Conditions {
		if c.Type == targetreason.TypeProjectedCredentials {
			t.Fatalf("a target with no projected credential carries %s", c.Type)
		}
	}
}

// A live target that holds the finalizer reports the copies (Live) and, once they are gone, None.
func TestReconcile_ReportsProjectedCredentialsOnALiveTarget(t *testing.T) {
	api := newTargetAPI(t)
	api.set(projectedCopy("creds", "ghcr-pull", "team.app"))
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "krateo-system", Finalizers: []string{deploy.TargetFinalizer}},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"}, Key: "kubeconfig"},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, tokenSecret(api.URL), hubNamespace()).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).Build()
	r := &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval}
	run := func() *compositiondefinitionsv1alpha1.KubernetesTarget {
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}}); err != nil {
			t.Fatal(err)
		}
		got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}, got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	c := run().Status.GetCondition(targetreason.TypeProjectedCredentials)
	if string(c.Reason) != targetreason.ProjectedCredentialsLive.Name || !strings.Contains(c.Message, "creds/ghcr-pull") {
		t.Fatalf("condition = %s/%s %q", c.Status, c.Reason, c.Message)
	}
	api.set()
	if c := run().Status.GetCondition(targetreason.TypeProjectedCredentials); string(c.Reason) != targetreason.NoProjectedCredentials.Name {
		t.Fatalf("after removal: %s/%s", c.Status, c.Reason)
	}
}
