package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	crdclient "github.com/krateo-platformops/core-provider/internal/tools/crd"
	"github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// #484. Adding a served version to a composition CRD is ONE write that also removes the versions
// whose prune is due, and it WAITS while a vacated version is still inside its grace window.
//
// The symptom it removes, on krateo-057 (core-provider 2.13.82, installers):
//
//	update failed: error applying or updating CRD: error applying CRD update: etcdserver: request is too large
//
// A CRD carries every served version's full schema (installers: ~600 KB each), and Update added the
// new version first and pruned stale ones only at its end. One failed step in between (there, the
// schema ConfigMap, #485) left the stale version served, and the next bump needed three versions in
// one object. With #454's 5-minute grace the same wedge needs no failure at all: a bump less than 5
// minutes after the previous one would add N+1 while N-1 is still waiting out its grace.
//
// Diego, 2026-11-13: the add waits for the grace. So the CRD carries no more than the current
// version plus one transitional version, and the grace keeps its promise to clients of a vacated
// endpoint. The cost is that a bump landing inside the grace waits for it (up to the grace plus one
// poll interval).
//
// EXCEPT a held version (#494): a version something no grace releases still uses (a helm release
// revision helm reads, instances, another definition) is neither dropped nor waited on, so the add
// would carry it too. For a small CRD that is harmless and necessary (a parent's release holds the
// child's old version until the parent re-renders). When the write would exceed
// servedVersionAddBudget, the add is refused before anything is sent and the refusal names the holder
// (Diego, 2026-11-14).

// vacatedBeforeAdd is the subset of the prune-eligible versions that the add may act on: every one
// EXCEPT the definition's own current version. Before the add, the definition still serves its
// instances (if any) through that version and its status still names it, so it is not vacated even
// when it has no instances; it is vacated only once the definition moves to the new version, and the
// standalone prune at the end of Update takes it from there. Counting it here would make every bump
// of a definition with no instances wait out a full grace for nothing.
func vacatedBeforeAdd(prunable []string, ownCurrent string) []string {
	out := make([]string, 0, len(prunable))
	for _, v := range prunable {
		if v != ownCurrent {
			out = append(out, v)
		}
	}
	return out
}

// servedVersionAddWaits is returned (as an error, so it cannot be ignored on the way up) when the
// add must wait for a vacated version's grace. Update and Create treat it as a successful no-op: the
// wait is the intended outcome, not a failure, and Observe states it in the Ready message.
type servedVersionAddWaits struct {
	gvr     schema.GroupVersionResource
	waiting []string
	dueAt   time.Time
}

func (w *servedVersionAddWaits) Error() string {
	// %q, not hand-written quotes: the resource and versions come from objects read off the cluster.
	return fmt.Sprintf("crd for %q does not serve this version yet: waiting for served version(s) %q "+
		"to finish their %s prune grace (due %s) before adding it, so the CRD never carries more than the "+
		"current version plus one transitional version",
		w.gvr.String(), w.waiting, servedVersionPruneGrace, w.dueAt.UTC().Format(time.RFC3339))
}

// whileAvailable is the wait as the message of Ready=True/Available, for somebody who reads only that.
func (w *servedVersionAddWaits) whileAvailable() string {
	return fmt.Sprintf("the current version keeps serving; the update to %s waits until %s is removed, at %s or a little later",
		w.gvr.Version, strings.Join(w.waiting, ", "), w.dueAt.UTC().Format(time.RFC3339))
}

// asServedVersionAddWaits reports whether err is (or wraps) the add-waits outcome.
func asServedVersionAddWaits(err error) (*servedVersionAddWaits, bool) {
	var w *servedVersionAddWaits
	if errors.As(err, &w) {
		return w, true
	}
	return nil, false
}

// servedVersionAddBudget is the most a CRD write that adds a version may carry, in JSON bytes, while a
// HELD version has to stay beside it (#494, Diego 2026-11-14). etcd refuses a request over 1.5 MiB
// (1,572,864 B: "etcdserver: request is too large"). The budget sits below it with margin, and is
// compared with the request's JSON size, which over-states etcd's protobuf encoding of a CRD: both
// err toward refusing. Measured on a real apiserver: two ~560 KB versions (1.12 MB) are accepted and a
// third is refused (crd.TestApplyOrUpdateCRDDroppingKeepsTheWriteUnderTheEtcdLimitEnvtest).
const servedVersionAddBudget = 1_400_000

