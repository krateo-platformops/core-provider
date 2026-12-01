---
type: Decision
title: "Design: placement status on hub Compositions and a used-by count on KubernetesTarget"
description: A core-provider-owned status.placement subtree on each hub Composition (where it runs, how fresh, why it is not placed), and status.usedBy on KubernetesTarget.
resource: compositiondefinitions.core.krateo.io
tags: [design, multicluster, mirror, status]
status: accepted
timestamp: 2026-12-01T00:00:00Z
---

> **Status: accepted (2026-12-01).** Approved in principle by Diego, relayed through the portal
> team, 2026-12-01: the portal will show, for each hub Composition of a remote CompositionDefinition
> (CD), where it runs and whether that information is fresh, and will explain failure cases that are
> silent today. This note is a design only; no code ships with it. Every claim cites a file and line
> at `kp/main` (10ffbdd) or the module cache; "not verified" marks what I could not check.

## Decisions (Diego, 2026-12-01)

- **Q1, state set:** keep SEPARATE states: `TargetNotFound`, `TargetNotSeeded`, `TargetUnreachable`,
  `MirrorFailing`, plus the rest of the enum as proposed (`Placed`, `Pending`, `AnnotationIgnored`).
- **Q2, freshness:** a 5 min heartbeat for `lastMirroredAt`; the portal calls `Placed` stale after 15 min.
- **Q4, usedBy:** `usedBy` counts CompositionDefinitions only in v1; no composition count.
- **Q3, TargetNotSeeded detection (core-provider owner's decision):** discovery on the 404 path (is the
  resource served for that GVR on the spoke). It is proven by an envtest or kind test that distinguishes a
  missing Kind from a missing object. No parsing of `StatusError` messages.
- **Q5, metadata-only watch:** supported, no plumbing prerequisite. See 3.4.
- **Q6, per-instance continuation:** lands FIRST as its own bug-fix PR, before any placement code.
- **Q7, local without annotation:** a local composition without the annotation carries no `placement`.

## 1. Problem

The hub Composition of a remote CD is desired state; the realized state lives on a spoke. Four
situations leave the hub Composition looking the same as a healthy one, or looking stale with no
reason attached.

All paths are under `go/core-provider/internal/controllers/compositionmirror/compositionmirror.go`
unless stated.

1. **No freshness.** `mirrorStatusUp` copies the spoke status onto the hub verbatim (lines 700-731)
   and skips the write when the two are already equal (line 720). So "the mirror ran and found
   nothing new" and "the mirror has not run for an hour" leave the same bytes on the hub. Nothing on
   the object says when the copy last succeeded.
2. **Target not seeded.** `mirrorDown` does a Get on the spoke; any `IsNotFound` goes to the Create
   branch (lines 620-633). If the spoke has no CRD for this Kind, the Get is a 404 and so is the
   Create. The error is returned from `reflectInstances` (line 513) and `Reconcile` returns it wrapped, so
   controller-runtime backs off and logs.
   Nothing is written to the hub Composition. Not verified: the exact `StatusError` shape of a
   missing-resource 404 from the dynamic client (resolved by decision Q3: discovery on the 404 path), which decides how this case is
   told apart from "object absent".
3. **Mirror failing.** An unreachable or forbidden spoke fails `resolveSpoke` or `mirrorDown`
   (lines 497-513) and is likewise only returned. A `mirrorStatusUp` failure is worse: it is logged
   at Debug and swallowed (lines 516-521: "status readback skipped"). The hub status then keeps
   showing the last copy indefinitely, with no marker.
   Related: the first `mirrorDown` error returns out of the whole `reflectInstances` loop (line 513),
   so one bad instance stops the instances after it in that pass. Iteration over `sweepSet` is a map
   range (line 480), so which ones are starved varies per pass.
4. **Annotation ignored.** `Reconcile` returns early for a local CD (lines 149-155), and
   `enqueueCDForComposition` skips local CDs (line 418). A hub Composition of a LOCAL CD carrying
   `krateo.io/target` (`targetAnnotation`, line 66) is never read by anything: the local cdc renders
   it in place and the annotation is silently ignored.

## 2. Evidence on writers: do two writers on `status.conditions` overwrite each other?

**Answer: yes, in both populations, by different mechanisms.** A core-provider condition inside
`status.conditions` would not be stable. That rules out the "just add a condition" option.

### 2.1 Remote CDs: the mirror replaces the whole `status`

