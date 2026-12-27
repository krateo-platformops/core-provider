//go:build envtest

package compositiondefinitions

import (
	"context"
	"fmt"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/secretreference"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	"github.com/krateo-platformops/provider-runtime/pkg/resource/fake"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	record "k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const elsewhere = "secrets-elsewhere"

// grants counts the Roles and RoleBindings in the namespace of the Secret.
func (e *env644) grants(t *testing.T) int {
	t.Helper()
	roles, bindings := &rbacv1.RoleList{}, &rbacv1.RoleBindingList{}
	for _, l := range []client.ObjectList{roles, bindings} {
		if err := e.c.cl.List(context.Background(), l, client.InNamespace(elsewhere)); err != nil {
			t.Fatal(err)
		}
	}
	return len(roles.Items) + len(bindings.Items)
}

// A definition whose passwordRef names a Secret of another namespace, for a chart on http: refused by the namespace rule,
// corrected by a Secret of the own namespace that carries no annotation, refused by the server rule, and deleted while
// it is refused.
func TestEnvtest_SecretReference_PasswordRef(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	e := start644(t)
	if err := e.c.cl.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: elsewhere}}); err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{elsewhere, self642CDNS} {
		if err := e.c.cl.Create(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pw", Namespace: ns}, Data: map[string][]byte{"token": []byte("t")}}); err != nil {
			t.Fatal(err)
		}
	}
	e.charts.add(t, "withpassword", "1.0.0", `{"type":"object"}`)
	credentials := &compositiondefinitionsv1alpha1.Credentials{Username: "u", PasswordRef: &rtv1.SecretKeySelector{Name: "pw", Namespace: elsewhere, Key: "token"}}
	d := e.define(t, "withpassword", "withpassword", func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Chart.Credentials = credentials
	})
	events := record.NewFakeRecorder(100)
	d.r = reconciler.NewReconciler(&fake.Manager{Client: e.kube, Scheme: e.c.cl.Scheme()},
		resource.ManagedKind(compositiondefinitionsv1alpha1.CompositionDefinitionGroupVersionKind),
		reconciler.WithExternalConnecter(&connector{dynamic: e.c.dyn, client: e.c.cs, kube: e.kube, apiReader: e.reader,
			log: logging.NewNopLogger(), pluralizer: pluralizer644{e.c.cs.Discovery()}, leaseTimings: envtestLeaseTimings,
			recorder: events, notices: secretreference.NewNotices()}),
		reconciler.WithCreationGracePeriod(0))
	would := func() (n int) {
		for len(events.Events) > 0 {
			if strings.Contains(<-events.Events, secretreference.EventReason) {
				n++
			}
		}
		return n
	}

	d.rest(6)
	if n := e.grants(t); n != 2 {
		t.Fatalf("control, off: %d grants on the Secret, want the Role and its binding", n)
	}
	if n := would(); n != 0 {
		t.Errorf("off: %d events, want none", n)
	}

	withMode(t, pullsecret.ModeReport)
	d.rest(3)
	d.rest(3)
	if n := would(); n != 2 {
		t.Errorf("report: %d events, want one for each setting", n)
	}
	d.want("report", 1, 1, "True/Available")
	if n := e.grants(t); n != 2 {
		t.Errorf("report: %d grants, want 2", n)
	}

	withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
	refused := func(when string, gen int64, by *pullsecret.Rule) {
		t.Helper()
		if _, err := d.pass(); err == nil {
			t.Fatalf("%s: the pass did not fail", when)
		}
		d.want(when, gen, gen, "False/SecretReferenceRefused")
		if m := d.message("Ready"); !strings.Contains(m, pullsecret.RefPassword+" is refused by "+by.Setting) {
			t.Errorf("%s: message %q must name the reference and %s", when, m, by.Setting)
		}
		if n := e.grants(t); n != 0 {
			t.Errorf("%s: %d grants left on the Secret", when, n)
		}
	}
	refused("namespace on", 1, pullsecret.NamespaceRule)
	rv := d.cd().ResourceVersion
	refused("namespace on, steady", 1, pullsecret.NamespaceRule)
	if got := d.cd().ResourceVersion; got != rv {
		t.Errorf("a steady refusal is written on every pass: %s -> %s", rv, got)
	}
	if dep, _ := d.controller901(); dep.Name == "" {
		t.Error("the controller of a definition that worked before is gone")
	}

	d.edit(func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Chart.Credentials.PasswordRef.Namespace = self642CDNS
	})
	d.rest(6)
	d.want("own namespace, no annotation, http", 2, 2, "True/Available")

	withRules(t, pullsecret.ModeOn, pullsecret.ModeOn)
	refused("server on", 2, pullsecret.ServerRule)
	if gone, err := d.drop802(10); !gone {
		t.Fatalf("a refused definition cannot be deleted: %v, Ready=%s (%q)", err, d.cond("Ready"), d.message("Ready"))
	}
	if n := e.grants(t); n != 0 {
		t.Errorf("deleted: %d grants left", n)
	}
}

