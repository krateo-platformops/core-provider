package compositiondefinitions

import (
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/krateo-platformops/core-provider/apis"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/credentialuse"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
)

// core-provider#402, fix (2): the ClusterRole lists exactly the referenced Secrets.
//
// core-provider's ServiceAccount can create grants beyond its own permissions, which blueprint RBAC needs,
// so the only bound on the Secrets its credential-use ClusterRole lists is this code. These tests are that
// bound: after any sequence of definitions created, deleted and re-pointed, the ClusterRole names the
// Secrets some definition names, and the ones a hold may still be on, and no other.

const (
	grantsNS     = "team-a"
	grantsIdxNS  = "krateo-credential-use"
	grantsHolder = "credential-use.compositiondefinition.core.krateo.io/team-a"
)

type grantsBench struct {
	t   *testing.T
	cl  client.Client
	g   *credentialGrants
	cds map[string]*compositiondefinitionsv1alpha1.CompositionDefinition
}

func newGrantsBench(t *testing.T, ic interceptor.Funcs) *grantsBench {
	t.Helper()
	sc := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(sc)
	_ = apis.AddToScheme(sc)
	cl := fake.NewClientBuilder().WithScheme(sc).WithInterceptorFuncs(ic).Build()
	g, err := newCredentialGrants(cl, cl, nil, logging.NewNopLogger(), &CredentialUseOptions{ServiceAccount: "core-provider", ServiceAccountNamespace: "krateo-system"})
	if err != nil {
		t.Fatal(err)
	}
	return &grantsBench{t: t, cl: cl, g: g, cds: map[string]*compositiondefinitionsv1alpha1.CompositionDefinition{}}
}

// define creates (or re-points) definition name to the Secret ns/secret, and reconciles it as the gate
// does: Ensure before anything holds.
func (b *grantsBench) define(name, ns, secret string) {
	b.t.Helper()
	cd, ok := b.cds[name]
	if !ok {
		cd = &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: grantsNS}}
		cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "https://example.invalid/c.tgz"}
		b.cds[name] = cd
	}
	cd.Spec.Chart.Credentials = &compositiondefinitionsv1alpha1.Credentials{
		Username:    "u",
		PasswordRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: secret, Namespace: ns}, Key: "password"},
	}
	if ok {
		if err := b.cl.Update(context.Background(), cd); err != nil {
			b.t.Fatal(err)
		}
	} else if err := b.cl.Create(context.Background(), cd); err != nil {
		b.t.Fatal(err)
	}
	if err := b.g.Ensure(context.Background(), chartCredentialRefs(cd)); err != nil {
		b.t.Fatal(err)
	}
}

func (b *grantsBench) remove(name string) {
	b.t.Helper()
	if err := b.cl.Delete(context.Background(), b.cds[name]); err != nil {
		b.t.Fatal(err)
	}
	delete(b.cds, name)
}

func (b *grantsBench) secret(ns, name string, finalizers ...string) {
	b.t.Helper()
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Finalizers: finalizers}}
	if err := b.cl.Create(context.Background(), s); err != nil {
		b.t.Fatal(err)
	}
}

func (b *grantsBench) setFinalizers(ns, name string, finalizers ...string) {
	b.t.Helper()
	s := &corev1.Secret{}
	if err := b.cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, s); err != nil {
		b.t.Fatal(err)
	}
	s.Finalizers = finalizers
	if err := b.cl.Update(context.Background(), s); err != nil {
		b.t.Fatal(err)
	}
}

// index sets the index ConfigMap's lines.
func (b *grantsBench) index(lines ...string) {
	b.t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: grantsIdxNS, Name: credentialuse.IndexName(definitionGroupKind)}}
	err := b.cl.Get(context.Background(), client.ObjectKeyFromObject(cm), cm)
	data := map[string]string{"entries": ""}
	for _, l := range lines {
		data["entries"] += l + "\n"
	}
	cm.Data = data
	if err != nil {
		err = b.cl.Create(context.Background(), cm)
	} else {
		err = b.cl.Update(context.Background(), cm)
	}
	if err != nil {
		b.t.Fatal(err)
	}
}

func (b *grantsBench) prune() {
	b.t.Helper()
	if err := b.g.Prune(context.Background()); err != nil {
		b.t.Fatal(err)
	}
}

// role is the ClusterRole as stored, and the names its Secrets rule carries.
func (b *grantsBench) role() (*rbacv1.ClusterRole, []string) {
	b.t.Helper()
	role := &rbacv1.ClusterRole{}
	if err := b.cl.Get(context.Background(), types.NamespacedName{Name: CredentialUseRoleName}, role); err != nil {
		b.t.Fatal(err)
	}
	return role, grantedNames(role)
}

// wantNames: the ClusterRole lists exactly these Secrets, and a rule for Secrets that names none is never
// stored (a rule with no resourceNames grants every Secret).
func (b *grantsBench) wantNames(when string, want ...string) {
	b.t.Helper()
	role, got := b.role()
	slices.Sort(want)
	if !slices.Equal(got, want) {
		b.t.Errorf("%s: the ClusterRole lists %v, want exactly %v", when, got, want)
	}
	for _, r := range role.Rules {
		if slices.Contains(r.Resources, "secrets") && len(r.ResourceNames) == 0 {
			b.t.Errorf("%s: a Secrets rule with no resourceNames grants EVERY Secret: %+v", when, r)
		}
		for _, v := range r.Verbs {
			if v == "*" {
				b.t.Errorf("%s: wildcard verb in %+v", when, r)
			}
		}
	}
}