`mirrorStatusUp` takes the spoke's `status` map, and on any difference does
`SetNestedMap(cur.Object, status, "status")` then `UpdateStatus` (lines 723-726). That replaces the
entire hub `status` with the spoke's. A condition (or any field) core-provider had added to the hub
status is not in the spoke map, so it is deleted by this write.

Worse, it is an oscillator, not a one-off. The equality guard at line 720 compares the hub `status`
to the spoke `status`; once a core-provider field is on the hub they differ forever, so every 30 s
resync (`requeueInterval`, line 70) the mirror rewrites the hub status and removes it, and the other
writer puts it back. This is the shape in memory "A diff over an oscillating field measures phase".

No cdc runs on the hub for a remote CD: the controller and CRD are deployed to the spoke
(`compositiondefinitions.go:446-456`). So for remote CDs the two writers would be the mirror and
core-provider's placement writer, and the mirror's whole-`status` replace wins on every pass.

### 2.2 Local CDs: the cdc writes conditions with a merge patch, but the array is replaced wholesale

The composition-dynamic-controller (cdc) pins `unstructured-runtime v1.41.0`
(`go/composition-dynamic-controller/go.mod:13`). Two write paths exist:

- **Runtime path, conditions only.** `tools.PatchStatusConditions`
  (`unstructured-runtime@v1.41.0/pkg/tools/tools.go:128`) builds a body
  `{"status":{"conditions":<raw slice read from el>}}` (lines 168-173) and sends it as
  `types.MergePatchType` on the `status` subresource (line 181). So it is a merge patch of the
  `conditions` key, not of `status`: siblings are untouched (the stated purpose, lines 99-110).
  But the doc comment is explicit that "within `conditions` this is still last-writer-wins: JSON merge
  patch replaces arrays wholesale" (lines 119-121). The array it sends is the one the runtime read
  and modified in memory (`SetConditions`), so a condition another writer appended after that read is
  dropped by the patch. A merge patch carries no resourceVersion, so there is no 409 to notice it
  (lines 115-118).
- **Handler path, whole status.** The cdc's handler writes through `updateStatus`
  (`go/composition-dynamic-controller/internal/composition/status_update.go:39`) which calls
  `tools.UpdateStatus` (`unstructured-runtime@v1.41.0/pkg/tools/tools.go:76`): a whole-object PUT to
  the status subresource (line 89), with a resourceVersion precondition. It returns
  `ErrStatusConflict` on a 409 and never retries with its own body (lines 60-75, 91-93).

Consequence for a core-provider condition on a local composition: the runtime's next
`PatchStatusConditions` sends back the conditions array it read, so if that read predates the
core-provider write the condition is wiped (no 409). It would reappear on core-provider's next write.
That is an oscillation between two controllers on one atomic array. The static status schema also
describes `status.writtenBy` as naming the cdc binary that made the last status write
(`statics/status.schema.json:190`), which is consistent with the cdc owning the condition set.

### 2.3 What this means for a dedicated subtree

A merge patch of `{"status":{"placement":{...}}}` leaves `status.conditions` and every other sibling
alone, and the cdc's runtime patch never mentions `placement`. The cdc's handler PUT does carry the
whole `status` it fetched, so `placement` is **echoed back, not ignored**: it is preserved only
because the PUT body contains what the cdc read. That is safe under two conditions, both of which the
design below enforces:

- If core-provider patched `placement` between the cdc's read and its PUT, the PUT carries a stale
  resourceVersion and 409s (`tools.go:76-93`). The cdc requeues without a ReconcileError
  (`status_update.go:23-31`). That costs one extra pass, not a lost write. So placement writes on
  local compositions must be rare (state changes only), or they would add cdc requeues.
- The cdc must not strip the field when it rebuilds status. I found no `status.placement` or
  `placement` reference in the cdc (grep over `go/composition-dynamic-controller`, non-test) but did
  NOT read every status-building path end to end: **not verified** that no cdc path constructs a fresh
  status map and PUTs it. The test plan (section 7) has a guard for this.

## 3. Design (b′): `status.placement`, written only by core-provider

### 3.1 Placement of the field

A dedicated subtree `status.placement`, written only by core-provider, as a **JSON merge patch of
that key on the status subresource** (no resourceVersion, same technique the cdc uses for conditions,
so it never overwrites a sibling and never 409s the writer). It is not a condition.

### 3.2 Fields

