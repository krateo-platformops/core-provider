package composition

import (
	"context"
	"slices"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
)

func auditedComposition(refs ...map[string]any) *unstructured.Unstructured {
	mg := compositionWithManaged(refs...)
	mg.SetGroupVersionKind(schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "Firework"})
	mg.SetNamespace("krateo-system")
	mg.SetName("fw")
	mg.SetUID("mg-uid")
	mg.SetGeneration(2)
	return mg
}

// #1016: the drain's own DELETE is recorded when it is sent, with the uid of the object it names in the
// request, and what the answer means decides whether there is a record at all.
func TestDrain_RecordsItsOwnDelete(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	gr := schema.GroupResource{Group: "git.krateo.io", Resource: "localresources"}
	rec := "localresources/lr lr-uid"
	for _, tc := range []struct {
		name     string
		answer   error
		want     []string // delete records
		pending  int
		conflict int64
	}{
		{"accepted", nil, []string{rec + " success  helm.uninstall cause=mg-uid@2"}, 1, 0},
		{"already gone", apierrors.NewNotFound(gr, "lr"), nil, 1, 0},
		{"recreated under the same name", apierrors.NewConflict(gr, "lr", nil), nil, 1, 1},
		{"refused", apierrors.NewForbidden(gr, "lr", nil), []string{rec + " failure 403 helm.uninstall cause=mg-uid@2"}, 0, 0},
		{"no answer", context.DeadlineExceeded, []string{rec + " failure  helm.uninstall cause=mg-uid@2"}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lr := child("git.krateo.io/v1alpha1", "LocalResource", "lr", []string{"managedresource.krateo.io/finalizer"}, nil)
			lr.SetUID("lr-uid")
			dyn := teardownDyn(lr)
			var preconditions []types.UID
			dyn.PrependReactor("delete", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if p := a.(k8stesting.DeleteActionImpl).DeleteOptions.Preconditions; p != nil && p.UID != nil {
					preconditions = append(preconditions, *p.UID)
				}
				return true, nil, tc.answer
			})
			h := newAuditHarness(t)
			pending, _ := (&handler{audit: h.r}).drainFinalizerBoundChildren(context.Background(), dyn, auditedComposition(managedRef("git.krateo.io/v1alpha1", "localresources", "lr")))
			if got := h.deletions(); !slices.Equal(got, tc.want) {
				t.Errorf("records %q, want %q", got, tc.want)
			}
			if len(pending) != tc.pending {
				t.Errorf("%d pending, want %d", len(pending), tc.pending)
			}
			if got := h.excluded(t, "conflict_retried"); got != tc.conflict {
				t.Errorf("conflict_retried %d, want %d", got, tc.conflict)
			}
			if !slices.Equal(preconditions, []types.UID{"lr-uid"}) {
				t.Errorf("the DELETE named uids %v in its precondition, want exactly the one read", preconditions)
			}
		})
	}
}

// A child already being deleted was recorded by the pass that asked for it: no second request, no record.
func TestDrain_DoesNotRecordAChildAlreadyDeleting(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	began := metav1.Now()
	lr := child("git.krateo.io/v1alpha1", "LocalResource", "lr", []string{"managedresource.krateo.io/finalizer"}, &began)
	h := newAuditHarness(t)
	pending, _ := (&handler{audit: h.r}).drainFinalizerBoundChildren(context.Background(), teardownDyn(lr), auditedComposition(managedRef("git.krateo.io/v1alpha1", "localresources", "lr")))
	if len(pending) != 1 || len(h.deletions()) != 0 {
		t.Fatalf("pending %d, records %v", len(pending), h.deletions())
	}
}

// The uninstall's own records: the uid of what this pass read, and nothing for what it found gone.
func TestTeardownReadsCorrectTheUninstall(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	v := func(res, name, uid string, c helmconfig.ObjectChange) helmconfig.ObjectVerdict {
		return helmconfig.ObjectVerdict{Version: "v1", Resource: res, Namespace: "n", Name: name, UID: uid, Verb: "delete", Change: c}
	}
	r := teardownReads{}
	r.live("", "configmaps", "n", "plain", "u1")
	r.gone("", "configmaps", "n", "drained")
	r.gone("", "configmaps", "n", "stuck")
	r.live("", "configmaps", "n", "known", "u-read")
	in := &helmconfig.OperationResult{ObjectsComplete: true, HooksExcluded: 3, Objects: []helmconfig.ObjectVerdict{
		v("configmaps", "plain", "", helmconfig.ChangeDeleted),
		v("configmaps", "drained", "", helmconfig.ChangeDeleted),
		v("configmaps", "unread", "", helmconfig.ChangeDeleted),
		v("secrets", "drained", "", helmconfig.ChangeDeleted), // another resource of the same name
		v("configmaps", "stuck", "u9", helmconfig.ChangeDeleteNotDone),
		v("configmaps", "known", "u-helm", helmconfig.ChangeDeleted),
	}}
	out, left := r.correct(in)
	var got []string
	for _, o := range out.Objects {
		got = append(got, o.Resource+"/"+o.Name+"="+o.UID)
	}
	want := "configmaps/plain=u1 configmaps/unread= secrets/drained= configmaps/stuck=u9 configmaps/known=u-helm"
	if s := strings.Join(got, " "); s != want || left != 1 {
		t.Errorf("got %q, %d left out; want %q, 1", s, left, want)
	}
	if !out.ObjectsComplete || out.HooksExcluded != 3 || len(in.Objects) != 6 || in.Objects[0].UID != "" {
		t.Errorf("the result's other fields must stay and the input must not be changed: %+v", out)
	}
	if o, n := r.correct(nil); o != nil || n != 0 {
		t.Error("nil in, nil out")
	}
	if o, n := (teardownReads{}).correct(in); o != in || n != 0 {
		t.Error("with no reads nothing is corrected")
	}
}
