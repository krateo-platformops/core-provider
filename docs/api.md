---
type: API
title: core-provider — API
description: The contract — the CompositionDefinition and KubernetesTarget CRDs, the generated composition CRDs, the chart-inspector HTTP API, and the metrics endpoint.
resource: compositiondefinitions.core.krateo.io
tags: [crd, compositiondefinition, kubernetestarget, chart-inspector]
timestamp: 2026-08-07T00:00:00Z
---

# API

Source of truth:
[`go/core-provider/apis/compositiondefinitions/v1alpha1/types.go`](../go/core-provider/apis/compositiondefinitions/v1alpha1/types.go);
generated manifests in [`go/core-provider/crds/`](../go/core-provider/crds)
(drift-gated in PR CI). Both CRDs are **namespaced**, group `core.krateo.io`,
version `v1alpha1`.

## `CompositionDefinition`

The input: "serve this chart as a Kubernetes API".

### `spec`

| Field | Type | Meaning |
|---|---|---|
| `chart.url` | string (required) | OCI ref, repo URL or direct tgz URL. |
| `chart.version` | string (max 64 chars) | The chart version to fetch, such as `1.2.3`. **Empty means the newest stable version**: for an OCI chart the highest stable version tag in the registry, for a Helm repository the highest stable version in the repository's index (pre-releases such as `-rc1` are skipped); the definition then follows new releases by itself, and `upgradePolicy` decides what happens to its compositions. For a Helm repository it may also be a range such as `1.x`. Ignored for a `.tgz` archive. Once set it cannot be removed. The served CRD version is not taken from this field but from the `version` in the fetched chart's own `Chart.yaml`, as `v<dots-as-dashes>` (`2.0.0` is served as `v2-0-0`). |
| `chart.repo` | string (max 256 chars) | The chart's name inside a Helm repository; required when `url` is a Helm repository address. For an OCI chart it is appended to the `url` path. Ignored for a `.tgz` archive. |
| `chart.credentials` | `{username, passwordRef{namespace,name,key}}` **or** `{pullSecretRef{namespace,name}}` | Private-repo credentials; the referenced Secret is watched — rotation re-reconciles. `secretReferences.namespace` and `secretReferences.server` ([configuration.md](configuration.md)) limit which Secrets may be named. The two forms are mutually exclusive in one definition (refused at admission); different definitions may use different forms. |
| `chart.credentials.pullSecretRef` | `{namespace,name}` | The credential is read from a `kubernetes.io/dockerconfigjson` Secret (the cluster's image pull secret). Matching is by **exact registry host** of `chart.url` (`oci://HOST/...`, `https://HOST/...`) against the `auths` keys, after a key's scheme and trailing slash are dropped: no wildcard, suffix, default entry or docker.io alias. A key **with a path** (`ghcr.io/org`) does not match, so a path-scoped credential is never widened to the host; to separate repositories on one host use `username` + `passwordRef`. Entry shapes: `auth`, or `username` + `password`; an `identitytoken`/`registrytoken` entry is refused by name (the chart getter takes basic credentials only). Only `oci://` and `https://` (never `http://`), and `insecureSkipVerifyTLS` must be false. A Secret in the definition's own namespace works; in another namespace only if it carries `core.krateo.io/chart-credential-allowed-namespaces: "<ns>[,<ns>...]"` naming the definition's namespace (no wildcard), and not at all with `secretReferences.namespace: "on"`. Errors name the host, the Secret and the `auths` keys, never a value. For a remote definition the Secret is copied to the target holding **only the `auths` entry that serves the chart's registry** (other registries' credentials do not travel), one `projected-for.krateo.io/<hash>` label per definition, and removed with its last user, or when the opt-in is revoked. The controller's read grant (Role/RoleBinding) on a pull Secret in another namespace is created only after that Secret opts in. A credentialed Helm **repository** (https) pull never sends its credential to a chart download on another origin (scheme+host+port): that is plumbing's getter's rule (plumbing#254, Helm `--pass-credentials` semantics), which core-provider, the cdc and chart-inspector take by pinning the plumbing release that carries it. It applies to `username`/`passwordRef` as well. |
| `chart.digest` | string (`sha256:<64 hex>`) | Optional. Pins the chart to one OCI manifest; valid only with an `oci://` `chart.url` (the CRD refuses it on any other URL). `chart.version` stays the chart's declared version. Adding, changing or removing it is allowed: whether a definition must carry one is the approval policy's decision, not the CRD's. With it set, every fetch of the chart (core-provider, the composition controller, chart-inspector) is by digest and never by tag: the manifest must hash to the digest and the chart layer to its descriptor, and a fetch that cannot be made that way is refused, never read by version. `ChartDigestMismatch` is the registry returning something the digest does not name; `ChartVersionMismatch` is the digest naming a chart whose `Chart.yaml` version is not `chart.version`. The definition is Available only when the controller that renders its compositions has announced, on its ownership Lease (`core.krateo.io/cdc-image`, `cdc-build`, `cdc-capabilities` containing `chart-digest`), that the image its Deployment runs enforces the pin; otherwise core-provider STOPS that version's controller (holds it at 0 replicas, recorded on the Deployment for the image it runs) and the definition reads `ChartDigestNotEnforceable`, once the rollout has completed and a 3 minute grace has passed (Creating, with the controller running, until then). The hold ends when the Deployment's template carries another image (the next rollout starts normally and is judged on its own) or the pin is removed. A controller scaled to zero by scale-to-zero keeps its state and is not judged; scale-to-zero never wakes a held controller. A definition with a digest never runs in a pool: the pin takes it to a dedicated controller, because stopping a pool Deployment would stop its other members. A definition that shares another definition's controller is never stopped for the pin: pinned differently from its owner, or pinned under an unpinned owner, it reads `ChartDigestNotEnforceable` naming the owner and what the shared controller enforces; equal pins inherit the owner's verdict; an unpinned follower is unaffected. |
| `chart.insecureSkipVerifyTLS` | bool | Skip TLS verification on fetch. |
| `deploy.targetRef.name` | string | A `KubernetesTarget` in this object's OWN namespace; set = deploy the generated CRD + CDC + RBAC onto that spoke. Omitted = local. |
| `apiRef.{name,namespace}` | strings | A snowplow `RESTAction` resolved each reconcile (under the CDC's own authn identity); result exposed to the projection as `.api`. |
| `apiRef.extras` | free-form JSON | Static values merged into the RESTAction's jq root; per-instance context (`compositionId`, …) merges over them, request-wins. |
| `statusDataTemplate[]` | `{forPath, expression, type?, schema?, preserveUnknownFields?}` | Projected status fields: `${ jq }` over `self`/`spec`/`status`/`helm`/`api`, written under `.status` at `forPath`. `type` XOR `schema` XOR `preserveUnknownFields`; validated at reconcile (reserved baseline keys rejected). |
| `upgradePolicy` | `Automatic` \| `Manual` \| `Paused` | What happens to this definition's existing compositions when the definition moves to a new chart version. `Automatic` (default) migrates all of them. `Manual` keeps them on their version until the annotation `krateo.io/upgrade-to-version` is set **on the CompositionDefinition itself** (not on a composition) to the new served version, written like `v2-0-0` for chart `2.0.0` (`2.0.0` does not match); that migrates **all** of the definition's compositions at once, and the next chart version needs a new value. `Paused` never migrates them. A composition that stays on its version is still looked after in full, changes to its values included, also after the definition went back to an older chart version (before 2.13.187 such changes were held back, #1029). So change values that are meant for the new version after the approval, not before: until then they are applied with the old chart. Two limits: if the definition's current chart refuses the values of a composition that is held, none of its changes is applied and its drift is not repaired, because the permissions are derived from the current chart; and on a remote target changes are still held back, because the target's copy of the definition does not carry the policy. Registering a new version through another definition does not move this definition's compositions. Under every policy, writing a composition through another served `apiVersion` re-stamps its version label, and that label decides which controller handles it. So one composition can be moved ahead of the others: `kubectl patch <plural>.v2-0-0.composition.krateo.io <name> --type merge -p '{"metadata":{"labels":{"krateo.io/composition-version":"v2-0-0"}}}'`. Both have to name the same version. A later write through the old version's address moves it back. The exception is a composition that core-provider has moved (`Automatic`, or `Manual` with the approval): a write through a version it was moved away from keeps the label, unless the write sets the label too (#1125). **While two versions are served, name the version in every command**: `kubectl annotate <plural>.v2-0-0.composition.krateo.io <name> ...`. A command that names none goes through the version that comes first in alphabetical order, usually the older one, and the fields only the newer version has are lost from the composition, whatever the label says. |
| `controller.{workers,resyncInterval}` | int / duration | Per-Kind CDC tuning; overrides the chart-global `cdc.workers`/`cdc.resyncInterval` without restarting other controllers. |
| `controller.scaleToZero` | bool | Run this Kind's controller at 0 replicas while it has no instances, and wake it on the first one (#393). Off when unset. **Local definitions only:** set together with a remote `deploy.targetRef` it is rejected at admission (remote is #442). A controller **shared** by several definitions of the same Kind and version scales to zero only when every one of them opts in. Costs one metadata-only watch on the Kind's instances. |
| `controller.scaleToZeroHoldDown` | duration (default `10m`) | How long the Kind must have no instances before its controller goes to 0, counted from the first time core-provider sees it empty, so a delete followed by a re-create doesn't bounce it. |
| `controller.pool` | string (DNS-1123 label) | The shared controller pool this Kind's controller runs in (`cdc-pool-<pool>`), instead of a Deployment of its own. Local definitions only, and not with `scaleToZero`. Absent: a dedicated controller. Ignored while `chart.digest` is set: a pinned definition always runs a dedicated controller (a stopped pool Deployment would stop its other members), and returns to the pool when the pin is removed. See [the pool design](design/cdc-pooling.md). |
| `controller.profile` | string (DNS-1123 name) | A cluster-scoped [`ControllerProfile`](#controllerprofile) whose helm timeout and max history, `GOMEMLIMIT` and resync interval this Kind's controller takes (#901). Optional and additive. A field set on the definition (`controller.resyncInterval`) beats the profile, which beats the chart's value. A profile that does not exist or is invalid does not roll the controller: it keeps its last settings, and `ControllerProfileResolved` says why. |

### `status`

Conditioned status plus: `apiVersion`/`kind`/`resource` last applied — **the GVK a
blueprint must pin, see below** — `managed.versionInfo[]` (served CRD versions and
their CDC digests), `packageUrl`, `digest` (the FNV idempotency digest —
[overview](./overview.md)), and `target`
(`mode` Local/Remote, `connectionStatus` Healthy/Down, target k8s `version`,
kubeconfig Secret `resourceVersion`), and `controller` (below). A definition with an `apiRef` also carries
`ApiRefRBACComplete`: `True/ReadSetResolved`, or `False` with one of the reasons below.
Partial RBAC is never written. While it is `False` the definition makes no progress, so a
version bump is held too; the running controller and its compositions are untouched. It
clears by itself once the read-set resolves.

**Where the apiRef reads are granted (#691).** A read the RESTAction declares in a namespace the
composition's extras decide (`compositionNamespace` and the other two composition keys) is a Role and
RoleBinding in THAT namespace, one pair per namespace holding a composition whose reads land there; it
is added when a composition appears and removed when the last one leaves. Cluster-scoped reads stay in the
definition's ClusterRole. A read whose namespace comes from a prior stage's output cannot be placed
before the RESTAction runs, so it stays cluster-wide, and is named in `status.apiRefRBAC.clusterWide`
(`group`, `resource`, `verb`) with the condition `True/ClusterWideRows`; `status.apiRefRBAC.namespaces`
lists the namespaces with a Role. When snowplow cannot be asked, `ApiRefRBACComplete` is
`Unknown/RolesNotDetermined` and no Role is changed; a request snowplow refuses as too large (431) is
`False/ExtrasTooLarge`. A remote definition keeps the single ClusterRole.

`status.apiRefRBAC` is `namespaces` (complete, not capped), `clusterWide` (complete, not capped),
`unresolvedCompositions [{namespace, name, reason}]` (sorted by namespace/name, at most 20) and
`unresolvedDropped` (an integer, always present with `apiRefRBAC`: how many more refused compositions
exist beyond the listed ones, 0 when the list is complete, so the list and the count add up to the
total). The `ExtrasTooLarge` condition message names the same compositions in the same order and ends
with `+N more` when `unresolvedDropped` is N.

A RESTAction stage snowplow (1.12.81 or later) could not enumerate answers `422` with the rows of the other
stages: those rows are granted, but the Roles and the ClusterRole are only added to, never narrowed or pruned,
while any stage is unresolved. `status.apiRefRBAC.unresolvedStages [{stage, reason}]` (sorted, at most 20) and
`unresolvedStagesDropped` (always present with `apiRefRBAC`, as `unresolvedDropped` is) name each one by
snowplow's stable `reason` token, and the condition is `False/StageUnresolvable` naming the same stages by token,
never snowplow's prose. The next pass that gets a `200` converges and prunes. A `422` whose only reason is
`discoveryFailed` (the one retryable token) says nothing about the stage: it is `Unknown/RolesNotDetermined`, nothing
is written or deleted, and the pass is retried. An older snowplow answers a prose `422`: nothing is written.

**`status.controller` names the Deployment that runs this definition's controller (#580). Read it;
do not derive `<resource>-<version>-controller`.** A Kind in a pool (`spec.controller.pool`) has no
such Deployment: its controller runs in `cdc-pool-<pool>`.

```
status.controller.mode         Dedicated | Pool
status.controller.namespace    krateo-system        # on the cluster status.target names
status.controller.deployment   pages-v1-0-0-controller | cdc-pool-pages
status.controller.pool         pages                # mode Pool only
```

A follower (another definition owns its Kind×version) names its owner's controller, which is the one
reconciling its instances. It is recorded when the definition's deployment is observed up to date, so
it describes what is deployed, not what the spec is moving to. `Ready` and `ControllerActive` below
are read from this same Deployment.

**`status.owner` names the definition a follower defers to (#616).** Read it to link a follower to its
owner; do not parse the owner out of a condition message.

```
status.owner.namespace   krateo-system
status.owner.name        widget-a
```

Set only on a **follower**: another definition targets the same Kind and version, generated its CRD
and runs the controller that reconciles this definition's instances. **Absent** on the owner itself
and on a definition with no follower relation, and **cleared** when a follower becomes the owner (for
example, when the owner is deleted). Recorded each time the definition is observed, from the same
election that names the owner in `ValuesSchemaAuthored`, `Available` and `Ready` messages.

<a id="observedgeneration"></a>
**`status.observedGeneration` is the generation the `Ready` beside it was determined from (#644).** A
`Ready` kept from an earlier spec never advances it. Compare it with `metadata.generation`:

| | Meaning |
|---|---|
| lower than `metadata.generation` | `Ready` is about an **earlier** spec. The definition has not been reconciled since the spec changed, or the pass failed before it could determine `Ready` (`Unknown`/`NotObserved`), or it is paused, or its update is withheld by `krateo.io/management-policy`, or an update is in progress (a new version waiting out a prune grace, an `Update` that fails, controller resources just applied). It does not say which, nor that anything is broken |
| equal, `Ready=True` | the spec is applied: `status.apiVersion` is the version its chart yields, and `Ready` is that version's controller |
| equal, `Ready=False` | this spec was judged and is not served yet, or is refused: the reason is about **this** spec. `status.apiVersion` may still name the version before |
| absent | **nothing**: the writer does not report it (an older core-provider, or an older `core-provider-crds` chart, which prunes it), or no pass has determined `Ready` yet. Absent is not "behind": in jq `null < 2` is true, so test for it first |

```
kubectl get compositiondefinition -A -o json | jq -r '.items[]
  | select(.metadata.deletionTimestamp == null and .status.observedGeneration != null
           and .status.observedGeneration < .metadata.generation)
  | "\(.metadata.namespace)/\(.metadata.name) \(.status.observedGeneration) < \(.metadata.generation)"'
```

What it does not say. It moves only with the **spec**: an unchanged definition reads equal while
core-provider is down, an annotation (`krateo.io/upgrade-to-version`, `krateo.io/values-schema`,
`krateo.io/management-policy`) moves no generation, and neither does a new core-provider that has not
reconciled the definition yet. The conditions other than `Ready` are guaranteed to be about this spec
only beside `Ready=True`. A deletion moves `metadata.generation` by itself and the field stays where it
was, so ignore it while `deletionTimestamp` is set. `kubectl get -o wide` shows both numbers
(`GENERATION`, `OBSERVED`). `kubectl wait` reads it: see
[gotchas](./internals/gotchas.md#kubectl-wait-on-a-definition-waits-for-its-current-spec).

**`status.chartFetch` is a run of retryable chart-fetch failures the definition is holding its `Ready`
through (#773).** `firstFailureAt` and `consecutiveFailures`. A timeout, a connection reset or refused, a
DNS temporary failure or a registry 5xx/429 leaves a reconciled definition's `Ready` as it was and is
retried within 15 s; at the third failure in a row, or 2 minutes after the first, `Ready` goes
`False/Unavailable` (transient). A 401, 403, 404, an invalid chart or any unclassified error is
`False/ChartUnreadable` (a failure) at once. Absent means no run is in progress.

**`status.controllerAvailability` is the run of passes that found the controller unavailable after a
completed rollout.** `firstAt` and `count` (capped at 3). `Ready` is `False/Unavailable` (transient) for
the first passes and `False/ControllerNotRunning` (a failure) once the run holds 3 consecutive passes
AND 2 minutes have gone by since the first. Kept on status, so a restart does not restart the count;
absent whenever the Deployment is available, rolling out or gave up (`False/ControllerRolloutFailed`).

<a id="migratedvaluesvalid"></a>
**`MigratedValuesValid` says whether every instance on the served version still satisfies that
version's schema after a version migration (#614).** A migration rewrites only an instance's
version label, and the apiserver ratchets validation on update, so an instance can move onto a
version whose schema refuses a value it already holds (a field whose kind changed). core-provider
judges each instance in process as an **update that keeps its values, without ratcheting**: the
served version's schema (read from the live CRD) and its `x-kubernetes-validations` rules are
evaluated with `self` and `oldSelf` both the instance, so a create-only transition rule (`oldSelf.hasValue() || ...`)
passes as it would on a real write. Admission policies and webhooks are not consulted: they are not a
property of the version's schema.

| Status / reason | Meaning |
|---|---|
| absent | no migration has moved an instance since this was introduced |
| `True` / `AllValid` | every instance passed after the last migration; nothing reopens it until the next one |
| `False` / `ValuesRefusedByNewVersion` | the message names up to 10 instances (`ns/name (spec.field, ...)`); a write that changes those fields is refused until they satisfy the new schema |
| `Unknown` / `ValidationIncomplete` | none refused, but some could not be judged (the CRD could not be read or is not structural, a rule does not compile, or the CEL cost budget ran out) |

It runs after an Update pass that migrated at least one instance, and on every Observe while it is
`False` or `Unknown`, so it clears once the values are fixed or the instances are gone. **It never
changes `Ready`** and never blocks or undoes the migration. A `Warning` Event
`MigratedValuesRefused` fires once per new finding.

**`status.migratedValues` is the same finding as data (#623).** Read it instead of parsing the
message: it is built from the same check, in the same call, and names the same instances and fields
in the same order.

```
status.migratedValues.version          v2-0-0     # the served version checked
status.migratedValues.refusedCount     12         # uncapped
status.migratedValues.uncheckedCount   0          # uncapped
status.migratedValues.refused          [{namespace, name, fields: [spec.a, ...], fieldCount}]
status.migratedValues.unchecked        [{namespace, name}]
```

Both lists hold at most 10 instances and `fields` at most 5 entries, the same caps as the message. A
count larger than its list (`refusedCount > len(refused)`, `fieldCount > len(fields)`) means the cap
hid the rest. To tell a composition whether it is affected, look up its own `namespace`/`name` in
`refused`; beyond the cap, fall back to the counts. The field is **absent** while the condition is
absent and when the instance list itself could not be read (the condition is `Unknown` and says why),
and it is **cleared** when the condition becomes `True`.

**`ControllerActive`** (every local definition, #393) says whether anything is reconciling this
Kind right now, so a gate branches on a condition rather than matching a reason string. Its
reasons are shared verbatim with oasgen-provider (plumbing's `conditions` package). Messages carry
no counts, so the condition changes only when the state does:

| Controller | `Ready` | `ControllerActive` |
|---|---|---|
| running | `True/Available` | `True/Running` |
| waking up, opted into `scaleToZero` | `False/Creating`; `False/ControllerNotRunning` when it has no available pod for more than 2 minutes and 3 passes | `True/Running` |
| at 0, opted into `scaleToZero` | `True/ScaledToZero` "idle: no instances since <t>; wakes on the first" | `False/ScaledToZero` |
| at 0, opted into `scaleToZero`, and compositions wait because it can't be started | `False/Creating`, then `False/ControllerNotRunning` as above | `False/Unavailable` |
| at 0, **not** opted in (e.g. a manual `kubectl scale`) | `False/ScaledToZeroUndeclared`: nothing reconciles the Kind | `False/Unavailable` |
| Deployment unreadable | unchanged | `Unknown/NotObserved` |

A follower definition (one sharing another's controller) keeps its own Ready and reports
`ControllerActive` for the shared controller. While a controller is at 0 its instances get no
status at all: the wake is the definition's `ControllerActive` going `False` → `True`. Waking
takes the scale patch (measured ~120ms after the instance is created, on envtest) plus pod
scheduling and start. `status.scaleToZero` records the last decision: `lastSeen` (only while the
Kind is empty), `replicas`, `reason` (`Active`, `IdleHoldDown`, `Idle`, `Unknown`) `heldBy`
(sharing definitions that have not opted in) and `waitingSince`.

**`status.scaleToZero.waitingSince`** (#1064) is the time since when compositions have waited for a controller
that has no available pod. It is there for some seconds while a controller wakes up. It keeps its value while
the waiting lasts, also across a restart of core-provider, and goes away when a pod is available, when no
composition is left, or when the definition opts out. An alert can use one rule for every definition: the
field is older than some minutes. While a controller rests, core-provider also looks every 5 minutes
whether there is a composition, so a creation it wasn't told about waits for 5 minutes at most.

**`status.servedVersionsPendingPrune`** (#454) lists the served versions of the Kind's CRD that
have become prune-eligible (no definition references them, no instance carries their label, no
stored helm revision names them), each with `eligibleSince`. A version is removed from the CRD only
after it has stayed eligible for **5 minutes**, each version on its own clock. A chart that renders
against the CRDs (the installer umbrella lists them, then `lookup`s each served version) therefore
never looks up a version pruned mid-render: before this, a prune landing in that gap failed the
whole render, and through chart-inspector's same render left `RBACComplete` unevaluated. While a
version waits, the definition stays up to date; it is pruned on the first reconcile after its
window. A definition that changes its chart version again within that time gets the new version only
afterwards. Its `Ready` stays `True/Available`, since the current version keeps serving, and the message
names the version it waits for (#1068). The window is 4x the slowest Installer reconcile pass measured on a live cluster (74.5s).

A **Role or RoleBinding that belongs to a composition** names its version in the `ownerReference` (#1052).
Right before a version is removed, core-provider changes the `apiVersion` of such a reference to a version
that stays, and nothing else in the object. It does so only when the composition exists with the reference's
UID. Any other reference is left as it is and holds the version, and `status.servedVersionsHeld` names the
object. Without this, Kubernetes keeps the object for ever after the composition is deleted, or in a rare
case deletes it although the composition exists. The version in the reference is the one Kubernetes watches
the kind through, so it can be older than the composition's own. Right after the version is gone,
core-provider looks once more and moves what was created in between.

A reference whose version is **already gone** is repaired when core-provider starts and then every
5 minutes, on the cluster core-provider runs on:

| The composition | What happens | Event on the Role or RoleBinding |
|---|---|---|
| exists with the reference's UID | the reference moves to a served version that isn't about to be removed | `OwnerReferenceMoved` |
| doesn't exist, or its name belongs to another one now; the object has the label `krateo.io/shared-composition: "true"` and no other owner | the object is deleted, see below | `SharedAccessRemoved` |
| the same, without the label or with another owner | nothing; delete the object if nobody needs it | `OwnerReferenceDangling` (Warning) |
| belongs to a kind that isn't served any more | nothing; delete the object if nobody needs it | `OwnerReferenceDangling` (Warning) |
| none: the object has the label and no owner, as when it gives access to every composition of a kind | nothing | none |
| can't be read | nothing; the next try is after 5 minutes | none, a log line |

An object with the label `krateo.io/shared-composition: "true"` and a composition as its only owner gives access to
that one composition and has no other use. It is deleted when its composition doesn't exist any more, also when the version in its
reference is still served: Kubernetes does that by itself in most cases, but not when it first saw the reference
after the version was gone, as after a restart of kube-controller-manager (#1061).

- "Doesn't exist" takes two reads of the API server, at least 4 minutes apart, that both find no composition with
  the reference's name and UID. An answer that can't be read, whatever the reason, starts the time again. A
  composition that is being deleted exists until it is gone.
- The deletion holds only for the object as it was read. RoleBindings go before Roles.
- Only Roles and RoleBindings on the cluster core-provider runs on are looked at, not those on a remote target.
- After a restore from a backup, a composition has a new UID. The access that was given to the one before goes, as
  it does with Kubernetes alone, and has to be given again.

| Reason | Meaning |
|---|---|
| `RESTActionNotFound` | snowplow says the RESTAction does not exist |
| `RESTActionForbidden` | The caller may not read it. It may also not exist, so this never means missing |
| `StageUnresolvable` | A stage cannot be enumerated without dispatching it (snowplow 422); the rows of the other stages are granted add-only |
| `InvalidApiRef` | snowplow refused the request, such as extras naming a reserved key |
| `Unauthorized` | No usable identity reached snowplow |
| `SnowplowUnavailable` | snowplow could not be reached or ran out of time |
| `SnowplowError` | Anything else, including cyclic stages and a 404 that is not snowplow's own |
| `SnowplowNotConfigured` | `apiRefRBAC.enabled` is off in the chart while the definition declares an `apiRef` |

### `status.writtenBy`: which binary, and which release's reason table (#669)

Every CompositionDefinition and every composition names the binary that made its **last status
write**, readable by anyone who can read the object (no Deployment read needed):

```
status.writtenBy.name      core-provider | composition-dynamic-controller
status.writtenBy.version   2.13.135        # the bare core-provider repository tag; dev on an unstamped build
status.writtenBy.commit    3f9c...         # unknown on an unstamped build
```

| `name` | on | its conditions are listed in |
|---|---|---|
| `core-provider` | a CompositionDefinition | [`cd-ready-reasons.json`](cd-ready-reasons.json) |
| `composition-dynamic-controller` | a composition | [`ready-reasons.json`](ready-reasons.json) |

Read the table at the tag `version` names. Any `version` that is not a tag of this repository
(`dev`, a build that was not stamped; `pr-N`, a pull request's image build; or any other value),
or a `writtenBy` that is absent (the last write came from a release older than the field, or a
composition CRD that predates it prunes it), means: read the table at `HEAD` and say that you did.

- **The last status write only, not the author of every condition.** A condition that write did
  not rewrite (a condition type a newer version no longer writes) can still carry an earlier
  binary's text. Per-condition provenance, if it is ever needed, belongs on the condition.
- **Not separate writers:** provider-runtime runs inside core-provider and unstructured-runtime
  inside the composition-dynamic-controller, so their writes carry the binary's name. Two writes
  do not rewrite it, and the next ordinary pass does: unstructured-runtime's own writes, which
  patch `status.conditions` alone, and provider-runtime's write on a
  pass that ends before core-provider's code runs (a paused definition, `krateo.io/paused`: it
  keeps the previous binary's `writtenBy` until it is resumed).
- **Never a write of its own.** It is set on the object the writer is about to send anyway: a
  pass that changes nothing else sends the stored value back and the apiserver records nothing
  (resourceVersion unchanged). After a roll, the new binary's first status write carries its
  version.
- **A stamp comes with a Ready decided in the same write** (the Unavailable split). A pass that keeps
  the stored `Ready` (a retryable chart-fetch failure held within its grace, an update pending with no
  earlier verdict) puts back the stored `writtenBy` too, so an older release's `Unavailable` never
  sits under a newer stamp. A paused definition keeps both as they were.
- **`Ready=False/Unavailable` and `writtenBy.version`.** From core-provider V (the release that ships
  `ChartUnreadable`; TODO: write the number at release) a CompositionDefinition's `Unavailable` is
  written only for transient causes; before V it also meant the permanent ones. Tell the two apart by
  the object's own `status.writtenBy.version`, never by the cluster's core-provider version: a
  blueprint whose management policy withholds updates (its controller never gets the new image), a
  remote target that cannot pull the new image, and a paused blueprint keep an OLDER `writtenBy` and
  their older, possibly permanent, `Unavailable`. A reader using only the cluster version reads that
  real failure as transient, which is the unsafe direction. The rule applies to group
  `composition.krateo.io` (any kind) and `core.krateo.io/CompositionDefinition`. Objects of every
  other group (provider-runtime, oasgen-provider, identity-lifecycle and other writers) never carry
  `writtenBy`, so the rule does not apply to them; their `Unavailable` becomes converging at step 3
  (the later release that reclassifies `Unavailable`), with no field to key on.
- **A remote composition's hub copy** carries the spoke controller's `writtenBy`, copied with the
  rest of its status by core-provider's mirror: the conditions are the spoke controller's.
- `version` is written as the build carries it: release images are built with the bare git tag;
  it is never rewritten to look like one.

### A child whose chart refused its values (#1088)

The parent's message names a child composition with `ChartRenderable=False` and the reason `TemplateRefused` or
`ValuesSchemaViolation` first, with that reason, e.g.
`managed children not healthy: webs/ns/shop (TemplateRefused: its chart refused to render)` or
`(ValuesSchemaViolation: does not resolve by itself)`. After `ValuesSchemaViolation` the values or the schema have to
change. `TemplateRefused` usually needs a change too, but a chart that looks something up in the cluster (`lookup`)
also recovers once that lookup succeeds.
What exactly was refused is on the child: whoever may read the parent may not be allowed to read the child.

### `status.childProgress`: the no-progress clock of a converging workload (#498)

A StatefulSet, DaemonSet or ReplicaSet child that is not ready yet is bounded like a Deployment: one that
makes **no progress** for longer than its deadline reads failed, so the composition is
`Ready=False/Unavailable` and the message names the child with its counts, e.g.
`managed children not healthy: statefulsets/ns/db (NoProgress: 1/3 ready, 1/3 updated, no change for 10m1s, deadline 10m0s)`.
It is "no progress for N seconds", never "not finished within N": a large StatefulSet rolling slowly but
steadily keeps changing and never fails. Kubernetes' own Deployment deadline is unchanged.

`status.childProgress` is the clock, one entry per converging child: `child` (as `status.managed` names it),
`fp` (a hash of the rollout's structure: generation, revisions, updated and current counts), `best` (the
highest ready or available count seen under that `fp`) and `progressedAt` (when `fp` last changed or `best`
last rose). A ready count that rises and falls under a crash loop is not progress; only a rise above `best` is.
The entry goes when the child is ready, absent or no longer managed.

- **The deadline** is 600s, the Deployment API's default, set per workload by the annotation
  `krateo.io/progress-deadline-seconds` (a positive integer). Anything else is ignored with a log line naming
  the child and the value; there is no value that disables the bound. The controller's default is
  `COMPOSITION_CONTROLLER_WORKLOAD_PROGRESS_DEADLINE`.
- **It fails at most one resync after the deadline** (the resync is 3m by default,
  `COMPOSITION_CONTROLLER_RESYNC_INTERVAL`), because it is evaluated when the composition is observed.
- **First sight never fails.** A child with no entry, after an upgrade, a restart, or a write the apiserver
  pruned because the CRD did not declare the field yet, starts its clock then and reads converging.
- **At most 64 entries.** A converging child past that has no clock: it stays converging, never failed.
- **Exempt:** a StatefulSet or DaemonSet with `updateStrategy.type: OnDelete`, whose rollout does not progress
  by itself. A DaemonSet with OnDelete is healthy once the controller has observed its generation and
  `numberReady >= desiredNumberScheduled`, as kstatus judges an OnDelete StatefulSet.
- A restart does not reset the clock: it is read from this field, never from memory.

### `status.chart`: who maintains the blueprint (#671)

Every CompositionDefinition records its chart's own `Chart.yaml` maintainers and the chart version they
were read from, so a consumer (incident-agent, through observability) can name who must act on a failed
blueprint:

```yaml
status:
  chart:
    version: 0.3.0          # the Chart.yaml version the maintainers were read from
    maintainers:            # name and url only; never email
      - {name: Ada, url: https://example.com/ada}
      - {name: Bob}
```

- **Name and url only.** `name` is required; `url` is omitted when the chart gives none. A maintainer's
  `email` is intentionally not copied: cluster status is dumped wholesale into snapshots, telemetry and
  support bundles, so PII-shaped data does not enter it. Read the chart for contact details.
- **Absent means unknown.** A chart that declares no maintainers has **no `maintainers` key** (never an
  empty list), so "the chart names nobody" and "a core-provider older than this field" both read as
  absent: the owner is unknown. `version` is still written in the first case: it states what was read.
  A maintainer with no `name` is not listed (helm's shape requires one, and the CRD refuses an entry
  without it).
- **`version` is the chart read, not `spec.chart.version`.** When they differ, say "owner as of chart
  `status.chart.version`" rather than presenting a stale owner as current. A new chart version replaces
  the previous maintainers, including with none.
- **Read once.** Written in the pass that reads the chart for `status.contents`, from the same loaded
  chart: no second fetch, never fabricated. A chart whose `Chart.yaml` cannot be read, and a definition
  being deleted, leave `status.chart` as it was.
- **Never a write of its own.** It is set on the object the pass writes anyway and only when it differs
  from what is stored: a pass that changes nothing else leaves `resourceVersion` unchanged.

### `status.chart.contentDigest` and `sourceDigest`, and the `KindFromOneChart` condition (#984)

The generated Kind comes from the chart's `Chart.yaml` **name** alone, so two definitions whose charts come from
different sources but carry one name share one Kind and one CRD. Nothing refuses it and `Ready` does not change.
The `KindFromOneChart` condition says what is there:

```yaml
status:
  chart:
    version: 1.0.0
    contentDigest: sha256:3b1f...   # every file of the chart this definition read, whatever the archive
    sourceDigest: sha256:9d02...    # the chart reference (url, repo, version, digest) it was read from
  conditions:
    - type: KindFromOneChart
      status: "False"
      reason: DifferentChart
      message: krateo-system/a also defines Kind Foo 1.0.0, from a different chart: both share one CRD version, so the API server checks the compositions of both against one schema, which may not be this chart's; the chart files differ (oci://registry-b.example/charts/foo / oci://registry-a.example/charts/foo)
```

- **Only the older definitions are compared** (the order that elects the controller's owner: creation time, then
  namespace, then name), local and remote alike, never one being deleted. Every pair is judged once, by its younger
  member: the oldest definition of a Kind reads `True/NoEarlierDefinition` however many follow it. With several older
  definitions the worst verdict wins (`DifferentChart`, then `ChartsNotComparable` or `SourcesDiffer`, then
  `SameChart`), the oldest one at that rank is named, and the message counts the others.
- **Same chart version: the files are compared.** `contentDigest` is the sha256 over every file of the chart, path by
  path, so a mirror, a re-packaged archive or an `oci://` and an `https://` source of one chart give one value, and a
  chart from a source with no manifest digest has one. Equal: `True/SameChart`. Different: `False/DifferentChart`,
  and the message names the other definition and both sources (the other's source only when it is in the same namespace: a reader of one namespace must not learn a registry address from a definition of another, so across namespaces the message reads `(this definition: <source>; the other's source is in its own spec.chart)`); it says the chart files differ, never that the
  charts behave differently.
- **Another chart version: only the source is compared,** because the content always differs. Equal sources (the
  URL without credentials, query, trailing slash, digest or, for a `.tgz`, the file name; a path segment or OCI tag that is the definition's own chart version, `v` plus it, or ends in `-` plus it, counts as "the version"; and the repo): `True/SameChart`.
  Different sources: `Unknown/SourcesDiffer`, which is a hint that they may be two charts sharing a name, not proof.
- **"Cannot tell" is never "same" or "different".** `Unknown/ChartsNotComparable` when either definition has not
  recorded its digests (not read yet, read by an older core-provider, or its files could not be hashed), or the older
  one has changed `spec.chart` since it recorded them (`sourceDigest` no longer matches its spec). It clears on the
  next pass after the other definition has read its chart.
- **Nothing is fetched for the comparison:** each definition compares what the other recorded. A chart that cannot be
  read on a pass keeps the condition and the digests it had; a definition being deleted writes neither.
- **What a shared Kind means.** For the same version the two definitions share one CRD version: the apiserver checks
  compositions of both against the one schema it holds, which is normally the one served first, not necessarily the
  older definition's (a version already served keeps its schema, changed only when the generated one is provably
  looser), and the younger definition follows the older one's controller. A composition
  labelled with its definition is rendered with that definition's own chart. For another version each version has its
  own schema in the one CRD. A remote definition never follows: it has its own controller on its target, and the CRD
  on the management cluster (where its compositions are authored) is shared per Kind in the same way.
- **Never a write of its own, never a loop.** The digests are written by the definition's own pass, from its own spec
  and fetch. The condition is not an input to `Ready`, to the up-to-date answer or to Update, and a write of it wakes
  nobody: a definition wakes the others of its Kind when its recorded digests change, when it moves to another version
  and when it is deleted. On a cluster whose CRD does not yet declare the two fields the apiserver drops them: every
  pair then reads `ChartsNotComparable`, never `SameChart` or `DifferentChart`. Upgrade the `core-provider-crds` chart
  before, or together with, core-provider.
- The rows are in [cd-ready-reasons.md](cd-ready-reasons.md) (`KindFromOneChart`).

### `status.chartImages`: the images the chart renders (#534)

The images a definition's chart runs, so a host can map a running pod's `containerStatuses.imageID` to
the approved chart that renders that image (an input for billing):

```yaml
status:
  chartImages:
    chartDigest: sha256:...      # manifest digest of the OCI chart rendered; omitted for a non-OCI chart
    renderedWith: defaults       # the chart's own default values only; defaults+render-values with the annotation below
    capabilities:                # the cluster API surface the render saw as .Capabilities (#909)
      source: cluster            # cluster | default
      kubeVersion: v1.33.2
      apiVersionsDigest: sha256:...
      unavailableGroups:         # ONLY when discovery failed for some groups; sorted
      - metrics.k8s.io/v1beta1
    images:                      # deduplicated by ref, sorted by ref
    - ref: ghcr.io/org/app:1.2.3
    - ref: ghcr.io/org/pinned@sha256:...
      digest: sha256:...         # ONLY when the rendered ref itself is pinned; omitted otherwise
```

- **What is listed.** The `containers`, the `initContainers` and the image volumes
  (`volumes[].image.reference`, KEP-4639: the kubelet pulls them) of every pod-bearing kind the render contains:
  Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob (its `jobTemplate`) and a bare Pod, items of
  a `List` included, and **hooks included** (a hook's pod runs, so its image is an image the chart runs).
  **`ephemeralContainers` are excluded**: they are added to a running pod by a person debugging it and a
  chart never renders one. The kind is matched with its Kubernetes group, so a custom resource that is
  called `Job` is not read.
- **Defaults only.** A composition's own values can change an image, so a running pod may use an image
  that is not listed. `ref` is exactly as rendered, not normalised; `digest` is set only when the ref
  itself carries `@sha256:<64 hex>`, never inferred for a tag.
- **`chartDigest` is the OCI manifest digest** of the chart as the registry returned it for the fetch the
  render used. A chart fetched from a chart repository or a `.tgz` URL has no manifest digest, so the key is
  **omitted**: such a chart cannot be indexed by digest, and a chart is approved for billing by its OCI
  digest. When `spec.chart.digest` is set, `chartDigest` equals it (enforced where the chart is fetched).
- **A fixed cap, never a truncation.** At most **256** distinct images (`ChartImagesMax`, a constant, not
  configurable, and the CRD's `maxItems`). Real charts render well under 100; the cap bounds a runaway
  chart and the status written on every definition (worst case about 150 KB, a tenth of etcd's object
  limit). Over it, **nothing is recorded**: `status.chartImages` is absent (a list from an earlier chart
  version is cleared, never kept) and `ChartImagesRecorded` is `False/TooManyImages` with a message naming
  the count and the fixed cap of 256. A chart that does not render at its defaults, or that renders an
  image reference over 512 bytes, is `Unknown/NotRendered`, and the field is likewise absent.
  **Absent means unknown, never "no images"**: a chart that runs nothing has `images: []`.
- **Render values (#906, opt-in).** A chart whose `values.schema.json` requires an input with no sensible
  default (a tenant name) cannot render at its defaults and is `Unknown/NotRendered`. Its author can ship the
  values for the render: the root chart's `Chart.yaml` carries
  `annotations: {krateo.io/render-values: ci/render-values.yaml}`, a path relative to the chart root. The
  file's values are passed as user values, as `helm template -f <file>` would, and the schema still applies.
  `renderedWith` is then `defaults+render-values` (and `status.contents.values` is `default+render-values`);
  without the annotation it is `defaults` and `default`, unchanged. An absolute path, or one with a `..`
  segment, a missing file, or a file that is not a YAML map is `Unknown/NotRendered` with a message naming
  the annotation and the path. A subchart's annotation is ignored. The file is part of the chart package,
  so the OCI chart digest covers it, and so does the render cache key.
- **Cluster capabilities (#909).** A template gated on `.Capabilities.APIVersions.Has "<group>/<version>"`
  (or `"<group>/<version>/<Kind>"`) renders only what the cluster serves, so the render uses the served
  API versions of the cluster the definition deploys to (the remote target's own discovery for a remote
  definition), built as `helm install` builds them, and the server's version as `.Capabilities.KubeVersion`.
  `status.chartImages.capabilities` records what was used: `source` is `cluster` (the discovery of that
  cluster) or `default` (helm's built-in list, only when no cluster client was available, so an object gated
  on a custom resource is absent); `apiVersionsDigest` is the sha256 of the sorted set. A CRD that appears
  or disappears re-renders the chart, but the stored digest stays as long as the list and the other fields of
  `status.chartImages` do, so that not every definition is written each time a CRD changes; `unavailableGroups` lists, sorted, the group-versions
  whose discovery failed (an aggregated API that is registered but not answering). **A list with
  `unavailableGroups` may be missing objects gated on those groups**: a consumer that needs a complete list
  checks that it is empty. A discovery that fails in full is an error of the pass and leaves
  `status.contents` and `status.chartImages` as the last good pass wrote them; it never records a list
  rendered with default capabilities. The discovery is cached per cluster for five minutes (one minute when
  partial), so a change in the served APIs is seen within that bound. `renderedWith` is unchanged by this.
- **Read once.** It comes from the render that already produces `status.contents` (core-provider's own
  offline render of the chart at its defaults, #599), memoised by the chart's files: no second fetch,
  no second render. It is refreshed when the chart (url, version or digest) changes and writes nothing
  while the chart is unchanged. chart-inspector is not involved: it renders per composition, with that
  composition's values. Apart from a discovery that fails in full (above), it never affects Ready, and is not written for a
  definition being deleted.
- The condition's rows are in [cd-ready-reasons.md](cd-ready-reasons.md) (`ChartImagesRecorded`).

### `status.schemaDefaults`: where the chart's schema and values.yaml defaults disagree (#686)

The `SchemaDefaultsMatchValues` condition says whether the chart's `values.schema.json` defaults agree
with its `values.yaml` (the generated CRD follows `values.yaml`, as helm does). **Its message is human
text, not a contract: do not parse it.** The machine-readable list is `status.schemaDefaults`:

```yaml
status:
  schemaDefaults:
    differ:
      - path: restdefinitions.quota.enabled
        schema: false          # the schema's default (a JSON value, not a string holding JSON)
        values: true           # values.yaml's value
        kind: valueDiffers
      - path: restdefinitions.group.enabled
        schema: false
        kind: schemaDefaultWithoutValuesKey    # no `values`: values.yaml has no such key
    dropped: 0                 # how many more differences were not listed
```

- `kind` is one of `valueDiffers` (both sides have a value), `schemaDefaultWithoutValuesKey` (`values` is
  absent; the CRD has no default there) or `valuesValueInvalid` (values.yaml's value is refused by the
  schema, so it was not made a default; `schema` is absent).
- `path` is the dotted values path, the spelling the condition message uses. `schema` and `values` are
  JSON values (`apiextensionsv1.JSON`), so a boolean is `true`, not `"true"`.
- Sorted by `path`, at most 10 entries; `dropped` counts the rest (0 when none). The condition message
  names the same entries in the same order: both are cut from one computed list in the same pass.
- **Absent** when the condition is `Aligned`, when it is `OwnedByAnotherDefinition` (read the owner's
  status) and from a core-provider older than this field. Never an empty object.
- **Never a write of its own.** It is set on the object the pass writes anyway: a pass that changes
  nothing else leaves `resourceVersion` unchanged.

### `status.schemaWarnings`: every crdgen warning of the current render (#919)

The `SchemaFullyEnforced` condition message and its Warning Event name at most 10 of the constraints the
generated CRD does not enforce, then end in `; and N more (all listed in status.schemaWarnings)`. **The
message is human text, not a contract.** The complete list, of every warning kind, is `status.schemaWarnings`:

```yaml
status:
  schemaWarnings:
    warnings:
      - path: spec.selfservicePlatform
        kind: StructureLoosened
        message: patternProperties unsupported -> preserve-unknown   # no "path: " prefix
    dropped: 0                 # how many more warnings were not listed
```

- `kind` is crdgen's `WarningKind`, verbatim: `ConstraintDropped` and `StructureLoosened` (the two that
  lose enforcement, counted by `SchemaFullyEnforced`), `AcceptanceNarrowed`, `DefaultDropped`,
  `ParentDefaulted`, `DefaultContradictsSchema`, `ConventionConflict`. It is **not** validated as an enum,
  so a kind a later crdgen adds never makes a status write fail. A reader that gates on enforcement
  treats a kind it does not recognise as losing enforcement until it knows otherwise:
  `LosesEnforcement` is true for exactly `ConstraintDropped` and `StructureLoosened` as of plumbing v1.134.0.
- `path` is crdgen's path (`""` for a warning about the whole CRD); `message` is crdgen's message without it.
- De-duplicated on the exact (path, kind, message) triple (crdgen can report one twice), sorted by path,
  then kind, then message. The condition counts after the same de-duplication and lists the losing entries
  in the same order: both come from one computed list.
- At most **256** entries; `dropped` counts the rest. **A reader that gates on completeness must treat
  `dropped > 0` as incomplete.**
- **Recomputed on every Observe** from the current render. **Present with `warnings: []` and
  `dropped: 0`** (an empty list, never null) when the render produced no warning. For an inferred schema
  (`SchemaFullyEnforced=Unknown/SchemaInferred`) it still lists what crdgen reported.
- **Absent** on a follower (`SchemaEnforcedOwnedElsewhere`: the owner's status carries it; a definition
  that becomes a follower has it cleared) and from a core-provider older than this field.

### The GVK a blueprint must pin

**Read it from the status; never re-derive it.**

```
status.apiVersion   composition.krateo.io/v0-4-3
status.kind         EventSite
status.resource     eventsites          # already pluralized
```

The derivation is real — `"v" + chart-version with "." → "-"` — but it is the **full
`major.minor.patch`**, so a *patch* bump moves the served apiVersion: chart `0.4.3` is
`v0-4-3`, not `v0-4`. A blueprint that hardcodes the apiVersion is correct only until
the next patch release of its own chart.

**Getting it wrong fails silently.** Controllers are per-version and label-scoped on
`krateo.io/composition-version`, so a CR emitted at a version no controller watches is
reconciled by **nobody** — no error on the CR, no event, no condition, nothing in any
log. The CR simply sits there. The apiVersion is not a reliable owner key; see
[composition-version-management](./design/composition-version-management.md) §2 and §6.

**The plural is not derivable and the `status` is the only source.** It comes from
`plumbing/kubeutil/plurals`, not from `strings.ToLower(kind) + "s"` — a fleet join that
assumed the naive rule silently dropped **32 of 83** rows. Read `status.resource`.

**Gate on the CRD, not on the CompositionDefinition's `Ready`.** `Ready=True` means the
CRD has been written; it does not mean the API answers. Until #269 shipped in 2.13.46 the
two could differ by the window between a CRD being admitted and becoming `Established`,
and even now the honest check is the CRD itself:

```
kubectl wait --for=condition=Established crd/<status.resource>.composition.krateo.io
```

`status.apiVersion`, `status.kind` and `status.resource` are written consecutively in one
status update, so there is no partial write to race: if one is present they all are.

**Where this bites hardest: vendored charts.** A namespaced child whose rendered manifest
omits `metadata.namespace` is the trigger for the published-path defect (#79), and the
pattern is third-party or vendored chart content rather than Krateo-authored blueprints —
`ecr.services.k8s.aws/v1alpha1 Repository` from the AWS ACK controller was one bad entry
out of 93 on a customer cluster, and krateo-observability's clickstack chart omits it on
secrets, configmaps, services and a deployment. So the exposure scales with how much
vendored content a blueprint pulls in, not with blueprint count — which means the
normalisation has to hold rather than the convention.

Do not compute `resource` either. Only `kind` comes from a string rule
(`flect.Pascalize` over `ToGolangName`); the plural is **resolved**, by
`plumbing/kubeutil/plurals` behind `internal/tools/pluralizer`, so it is not derivable
from the kind by any local rule. `strings.ToLower(kind) + "s"` disagrees with it often
enough to drop 32 of 83 rows from a fleet-wide join without erroring.

Old versions do not linger as a safety net — stale served versions are pruned once no
instance uses them (conservatively: never the current or `vacuum` version, never one
another definition references, never one that the owner reference of a Role or RoleBinding still needs, and nothing at all is pruned while any instance's
version label is unaccounted for).

## `KubernetesTarget`

A registered spoke: `spec.kubeconfigRef` (`{namespace, name, key}` of a Secret
holding a complete kubeconfig — the rotation seam, ESO-friendly). Its own controller
probes the target periodically and fills `status`: `connectionStatus`
(Healthy/Down), the target's Kubernetes `version`,
`kubeconfigSecretResourceVersion`, `lastProbeTime`, and a Ready condition.
Optional `spec.authnUrl` (`^https?://...`): the authn **inside** the target that a
composition controller running there calls with its projected token (only that
target's authn can validate a token its apiserver minted). Unset, the controller is
given `http://authn.<authn namespace>.svc.cluster.local:8082`, the namespace
core-provider writes the controller's authn mapping into (#251).
With `secretReferences.namespace: "on"` the kubeconfig Secret must be in the target's own namespace. With
`secretReferences.server: "on"`, `spec.authnUrl` must be https and name the host that the Secret's annotation
`core.krateo.io/authn-host` names; see [configuration.md](configuration.md).
Referenced by name from `CompositionDefinition.spec.deploy.targetRef` and resolved
in the referencing object's own namespace (no cross-namespace targeting).

### Probing on demand (#921)

Every reconcile of a target probes it, and an update to the object (an annotation change included)
enqueues a reconcile. To ask for a probe now, set the annotation `core.krateo.io/probe-requested-at` to a
new value: an opaque token, an RFC3339 timestamp recommended.

| Field | Type | Meaning |
|---|---|---|
| `status.lastProbeRequest` | string | The value of the annotation as read by the reconcile whose probe was most recently recorded. Written in the same status write as `lastProbeTime`, on every probe outcome (Available and every failure reason). Absent when the annotation was absent on that pass. |

Protocol: write a new value `V`; wait until `status.lastProbeRequest == V`; then read `lastProbeTime`,
`connectionStatus` and the `Ready` reason and message as that probe's result. Never compare timestamps:
a periodic poll cannot be mistaken for your probe, and no clock agreement is needed. Bursts of writes are
de-duplicated by the work queue, so only the last value written before a probe is echoed; wait for your
own value and, if it was overwritten, write again. No condition type or reason is added.

## `ControllerProfile`

Cluster-scoped, `core.krateo.io/v1alpha1` (#901). A named set of composition-controller settings that a
`CompositionDefinition` references by `spec.controller.profile`. Every field is optional and there are no
defaults: an unset field inherits (definition, then profile, then chart). The shape is closed, so a
misspelt key is refused by `kubectl` (strict field validation) and pruned by any other client. core-provider
reads profiles in the management cluster, also for a remote target.

| Field | Type | Meaning |
|---|---|---|
| `helm.timeout` | positive Go duration | The helm timeout of every install, upgrade, rollback and uninstall (chart: `cdc.helmTimeout`). |
| `helm.maxHistory` | int, at least 2 | Helm release revisions kept (`HELM_MAX_HISTORY`; a retry of a failed install needs room for the revision it replaces). |
| `runtime.goMemLimit` | `{from: request\|limit}` or `{size: 384MiB}` | `GOMEMLIMIT`. Exactly one member. `size` is Go syntax (`B`, `KiB`, `MiB`, `GiB`, `TiB`); a Kubernetes quantity such as `128Mi` is refused. |
| `reconcile.resyncInterval` | positive Go duration | How often the controller re-observes every instance. |

A profile change rolls every controller that references it. A profile created after its definition clears
`NotFound` and renders the controller with no edit of the definition. Deleting a profile, or an invalid one,
holds: the running controller keeps the settings it was last rendered with (`status.appliedControllerProfile`);
a controller that was never rendered with a profile is deployed with the chart's values.

A **pool member** shares its process with the pool, so `helm.timeout`, `helm.maxHistory` and
`runtime.goMemLimit` are not applied to it and the definition reports `ControllerProfileResolved=False/NotApplicableInPool`,
naming the fields. `reconcile.resyncInterval` is per member and applies. Pools are sized in `cdc.pool.overrides`.

The condition `ControllerProfileResolved` is absent only while no profile is referenced: `True/Resolved`,
`False/NotFound`, `False/Invalid`, `False/NotApplicableInPool`. It does not feed Ready, and it is recomputed
on every pass.

## The generated CRDs (per chart)

For each definition the engine generates a CRD: group `composition.krateo.io`,
version `v<chart-version-dashed>`, kind = Pascalized chart name; `spec` = the chart's
`values.schema.json`; `status` = baseline keys (among them `writtenBy`, described under the
definition's status above) + any `statusDataTemplate` paths. One
CRD per (group, kind) carries **many served versions** plus a permissive `vacuum`
storage version; conversion is always `None`; instances get the
`krateo.io/composition-version` label stamped by the chart-shipped
`MutatingAdmissionPolicy`. Instances of these CRDs are Compositions, reconciled by
the per-version CDC.

### A composition's `status.observedGeneration`: the generation its conditions describe (#831)

| Field | Type | Meaning |
|---|---|---|
| `status.observedGeneration` | int64 | The `metadata.generation` the stored conditions **describe** (the Kubernetes convention). Written by the composition-dynamic-controller on every status write whose `Ready` was judged against the current spec, **refusals included**. Not advanced by a pass that did not judge the spec. |

**This is a meaning change.** It used to be written only on the success path, so
`observedGeneration == generation` implied "this generation succeeded". Now it means "the conditions
describe this generation": equal and `Ready=False/Unavailable` is a terminal refusal of **this** spec
(a chart or values `chart-inspector` or helm refused, RBAC the API server refused), and equal with
`Ready=True` is still a success. A reader that checks freshness (`observedGeneration < generation` is
InProgress, as Helm 4's reader does) reaches the refusal instead of waiting out its timeout. Anything
that paired `observedGeneration == generation` with `Ready` to mean "succeeded" must read `Ready` too.

Lower than `metadata.generation` means the last write that judged the spec was of an earlier one: the
pass has not run yet, or what it met says nothing about this spec (chart-inspector gave no answer, the
chart repository refused the package, a graceful pause in effect, an install waiting behind an
operation that is not this spec's). It never goes down. Which write path stamps and which does not is
the table in [behavior.md](internals/behavior.md#observedgeneration-of-a-composition-831).

### A composition's `status.firstReadyTime`: when it was first Ready

| Field | Type | Meaning |
|---|---|---|
| `status.firstReadyTime` | RFC3339 date-time string | When the composition was **first Ready**. The composition-dynamic-controller writes it once, in the status write that stores `Ready=True` for the first time, and never clears or overwrites it. It is a reserved baseline key: a `statusDataTemplate` `forPath` of that name is rejected. |

It is the controller's record of "was Ready before", which a projected `status.health` reason
`Degraded` is checked against ([projected health](how-to/projected-health.md)): `Degraded` is honoured
only when it is set, otherwise it reads `Creating`.

- **On upgrade**, every composition whose stored `Ready` is `True` gets it on its first pass, taken
  from that condition's `lastTransitionTime`.
- A composition that is **not Ready** at the upgrade gets it only when it next becomes Ready. So
  **absent means "not Ready since this release", not "never Ready"**; do not read an absent field as
  proof that a composition never worked.
- A composition that has been Ready and is not now keeps it, so it is the answer to "has this ever
  been Ready", not to "is it Ready".

### A composition's `status.firstInstallStartedTime` / `status.firstInstalledTime`: first install stage times

| Field | Type | Meaning |
|---|---|---|
| `status.firstInstallStartedTime` | RFC3339 date-time string | When the composition-dynamic-controller **first started a helm install** for the composition. Written once, in the same status write that records `status.helmOperation` with phase `install` for a first install (no release exists yet). |
| `status.firstInstalledTime` | RFC3339 date-time string | When the **first install returned successfully**. Written once, in the same status write that first records `status.managed` after the install; if the first install failed and a later one succeeded, the time of that later success. |

Both are written once and never rewritten, cleared or set by an upgrade, a rollback, an uninstall or a
retry of a failed first install (the retry does not move the start). They survive later failures,
uninstall in progress and pause. Both are reserved baseline keys: a `statusDataTemplate` `forPath` of
either name is rejected.

- **There is no backfill.** **Absent means "the first install predates tracking"** (or, for
  `firstInstalledTime`, has not succeeded yet), so a reader renders it as "before tracking". The
  composition's accepted time is `metadata.creationTimestamp` and its first Ready is
  [`status.firstReadyTime`](#a-compositions-statusfirstreadytime-when-it-was-first-ready).
- A controller that dies after helm returned but before the status write leaves `firstInstalledTime`
  unset: the next pass finds the release already installed, which is not an install, so it stays absent.

### A composition's `status.lastReconcileRequest`: the on-demand reconcile echo

| Field | Type | Meaning |
|---|---|---|
| `status.lastReconcileRequest` | string | The value of the `krateo.io/reconcile-requested-at` annotation that the last reconcile pass **read**, from the object that pass fetched. Written in that pass's own status write, only when it differs from the stored value. Removed, with `lastReconcileRequestTime`, by the first pass that finds the annotation absent. |
| `status.lastReconcileRequestTime` | RFC3339 date-time string | When that pass wrote it. Set and removed with `lastReconcileRequest`. |

The echo means "a pass ran with this request", not "it succeeded": the outcome is in `Ready` and `Synced`. A
paused or deleting composition echoes nothing. Both are reserved baseline keys. How to ask, and the
protocol: [usage](usage.md#reconciling-now-krateoioreconcile-requested-at).

### A composition's `status.rbacDeployedDigest`: the grant digest of the deployed release

| Field | Type | Meaning |
|---|---|---|
| `status.rbacDeployedDigest` | string (64 lowercase hex) | The grant digest (`docs/design/rbac-grant-contract.md`, "The digest": the composition's generation, its definition's generation and the chart) of the helm release the composition controller last left **deployed**. Written in the status write that follows a successful install or upgrade, or an observation of a deployed release; never cleared, and not written while the management policy withholds updates. |

core-provider's RBAC granter removes a stale rule from the composition's derived roles only when this equals
the digest of its own grant marker (#814): the release that needs the current rules is then the one running. It also
waits while `status.managed` lists an object that the current rules do not allow deleting.
Absent means no deployment has been recorded since the field existed; the granter then removes nothing. It is a
reserved baseline key: a `statusDataTemplate` `forPath` of this name is rejected.

## HTTP surfaces

- **Engine `:8080`** — controller-runtime metrics only. No content API; core-provider
  is a controller, not an HTTP service. OTLP export is opt-in
  ([configuration](./configuration.md)); catalog in
  [`go/core-provider/telemetry/metrics-reference.md`](../go/core-provider/telemetry/metrics-reference.md).
- **chart-inspector `:8081`** — `GET /resources?compositionName=…&compositionNamespace=…&compositionDefinitionName=…&compositionDefinitionNamespace=…&compositionVersion=…&compositionResource=…`
  server-side-renders the chart (`helm template --server`, lookups evaluated against
  the live cluster) and returns the resources an install would touch — the CDC's
  RBAC generator consumes it. Swagger UI at `/swagger/`. OpenAPI:
  [`go/chart-inspector/docs/swagger.yaml`](../go/chart-inspector/docs/swagger.yaml),
  narrative in [`go/chart-inspector/README.md`](../go/chart-inspector/README.md).
- **Consumed, not exposed**: snowplow `GET /rbac` (the `apiRef` read-set) and authn
  `POST /serviceaccount/login` (the CDC token exchange) — see the
  [apiRef how-to](./how-to/apiref-status-projection-authn.md).