// servedVersionAddTooLarge is returned (as an error, like the wait) when the add would keep a held,
// non-current served version and the write would exceed servedVersionAddBudget (#494). Nothing is
// written: the write would only be refused by etcd. It names each held version and what holds it (a
// helm release revision, instances, another definition), because the add can proceed only once that
// holder lets go, which no prune grace will do. Update and Create treat it like the wait: a
// successful no-op, retried on the next poll; Observe states it in the Ready message.
type servedVersionAddTooLarge struct {
	gvr    schema.GroupVersionResource
	bytes  int
	budget int
	held   []compositiondefinitionsv1alpha1.HeldVersion
	// behind is how many of the definition's own instances an earlier version's label still holds, and own the
	// version that the definition serves now. Update moves them there (finishMoveBeforeAdd), which lets go of the
	// earlier version, so with behind > 0 this is a step of the update and no refusal.
	behind int
	own    string
}

func (e *servedVersionAddTooLarge) Error() string {
	if e.behind > 0 {
		return fmt.Sprintf("crd for %q does not serve this version yet: there is no room for it beside the versions served now. "+
			"%d instance(s) that were last written through an earlier version are moved to %s first; the earlier version is then "+
			"released, and the add proceeds", e.gvr.String(), e.behind, e.own)
	}
	holders := make([]string, 0, len(e.held))
	for _, h := range e.held {
		holders = append(holders, fmt.Sprintf("%s held by %s", h.Version, h.Reason))
	}
	return fmt.Sprintf("crd for %q does not serve this version yet: adding it would make the CRD write %d bytes, "+
		"over the %d-byte budget below etcd's request limit, because served version(s) that must stay are held: %s. "+
		"The add proceeds once they are released",
		e.gvr.String(), e.bytes, e.budget, strings.Join(holders, "; "))
}

// asServedVersionAddTooLarge reports whether err is (or wraps) the too-large refusal.
func asServedVersionAddTooLarge(err error) (*servedVersionAddTooLarge, bool) {
	var r *servedVersionAddTooLarge
	if errors.As(err, &r) {
		return r, true
	}
	return nil, false
}

// crdTooLargeKind says which write is over budget.
type crdTooLargeKind int

const (
	// crdTooLargeAlone: the write that carries only the new version (a first create, or the CRD of the
	// new version by itself) is over the budget. No holder, grace or prune changes that.
	crdTooLargeAlone crdTooLargeKind = iota
	// (Which versions the transitional write carries is read off the projected write, not assumed to be "current
	// plus new": it also carries the vacuum storage version, and a kept version that is not served, which
	// heldBeside does not count.)
	// crdTooLargeTransitional: the new version alone would fit, but the write that adds it beside the
	// definition's current version does not. The current version stays served until the add lands, so it
	// is never dropped early (#454).
	crdTooLargeTransitional
	// crdTooLargeRejected: the budget passed, and the apiserver still refused the write as too large
	// (the JSON measure and the apiserver's request limit are different encodings).
	crdTooLargeRejected
)

// compositionCRDTooLarge is the refusal of a composition CRD write that is over the budget with no HELD
// version involved (#880); a held version that must stay is servedVersionAddTooLarge (#494). Returned as an
// error, like the others, so it cannot be ignored on the way up. Nothing is written for the first two
// kinds. Observe states it in Ready as CompositionCRDTooLarge.
type compositionCRDTooLarge struct {
	kind     crdTooLargeKind
	gvr      schema.GroupVersionResource
	bytes    int // the write's projected size (the new version's own size for crdTooLargeAlone)
	budget   int
	aloneB   int      // the new version's own size, for crdTooLargeTransitional
	versions []string // the versions the write carries
	cause    error    // the apiserver's refusal, for crdTooLargeRejected
	released []string // held versions the measure left out: the write is over budget even with them released
}

