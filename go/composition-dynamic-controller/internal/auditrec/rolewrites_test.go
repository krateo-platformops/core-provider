package auditrec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	"go.opentelemetry.io/otel/metric/noop"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

// Every write to a derived role is one record that says who caused it and which permissions it gave and took; a write
// that changed nothing, or is repeated, is none.
func TestRoleClient(t *testing.T) {
	roles := rbacResource("roles")
	mk := func(rv string, verb string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
			"rules": []any{map[string]any{"verbs": []any{verb}, "apiGroups": []any{""}, "resources": []any{"pods"}}}}}
		u.SetNamespace("ns")
		u.SetName("r-krateo-rbac")
		u.SetUID("role-uid")
		u.SetResourceVersion(rv)
		return u
	}
	mg := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "composition.krateo.io/v1-0-0", "kind": "Demo"}}
	mg.SetNamespace("ns")
	mg.SetName("d")
	mg.SetUID("composition-uid")
	gr := schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "roles"}
	const none = ""

	for name, c := range map[string]struct {
		live   *unstructured.Unstructured
		do     func(*testing.T, *Recorder, *fake.FakeDynamicClient) error
		answer func(ktesting.Action) (runtime.Object, error) // of the write
		want   string                                        // action verb outcome status +added -removed
	}{
		"made": {nil, create(roles, mk("", "get"), mg), ok(mk("5", "get")), "rbac.apply create success  +[get /pods] -[]"},
		"made by somebody else meanwhile": {nil, create(roles, mk("", "get"), mg),
			refuse(apierrors.NewAlreadyExists(gr, "r")), none},
		"not allowed to make it": {nil, create(roles, mk("", "get"), mg),
			refuse(apierrors.NewForbidden(gr, "r", errors.New("no"))), "rbac.apply create failure 403 +? -?"},
		"changed":     {mk("5", "get"), update(roles, "list", mg), ok(mk("6", "list")), "rbac.apply update success  +[list /pods] -[get /pods]"},
		"same":        {mk("5", "get"), update(roles, "get", mg), ok(mk("5", "get")), none},
		"only labels": {mk("5", "get"), update(roles, "get", mg), ok(mk("6", "get")), none},
		"conflict":    {mk("5", "get"), update(roles, "list", mg), refuse(apierrors.NewConflict(gr, "r", errors.New("x"))), none},
		"gone":        {mk("5", "get"), update(roles, "list", mg), refuse(apierrors.NewNotFound(gr, "r")), none},
		"deleted":     {mk("5", "get"), remove(roles, true, mg), ok(nil), "rbac.delete delete success  +[] -[get /pods]"},
		"deleted by name alone": {mk("5", "get"), remove(roles, false, mg), ok(nil),
			"rbac.delete delete success  +? -?"},
		"already deleted": {mk("5", "get"), remove(roles, true, mg), refuse(apierrors.NewNotFound(gr, "r")), none},
	} {
		t.Run(name, func(t *testing.T) {
			var objs []runtime.Object
			if c.live != nil {
				objs = append(objs, c.live)
			}
			dyn := fake.NewSimpleDynamicClient(runtime.NewScheme(), objs...)
			dyn.PrependReactor("*", "roles", func(a ktesting.Action) (bool, runtime.Object, error) {
				if a.GetVerb() == "get" {
					return false, nil, nil
				}
				o, err := c.answer(a)
				return true, o, err
			})
			rec := audittest.NewRecorder(t)
			e := audit.New(rec.Logger(Scope), audit.WithWriter(audit.WriterController),
				audit.WithActor("system:serviceaccount:krateo-system:demos-controller", audit.ClassController))
			r, err := NewRecorder("demos", e, noop.NewMeterProvider(), func(context.Context, string) (map[string]string, error) { return nil, nil })
			if err != nil {
				t.Fatal(err)
			}
			_ = c.do(t, r, dyn)
			recs := rec.Records()
			if c.want == none {
				if len(recs) != 0 {
					t.Fatalf("%d records, want none", len(recs))
				}
				return
			}
			if len(recs) != 1 {
				t.Fatalf("%d records, want 1", len(recs))
			}
			at := map[string]string{}
			for _, kv := range audittest.Attributes(recs[0]) {
				at[string(kv.Key)] = kv.Value.Emit()
			}
			list := func(k string) string {
				v, has := at[k]
				if !has {
					return "?"
				}
				return strings.ReplaceAll(v, `"`, "")
			}
			got := fmt.Sprintf("%s %s %s %s +%s -%s", at["krateo.action"], at["krateo.audit.verb"], at["krateo.audit.outcome"],
				at["http.response.status_code"], list(audit.KeyAccessRulesAdded), list(audit.KeyAccessRulesRemoved))
			if got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
			if at["krateo.audit.cause_ref.uid"] != "composition-uid" || at["krateo.audit.object_ref.name"] != "r-krateo-rbac" ||
				at["krateo.audit.object_ref.resource"] != "roles" {
				t.Errorf("cause or object: %v", at)
			}
			if !strings.Contains(got, "?") {
				audittest.AssertConformant(t, audit.WriterController, recs[0])
			}
		})
	}
	var off *Recorder
	dyn := fake.NewSimpleDynamicClient(runtime.NewScheme())
	if off.RoleClient(dyn, mg) != any(dyn) {
		t.Error("without a recorder the client must be the one given")
	}
}

type step = func(*testing.T, *Recorder, *fake.FakeDynamicClient) error

func create(gvr schema.GroupVersionResource, u, mg *unstructured.Unstructured) step {
	return func(_ *testing.T, r *Recorder, dyn *fake.FakeDynamicClient) error {
		_, err := r.RoleClient(dyn, mg).Resource(gvr).Namespace("ns").Create(context.Background(), u, metav1.CreateOptions{})
		return err
	}
}

func update(gvr schema.GroupVersionResource, verb string, mg *unstructured.Unstructured) step {
	return func(t *testing.T, r *Recorder, dyn *fake.FakeDynamicClient) error {
		cli := r.RoleClient(dyn, mg).Resource(gvr).Namespace("ns")
		u, err := cli.Get(context.Background(), "r-krateo-rbac", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		u.Object["rules"].([]any)[0].(map[string]any)["verbs"] = []any{verb}
		_, err = cli.Update(context.Background(), u, metav1.UpdateOptions{})
		return err
	}
}

func remove(gvr schema.GroupVersionResource, bound bool, mg *unstructured.Unstructured) step {
	return func(t *testing.T, r *Recorder, dyn *fake.FakeDynamicClient) error {
		cli := r.RoleClient(dyn, mg).Resource(gvr).Namespace("ns")
		u, err := cli.Get(context.Background(), "r-krateo-rbac", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		o, rv := metav1.DeleteOptions{}, u.GetResourceVersion()
		if bound {
			o.Preconditions = &metav1.Preconditions{ResourceVersion: &rv}
		}
		return cli.Delete(context.Background(), u.GetName(), o)
	}
}

func ok(u *unstructured.Unstructured) func(ktesting.Action) (runtime.Object, error) {
	return func(ktesting.Action) (runtime.Object, error) {
		if u == nil {
			return nil, nil
		}
		return u, nil
	}
}

func refuse(err error) func(ktesting.Action) (runtime.Object, error) {
	return func(ktesting.Action) (runtime.Object, error) { return nil, err }
}
