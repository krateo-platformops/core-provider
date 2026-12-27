package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/secretreference"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	record "k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// withRules sets both rules for one test.
func withRules(t *testing.T, namespace, server pullsecret.Mode) {
	t.Helper()
	pullsecret.NamespaceRule.Set(namespace)
	pullsecret.ServerRule.Set(server)
	t.Cleanup(func() {
		pullsecret.NamespaceRule.Set(pullsecret.ModeOff)
		pullsecret.ServerRule.Set(pullsecret.ModeOff)
	})
}

func withMode(t *testing.T, m pullsecret.Mode) {
	t.Helper()
	withRules(t, m, m)
}

// kubeconfigElsewhere points the fixture's target at a Secret of another namespace.
func kubeconfigElsewhere(t *testing.T, c *connector) {
	t.Helper()
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	key := client.ObjectKey{Namespace: "team", Name: "spoke"}
	if err := c.kube.Get(context.Background(), key, kt); err != nil {
		t.Fatal(err)
	}
	kt.Spec.KubeconfigRef.Namespace = "other"
	if err := c.kube.Update(context.Background(), kt); err != nil {
		t.Fatal(err)
	}
}

// A live definition whose target's kubeconfig Secret must not be used says so on Ready, and stops there. With the
// rule off, the same definition fails in Connect as before.
func TestConnectObserve_RefusedKubeconfig(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	c, _, _ := connectorForUnreadableKubeconfig(t)
	kubeconfigElsewhere(t, c)
	cd := deletedRemoteCD(nil)
	cd.DeletionTimestamp = nil
	if _, err := c.Connect(context.Background(), cd); err == nil || pullsecret.AsRefusal(err) != nil {
		t.Fatalf("control, off: Connect = %v, want the failed read", err)
	}

	withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
	ext, err := c.Connect(context.Background(), cd)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ext.Observe(context.Background(), cd)
	if err == nil || !reconciler.IsReadyAssessed(err) {
		t.Fatalf("Observe error = %v, want an assessed one", err)
	}
	ready := cd.GetCondition(rtv1.TypeReady)
	if ready.Status != metav1.ConditionFalse || string(ready.Reason) != cdreason.ReasonSecretReferenceRefused || !strings.Contains(ready.Message, pullsecret.RefKubeconfig) {
		t.Errorf("Ready = %s/%s (%q)", ready.Status, ready.Reason, ready.Message)
	}
	if ts := cd.Status.Target; ts == nil || ts.ConnectionStatus != "Down" {
		t.Errorf("status.target = %+v, want Down: nothing asked the target", ts)
	}
}

// A page may show only the first 140 characters of a message: for every reference that the namespace rule refuses, the
// condition is complete within them. (On a KubernetesTarget the message is the refusal alone, which is shorter.)
func TestNamespaceRefusals_FitIn140Characters(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
	fits := func(cd *compositiondefinitionsv1alpha1.CompositionDefinition, refusal *pullsecret.Refusal) {
		t.Helper()
		m := cd.GetCondition(rtv1.TypeReady).Message
		if i := strings.Index(m, refusal.Error()); i < 0 || i+len(refusal.Error()) > 140 {
			t.Errorf("message %q (%d characters) does not show %q within the first 140", m, len(m), refusal)
		}
	}
	for _, refusal := range []*pullsecret.Refusal{pullsecret.PasswordNamespace("creds", "team"), pullsecret.PullSecretNamespace("creds", "team")} {
		cd := wiringCD(false, true)
		cd.Annotations = map[string]string{"krateo.io/paused": "true"} // nothing to withdraw here
		e := &external{log: logging.NewNopLogger()}
		if _, _, handled := e.refuseChartReference(context.Background(), cd, refusal, logging.NewNopLogger()); !handled {
			t.Fatalf("%v is not handled as a refusal", refusal)
		}
		fits(cd, refusal)
	}

	c, _, _ := connectorForUnreadableKubeconfig(t)
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "cluster-paris-1"}}
	kt.Spec.KubeconfigRef = rtv1.SecretKeySelector{Namespace: "other", Name: "kubeconfig", Key: "kubeconfig"}
	if err := c.kube.Create(context.Background(), kt); err != nil {
		t.Fatal(err)
	}
	cd := deletedRemoteCD(nil)
	cd.DeletionTimestamp = nil
	cd.Spec.Deploy.TargetRef.Name = kt.Name
	ext, err := c.Connect(context.Background(), cd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ext.Observe(context.Background(), cd); err == nil {
		t.Fatal("Observe did not refuse the target")
	}
	if m := cd.GetCondition(rtv1.TypeReady).Message; !strings.HasPrefix(m, "KubernetesTarget "+kt.Name+": ") {
		t.Errorf("message %q does not say which target", m)
	}
	fits(cd, pullsecret.KubeconfigNamespace("other", "team"))
}

