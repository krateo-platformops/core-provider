package compositiondefinitions

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	crdclient "github.com/krateo-platformops/core-provider/internal/tools/crd"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// schemaOfBytes is a values schema whose generated CRD version is about n bytes.
func schemaOfBytes(n int) []byte {
	var b strings.Builder
	b.WriteString(`{"type":"object","properties":{`)
	for i := 0; b.Len() < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `"field%06d":{"type":"string","description":"%s"}`, i, strings.Repeat("d", 80))
	}
	b.WriteString(`}}`)
	return []byte(b.String())
}

func genCRD880(t *testing.T, version string, size int) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	c, err := crdutils.GenerateCRD(schemaOfBytes(size), schema.GroupVersionKind{Group: "composition.krateo.io", Version: version, Kind: "Sized"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// liveWith880 is a CRD that already serves the given versions, each of its own size.
func liveWith880(t *testing.T, sizes map[string]int, order ...string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	live := genCRD880(t, order[0], sizes[order[0]])
	for _, v := range order[1:] {
		out, err := crdutils.AppendVersion(*live, *genCRD880(t, v, sizes[v]))
		if err != nil {
			t.Fatal(err)
		}
		live = out
	}
	return live
}

// #880: the decision of crdSizeRefusal, one arm per write. Every number is measured with the budget
// the held case uses (servedVersionAddBudget), not a second one.
func TestCRDSizeRefusal(t *testing.T) {
	big := genCRD880(t, "v2-0-0", 1_600_000)
	mid := genCRD880(t, "v2-0-0", 750_000)
	small := genCRD880(t, "v2-0-0", 5_000)
	own750 := liveWith880(t, map[string]int{"v1-0-0": 750_000}, "v1-0-0")
	ownSmall := liveWith880(t, map[string]int{"v1-0-0": 5_000}, "v1-0-0")

	for _, tc := range []struct {
		name string
		live *apiextensionsv1.CustomResourceDefinition
		crd  *apiextensionsv1.CustomResourceDefinition
		want string // "", "alone" or "transitional"
	}{
		{"a first create that fits", nil, small, ""},
		{"a first create over the budget", nil, big, "alone"},
		{"the new version alone over the budget, with a small own", ownSmall, big, "alone"},
		{"own and new over the budget, the new one alone fits", own750, mid, "transitional"},
		{"own and new both fit", ownSmall, small, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := crdSizeRefusal(tc.live, tc.crd, nil)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.want == "" && r != nil:
				t.Fatalf("refused a write that fits: %v", r)
			case tc.want == "":
				return
			case r == nil:
				t.Fatalf("a write over the budget was not refused (want %s)", tc.want)
			}
			if (tc.want == "alone") != (r.kind == crdTooLargeAlone) {
				t.Errorf("kind = %d, want %s: %v", r.kind, tc.want, r)
			}
			if r.bytes <= r.budget || r.budget != servedVersionAddBudget {
				t.Errorf("projected %d bytes, budget %d: want over servedVersionAddBudget %d", r.bytes, r.budget, servedVersionAddBudget)
			}
			msg := r.Error()
			for _, want := range []string{fmt.Sprint(r.bytes), fmt.Sprint(r.budget), "values.schema.json", "v2-0-0"} {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q lacks %q", msg, want)
				}
			}
			if tc.want == "transitional" {
				if !strings.Contains(msg, "transitional") || !strings.Contains(msg, "v1-0-0") || r.aloneB > r.budget {
					t.Errorf("transitional message %q (alone %d) must name the transitional write and the current version, and the new version alone must fit", msg, r.aloneB)
				}
			}
			if tc.want == "alone" && strings.Contains(msg, "held by") {
				t.Errorf("an alone refusal must not point at a holder: %q", msg)
			}
		})
	}
}

// The transitional write is measured WITH the current version: dropping nothing early is the decision.
func TestCRDSizeRefusalNeverDropsOwn(t *testing.T) {
	live := liveWith880(t, map[string]int{"v1-0-0": 750_000}, "v1-0-0")
	mid := genCRD880(t, "v2-0-0", 750_000)
	r, err := crdSizeRefusal(live, mid, nil)
	if err != nil || r == nil {
		t.Fatalf("refusal = %v, %v", r, err)
	}
	if got := fmt.Sprint(r.versions); !strings.Contains(got, "v1-0-0") || !strings.Contains(got, "v2-0-0") {
		t.Errorf("the write carries %s, want the current and the new version", got)
	}
	// Control: the measure is ProjectedWriteBytes, not a copy of it.
	want, _ := crdclient.ProjectedWriteBytes(live, mid, nil)
	if r.bytes != want {
		t.Errorf("projected %d bytes, ProjectedWriteBytes %d", r.bytes, want)
	}
}