func (e *compositionCRDTooLarge) Error() string {
	rel := ""
	if len(e.released) > 0 {
		rel = fmt.Sprintf(" Releasing the other served version(s) %q does not help: the current and the new version alone are over budget.", e.released)
	}
	const fix = "Shrink the chart's values.schema.json (the generated CRD carries it in full), or delete the definition"
	switch e.kind {
	case crdTooLargeTransitional:
		return fmt.Sprintf("crd for %q does not serve this version yet: the transitional write, which carries versions %q "+
			"(the current version stays served until the add lands, so it is not dropped early), would be %d bytes, over the %d-byte "+
			"budget below etcd's request limit; the new version alone (%d bytes) would fit.%s %s",
			e.gvr.String(), e.versions, e.bytes, e.budget, e.aloneB, rel, fix)
	case crdTooLargeRejected:
		return fmt.Sprintf("crd for %q was refused by the apiserver as too large, although the write measured under the %d-byte budget below "+
			"etcd's request limit; the write carries versions %q: %v. %s", e.gvr.String(), e.budget, e.versions, e.cause, fix)
	default:
		return fmt.Sprintf("crd for %q cannot be written: the CRD generated from the chart's values.schema.json is %d bytes by itself, "+
			"over the %d-byte budget below etcd's request limit (the write would carry versions %q). Releasing a held version cannot help: the write is over budget without any. "+
			"%s", e.gvr.String(), e.bytes, e.budget, e.versions, fix)
	}
}

func (e *compositionCRDTooLarge) Unwrap() error { return e.cause }

// asCompositionCRDTooLarge reports whether err is (or wraps) the composition-CRD-too-large refusal.
func asCompositionCRDTooLarge(err error) (*compositionCRDTooLarge, bool) {
	var r *compositionCRDTooLarge
	if errors.As(err, &r) {
		return r, true
	}
	return nil, false
}

// etcdRequestTooLarge is etcd's refusal text, exactly as it reaches a client.
const etcdRequestTooLarge = "etcdserver: request is too large"

// crdWriteRejectedAsTooLarge maps the apiserver's refusal of a CRD write as too large to the refusal type.
//
// How it reaches the client, MEASURED on a real apiserver (envtest 1.36, a third ~600 KB version, see
// TestEnvtest_880_ApiserverTooLargeIsMapped): a StatusError with code 500, an EMPTY reason and the message
// exactly "etcdserver: request is too large". The apiserver's generic handlers would turn etcd's error into a
// typed 413 (StatusReasonRequestEntityTooLarge) but the CRD write does not reach that conversion, so the typed
// check alone never fires for it. Both are accepted: the typed 413 (also what a request over the apiserver's
// own body limit is), and the Status message equal, whole, to etcd's text. The message is read from the
// StatusError found in the chain, not matched as a substring of the wrapped error, so a message that merely
// mentions the text is not taken for it. versions are the ones the write carried.
func crdWriteRejectedAsTooLarge(err error, gvr schema.GroupVersionResource, versions []string) (*compositionCRDTooLarge, bool) {
	if err == nil {
		return nil, false
	}
	tooLarge := apierrors.IsRequestEntityTooLargeError(err)
	if !tooLarge {
		var st apierrors.APIStatus
		if errors.As(err, &st) {
			tooLarge = st.Status().Message == etcdRequestTooLarge
		}
	}
	if !tooLarge {
		return nil, false
	}
	return &compositionCRDTooLarge{kind: crdTooLargeRejected, gvr: gvr, budget: servedVersionAddBudget, versions: versions, cause: err}, true
}

// crdVersionNames is the version names of crd, in order.
func crdVersionNames(crd *apiextensionsv1.CustomResourceDefinition) []string {
	out := make([]string, 0, len(crd.Spec.Versions))
	for _, v := range crd.Spec.Versions {
		out = append(out, v.Name)
	}
	return out
}

