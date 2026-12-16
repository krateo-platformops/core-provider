package compositiondefinitions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/restactionrbac"
	"github.com/krateo-platformops/plumbing/apiref"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// maxParallelRBACCalls bounds how many /rbac requests one pass has in flight.
const maxParallelRBACCalls = 8

// restActionsGVR is where a RESTAction's generation is read, to key the cache of a resolution.
var restActionsGVR = schema.GroupVersionResource{Group: "templates.krateo.io", Version: "v1", Resource: "restactions"}

// notDetermined is a plan that could not be computed because something outside the definition failed:
// snowplow could not be asked or answered with a server error, or the compositions could not be
// listed. It is NOT an empty plan. Whoever receives it leaves every Role exactly as it is, and the
// pass is retried (#691: cannot determine is not empty).
type notDetermined struct{ err error }

func (e *notDetermined) Error() string {
	return "which namespaces need a Role is not determined: " + e.err.Error()
}
func (e *notDetermined) Unwrap() error { return e.err }

// classifyResolveError says what a failed /rbac call means. The 422 (a stage that cannot be
// enumerated) is kept as restactionrbac's StageUnresolvable error exactly as the definition-level
// resolution reports it: it is not a transient failure and it is not an empty read-set. All the
// handling of that status is in restactionrbac.fromResponse, one function.
func classifyResolveError(composition types.NamespacedName, err error) error {
	err = fmt.Errorf("composition %s: %w", composition, err)
	if e, ok := restactionrbac.AsError(err); ok {
		switch e.Cause {
		case restactionrbac.CauseExtrasTooLarge, restactionrbac.CauseInvalidApiRef:
			// About THIS composition's extras alone: it does not fail the definition (see refused).
			return &refused{composition: composition, cause: e.Cause, err: err}
		case restactionrbac.CauseSnowplowUnavailable, restactionrbac.CauseSnowplowError:
			return &notDetermined{err: err}
		}
		return err // a refusal with its own reason: ExtrasTooLarge, StageUnresolvable, NotFound, ...
	}
	return &notDetermined{err: err}
}

// refused is a failure that belongs to one composition: snowplow refused the request built from ITS
// extras (431 too large, 400 invalid). Every other composition is resolved without it, so one object's
// input cannot block the rest of its blueprint. Its own rows are not known, so nothing it contributed
// is withdrawn (cannot determine is not empty): see apiRefPlan.Unresolved.
type refused struct {
	composition types.NamespacedName
	cause       restactionrbac.Cause
	err         error
}

func (e *refused) Error() string { return e.err.Error() }
func (e *refused) Unwrap() error { return e.err }

// maxNamedCompositions caps the compositions a condition message and status list name.
const maxNamedCompositions = 20

// apiRefPlan is a definition's resolved apiRef read-sets, one per composition.
type apiRefPlan struct {
	Compositions [][]restactionrbac.Resource
	// Unresolved are the compositions whose request snowplow refused. Their rows are absent from
	// Compositions, so while any exist the Roles are only ever added to, never narrowed or pruned.
	Unresolved []compositiondefinitionsv1alpha1.ApiRefUnresolvedComposition
	// UnresolvedStages are the RESTAction stages snowplow answered 422 for with a reason that is the
	// stage's own (every reason but discoveryFailed), over all compositions, de-duplicated and sorted.
	// The rows of the stages that were enumerated ARE in Compositions; these stages' rows are not, so
	// while any exist the Roles and the ClusterRole are only ever added to.
	UnresolvedStages []compositiondefinitionsv1alpha1.ApiRefUnresolvedStage
	// RetryPending is true when some composition's 422 also held a retryable reason (discoveryFailed):
	// that stage's rows are missing too, for a reason that says nothing about it, so the pass is asked
	// again soon.
	RetryPending bool
	digest       string
}

// additive says the plan is missing rows it has no way to know, so what exists must be kept: a
// composition's request was refused, or a stage could not be enumerated.
func (p *apiRefPlan) additive() bool {
	return len(p.Unresolved) > 0 || len(p.UnresolvedStages) > 0
}

