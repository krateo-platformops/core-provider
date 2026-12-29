package auditrec

import (
	"context"
	"errors"
	"testing"

	"github.com/krateo-platformops/audit"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

// Which writes through RoleClient become a record and which are only counted. That a record carries the rules, and that
// no write is missing, is tested with a real API server (TestRBACGranter812WriteRevokesByOwnerLabel).
func TestRoleClient(t *testing.T) {
	gr := schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "roles"}
	for name, c := range map[string]struct {
		verb     string
		err      error
		outcome  string // "": no record
		excluded string
	}{
		"made":            {"create", nil, audit.OutcomeSuccess, ""},
		"made meanwhile":  {"create", apierrors.NewAlreadyExists(gr, "r"), "", ExcludedConflictRetried},
		"not allowed":     {"create", apierrors.NewForbidden(gr, "r", errors.New("no")), audit.OutcomeFailure, ""},
		"changed":         {"update", nil, audit.OutcomeSuccess, ""},
		"conflict":        {"update", apierrors.NewConflict(gr, "r", errors.New("x")), "", ExcludedConflictRetried},
		"gone":            {"update", apierrors.NewNotFound(gr, "r"), "", ExcludedGone},
		"deleted":         {"delete", nil, audit.OutcomeSuccess, ""},
		"already deleted": {"delete", apierrors.NewNotFound(gr, "r"), "", ExcludedGone},
		"delete refused":  {"delete", apierrors.NewForbidden(gr, "r", errors.New("no")), audit.OutcomeFailure, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			dyn := fake.NewSimpleDynamicClient(runtime.NewScheme())
			dyn.PrependReactor("*", "roles", func(a ktesting.Action) (bool, runtime.Object, error) {
				if c.err != nil || a.GetVerb() == "delete" {
					return true, nil, c.err
				}
				return true, role("u1", "9", "list"), nil
			})
			do := func(ctx context.Context) {
				cli := RoleClient(dyn).Resource(rbacResource("roles")).Namespace("plain-ns")
				switch c.verb {
				case "create":
					_, _ = cli.Create(ctx, role("", "", "list"), metav1.CreateOptions{})
				case "update":
					_, _ = cli.Update(ctx, role("u1", "8", "list"), metav1.UpdateOptions{})
				case "delete":
					_ = cli.Delete(ctx, "fireworksapp-v1-2-0", metav1.DeleteOptions{})
				}
			}
			do(context.Background())
			if n := len(h.rec.Records()); n != 0 {
				t.Fatalf("%d records without a scope", n)
			}
			do(WithScope(context.Background(), h.r, cause))
			if c.outcome == "" {
				if n := len(h.rec.Records()); n != 0 || h.excluded(t)[c.excluded] != 1 {
					t.Errorf("%d records and counted %v, want only %s", n, h.excluded(t), c.excluded)
				}
				return
			}
			r := h.rec.Only(t)
			action := ActionRBACApply
			if c.verb == "delete" {
				action = ActionRBACDelete
			}
			if str(r, "krateo.action") != action || str(r, "krateo.audit.verb") != c.verb || str(r, "krateo.audit.outcome") != c.outcome ||
				str(r, "krateo.audit.object_ref.kind") != "Role" || str(r, "krateo.audit.object_ref.name") != "fireworksapp-v1-2-0" || str(r, "krateo.audit.cause_ref.uid") != cause.UID {
				t.Errorf("%s %s %s %s %s", str(r, "krateo.action"), str(r, "krateo.audit.verb"), str(r, "krateo.audit.outcome"),
					str(r, "krateo.audit.object_ref.kind"), str(r, "krateo.audit.object_ref.name"))
			}
		})
	}
}