// crdSizeRefusal measures the write that applies crd over live (nil: a create), with the versions in drop
// removed, against servedVersionAddBudget. It returns nil when the write fits. Over budget it says which
// write is too large: the new version alone (nothing to release can help), or the transitional write whose
// new version alone would fit. It uses the same measure as the held case (crdclient.ProjectedWriteBytes),
// and no second budget.
func crdSizeRefusal(live, crd *apiextensionsv1.CustomResourceDefinition, drop map[string]bool) (*compositionCRDTooLarge, error) {
	gvr := schema.GroupVersionResource{Group: crd.Spec.Group, Version: crd.Spec.Versions[0].Name, Resource: crd.Spec.Names.Plural}
	alone, err := crdclient.CreateWriteBytes(crd)
	if err != nil {
		return nil, err
	}
	if alone > servedVersionAddBudget {
		return &compositionCRDTooLarge{kind: crdTooLargeAlone, gvr: gvr, bytes: alone, budget: servedVersionAddBudget,
			versions: []string{gvr.Version}}, nil
	}
	if live == nil {
		return nil, nil // a create of one version: its own size, which fits
	}
	// Nothing but the vacuum storage version would stay beside the new one (every served version is in drop):
	// the write carries the new version alone, which fits (measured above). ProjectWrite cannot project onto a
	// CRD with no served version left to compare the status schema against, and need not.
	stays := false
	for _, v := range live.Spec.Versions {
		if v.Name != "vacuum" && !drop[v.Name] {
			stays = true
		}
	}
	if !stays {
		return nil, nil
	}
	size, err := crdclient.ProjectedWriteBytes(live, crd, drop)
	if err != nil {
		return nil, fmt.Errorf("measuring the write that adds %s: %w", gvr.Version, err)
	}
	if size <= servedVersionAddBudget {
		return nil, nil
	}
	projected, _, err := crdclient.ProjectWrite(live, crd, drop)
	if err != nil {
		return nil, fmt.Errorf("projecting the write that adds %s: %w", gvr.Version, err)
	}
	return &compositionCRDTooLarge{kind: crdTooLargeTransitional, gvr: gvr, bytes: size, budget: servedVersionAddBudget,
		aloneB: alone, versions: crdVersionNames(projected)}, nil
}

// servedVersionAddPlan is what the write that adds gvk's version must do: drop the due versions, or
// not happen yet (wait != nil: a vacated version's grace; tooLarge != nil: a held version and no room,
// #494; crdTooLarge != nil: no holder and the write is over budget, #880). The zero value is "no add, or nothing to drop".
type servedVersionAddPlan struct {
	drop map[string]bool
	// listVersion is a version that is served now, to read the compositions through; set with drop.
	listVersion string
	// live is the CRD the plan was made on; set with drop.
	live     *apiextensionsv1.CustomResourceDefinition
	wait     *servedVersionAddWaits
	tooLarge *servedVersionAddTooLarge
	// crdTooLarge: the write is over the budget even with every held version released (#880).
	crdTooLarge *compositionCRDTooLarge
}

// refused: this add cannot happen until somebody else acts. An add that waits, for a grace or for the definition's own
// instances, is not refused.
func (p servedVersionAddPlan) refused() bool {
	return p.crdTooLarge != nil || p.tooLarge != nil && p.tooLarge.behind == 0
}

// refusal is the plan's no-write outcome, nil when the write may go ahead.
func (p servedVersionAddPlan) refusal() error {
	switch {
	case p.wait != nil:
		return p.wait
	case p.tooLarge != nil:
		return p.tooLarge
	case p.crdTooLarge != nil:
		return p.crdTooLarge
	}
	return nil
}

