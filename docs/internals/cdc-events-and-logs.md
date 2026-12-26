---
type: Architecture
title: core-provider — what the CDC emits (events and logs)
description: Every Kubernetes Event and log line a composition-dynamic-controller instance produces, traced to the code that emits it across three modules, plus the ClickHouse predicates that select them. Written for alert authoring — each predicate was executed against a live cluster before being written here.
resource: ghcr.io/krateo-platformops/composition-dynamic-controller
tags: [internals, cdc, events, logs, observability, alerting, clickhouse]
timestamp: 2026-09-22T00:00:00Z
---

# What the CDC emits

One `composition-dynamic-controller` (CDC) Deployment exists per CompositionDefinition
version: core-provider renders it when the CompositionDefinition reconciles, and it watches
the one generated Kind. It is an ordinary Kubernetes controller, so it says what it is doing
on two channels — **Kubernetes Events** on the composition CR, and **log lines** on stderr —
and both reach ClickHouse as rows in `default.otel_logs`.

This file exists because writing a correct alert on those rows needs three things that are not
visible from the rows themselves: which module actually emits a given line, which fields are
constant across every CDC instance, and which of them the CDC shares with other Krateo
controllers.

Traced against `go/composition-dynamic-controller/` at engine 2.13.x. Counts were measured on a
live cluster (88.6M `otel_logs` rows, 7-day window) and are illustrative of shape and
order of magnitude, not of your cluster.

## The three modules that emit

| module | version | what it emits |
|---|---|---|
| `go/composition-dynamic-controller` | engine 2.13.x | the composition lifecycle — helm install/upgrade/uninstall, child teardown, graceful pause. 11 `Event` calls in `internal/composition/composition.go`. |
| `unstructured-runtime` | v1.4.0 | the generic reconcile loop (`pkg/controller/worker.go`). **Most Warning events come from here**, not from the CDC's own code. It also owns the JSON log handler (`pkg/logging/jsonhandler.go`). |
| `plumbing` | v1.14.3 | `kubeutil/event` builds the Event; `kubeutil/eventrecorder` creates the recorder. |

All three are in the repo-mcp-server corpus, so each claim below can be read at its source.

## Identity: there is no single "CDC" to filter on

Every CDC instance is a separate Deployment named `<plural>-v<major>-<minor>-<patch>-controller`
(`alerttroubleshooters-v0-2-42-controller`, `awsrdsstacks-v0-3-0-controller`). 44 of them ran on
that cluster. The OTel `ServiceName` column therefore holds a **different value per instance**, and
so do `k8s.container.name` and `k8s.deployment.name`. None of them select "the CDC".

Two fields are constant across every instance:

| channel | discriminator | why it is stable |
|---|---|---|
| logs | `JSONExtractString(Body, 'service.name') = 'composition-dynamic-controller'` | `serviceName` is a package constant (`main.go:49`) and the default of `--otel-service-name`; it is written into every structured line. Measured: one value across 74 distinct instances. Survives a dev build or a mirrored registry. |
| events | `JSONExtractString(Body, 'object', 'reportingComponent') = 'composition-dynamic-controller'` | passed to `eventrecorder.Create(ctx, cfg, "composition-dynamic-controller", nil)` in `main.go:242`. |

`ResourceAttributes['container.image.name'] = 'ghcr.io/krateo-platformops/composition-dynamic-controller'`
also works for logs and additionally catches the non-JSON lines (below), at the cost of breaking if
the image is pulled from a mirror or a dev registry.

## Kubernetes Events

### How one is built

`plumbing/kubeutil/event` constructs it — `Normal(reason, action, message)` or
`Warning(reason, action, err)`, where a Warning's message is `err.Error()` — and the recorder
calls `kube.Eventf(obj, related, type, reason, action, message)`. That is the **`events.k8s.io/v1`**
recorder, so `action`, `reportingComponent` and `reportingInstance` are all populated, which a
`core/v1` Event would leave empty.

In `otel_logs` an Event arrives under `ResourceAttributes['telemetry.source'] = 'k8s-events'` with
the watch object as JSON in `Body`:

```
object.reason              CompositionUpdated | CannotCreateExternalResource | …
object.action              Update | CreateExternalResource | …
object.type                Normal | Warning
object.message             the human-readable note (a Warning's is the error text)
object.reportingComponent  composition-dynamic-controller
object.reportingInstance   composition-dynamic-controller-<deployment>-<pod-suffix>
object.involvedObject      { apiVersion: composition.krateo.io/v<X-Y-Z>, kind, name, namespace }
```

