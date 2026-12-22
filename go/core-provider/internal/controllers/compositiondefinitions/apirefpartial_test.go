package compositiondefinitions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/restactionrbac"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type vendoredReasons struct {
	Reasons []struct {
		Reason    string `json:"reason"`
		Retryable bool   `json:"retryable"`
	} `json:"reasons"`
}

// readVendoredReasons reads restactionrbac's vendored copy of snowplow's unresolved-reasons.json.
func readVendoredReasons() (vendoredReasons, error) {
	var v vendoredReasons
	raw, err := os.ReadFile("../../tools/restactionrbac/testdata/unresolved-reasons.json")
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, err
	}
	if len(v.Reasons) == 0 {
		return v, errors.New("the vendored contract lists no reasons")
	}
	return v, nil
}

// partialSnowplow answers GET /rbac with whatever its current answer says: a 200, a 422 carrying the
// JSON shape of snowplow >= 1.12.81, or the prose 422 of an older snowplow.
type partialSnowplow struct {
	srv *httptest.Server
	mu  sync.Mutex
	// unresolved are the entries of a 422's `unresolved`; prose, when set, is the body of an old 422.
	unresolved []map[string]string
	prose      string
}

func newPartialSnowplow(t *testing.T) *partialSnowplow {
	s := &partialSnowplow{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		unresolved, prose := s.unresolved, s.prose
		s.mu.Unlock()
		ex := map[string]any{}
		_ = json.Unmarshal([]byte(r.URL.Query().Get("extras")), &ex)
		ns, _ := ex["compositionNamespace"].(string)
		body := map[string]any{"restaction": map[string]string{"name": "ra", "namespace": "krateo-system"},
			"readSet": []restactionrbac.Resource{{Version: "v1", Resource: "pods", Namespace: ns, Verb: "list"}}}
		switch {
		case prose != "":
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(prose))
			return
		case len(unresolved) > 0:
			body["unresolved"] = unresolved
			w.WriteHeader(http.StatusUnprocessableEntity)
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *partialSnowplow) answer(unresolved ...[2]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prose = ""
	s.unresolved = nil
	for _, u := range unresolved {
		s.unresolved = append(s.unresolved, map[string]string{"stage": u[0], "reason": u[1], "message": "SNOWPLOW PROSE"})
	}
}

func partialPlanner(t *testing.T, sp *partialSnowplow, comps ...string) *apiRefPlanner {
	t.Helper()
	withSnowplowURL(t, sp.srv.URL)
	objs := []runtime.Object{restAction(1)}
	for _, c := range comps {
		ns, name, _ := strings.Cut(c, "/")
		objs = append(objs, planComposition(ns, name))
	}
	return newAPIRefPlanner(planDyn(objs...), func() *restactionrbac.Client { return restactionrbac.New(sp.srv.URL) })
}

// planAndRecord runs the definition's pass the way the reconciler does and returns what it recorded.
func planAndRecord(t *testing.T, p *apiRefPlanner) (*compositiondefinitionsv1alpha1.CompositionDefinition, deploy.DeployOptions, error) {
	t.Helper()
	cd := planDefinition()
	opts := deploy.DeployOptions{}
	err := (&external{planner: p}).planApiRef(context.Background(), cd, planGVR, &opts)
	if err == nil {
		recordApiRefRBAC(cd, nil)
	}
	return cd, opts, err
}

func TestPartial_A200IsUnchanged(t *testing.T) {
	sp := newPartialSnowplow(t)
	p := partialPlanner(t, sp, "a/c1", "b/c2")
	cd, opts, err := planAndRecord(t, p)
	if err != nil {
		t.Fatal(err)
	}
	plan, _ := p.plan(context.Background(), cd, planGVR)
	if plan.additive() || plan.RetryPending || len(plan.UnresolvedStages) != 0 || len(plan.Compositions) != 2 {
		t.Errorf("plan = %+v, want complete and prunable", plan)
	}
	if opts.ApiRefKeepClusterRules || !opts.ApiRefPerNamespace {
		t.Errorf("opts = %+v", opts)
	}
	if c := cd.GetCondition(conditionTypeApiRefRBACComplete); c.Reason != "ReadSetResolved" || c.Status != metav1.ConditionTrue {
		t.Errorf("condition = %s/%s", c.Status, c.Reason)
	}
	st := cd.Status.ApiRefRBAC
	if len(st.UnresolvedStages) != 0 || st.UnresolvedStagesDropped != 0 {
		t.Errorf("status = %+v", st)
	}
	b, _ := json.Marshal(st)
	if !strings.Contains(string(b), `"unresolvedStagesDropped":0`) || strings.Contains(string(b), "unresolvedStages\"") {
		t.Errorf("the count is always present and the empty list is not: %s", b)
	}
}

// A 422 with rows and one stage of its own fault: the resolved rows are granted, the plan is add-only,
// and the stage is named by its token.
func TestPartial_ARowsAnd422OneStageIsGrantedAddOnlyAndNamed(t *testing.T) {
	t.Attr("okf-feature", "apiref-rbac-generation")
	sp := newPartialSnowplow(t)
	sp.answer([2]string{"detail", "unrenderedTemplate"})
	p := partialPlanner(t, sp, "a/c1", "b/c2")
	cd, opts, err := planAndRecord(t, p)
	if err != nil {
		t.Fatalf("a partial read-set failed the pass: %v", err)
	}
	if got := cd.Status.ApiRefRBAC.Namespaces; len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("the resolved rows are granted per namespace: %v", got)
	}
	if !opts.ApiRefKeepClusterRules || !opts.ApiRefPerNamespace || len(opts.ApiRefCompositions) != 2 || len(opts.ApiRefCompositions[0]) != 1 {
		t.Errorf("opts = %+v, want add-only with each composition's resolved row", opts)
	}
	plan, _ := p.plan(context.Background(), cd, planGVR)
	if !plan.additive() || plan.RetryPending {
		t.Errorf("plan: additive=%v retryPending=%v", plan.additive(), plan.RetryPending)
	}
	st := cd.Status.ApiRefRBAC
	if len(st.UnresolvedStages) != 1 || st.UnresolvedStages[0] != (compositiondefinitionsv1alpha1.ApiRefUnresolvedStage{Stage: "detail", Reason: "unrenderedTemplate"}) || st.UnresolvedStagesDropped != 0 {
		t.Errorf("status.unresolvedStages = %+v dropped %d (two compositions' identical stage is one entry)", st.UnresolvedStages, st.UnresolvedStagesDropped)
	}
	c := cd.GetCondition(conditionTypeApiRefRBACComplete)
	if c.Status != metav1.ConditionFalse || c.Reason != "StageUnresolvable" || !strings.Contains(c.Message, "detail (unrenderedTemplate)") {
		t.Errorf("condition = %s/%s %q", c.Status, c.Reason, c.Message)
	}
	if strings.Contains(c.Message, "SNOWPLOW PROSE") {
		t.Errorf("the message carries snowplow's prose: %q", c.Message)
	}
}