// planServedVersionAdd decides the add for gvk's version on the CRD with the given plural. It records
// the grace clocks in cr's status (applyPruneGrace, the same decision Observe and the standalone prune
// take), so the clock a wait is measured against is the one that later makes the version due.
//
// crd is the generated CRD for gvk, the object the write would add: with a held version that has to
// stay, the write it would make is measured against servedVersionAddBudget (#494).
func (e *external) planServedVersionAdd(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, crd *apiextensionsv1.CustomResourceDefinition) (servedVersionAddPlan, error) {
	gr := schema.GroupResource{Group: gvk.Group, Resource: crd.Spec.Names.Plural}
	live, err := crdclient.Get(ctx, e.kube, gr)
	if err != nil {
		return servedVersionAddPlan{}, fmt.Errorf("fetching CRD to plan the served-version add: %w", err)
	}
	if live == nil {
		// A create (#880): nothing is served yet, so the write carries the generated CRD alone. It was
		// sent unmeasured, and etcd's refusal reached the definition as Synced=False only.
		return e.sizePlan(nil, crd, nil)
	}
	if generation.GVKExists(live, gvk) {
		return servedVersionAddPlan{}, nil // no version to add
	}
	// #880: the new version ALONE over the budget comes first, before any grace wait or held check: no release,
	// grace or prune makes an oversized version fit, so waiting would only delay the refusal, and a held-version
	// refusal would promise "the add proceeds once they are released", which is false.
	if r, err := crdSizeRefusal(nil, crd, nil); err != nil {
		return servedVersionAddPlan{}, err
	} else if r != nil {
		return servedVersionAddPlan{crdTooLarge: r}, nil
	}

	own := ""
	if cur := cr.Status.CurrentGVK(); cur.Group == gvk.Group && cur.Kind == gvk.Kind {
		own = cur.Version
	}
	// #880, step 2: the MINIMAL write, the definition's own current version beside the new one, with every other
	// served version released. A measurement only: nothing is dropped, and the current version never is. Over the
	// budget means that no grace, prune or release makes the add proceed, so neither a wait nor a held-version
	// refusal may be answered: both would promise what cannot happen. When own is empty or not served nothing
	// stays but the new version, which step 1 measured (crdSizeRefusal answers "fits").
	var released []string
	releasedSet := map[string]bool{}
	for _, v := range live.Spec.Versions {
		if v.Served && v.Name != "vacuum" && v.Name != own {
			released = append(released, v.Name)
			releasedSet[v.Name] = true
		}
	}
	if r, err := crdSizeRefusal(live, crd, releasedSet); err != nil {
		return servedVersionAddPlan{}, err
	} else if r != nil {
		r.released = released
		return servedVersionAddPlan{crdTooLarge: r}, nil
	}
	// prunableServedVersions lists instances through the gvr it is given, and the new version is not
	// served yet: list through a version the CRD serves, the definition's own when it is served.
	listVersion := servedListVersion(live, own)
	if listVersion == "" {
		return e.sizePlan(live, crd, nil) // nothing served but vacuum: nothing to drop or wait for
	}
	prunable, kept, err := e.prunableServedVersions(ctx, gvk, gr.WithVersion(listVersion), cr.Name, cr.Namespace)
	if err != nil {
		return servedVersionAddPlan{}, fmt.Errorf("evaluating served versions before adding %s: %w", gvk.Version, err)
	}
	vacated := vacatedBeforeAdd(prunable, own)
	due := applyPruneGrace(cr, vacated, time.Now())

	dueSet := map[string]bool{}
	for _, v := range due {
		dueSet[v] = true
	}
	var waiting []string
	var dueAt time.Time
	for _, p := range cr.Status.ServedVersionsPendingPrune {
		if dueSet[p.Version] {
			continue
		}
		waiting = append(waiting, p.Version)
		if at := p.EligibleSince.Add(servedVersionPruneGrace); dueAt.IsZero() || at.Before(dueAt) {
			dueAt = at
		}
	}
	if len(waiting) > 0 {
		sort.Strings(waiting)
		return servedVersionAddPlan{wait: &servedVersionAddWaits{
			gvr: gr.WithVersion(gvk.Version), waiting: waiting, dueAt: dueAt,
		}}, nil
	}
	// #494: a version held by something no grace will release (a helm release revision helm reads,
	// instances, another definition) stays beside the new one. When that write would exceed the
	// budget, refuse it and name the holders instead of sending a write etcd would reject. A small CRD
	// (a parent/child bump) is unaffected: there three versions are harmless and the holder lets go
	// once the parent re-renders.
	// Order of the size checks, so that each refusal's promise is true when it is emitted:
	//  1. the new version alone: no release, grace or prune fits it;
	//  2. the minimal write (own + new): over budget, nothing else can make the add proceed;
	//  3. (after the wait) the real write with held versions kept: over budget means releasing them provably
	//     brings it under, which is what ServedVersionRefused's message says (#494);
	//  4. the final write, the due versions dropped (below).
	held := heldBeside(live, own, gvk.Version, dueSet, heldVersions(kept))
	if len(held) > 0 {
		size, err := crdclient.ProjectedWriteBytes(live, crd, dueSet)
		if err != nil {
			return servedVersionAddPlan{}, fmt.Errorf("measuring the write that adds %s: %w", gvk.Version, err)
		}
		if size > servedVersionAddBudget {
			behind, err := e.instancesBehind(ctx, cr, live)
			if err != nil {
				return servedVersionAddPlan{}, err
			}
			return servedVersionAddPlan{tooLarge: &servedVersionAddTooLarge{
				gvr: gr.WithVersion(gvk.Version), bytes: size, budget: servedVersionAddBudget, held: held, behind: behind, own: own}}, nil
		}
	}
	// #880: no holder, and the write is still over the budget: the new version alone, or the current
	// version beside it. The current version is never dropped early, so this is a refusal, not a plan.
	plan, err := e.sizePlan(live, crd, dueSet)
	if err != nil || plan.crdTooLarge != nil {
		return plan, err
	}
	if len(dueSet) == 0 {
		return servedVersionAddPlan{}, nil
	}
	return servedVersionAddPlan{drop: dueSet, listVersion: listVersion, live: live}, nil
}