// Deleted, the same definition is held and says why: a refusal is not "the target is gone". The annotation releases it.
func TestConnectObserve_RefusedKubeconfigDuringDelete(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
	c, _, _ := connectorForUnreadableKubeconfig(t)
	kubeconfigElsewhere(t, c)

	cd := deletedRemoteCD(nil)
	ext, err := c.Connect(context.Background(), cd)
	if err != nil {
		t.Fatal(err)
	}
	obs, err := ext.Observe(context.Background(), cd)
	if err == nil || !reconciler.IsReadyAssessed(err) {
		t.Fatalf("Observe = %+v, %v; want an error that holds the finalizer", obs, err)
	}
	ready := cd.GetCondition(rtv1.TypeReady)
	if string(ready.Reason) != cdreason.ReasonTeardownAwaitingDecision || !strings.Contains(ready.Message, pullsecret.RefKubeconfig+" is refused") {
		t.Errorf("Ready = %s/%s (%q), want TeardownAwaitingDecision that names the refusal", ready.Status, ready.Reason, ready.Message)
	}

	cd = deletedRemoteCD(map[string]string{cdreason.AbandonRemoteSeedAnnotation: "cluster gone"})
	if ext, err = c.Connect(context.Background(), cd); err != nil {
		t.Fatal(err)
	}
	if obs, err = ext.Observe(context.Background(), cd); err != nil || obs.ResourceExists {
		t.Errorf("abandoned: Observe = %+v, %v; want the finalizer released", obs, err)
	}
}

// A refused authnUrl is said at the end of a pass that went well; a failure the pass found itself stays.
func TestRefuseAuthnURL(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	e := &external{authnURLRefusal: pullsecret.AuthnURL("http://authn.example", nil), log: logging.NewNopLogger()}
	cd := wiringCD(true, false)
	cd.SetConditions(cdreason.Available.Condition())
	e.refuseAuthnURL(cd, rtv1.Condition{})
	first := cd.GetCondition(rtv1.TypeReady)
	if first.Status != metav1.ConditionFalse || string(first.Reason) != cdreason.ReasonSecretReferenceRefused || !strings.Contains(first.Message, "KubernetesTarget team/spoke") {
		t.Fatalf("Ready = %s/%s (%q)", first.Status, first.Reason, first.Message)
	}
	// The next pass writes Available in between: the condition that is stored must not change.
	stored := first
	stored.LastTransitionTime = metav1.Unix(1000, 0)
	cd.SetConditions(cdreason.Available.Condition())
	e.refuseAuthnURL(cd, stored)
	if got := cd.GetCondition(rtv1.TypeReady); got != stored {
		t.Errorf("a steady refusal changes the condition: %+v, was %+v", got, stored)
	}
	cd.SetConditions(cdreason.ChartDigestMismatch.WithMessage("another chart"))
	e.refuseAuthnURL(cd, stored)
	if got := cd.GetCondition(rtv1.TypeReady); string(got.Reason) != cdreason.ReasonChartDigestMismatch {
		t.Errorf("the pass's own failure was replaced by %s", got.Reason)
	}
}

