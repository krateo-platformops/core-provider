package rbacgrant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/types"
)

var getListWatch = []string{"get", "list", "watch"}

func TestComputeAggregatesLikeTheController(t *testing.T) {
	g := Compute([]Resource{
		{Group: "apps", Resource: "deployments", Namespace: "ns1", Verbs: getListWatch},
		{Group: "apps", Resource: "deployments", Namespace: "ns1", Name: "x"}, // named: no verbs -> "*"
		{Group: "", Resource: "configmaps", Namespace: "ns1", Verbs: []string{"list", "get"}},
		{Group: "", Resource: "nodes", Verbs: getListWatch},
		{Group: "", Resource: "nodes", Verbs: []string{"get"}}, // duplicate GVR: one rule
	})
	wantCluster := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: getListWatch}}
	if !reflect.DeepEqual(g.Cluster, wantCluster) {
		t.Errorf("cluster rules %v, want %v", g.Cluster, wantCluster)
	}
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"*"}}, // [get list watch] U legacy "*"; rules are sorted (#923)
	}
	if !reflect.DeepEqual(g.Namespaced["ns1"], want) {
		t.Errorf("ns1 rules %v, want %v", g.Namespaced["ns1"], want)
	}
}

// core-provider#945. A named, cluster-scoped hook object arrives from chart-inspector with an empty
// namespace and the management superset; its rule must land in the ClusterRole, because a namespaced
// Role cannot authorize a write to a cluster-scoped object.
func TestComputePutsAnEmptyNamespaceNamedEntryInTheClusterRole(t *testing.T) {
	g := Compute([]Resource{
		{Group: GroupRBAC, Resource: "clusterrolebindings", Name: "teardown", Verbs: []string{"*"}},
		{Group: "", Resource: "namespaces", Name: "scratch", Verbs: []string{"*"}},
	})
	// Named entries are scoped by resourceNames (#932), so look for the rule by what it names.
	named := map[string]bool{}
	for _, r := range g.Cluster {
		for _, n := range r.ResourceNames {
			named[r.Resources[0]+"/"+n] = true
		}
	}
	for _, w := range []string{"clusterrolebindings/teardown", "namespaces/scratch"} {
		if !named[w] {
			t.Errorf("no ClusterRole rule names %s; cluster rules: %v", w, g.Cluster)
		}
	}
	if len(g.Namespaced) != 0 {
		t.Errorf("namespaced rules %v, want none: a cluster-scoped object has no Role to live in", g.Namespaced)
	}
}

func rbacRule(verbs ...string) Resource {
	return Resource{Group: GroupRBAC, Resource: "roles", Namespace: "team", Verbs: verbs}
}