// sizePlan is the plan of a write measured against the budget with no holder involved: a refusal when
// over it, the empty plan when it fits.
func (e *external) sizePlan(live, crd *apiextensionsv1.CustomResourceDefinition, drop map[string]bool) (servedVersionAddPlan, error) {
	r, err := crdSizeRefusal(live, crd, drop)
	if err != nil || r == nil {
		return servedVersionAddPlan{}, err
	}
	return servedVersionAddPlan{crdTooLarge: r}, nil
}

// instancesBehind counts the definition's own instances that carry the label of another version than the one it serves
// now, and that Update may move there: the same instances that finishMoveBeforeAdd takes. The label is the version of
// the last write, whoever made it, and a client that names no version writes through the group's preferred one, which
// for these names is the oldest. So an instance can fall back after its migration, until the older version is pruned.
func (e *external) instancesBehind(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, live *apiextensionsv1.CustomResourceDefinition) (int, error) {
	own := cr.Status.CurrentGVK()
	if own.Version == "" || !generation.GVKExists(live, own) || !cr.MigrationApproved(own.Version) {
		return 0, nil
	}
	gvr := schema.GroupVersionResource{Group: own.Group, Version: own.Version, Resource: live.Spec.Names.Plural}
	n := 0
	for _, vi := range cr.Status.Managed.VersionInfo {
		if vi.Version == own.Version {
			continue
		}
		l, err := getters.GetOwnedCompositionsByVersionLabel(ctx, e.dynamic, gvr, vi.Version, getters.DefinitionRef{Name: cr.Name, Namespace: cr.Namespace})
		if err != nil {
			return 0, fmt.Errorf("listing the instances still on version %s: %w", vi.Version, err)
		}
		n += len(l.Items)
	}
	return n, nil
}

// finishMoveBeforeAdd is Update's, on the outcome of the CRD write: when only the definition's own instances on an
// earlier version leave no room for the new one, it moves them to the version served now. Without it the add waits for
// the earlier version, whose instances only a finished add would move. The next pass finds the earlier version
// vacated and takes the ordinary path, its grace and then the drop in the add's own write.
func (e *external) finishMoveBeforeAdd(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, addErr error, log logging.Logger) error {
	r, ok := asServedVersionAddTooLarge(addErr)
	if !ok || r.behind == 0 {
		return nil
	}
	own := cr.Status.CurrentGVK()
	log.Info("Moving instances to the version served now, to make room for the next one", "instances", r.behind, "version", own.Version, "adding", r.gvr.Version)
	return e.migrateAndCheck(ctx, cr, r.gvr.GroupResource().WithVersion(own.Version), own, log)
}