| Path | Type | Meaning |
|---|---|---|
| `status.placement.mode` | string, `Local` or `Remote` | Where the CD deploys. Equals the CD's `spec.deploy` mode (`IsRemote`). |
| `status.placement.target` | string | Resolved KubernetesTarget name (annotation, else CD default; `targetOf`, line 539). Empty for a local composition. |
| `status.placement.state` | string enum, see 3.3 | Why it is or is not placed. |
| `status.placement.message` | string, max 512 | Human text for a non-`Placed` state: the redacted error, or the explanation. Empty for `Placed`. |
| `status.placement.lastMirroredAt` | date-time | Last pass in which the spoke status was read successfully and the hub copy was verified current (copied, or already equal). Absent until the first success. |
| `status.placement.observedGeneration` | integer (int64) | `metadata.generation` of the hub Composition the state was computed for. |

`state` enum (closed, schema-declared with `enum`):

- `Placed`: mirrored down, spoke status read back and current.
- `Pending`: remote, not yet mirrored (new object, first pass not done).
- `TargetNotSeeded`: the spoke has no CRD for this Kind.
- `TargetNotFound`: the annotation or CD default names a KubernetesTarget that does not exist.
- `TargetUnreachable`: client for the target cannot be built or the spoke does not answer (timeout,
  network, 5xx, kubeconfig error).
- `MirrorFailing`: the spoke answers but a read or write is refused or fails otherwise (Forbidden,
  conflict that persists, validation error).
- `AnnotationIgnored`: the CD is local and the composition carries `krateo.io/target`. `target`
  carries the annotation value, `mode` is `Local`.

`Local` is not a state: a local composition without the annotation has no `status.placement` at all
(absent means "ordinary local", see 3.6). Writing a placement onto every local composition would add
a write per composition for no information; the portal derives local from the CD
(`status.target.mode`, `types.go:516-519`).

### 3.3 Why these states, and the one I split

The portal's four cases map to `lastMirroredAt` (freshness), `TargetNotSeeded`, `MirrorFailing`,
`AnnotationIgnored`. I added `TargetNotFound` and `TargetUnreachable` because the existing code
already distinguishes them (`resolveSpoke` failing at line 497 versus a spoke operation failing at
line 513) and collapsing them would reproduce the "cannot distinguish two states" defect on a new
surface. Decision Q1 keeps the split.

### 3.4 Who writes it, and when

**Remote CDs: the mirror controller, inside `reflectInstances`.** It already knows per instance the
resolved target, the `mirrorDown` outcome and the `mirrorStatusUp` outcome. Required changes:

1. **Per-instance outcomes.** `reflectInstances` must stop returning on the first `mirrorDown` error
   (line 513). It records the outcome per instance, continues, and returns an aggregate error at the
   end so backoff still applies (and the unreachable-spoke test, `TestReconcile_UnreachableSpokeSurfacesError`,
   keeps its meaning). Without this a failing instance starves the later ones of a placement write,
   and which ones is random.
2. **Classify.** Resolve failure: `NotFound` on the KubernetesTarget or Secret read ->
   `TargetNotFound`; otherwise `TargetUnreachable`. `mirrorDown` or `mirrorStatusUp` failure: a missing
   resource type -> `TargetNotSeeded`; `Forbidden` and the rest -> `MirrorFailing`. A swallowed
   `mirrorStatusUp` error (line 520) becomes `MirrorFailing`, not a Debug line. The `TargetNotSeeded`
   test must use something that separates "Kind not served" from "object absent": Get on a missing
   resource and Get on a missing object are both 404 on the spoke, so on a 404 the classifier asks the
   spoke's discovery for the group-version (error path only, so the happy path pays nothing).
   Decision Q3: discovery, never `StatusError` message parsing. The envtest or kind test in section 7
   must show a missing Kind and a missing object classify differently.
3. **`mirrorStatusUp` must preserve `placement`.** It must set every spoke status key onto `cur`
   instead of replacing the map, or at minimum carry `cur`'s `placement` into the map it writes. And
   the equality guard (line 720) must compare with `placement` removed from both sides; otherwise the
   hub copy differs from the spoke's on every pass and the mirror issues an `UpdateStatus` every 30 s
   per composition (the oscillation of 2.1, now without a competing writer, but a write storm).
   A spoke status can never legitimately contain `placement`: the field is core-provider-owned and the
   mirror strips it from the spoke's map before the copy, so a spoke that somehow carries one cannot
   overwrite the hub's.