// The clamp refuses a wildcard on the rbac or composition groups, and only an exception for exactly
// that object of exactly that release admits it.
func TestClampRefusesAWildcardAndAnExceptionAdmitsIt(t *testing.T) {
	const release = "portal-abc"
	g := Compute([]Resource{rbacRule("*")})

	if v, rs := Clamp(g, release, Exceptions{}); v != VerdictRefused || len(rs) != 1 || rs[0].Excepted {
		t.Fatalf("no exception: verdict %q refusals %v, want refused", v, rs)
	}
	ex, err := ParseExceptions(`["Role/team/portal-abc-krateo-rbac/portal-abc"]`)
	if err != nil {
		t.Fatal(err)
	}
	if v, rs := Clamp(g, release, ex); v != VerdictExcepted || len(rs) != 1 || !rs[0].Excepted {
		t.Fatalf("exact exception: verdict %q refusals %v, want excepted", v, rs)
	}
	// Each coordinate of the entry matters: a different release, namespace, object name or Kind admits nothing.
	for _, wrong := range []string{
		`["Role/team/portal-abc-krateo-rbac/other"]`,
		`["Role/other/portal-abc-krateo-rbac/portal-abc"]`,
		`["Role/team/another-krateo-rbac/portal-abc"]`,
		`["ClusterRole/team/portal-abc-krateo-rbac/portal-abc"]`,
		`["ClusterRole//portal-abc-krateo-rbac/portal-abc"]`,
	} {
		ex, _ := ParseExceptions(wrong)
		if v, _ := Clamp(g, release, ex); v != VerdictRefused {
			t.Errorf("exception %s admitted a wildcard it does not name (verdict %q)", wrong, v)
		}
	}
	// Both the resources wildcard and the composition group are clamped.
	for _, r := range []Resource{
		{Group: GroupComposition, Resource: "*", Verbs: getListWatch},
		{Group: GroupComposition, Resource: "apps", Verbs: []string{"*"}},
		{Group: GroupRBAC, Resource: "*", Namespace: "x", Verbs: []string{"get"}},
	} {
		if v, _ := Clamp(Compute([]Resource{r}), release, Exceptions{}); v != VerdictRefused {
			t.Errorf("%+v: verdict %q, want refused", r, v)
		}
	}
	// Explicit verbs on those groups, and a wildcard elsewhere, are allowed.
	for _, r := range []Resource{
		rbacRule("get", "list"),
		{Group: "apps", Resource: "deployments", Namespace: "x", Verbs: []string{"*"}},
		{Group: "", Resource: "secrets", Verbs: []string{"*"}},
	} {
		if v, rs := Clamp(Compute([]Resource{r}), release, Exceptions{}); v != VerdictAllowed || len(rs) != 0 {
			t.Errorf("%+v: verdict %q refusals %v, want allowed", r, v, rs)
		}
	}
	// A cluster-scoped wildcard is the ClusterRole's entry.
	cg := Compute([]Resource{{Group: GroupRBAC, Resource: "clusterroles", Verbs: []string{"*"}}})
	exc, _ := ParseExceptions(`["ClusterRole//portal-abc-krateo-rbac/portal-abc"]`)
	if v, _ := Clamp(cg, release, exc); v != VerdictExcepted {
		t.Errorf("cluster-scoped exception: verdict %q, want excepted", v)
	}
	// One excepted and one not is refused: the verdict is the worst.
	mixed := Compute([]Resource{rbacRule("*"), {Group: GroupComposition, Resource: "*", Namespace: "other", Verbs: []string{"get"}}})
	if v, rs := Clamp(mixed, release, ex0(t, `["Role/team/portal-abc-krateo-rbac/portal-abc"]`)); v != VerdictRefused || len(rs) != 2 {
		t.Errorf("mixed: verdict %q refusals %d, want refused with 2", v, len(rs))
	}
}

func ex0(t *testing.T, raw string) Exceptions {
	t.Helper()
	e, err := ParseExceptions(raw)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestParseExceptions(t *testing.T) {
	for _, ok := range []string{"", "  ", "null", "[]", `["a/b/c/d"]`} {
		if _, err := ParseExceptions(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{`{"a":1}`, `["a",1]`, `not json`, `"x"`} {
		if _, err := ParseExceptions(bad); err == nil {
			t.Errorf("%q parsed: a malformed list must not be read as an empty one", bad)
		}
	}
}

func TestCompareIsSetComparison(t *testing.T) {
	want := Grant{
		Cluster: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: getListWatch}},
		Namespaced: map[string][]rbacv1.PolicyRule{
			"a": {{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "list"}}},
		},
	}
	// Same atoms, regrouped, reordered and duplicated: a match.
	live := Live{ClusterRoleFound: true,
		ClusterRole: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"watch", "list"}},
			{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "get"}},
		},
		Roles: map[string][]rbacv1.PolicyRule{
			"a": {{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"list"}},
				{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get"}}},
		}}
	if d := Compare(want, live); d.Class() != "match" || !d.Scopes[0].Match() {
		t.Fatalf("regrouped rules did not match: %+v", d)
	}

	// Missing in live.
	live.Roles["a"] = []rbacv1.PolicyRule{{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get"}}}
	d := Compare(want, live)
	if d.Class() != "missing" || d.Missing() != 1 || !reflect.DeepEqual(d.Scopes[1].MissingInLive, []string{"apps/deployments:list"}) {
		t.Fatalf("missing not detected: %+v", d)
	}

	// Extra in live, in a scope the granter has rules for and in a namespace it has none for.
	live.Roles["a"] = append(live.Roles["a"], rbacv1.PolicyRule{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"list", "delete"}})
	live.Roles["stale"] = []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}}
	d = Compare(want, live)
	if d.Class() != "extra" || d.Extra() != 2 {
		t.Fatalf("extra not detected: class %s extra %d: %+v", d.Class(), d.Extra(), d)
	}
	if !reflect.DeepEqual(d.Scopes[1].ExtraInLive, []string{"apps/deployments:delete"}) {
		t.Errorf("extra in a: %v", d.Scopes[1].ExtraInLive)
	}

	// Both, and a wildcard is a literal: "*" does not cover "get".
	live.Roles["a"] = []rbacv1.PolicyRule{{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"*"}}}
	if d = Compare(want, live); d.Class() != "missing_extra" {
		t.Errorf("a wildcard in live must read as both missing and extra, got %s", d.Class())
	}

	// A live object that does not exist: everything is missing and it is reported as not found.
	d = Compare(want, Live{})
	if d.Scopes[0].Found || d.Scopes[1].Found || d.Missing() != 5 {
		t.Errorf("an absent live role: %+v", d)
	}
}