// A 422 whose only reason is discoveryFailed says nothing about the stage: it is a global transient.
// Unknown/RolesNotDetermined, nothing handed to Deploy, no status.
func TestPartial_OnlyDiscoveryFailedIsAGlobalTransient(t *testing.T) {
	sp := newPartialSnowplow(t)
	sp.answer([2]string{"detail", "discoveryFailed"}, [2]string{"other", "discoveryFailed"})
	p := partialPlanner(t, sp, "a/c1")
	cd := planDefinition()
	opts := deploy.DeployOptions{}
	err := (&external{planner: p}).planApiRef(context.Background(), cd, planGVR, &opts)
	var nd *notDetermined
	if !errors.As(err, &nd) {
		t.Fatalf("err = %v, want notDetermined", err)
	}
	if opts.ApiRefPerNamespace || opts.ApiRefCompositions != nil || opts.ApiRefKeepClusterRules {
		t.Errorf("nothing may reach Deploy: %+v", opts)
	}
	c := cd.GetCondition(conditionTypeApiRefRBACComplete)
	if c.Status != metav1.ConditionUnknown || c.Reason != "RolesNotDetermined" {
		t.Errorf("condition = %s/%s, want Unknown/RolesNotDetermined", c.Status, c.Reason)
	}
	if !strings.Contains(c.Message, "detail (discoveryFailed)") || strings.Contains(c.Message, "SNOWPLOW PROSE") {
		t.Errorf("message = %q", c.Message)
	}
	if cd.Status.ApiRefRBAC != nil {
		t.Errorf("status.apiRefRBAC = %+v, want none: the read-set is not known", cd.Status.ApiRefRBAC)
	}
}