// heldBeside is the held versions that would stay served beside the new version: served, not vacuum,
// not the definition's own current version, not the version being added, not dropped by this write,
// and held (a version the prune keeps for a reason; "*" when unaccounted instances hold every
// version). Each keeps the reason it is held for.
func heldBeside(live *apiextensionsv1.CustomResourceDefinition, own, adding string, drop map[string]bool, held []compositiondefinitionsv1alpha1.HeldVersion) []compositiondefinitionsv1alpha1.HeldVersion {
	reason := map[string]string{}
	all := ""
	for _, h := range held {
		if h.Version == "*" {
			all = h.Reason
			continue
		}
		reason[h.Version] = h.Reason
	}
	var out []compositiondefinitionsv1alpha1.HeldVersion
	for _, v := range live.Spec.Versions {
		if !v.Served || v.Name == "vacuum" || v.Name == own || v.Name == adding || drop[v.Name] {
			continue
		}
		r, ok := reason[v.Name]
		if !ok && all != "" {
			r, ok = all, true
		}
		if ok {
			out = append(out, compositiondefinitionsv1alpha1.HeldVersion{Version: v.Name, Reason: r})
		}
	}
	return out
}

// servedListVersion picks a served, non-vacuum version of live to list instances through: own when
// it is served, else the first served one, else "".
func servedListVersion(live *apiextensionsv1.CustomResourceDefinition, own string) string {
	first := ""
	for _, v := range live.Spec.Versions {
		if !v.Served || v.Name == "vacuum" {
			continue
		}
		if v.Name == own {
			return own
		}
		if first == "" {
			first = v.Name
		}
	}
	return first
}

// applyCompositionCRD applies the generated CRD for gvk on the target and, for a remote definition,
// on the hub, under the add plan: the due versions leave in the same write on both, and while a
// vacated version is inside its grace nothing is written and the add-waits outcome is returned.
//
// The hub gets the SAME drop set. syncHubCompositionCRDVersions converges the hub onto the target
// afterwards, but the hub apply runs first, and appending to a hub copy that still carries the dropped
// version would make the hub write the three-version object this exists to avoid.
func (e *external) applyCompositionCRD(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, crd *apiextensionsv1.CustomResourceDefinition) (schema.GroupVersionResource, error) {
	plan, err := e.planServedVersionAdd(ctx, cr, gvk, crd)
	if err != nil {
		return schema.GroupVersionResource{}, err
	}
	if r := plan.refusal(); r != nil {
		return schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: crd.Spec.Names.Plural}, r
	}
	if len(plan.drop) > 0 {
		if err := e.moveOwnerReferences(ctx, gvk, schema.GroupVersionResource{Group: gvk.Group, Version: plan.listVersion, Resource: crd.Spec.Names.Plural}, plan.live, plan.drop); err != nil {
			return schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: crd.Spec.Names.Plural}, fmt.Errorf("adding version %s: %w", gvk.Version, err)
		}
	}
	gvr, err := crdclient.ApplyOrUpdateCRDDropping(ctx, e.kube, e.dynamic, crd, plan.drop)
	if err != nil {
		// #880: the apiserver's too-large refusal that the measure did not foresee.
		if r, ok := crdWriteRejectedAsTooLarge(err, gvr, crdVersionNames(crd)); ok {
			return gvr, fmt.Errorf("error applying or updating CRD: %w", r)
		}
		return gvr, fmt.Errorf("error applying or updating CRD: %w", err)
	}
	// For a remote CD the composition CRD must also exist on the hub, so the desired Composition can
	// be authored/validated there (it lives only on the spoke otherwise). No-op for local CDs.
	if err := e.applyHubCompositionCRD(ctx, crd, plan.drop); err != nil {
		return gvr, err
	}
	if len(plan.drop) > 0 {
		e.moveLateOwnerReferences(ctx, gvk, schema.GroupVersionResource{Group: gvk.Group, Version: plan.listVersion, Resource: crd.Spec.Names.Plural}, plan.live, plan.drop)
	}
	return gvr, nil
}

