# Core Provider Metrics Reference

This document describes the OpenTelemetry metrics emitted by `core-provider` and `provider-runtime`.

## Naming note

Metric names in code use dots. Prometheus usually normalizes them with underscores, and counters may appear with a `_total` suffix.
Histogram queries use the generated `_bucket` series, which is a cumulative count time series.
For average duration, use the generated `_sum` and `_count` series instead of `_bucket`.

## Metrics

| Metric | Type | Unit | Description | Emitted from | PromQL example |
|---|---|---|---|---|---|
| `provider_runtime.startup.success` | Counter | count | Provider started successfully. | `core-provider/main.go` | `sum(increase(provider_runtime_startup_success_total[1h]))` |
| `provider_runtime.startup.failure` | Counter | count | Provider startup failed. | `core-provider/main.go` | `sum(increase(provider_runtime_startup_failure_total[1h]))` |
| `provider_runtime.reconcile.duration_seconds` | Histogram | seconds | Total reconcile duration. | `provider-runtime/pkg/telemetry/metrics.go` | `histogram_quantile(0.95, sum by (le) (rate(provider_runtime_reconcile_duration_seconds_bucket[5m])))` |
| `provider_runtime.reconcile.queue.depth` | UpDownCounter | count | Current queued requests for the controller. | `provider-runtime/pkg/controller/queue_wait.go` | `max(provider_runtime_reconcile_queue_depth)` |
| `provider_runtime.reconcile.queue.wait.duration_seconds` | Histogram | seconds | Time spent waiting in queue before processing. | `provider-runtime/pkg/controller/queue_wait.go` | `histogram_quantile(0.95, sum by (le) (rate(provider_runtime_reconcile_queue_wait_duration_seconds_bucket[5m])))` |
| `provider_runtime.reconcile.queue.oldest_item_age_seconds` | Histogram | seconds | Age of the oldest queued item observed at enqueue/dequeue time. | `provider-runtime/pkg/controller/queue_wait.go` | `histogram_quantile(0.95, sum by (le) (rate(provider_runtime_reconcile_queue_oldest_item_age_seconds_bucket[5m])))` |
| `provider_runtime.reconcile.queue.work.duration_seconds` | Histogram | seconds | Time spent processing a dequeued item before `Done()`. | `provider-runtime/pkg/controller/queue_wait.go` | `histogram_quantile(0.95, sum by (le) (rate(provider_runtime_reconcile_queue_work_duration_seconds_bucket[5m])))` |
| `provider_runtime.reconcile.queue.requeues` | Counter | count | Total queue requeues grouped by reason. | `provider-runtime/pkg/telemetry/metrics.go` | `sum(increase(provider_runtime_reconcile_queue_requeues_total[1h]))` |
| `provider_runtime.external.connect.duration_seconds` | Histogram | seconds | Time spent reading external references. | `provider-runtime/pkg/telemetry/metrics.go` | `sum(rate(provider_runtime_external_connect_duration_seconds_sum[5m])) / sum(rate(provider_runtime_external_connect_duration_seconds_count[5m]))` |
| `provider_runtime.external.observe.duration_seconds` | Histogram | seconds | Time spent observing external resources. | `provider-runtime/pkg/telemetry/metrics.go` | `sum(rate(provider_runtime_external_observe_duration_seconds_sum[5m])) / sum(rate(provider_runtime_external_observe_duration_seconds_count[5m]))` |
| `provider_runtime.finalizer.add.duration_seconds` | Histogram | seconds | Time spent adding finalizers. | `provider-runtime/pkg/telemetry/metrics.go` | `histogram_quantile(0.95, sum by (le) (rate(provider_runtime_finalizer_add_duration_seconds_bucket[5m])))` |
| `provider_runtime.reconcile.requeue.after` | Counter | count | Reconcile returned `RequeueAfter`. | `provider-runtime/pkg/telemetry/metrics.go` | `sum(increase(provider_runtime_reconcile_requeue_after_total[1h]))` |
| `provider_runtime.reconcile.requeue.immediate` | Counter | count | Reconcile returned immediate `Requeue`. | `provider-runtime/pkg/telemetry/metrics.go` | `sum(increase(provider_runtime_reconcile_requeue_immediate_total[1h]))` |
| `provider_runtime.reconcile.requeue.error` | Counter | count | Reconcile returned an error and will be requeued. | `provider-runtime/pkg/telemetry/metrics.go` | `sum(increase(provider_runtime_reconcile_requeue_error_total[1h]))` |
| `provider_runtime.reconcile.in_flight` | Gauge | count | Number of reconcile operations currently running. | `provider-runtime/pkg/telemetry/metrics.go` | `max(provider_runtime_reconcile_in_flight)` |
| `core_provider_rbac_granter_shadow_total` | Counter | count | RBAC granter shadow passes (#812), by `result`: `match`, `missing`, `extra`, `missing_extra` (the grant core-provider would write versus the live `<release>-krateo-rbac` roles, rules as sets), or why no comparison was made: `skipped_remote`, `no_release_name`, `no_definition`, `terminating`, `inspector_unreachable`, `inspector_refused`, `inspector_error`. Counted in shadow and in write mode (in write mode the comparison is what the pass found BEFORE it wrote); shadow writes nothing. | `internal/controllers/compositiondefinitions/rbacgranter_reconciler.go` | `sum by (result) (increase(core_provider_rbac_granter_shadow_total[1h]))` |
| `core_provider_rbac_granter_clamp_total` | Counter | count | The clamp's verdict per shadow pass: `allowed`, `excepted` or `refused` (a `*` on the rbac or composition groups, refused unless `cdcRBACPolicy.exceptions` names the object). | `internal/controllers/compositiondefinitions/rbacgranter_reconciler.go` | `sum by (verdict) (increase(core_provider_rbac_granter_clamp_total[1h]))` |
| `core_provider_rbac_granter_shadow_atoms_total` | Counter | count | Rule atoms (apiGroup, resource, verb) that differ between the would-be grant and the live roles, by `class`: `missing_in_live`, `extra_in_live`. | `internal/controllers/compositiondefinitions/rbacgranter_reconciler.go` | `sum by (class) (increase(core_provider_rbac_granter_shadow_atoms_total[1h]))` |
| `core_provider_rbac_granter_render_duration_seconds` | Histogram | seconds | Duration of the granter's chart-inspector call. | `internal/controllers/compositiondefinitions/rbacgranter_reconciler.go` | `histogram_quantile(0.95, sum by (le) (rate(core_provider_rbac_granter_render_duration_seconds_bucket[1h])))` |
| `core_provider_rbac_granter_write_total` | Counter | count | RBAC granter write-mode passes (#812), by `result`: `granted` (marker `Granted` written or already in place), `refused` (the clamp, chart-inspector 400/422, or an object the granter must not touch: only the `Refused` marker is written), `namespace_pending` (a Role's namespace does not exist yet; no marker), `error`. | `internal/controllers/compositiondefinitions/rbacgranter_reconciler.go` | `sum by (result) (increase(core_provider_rbac_granter_write_total[1h]))` |
| `core_provider_rbac_granter_objects_written_total` | Counter | count | RBAC objects the granter persisted, by `kind` (ClusterRole, ClusterRoleBinding, Role, RoleBinding) and `verb` (`create`, `update`, `marker`, `release`, `delete`). A resync that changes nothing adds nothing. | `internal/controllers/compositiondefinitions/rbacgranter_reconciler.go` | `sum by (kind, verb) (increase(core_provider_rbac_granter_objects_written_total[1h]))` |
| `core_provider_rbac_granter_revoke_total` | Counter | count | Revocations after a composition was deleted (write mode), by `result`: `done`, `still_exists` (the live read found the composition; nothing revoked), `error`, `skipped_foreign` (an object carrying the owner key under a name the platform does not generate; never touched). | `internal/controllers/compositiondefinitions/rbacgranter_reconciler.go` | `sum by (result) (increase(core_provider_rbac_granter_revoke_total[1h]))` |
| `core_provider_inspector_kinds_role_writes_total` | Counter | count | Writes of the ClusterRole with the kinds of CRDs that chart-inspector may read (`chartInspector.kinds.mode` report or on), by `result`: `written` or `error`. | `internal/controllers/inspectorkinds/inspectorkinds.go` | `sum(increase(core_provider_inspector_kinds_role_writes_total{result="error"}[1h]))` |
| `core_provider_audit_records_total` | Counter | count | Audit records core-provider WROTE (#998), by `action` and `outcome` (`success`, `failure`, `denied`), and nothing else: no names, no namespaces. Incremented where the record is emitted, so a write that gets no record (counted in `core_provider_audit_excluded_total`) adds nothing. It counts records written, not delivered: against the log records a receiver counts (`event.name` = `audit`), the difference is what was lost on the way. Per process: it restarts from 0 with the pod. | `internal/tools/auditrec/auditrec.go` | `sum by (action, outcome) (increase(core_provider_audit_records_total[1h]))` |

## Notes

- The manager metrics endpoint on `:8080` still exposes controller-runtime defaults.
- The custom provider-runtime metrics are exported via OTLP when `--otel-enabled` is set.
- `core-provider` no longer hosts admission webhooks (since 2.0.0), so there are no webhook
  metrics: generated CRDs use `None` conversion and the composition-version label is stamped
  in-apiserver by a `MutatingAdmissionPolicy`, neither of which emits provider metrics.
- Avoid high-cardinality labels for queue metrics.
- **Is the audit export working?** (`otel.auditLogs`, #998) (1) stderr at start: INFO `audit records are exported over OTLP` with the
  `endpoint` (no credentials). (2) stderr when the endpoint cannot be reached: WARN `OTLP export failed` (`signal`, `errorClass`,
  `waiting`, `since`), once when it starts and then once an hour while it lasts; WARN `OTLP export works again` when it can be.
  (3) The metrics of the audit library's queue: `krateo.audit.queue.waiting` (records that wait or are being sent),
  `krateo.audit.queue.waiting.oldest_age` (seconds) and `krateo.audit.queue.not_sent` by `reason` (`queue_full`, `refused`,
  `too_large`, `shutdown`). A refusal writes no line, only this count. (4) At the exit, the last line is ERROR
  `audit records were not delivered before the process exited` when records remain, with their number in `notDelivered`.