// Mixed: the non-retryable stage is named and the plan is add-only; the retryable one is not named but
// the pass is asked again.
func TestPartial_MixedGrantsAddOnlyNamesTheFatalOneAndRequeues(t *testing.T) {
	sp := newPartialSnowplow(t)
	sp.answer([2]string{"flaky", "discoveryFailed"}, [2]string{"detail", "unrenderedTemplate"})
	p := partialPlanner(t, sp, "a/c1")
	cd, opts, err := planAndRecord(t, p)
	if err != nil {
		t.Fatal(err)
	}
	plan, _ := p.plan(context.Background(), cd, planGVR)
	if !plan.RetryPending || !plan.additive() || !opts.ApiRefKeepClusterRules {
		t.Errorf("retryPending=%v additive=%v keep=%v", plan.RetryPending, plan.additive(), opts.ApiRefKeepClusterRules)
	}
	st := cd.Status.ApiRefRBAC
	if len(st.UnresolvedStages) != 1 || st.UnresolvedStages[0].Stage != "detail" {
		t.Errorf("unresolvedStages = %+v, want only the non-retryable stage", st.UnresolvedStages)
	}
	if c := cd.GetCondition(conditionTypeApiRefRBACComplete); strings.Contains(c.Message, "flaky") || !strings.Contains(c.Message, "detail (unrenderedTemplate)") {
		t.Errorf("message = %q", c.Message)
	}
	if len(st.Namespaces) != 1 || st.Namespaces[0] != "a" {
		t.Errorf("the resolved rows are still granted: %v", st.Namespaces)
	}
}

// snowplow < 1.12.81: a prose 422. Exactly today's behaviour: the pass fails with StageUnresolvable,
// nothing reaches Deploy, no status.
func TestPartial_AnOlderSnowplowProse422KeepsTodaysBehaviour(t *testing.T) {
	sp := newPartialSnowplow(t)
	sp.mu.Lock()
	sp.prose = "stage detail cannot be enumerated"
	sp.mu.Unlock()
	p := partialPlanner(t, sp, "a/c1")
	cd := planDefinition()
	opts := deploy.DeployOptions{}
	err := (&external{planner: p}).planApiRef(context.Background(), cd, planGVR, &opts)
	e, ok := restactionrbac.AsError(err)
	if !ok || e.Cause != restactionrbac.CauseStageUnresolvable || !errors.Is(err, restactionrbac.ErrIncomplete) {
		t.Fatalf("err = %v, want StageUnresolvable wrapping ErrIncomplete", err)
	}
	if opts.ApiRefPerNamespace || opts.ApiRefCompositions != nil || opts.ApiRefKeepClusterRules || cd.Status.ApiRefRBAC != nil {
		t.Errorf("nothing may be written: opts=%+v status=%+v", opts, cd.Status.ApiRefRBAC)
	}
	if c := cd.GetCondition(conditionTypeApiRefRBACComplete); c.Status != metav1.ConditionFalse || c.Reason != "StageUnresolvable" {
		t.Errorf("condition = %s/%s", c.Status, c.Reason)
	}
}