// settleAddWait is how Update and Create end on the CRD write's error: the add-waits outcome stops the
// operation as a SUCCESS (stop=true, nil), anything else is returned as it is (stop=false, err). One
// function so the two callers cannot handle the wait differently.
func settleAddWait(log logging.Logger, err error) (stop bool, out error) {
	if w, ok := asServedVersionAddWaits(err); ok {
		log.Info("Served-version add waits for a prune grace", "detail", w.Error())
		return true, nil
	}
	if r, ok := asServedVersionAddTooLarge(err); ok {
		if r.behind > 0 {
			log.Info("Served-version add waits for the definition's own instances", "detail", r.Error())
			return true, nil
		}
		log.Info("Served-version add refused: a held version must stay and the write would not fit", "detail", r.Error())
		return true, nil
	}
	if r, ok := asCompositionCRDTooLarge(err); ok && r.kind != crdTooLargeRejected {
		log.Info("Composition CRD write refused: it would exceed the size budget", "detail", r.Error())
		return true, nil
	}
	return false, err
}

// markCRDWriteRejected is Update's, for the apiserver's too-large refusal of the CRD write: Ready says
// CompositionCRDTooLarge beside the error the runtime reports on Synced. Create cannot: the runtime
// replaces the Ready Create sets with Creating.
func markCRDWriteRejected(cr *compositiondefinitionsv1alpha1.CompositionDefinition, err error) {
	if r, ok := asCompositionCRDTooLarge(err); ok && r.kind == crdTooLargeRejected {
		cr.SetConditions(cdreason.CompositionCRDTooLarge.WithMessage(r.Error()))
	}
}

// servedVersionAddReady sets the Ready a pending add of gvr's version implies. Only a REFUSED add is a
// failure: a held version and no room (#494), which no timer clears, is Ready=False/Unavailable naming
// the holders. Every other add is a chart-version bump in progress while the old version keeps
// serving, one Update makes now or one waiting out a vacated version's prune grace (#484, bounded by
// servedVersionPruneGrace). Those follow the #395 rule, markUpdatePending: keep the last real Ready,
// or say Creating "update pending" when there is none (Diego, 2026-11-16).
//
// This used to write Unavailable for all three, and a parent composition's rollup reads Unavailable as
// a FAILED child. installer's umbrella composition renders the definitions, so every chart bump put a
// failed child under it for up to the poll interval.
func servedVersionAddReady(cr *compositiondefinitionsv1alpha1.CompositionDefinition, plan servedVersionAddPlan, gvr schema.GroupVersionResource) {
	if plan.refused() && plan.tooLarge != nil {
		cr.SetConditions(cdreason.ServedVersionRefused.WithMessage(plan.tooLarge.Error()))
		return
	}
	if plan.crdTooLarge != nil {
		cr.SetConditions(cdreason.CompositionCRDTooLarge.WithMessage(plan.crdTooLarge.Error()))
		return
	}
	pending := fmt.Sprintf("adding served version %s to crd for %q", gvr.Version, gvr.GroupResource().String())
	// A refusal that no longer holds is not the last real Ready: the add goes on.
	if cdreason.ServedVersionRefused.Is(cr.GetCondition(rtv1.TypeReady)) {
		cr.SetConditions(cdreason.Creating.WithMessage(updatePendingPrefix))
	}
	if plan.tooLarge != nil {
		pending = plan.tooLarge.Error()
	}
	if plan.wait != nil {
		pending = plan.wait.Error()
		// Available stays, because the current version keeps serving, and says what the update waits for
		// (#1068). The message does not change while the wait lasts; the next Available replaces it.
		if cur := cr.GetCondition(rtv1.TypeReady); cur.Status == metav1.ConditionTrue && cur.Reason == rtv1.ReasonAvailable {
			cr.SetConditions(cdreason.Available.WithMessage(plan.wait.whileAvailable()))
			return
		}
	}
	markUpdatePending(cr, pending)
}