// The ClusterRole is the object the marker will live on and the cdc always creates it, so its absence is
// a difference even when the granter would put no rule in it.
func TestAnAbsentClusterRoleIsMissingEvenWithNoRules(t *testing.T) {
	if got := Compare(Grant{}, Live{}).Class(); got != "missing" {
		t.Errorf("class %q, want missing", got)
	}
	if got := Compare(Grant{}, Live{ClusterRoleFound: true}).Class(); got != "match" {
		t.Errorf("class %q, want match", got)
	}
}

func TestModeIsFailClosed(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeOff, "off": ModeOff, "shadow": ModeShadow, "write": ModeWrite} {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v", in, got, err)
		}
	}
	// Nothing else is accepted, so no value reads as on (or as write) by accident.
	for _, bad := range []string{"Write", "WRITE", "write ", "Shadow", "on", "true", "shadow ", "enforce"} {
		if m, err := ParseMode(bad); err == nil || m.Enabled() || m.Writes() {
			t.Errorf("ParseMode(%q) = %q, %v: an unknown mode must be refused", bad, m, err)
		}
	}
	if ModeOff.Enabled() || !ModeShadow.Enabled() || !ModeWrite.Enabled() {
		t.Error("Enabled is wrong")
	}
	if ModeOff.Writes() || ModeShadow.Writes() || Mode("").Writes() || Mode("anything").Writes() {
		t.Error("a mode that is not the write mode writes")
	}
	if !ModeWrite.Writes() {
		t.Error("control: the write mode does not write, so the gate tests below prove nothing")
	}
}

type recordingLease struct {
	mu      sync.Mutex
	renewed []time.Time
}

func (r *recordingLease) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.renewed)
}

func (r *recordingLease) Renew(_ context.Context, _ types.NamespacedName, _ string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.renewed = append(r.renewed, now)
	return nil
}

// The heartbeat exists only in a write mode: shadow (and off) get no Heartbeat, so no Lease writer.
func TestHeartbeatIsNotBuiltInShadowMode(t *testing.T) {
	w := &recordingLease{}
	for _, m := range []Mode{ModeOff, ModeShadow, Mode(""), Mode("x")} {
		if hb, err := HeartbeatFor(m, w, "krateo-system", "cp"); hb != nil || err != nil {
			t.Errorf("HeartbeatFor(%q) = %v, %v: the setup must get nothing to run", m, hb, err)
		}
		if hb, err := NewHeartbeat(m, w, "krateo-system", "cp"); hb != nil || !errors.Is(err, ErrNotWriteMode) {
			t.Errorf("NewHeartbeat(%q) = %v, %v, want ErrNotWriteMode", m, hb, err)
		}
	}
	// Control: the write mode builds one and it renews the Lease named by the contract.
	hb, err := HeartbeatFor(ModeWrite, w, "krateo-system", "cp")
	if hb == nil || err != nil {
		t.Fatalf("write mode: %v, %v", hb, err)
	}
	if hb.key.Name != HeartbeatLeaseName || hb.key.Namespace != "krateo-system" {
		t.Errorf("the heartbeat renews %v, want %s/%s", hb.key, "krateo-system", HeartbeatLeaseName)
	}
	ctx, cancel := context.WithCancel(context.Background())
	hb.every = time.Millisecond
	done := make(chan struct{})
	go func() { _ = hb.Start(ctx); close(done) }()
	for i := 0; i < 200 && w.count() < 2; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if w.count() < 2 {
		t.Errorf("the write-mode heartbeat renewed %d times", w.count())
	}
}

