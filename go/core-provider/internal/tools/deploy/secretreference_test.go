package deploy

import (
	"context"
	"strings"
	"testing"
	"time"

	definitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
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

const teamChart = "oci://registry.example/charts/app"

// teamSecret is team/chart-pw, naming host as its registry ("" = no annotation).
func teamSecret(host string) *unstructured.Unstructured {
	u := secretObj("team", "chart-pw", nil, map[string]any{"token": b64Secret})
	if host != "" {
		u.SetAnnotations(map[string]string{pullsecret.ChartRegistryAnnotation: host})
	}
	return u
}

func teamShadow(name, url string) *unstructured.Unstructured {
	u := shadowCD("team", name, "team", "chart-pw")
	_ = unstructured.SetNestedField(u.Object, url, "spec", "chart", "url")
	return u
}

// The grant on the credential Secret, per mode and reference.
func TestPullSecretGrant_ModeOfTheRule(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	optedIn := hubPullSecret("creds", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-a"})
	password := func(ns string) *definitionsv1alpha1.ChartInfo { return credChart(ns, "chart-pw", "token") }
	own := teamSecret("registry.example")
	for _, tc := range []struct {
		name    string
		mode    pullsecret.Mode
		chart   *definitionsv1alpha1.ChartInfo
		cdNS    string
		secrets []runtime.Object
		want    grantGate
	}{
		{"off, password elsewhere", pullsecret.ModeOff, password("creds"), "team", nil, grantAllowed},
		{"report, password elsewhere", pullsecret.ModeReport, password("creds"), "team", nil, grantAllowed},
		{"on, password elsewhere", pullsecret.ModeOn, password("creds"), "team", nil, grantDenied},
		{"on, password own and named", pullsecret.ModeOn, password("team"), "team", []runtime.Object{own}, grantAllowed},
		{"on, password own and not named", pullsecret.ModeOn, password("team"), "team", []runtime.Object{teamSecret("")}, grantDenied},
		{"on, password own and not readable", pullsecret.ModeOn, password("team"), "team", nil, grantUnknown},
		{"off, pull secret elsewhere, opted in", pullsecret.ModeOff, revokeSpec(), "tenant-a", []runtime.Object{optedIn}, grantAllowed},
		{"on, pull secret elsewhere, opted in", pullsecret.ModeOn, revokeSpec(), "tenant-a", []runtime.Object{optedIn}, grantDenied},
		{"on, pull secret own", pullsecret.ModeOn, revokeSpec(), "creds", nil, grantAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withMode(t, tc.mode)
			if got := pullSecretGrant(contractCtx(), credFake(tc.secrets...), tc.chart, tc.cdNS); got != tc.want {
				t.Errorf("gate = %v, want %v", got, tc.want)
			}
		})
	}
}

// The grant under every combination of the two settings.
func TestPullSecretGrant_EveryCombination(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	for _, namespace := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
		for _, server := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
			for _, ns := range []string{"team", "creds"} {
				withRules(t, namespace, server)
				secret := teamSecret("") // names no registry
				secret.SetNamespace(ns)
				want := grantAllowed
				if server == pullsecret.ModeOn || (ns != "team" && namespace == pullsecret.ModeOn) {
					want = grantDenied
				}
				if got := pullSecretGrant(contractCtx(), credFake(secret), credChart(ns, "chart-pw", "token"), "team"); got != want {
					t.Errorf("namespace=%s server=%s, password in %s: gate = %v, want %v", namespace, server, ns, got, want)
				}
				pull := hubPullSecret("creds", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "team"})
				want = grantAllowed
				if ns != "team" && namespace == pullsecret.ModeOn {
					want = grantDenied
				}
				cdNS := "team"
				if ns == "team" { // the Secret's own namespace
					cdNS = "creds"
				}
				if got := pullSecretGrant(contractCtx(), credFake(pull), revokeSpec(), cdNS); got != want {
					t.Errorf("namespace=%s server=%s, pull secret for %s: gate = %v, want %v", namespace, server, cdNS, got, want)
				}
			}
		}
	}
}