// With the namespace rule alone, a definition that is refused can be deleted, whether it worked before or was refused from
// the start.
func TestEnvtest_SecretReference_DeletedWhileTheNamespaceIsRefused(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	e := start644(t)
	ctx := context.Background()
	if err := e.c.cl.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: elsewhere}}); err != nil {
		t.Fatal(err)
	}
	if err := e.c.cl.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pw", Namespace: elsewhere}, Data: map[string][]byte{"token": []byte("t")}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"workedbefore", "refusedatonce"} {
		withRules(t, pullsecret.ModeOff, pullsecret.ModeOff)
		e.charts.add(t, name, "1.0.0", `{"type":"object"}`)
		d := e.define(t, name, name, func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
			cd.Spec.Chart.Credentials = &compositiondefinitionsv1alpha1.Credentials{Username: "u", PasswordRef: &rtv1.SecretKeySelector{Name: "pw", Namespace: elsewhere, Key: "token"}}
		})
		if name == "workedbefore" {
			d.rest(6)
			d.want("control, off", 1, 1, "True/Available")
		}
		withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
		for i := 0; i < 4; i++ { // a new definition needs more than one pass; the refusal is on Ready, checked below
			_, _ = d.pass()
		}
		if got := d.cond("Ready"); got != "False/SecretReferenceRefused" {
			t.Fatalf("%s: Ready=%s (%q), want SecretReferenceRefused", name, got, d.message("Ready"))
		}
		if gone, err := d.drop802(10); !gone {
			t.Fatalf("%s: cannot be deleted: %v, Ready=%s (%q)", name, err, d.cond("Ready"), d.message("Ready"))
		}
		if n := e.grants(t); n != 0 {
			t.Errorf("%s: %d grants left", name, n)
		}
	}
}

// A remote definition whose KubernetesTarget names a kubeconfig Secret of another namespace: refused while it
// lives, held while it is deleted, and cleaned up on the target once the reference is corrected.
func TestEnvtest_SecretReference_KubeconfigRef(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	e := start644(t)
	e.remote(t)
	ctx := context.Background()
	if err := e.c.cl.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: elsewhere}}); err != nil {
		t.Fatal(err)
	}
	own := &corev1.Secret{}
	if err := e.c.cl.Get(ctx, client.ObjectKey{Namespace: self642CDNS, Name: "spoke"}, own); err != nil {
		t.Fatal(err)
	}
	if err := e.c.cl.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: elsewhere}, Data: own.Data}); err != nil {
		t.Fatal(err)
	}
	target := func(f func(*compositiondefinitionsv1alpha1.KubernetesTarget)) {
		t.Helper()
		kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		if err := e.c.cl.Get(ctx, client.ObjectKey{Namespace: self642CDNS, Name: "spoke"}, kt); err != nil {
			t.Fatal(err)
		}
		f(kt)
		if err := e.c.cl.Update(ctx, kt); err != nil {
			t.Fatal(err)
		}
	}
	e.charts.add(t, "viatarget", "1.0.0", `{"type":"object"}`)
	d := e.define(t, "viatarget", "viatarget", func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		onSpoke649(cd)
		cd.Spec.Chart.Url = e.publicURL("viatarget", "1.0.0")
	})
	target(func(kt *compositiondefinitionsv1alpha1.KubernetesTarget) { kt.Spec.KubeconfigRef.Namespace = elsewhere })
	d.rest(6) // control: with the rule off the target is reached through the Secret of the other namespace
	crds := func() (names []string) {
		t.Helper()
		l := &apiextensionsv1.CustomResourceDefinitionList{}
		if err := e.spoke.List(ctx, l); err != nil {
			t.Fatal(err)
		}
		for _, c := range l.Items {
			if c.Spec.Group == "composition.krateo.io" {
				names = append(names, c.Name)
			}
		}
		return names
	}
	if len(crds()) != 1 {
		t.Fatalf("premise: the target serves %v, want one Kind", crds())
	}

	withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
	for i := 0; i < 2; i++ {
		if _, err := d.pass(); err == nil {
			t.Fatal("the pass did not fail")
		}
		d.want("on", 1, 1, "False/SecretReferenceRefused")
	}
	if ts := d.cd().Status.Target; ts == nil || ts.ConnectionStatus != "Down" {
		t.Errorf("status.target = %+v, want Down", ts)
	}

	if gone, _ := d.drop802(4); gone {
		t.Fatal("the definition was released although its target was not reached: what is on it is left behind unseen")
	}
	if d.cond("Ready") != "False/TeardownAwaitingDecision" || !strings.Contains(d.message("Ready"), pullsecret.RefKubeconfig+" is refused") {
		t.Errorf("held: Ready=%s (%q), want TeardownAwaitingDecision that names the refusal", d.cond("Ready"), d.message("Ready"))
	}
	if len(crds()) != 1 {
		t.Errorf("the target was changed while it was refused: %v", crds())
	}

	target(func(kt *compositiondefinitionsv1alpha1.KubernetesTarget) {
		kt.Spec.KubeconfigRef.Namespace = self642CDNS
	})
	if !d.passes1035(10) {
		t.Fatalf("corrected, and the deletion does not end: Ready=%s (%q)", d.cond("Ready"), d.message("Ready"))
	}
	if left := crds(); len(left) != 0 {
		t.Errorf("left on the target: %v", left)
	}
}