// The plan's refusal, the Ready it states and the way Update and Create end on it.
func TestCompositionCRDTooLargeReadyAndSettle(t *testing.T) {
	r := &compositionCRDTooLarge{kind: crdTooLargeAlone, gvr: schema.GroupVersionResource{Version: "v2", Resource: "sizeds"}, bytes: 2, budget: 1, versions: []string{"v2"}}
	plan := servedVersionAddPlan{crdTooLarge: r}
	if plan.refusal() != error(r) {
		t.Fatal("the plan's refusal is not the size refusal")
	}
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	servedVersionAddReady(cd, plan, schema.GroupVersionResource{Version: "v2", Resource: "sizeds"})
	c := cd.GetCondition("Ready")
	if string(c.Reason) != cdreason.ReasonCompositionCRDTooLarge || c.Status != "False" || c.Message != r.Error() {
		t.Errorf("Ready = %s/%s %q", c.Status, c.Reason, c.Message)
	}
	if stop, out := settleAddWait(logging.NewNopLogger(), fmt.Errorf("wrapped: %w", r)); !stop || out != nil {
		t.Errorf("settleAddWait(refusal) = %v, %v; want a successful stop", stop, out)
	}
}

// The apiserver refusal that gets through: a typed 413 (what its generic handlers turn etcd's
// "request is too large" into), seen through wrapping, and the bare 500 a real apiserver returns for a CRD write. Text that only looks like it is not matched, and
// neither is another failure.
func TestCRDWriteRejectedAsTooLarge(t *testing.T) {
	gvr := schema.GroupVersionResource{Version: "v2", Resource: "sizeds"}
	typed := apierrors.NewRequestEntityTooLargeError("etcdserver: request is too large")
	if r, ok := crdWriteRejectedAsTooLarge(fmt.Errorf("error applying CRD update: %w", typed), gvr, []string{"v1", "v2"}); !ok || r.kind != crdTooLargeRejected || !errors.Is(r, typed) {
		t.Errorf("a typed 413 was not mapped: %v %v", r, ok)
	}
	// What a real apiserver returns for a CRD write (measured): code 500, empty reason, etcd's text whole.
	bare := &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: 500, Message: "etcdserver: request is too large"}}
	if r, ok := crdWriteRejectedAsTooLarge(fmt.Errorf("error applying CRD update: %w", bare), gvr, nil); !ok || r.kind != crdTooLargeRejected {
		t.Errorf("the measured apiserver refusal was not mapped: %v %v", r, ok)
	}
	for _, err := range []error{
		nil,
		errors.New("etcdserver: request is too large"),                             // not an API status: not matched on a string
		apierrors.NewInternalError(errors.New("etcdserver: request is too large")), // "Internal error occurred: ...": not etcd's text whole
		apierrors.NewBadRequest("etcdserver: request is too large and more"),
		apierrors.NewConflict(schema.GroupResource{}, "x", errors.New("c")),
	} {
		if r, ok := crdWriteRejectedAsTooLarge(err, gvr, nil); ok {
			t.Errorf("%v mapped to %v", err, r)
		}
	}
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	r, _ := crdWriteRejectedAsTooLarge(typed, gvr, []string{"v2"})
	markCRDWriteRejected(cd, fmt.Errorf("x: %w", r))
	if c := cd.GetCondition("Ready"); string(c.Reason) != cdreason.ReasonCompositionCRDTooLarge || c.Status != "False" {
		t.Errorf("Ready after a rejected write = %s/%s", c.Status, c.Reason)
	}
	// A refusal that is not a rejection leaves Ready alone.
	cd2 := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	markCRDWriteRejected(cd2, errors.New("other"))
	if c := cd2.GetCondition("Ready"); c.Reason != "" {
		t.Errorf("Ready changed on an unrelated error: %s", c.Reason)
	}
}

// A held version that is the ONLY served one (a Kind another definition is still on, no vacuum yet): measuring
// the write with it released leaves nothing to project onto. That is the new version alone, already measured,
// so the measure answers "fits" and does not fail (TestEnvtest_652_DeleteOneVersionOfAKind).
func TestCRDSizeRefusalWithEveryServedVersionReleased(t *testing.T) {
	live := liveWith880(t, map[string]int{"v1-0-0": 5_000}, "v1-0-0")
	r, err := crdSizeRefusal(live, genCRD880(t, "v2-0-0", 5_000), map[string]bool{"v1-0-0": true})
	if err != nil || r != nil {
		t.Errorf("releasing the only served version: refusal %v, error %v; want neither", r, err)
	}
}
