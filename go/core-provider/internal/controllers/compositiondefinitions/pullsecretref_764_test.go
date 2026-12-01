package compositiondefinitions

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #764 WIRING: the remote seed and teardown project the pull secret, guard the target, and never
// surface the token. The credential steps are the real ones against fake hub and spoke clients.

const (
	token764   = "planted-xxxxxxxxxxxx"
	dockerCfg  = `{"auths":{"registry.example":{"auth":"%s"}}}`
	hubNS      = "krateo-system"
	targetName = "spoke"
)

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func pullSecretHub(ns string, annotations map[string]any, typ string) *unstructured.Unstructured {
	import64 := b64
	md := map[string]any{"namespace": ns, "name": "ghcr-pull"}
	if annotations != nil {
		md["annotations"] = annotations
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "metadata": md, "type": typ,
		"data": map[string]any{".dockerconfigjson": import64(fmt.Sprintf(dockerCfg, import64("svc:"+token764)))},
	}}
}

func pullCD(secretNS string) *compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := wiringCD(true, false)
	cd.Spec.Chart.Credentials = &compositiondefinitionsv1alpha1.Credentials{
		PullSecretRef: &compositiondefinitionsv1alpha1.PullSecretReference{Namespace: secretNS, Name: "ghcr-pull"},
	}
	return cd
}

func targetClient(t *testing.T) (*compositiondefinitionsv1alpha1.KubernetesTarget, client.Client) {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := compositiondefinitionsv1alpha1.SchemeBuilder.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "spoke"}}
	return kt, fake.NewClientBuilder().WithScheme(s).WithObjects(kt).Build()
}

func ktGet(t *testing.T, c client.Client) (*compositiondefinitionsv1alpha1.KubernetesTarget, error) {
	t.Helper()
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "team", Name: "spoke"}, kt)
	return kt, err
}

func realGuardHooks() remoteSeedHooks {
	h := wiringHooks()
	h.ensureTargetGuard = nil // the real step
	return h
}