func (p *apiRefPlan) clusterWide() []restactionrbac.ClusterWide {
	return restactionrbac.Compose(nil, p.Compositions, "", "").ClusterWide
}

// apiRefPlanner resolves, for each composition of a definition, the read-set of its apiRef with that
// composition's extras (apiref.CompositionExtras, the builder the composition controller also sends
// to /call), and caches each answer. It is shared by the definition's reconciler, which grants the
// ClusterRole, and the Roles reconciler, so one composition is resolved once however many ask.
type apiRefPlanner struct {
	dyn dynamic.Interface
	// inspect is the /rbac client; a function so a test can point it at an httptest snowplow.
	inspect func() *restactionrbac.Client

	mu    sync.Mutex
	cache map[planKey][]restactionrbac.Resource
	// applied is what the Roles were last applied FOR, per definition: the RBAC name (which encodes
	// the version) and the digest of the plan. A pass for one version must never satisfy another.
	applied map[types.NamespacedName]appliedRoles
	// noted is the last noteObserved decision logged per definition, so a repeated decision is
	// logged once, not on every pass.
	noted map[types.NamespacedName]string
	log   logging.Logger
	// kick asks the Roles reconciler to look at a definition again.
	kick func(types.NamespacedName)
}

// planKey is what a resolution depends on: the definition, the RESTAction and its generation, and the
// extras it is asked with (which carry the composition's name, namespace and UID).
type planKey struct {
	definition types.NamespacedName
	ref        types.NamespacedName
	generation int64
	extras     string
}

func newAPIRefPlanner(dyn dynamic.Interface, inspect func() *restactionrbac.Client) *apiRefPlanner {
	return &apiRefPlanner{dyn: dyn, inspect: inspect,
		cache: map[planKey][]restactionrbac.Resource{}, applied: map[types.NamespacedName]appliedRoles{},
		noted: map[types.NamespacedName]string{}, log: logging.NewNopLogger()}
}

// restActionGeneration is the RESTAction's generation, or 0 when it cannot be read: a resolution is
// then not cached, because nothing says when the RESTAction changed.
func (p *apiRefPlanner) restActionGeneration(ctx context.Context, ns, name string) int64 {
	u, err := p.dyn.Resource(restActionsGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return 0
	}
	return u.GetGeneration()
}

// plan resolves every composition of cd at gvr. An error is either a *notDetermined or a refusal
// carrying its own restactionrbac cause; in neither case is any plan returned.
func (p *apiRefPlanner) plan(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource) (*apiRefPlan, error) {
	if p.inspect == nil || SnowplowURL == "" {
		return nil, restactionrbac.NotConfigured()
	}
	comps, err := getters.GetCompositions(ctx, p.dyn, gvr)
	if err != nil {
		return nil, &notDetermined{err: err}
	}
	return p.planOver(ctx, cd, comps.Items)
}