// A grant made before the rule was on: Lookup sees drift, a Deploy removes it, and so does
// RevokeRefusedCredentialGrant, which a pass that ends at the refusal calls. The control is a second
// definition that may still use the Secret.
func TestARefusedReferenceLosesItsGrant(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	for _, via := range []string{"Deploy", "RevokeRefusedCredentialGrant"} {
		t.Run(via, func(t *testing.T) {
			withMode(t, pullsecret.ModeOff)
			root := mountShipped(t, nil)
			dyn := contractCluster(hubPullSecret("creds", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-a"}))
			deployWith(t, root, dyn, never)
			revoke := func(needed func(context.Context, string, string) (bool, error)) {
				t.Helper()
				if via == "Deploy" {
					deployWith(t, root, dyn, needed)
					return
				}
				o := contractDeployOptions(root, dyn)
				o.Spec, o.DryRunServer, o.CredentialGrantNeededElsewhere = revokeSpec(), false, needed
				if err := RevokeRefusedCredentialGrant(contractCtx(), o); err != nil {
					t.Fatal(err)
				}
			}
			revoke(never)
			if role, binding := grantsPresent(t, dyn); !role || !binding {
				t.Fatalf("control: with the rule off the grant went: role=%v binding=%v", role, binding)
			}
			withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
			revoke(func(context.Context, string, string) (bool, error) { return true, nil })
			if role, binding := grantsPresent(t, dyn); !role || !binding {
				t.Fatalf("the grant another definition needs went: role=%v binding=%v", role, binding)
			}
			revoke(never)
			if role, binding := grantsPresent(t, dyn); role || binding {
				t.Fatalf("the grant of a refused reference survived: role=%v binding=%v", role, binding)
			}
			revoke(never) // nothing left to remove is no error
		})
	}
}

// The definition named another Secret before, and never reached the Deploy that removes that grant.
func TestARefusedReferenceLosesTheGrantOfTheOneBefore(t *testing.T) {
	root := mountShipped(t, nil)
	dyn := contractCluster(hubPullSecret("creds", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-a"}))
	o := contractDeployOptions(root, dyn)
	o.Spec, o.DryRunServer, o.DefinitionName, o.CredentialGrantNeededElsewhere = revokeSpec(), false, "app", never
	ctx, cancel := context.WithTimeout(contractCtx(), 300*time.Millisecond)
	defer cancel()
	if _, err := Deploy(ctx, nil, o); err != nil && !strings.Contains(err.Error(), "waiting for deployment") {
		t.Fatal(err)
	}
	if role, _ := grantsPresent(t, dyn); !role {
		t.Fatal("control: no grant with the rule off")
	}
	withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
	o.Spec = credChart("elsewhere", "chart-pw", "token")
	if err := RevokeRefusedCredentialGrant(contractCtx(), o); err != nil {
		t.Fatal(err)
	}
	if role, binding := grantsPresent(t, dyn); role || binding {
		t.Errorf("the grant on the Secret named before is still there: role=%v binding=%v", role, binding)
	}
}

// No Role is made for a refused passwordRef.
func TestDeploy_NoGrantForARefusedPassword(t *testing.T) {
	root := mountShipped(t, nil)
	for m, want := range map[pullsecret.Mode]bool{pullsecret.ModeOff: true, pullsecret.ModeReport: true, pullsecret.ModeOn: false} {
		withRules(t, m, pullsecret.ModeOff)
		dyn := contractCluster()
		o := contractDeployOptions(root, dyn)
		o.DryRunServer, o.CredentialGrantNeededElsewhere = false, never
		ctx, cancel := context.WithTimeout(contractCtx(), 300*time.Millisecond)
		_, err := Deploy(ctx, nil, o)
		cancel()
		if err != nil && !strings.Contains(err.Error(), "waiting for deployment") {
			t.Fatal(err)
		}
		if role, binding := grantsPresent(t, dyn); role != want || binding != want {
			t.Errorf("mode %s: role=%v binding=%v, want %v", m, role, binding, want)
		}
	}
}

// The annotation travels with the copy while the server rule is not off, also onto a copy made before, and leaves it
// when the rule is turned off again. With both off a copy made before is not written at all.
func TestProjectChartCredential_TheRegistryTravels(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	for _, namespace := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
		withRules(t, namespace, pullsecret.ModeOff)
		spoke := credFake(secretObj("team", "chart-pw", map[string]any{ProjectedByLabel: ProjectedByValue}, map[string]any{"token": b64Secret}))
		hub := credFake(teamSecret("registry.example"))
		writes := 0
		for _, step := range []struct {
			server pullsecret.Mode
			want   string
			writes int
		}{
			{pullsecret.ModeOff, "", 0}, {pullsecret.ModeReport, "registry.example", 1}, {pullsecret.ModeOn, "registry.example", 0}, {pullsecret.ModeOff, "", 1},
		} {
			pullsecret.ServerRule.Set(step.server)
			for i := 0; i < 2; i++ {
				if err := ProjectChartCredential(context.Background(), hub, spoke, "team", "a", credChart("team", "chart-pw", "token")); err != nil {
					t.Fatalf("namespace=%s server=%s: %v", namespace, step.server, err)
				}
			}
			got, ok := getSpokeSecret(spoke, "team", "chart-pw")
			if !ok || got.GetAnnotations()[pullsecret.ChartRegistryAnnotation] != step.want {
				t.Errorf("namespace=%s server=%s: the copy says %v, want %q", namespace, step.server, got.GetAnnotations(), step.want)
			}
			if n := countSecretWrites(spoke) - writes; n != step.writes {
				t.Errorf("namespace=%s server=%s: %d writes, want %d", namespace, step.server, n, step.writes)
			}
			writes = countSecretWrites(spoke)
		}
	}
}

// A refused reference is not copied, and a copy made before goes, unless a definition that may use it is there.
func TestProjectChartCredential_ARefusedCopyGoes(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	copied := func() *unstructured.Unstructured {
		return secretObj("team", "chart-pw", map[string]any{ProjectedByLabel: ProjectedByValue}, map[string]any{"token": b64Secret})
	}
	for _, tc := range []struct {
		name   string
		mode   pullsecret.Mode
		host   string // the registry the Secret names
		others []runtime.Object
		kept   bool
	}{
		{"off", pullsecret.ModeOff, "", nil, true},
		{"report", pullsecret.ModeReport, "", nil, true},
		{"on, refused", pullsecret.ModeOn, "", nil, false},
		{"on, refused, the other one too", pullsecret.ModeOn, "", []runtime.Object{teamShadow("b", teamChart)}, false},
		{"on, refused, the other one may", pullsecret.ModeOn, "other.example", []runtime.Object{teamShadow("b", "oci://other.example/c")}, true},
		{"on, accepted", pullsecret.ModeOn, "registry.example", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withMode(t, tc.mode)
			spoke := credFake(append([]runtime.Object{copied(), teamShadow("a", teamChart)}, tc.others...)...)
			err := ProjectChartCredential(context.Background(), credFake(teamSecret(tc.host)), spoke, "team", "a", credChart("team", "chart-pw", "token"))
			if refused := tc.mode == pullsecret.ModeOn && tc.host != "registry.example"; (pullsecret.AsRefusal(err) != nil) != refused {
				t.Errorf("err = %v, want refused %v", err, refused)
			}
			if _, ok := getSpokeSecret(spoke, "team", "chart-pw"); ok != tc.kept {
				t.Errorf("the copy is there: %v, want %v", ok, tc.kept)
			}
		})
	}
	// The hub's Secret of another namespace is not read.
	withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
	hub := credFake()
	if err := ProjectChartCredential(context.Background(), hub, credFake(), "team", "a", credChart("creds", "chart-pw", "token")); pullsecret.AsRefusal(err) == nil {
		t.Errorf("another namespace: %v, want a refusal", err)
	}
	if n := len(hub.Actions()); n != 0 {
		t.Errorf("%d reads on the hub, want none", n)
	}
}

// The copy of a passwordRef under every combination: it is there exactly when no rule that the reference breaks is on.
func TestProjectChartCredential_EveryCombination(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	for _, namespace := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
		for _, server := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
			for _, ns := range []string{"team", "creds"} {
				withRules(t, namespace, server)
				secret := teamSecret("")
				secret.SetNamespace(ns)
				spoke := credFake()
				err := ProjectChartCredential(context.Background(), credFake(secret), spoke, "team", "a", credChart(ns, "chart-pw", "token"))
				refused := server == pullsecret.ModeOn || (ns != "team" && namespace == pullsecret.ModeOn)
				if _, copied := getSpokeSecret(spoke, ns, "chart-pw"); copied == refused || (pullsecret.AsRefusal(err) != nil) != refused {
					t.Errorf("namespace=%s server=%s, Secret in %s: copied %v, %v; want refused %v", namespace, server, ns, copied, err, refused)
				}
			}
		}
	}
}