// A refused authnUrl: the definition says so and the controller on the target loses the URL; nothing else stops.
func TestEnvtest_SecretReference_AuthnURL(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	e := start644(t)
	e.remote(t)
	ctx := context.Background()
	key := client.ObjectKey{Namespace: self642CDNS, Name: "spoke"}
	setURL := func(url string) {
		t.Helper()
		kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		if err := e.c.cl.Get(ctx, key, kt); err != nil {
			t.Fatal(err)
		}
		kt.Spec.AuthnURL = url
		if err := e.c.cl.Update(ctx, kt); err != nil {
			t.Fatal(err)
		}
	}
	setURL("http://authn.example")
	e.charts.add(t, "viaauthn", "1.0.0", `{"type":"object"}`)
	d := e.define(t, "viaauthn", "viaauthn", func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		onSpoke649(cd)
		cd.Spec.Chart.Url = e.publicURL("viaauthn", "1.0.0")
	})
	uses := func(url string) bool {
		t.Helper()
		l := &corev1.ConfigMapList{}
		if err := e.spoke.List(ctx, l); err != nil {
			t.Fatal(err)
		}
		return strings.Contains(fmt.Sprint(l.Items), url)
	}
	d.rest(6)
	if !uses("http://authn.example") {
		t.Fatal("control, off: the controller on the target was not given the URL")
	}

	withRules(t, pullsecret.ModeOff, pullsecret.ModeOn)
	for i := 0; i < 5; i++ {
		if _, err := d.pass(); err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
		d.want(fmt.Sprintf("on, pass %d", i), 1, 1, "False/SecretReferenceRefused")
	}
	if !strings.Contains(d.message("Ready"), pullsecret.RefAuthnURL+" is refused") || d.cond("Synced") != "True/ReconcileSuccess" {
		t.Errorf("Ready message %q, Synced %s", d.message("Ready"), d.cond("Synced"))
	}
	if uses("http://authn.example") {
		t.Error("the controller on the target still has the refused URL")
	}
	rv := d.cd().ResourceVersion
	if _, err := d.pass(); err != nil || d.cd().ResourceVersion != rv {
		t.Errorf("a steady refusal is written on every pass: %s -> %s (%v)", rv, d.cd().ResourceVersion, err)
	}

	sec := &corev1.Secret{}
	if err := e.c.cl.Get(ctx, key, sec); err != nil {
		t.Fatal(err)
	}
	sec.Annotations = map[string]string{pullsecret.AuthnHostAnnotation: "authn.example"}
	if err := e.c.cl.Update(ctx, sec); err != nil {
		t.Fatal(err)
	}
	setURL("https://authn.example")
	d.rest(6)
	if !uses("https://authn.example") {
		t.Error("the accepted URL did not reach the target")
	}

	setURL("http://authn.example")
	if gone, err := d.drop802(10); !gone {
		t.Fatalf("a refused authnUrl stops a deletion: %v, Ready=%s (%q)", err, d.cond("Ready"), d.message("Ready"))
	}
}