// planOver is plan for an explicit set of compositions: the ones on a version, or those and the ones
// about to be moved onto it (grantBeforeMigration, #955).
func (p *apiRefPlanner) planOver(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition, items []unstructured.Unstructured) (*apiRefPlan, error) {
	if p.inspect == nil || SnowplowURL == "" {
		return nil, restactionrbac.NotConfigured()
	}
	static, err := decodeStaticExtras(cd)
	if err != nil {
		return nil, err
	}
	def := client.ObjectKeyFromObject(cd)
	ref := types.NamespacedName{Namespace: apiRefNamespace(cd), Name: apiRefName(cd)}
	gen := p.restActionGeneration(ctx, ref.Namespace, ref.Name)
	cli := p.inspect()

	n := len(items)
	sets := make([][]restactionrbac.Resource, n)
	errs := make([]error, n)
	partials := make([]*restactionrbac.Partial, n)
	used := make([]planKey, n)
	sem := make(chan struct{}, maxParallelRBACCalls)
	var wg sync.WaitGroup
	for i := range items {
		c := &items[i]
		extras := apiref.CompositionExtras(static, c.GetName(), c.GetNamespace(), string(c.GetUID()))
		raw, merr := json.Marshal(extras) // sorted keys: a stable digest
		if merr != nil {
			return nil, merr
		}
		sum := sha256.Sum256(raw)
		key := planKey{definition: def, ref: ref, generation: gen, extras: hex.EncodeToString(sum[:])}
		used[i] = key
		if gen != 0 {
			p.mu.Lock()
			rows, hit := p.cache[key]
			p.mu.Unlock()
			if hit {
				sets[i] = rows
				continue
			}
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, key planKey, name types.NamespacedName, extras map[string]any) {
			defer wg.Done()
			defer func() { <-sem }()
			rows, err := cli.Inspect(ctx, restactionrbac.Params{APIRefName: ref.Name, APIRefNamespace: ref.Namespace, Extras: extras})
			if err != nil {
				if pt, ok := restactionrbac.PartialOf(err); ok {
					// snowplow >= 1.12.81: a 422 with the rows of the stages it could enumerate. Not
					// cached: the cache holds only complete answers.
					if _, fatal := pt.Retryable(); len(fatal) == 0 {
						// Only discoveryFailed, which says nothing about the stage: the answer is not
						// known, exactly as if snowplow had not been reachable.
						errs[i] = &notDetermined{err: fmt.Errorf("composition %s: snowplow could not read discovery for stage(s) %s (retryable)", name, stageList(pt.Unresolved))}
						return
					}
					sets[i], partials[i] = pt.Rows, pt
					return
				}
				errs[i] = classifyResolveError(name, err)
				return
			}
			sets[i] = rows
			if gen != 0 {
				p.mu.Lock()
				p.cache[key] = rows
				p.mu.Unlock()
			}
		}(i, key, client.ObjectKeyFromObject(c), extras)
	}
	wg.Wait()
	var unresolved []compositiondefinitionsv1alpha1.ApiRefUnresolvedComposition
	var global []error
	for i, e := range errs {
		var rf *refused
		switch {
		case e == nil:
		case errors.As(e, &rf):
			unresolved = append(unresolved, compositiondefinitionsv1alpha1.ApiRefUnresolvedComposition{
				Namespace: rf.composition.Namespace, Name: rf.composition.Name, Reason: string(rf.cause)})
			sets[i] = nil
		default:
			global = append(global, e)
		}
	}
	if err := firstError(global); err != nil {
		return nil, err
	}
	sort.Slice(unresolved, func(i, j int) bool {
		a, b := unresolved[i], unresolved[j]
		return a.Namespace+"/"+a.Name < b.Namespace+"/"+b.Name
	})

	// Entries of this definition no composition used this pass are gone with their compositions.
	live := map[planKey]bool{}
	for _, k := range used {
		live[k] = true
	}
	p.mu.Lock()
	for k := range p.cache {
		if k.definition == def && !live[k] {
			delete(p.cache, k)
		}
	}
	p.mu.Unlock()

	out := &apiRefPlan{Compositions: sets, Unresolved: unresolved}
	seen := map[compositiondefinitionsv1alpha1.ApiRefUnresolvedStage]bool{}
	for _, pt := range partials {
		if pt == nil {
			continue
		}
		retry, fatal := pt.Retryable()
		out.RetryPending = out.RetryPending || len(retry) > 0
		for _, u := range fatal {
			st := compositiondefinitionsv1alpha1.ApiRefUnresolvedStage{Stage: u.Stage, Reason: u.Reason}
			if !seen[st] {
				seen[st] = true
				out.UnresolvedStages = append(out.UnresolvedStages, st)
			}
		}
	}
	sort.Slice(out.UnresolvedStages, func(i, j int) bool {
		a, b := out.UnresolvedStages[i], out.UnresolvedStages[j]
		if a.Stage != b.Stage {
			return a.Stage < b.Stage
		}
		return a.Reason < b.Reason
	})
	out.digest = planDigest(sets)
	if out.additive() {
		// Same rows, but Roles written add-only may hold what a complete plan would prune: the pass that
		// comes back complete must not read as "nothing changed".
		out.digest += "+additive"
	}
	return out, nil
}