// Requirement 9 and 10 end to end through the seed: the pull secret reaches the target as a
// dockerconfigjson Secret, the KubernetesTarget now holds the finalizer, and deleting the target is
// HELD (it stays, with a deletionTimestamp) instead of completing.
func TestSeedRemoteTarget_ProjectsPullSecretAndTargetDeletionIsRefused_764(t *testing.T) {
	kt, mgmt := targetClient(t)
	_ = kt
	spoke := wiringFake()
	e := &external{mgmt: mgmt, mgmtDynamic: wiringFake(pullSecretHub("team", nil, "kubernetes.io/dockerconfigjson")), dynamic: spoke, remoteHooks: realGuardHooks()}

	if err := e.seedRemoteTargetIfNeeded(context.Background(), pullCD("team"), schema.GroupVersionResource{}, schema.GroupVersionKind{}); err != nil {
		t.Fatal(err)
	}
	got, err := spoke.Resource(wiringSecretGVR).Namespace("team").Get(context.Background(), "ghcr-pull", metav1.GetOptions{})
	if err != nil {
		t.Fatal("the pull secret was not projected to the target")
	}
	if typ, _, _ := unstructured.NestedString(got.Object, "type"); typ != "kubernetes.io/dockerconfigjson" {
		t.Fatalf("projected type = %q", typ)
	}

	live, err := ktGet(t, mgmt)
	if err != nil {
		t.Fatal(err)
	}
	holds := false
	for _, f := range live.Finalizers {
		holds = holds || f == deploy.TargetFinalizer
	}
	if !holds {
		t.Fatalf("the KubernetesTarget has no %s finalizer after a credential was projected onto it: %v", deploy.TargetFinalizer, live.Finalizers)
	}

	// Deleting the target is refused: it is still there, only marked.
	if err := mgmt.Delete(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	after, err := ktGet(t, mgmt)
	if err != nil {
		t.Fatalf("deleting the target completed although a projected credential is live: %v", err)
	}
	if after.DeletionTimestamp == nil {
		t.Fatal("the delete was not recorded")
	}
}

// A passwordRef projection (#761) guards the target the same way.
func TestSeedRemoteTarget_PasswordRefProjectionAlsoGuardsTheTarget_764(t *testing.T) {
	_, mgmt := targetClient(t)
	spoke := wiringFake()
	cd := wiringCD(true, true)
	e := &external{mgmt: mgmt, mgmtDynamic: wiringFake(wiringSecret(nil)), dynamic: spoke, remoteHooks: realGuardHooks()}
	if err := e.seedRemoteTargetIfNeeded(context.Background(), cd, schema.GroupVersionResource{}, schema.GroupVersionKind{}); err != nil {
		t.Fatal(err)
	}
	live, _ := ktGet(t, mgmt)
	if len(live.Finalizers) != 1 || live.Finalizers[0] != deploy.TargetFinalizer {
		t.Fatalf("finalizers = %v", live.Finalizers)
	}
}

// A remote definition that names NO credential does not put the finalizer on its target.
func TestSeedRemoteTarget_NoCredentialNoFinalizer_764(t *testing.T) {
	_, mgmt := targetClient(t)
	e := &external{mgmt: mgmt, mgmtDynamic: wiringFake(), dynamic: wiringFake(), remoteHooks: realGuardHooks()}
	if err := e.seedRemoteTargetIfNeeded(context.Background(), wiringCD(true, false), schema.GroupVersionResource{}, schema.GroupVersionKind{}); err != nil {
		t.Fatal(err)
	}
	if live, _ := ktGet(t, mgmt); len(live.Finalizers) != 0 {
		t.Fatalf("finalizers = %v", live.Finalizers)
	}
}

// Requirement 8 through the seed: a pull secret in another namespace without the opt-in is refused
// with the annotation named, and nothing is projected.
func TestSeedRemoteTarget_CrossNamespacePullSecretNeedsTheOptIn_764(t *testing.T) {
	_, mgmt := targetClient(t)
	spoke := wiringFake()
	e := &external{mgmt: mgmt, mgmtDynamic: wiringFake(pullSecretHub(hubNS, nil, "kubernetes.io/dockerconfigjson")), dynamic: spoke, remoteHooks: realGuardHooks()}
	err := e.seedRemoteTargetIfNeeded(context.Background(), pullCD(hubNS), schema.GroupVersionResource{}, schema.GroupVersionKind{})
	if err == nil || !strings.Contains(err.Error(), pullsecret.AllowedNamespacesAnnotation) {
		t.Fatalf("err = %v", err)
	}
	if _, gerr := spoke.Resource(wiringSecretGVR).Namespace(hubNS).Get(context.Background(), "ghcr-pull", metav1.GetOptions{}); gerr == nil {
		t.Fatal("a refused pull secret was projected")
	}

	e.mgmtDynamic = wiringFake(pullSecretHub(hubNS, map[string]any{pullsecret.AllowedNamespacesAnnotation: "team"}, "kubernetes.io/dockerconfigjson"))
	if err := e.seedRemoteTargetIfNeeded(context.Background(), pullCD(hubNS), schema.GroupVersionResource{}, schema.GroupVersionKind{}); err != nil {
		t.Fatalf("opted-in cross-namespace refused: %v", err)
	}
}

// Teardown: the definition leaves, the copy goes with it.
func TestTeardownRemoteSeed_RemovesTheProjectedPullSecret_764(t *testing.T) {
	_, mgmt := targetClient(t)
	spoke := wiringFake()
	e := &external{mgmt: mgmt, mgmtDynamic: wiringFake(pullSecretHub("team", nil, "kubernetes.io/dockerconfigjson")), dynamic: spoke, remoteHooks: realGuardHooks()}
	cd := pullCD("team")
	if err := e.seedRemoteTargetIfNeeded(context.Background(), cd, schema.GroupVersionResource{}, schema.GroupVersionKind{}); err != nil {
		t.Fatal(err)
	}
	if err := e.teardownRemoteSeedIfNeeded(context.Background(), cd); err != nil {
		t.Fatal(err)
	}
	if _, err := spoke.Resource(wiringSecretGVR).Namespace("team").Get(context.Background(), "ghcr-pull", metav1.GetOptions{}); err == nil {
		t.Fatal("teardown left the projected pull secret on the target")
	}
}

type captureLog struct {
	mu    *sync.Mutex
	lines *[]string
}

func (c captureLog) rec(level, msg string, kv ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	*c.lines = append(*c.lines, level+" "+msg+" "+fmt.Sprint(kv...))
}
func (c captureLog) Info(msg string, kv ...any)  { c.rec("info", msg, kv...) }
func (c captureLog) Debug(msg string, kv ...any) { c.rec("debug", msg, kv...) }
func (c captureLog) Error(err error, msg string, kv ...any) {
	c.rec("error", msg+" "+err.Error(), kv...)
}
func (c captureLog) Warn(msg string, kv ...any)       { c.rec("warn", msg, kv...) }
func (c captureLog) WithValues(...any) logging.Logger { return c }
func (c captureLog) WithName(string) logging.Logger   { return c }

// Requirement 7: plant a recognisable token, run the success path and the failure paths of the remote
// seed and of the hub pull, and assert it is in no log line, event or error. The control: the failure
// paths did produce errors, so an empty capture is not a vacuous pass.
func TestPullSecretTokenIsNeverSurfaced_764(t *testing.T) {
	var lines []string
	log := captureLog{mu: &sync.Mutex{}, lines: &lines}
	rec := events.NewFakeRecorder(50)
	var errs []string
	note := func(err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}

	secrets := map[string]*unstructured.Unstructured{
		"ok":         pullSecretHub("team", nil, "kubernetes.io/dockerconfigjson"),
		"wrong type": pullSecretHub("team", nil, "Opaque"),
	}
	for name, sec := range secrets {
		_, mgmt := targetClient(t)
		e := &external{mgmt: mgmt, mgmtDynamic: wiringFake(sec), dynamic: wiringFake(), remoteHooks: realGuardHooks(), log: log, rec: rec}
		note(e.seedRemoteTargetIfNeeded(context.Background(), pullCD("team"), schema.GroupVersionResource{}, schema.GroupVersionKind{}))
		note(e.teardownRemoteSeedIfNeeded(context.Background(), pullCD("team")))
		_ = name
	}
	// cross-namespace refusal and a missing Secret
	_, mgmt := targetClient(t)
	e := &external{mgmt: mgmt, mgmtDynamic: wiringFake(pullSecretHub(hubNS, nil, "kubernetes.io/dockerconfigjson")), dynamic: wiringFake(), remoteHooks: realGuardHooks(), log: log, rec: rec}
	note(e.seedRemoteTargetIfNeeded(context.Background(), pullCD(hubNS), schema.GroupVersionResource{}, schema.GroupVersionKind{}))
	e.mgmtDynamic = wiringFake()
	note(e.seedRemoteTargetIfNeeded(context.Background(), pullCD("team"), schema.GroupVersionResource{}, schema.GroupVersionKind{}))

	// The hub pull itself: no entry for the chart's host, and the unsupported shapes.
	hubPull := wiringFake(pullSecretHub("team", nil, "kubernetes.io/dockerconfigjson"))
	for _, url := range []string{"oci://other.example/c", "http://registry.example/c"} {
		c := pullCD("team").Spec.Chart
		c.Url = url
		_, _, err := chart.ChartInfoFromSpec(context.Background(), hubPull, c, "team")
		note(err)
	}

	if len(errs) < 5 {
		t.Fatalf("control: only %d failure paths produced an error (%v); the paths did not run", len(errs), errs)
	}
	surfaced := strings.Join(append(errs, lines...), "\n")
	for len(rec.Events) > 0 {
		surfaced += "\n" + <-rec.Events
	}
	for _, leak := range []string{token764, b64("svc:" + token764), b64(fmt.Sprintf(dockerCfg, b64("svc:"+token764)))} {
		if strings.Contains(surfaced, leak) {
			t.Fatalf("a log line, event or error carries the credential %q:\n%s", leak, surfaced)
		}
	}
}
