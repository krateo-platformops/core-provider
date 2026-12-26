---
type: Decision
title: "Design: remote composition mirror — retire RemoteInstall"
description: Make the spoke instance a first-class hub Composition mirrored onto the spoke; collapse RemoteInstall into CompositionDefinition + Composition.
resource: compositiondefinitions.core.krateo.io
tags: [design, multicluster, mirror]
status: implemented
timestamp: 2026-08-07T00:00:00Z
---

> **Status (re-verified 2026-08-07): implemented.** The mirror shipped as the
> `compositionmirror` controller (#49–#55: spec down / status up, per-instance
> fan-out via `krateo.io/target`, dynamic per-Kind watch, ordered cross-cluster
> teardown) and `RemoteInstall` was retired in #56
> ([migration how-to](../how-to/migrate-off-remoteinstall.md)).

# Design: Remote composition mirror — retire `RemoteInstall`, make the spoke instance a first-class hub `Composition`

> Status: **Draft for discussion** · Audience: core-provider maintainers · Scope: replace the
> `RemoteInstall` kind (and the interim `CompositionDefinition.spec.instance` idea) with a
> first-class **hub `Composition`** that core-provider **mirrors onto the spoke**, layered on the
> shipped controller-projection model. Written pre-migration: the forks it references are now
> the canonical `krateo-platformops` repos (the historical upstream org is dead).
>
> Goal: make a remote composition **look and behave exactly like a local one** — you author a normal
> `Composition` CR on the hub; remoteness is a property of its *definition*, not of the instance —
> and in doing so collapse `RemoteInstall` back into `CompositionDefinition` + `Composition`.
>
> Supersedes: the `spec.instance`-blob fold (this doc's §2 explains why). Builds on:
> [`multicluster-compositions.md`](./multicluster-compositions.md) (projection, shipped),
> [`remote-installer-proposal.md`](./remote-installer-proposal.md) (`RemoteInstall`),
> [`remote-projection-self-seeding.md`](./remote-projection-self-seeding.md).

---

## 0. TL;DR

1. **The observation that started this.** The `Values` in `RemoteInstall` (and the `spec.instance`
   I floated to fold it into `CompositionDefinition`) **are the chart values, and the chart values
   *are* the composition's domain.** So that blob is a `Composition` in disguise. Burying it inside
   another object breaks the model's own type/instance separation.

2. **The model.** Keep the shipped split: `CompositionDefinition` = the **type** (chart) + *where its
   instances are realized* (`spec.deploy.targetRef`). Make the instance a **first-class hub
   `Composition`** (pure values, the desired state) that core-provider **reflects onto the spoke**,
   where the projected cdc renders it. Status flows back. Remoteness is invisible to the author.

3. **What changes.** (a) For a remote `CompositionDefinition`, generate the composition CRD **on the
   hub too**, so the desired `Composition` can be authored + validated there. (b) Add a hub-side
   **reflector** that mirrors hub-`Composition` `spec` → spoke and spoke `status` → hub. (c) A
   finalizer on the hub `Composition` deletes the spoke mirror on teardown (cross-cluster GC).

4. **What it retires.** `RemoteInstall` and the `spec.instance` blob. A `RemoteInstall` becomes
   exactly *a remote-targeted `CompositionDefinition` + a normal `Composition`.*

5. **The honest cost.** This adds a **hub-side desired-state CR + a reflector** on top of pure
   projection. Rendering stays spoke-local (projection unchanged), but the source of truth now lives
   on the hub. Two `Composition` copies exist (hub desired, spoke realized). That is the price of the
   transparency in (2); §5 weighs it against the alternatives.

---

## 1. Grounding — where we are (verified)

**Projection is shipped** (`multicluster-compositions.md`, decision locked). A
`CompositionDefinition.spec.deploy.targetRef` (`apis/compositiondefinitions/v1alpha1/types.go`,
`DeploymentTarget{ TargetRef *TargetReference }`; omitted ⇒ local) points at a cluster-scoped
`KubernetesTarget` (`spec.kubeconfigRef` → a spoke-kubeconfig Secret). On a remote CD,
`Connect()` (`internal/controllers/compositiondefinitions/compositiondefinitions.go:281-317`) swaps
the provisioning clients (`kube`/`dynamic`/`client`) to the **spoke** while keeping `mgmt` = hub for
the CR + status; `deploy.Deploy` then applies the **cdc Deployment + ConfigMap + Service + generated
CRD + SA/RBAC onto the spoke**. The cdc runs *on the spoke*, single-cluster by construction, using
the spoke's own ServiceAccount. The hub credential is a bootstrap-time concern only.

**`RemoteInstall` sits on top of that** (`remote-installer-proposal.md`,
`internal/controllers/remoteinstalls/remoteinstalls.go`). `RemoteInstallSpec{ TargetRef, Chart,
Values }`; the controller `Owns` a remote-targeted `CompositionDefinition`, and once that CD is
`Ready` it calls `applyInstance` to create/update the composition **instance on the spoke** from
`spec.Values`. Deleting the `RemoteInstall` GC's the CD (ownerRef), whose delete tears the spoke
down.

**Consequence today:** for a remote CD, the generated composition CRD exists **only on the spoke**
(the `Connect` swap). There is therefore **no hub CR to author** — which is precisely *why*
`RemoteInstall` has to carry the values as an opaque `RawExtension`, and why the interim
`spec.instance` idea did too.

---

## 2. Why the instance is a `Composition`, not a field

`RemoteInstall.spec.values` and the proposed `CompositionDefinition.spec.instance` are the **same
data**: the chart values, i.e. the exact contents of a `Composition.spec`. The model already has a
first-class object for that data — the generated `<Kind>.composition.krateo.io` CR. Encoding it as a
sub-field of another kind means:

- **It breaks type/instance separation.** `CompositionDefinition` is the *type*; a `Composition` is
  the *instance*. A remote install is one instance of a type — so it belongs in a `Composition`, not
  smeared into the definition.
- **`applyInstance` is a push, not a reconcile.** `remoteinstalls` `Setup` is
  `For(RemoteInstall).Owns(CompositionDefinition)` — it **never watches the instance**. It writes the
  spoke instance on `RemoteInstall`/CD events, but drift on the instance itself is invisible to it
  (only the spoke cdc heals the *release*, nobody heals *instance-spec vs desired*). A first-class
  hub `Composition` is a *watched CR* — a real loop.
- **It needs a bespoke cross-cluster GC.** ownerRefs don't cross the hub→spoke boundary, so
  `RemoteInstall` re-implements teardown. A hub `Composition` + finalizer gives the same guarantee in
  the model's own idiom.

So the refactor isn't "move a field" — it's "recognize the field was always a `Composition`, and
give it back its identity."

---

## 3. The model — a hub `Composition`, reflected to the spoke

Three layers, each keeping its natural job:

| layer | role | lives on |
|---|---|---|
| `CompositionDefinition` | the **type** (chart) + *where instances go* (`deploy.targetRef`) | hub |
| `Composition` (e.g. `Portal/portal`) | the **instance** = pure chart values, **desired state** | **hub** |
| reflection | mirror hub `spec` → spoke; read spoke `status` → hub | core-provider (hub) |
| projected `Composition` + Helm release | **realized state** (rendered by the spoke cdc) | spoke |

**Author identically to local.** You `kubectl apply` a `Portal` on the hub. Because its
`CompositionDefinition` carries `deploy.targetRef`, core-provider treats that hub CR as *desired
state for a spoke* and reflects it down; the projected spoke cdc renders the release; the spoke
status (including the charts' existing `spokeReadback*` endpoints) is read back into the hub CR's
status. The author never sees a second kind and never touches the spoke.

**Pure domain.** `Composition.spec` stays exactly the chart values — the target is on the *type*
(`CompositionDefinition.deploy`), never in the instance's `spec`. That is the direct expression of
"chart values *are* the composition domain."

The one required change to make a hub CR *authorable*: for a remote CD, **generate the composition
CRD on the hub as well as the spoke** (today it's spoke-only, §1). The hub copy is the schema the
desired `Composition` validates against; the spoke copy is what the spoke cdc watches.

---

## 4. API & reconcile shape

**API: nothing new on `CompositionDefinition`.** No `spec.instance`. The existing
`spec.deploy.targetRef` already expresses remoteness; we just let it drive *instance* reflection, not
only *cdc* projection.

**CRD generation (hub + spoke for remote).** In the remote branch, apply the generated CRD to the
hub (`mgmt`) in addition to the spoke (the `Connect`-swapped client). Open sub-decision (§5): whether
the hub copy is *served* (a real API you can `get`/`list`) or authoring-only.

**Reflector (new hub controller), per remote composition Kind:**
- **Watch** the hub `Composition` (drift-healed — the thing `RemoteInstall` couldn't do). The Kind is
  runtime-generated, so the watch is registered dynamically when the CRD is created — the one genuinely
  non-trivial mechanic; §7.
- **Down:** create-or-update the spoke `Composition` (`clusterkube.Remote(deploy.targetRef)` — the
  same client path `applyInstance` uses today) with `spec` = hub `spec`. The spoke cdc renders it
  (projection, unchanged).
- **Back:** read the spoke `Composition.status` → hub `Composition.status` (Ready/release-info),
  reusing the target-health + readback plumbing.
- **Teardown:** finalizer on the hub `Composition`; on delete, remove the spoke mirror first (whose
  own delete drops the release via the spoke cdc), then release the finalizer.

**Reuse, don't rebuild.** This is `remoteinstalls.applyInstance` promoted to a watched loop over a
real CR, plus status readback. `Connect`, `clusterkube.Remote`, `KubernetesTarget`, target-health,
and the spoke cdc are all unchanged.

**Local is a no-op.** With no `deploy.targetRef`, there is no reflector and no mirror — the hub
`Composition` is rendered locally by the local cdc, exactly as today. One code path, two placements.

---

## 5. Decisions / forks

1. **Where "which spoke" lives — per-CD vs per-instance.** Per-CD `deploy.targetRef` (recommended)
   keeps `Composition.spec` pure but sends *all* instances of a Kind to one spoke. Per-instance
   fan-out (same Portal type, different spoke per tenant) can't live in `spec` without polluting the
   values, so it is a `Composition` **annotation** (`krateo.io/target: <name>`) escape hatch.
   Default per-CD; the annotation overrides it per instance.

   **Implemented (fan-out).** The reflector resolves each hub `Composition`'s target from
   `krateo.io/target` (else the CD default), groups instances by resolved target, and reconciles each
   spoke with exactly the instances bound to it — mirror down + status back + a per-target GC (desired
   = that spoke's instances). **Retarget cleanup:** because a spoke an instance was *moved away from*
   is named by no current annotation, the reflector additionally sweeps every `KubernetesTarget` in
   the CD's namespace for orphaned mirrors (best-effort; GC is `Kind`+managed-label scoped, so it only
   ever removes this reflector's own mirrors of that Kind). So a retargeted-away orphan **is** now
   collected — at steady-state resync, and on CD teardown for every reachable spoke. The one residual
   is an orphan on a spoke that is *both* retargeted-away-from *and* permanently unreachable; a
   per-mirror finalizer would close even that (design §7).

   **Ownership of a hub composition (#795).** Several remote definitions may generate one Kind in one
   namespace, and the CRD serves every instance at every version, so the Kind does not say whose a
   composition is. The owner labels (`krateo.io/composition-definition-name` / `-namespace`) do, but
   the cdc that writes them runs on the spoke; a hub composition carries them only once the reflector
   has stamped them. One function (`attribute`) decides, for mirroring and teardown alike:

   | The composition | Owner |
   |---|---|
   | both owner labels present | that definition; a recorded identity is never re-derived or overwritten |
   | exactly one owner label | none (never completed or overwritten) |
   | has `krateo.io/target` | the one definition of the Kind (group + kind, any version) in the namespace whose `targetRef.name` equals it; several: none; none matching: the Kind's only definition if there is exactly one (its own fan-out), else none |
   | no annotation | the Kind's only remote definition in the namespace; none or several: none |

   **A definition whose Kind is not known yet is a candidate, not an absence (#822).** A remote definition of the namespace with no `status.apiVersion` / `status.kind` yet may turn out to generate this Kind, and the stamp is permanent. While any exists, no composition without both owner labels is attributed (neither by target, nor by the single-definition fallback, nor as the Kind's only definition): it is unattributed for that pass, reported like any unattributed one (`CompositionsNotAttributed`), neither mirrored nor deleted, and the next pass (30 s) judges it afresh. The Event names the unknown definition(s) (`waiting: remote definition(s) <ns>/<name> have no status.kind yet, so the owner cannot be determined`), so an operator can find the cause; a half-labelled composition keeps its own message even then. A recorded owner is not affected. A remote definition that never gets a Kind therefore keeps the unlabelled compositions of its namespace waiting until it is fixed or deleted.

   An attributed composition is stamped with the owner labels once (a labels-only merge patch at the
   instance's own version, audit action `composition.owner.stamp`); a definition mirrors only the
   compositions it owns, and garbage-collects only mirrors that have no hub counterpart (never another
   definition's). A composition with no owner is **not mirrored and not deleted**; each candidate
   definition raises a Warning Event `CompositionsNotAttributed` naming it (no Ready reason). Teardown
   deletes the compositions the definition owns at a version it generated, and removes only the spoke
   mirrors of those; the one-definition case behaves as before.

   **A composition credited to the wrong remote definition (#822).** Before the fix above, a composition annotated for target B could be stamped with definition A's owner labels when A reconciled before B's status was written. The stamp is not repaired automatically: a recorded owner is authoritative (#795/#800), so the mirror never re-derives it, and a cluster that hit it keeps the wrong labels. Symptoms: deleting B keeps the composition (`kept 0 hub composition(s) owned by this definition`), and A's reflector keeps mirroring it to B's spoke.

   Detect it: the composition's `krateo.io/target` names a KubernetesTarget that is the `spec.deploy.targetRef.name` of exactly one definition, and that definition is not the recorded owner. (A target that no definition has as its own is a legitimate fan-out of the owner and is not listed.) `NS` is the namespace, `KIND` the generated resource (for example `portals.widgets.example.org`):

   ```sh
   kubectl -n "$NS" get "$KIND" -o json | jq -r \
     --slurpfile defs <(kubectl -n "$NS" get compositiondefinitions.core.krateo.io -o json) '
     ($defs[0].items | map({key: .metadata.name, value: .spec.deploy.targetRef.name}) | from_entries) as $t
     | .items[]
     | (.metadata.annotations["krateo.io/target"]) as $ann
     | (.metadata.labels["krateo.io/composition-definition-name"]) as $owner
     | select($ann != null and $owner != null and $t[$owner] != $ann)
     | ($t | to_entries | map(select(.value == $ann) | .key)) as $right
     | select(($right | length) == 1 and $right[0] != $owner)
     | [.metadata.name, "credited to " + $owner, "target " + $ann, "should be " + $right[0]] | @tsv'
   ```

   Against a fixture of two definitions (`target-a`, `target-b`) and four compositions, it lists only the one credited to the wrong definition (`s10-comp-b  credited to s10-remote-a  target target-b  should be s10-remote-b`); a correctly stamped one, a fan-out to a target no definition owns, and one with no annotation are not listed.

   Fix it by hand, per listed composition, naming the definition in the last column (both labels, to the definition's name and namespace):

   ```sh
   kubectl -n "$NS" label --overwrite "$KIND/s10-comp-b" \
     krateo.io/composition-definition-name=s10-remote-b \
     krateo.io/composition-definition-namespace="$NS"
   ```

   **The spoke's CRD is shared too (#802).** The generated CRD on a spoke is not dedicated to one
   definition: two remote definitions that generate one Kind and deploy to the same cluster share it,
   and removing it removes every instance of the Kind there. Deleting a remote definition therefore
   applies the rule a local delete applies on the hub (`kindReferencedElsewhere`): the whole CRD stays
   while another live, non-terminating remote definition of the same Kind (group and kind, any version,
   any namespace) deploys to the same cluster, and no version is removed from it. "The same cluster" is
   the cluster identity the KubernetesTarget reconciler records, `status.clusterID` (the UID of the
   cluster's kube-system Namespace), never the target's name: two KubernetesTargets with different names
   or namespaces that record one id are one spoke. The same target (namespace and name) is the same
   cluster without a lookup. A target that cannot be read, or has recorded no id, is not "a different
   cluster": the delete returns an error and the finalizer stays, with nothing deleted. While the CRD
   stays, the delete removes only the spoke instances it owns, by the rule the reflector's teardown uses
   for mirrors (a mirror of a hub composition it owns, or one carrying its owner labels); an instance
   that is another definition's, or whose owner cannot be told, stays. With nothing else of the Kind on
   the spoke it removes every instance, as before, because the CRD goes with them. No Ready reason is
   involved: the existing `TeardownAwaitingDecision` for an unreachable target is unchanged.

   **Orphan (#803).** Teardown applies the same decision the provider runtime applies
   (`meta.ManagementDecision(cd).May(managementpolicy.Delete)`). A remote definition annotated
   `krateo.io/deletion-policy: orphan` (or a value that is neither `delete` nor `orphan`, or a management
   policy without delete) is released by the mirror **before anything else**: it deletes no hub
   composition, garbage-collects no spoke mirror (so the spoke cdc finalizes no Helm release), and
   resolves and contacts no spoke, so an unreachable target cannot hold it. The release is logged at
   Info, recorded with audit action `composition.remote.orphan` (an `update` of the definition), and
   raised as a Normal Event `TeardownOrphaned` on the definition giving the number of hub compositions it
   owned and of spoke targets it left alone (counted from the hub only; `unknown` if they cannot be
   read). There is no Ready reason or condition for it. What is kept is no longer managed by anything:
   the hub compositions and spoke mirrors stay until someone removes them.

   **Abandoned target (#1077).** The mirror reads `core.krateo.io/abandon-remote-seed` by the same rule as
   the definition's own teardown (#779): a non-empty reason counts, and only for a target whose
   `kube-system` Namespace cannot be read. Such a target is skipped and its mirrors stay; every target that
   answers is cleaned, and the hub compositions the definition owns are deleted. Each skipped target gets
   a Warning Event `RemoteMirrorsAbandoned`; the released finalizer is recorded with audit action
   `composition.remote.abandon`. Without the annotation an unreachable target holds the finalizer.

2. **Mirror-CR vs direct-render.** *Recommended: mirror-CR* — reflect hub → a spoke `Composition`,
   let the spoke cdc render it. It reuses the entire projection stack and keeps the spoke
   self-healing. The alternative, *direct-render* (a hub reconciler renders the Helm release straight
   onto the spoke, no spoke cdc), is the **central remote-apply** model the multicluster design
   **explicitly rejected**; do not reopen it here.

3. **Hub CRD: served or authoring-only.** Served is the honest choice (you can `get/list` your
   desired Portals on the hub, status included) but means two live CRD versions to keep in lockstep
   across clusters (version skew risk — the same class of bug this codebase already fights, cf.
   `composition-version-management.md`). Authoring-only (validation schema, not a served API) is
   lighter but odd. Lean served; make hub↔spoke CRD-version reconciliation explicit.

4. **The tension to state plainly.** Pure projection wanted the *entire* instance lifecycle
   spoke-local (hub = bootstrap only). This model deliberately **moves the desired-state CR back to
   the hub** and adds an always-on hub reflector per remote instance. Rendering stays spoke-local;
   only intent + status cross the boundary. That is a real re-weighting of the projection decision —
   accepted here **for the transparency win** (same UX local/remote, a real reconcile loop, one fewer
   kind), but it should be an explicit, reviewed change to that decision, not a silent drift.

---

## 6. Migration from `RemoteInstall`

Mechanical, with a deprecation window:

- **Equivalence:** `RemoteInstall{ targetRef, chart, values }` ≡ `CompositionDefinition{ chart,
  deploy.targetRef } + Composition{ spec: values }`.
- **Shim (one release):** `remoteinstalls` stops calling `applyInstance` and instead reconciles *two*
  hub objects — the remote CD (as today) **and** a hub `Composition` from `spec.values` — mirroring
  their status up. The kind is marked deprecated; behavior is identical, so no data migration.
- **Remove (next release):** drop the `RemoteInstall` kind + controller; provide a one-shot converter
  (`RemoteInstall` → CD + `Composition`) for any that remain.

---

## 7. Open questions / risks

- **Dynamic watch of a runtime-generated Kind.** The reflector must start/stop watches as composition
  CRDs come and go on the hub. Feasible (informer per generated GVR, torn down on CD delete) but the
  fiddliest part; a v1 could fall back to resync-driven reflection (RemoteInstall parity) and add the
  watch as a fast-follow.
- **Spec ownership / drift on the mirror.** The hub reflector owns the spoke `Composition.spec`; an
  edit made directly on the spoke should be reverted from the hub. Define the conflict rule (hub
  wins) and whether the spoke mirror is labeled/annotated as reflector-managed to prevent foot-guns.
- **CRD version skew hub↔spoke.** If the hub serves the composition CRD, its served version(s) must
  track the spoke's as the chart version bumps. Reuse the version-management machinery; validate the
  skew case explicitly (it is exactly the class of wedge already seen in production).
- **Status fidelity.** How much of the spoke `Composition.status` (conditions, digest, version info,
  readback endpoints) is meaningful to project onto the hub, and how stale is acceptable.
- **Blast radius.** The reflector is a new always-on hub controller touching every remote
  composition. Size its concurrency + failure isolation so a single unreachable spoke can't stall the
  others (target-health already models reachability).

---

## Appendix — grounding (verified touchpoints)

- `RemoteInstallSpec{ TargetRef, Chart, Values }`, `DeploymentTarget{ TargetRef }`,
  `TargetReference{ Name }`, `KubernetesTargetSpec{ KubeconfigRef }` — `apis/compositiondefinitions/v1alpha1/types.go`.
- `remoteinstalls` controller: `Setup` = `For(RemoteInstall).Owns(CompositionDefinition)`;
  `applyInstance` = Get→Create-if-absent / else Update `spec`, **no instance watch** —
  `internal/controllers/remoteinstalls/remoteinstalls.go`.
- CD reconciler `Observe`/`Create`/`Update`/`Delete` (managed) —
  `internal/controllers/compositiondefinitions/compositiondefinitions.go:591/857/1027/1239`; the
  remote client swap at `~281-317`.
- Projection stack (`Connect`, `clusterkube.Remote`, `deploy.Deploy` onto the spoke, target health) —
  `remote-installer-proposal.md` §1, `multicluster-compositions.md` §3.