// stageList names stages by name and token, for a message.
func stageList(us []restactionrbac.UnresolvedStage) string {
	out := make([]string, len(us))
	for i, u := range us {
		out[i] = u.Stage + " (" + u.Reason + ")"
	}
	return strings.Join(out, ", ")
}

// firstError returns the most telling failure: a refusal with its own reason before a transient one,
// so the condition names what an operator can act on.
func firstError(errs []error) error {
	var transient error
	for _, e := range errs {
		if e == nil {
			continue
		}
		var nd *notDetermined
		if !errors.As(e, &nd) {
			return e
		}
		if transient == nil {
			transient = e
		}
	}
	return transient
}

// planDigest is a stable digest of what the plan grants: the resolved rows, order-independent.
func planDigest(sets [][]restactionrbac.Resource) string {
	var lines []string
	for _, set := range sets {
		for _, r := range set {
			b, _ := json.Marshal(r)
			lines = append(lines, string(b))
		}
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// namespaces is the sorted set of namespaces a plan's concrete, grantable rows land in.
func (p *apiRefPlan) namespaces() []string {
	return restactionrbac.Compose(nil, p.Compositions, "g", "n").Namespaces()
}

// appliedRoles names what a Roles pass applied: the RBAC name of the version it was for and the digest
// of the rows. The digest alone cannot tell versions apart, because it hashes only the rows, which a
// chart-version change leaves as they were (#885). The group is not part of it: noteObserved's caller
// has only the gvr, the group is read from the ClusterRoleBinding named by the same RBAC name, and a
// pool member's group is fixed by that binding.
type appliedRoles struct {
	name   string
	digest string
}

func (p *apiRefPlanner) markApplied(def types.NamespacedName, name, digest string) {
	p.mu.Lock()
	p.applied[def] = appliedRoles{name: name, digest: digest}
	p.mu.Unlock()
}

// noteObserved asks the Roles reconciler to look at def again when the plan the definition's own pass
// just computed, for the version named by name, is not what the Roles were last applied for (a
// RESTAction or composition changed since, or the Roles pass ran for another version). The Roles
// reconciler is event-driven; this is how a change nothing watches reaches it.
func (p *apiRefPlanner) noteObserved(def types.NamespacedName, name string, plan *apiRefPlan) {
	p.mu.Lock()
	got, had := p.applied[def]
	same := had && got.name == name && got.digest == plan.digest
	decision := fmt.Sprintf("same=%t name=%s digest=%s", same, name, plan.digest)
	changed := p.noted[def] != decision
	p.noted[def] = decision
	p.mu.Unlock()
	if changed {
		if same {
			p.log.Info("apiRef Roles already applied for this version and plan: no kick", "definition", def.String(), "name", name)
		} else {
			p.log.Info("apiRef Roles not applied for this version and plan: kicking the Roles reconciler",
				"definition", def.String(), "name", name, "appliedName", got.name, "sameName", had && got.name == name, "sameDigest", had && got.digest == plan.digest)
		}
	}
	if !same && p.kick != nil {
		p.kick(def)
	}
}

// decodeStaticExtras is the definition's apiRef.extras as a map.
func decodeStaticExtras(cd *compositiondefinitionsv1alpha1.CompositionDefinition) (map[string]any, error) {
	s := encodeApiRefExtras(cd)
	if s == "" {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("decoding apiRef extras: %w", err)
	}
	return m, nil
}

// usesPerNamespaceRBAC reports whether cd's apiRef reads are granted per namespace: a definition with
// an apiRef on the management cluster. A remote definition's compositions are on another cluster.
func usesPerNamespaceRBAC(cd *compositiondefinitionsv1alpha1.CompositionDefinition, remote bool) bool {
	return apiRefName(cd) != "" && !remote
}

// inspector is the production /rbac client.
func inspector() *restactionrbac.Client { return deploy.ApiRefInspector(SnowplowURL, AuthnURL) }