// The client sends exactly the query chart-inspector reads. Each key is pinned to the handler.
func TestInspectorQueryMatchesChartInspector(t *testing.T) {
	raw, err := os.ReadFile(repoRoot + "/go/chart-inspector/internal/handlers/resources/get/resources.go")
	if err != nil {
		t.Fatal(err)
	}
	handler := string(raw)
	p := Parameters{CompositionName: "n", CompositionNamespace: "ns", CompositionGroup: "g", CompositionVersion: "v",
		CompositionResource: "r", CompositionDefinitionName: "dn", CompositionDefinitionNamespace: "dns",
		CompositionDefinitionGroup: "dg", CompositionDefinitionVersion: "dv", CompositionDefinitionResource: "dr", ReleaseName: "rel"}
	q := p.Query()
	if len(q) != 12 {
		t.Errorf("the query has %d keys, want the 11 parameters and `for`: %v", len(q), q)
	}
	for k := range q {
		if !readsQueryKey(handler, k) {
			t.Errorf("chart-inspector's handler does not read the query key %q", k)
		}
	}
	if readsQueryKey(handler, "notAKey") {
		t.Fatal("control: an absent key was found")
	}
	// The cdc sends the same set: its client sets each of these keys.
	cdc, err := os.ReadFile(repoRoot + "/go/composition-dynamic-controller/internal/chartinspector/chartinspector.go")
	if err != nil {
		t.Fatal(err)
	}
	for k := range q {
		if k == "for" {
			continue // the cdc names it through ForQueryParam
		}
		if !strings.Contains(string(cdc), `"`+k+`"`) {
			t.Errorf("the controller's client does not send %q", k)
		}
	}
}

// readsQueryKey is whether the handler reads the key, plainly or with a default.
func readsQueryKey(handler, key string) bool {
	return strings.Contains(handler, `Query().Get("`+key+`")`) ||
		strings.Contains(handler, `GetQueryParamWithDefault(r, "`+key+`"`)
}

func TestInspectorRoundTrip(t *testing.T) {
	var got Parameters
	var raw string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw = r.URL.RawQuery
		if r.URL.Path != "/resources" {
			http.NotFound(w, r)
			return
		}
		got.ReleaseName = r.URL.Query().Get("releaseName")
		switch r.URL.Query().Get("compositionName") {
		case "refused":
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"no such kind"}`))
		case "cut":
			_, _ = w.Write([]byte(`[{"group":"apps","resource":"deployments","verbs":["get"]},`))
		default:
			_ = json.NewEncoder(w).Encode([]Resource{{Group: "apps", Resource: "deployments", Namespace: "n", Verbs: []string{"get"}}})
		}
	}))
	defer srv.Close()
	c := NewHTTPInspector(srv.URL)
	p := Parameters{CompositionName: "ok", CompositionNamespace: "n", CompositionVersion: "v1", CompositionResource: "xs",
		CompositionDefinitionName: "d", CompositionDefinitionNamespace: "n", ReleaseName: "rel"}
	res, err := c.Resources(context.Background(), p)
	if err != nil || len(res) != 1 || got.ReleaseName != "rel" || !strings.Contains(raw, "for=") {
		t.Fatalf("ok: %v %v %q", res, err, raw)
	}
	p.CompositionName = "refused"
	var se *StatusError
	if _, err := c.Resources(context.Background(), p); !errors.As(err, &se) || se.Code != 422 {
		t.Errorf("refused: %v", err)
	}
	p.CompositionName = "cut"
	if _, err := c.Resources(context.Background(), p); err == nil {
		t.Error("a response cut before its closing ] was taken as the whole answer")
	}
	var mp *MissingParameterError
	if _, err := c.Resources(context.Background(), Parameters{}); !errors.As(err, &mp) {
		t.Errorf("an incomplete request was sent: %v", err)
	}
	srv.Close()
	if _, err := c.Resources(context.Background(), p); !IsUnreachable(err) {
		t.Errorf("a closed server is not unreachable: %v", err)
	}
}