// Report says once per change what "on" would refuse, and off and on say nothing.
func TestReportReferences(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	events := record.NewFakeRecorder(10)
	e := &external{mgmtDynamic: wiringFake(), notices: secretreference.NewNotices(), rec: events, log: logging.NewNopLogger()}
	cd := wiringCD(false, true) // creds/chart-pw, for a definition of team
	report := func(m pullsecret.Mode, times int) (said []string) {
		withMode(t, m)
		for i := 0; i < times; i++ {
			e.reportReferences(context.Background(), cd, logging.NewNopLogger())
		}
		for len(events.Events) > 0 {
			said = append(said, <-events.Events)
		}
		return said
	}
	if s := append(report(pullsecret.ModeOff, 2), report(pullsecret.ModeOn, 2)...); len(s) != 0 {
		t.Errorf("off and on: %q, want nothing", s)
	}
	s := report(pullsecret.ModeReport, 3)
	if len(s) != 1 || !strings.Contains(s[0], secretreference.EventReason) || !strings.Contains(s[0], pullsecret.RefPassword) || !strings.HasPrefix(s[0], "Warning") {
		t.Fatalf("report: %q, want one Warning", s)
	}
	cd.Spec.Chart.Credentials.PasswordRef.Namespace = "team" // there is no such Secret: not judged
	if s = report(pullsecret.ModeReport, 2); len(s) != 0 {
		t.Errorf("a Secret that cannot be read: %q, want nothing", s)
	}
	cd.Spec.Chart.Credentials = &compositiondefinitionsv1alpha1.Credentials{PullSecretRef: &compositiondefinitionsv1alpha1.PullSecretReference{Namespace: "creds", Name: "pull"}}
	if s = report(pullsecret.ModeReport, 2); len(s) != 1 || !strings.Contains(s[0], pullsecret.RefPullSecret) {
		t.Errorf("another reference: %q, want one Warning about it", s)
	}
}

// Each setting reports for itself. A reference that breaks both gives one event per setting that reports, and none for the
// server while the namespace rule refuses it already.
func TestReportReferences_EveryCombination(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	for _, namespace := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
		for _, server := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
			withRules(t, namespace, server)
			events := record.NewFakeRecorder(10)
			e := &external{mgmtDynamic: wiringFake(wiringSecret(nil)), notices: secretreference.NewNotices(), rec: events, log: logging.NewNopLogger()}
			for i := 0; i < 2; i++ {
				e.reportReferences(context.Background(), wiringCD(false, true), logging.NewNopLogger()) // creds/chart-pw, names no registry
			}
			said := ""
			n := len(events.Events)
			for len(events.Events) > 0 {
				said += <-events.Events
			}
			wantNS, wantServer := namespace == pullsecret.ModeReport, server == pullsecret.ModeReport && namespace != pullsecret.ModeOn
			want := 0
			for _, w := range []bool{wantNS, wantServer} {
				if w {
					want++
				}
			}
			if n != want || strings.Contains(said, pullsecret.NamespaceRule.Setting) != wantNS || strings.Contains(said, pullsecret.ServerRule.Setting) != wantServer {
				t.Errorf("namespace=%s server=%s: %d events %q, want namespace %v, server %v", namespace, server, n, said, wantNS, wantServer)
			}
		}
	}
}

// A definition refused at the chart fetch loses its copy on the target. A paused one writes nothing.
func TestRefuseChartReference_RemovesTheCopyOnTheTarget(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
	for _, paused := range []bool{true, false} {
		spoke := wiringFake(wiringSecret(map[string]any{deploy.ProjectedByLabel: deploy.ProjectedByValue}), wiringShadow())
		e := &external{mgmtDynamic: wiringFake(wiringSecret(nil)), dynamic: spoke, remoteHooks: wiringHooks(), log: logging.NewNopLogger()}
		cd := wiringCD(true, true)
		if paused {
			cd.Annotations = map[string]string{"krateo.io/paused": "true"}
		}
		refusal := pullsecret.PasswordNamespace("creds", "team")
		_, err, handled := e.refuseChartReference(context.Background(), cd, errors.Join(errors.New("getting chart info"), refusal), logging.NewNopLogger())
		if !handled || !reconciler.IsReadyAssessed(err) || string(cd.GetCondition(rtv1.TypeReady).Reason) != cdreason.ReasonSecretReferenceRefused {
			t.Fatalf("handled %v, err %v, Ready %+v", handled, err, cd.GetCondition(rtv1.TypeReady))
		}
		if _, there := spokeHasSecret(spoke); there != paused {
			t.Errorf("paused %v: the copy is there: %v", paused, there)
		}
	}
	// Any other error is somebody else's.
	if _, _, handled := (&external{}).refuseChartReference(context.Background(), wiringCD(false, true), errors.New("dial tcp"), logging.NewNopLogger()); handled {
		t.Error("an error that is no refusal was handled as one")
	}
}