`involvedObject.apiVersion` is always under `composition.krateo.io`, and `involvedObject.kind` is
the composition Kind — which is how an alert scopes to one blueprint.

### The CDC's own reasons

Emitted from `internal/composition/composition.go`; `action` here is a plain verb string rather
than one of the framework's action constants.

| reason | type | action | raised when |
|---|---|---|---|
| `CompositionCreated` | Normal | `Create` | the helm release was installed |
| `CompositionUpdated` | Normal | `Update` | the release was upgraded |
| `CompositionDeleted` | Normal | `Delete` | the release was uninstalled, was already absent, or was handed over to a new GVK version |
| `WaitingForParentRelease` | Normal | `Delete` | a composition rendered by a parent is deleted while the parent's Helm revision is not finished; it names the parent's release, revision and status (#1027, #1059). It also waits while the parent's release cannot be read, for 2 minutes after the deletion at most, and names the class of the refusal. When a later revision has the composition again, for example after a rollback, it waits until that revision is 5 minutes old, and then the release is kept for the composition that comes back (`CompositionDeleted` says so) |
| `ReleaseKept` | **Warning** | `Delete` | the composition is gone and its release stayed, because the parent's release could not be read, or the composition does not say which release rendered it; uninstall it by hand if the parent really removed the composition (#1027) |
| `ReleaseLost` | Normal / **Warning** | `Delete` | written on the **CompositionDefinition**: one of its compositions was deleted when its Helm release was already gone, and the controller deleted what its status records. It says how many objects were deleted, and names those that were kept, that do not carry the release's marks, that could not be read or deleted, that did not finish in time, or that could not be looked at again because the rights were released by an earlier pass. Warning when it names any but kept ones and those not looked at again |
| `ObjectsLeftOut` | **Warning** | `Observe`/`Delete` | an interrupted Helm operation was rolled back without objects whose kind or version the cluster no longer serves; it names up to 10 of them. The next upgrade goes forward from there. An object that is still wanted comes back when its kind does |
| `ObjectsShared` | **Warning** | `Reconcile` | objects of this chart carry the ownership marks of another Helm release that exists, or that could not be looked up (the text says which); it names up to 5 of them, and the other release only when it is in the same namespace: the log line of the same pass has the full names. Raised when the list changes (#1075) |
| `RepairedAgain` | **Warning** | `Reconcile` | the same path had to be repaired five times within an hour: another program writes it too, or the chart renders another value each time. It names up to 3 paths with their object, never a value or a key of a Secret's data; repeated once an hour while it lasts. `Ready` stays, because each repair works (#1092) |
| `ChildTeardownAbandoned` | **Warning** | `Delete` | finalizer-bearing children outlived `COMPOSITION_CONTROLLER_CHILD_TEARDOWN_GRACE` (default 5m) and the composition uninstalled anyway — external resources may be left behind |
| `ReconciliationGracefullyPaused` | Normal | `Observe`/`Update`/`Delete` | the graceful-pause annotation is set |

`ChildTeardownAbandoned`, `ReleaseKept` and `ReleaseLost` are the Warnings the CDC raises in its own right, and each reports a
consequence that nothing else will tell you about.

### The framework's reasons — shared, not CDC-specific

`unstructured-runtime/pkg/controller/worker.go` raises these. Every Krateo controller built on
that runtime raises the **same strings**.

| reason | type | typical action |
|---|---|---|
| `CannotObserveExternalResource` | Warning | `ObserveExternalResource` |
| `CannotCreateExternalResource` | Warning | `CreateExternalResource` |
| `CannotUpdateExternalResource` | Warning | `UpdateEvent` |
| `CannotDeleteExternalResource` | Warning | `DeleteExternalResource` |
| `CannotUpdateManagedResource` | Warning | `UpdateManagedResource` |
| `CannotSetConditions` | Warning | `UpdateManagedResource` |
| `CannotFetchManagedResource` | Warning | `FetchManagedResource` |
| `CannotInitializeManagedResource` | Warning | `ProcessEvent` |
| `CannotResolveResourceReferences` | Warning | `ProcessEvent` |
| `CannotPublishConnectionDetails` / `CannotUnpublishConnectionDetails` | Warning | — |
| `ReconciliationPaused` | Normal | `ProcessEvent` |
| `CompositionCreated` | Normal | `CreateEvent` |

**Pair every one of these with `reportingComponent`.** Measured over 7 days, a single reason spans
four controllers:

| `CannotObserveExternalResource` reported by | rows |
|---|---|
| `rest-dynamic-controller` | 22,140 |
| `composition-dynamic-controller` | 689 |
| `managed/compositiondefinition.core.krateo.io` (core-provider) | 624 |
| `managed/localresource.git.krateo.io` (git-provider) | 70 |

An alert on the bare reason is therefore ~97% *not* the CDC. The default
`sre-krateo-composition-reconcile-error` in the observability chart matches the bare reason and has
this property: it is a useful platform-wide reconcile-error signal, and it is not a CDC alert.

`reportingComponent` values follow two shapes: a plain component name for controllers on
unstructured-runtime (`composition-dynamic-controller`, `rest-dynamic-controller`), and
`managed/<kind>.<group>` for controllers on provider-runtime.

## Logs

### The handler

`main.go:176` builds
`logging.NewLogrLogger(logr.FromSlogHandler(logging.NewOTelHandler(level, os.Stderr, *otelServiceName)))`,
whose handler lives in `unstructured-runtime/pkg/logging/jsonhandler.go`. It writes **JSON on
stderr in the OTel log model**: `timestamp` as RFC3339Nano, the slog level as `level`, a sibling
`SeverityNumber`, and `service.name` (plus a legacy `service`) from `pkg/logging/otelbridge.go`.
`--debug` moves the floor from INFO to DEBUG.

A reconcile line carries, from `contextutils`:

```json
{"timestamp":"2026-09-22T08:34:16.656091041Z","level":"INFO",
 "msg":"External resource is up to date","service.name":"composition-dynamic-controller",
 "kind":"AlertTroubleshooter","apiVersion":"composition.krateo.io/v0-2-42",
 "name":"alert-troubleshooter","namespace":"krateo-system",
 "event":"observe","queuedAt":"2026-09-22T08:34:14.776802565Z",
 "traceId":"U-qNr4XDg","SeverityNumber":9}
```

`event` is the reconcile phase — `observe`, `create`, `update`, `delete` — and `kind` /
`namespace` / `name` identify the composition being reconciled.

### The severity is inside `Body`, not in the column

The OTel `SeverityText` and `SeverityNumber` **columns** are empty: measured 0 non-empty of
88,620,936 rows. The collector stores the controller's JSON as raw text in `Body` rather than
parsing it into the OTel fields, so severity is reached with
`JSONExtractString(Body, 'level') = 'ERROR'`.

### Four line shapes share one container

A CDC pod's stderr is not homogeneous. Over 7 days, 1,645,873 rows from CDC containers split as:

| shape | rows | example | comes from |
|---|---|---|---|
| structured JSON (above) | 551,384 | `{"timestamp":…,"level":"ERROR","msg":"Cannot create external resource",…}` | the controller, via unstructured-runtime's handler |
| Go stdlib `log` | 872,212 | `2026/09/22 08:34:43 INFO CDC Metrics Status initialized=false deploymentName=""` | the metrics heartbeat, and Helm's own `warning:` lines |
| klog (client-go) | 222,291 | `I0922 …] "Warning: unknown field \"spec.resources\""`, `E0922 …] "Unhandled Error" err="…"` | apimachinery, discovery cache, reflectors |
| Helm engine | (within the stdlib count) | `warning: cannot overwrite table with non table for …` | the Helm render |

The consequence for alerting: a `Body` substring match on `error` sweeps in klog's
`E0922 … "Unhandled Error"` and the field-validation warnings, which are steady background on a
healthy cluster. `JSONExtractString(Body, 'level') = 'ERROR'` selects only what the controller
itself decided was an error.

### The message vocabulary

`msg` is a fixed string per call site, so it is safe to match exactly. ERROR, over 7 days:

| `msg` | rows |
|---|---|
| `Cannot create external resource` | 34,400 |
| `Cannot observe external resource` | 8,740 |
| `Cannot fetch managed resource` | 64 |
| `Running controller.` | 23 |
| `Cannot reconcile external-create annotations after incomplete create` | 8 |
| `Cannot update external resource` | 3 |
| `Cannot update status` | 2 |

INFO, over 2 days — the lifecycle narration:

| `msg` | rows | meaning |
|---|---|---|
| `External resource is up to date` | 152,562 | the steady state: an observe found no drift |
| `Successfully requested update of external resource` | 3,251 | a helm upgrade was issued |
| `Successfully requested creation of external resource` | 12 | a helm install was issued |
| `Successfully requested deletion of external resource` | 34 | a helm uninstall was issued |
| `GVK version-migration handover detected; skipping uninstall so the new-version controller upgrades the release in place` | 34 | version migration, not a deletion |
| `Labels do not match composition definition` | 29 | the CR was skipped by this instance |
| `Starting controller` / `Controller ready.` / `Starting workers: 10` | 157/149/149 | startup |
| `Stopping controller; draining in-flight reconciles` / `All workers drained cleanly` / `Shutting down worker` | 149/139/1,480 | shutdown |
| `starting composition-dynamic-controller` | 157 | carries `version` and `commit` of the build |

A restart is visible either as `starting composition-dynamic-controller` appearing, or as the
startup/shutdown pair; `Shutting down worker` fires once per worker (10 by default), so it counts
workers, not restarts.

### `composition repaired again`: a line an alert may match

A **contract** like `composition refused` below, pinned by `repeatedrepair_test.go`. It is written together with the
event `RepairedAgain`, once per object and for up to 3 objects.

| key | value |
|---|---|
| `msg` | `composition repaired again` |
| `level` | `WARN` |
| `object` | the object that was repaired, as `apiVersion/Kind/namespace/name` |
| `paths` | its paths that were repaired again and again, never a value; none when the whole object is created or deleted each time. The keys of a Secret's data are left out |
| `repairs` | how many repairs within an hour it takes to be named |
| `kind`, `apiVersion`, `namespace`, `name`, `traceId` | the composition and the pass, as below |

### `composition refused`: a line an alert may match

The other messages on this page are diagnostics and may change. This one is a **contract**, pinned by
`refusedline_test.go` and `refusedline_envtest_test.go`; changing it is announced first.

| key | value |
|---|---|
| `msg` | `composition refused` |
| `level` | `INFO` |
| `reason` | the reason of `ChartRenderable=False`, for instance `ValuesSchemaViolation`; the list is in [ready-reasons.md](../ready-reasons.md) |
| `generation` | the composition's generation the pass judged |
| `kind`, `apiVersion`, `namespace`, `name` | the composition |
| `traceId` | the pass; it is a trace's id only with tracing on, otherwise a short generated one |

It is written once per pass that fails because the chart can't be rendered with the composition's values, so
it repeats with every retry. It carries no message: the condition has it.

It is not written:

- while the composition is being deleted, which needs no render;
- when a pass that found the chart refused still ends without an error;
- while chart-inspector gives no answer, for the first 5 minutes: that is normal while it is replaced.

## Selecting these rows in ClickHouse

Every predicate below was executed against that cluster before being written here; the count is what
it returned over 7 days. A zero means the condition did not occur in the window — it still proves
the clause parses and names real columns.

### Base scopes

```sql
-- CDC events
ResourceAttributes['telemetry.source'] = 'k8s-events'
  AND JSONExtractString(Body, 'object', 'reportingComponent') = 'composition-dynamic-controller'
-- 30,964

-- CDC structured logs
JSONExtractString(Body, 'service.name') = 'composition-dynamic-controller'
-- 551,384
```

### Verified predicates

| intent | predicate (appended to the matching base scope) | rows/7d |
|---|---|---|
| any CDC failure | `AND JSONExtractString(Body, 'object', 'type') = 'Warning'` | 2,880 |
| a composition will not install | `AND JSONExtractString(Body, 'object', 'reason') = 'CannotCreateExternalResource'` | 2,177 |
| a composition cannot be read back | `AND JSONExtractString(Body, 'object', 'reason') = 'CannotObserveExternalResource'` | 689 |
| children abandoned on delete | `AND JSONExtractString(Body, 'object', 'reason') = 'ChildTeardownAbandoned'` | 0 |
| scope to a namespace | `AND JSONExtractString(Body, 'object', 'involvedObject', 'namespace') = 'krateo-system'` | 28,775 |
| scope to one blueprint | `AND JSONExtractString(Body, 'object', 'involvedObject', 'kind') = '<Kind>'` | — |
| controller-level errors | `AND JSONExtractString(Body, 'level') = 'ERROR'` | 43,255 |
| one error class | `AND JSONExtractString(Body, 'msg') = 'Cannot create external resource'` | 34,415 |
| one reconcile phase | `AND JSONExtractString(Body, 'event') = 'observe'` | 493,363 |
| scope logs to one blueprint | `AND JSONExtractString(Body, 'kind') = '<Kind>'` | 10,094 for `AlertTroubleshooter` |

### Choosing a channel

Events are the better default. They are already scoped to the CDC by `reportingComponent`, they name
the composition in `involvedObject`, and they are far fewer — 30,964 against 1.6M log rows over the
same week — so a threshold over them is stable. Reach for the logs when the signal has no Event
behind it: the lifecycle `msg` strings, the reconcile phase, the startup/shutdown narration, and the
build stamp.

### Thresholds

`observe` runs continuously against every composition, so anything counting observes is a
high-rate signal and wants a threshold measured against the cluster's own baseline. The failure
reasons are the opposite: `ChildTeardownAbandoned` returned 0 over a week, and `above 1` is the
right reading of "this happened at all". Measure before choosing, with the same `count()` over a
7-day window used to build this table.

## Related

- `docs/internals/behavior.md` — the reconcile lifecycle these emissions narrate.
- `docs/internals/gotchas.md` — runtime pitfalls.
- `clickstack-chart/charts/krateo-observability/values.yaml` + `docs/alerts.md` — the default
  `sre-*` alert set, and the three rules that decide whether any Alert can fire.

## Profiling: `localhost:6060`, and nothing advertises it

Every CDC pod serves pprof, unconditionally — not behind `--debug`, not behind an env var:

```go
// composition-dynamic-controller/main.go:160
go func() {
    log.Println(http.ListenAndServe("localhost:6060", nil))
}()
```

**Heap-profile sampling is off by default** (core-provider #900): CPU, goroutine and block profiles
work as before, but `/debug/pprof/heap` has no sampled stacks, because the heap-profile buckets
grew with process age and made every GC costly. To re-enable it, set `GODEBUG=memprofilerate=524288`
on the controller container; the same applies to chart-inspector and core-provider.

**Bound to `localhost`.** Reachable only from inside the pod's network namespace.

That is the right security posture for an endpoint that dumps heap contents, and it is why nothing
exposes it: declaring a `containerPort` or a Service port for a localhost listener would advertise
an endpoint nothing in the cluster can connect to.

There **is** a per-controller Service — `<resource>-<apiVersion>-controller-service` — but it
carries exactly one port, `metrics`, pointing at `cdc.metrics.port`. 6060 appears in neither the
Service nor the Deployment's `containerPort` list, and that absence is consistent and correct rather
than an omission.

### The two ways in, and both are privileged

```bash
# 1. port-forward tunnels into the pod netns
kubectl port-forward -n krateo-system pod/<cdc-pod> 16200:6060

# 2. exec, if the image has curl or wget — not verified for every tag
kubectl exec -n krateo-system <cdc-pod> -- curl -s 'http://localhost:6060/debug/pprof/heap?debug=1'
```

**There is no Job-based path.** A pod elsewhere in the cluster curling the CDC's pod IP on 6060 gets
a connection refused — the listener is not on that interface. This is worth stating because the
refusal is indistinguishable from "this process serves no profiler", and a reasonable investigation
reaches that conclusion. On 2026-10-31 an in-cluster Job returned four refusals in 0–2 ms across
four CDC pods; the reporter's own words were **"four identical refusals look like evidence"**. A
consistent negative from a uniformly wrong instrument is *more* convincing than a single one, which
is exactly backwards.

### `?debug=1` gives the memory numbers without the pprof toolchain

```bash
curl -s 'http://localhost:6060/debug/pprof/heap?debug=1' | grep -E '^# (HeapSys|NumGC|TotalAlloc)'
```

`?debug=1` prefixes the text profile with the whole `runtime.MemStats` dump as `# Field value`
lines, in **bytes**:

| field | what it answers |
|---|---|
| `HeapSys` | the arena the process has reserved — the figure #247 tracks |
| `NumGC` | GC count, for sanity-checking a rate against uptime |
| `TotalAlloc` | lifetime allocated; `/1e9` for GB, `/uptime_hours` for GB/h |

So one `curl` answers the questions that otherwise need `/debug/pprof/heap` plus `go tool pprof`.
Note that a `TotalAlloc`-derived GB/h and a `go tool pprof -top` `of NNNGB total` are **not** the
same quantity, so do not compare one against the other across samples.

### Comparing samples: uptime is part of the measurement

`HeapSys` is stable **within** a process and **process-specific across** them. Four readings at
186.7 MiB across two processes looked like a settling value until a third process read 198.8 MiB at
a comparable uptime. Always report uptime beside the number, and do not compare a 5-minute-old
process against an hours-old one — that measures warm-up, and it will look like refutation or
confirmation depending only on which way it falls.
