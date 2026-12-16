package resources

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

func hookDoc(kind, apiVersion, name string) helmconfig.Hook {
	return helmconfig.Hook{
		Name: name, Kind: kind, Path: "templates/" + name + ".yaml",
		Manifest: "apiVersion: " + apiVersion + "\nkind: " + kind + "\nmetadata:\n  name: " + name + "\n",
		Events:   []string{"pre-delete"},
	}
}

// core-provider#945. A hook object with no metadata.namespace was defaulted to the release
// namespace whatever its scope, so a cluster-scoped one was reported with a namespace and the
// derivation put its rule in a namespaced Role, which cannot authorize a cluster-scoped write.
func TestHookObjects_ClusterScopedHookHasNoNamespace_945(t *testing.T) {
	h := []helmconfig.Hook{
		hookDoc("ClusterRoleBinding", "rbac.authorization.k8s.io/v1", "crb"),
		hookDoc("Namespace", "v1", "ns"),
		hookDoc("Job", "batch/v1", "job"),
	}
	res, keys, unresolved, err := callHooks(h, "rel-ns")
	if err != nil {
		t.Fatal(err)
	}
	if len(unresolved) != 0 {
		t.Fatalf("unresolved = %v", unresolved)
	}
	got := map[string]string{}
	for _, r := range res {
		got[r.Resource] = r.Namespace
	}
	if len(got) != 3 {
		t.Fatalf("got %v, want 3 resources", got)
	}
	for _, kind := range []string{"clusterrolebindings", "namespaces"} {
		if got[kind] != "" {
			t.Errorf("%s reported with namespace %q, want \"\" (cluster-scoped)", kind, got[kind])
		}
	}
	if got["jobs"] != "rel-ns" {
		t.Errorf("a namespaced hook object with no namespace got %q, want the release namespace", got["jobs"])
	}
	// A cluster-scoped object's key must carry no namespace, the way the trace spells it.
	for _, k := range keys {
		if (k.resource == "clusterrolebindings" || k.resource == "namespaces") && k.namespace != "" {
			t.Errorf("key %+v carries a namespace for a cluster-scoped object", k)
		}
	}
}

// A scope the API server cannot give is reported, never guessed: defaulting a namespace would grant
// in the wrong place for a cluster-scoped kind, and omitting it would for a namespaced one.
func TestHookObjects_UnresolvableScopeIsReported_945(t *testing.T) {
	h := []helmconfig.Hook{hookDoc("Job", "batch/v1", "job")}
	res, keys, unresolved, err := hookObjects(h, "rel-ns", fakePluralizer{}, fakeScoper{})
	if err != nil {
		t.Fatalf("a definitive not-served answer is unresolved, not an error: %v", err)
	}
	if len(res) != 0 || len(keys) != 0 {
		t.Errorf("an object of unknown scope contributed res=%d keys=%d", len(res), len(keys))
	}
	if len(unresolved) != 1 || !contains(unresolved[0], "templates/job.yaml") || !contains(unresolved[0], "scope") {
		t.Errorf("unresolved = %v, want one report naming the template and the scope", unresolved)
	}
}

// The resolver reads APIResource.Namespaced from discovery, ignores subresources, and errors on a
// kind the group version does not serve.
func TestDiscoveryScoper_ReadsNamespacedFromDiscovery_945(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/apis/rbac.authorization.k8s.io/v1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIResourceList","groupVersion":"rbac.authorization.k8s.io/v1","resources":[
			{"name":"clusterrolebindings","kind":"ClusterRoleBinding","namespaced":false},
			{"name":"rolebindings","kind":"RoleBinding","namespaced":true},
			{"name":"rolebindings/status","kind":"RoleBinding","namespaced":false}]}`))
	}))
	defer srv.Close()
	sc, err := newDiscoveryScoper(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	gv := schema.GroupVersion{Group: "rbac.authorization.k8s.io", Version: "v1"}
	for kind, want := range map[string]bool{"ClusterRoleBinding": false, "RoleBinding": true} {
		got, err := sc.Namespaced(gv.WithKind(kind))
		if err != nil || got != want {
			t.Errorf("%s: namespaced=%v err=%v, want %v", kind, got, err, want)
		}
	}
	if _, err := sc.Namespaced(gv.WithKind("Nope")); !errors.Is(err, errKindNotServed) {
		t.Error("an unserved kind must be an error, not a guess")
	}
	if _, err := sc.Namespaced(schema.GroupVersionKind{Group: "x.io", Version: "v1", Kind: "X"}); !errors.Is(err, errKindNotServed) {
		t.Error("an unserved group version must be an error")
	}
	if calls != 2 {
		t.Errorf("discovery calls = %d, want 2 (one per group version)", calls)
	}
}

// A FAILED discovery request says nothing about the kind. It must fail the call, not read as
// unresolved: the handler would answer 200 with a smaller resource set and a pruning granter would
// remove the hook's previously granted rule.
func TestHookObjects_TransientDiscoveryFailureIsAnErrorNotUnresolved_945(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	sc, err := newDiscoveryScoper(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	h := []helmconfig.Hook{hookDoc("Job", "batch/v1", "job")}
	res, keys, unresolved, err := hookObjects(h, "rel-ns", fakePluralizer{}, sc)
	if err == nil {
		t.Fatalf("a 500 from discovery produced no error (res=%d keys=%d unresolved=%v)", len(res), len(keys), unresolved)
	}
	if len(unresolved) != 0 {
		t.Errorf("a transient failure was put in unresolved: %v", unresolved)
	}
	if errors.Is(err, errKindNotServed) {
		t.Errorf("a 500 must not read as the definitive answer: %v", err)
	}
}

// A group version the server answers 404 for is definitive: unresolved, no error.
func TestHookObjects_NotFoundGroupVersionIsUnresolved_945(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	sc, err := newDiscoveryScoper(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	h := []helmconfig.Hook{hookDoc("Widget", "example.com/v1", "w")}
	_, _, unresolved, err := hookObjects(h, "rel-ns", fakePluralizer{}, sc)
	if err != nil {
		t.Fatalf("a 404 group version is definitive, got error: %v", err)
	}
	if len(unresolved) != 1 {
		t.Errorf("unresolved = %v, want 1", unresolved)
	}
}

// The pluralizer's error is told apart the same way: NotFound is definitive (unresolved), anything
// else is a failed request and fails the call.
func TestHookObjects_PluralizerErrorsAreToldApart_945(t *testing.T) {
	h := []helmconfig.Hook{hookDoc("Widget", "example.com/v1", "w")}

	res, keys, unresolved, err := hookObjects(h, "rel-ns", fakePluralizer{unresolvable: map[string]bool{"Widget": true}}, defaultScoper{})
	if err != nil || len(unresolved) != 1 || len(res) != 0 || len(keys) != 0 {
		t.Errorf("NotFound: err=%v unresolved=%v res=%d keys=%d, want unresolved only", err, unresolved, len(res), len(keys))
	}

	_, _, unresolved, err = hookObjects(h, "rel-ns", fakePluralizer{failing: map[string]bool{"Widget": true}}, defaultScoper{})
	if err == nil {
		t.Fatalf("a non-NotFound pluralizer error produced no error (unresolved=%v)", unresolved)
	}
	if len(unresolved) != 0 {
		t.Errorf("a transient pluralizer error was put in unresolved: %v", unresolved)
	}
}
