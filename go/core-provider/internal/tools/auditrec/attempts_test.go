package auditrec

import (
	"context"
	"errors"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/plumbing/kubeutil/objectclient"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
)

// #1014: a conflict that is repeated is counted, not recorded; the last one, when nothing follows, is one
// failure; everything else keeps its record each time.
func TestAttempts(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	gr := schema.GroupResource{Group: "composition.krateo.io", Resource: "fireworks"}
	conflict := apierrors.NewConflict(gr, "a", errors.New("the object has been modified"))
	for _, tc := range []struct {
		name    string
		answers []error // one per attempt
		scoped  bool
		want    []string // outcome and status of each record, in order
		counts  map[string]int64
	}{
		{"conflict, then success", []error{conflict, nil}, true, []string{"success 0"}, map[string]int64{"conflict_retried": 1}},
		{"two conflicts, then success", []error{conflict, conflict, nil}, true, []string{"success 0"}, map[string]int64{"conflict_retried": 2}},
		{"conflict to the end", []error{conflict, conflict, conflict}, true, []string{"failure 409"}, map[string]int64{"conflict_retried": 2}},
		{"no answer, then success", []error{context.DeadlineExceeded, nil}, true, []string{"failure 0", "success 0"}, nil},
		{"conflict, then no answer", []error{conflict, context.DeadlineExceeded}, true, []string{"failure 0"}, map[string]int64{"conflict_retried": 1}},
		{"forbidden", []error{apierrors.NewForbidden(gr, "a", nil)}, true, []string{"failure 403"}, nil},
		{"conflict, then gone", []error{conflict, apierrors.NewNotFound(gr, "a")}, true, nil, map[string]int64{"conflict_retried": 1, "gone": 1}},
		{"a write nobody repeats", []error{conflict}, false, []string{"failure 409"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := WithScope(context.Background(), h.r, audit.CauseRef{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions", Name: "cd", UID: "u", Generation: 1})
			tries := &Attempts{}
			if tc.scoped {
				ctx, tries = WithAttempts(ctx)
			}
			target := Target{GVR: gr.WithVersion("v1-0-0"), Kind: "Firework", Name: "a"}
			for _, err := range tc.answers {
				tries.Begin()
				var after *unstructured.Unstructured
				if err == nil {
					after = role("r", "2", "get")
				}
				RecordUpdate(ctx, ActionCompositionMigrate, target, role("r", "1", "get"), after, err, true)
			}
			tries.End()
			tries.End() // closing twice changes nothing
			var got []string
			for _, r := range h.rec.Records() {
				code, _ := val(r, "http.response.status_code")
				got = append(got, str(r, audit.KeyOutcome)+" "+map[bool]string{true: "0", false: code.Emit()}[code.Emit() == "" || code.Type() == 0])
			}
			if len(got) != len(tc.want) {
				t.Fatalf("records %q, want %q", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("records %q, want %q", got, tc.want)
				}
			}
			ex := h.excluded(t)
			for _, k := range []string{"conflict_retried", "gone"} {
				if ex[k] != tc.counts[k] {
					t.Errorf("%s counted %d, want %d", k, ex[k], tc.counts[k])
				}
			}
		})
	}
}

// The way the sites use it, with client-go's own loop.
func TestAttemptsWithRetryOnConflict(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	h := newHarness(t)
	ctx := WithScope(context.Background(), h.r, audit.CauseRef{Resource: "compositiondefinitions", Name: "cd", UID: "u"})
	n := 0
	err := func() error {
		ctx, tries := WithAttempts(ctx)
		defer tries.End()
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			tries.Begin()
			n++
			err := apierrors.NewConflict(schema.GroupResource{Resource: "roles"}, "r", nil)
			RecordUpdate(ctx, ActionRBACApply, Target{GVR: schema.GroupVersionResource{Version: "v1", Resource: "roles"}, Kind: "Role", Name: "r"}, nil, nil, err, true)
			return err
		})
	}()
	if err == nil || n != retry.DefaultRetry.Steps {
		t.Fatalf("control: %d attempts, %v", n, err)
	}
	if got := len(h.rec.Records()); got != 1 {
		t.Errorf("%d records after %d conflicts, want one failure", got, n)
	}
	if ex := h.excluded(t); ex["conflict_retried"] != int64(n-1) {
		t.Errorf("conflict_retried %d, want %d", ex["conflict_retried"], n-1)
	}
}

// A 404 on a create is a missing namespace, not an object that is gone.
func TestCreateIntoAMissingNamespaceStaysAFailure(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	h := newHarness(t)
	h.r.Apply(context.Background(), ActionRBACApply, Target{GVR: schema.GroupVersionResource{Version: "v1", Resource: "roles"}, Kind: "Role", Name: "r"},
		objectclient.ApplyResult{Op: objectclient.ApplyCreated}, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "n"), audit.CauseRef{UID: "u"})
	if len(h.rec.Records()) != 1 || h.excluded(t)["gone"] != 0 {
		t.Fatalf("%d records, counts %v", len(h.rec.Records()), h.excluded(t))
	}
}