4. **Write on change, heartbeat on freshness.** Patch `status.placement` only when `state`, `target`,
   `message`, `mode` or `observedGeneration` differ from what is on the hub, or when `lastMirroredAt`
   is older than the heartbeat (default 5 min, `PLACEMENT_HEARTBEAT`, an option on `Setup`). Not every
   30 s resync. A remote composition has no cdc, so there is no 409 contention; the cost is one merge
   patch per composition per 5 min plus one per state change, and each write is a watch event for
   whatever lists compositions (the portal, snowplow). At 1,000 remote compositions that is about
   3.3 patches/s sustained. This is a calculation, not a measurement; the bench in section 7 should
   confirm. `lastMirroredAt` is therefore stale by up to the heartbeat by construction, which the
   staleness rule in 3.7 accounts for.
5. **Teardown.** Nothing: the hub Compositions are deleted by `reconcileDelete`.

**Local CDs: annotation-ignored, which needs a new watcher.** Today nothing observes local-CD
compositions in core-provider. The mirror's dynamic watch is registered only on remote Kinds
(`ensureWatch`, lines 390-405, called after the remote check at line 149). Options and cost:

- *Recommended:* extend the same controller to register a **metadata-only** watch (annotations are in
  `metadata`) on each LOCAL CD's generated Kind, with a predicate that passes only objects that
  carry `krateo.io/target`, or that carry `status.placement` already (so the annotation's removal
  clears it). The map function (`enqueueCDForComposition`, line 408) already finds the CD. It writes
  `AnnotationIgnored` once, and clears it (a merge patch `{"status":{"placement":null}}`) when the
  annotation goes. The cost is an informer per local Kind in core-provider. A full informer would
  cache every local Composition of every Kind in the process, duplicating what each cdc caches; a
  metadata-only informer keeps only `PartialObjectMetadata`. **Verified (plumbing v1.119.0, the
  version in `go/core-provider/go.mod:15`):** `dynamicwatch.Registry` already supports it.
  `EnsureMetadataWatch` (`kubeutil/dynamicwatch/dynamicwatch.go:64`) registers a source whose informer
  caches `PartialObjectMetadata` (doc comment lines 59-63; `watchObject` builds
  `*metav1.PartialObjectMetadata` at lines 85-91), the map function receives a
  `*metav1.PartialObjectMetadata`, and dedupe is separate from full watches (`WatchingMetadata`,
  line 105; `metadata_test.go:31`). So no plumbing PR is a prerequisite for `AnnotationIgnored`
  detection. Not verified: behaviour of that source against a real apiserver through the manager's
  cache (the plumbing tests use a fake controller); the test plan covers it. Plumbing is maintained
  by authn, so any later change there goes through a PR to authn.
- The write is rare (annotation present, state changed), so the cdc 409 cost in 2.3 is one extra pass
  at most, only on those objects.

### 3.5 The CRD schema

