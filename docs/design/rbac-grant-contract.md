---
type: Decision
title: "Contract: the RBAC grant marker between core-provider's granter and the composition controller"
description: The annotation keys, state and digest format on the <release>-krateo-rbac ClusterRole, the heartbeat Lease, and the three RBACComplete reasons of #812 stage 2. Contract and reason rows only; nothing writes or reads them yet.
resource: ghcr.io/krateo-platformops/composition-dynamic-controller
tags: [design, cdc, rbac, grant, contract, 812]
status: approved
timestamp: 2026-12-05T00:00:00Z
---

# Contract: the RBAC grant marker

Part of [#812](https://github.com/krateo-platformops/core-provider/issues/812), stage 2, PR 1 of 6. This
page and the three RBACComplete rows are the whole change: **nothing emits the reasons and nothing writes or
reads the marker yet.** The granter (PR 2 and 3) and the controller's wait path (PR 4) come later, and each
is written against the names below.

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
and no release emits them until PR 4 ships behind its flag. RBACComplete is not read by the parent
rollup (`childhealth.go` reads only a child's Ready), so none of the three changes a parent's verdict.

## Where the constants live

`go/composition-dynamic-controller/internal/rbacgrant`. core-provider and the controller are separate Go
modules and neither imports the other; plumbing was ruled out for this PR. This page is the shared
source: the controller's test pins its constants to the literals on this page, and the PR that adds the
granter to core-provider mirrors them and adds the same test.