func TestCredentialGrants_ClusterRoleListsExactlyTheReferencedSecrets(t *testing.T) {
	b := newGrantsBench(t, interceptor.Funcs{})
	if err := b.g.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	b.wantNames("nothing referenced yet")

	b.define("one", grantsNS, "token-one")
	b.define("two", "other-ns", "token-two")
	b.wantNames("two definitions", "token-one", "token-two")

	// A definition that names no Secret adds none.
	b.cds["three"] = &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: "three", Namespace: grantsNS}}
	b.cds["three"].Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "https://example.invalid/c.tgz"}
	if err := b.cl.Create(context.Background(), b.cds["three"]); err != nil {
		t.Fatal(err)
	}
	if err := b.g.Ensure(context.Background(), chartCredentialRefs(b.cds["three"])); err != nil {
		t.Fatal(err)
	}
	b.prune()
	b.wantNames("a definition with no credentials", "token-one", "token-two")

	// A deleted definition: its Secret goes, the other stays.
	b.remove("one")
	b.prune()
	b.wantNames("after one is deleted", "token-two")

	// A re-pointed definition: the old name goes once nothing holds it, the new one is there first.
	b.define("two", "other-ns", "token-two-b")
	b.wantNames("re-pointed, before the prune", "token-two", "token-two-b")
	b.prune()
	b.wantNames("re-pointed, after the prune", "token-two-b")

	// Two definitions naming one Secret: deleting one keeps it.
	b.define("four", "other-ns", "token-two-b")
	b.remove("two")
	b.prune()
	b.wantNames("one of two users deleted", "token-two-b")

	b.remove("four")
	b.prune()
	b.wantNames("no definition left")
}

func TestCredentialGrants_ANameStaysWhileAHoldMayBeOnIt(t *testing.T) {
	b := newGrantsBench(t, interceptor.Funcs{})
	b.secret(grantsNS, "token", grantsHolder, "example.com/unrelated")
	b.define("one", grantsNS, "token")
	b.remove("one")

	b.prune()
	b.wantNames("the Secret still carries this kind's finalizer", "token")

	// Finalizer gone, but the index still has its line: the line is the record that a hold may exist.
	b.setFinalizers(grantsNS, "token", "example.com/unrelated")
	b.index("/Secret/" + grantsNS + "/token")
	b.prune()
	b.wantNames("the index still has a line for it", "token")

	// Neither: an UNRELATED finalizer does not keep it.
	b.index()
	b.prune()
	b.wantNames("no hold, no line (an unrelated finalizer remains)")
}

func TestCredentialGrants_ALineOfAnotherNameKeepsOnlyThatName(t *testing.T) {
	b := newGrantsBench(t, interceptor.Funcs{})
	b.define("one", grantsNS, "token-a")
	b.define("two", grantsNS, "token-b")
	b.remove("one")
	b.remove("two")
	b.index("/Secret/" + grantsNS + "/token-b")
	b.prune()
	b.wantNames("only token-b has a line", "token-b")
}

func TestCredentialGrants_ASecretThatCannotBeReadKeepsItsName(t *testing.T) {
	failing := false
	b := newGrantsBench(t, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if failing && key.Name == "token" {
			return errors.New("apiserver unreachable")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	b.secret(grantsNS, "token")
	b.define("one", grantsNS, "token")
	b.remove("one")
	failing = true
	b.prune()
	b.wantNames("unreadable is not absent", "token")
	failing = false
	b.prune()
	b.wantNames("readable and free")
}

func TestCredentialGrants_ARestartedProcessDecidesFromTheIndex(t *testing.T) {
	b := newGrantsBench(t, interceptor.Funcs{})
	b.define("one", grantsNS, "token")
	b.remove("one")
	// A new process: nothing remembered of which namespace the Secret was in.
	g, err := newCredentialGrants(b.cl, b.cl, nil, logging.NewNopLogger(), &CredentialUseOptions{ServiceAccount: "core-provider", ServiceAccountNamespace: "krateo-system"})
	if err != nil {
		t.Fatal(err)
	}
	b.g = g
	b.index("/Secret/" + grantsNS + "/token")
	b.prune()
	b.wantNames("the line keeps it after a restart", "token")
	b.index()
	b.prune()
	b.wantNames("no line after a restart")
}

func TestChartCredentialRefs_NamesOnlyTheChartCredentialsSecret(t *testing.T) {
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: grantsNS}}
	if got := chartCredentialRefs(cd); got != nil {
		t.Fatalf("no chart: %v", got)
	}
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "u"}
	if got := chartCredentialRefs(cd); got != nil {
		t.Fatalf("no credentials: %v", got)
	}
	cd.Spec.Chart.Credentials = &compositiondefinitionsv1alpha1.Credentials{PasswordRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: "s", Namespace: "n"}, Key: "k"}}
	got := chartCredentialRefs(cd)
	if len(got) != 1 || got[0].ID() != (credentialuse.ID{Kind: "Secret", Namespace: "n", Name: "s"}) {
		t.Fatalf("refs = %+v", got)
	}
	if got[0].Next != nil {
		t.Fatal("a chained ref is refused whole by provider-runtime v1.22.0")
	}
	// A spec that names a Secret by an empty name or namespace names nothing.
	cd.Spec.Chart.Credentials.PasswordRef.Name = ""
	if got := chartCredentialRefs(cd); got != nil {
		t.Fatalf("empty name: %v", got)
	}
}