// 422 then 200: the partial plan is add-only; the complete one is prunable, and the two do not share a
// digest (so the Roles reconciler is asked again even when the rows are the same).
func TestPartial_422Then200Converges(t *testing.T) {
	sp := newPartialSnowplow(t)
	sp.answer([2]string{"detail", "unrenderedTemplate"})
	p := partialPlanner(t, sp, "a/c1")
	cd := planDefinition()
	first, err := p.plan(context.Background(), cd, planGVR)
	if err != nil || !first.additive() {
		t.Fatalf("first: additive=%v err=%v", first != nil && first.additive(), err)
	}
	sp.answer()
	second, err := p.plan(context.Background(), cd, planGVR)
	if err != nil || second.additive() || len(second.UnresolvedStages) != 0 {
		t.Fatalf("second: %+v err=%v, want complete", second, err)
	}
	if first.digest == second.digest {
		t.Error("the digest must differ between an add-only plan and a complete one with the same rows")
	}
	if planDigest(first.Compositions) != planDigest(second.Compositions) {
		t.Error("control: the rows are the same, so only the add-only marker tells the passes apart")
	}
	cd2, opts, err := planAndRecord(t, p)
	if err != nil || opts.ApiRefKeepClusterRules || cd2.Status.ApiRefRBAC.UnresolvedStages != nil {
		t.Errorf("converged pass: err=%v opts=%+v", err, opts)
	}
}

// 25 unresolved stages: 20 named, 5 counted, in the order the message names them.
func TestPartial_StagesAreCappedAndCounted(t *testing.T) {
	sp := newPartialSnowplow(t)
	var us [][2]string
	for i := 24; i >= 0; i-- {
		us = append(us, [2]string{fmt.Sprintf("stage-%02d", i), "unrenderedTemplate"})
	}
	sp.answer(us...)
	cd, _, err := planAndRecord(t, partialPlanner(t, sp, "a/c1"))
	if err != nil {
		t.Fatal(err)
	}
	st := cd.Status.ApiRefRBAC
	if len(st.UnresolvedStages) != 20 || st.UnresolvedStagesDropped != 5 || st.UnresolvedStages[0].Stage != "stage-00" {
		t.Fatalf("listed %d dropped %d first %q", len(st.UnresolvedStages), st.UnresolvedStagesDropped, st.UnresolvedStages[0].Stage)
	}
	if m := cd.GetCondition(conditionTypeApiRefRBACComplete).Message; !strings.HasSuffix(m, "stage-19 (unrenderedTemplate) +5 more") {
		t.Errorf("message = %q", m)
	}
}

// Every token snowplow can emit, answered through the whole pass: the retryable one alone is a
// transient, every other one is named and grants add-only. Driven by the vendored file.
func TestPartial_EveryVendoredTokenIsHandledByThePass(t *testing.T) {
	raw, err := readVendoredReasons()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range raw.Reasons {
		t.Run(r.Reason, func(t *testing.T) {
			sp := newPartialSnowplow(t)
			sp.answer([2]string{"s", r.Reason})
			cd := planDefinition()
			opts := deploy.DeployOptions{}
			err := (&external{planner: partialPlanner(t, sp, "a/c1")}).planApiRef(context.Background(), cd, planGVR, &opts)
			if r.Retryable {
				var nd *notDetermined
				if !errors.As(err, &nd) || opts.ApiRefPerNamespace {
					t.Fatalf("retryable %s: err=%v opts=%+v, want a global transient", r.Reason, err, opts)
				}
				return
			}
			if err != nil || !opts.ApiRefKeepClusterRules || len(cd.Status.ApiRefRBAC.UnresolvedStages) != 1 || cd.Status.ApiRefRBAC.UnresolvedStages[0].Reason != r.Reason {
				t.Fatalf("%s: err=%v keep=%v status=%+v, want add-only and named", r.Reason, err, opts.ApiRefKeepClusterRules, cd.Status.ApiRefRBAC)
			}
		})
	}
}
