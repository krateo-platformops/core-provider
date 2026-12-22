package compositiondefinitions

import (
	"context"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func profileScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := compositiondefinitionsv1alpha1.SchemeBuilder.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func profileClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(profileScheme(t)).WithObjects(objs...).
		WithIndex(&compositiondefinitionsv1alpha1.CompositionDefinition{}, ControllerProfileIndex, controllerProfileIndexFunc).Build()
}

func sp(s string) *string { return &s }
func i32(n int32) *int32  { return &n }

func profileOf(name string, spec compositiondefinitionsv1alpha1.ControllerProfileSpec) *compositiondefinitionsv1alpha1.ControllerProfile {
	return &compositiondefinitionsv1alpha1.ControllerProfile{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
}

func cdReferencing(name string, profile *string, pool *string) *compositiondefinitionsv1alpha1.CompositionDefinition {
	return &compositiondefinitionsv1alpha1.CompositionDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Spec: compositiondefinitionsv1alpha1.CompositionDefinitionSpec{
			Controller: &compositiondefinitionsv1alpha1.ControllerConfig{Profile: profile, Pool: pool},
		},
	}
}

func fullProfile() compositiondefinitionsv1alpha1.ControllerProfileSpec {
	from := compositiondefinitionsv1alpha1.GoMemLimitFromLimit
	return compositiondefinitionsv1alpha1.ControllerProfileSpec{
		Helm:      &compositiondefinitionsv1alpha1.ControllerProfileHelm{Timeout: sp("30m"), MaxHistory: i32(4)},
		Runtime:   &compositiondefinitionsv1alpha1.ControllerProfileRuntime{GoMemLimit: &compositiondefinitionsv1alpha1.GoMemLimit{From: &from}},
		Reconcile: &compositiondefinitionsv1alpha1.ControllerProfileReconcile{ResyncInterval: sp("10m")},
	}
}