// The pull secret of another namespace: not read, not copied, and an earlier copy goes even when a second
// refused definition names it.
func TestProjectPullSecret_AnotherNamespacePerMode(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	secret := hubPullSecret("creds", "pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "team"})
	chart := pullChartFor("creds", "pull")
	hub, spoke := credFake(secret), credFake(pullShadow("team", "a", "creds", "pull"), pullShadow("team", "b", "creds", "pull"))
	for _, name := range []string{"a", "b"} {
		if err := ProjectPullSecret(context.Background(), hub, spoke, "team", name, chart); err != nil {
			t.Fatalf("control, off: %v", err)
		}
	}
	if _, ok := getSpokeSecret(spoke, "creds", "pull"); !ok {
		t.Fatal("control: no copy with the rule off")
	}
	withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
	hub.ClearActions()
	for _, name := range []string{"a", "b"} {
		if err := ProjectPullSecret(context.Background(), hub, spoke, "team", name, chart); pullsecret.AsRefusal(err) == nil {
			t.Fatalf("on: %v, want a refusal", err)
		}
	}
	if len(hub.Actions()) != 0 {
		t.Errorf("the hub's Secret was read: %v", hub.Actions())
	}
	if _, ok := getSpokeSecret(spoke, "creds", "pull"); ok {
		t.Error("the copy survived the refusal")
	}
}

// Deleting a definition never needs the Secret: the copy is removed with the rule on, whatever it says.
func TestDeleteProjectedChartCredential_WithARefusedReference(t *testing.T) {
	withRules(t, pullsecret.ModeOn, pullsecret.ModeOff)
	spoke := credFake(secretObj("creds", "chart-pw", map[string]any{ProjectedByLabel: ProjectedByValue}, map[string]any{"token": b64Secret}))
	if err := DeleteProjectedChartCredential(context.Background(), spoke, "team", "a", credChart("creds", "chart-pw", "token")); err != nil {
		t.Fatal(err)
	}
	if _, ok := getSpokeSecret(spoke, "creds", "chart-pw"); ok {
		t.Error("the copy survived the deletion")
	}
}
