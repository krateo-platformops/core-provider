---
type: Decision
title: "Contract: the RBAC grant marker between core-provider's granter and the composition controller"
description: The annotation keys, state and digest on the <release>-krateo-rbac ClusterRole, the heartbeat Lease, the wait rule, and the three RBACComplete reasons of #812 stage 2. The controller reads them behind COMPOSITION_CONTROLLER_RBAC_GRANT=wait (default off); the granter writes them.
resource: ghcr.io/krateo-platformops/composition-dynamic-controller
tags: [design, cdc, rbac, grant, contract, 812]
status: approved
timestamp: 2026-12-29T00:00:00Z
---

# Contract: the RBAC grant marker

Part of [#812](https://github.com/krateo-platformops/core-provider/issues/812), stage 2. PR 1 added this
page and the three RBACComplete rows. PR 4 added the controller's wait path, which **reads** the marker and
the heartbeat and emits the reasons, only with `COMPOSITION_CONTROLLER_RBAC_GRANT=wait` (default off, never
rendered for a remote target). The granter (PR 2 and 3) writes them, and is written against the names below.

> **`COMPOSITION_CONTROLLER_RBAC_GRANT=wait` is not ready for use yet. Leave the variable unset.**
> `rbacGranter.mode` at `off` or `shadow` is fine.

## The marker

core-provider's granter writes every RBAC object first, and then annotates the cluster-scoped
ClusterRole `<release>-krateo-rbac` last. That annotation is the commit: a reader that sees it may assume
the objects it names exist.

| Annotation | Value |
|---|---|
| `rbac.krateo.io/grant-digest` | lowercase hexadecimal SHA-256, 64 characters, no prefix |
| `rbac.krateo.io/grant-state` | `Granted` or `Refused` |
| `rbac.krateo.io/grant-message` | free text; the reason, set with `Refused` |

The marker is on the ClusterRole and never on a RoleBinding: an older controller replaces a RoleBinding
from its desired copy and would erase the annotations on every pass, whereas it modifies a fetched
(Cluster)Role and keeps them.

## The heartbeat

The granter renews the coordination Lease `core-provider-rbac-granter` in core-provider's namespace. A
stale renewTime is what separates a grant that is merely pending from a granter that is not running.

The heartbeat is **fresh** while now is not after `spec.renewTime` + `spec.leaseDurationSeconds` (30 seconds
when the Lease sets none). A missing Lease, or one never renewed, is stale. The controller reads the Lease
only when the marker is not decisive, and reads a Lease it cannot read as an error, never as stale.

## The wait rule

The controller, once per pass and before any install or upgrade: reads the marker (one GET), computes the
digest, and

1. `Granted` and the digest equal: proceed. RBACComplete is `True`/`Applied`. The heartbeat is not read.
2. `Refused`, and the marker's digest equal (or absent): RBACComplete `False`/`GrantRefused` with the
   marker's message, Ready `False`/`Unavailable`. No install. (A `Refused` for another digest is stale, as below.)
3. Otherwise (no ClusterRole, no or another state, or another digest): not granted. The heartbeat stale, or
   the grant pending longer than 2 minutes: `Unknown`/`GrantorUnavailable`; else `Unknown`/`GrantPending`.
   No install. The pending window starts at the first not-granted pass and is the transition time of the
   stored RBACComplete condition, so a controller restart does not restart it.

A composition that is already Ready (a stored Ready=True) keeps it while not granted for the existing
5-minute grace (#577) from the same start, and is not reinstalled; after it, Ready is `Unknown`/`GrantNotSettled`
(the release is live and untouched, so it is not "setting up"). A composition not yet Ready is `False`/`Creating`.

While the grant is not in place (any of 2 and 3) ChartRenderable is `Unknown`/`GrantNotSettled`, because the
chart is rendered by the granter, not by the controller; a stored ChartRenderable `False` is kept. With a
matching grant it is `True`/`Renderable`.

## The RBACComplete reasons

| Marker or heartbeat seen | RBACComplete | Reason | Ready (existing rows only) |
|---|---|---|---|
| marker absent or digest differs, heartbeat fresh | Unknown | `GrantPending` | the converging reason (`Creating`) |
| `grant-state=Refused` | False | `GrantRefused` | `Unavailable` |
| heartbeat stale, or pending past 2 minutes | Unknown | `GrantorUnavailable` | converging; a composition already Ready keeps its Ready for the existing 5-minute grace |

**The reason value is the contract; the message is for people.** `GrantRefused`'s message names the refused
rules and the chart or release, but its wording and layout are not stable and must not be matched on, by
installer, the portal or anything else. The same holds for the `rbac.krateo.io/grant-message` annotation
that feeds it. Branch on the reason (and `grant-state`), never on text.

Ready gets no new row. The rows are in [ready-reasons.md](../ready-reasons.md); they are `Since: unreleased`
and a release emits them only where `COMPOSITION_CONTROLLER_RBAC_GRANT=wait` is set (PR 4). RBACComplete is not read by the parent
rollup (`childhealth.go` reads only a child's Ready), so none of the three changes a parent's verdict.

## Exceptions: one list, two readers

The chart value `cdcRBACPolicy.exceptions` has two consumers, and they read it almost alike.

- **The ValidatingAdmissionPolicy** renders the list into a CEL variable
  (`helm/core-provider/templates/cdc-rbac-policy.yaml`, the `exceptions` variable, `| default list | toJson`).
- **The RBAC granter** gets the same rendered list in the ConfigMap key `CORE_PROVIDER_RBAC_GRANTER_EXCEPTIONS`
  (`helm/core-provider/templates/configmap.yaml`, `| default list | toJson`), parsed by `ParseExceptions` and
  asked through `Exceptions.Admits` (`go/core-provider/internal/tools/rbacgrant/compute.go`).

What they share: the list, and an EXACT string match on `<Kind>/<namespace>/<name>/<release>`.

The one difference is where `<release>` comes from.

| Reader | `<release>` is | An object without a release |
|---|---|---|
| the policy | the written object's `meta.helm.sh/release-name` annotation | not exempt (the `exempt` variable is `false`) |
| the granter | the composition's release name | not applicable: it is given the release |

**The consequence.** The cdc's derived `<release>-krateo-rbac` roles are not helm-rendered and carry no
`meta.helm.sh/release-name` annotation. An entry naming one, for example `ClusterRole//foo-krateo-rbac/foo`,
is honoured by the granter but cannot exempt the cdc's own write of that role in the policy, for as long as
the cdc still self-grants.

- In shadow mode the granter's clamp verdict (`core_provider_rbac_granter_clamp_total`) can read `excepted`
  for a role whose cdc write the policy still warns on.
- The rule comparison itself is unaffected: both readers apply the same rules to the same rules.
- The policy's `matchConditions` (`cdc-service-account-shape`) admit only a request whose username is a cdc
  ServiceAccount (`<resource>-<version>`, with no `-controller` suffix, or `cdc-pool-<pool>`), and core-provider's own
  ServiceAccount is neither shape. So once core-provider writes the derived roles (stage 2 PR 5/6, #812),
  the policy is not evaluated for those writes and the difference goes away. Until then it is real.

### The list also grants (#942)

An object on the list is approved for both readers, and the granter reads it as what to grant for, not
only as what to let through. For the composition whose release equals the entry's `<release>`
(`Exceptions.Grant`, `go/core-provider/internal/tools/rbacgrant/compute.go`):

| Entry | The controller additionally gets, name scoped |
|---|---|
| `Role/<ns>/<name>/<release>` | `escalate` on `roles` (group `rbac.authorization.k8s.io`) with `resourceNames: [<name>]`, in a Role of `<ns>` |
| `ClusterRole//<name>/<release>` | `escalate` on `clusterroles` with `resourceNames: [<name>]`, in a ClusterRole |
| `ClusterRoleBinding//<name>/<release>` | `bind` on `clusterroles` with `resourceNames: [<roleRef.name>]`, in a ClusterRole |
| `RoleBinding/<ns>/<name>/<release>`, roleRef Role | `bind` on `roles` with `resourceNames: [<roleRef.name>]`, in a Role of `<ns>` |
| `RoleBinding/<ns>/<name>/<release>`, roleRef ClusterRole | `bind` on `clusterroles` with `resourceNames: [<roleRef.name>]`, in a Role of `<ns>` |

Nothing else widens. The permissions the excepted role CONTAINS are never granted (they can be far wider
than the controller needs, and a role whose rules another identity computes holds more than it does). An
entry of another release, or a malformed one, adds nothing, and the added rules are not wildcards, so the
clamp is unaffected.

#### The objects: `<release>-krateo-rbac-exceptions`

The exception grant is NOT written into `<release>-krateo-rbac`. It lives in objects of its own, written only
by the granter:

| Object | Exists when | Holds |
|---|---|---|
| ClusterRole `<release>-krateo-rbac-exceptions` | the release has a `ClusterRole` exception | the `escalate` rule on `clusterroles` |
| ClusterRoleBinding, same name | same | the ClusterRole, to the controller's ServiceAccount |
| Role `<release>-krateo-rbac-exceptions` in `<ns>` | the release has a `Role` exception in `<ns>` | the `escalate` rule on `roles` |
| RoleBinding, same name, in `<ns>` | same | the Role, to the controller's ServiceAccount |

The subject is the one the granter binds `<release>-krateo-rbac` to: the dedicated controller's ServiceAccount
(`<resource>-<version>`), or the pool's (`cdc-pool-<pool>`). For a release with `ClusterRole//a/rel`,
`Role/team/b/rel` and `Role/team/c/rel` that is: ClusterRole and ClusterRoleBinding `rel-krateo-rbac-exceptions`
(rule: `escalate` on `clusterroles`, `resourceNames: [a]`); Role and RoleBinding `rel-krateo-rbac-exceptions` in
`team` (rule: `escalate` on `roles`, `resourceNames: [b, c]`).

**Why separate.** Both writers, the granter and the composition controller (cdc), keep one provenance claim per
composition on `<release>-krateo-rbac` (`provenance.rbac.krateo.io/<uid>`, #814), and at settle a single-owner
object's rules become exactly the settling writer's set. The cdc's derivation has no escalate rule, so a rule
the granter alone adds there is removed by the cdc's settle and added back by the granter's next pass: with the
granter in `write`, the cdc self-granting and pruning `on`, it would flap on every pass. These objects have one
writer, which computes them from configuration alone, so there is nothing to settle against.

**Rules of these objects.**

- **Exact, not union.** They hold exactly the current grant. A removed exception removes its rule on the next
  pass; a namespace no exception reaches loses its Role and RoleBinding; a release with no exception left has all
  of them deleted. (Subjects are added and not removed, as for the shared binding: a retired controller's
  ServiceAccount no longer exists and the dangling-binding sweep retires a binding that names only such accounts.)
- **No provenance, not seen by #814.** They carry no `provenance.rbac.krateo.io/*` annotation and not the shared
  owner label (`owner.composition.krateo.io/<uid>`); their owner label is `exceptions.rbac.krateo.io/<uid>`. The
  prune and the shared revoke select by the shared label and by `OwnedName` (`*-krateo-rbac`), so neither sees
  them.
- **Revoked with the composition.** The granter's delete handling (`revokeFor`) revokes these objects by their own
  owner label beside the shared ones: deleted when no other composition of the same release owns them, otherwise
  the composition's key is removed. A grant that is refused (the clamp, a foreign object, a chart-inspector verdict)
  writes only the marker and leaves them as they are, as it leaves the shared rules.
- **Modes.** `write` writes them. `shadow` writes nothing and logs what it would write and whether the live objects
  match (`exceptionsWouldGrant...`, `exceptionsLive`). `off` does nothing.
- **Only the granter's.** An existing object of that name that helm owns, or that has no exception owner label, is a
  refusal (grant state `Refused`), never adopted: unlike the shared objects these are overwritten, not unioned, so
  adopting a foreign object would erase its rules. It is never deleted either.
- **Names.** The suffix `-krateo-rbac-exceptions` is not a suffix of any `<release>-krateo-rbac` (the shared
  objects' name), and the release is recoverable from the name, so two releases never share an exception name
  and no exception name equals a shared one. The protection is the shared name's and nothing weaker: a chart's
  `fullname` helper yields `<release>` or `<release>-<chart>`, so a chart would have to be NAMED
  `krateo-rbac-exceptions` (the shared name needs one named `krateo-rbac`) or hard-code the name; the granter
  refuses an object of that name that helm owns or that it did not write (the shared objects are only refused when
  helm owns them); and every delete requires the generated name, the exception owner label and no helm annotation.
  Neither name is enforced by a policy: a composition controller holds `*` on the rbac group and could delete or
  empty either (the granter's next pass restores it, exactly). What the admission policy adds, in `Deny`, is that
  a controller cannot WRITE a role carrying `escalate` unless that object is excepted, so it cannot forge an
  elevated exception role.
- **`bind` rides the same objects.** The writer treats the grant as a list of rules per scope (the ClusterRole, and a
  Role per namespace) and writes whatever `Exceptions.Grant` returns, exactly, so a name scoped `bind` rule is in
  `<release>-krateo-rbac-exceptions` with the escalate rules, has the same lifecycle (removed with its exception,
  revoked with the composition, shadow and off write nothing) and is never in `<release>-krateo-rbac`.

**The wait path.** The marker's digest (see "The digest") is a function of the composition, its definition and the
chart, not of the exception list, and the controller computes it for itself, so the exception list cannot be put
into it. The wait path is covered by ORDER: the granter writes the exception objects BEFORE the marker, and writes
no marker when any object (shared or exception) could not be written, so a controller that reads `Granted` with its
digest finds the exception grant in place. A change of the exception list alone changes no digest: the granter
applies it at its next pass (a core-provider restart, which a chart upgrade causes, re-reads the list and passes
over every composition; otherwise the resync is 30 minutes), and until then a controller that already passed the
wait is unaffected, as it is for any rule chart-inspector starts to report without the digest moving.

- **What `escalate` covers.** The apiserver reads the object name of the check from the request URL.
  A server-side apply (a PATCH) and an update name the object, so a `resourceNames` rule matches; a
  client-side POST create carries no name, so it does not (`TestRBACGranter942PostCreateIsNotCovered`
  pins this). A writer that creates an excepted role by POST is still refused "not currently held".
- **Bindings (`bind`).** Kubernetes' `BindingAuthorized` (`pkg/registry/rbac/escalation_check.go`) asks for
  verb `bind`, resource `clusterroles` or `roles` by the roleRef's kind, the roleRef's apiGroup and name, and
  the namespace of the BINDING (empty for a ClusterRoleBinding, so a RoleBinding to a ClusterRole is
  checked in the binding's namespace, which is why that rule lives in the Role of `<ns>`). The name comes
  from the request body, so a name-scoped `bind` covers a plain POST create, unlike `escalate`
  (`TestRBACGranter942BindListedBindingsArePostCreatableAndOthersAreNot`). The `bind` is on the ROLE, not on
  the binding: once a role is bindable, any binding to it by that controller is covered, and no other role is.
- **Where the roleRef comes from.** chart-inspector's `/resources` entry for a RoleBinding or
  ClusterRoleBinding carries an optional, additive `roleRef: {apiGroup, kind, name}`, read from the rendered
  manifest and from hook manifests. It is read by the key (resource, namespace, name): a ClusterRoleBinding has
  NO namespace (a cluster-scoped hook object is reported without one since #946), a RoleBinding has its own or
  the release namespace. Absent means unknown: an older inspector, a binding the manifest did not name, a
  roleRef that is not a Role or ClusterRole of the rbac group, a ClusterRoleBinding to a Role, or entries that
  disagree give no `bind`; the granter never guesses. The field is read only by `Exceptions.Grant`; `derive.go`
  and the parity table do not see it.

## Where the constants live

`go/composition-dynamic-controller/internal/rbacgrant`. core-provider and the controller are separate Go
modules and neither imports the other; plumbing was ruled out for this PR. This page is the shared
source: the controller's test pins its constants to the literals on this page, and the PR that adds the
granter to core-provider mirrors them and adds the same test.

## The digest

`rbac.krateo.io/grant-digest` is a function of eight inputs that the granter and the controller can each
read for themselves, so the controller can compare its own digest with the marker's without asking the
granter. Both sides MUST compute it exactly as below; a difference reads a correct grant as stale forever.

The digest covers the inputs, not the rules derived from them. The rules state their verbs per object name (see
[configuration](../configuration.md#what-the-derived-roles-allow)); a version that derives them differently from the same
inputs leaves the digest and the marker as they are, and the granter adds the new rules on its next pass.

**Inputs, in this order** (the order is part of the contract):

| # | Name | Source | Encoding |
|---|---|---|---|
| 1 | `compositionUID` | the composition's `metadata.uid` | as is |
| 2 | `compositionGeneration` | the composition's `metadata.generation` | decimal integer |
| 3 | `releaseName` | the composition's `krateo.io/release-name` label | as is |
| 4 | `definitionUID` | the CompositionDefinition's `metadata.uid` | as is |
| 5 | `definitionGeneration` | the CompositionDefinition's `metadata.generation` | decimal integer |
| 6 | `chartURL` | `spec.chart.url` | as is |
| 7 | `chartVersion` | `spec.chart.version` | as is |
| 8 | `chartDigest` | `spec.chart.digest` (optional) | as is; **absent is the empty string** |

**Encoding.** The preimage is the UTF-8 bytes of eight lines, one per input in the order above, each
`<name>=<value>` followed by a single line feed (`\n`), including after the last one. There is no other
separator, no quoting and no trimming. An absent optional input keeps its line with an empty value
(`chartDigest=` followed by the line feed), so "absent" and "empty" are the same thing and the line count is
always eight. None of the values can contain a line feed.

**Hash.** SHA-256 of the preimage, written as lowercase hexadecimal, 64 characters, no prefix (the format
above).

**Generation, and why it is an input.** A change of the composition's values bumps
`metadata.generation`, so it changes the digest and forces a regrant before an upgrade proceeds. That is
intended: the rules a chart renders can depend on values. The same holds for the definition's generation
(a chart bump).

**Golden vectors.** Each block lists the eight lines of the preimage and the expected digest. Both modules'
tests compute the digest of every block on this page and compare.

```digest-vector
compositionUID=6f1c2a9e-0d3b-4c7a-9a55-2b8f1e4d7c10
compositionGeneration=3
releaseName=portal-xk2ab
definitionUID=a1b2c3d4-0000-4000-8000-000000000001
definitionGeneration=7
chartURL=oci://ghcr.io/krateo/charts/portal
chartVersion=1.8.70
chartDigest=
sha256=e7a573f8dedb23fad13a226b2b70a6c9654c9914ecc5e233f894245bf671e388
```

```digest-vector
compositionUID=6f1c2a9e-0d3b-4c7a-9a55-2b8f1e4d7c10
compositionGeneration=3
releaseName=portal-xk2ab
definitionUID=a1b2c3d4-0000-4000-8000-000000000001
definitionGeneration=7
chartURL=oci://ghcr.io/krateo/charts/portal
chartVersion=1.8.70
chartDigest=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
sha256=c157c6ea252032698d5e531a59801466c0ff13f391a35ff4b943a760cc8882fd
```