// Each reason of ControllerProfileResolved, and the settings the pass renders with.
func TestResolveControllerProfileReasons(t *testing.T) {
	t.Attr("okf-feature", "controller-profile")
	ctx := context.Background()
	held := &compositiondefinitionsv1alpha1.ControllerProfileApplied{Name: "old", HelmTimeout: "20m"}
	size128 := "128Mi"
	both := compositiondefinitionsv1alpha1.GoMemLimitFromRequest
	for _, c := range []struct {
		name         string
		profiles     []client.Object
		cd           *compositiondefinitionsv1alpha1.CompositionDefinition
		held         *compositiondefinitionsv1alpha1.ControllerProfileApplied
		want         *cdreason.Reason // nil: no condition
		wantSettings *compositiondefinitionsv1alpha1.ControllerProfileApplied
		inMessage    []string
	}{
		{name: "no profile referenced: no condition, nothing to render", cd: cdReferencing("a", nil, nil)},
		{name: "an empty reference is no reference", cd: cdReferencing("a", sp(""), nil)},
		{
			name: "resolved", profiles: []client.Object{profileOf("big", fullProfile())}, cd: cdReferencing("a", sp("big"), nil),
			want: &cdreason.ControllerProfileResolved, wantSettings: fullProfile().Applied("big"), inMessage: []string{"big"},
		},
		{
			name: "NotFound on first deploy: nothing held, the chart's values, and the message says so",
			cd:   cdReferencing("a", sp("gone"), nil), want: &cdreason.ControllerProfileNotFound, inMessage: []string{"gone", "chart's values"},
		},
		{
			name: "NotFound holds the last settings", cd: cdReferencing("a", sp("gone"), nil), held: held,
			want: &cdreason.ControllerProfileNotFound, wantSettings: held, inMessage: []string{"gone", "keeps its last settings"},
		},
		{
			name: "Invalid: maxHistory below 2 holds",
			profiles: []client.Object{profileOf("bad", compositiondefinitionsv1alpha1.ControllerProfileSpec{
				Helm: &compositiondefinitionsv1alpha1.ControllerProfileHelm{MaxHistory: i32(1)}})},
			cd: cdReferencing("a", sp("bad"), nil), held: held,
			want: &cdreason.ControllerProfileInvalid, wantSettings: held, inMessage: []string{"helm.maxHistory", "bad"},
		},
		{
			name: "Invalid: a Kubernetes quantity as the goMemLimit size",
			profiles: []client.Object{profileOf("bad", compositiondefinitionsv1alpha1.ControllerProfileSpec{
				Runtime: &compositiondefinitionsv1alpha1.ControllerProfileRuntime{GoMemLimit: &compositiondefinitionsv1alpha1.GoMemLimit{Size: &size128}}})},
			cd:   cdReferencing("a", sp("bad"), nil),
			want: &cdreason.ControllerProfileInvalid, inMessage: []string{"runtime.goMemLimit.size", "128Mi"},
		},
		{
			name: "Invalid: goMemLimit with both from and size",
			profiles: []client.Object{profileOf("bad", compositiondefinitionsv1alpha1.ControllerProfileSpec{
				Runtime: &compositiondefinitionsv1alpha1.ControllerProfileRuntime{GoMemLimit: &compositiondefinitionsv1alpha1.GoMemLimit{From: &both, Size: sp("1GiB")}}})},
			cd:   cdReferencing("a", sp("bad"), nil),
			want: &cdreason.ControllerProfileInvalid, inMessage: []string{"exactly one"},
		},
		{
			name: "Invalid: a zero timeout",
			profiles: []client.Object{profileOf("bad", compositiondefinitionsv1alpha1.ControllerProfileSpec{
				Helm: &compositiondefinitionsv1alpha1.ControllerProfileHelm{Timeout: sp("0s")}})},
			cd:   cdReferencing("a", sp("bad"), nil),
			want: &cdreason.ControllerProfileInvalid, inMessage: []string{"helm.timeout"},
		},
		{
			name:     "pool member: the process-wide fields are named, and the settings are still passed (deploy drops them)",
			profiles: []client.Object{profileOf("big", fullProfile())}, cd: cdReferencing("a", sp("big"), sp("general")),
			want: &cdreason.ControllerProfileNotApplicableInPool, wantSettings: fullProfile().Applied("big"),
			inMessage: []string{"helm.timeout", "helm.maxHistory", "runtime.goMemLimit", "general"},
		},
		{
			name: "pool member whose profile sets only the per-member field is resolved",
			profiles: []client.Object{profileOf("quiet", compositiondefinitionsv1alpha1.ControllerProfileSpec{
				Reconcile: &compositiondefinitionsv1alpha1.ControllerProfileReconcile{ResyncInterval: sp("10m")}})},
			cd:           cdReferencing("a", sp("quiet"), sp("general")),
			want:         &cdreason.ControllerProfileResolved,
			wantSettings: &compositiondefinitionsv1alpha1.ControllerProfileApplied{Name: "quiet", ResyncInterval: "10m"},
		},
		{
			name: "a missing profile on a pool member is NotFound, not NotApplicableInPool",
			cd:   cdReferencing("a", sp("gone"), sp("general")), want: &cdreason.ControllerProfileNotFound,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.cd.Status.AppliedControllerProfile = c.held
			res, err := resolveControllerProfile(ctx, profileClient(t, c.profiles...), c.cd)
			if err != nil {
				t.Fatal(err)
			}
			if c.want == nil {
				if res.referenced || res.condition != nil || res.settings != nil {
					t.Fatalf("resolution = %+v, want none", res)
				}
				recordControllerProfile(c.cd, res)
				if got := c.cd.GetCondition(cdreason.TypeControllerProfileResolved); got.Reason != "" {
					t.Fatalf("condition %+v set for a definition that references no profile", got)
				}
				return
			}
			recordControllerProfile(c.cd, res)
			got := c.cd.GetCondition(cdreason.TypeControllerProfileResolved)
			if !c.want.Is(got) {
				t.Fatalf("condition = %s/%s (%s), want %s/%s", got.Status, got.Reason, got.Message, c.want.Status(), c.want.String())
			}
			for _, w := range c.inMessage {
				if !strings.Contains(got.Message, w) {
					t.Errorf("message %q does not contain %q", got.Message, w)
				}
			}
			if !equalSettings(res.settings, c.wantSettings) {
				t.Errorf("settings = %+v, want %+v", res.settings, c.wantSettings)
			}
		})
	}
}