`status.placement` must be in the generated Composition CRD's status schema, or the apiserver prunes
every write (the premise in `statusfields.go:26-39`: "out of the schema, the apiserver prunes the
controller's own write"). The mechanism for baseline fields is already in place:

- Add `placement` to `internal/tools/crd/generation/statics/status.schema.json` (embedded at
  `generation.go:57`) as an `object` with the six properties above, `state` as a string `enum`,
  `lastMirroredAt` as `format: date-time`.
- Add `"placement": {}` to `reservedStatusFields` (`statusfields.go:40`), so a blueprint's
  `statusDataTemplate` `forPath` cannot collide with it (`ValidateStatusFields`, line 96).
  `TestBaselineStatusWritesAreAllReserved` asserts the two lists agree and will fail if only one is
  edited.

Both the hub and the spoke CRD carry it (the spoke never writes it). `InjectStatusFields` itself
(`statusfields.go:125`) only injects blueprint-declared fields; the baseline comes from the static
schema, so no new injection code is needed.

### 3.6 Older CRDs

A CRD generated before this change lacks `placement`, so the first patch is pruned silently (no
error from the apiserver; the field is just absent). The correction is the existing drift check:
`Observe` compares the served CRD's status to today's render with `StatusEqual`
(`compositiondefinitions.go:1276`) and, when it differs, routes the CD to Update, which rewrites the
CRD. So the schema reaches an old CRD on the CD's next reconcile after core-provider upgrades. Until
then the writer should not report success: after the patch it reads back `status.placement` from the
response; if the response lacks it, it logs once per Kind and does not heartbeat-retry every 30 s.
(The portal sees `placement` absent, which it already treats as "no information", section 5.)
Not verified: how many seconds a CD takes to reach that reconcile after an upgrade, which depends on
its poll interval.

### 3.7 Staleness, as the portal reads it

A portal decides in this order:

1. `placement` absent: treat as unknown for a remote composition (older CRD, or first pass pending);
   local, if the CD is local.
2. `state != Placed`: show the state and `message`; freshness is not the question.
3. `state == Placed`: stale when `now - lastMirroredAt > 3 * heartbeat` (15 min at the default).
   The heartbeat is the maximum the writer lets `lastMirroredAt` lag (3.4 item 4), and three
   heartbeats tolerate two missed writes and clock skew.
4. Separately, the KubernetesTarget is `Down` (`status.connectionStatus`, `types.go:401-403`, probed
   every 2 m or 30 s when down, `kubernetestargets.go`): show "spoke unreachable" immediately; do not
   wait for the 15 minutes. Target down is the leading indicator, stale `lastMirroredAt` the trailing
   one, and they differ when the probe and the mirror disagree (probe passes against discovery while
   the Kind's mirror is refused).

`observedGeneration != metadata.generation` on the Composition means the state describes an earlier
spec: show it as "reconciling", not as a fault.

## 4. Design (c): `status.usedBy` on KubernetesTarget

### 4.1 Fields

| Path | Type | Meaning |
|---|---|---|
| `status.usedBy.definitionCount` | integer | Number of CDs in this namespace whose `spec.deploy.targetRef.name` equals this target. |
| `status.usedBy.definitions` | list of `{name: string}` | Those CDs, sorted by name, capped at 100. A KubernetesTarget is namespaced and a `targetRef` resolves in the referencing object's own namespace (`types.go:125-128`), so the namespace is implied. |
| `status.usedBy.truncated` | boolean | True when the list was capped; `definitionCount` stays exact. |
| `status.usedBy.observedAt` | date-time | When the set was computed. |

### 4.2 Who computes it, and the cost

The `kubernetestargets` controller, in the same reconcile that already runs and already does the single
`Status().Update` in both the healthy and down branches (`kubernetestargets.go:93,105`). It lists CDs
from the manager's cached client (a CompositionDefinition informer exists already; `Setup` uses
`mgr.GetClient()`), filters in memory by namespace and `targetRef.name`, and sets `status.usedBy` before
either branch writes. That is one cached list per probe, no API call, and no second writer on the
target's status, so no clobber between a computing controller and the probe's whole-status update
(`Status().Update`, lines 93 and 105, replaces `status`, which would erase a field a second writer
set).

### 4.3 Watch triggers

`For(&KubernetesTarget{})` (line 52) only re-triggers on target changes and the 2 m poll. usedBy has to
refresh when a CD is created, deleted, or changes its `targetRef`. Add `Watches(&CompositionDefinition{},
...)` with a map function returning the target named by the CD, and on an update the **old** target as
well as the new (a retarget must drop the count on the old one). controller-runtime's update handler
receives both objects; the map function runs for each. Without the old-target half, a retargeted CD
stays counted until the next poll (2 m), which is an acceptable fallback but wrong for the first two
minutes.

### 4.4 Count compositions? Trade-off and recommendation

| | CDs only (+ per-CD list) | Plus a composition count |
|---|---|---|
| Cost | one cached list; no spoke or Kind listing | needs a count of hub Compositions per Kind per target. The kubernetestargets controller would List each remote Kind (a metadata list per remote CD per target per poll); or the mirror, which already groups instances per target per CD (`reflectInstances`, lines 468-490), publishes counts. |
| Writers | one (the kubernetestargets controller) | two on one `status`, unless the mirror writes into a different object, and the target's `Status().Update` replaces the whole status |
| Truth | exact, from the CD spec | an annotation-resolved count, as stale as the last pass; a failing mirror reports 0 for a target it could not reach, which looks like "unused" |
| Use | "can I delete this target?" mostly answered | answers "how loaded is it" |

**Recommendation: CDs only, in v1.** The decisive reasons are the single writer and the "0 means
unused" trap: a count derived from a pass that failed to reach the spoke is indistinguishable from a
true zero (the portal would offer to delete a target that has live compositions). The portal can show
compositions per target itself, because it already lists hub Compositions and reads `krateo.io/target`
and `status.placement.target`; that read is exact and current. If a count is wanted later, add
`status.usedBy.compositions` as an **optional pointer**, absent when not counted, never 0 for
unknown, and compute it in the kubernetestargets controller (still one writer). That is Open
question 4.

A resolved composition count would also be wrong for local compositions carrying the annotation
(`AnnotationIgnored`): those do not run on the target. Any later count must use `placement.state`
rather than the annotation.

## 5. Consumer contract

Exact names the portal reads. Shipping version: **2.13.155 or later (to be confirmed at tag)**; confirm
by fetching the pullable artifact, not by the tag alone.

| Object | Path | Type | Notes |
|---|---|---|---|
| hub Composition | `status.placement.mode` | string `Local`/`Remote` | |
| hub Composition | `status.placement.target` | string | resolved KubernetesTarget; the annotation value for `AnnotationIgnored` |
| hub Composition | `status.placement.state` | string enum | `Placed`, `Pending`, `TargetNotSeeded`, `TargetNotFound`, `TargetUnreachable`, `MirrorFailing`, `AnnotationIgnored` |
| hub Composition | `status.placement.message` | string | empty for `Placed` |
| hub Composition | `status.placement.lastMirroredAt` | date-time | stale after 15 min when `Placed` |
| hub Composition | `status.placement.observedGeneration` | int64 | |
| KubernetesTarget | `status.usedBy.definitionCount` | integer | |
| KubernetesTarget | `status.usedBy.definitions[].name` | string | capped at 100 |
| KubernetesTarget | `status.usedBy.truncated` | boolean | |
| KubernetesTarget | `status.usedBy.observedAt` | date-time | |

- Hub Composition (every generated Kind, `status` subresource):
  - `status.placement.mode`, `status.placement.target`, `status.placement.state`,
    `status.placement.message`, `status.placement.lastMirroredAt`, `status.placement.observedGeneration`.
  - `state` values, closed set: `Placed`, `Pending`, `TargetNotSeeded`, `TargetNotFound`,
    `TargetUnreachable`, `MirrorFailing`, `AnnotationIgnored`. Treat an unrecognised value as "unknown",
    not as healthy; the set is closed in this version and a new value will be announced before it ships.
  - Absent `status.placement`: remote composition: unknown (not "fine"); local composition: ordinary
    local.
- KubernetesTarget: `status.usedBy.definitionCount`, `status.usedBy.definitions[].name`,
  `status.usedBy.truncated`, `status.usedBy.observedAt`.
- Not contracted: `status.usedBy.compositions` (absent in v1).
- Staleness rule: 3.7. Heartbeat 5 min, so `lastMirroredAt` is current only to within 5 min.
- Not conditions: nothing here adds a condition type or a `Ready` reason, so `docs/ready-reasons.md`
  and `cd-ready-reasons.md` do not change. If `state` is later projected into a condition, installer
  and frontend must be told first (they refuse unrecognised `Unknown` Ready reasons by design).

## 6. Rejected alternatives

1. **A `Placed`/`MirrorHealthy` condition in `status.conditions`.** Rejected: section 2. For remote
   CDs the mirror replaces `status` wholesale every pass (`compositionmirror.go:723-726`); for local CDs
   the cdc's `PatchStatusConditions` replaces the whole array (`tools.go:119-121,168-181`) from a
   read that can predate our write. Both are last-writer-wins oscillators.
2. **Annotations on the Composition** (`krateo.io/placement-state`). Rejected: metadata is the
   user's and the author's, and `krateo.io/target` is already an input there; mixing an observed
   output into the same map invites a user edit or a GitOps tool to overwrite or prune it. A
   metadata write is also a main-resource update, not a status write, so it can conflict with
   the user's own updates and with the cdc's `tools.Update`. Status is the home for observed state.
   (An annotation would survive where an undeclared status field is pruned, which makes it
   tempting, and is also why a missing schema would then go unnoticed.)
3. **Make the mirror write status keys individually into `status`** (e.g. `status.mirrorState`). Rejected:
   a top-level key is still inside the whole-status replace and the equality guard; it needs the same
   preservation and equality changes as `placement`, and loses the namespace of a subtree (a blueprint
   `forPath` could collide; `reservedStatusFields` reserves one name, not a family).
4. **Merge the placement into the mirrored spoke status on the spoke** (the spoke cdc writes it, the mirror
   copies it up). Rejected: the spoke cannot know about the hub's target resolution, the annotation on a
   local CD, or a failing mirror (the spoke is by definition unreachable then).
5. **A separate `CompositionPlacement` CRD.** Rejected: one object per composition doubles the object
   count and the watch surface, and the portal has to join. The status subtree is read with the object
   the portal already lists.
6. **An admission warning for annotation-ignored.** Rejected as the only mechanism: it is an
   admission-time warning that is gone after the response, so a composition annotated before the policy
   existed, or edited by a client that discards warnings, stays silent. It is a reasonable complement
   (not part of this note).
7. **A used-by count written by the mirror into the KubernetesTarget status.** Rejected: a second
   writer on a `Status().Update` that replaces the whole status (`kubernetestargets.go:93,105`).
8. **Counting compositions in `usedBy` in v1.** Rejected in 4.4.
9. **Write `placement` on every pass (no change detection).** Rejected: a status write per composition
   per 30 s for no change, and on local compositions each write is a potential cdc 409.

## 7. Test plan

Unit (compositionmirror, fakes as in `compositionmirror_test.go`):

- `placement` survives `mirrorStatusUp`: hub has `placement`, spoke status differs; after the copy the
  hub keeps `placement` and gains the spoke keys.
- No write when only `placement` differs from the spoke map (the guard at line 720 ignores it): assert
  zero `UpdateStatus` calls on a second pass. Mutate the guard to compare including `placement` and
  require this test to fail (the mutant would otherwise survive, as with #232).
- A spoke status that contains a `placement` key does not overwrite the hub's.
- Classification table: target missing -> `TargetNotFound`; resolve error -> `TargetUnreachable`;
  Kind not served -> `TargetNotSeeded`; Forbidden -> `MirrorFailing`; swallowed readback error ->
  `MirrorFailing` (assert it is no longer Debug-only). Include the **absent object versus absent Kind**
  pair, both 404, and require different states: the control that proves the instrument tells them apart.
- Per-instance continuation: one failing instance, two healthy ones in the same target; all three get a
  placement and the pass still returns an error.
- Heartbeat: unchanged state inside the heartbeat sends no patch; past it sends one and moves
  `lastMirroredAt`.
- Local CD with the annotation -> `AnnotationIgnored`; removing the annotation clears it; local
  without the annotation writes nothing (count the writes).
- `usedBy`: create, delete, retarget a CD (old target drops, new target gains), cap at 100 with
  `truncated`, and that the down branch also carries `usedBy`.

Schema:

- `TestBaselineStatusWritesAreAllReserved` extended by `placement` in both lists. A test that applies
  the generated CRD to envtest/kind and patches `status.placement` and reads it back, so a prune is
  caught by the effect, not by the schema text.
- Old-CRD upgrade: serve a CRD without `placement`, patch it (field absent in the response),
  reconcile the CD, patch again (present).

Interaction with the cdc (the guard for the unverified half of 2.3), in the cdc module:

- A composition with `status.placement` set goes through every cdc status-write path (Observe,
  Create, Update, delete, the pending-helm and install-failing paths named in `status_update.go`
  callers); after each, `status.placement` is byte-equal. Run on the unfixed code first: it should
  pass, which demonstrates the echo in 2.3 holds; a path that fails it is a defect to fix before
  merge.
- A conflicting `placement` patch between the cdc's read and PUT yields `ErrStatusConflict` and a
  requeue, not a lost `placement` (use the fake dynamic client's reactor).

Real-apiserver tests (envtest or kind):

- A missing Kind and a missing object on the spoke classify as `TargetNotSeeded` and as a normal
  create respectively, via discovery on the 404 path.
- A metadata-only watch on a local Kind fires for a composition annotated `krateo.io/target`, and
  `AnnotationIgnored` is written then cleared when the annotation is removed.

Ordering: the per-instance continuation in `reflectInstances` (3.4 item 1) ships first as its own
bug-fix PR; the placement tests above assume it.

Bench (not run): N remote compositions on kind, measure patch rate with the 5 min heartbeat and
confirm the calculation in 3.4.

## 8. Open questions

All seven questions of the proposal were decided on 2026-12-01 (see "Decisions" at the top). The one
residual item is verification, not a decision: the metadata-only source of `dynamicwatch.Registry` has
only been exercised against a fake controller in plumbing's own tests (3.4); the test plan below
includes a run against a real apiserver.