func equalSettings(a, b *compositiondefinitionsv1alpha1.ControllerProfileApplied) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// A dangling reference leaves the condition PRESENT; only an absent reference removes it. A condition left
// from an earlier reference is removed when the reference is dropped.
func TestControllerProfileConditionIsNeverAbsentForADanglingReference(t *testing.T) {
	ctx := context.Background()
	cd := cdReferencing("a", sp("gone"), nil)
	res, err := resolveControllerProfile(ctx, profileClient(t), cd)
	if err != nil {
		t.Fatal(err)
	}
	recordControllerProfile(cd, res)
	if c := cd.GetCondition(cdreason.TypeControllerProfileResolved); !cdreason.ControllerProfileNotFound.Is(c) {
		t.Fatalf("dangling reference: condition = %+v, want False/NotFound", c)
	}
	// Recomputed on a later pass, with the same answer.
	res, _ = resolveControllerProfile(ctx, profileClient(t), cd)
	recordControllerProfile(cd, res)
	if c := cd.GetCondition(cdreason.TypeControllerProfileResolved); !cdreason.ControllerProfileNotFound.Is(c) {
		t.Fatalf("second pass: condition = %+v, want False/NotFound", c)
	}
	// The profile appears: the next pass clears it, with no edit of the definition.
	res, _ = resolveControllerProfile(ctx, profileClient(t, profileOf("gone", fullProfile())), cd)
	recordControllerProfile(cd, res)
	if c := cd.GetCondition(cdreason.TypeControllerProfileResolved); !cdreason.ControllerProfileResolved.Is(c) {
		t.Fatalf("profile created: condition = %+v, want True/Resolved", c)
	}
	// The reference is dropped: the condition goes.
	cd.Spec.Controller.Profile = nil
	res, _ = resolveControllerProfile(ctx, profileClient(t), cd)
	recordControllerProfile(cd, res)
	if c := cd.GetCondition(cdreason.TypeControllerProfileResolved); c.Reason != "" {
		t.Fatalf("no reference: condition = %+v, want absent", c)
	}
}

// What a missing profile holds is the record written with the digest, and dropping the reference clears it.
func TestAppliedControllerProfileRecord(t *testing.T) {
	ctx := context.Background()
	cd := cdReferencing("a", sp("big"), nil)
	res, _ := resolveControllerProfile(ctx, profileClient(t, profileOf("big", fullProfile())), cd)
	recordAppliedControllerProfile(cd, res)
	if !equalSettings(cd.Status.AppliedControllerProfile, fullProfile().Applied("big")) {
		t.Fatalf("record = %+v", cd.Status.AppliedControllerProfile)
	}
	// The profile is deleted: the pass holds the record, and recording it leaves it as it was.
	res, _ = resolveControllerProfile(ctx, profileClient(t), cd)
	if !equalSettings(res.settings, fullProfile().Applied("big")) {
		t.Fatalf("a missing profile holds %+v, want the recorded settings", res.settings)
	}
	recordAppliedControllerProfile(cd, res)
	if !equalSettings(cd.Status.AppliedControllerProfile, fullProfile().Applied("big")) {
		t.Fatalf("a missing profile changed the record to %+v", cd.Status.AppliedControllerProfile)
	}
	cd.Spec.Controller.Profile = nil
	res, _ = resolveControllerProfile(ctx, profileClient(t), cd)
	recordAppliedControllerProfile(cd, res)
	if cd.Status.AppliedControllerProfile != nil {
		t.Fatalf("no reference: record = %+v, want none", cd.Status.AppliedControllerProfile)
	}
}

// A profile event enqueues exactly the definitions that reference it.
func TestEnqueueForControllerProfile(t *testing.T) {
	a, b, c := cdReferencing("a", sp("big"), nil), cdReferencing("b", sp("big"), nil), cdReferencing("c", sp("other"), nil)
	d := cdReferencing("d", nil, nil)
	cli := profileClient(t, a, b, c, d)
	reqs := enqueueForControllerProfile(cli)(context.Background(), profileOf("big", fullProfile()))
	got := map[string]bool{}
	for _, r := range reqs {
		got[r.Namespace+"/"+r.Name] = true
	}
	if len(got) != 2 || !got["ns/a"] || !got["ns/b"] {
		t.Fatalf("enqueued %v, want ns/a and ns/b only", got)
	}
}
