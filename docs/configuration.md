---
type: Configuration
title: core-provider — configuration
description: The whole config surface — chart values for the engine, chart-inspector and every spawned CDC, the env ConfigMap contract, and the CDC asset templates.
resource: oci://ghcr.io/krateo-platformops/charts/core-provider
tags: [helm-values, env, configmap, cdc]
timestamp: 2026-08-07T00:00:00Z
---

# Configuration

Everything is driven by [`helm/core-provider/values.yaml`](../helm/core-provider/values.yaml)
(fully typed by [`values.schema.json`](../helm/core-provider/values.schema.json) —
comments in `values.yaml` carry the operational rationale and are worth reading
verbatim). The chart configures **three things**: the engine Deployment, the
chart-inspector Deployment, and the asset templates every spawned CDC is rendered
from.

## Engine (top level)

| Value | Default | Notes |
|---|---|---|
| `image.registry/repository/tag` | `ghcr.io` / `krateo-platformops/core-provider` / `""` | Empty tag → chart `appVersion`. |
| `global.imageRegistry` | `""` | Replaces the registry **host** of every image in the chart (engine, chart-inspector, CDC) — one value for mirrored / air-gapped installs; repository paths are preserved. |
| `resources` | requests `500m`/`512Mi`, limit mem `2Gi`, **no CPU limit** | Cold start reconciles every `CompositionDefinition` at once; <2Gi OOM-kills on a real umbrella, and a CPU limit throttles the reconcile loop to zero progress (measured — see the values.yaml comment). |
| `livenessProbe` / `readinessProbe` | TCP `:8080` | The binary has no `/healthz` yet; the always-bound metrics port is probed. |
| `leaderElection.enabled` | `true` | One reconciling replica. A rolling update overlaps the old and new pod even at `replicaCount: 1`, and without the Lease both reconcile and restart every cdc after each other (#382). Required at `replicaCount>=2`; grants Lease RBAC when on. |
| `podDisruptionBudget` / `topologySpreadConstraints` | off / `[]` | Rendered only when meaningful (`replicaCount>1`). |
| `terminationGracePeriodSeconds` | `75` | Must hold the whole exit: the manager's 30s drain, the release of its Lease, the audit records (15s), metrics, traces and logs. The sum is beside the value. |
| `strategy` | `{}` | The engine Deployment's strategy. Empty: not rendered, so Kubernetes' default applies (the new pod starts beside the old one, which needs room for one more pod). `rollingUpdate: {maxSurge: 0, maxUnavailable: 1}` replaces the pod in place, which fits a full pod quota; a new pod that cannot start then leaves no engine running. |
| `priorityClassName` | `""` | PriorityClass of the engine's pod. Empty: not rendered. The class must exist. It does not bypass a `ResourceQuota`. |
| `env` | `CORE_PROVIDER_DEBUG: "false"` | Extra engine env, rendered into the env ConfigMap. |

## OpenTelemetry (`otel.*`) — engine AND every CDC

Default **off**: with `otel.enabled=false` the deployments emit no `OTEL_*` env and
are byte-identical (no churn). `otel.enabled=true` streams metrics+traces
(`otel.tracing`) to `otel.endpoint` — empty endpoint defaults to the node-local
daemonset collector in the release namespace. Logs are always-on structured JSON on
stderr regardless; `otel.logs=true` (default false, needs `otel.enabled`) also exports them over
OTLP, for core-provider and every CDC alike (`OTEL_LOGS_ENABLED`). An
explicit `OTEL_LOGS_ENABLED` under `env` or `cdc.env` still wins for that one process. Metric catalog:
[`go/core-provider/telemetry/metrics-reference.md`](../go/core-provider/telemetry/metrics-reference.md).

**Switching `otel.enabled` on for a platform that already has compositions** writes one Helm revision, with the pre- and
post-upgrade hooks, for each composition that has `*.krateo.io` children, all within one pass: with `otel.tracing` (default
`true`) the composition controller renders a `krateo.io/traceparent` marker onto every such child, and a child that does not carry
one yet is written ([#999](https://github.com/krateo-platformops/core-provider/issues/999)). The children's content does not change.
Set `otel.tracing=false` to avoid it.

### Audit records (`otel.auditLogs`)

Controller **audit records** are exported over OTLP, as log records with `event.name` = `audit`, by core-provider and by every
composition controller, **on their own**: they do not need `otel.logs`. `otel.auditLogs` (`OTEL_AUDIT_LOGS_ENABLED`) gives
them a dedicated OTLP logger provider, so the log stream stays on stderr. (Since `otel.auditLogs` exists, 2.13.97, no audit record
depends on `otel.logs`.) **It is `true` by default (#998) and rendered only under
`otel.enabled`**: with telemetry off the chart renders exactly what it did before. An explicit `OTEL_AUDIT_LOGS_ENABLED` under
`env` or `cdc.env` still wins for that process; set `otel.auditLogs=false` to keep them off.

- **The endpoint must accept OTLP logs.** A collector with pipelines for metrics and traces only refuses the records (404 or 400),
  and the metric `krateo.audit.queue.not_sent` counts them (below). Volume: one record per object changed, none for unchanged ones.
- **Records go through a queue in the process** and are sent one request after the other, at most 256 records each. While nobody
  answers, as while a collector's pod is replaced, or the answer asks to try again (429, 502, 503, 504), the same request is sent
  again, at pauses that grow up to 5 seconds, until it is taken. The records go out unchanged, so a receiver that took them and broke
  off before it answered can recognise the second copy. Any other refusal is final, and those records are counted as not sent.
- **Limits of the queue:** 20,000 records, and 8 MiB in a dedicated composition controller, 16 MiB in a pool and in core-provider.
  When it is full, the write of a record waits up to 200 ms for room; a record that still finds none is counted as not sent.
- **How to check that it works.** Each process writes to stderr, through its normal logger:
  - at start, INFO `audit records are exported over OTLP`, with `endpoint` (no credentials, no headers);
  - when the endpoint cannot be reached, WARN `OTLP export failed` with `signal` (`audit`), `errorClass` (`refused_connection`,
    `no_such_host`, `timeout`, `unavailable` or `other`), `waiting` (records in the queue) and `since`: once when it starts, then once
    an hour while it lasts;
  - when it can be reached again, WARN `OTLP export works again` with `signal`, `since` and `waiting`.
  The messages are fixed text, the same in core-provider and in the composition controller (alert on them). A refusal writes no line
  while the process runs: watch the counter.
- **Metrics** (with `otel.enabled`), the same names in every process:
  - `krateo.audit.queue.waiting`: the records that wait or are being sent; `krateo.audit.queue.waiting.oldest_age`: the age of the
    oldest one, in seconds. Both go back to 0 when everything was sent.
  - `krateo.audit.queue.not_sent`: records that were not sent, by `reason`: `queue_full`, `refused`, `too_large` or `shutdown`.
  - `core_provider_audit_records_total` and `composition_audit_records_total`: audit records **written**, per process, by `action`
    and `outcome`. Compare them with the audit records the receiver counts (`event.name` = `audit`).
- **Exit.** Whatever ends the process (a normal stop, a lost Lease, an error), it stops changing the cluster, keeps sending for up to
  15 seconds, and then exports its metrics, the queue's included. If records remain, the last line is ERROR
  `audit records were not delivered before the process exited`: `notDelivered` says how many of the records written since the start
  were not taken. The time for this is part of `terminationGracePeriodSeconds` and `cdc.terminationGracePeriodSeconds`; the sum is
  beside each value in the chart's `values.yaml`.

The endpoint can be read from a composition controller's pod: `OTEL_EXPORTER_OTLP_ENDPOINT` is an entry of its `env` whenever one is
configured. One set in `cdc.env` wins over `otel.endpoint` and over the agent on the node. The pod label
`krateo.io/controller-version` is the chart's app version: the core-provider version that rendered the pod. It doesn't show an image
tag set in `cdc.image.tag`. Which program is running is in `service.version` of its telemetry.

## `apiRefRBAC.*` — authorization for `apiRef` status projection

On by default; **requires** authn's serviceaccount strategy (CRD
`serviceaccount.authn.krateo.io`) and snowplow — disable on clusters without them.

| Value | Default | Notes |
|---|---|---|
| `apiRefRBAC.enabled` | `true` | Auto-generate the RBAC that authorizes a definition's `apiRef` RESTAction reads (snowplow `GET /rbac` read-set). |
| `apiRefRBAC.snowplowUrl` / `authnUrl` | `""` | Empty derives `http://snowplow.<ns>.svc.cluster.local:8081` / `http://authn.<ns>...:8082` at render time. |
| `apiRefRBAC.authnNamespace` | `""` (release ns) | Where allowlist mappings are created (where authn watches) — becomes `COMPOSITION_AUTHN_NAMESPACE`. |
| `apiRefRBAC.group` | `krateo:core-provider` | The engine's own nominal group. |
| `apiRefRBAC.tokenAudience` / `tokenExpirationSeconds` | `authn` / `3600` | The projected-token contract. |

The engine's own allowlist mapping is provisioned **at runtime**, not as a chart CR — the
authn CRD is installed later in a platform bootstrap. Every reconcile of a definition with
an `apiRef` ensures it: until the CRD is there the definition reads
`AuthnMappingApplied=False/AuthnNotInstalled`, and a mapping deleted later is written again.

## `cdcRBACPolicy.*` — bounding what a composition controller writes on RBAC kinds (#812, stage 1)

A composition controller (cdc) installs a chart under its own ServiceAccount, and its static ClusterRole
holds `*` on `rbac.authorization.k8s.io` and `composition.krateo.io`, so it can create a role holding
anything and bind it to anyone. Kubernetes RBAC cannot bound that (`escalate` cannot be scoped on a
create, because the request has no name yet), so the chart ships two `ValidatingAdmissionPolicy`
objects, `<fullname>-cdc-rbac-roles` (Role, ClusterRole) and `<fullname>-cdc-rbac-bindings`
(RoleBinding, ClusterRoleBinding), each with a binding, for CREATE and UPDATE
(`helm/core-provider/templates/cdc-rbac-policy.yaml`).

**Who it applies to.** Only a request whose user is a cdc ServiceAccount in the release namespace:
`system:serviceaccount:<release namespace>:<resource>-<version>` (a dedicated controller's ServiceAccount; its Deployment is `<resource>-<version>-controller`, the ServiceAccount has no suffix) or
`...:cdc-pool-<pool>` (a pool). core-provider's own ServiceAccount is neither shape and is never matched.

**What it refuses**

| Object | Refused |
|---|---|
| Role, ClusterRole | a rule with the verb `escalate`, `bind` or `impersonate`; verbs `*` on `rbac.authorization.k8s.io`; `*` resources or `*` verbs on `rbac.authorization.k8s.io` or `composition.krateo.io`; apiGroups `*`; a ClusterRole with an `aggregationRule` |
| RoleBinding, ClusterRoleBinding | a roleRef to the ClusterRole `cluster-admin`, `admin` or `edit` (or no readable roleRef); a subject that is a `system:` User or Group other than `system:authenticated`, a ServiceAccount of `kube-system`, `kube-public` or `kube-node-lease`, a ServiceAccount with no namespace, or a subject of an unknown kind |

Anything the expression cannot read refuses: an expression error is a denial (`failurePolicy: Fail`).

**What CEL cannot see.** A binding's roleRef names a role the request does not carry, so a binding to a
ClusterRole with dangerous rules is caught only for the three built-ins above, by name. Any other
ClusterRole is judged when the cdc writes it (the first policy), not when it is bound. A ClusterRole's
`aggregationRule` pulls rules in from other roles at runtime and cannot be inspected, so a cdc may not write one. A role no cdc writes is
never inspected. The subject rule is a deny list of privileged principals, not an allow list: no
measurement of the subjects charts bind exists yet, so an allow list would be a guess.

| Key | Default | Meaning |
|---|---|---|
| `cdcRBACPolicy.actions` | `Warn,Audit` | The bindings' `validationActions`: `Warn,Audit` (nothing is refused; each violation is a client warning and an audit annotation), `Warn`, or `Deny`. |
| `cdcRBACPolicy.exceptions` | `[]` | Objects exempt from every clause, each `<Kind>/<namespace>/<name>/<release>`. |

Roll out in `Warn,Audit`, settle what it reports (a chart change or an exception each), then set `Deny`. Two things
to know when you read the reports:

- **They show writes, not what exists.** A role nobody writes in that time is not reported, so an empty report
  after a quiet week proves nothing. Let every composition go through an upgrade, or check the existing roles
  against the table above.
- **The derived `<release>-krateo-rbac` roles are not among the violations.** They name their verbs, and for `*` they
  would have to come from a controller older than 2.13.176: such rules stay until they are pruned (`rbacGranter.prune`),
  because the writers only add. `rbacGranter` does not have to be switched on before `Deny`.

**No parameter object.** The release namespace and the exceptions are rendered into the policy itself as
CEL literals, so there is nothing to delete or edit that could widen or break it, and the policy cannot
refuse RBAC writes for anyone because an object is missing (a parameter ConfigMap would have: the
apiserver resolves a parameter before it evaluates the policy's service-account match). The trade-off: an
exceptions change is a `helm upgrade` that re-renders the policy, and stage 2 (exceptions generated from
chart-inspector) needs core-provider to own the policy object or regenerate it.

**Exceptions.** An entry names the object's Kind, namespace (empty for a cluster-scoped Kind), name and
Helm release, and the release must equal the object's `meta.helm.sh/release-name` annotation, so an
exception is scoped to the chart release that renders the object and is not a general allowance:
`ClusterRoleBinding//cluster-admin-binding-krateo-system/portal`. Set them with
`cdcRBACPolicy.exceptions`.

**ClusterRoles with an aggregationRule.** Charts deployed as compositions may render them: `kyverno` does
(`kyverno:admission-controller`, `kyverno:background-controller`, `kyverno:cleanup-controller` and
`kyverno:reports-controller`), and so does `oasgen-provider` (its `-backfill` role). A composition that
writes one is refused under `Deny` unless it has an exception, `ClusterRole//<name>/<release>` per role.
Before you set `Deny`, list the ClusterRoles on your cluster that have one:

```sh
kubectl get clusterroles -o json | jq -r '.items[] | select(.aggregationRule) | .metadata.name'
```

The built-in `admin`, `edit` and `view`, and roles installed outside a composition, are in that list too.
The policy does not affect them.

**Charts that bind `cluster-admin`.** A composition whose chart binds a group or user to `cluster-admin`
is refused under `Deny`. For example, the portal chart binds the Group `admins` that way when
`enableAdminUser` is `true`. Prefer a chart version or setting with scoped roles. If you do need an
exception, name that one release and binding, never `cluster-admin` generally.

**Remote targets.** The policy lives on the cluster that runs the controllers. It is not in the
target chart, so a remote target's controllers are not yet covered.

## `rbacGranter.*` — core-provider writes the derived RBAC (#812 stage 2, #989)

`rbacGranter.mode` (`CORE_PROVIDER_RBAC_GRANTER_MODE`) is `off` (default), `shadow` (compute and compare, write
nothing) or `write` (write each local composition's `<release>-krateo-rbac` roles and bindings, then the commit
marker). The modes are described next to the value in `helm/core-provider/values.yaml`; the marker and the wait rule
are in `docs/design/rbac-grant-contract.md`. Remote-target compositions are skipped in every mode: they have no marker.

> **`COMPOSITION_CONTROLLER_RBAC_GRANT=wait` is not ready for use yet. Leave the variable unset.**
> `rbacGranter.mode` at `off` or `shadow` is fine.

### Switching an existing platform over

This is the order for later, when `wait` is ready for use (see above), one rollout each:

1. Set `rbacGranter.mode: write`. The composition controllers still create their own roles (their
   `COMPOSITION_CONTROLLER_RBAC_GRANT` is unset), so nothing waits for the granter yet.
2. Wait until every local composition is `Granted` (the command below lists the ones that are not).
3. Only then set `COMPOSITION_CONTROLLER_RBAC_GRANT=wait` (through `cdc.env`). With `wait`, a composition whose
   ClusterRole has no `Granted` marker for the inputs of this pass is not installed or upgraded, and after 5 minutes its
   `Ready` goes `Unknown/GrantNotSettled`. Setting `wait` first would put every composition the granter has not reached
   yet in that state.

Which compositions are still missing a marker (needs `kubectl` and `jq`; run it until it prints nothing):

```sh
granted=$(kubectl get clusterroles -o json | jq -c '[.items[]
  | select(.metadata.annotations["rbac.krateo.io/grant-state"] == "Granted") | .metadata.name]')
for r in $(kubectl api-resources --api-group=composition.krateo.io -o name); do kubectl get "$r" -A -o json; done |
  jq -r --argjson granted "$granted" '.items[]
    | (.metadata.labels["krateo.io/release-name"] // "") as $rel
    | select(($rel + "-krateo-rbac") as $cr | $granted | any(. == $cr) | not)
    | "\(.kind) \(.metadata.namespace)/\(.metadata.name)\trelease=\($rel)"'
```

A line with an empty `release=` is a composition whose controller has not written `krateo.io/release-name` yet. A
`Refused` marker is listed too (read its `rbac.krateo.io/grant-message`). Compositions of remote targets are always
listed; they never get a marker. A composition whose spec has just changed is listed until the granter has looked at the
new generation, because the marker is valid for exactly one set of inputs.

### When the granter looks at a composition

A composition is looked at when it is created, when its spec changes (`metadata.generation`), when
`krateo.io/release-name` appears or changes (the composition controller writes it after the composition exists, so
the first look often finds none), when a definition for its Kind appears after a look that found none, when the
ServiceAccount that serves its Kind changes, and when it is deleted (write mode). Changing any other label or
annotation does not cause a look, and neither do the granter's own writes: it watches compositions, not roles. A
look that cannot finish is repeated on a timer: 30 seconds when a namespace of the chart does not exist yet
(`namespace_pending`) or chart-inspector did not answer, 5 minutes when the roles the controller wrote do not exist
yet (shadow mode), 30 minutes when nothing is wrong (the resync). After a restart or a switch to `write`, every
composition gets its first look at once; those that wait for a namespace get their marker about 30 seconds later.

### Reading `Ready` and `Granted`

- `Ready` can come up to about 30 seconds before `Granted`. A chart that creates its own namespace is
  `namespace_pending` until the controller has created it, and the marker is written only when every Role of the
  grant can be written.
- `Granted` means the controller's derived permissions are in place. It does not mean the install succeeds. A chart that
  binds the ClusterRole `edit` is `Granted`, and the admission policy of `cdcRBACPolicy` can still refuse the binding.
  Read the composition's `Ready` for that.
- In `write` mode without `wait`, the controller and the granter both create the derived Role, so one of them can log
  "already exists" once. The next look is clean.

## `compositionTypePolicy.*` — number-or-string fields (#776)

A `values.schema.json` field declared as `oneOf`/`anyOf` of `{type: number}` and `{type: string}`
(a Kubernetes quantity, a threshold written `0.8` or `"80%"`) is an **untyped** field in the generated
CRD: the apiserver cannot express "a number or a string" in a CRD (a CEL rule on an untyped node is
refused, and one below an array's items or a map's values is over the cost budget). core-provider
generates one `ValidatingAdmissionPolicy` (`failurePolicy: Fail`) and binding per composition CRD
version that has such fields, named `krateo-nos-<crd>-<version>` and labelled
`krateo.io/managed-by: core-provider-number-or-string`. They refuse a boolean, an object or an array
at those paths on CREATE and UPDATE of the main resource, never on `status`. They are removed when the
version is pruned or the definition is deleted. A `{integer, string}` union is a native
`x-kubernetes-int-or-string` and needs no policy.

The same holds for a `type` written as a JSON array (#784): `["string","number"]` or
`["string","number","boolean"]` (controller-render-service's `resources.*` and `env.*`). crdgen keeps only
the first member of such an array (`type: string`) and the CRD would refuse the number or the boolean the
chart accepts, so the field is untyped and the policy admits **exactly the authored kinds**
(`type(v) in` the CEL types of number, integer, string, boolean, null, object, array), with a message such as
`spec.env.* must be a number, a string or a boolean`. An array that is exactly `{integer, string}` (null
ignored) stays native int-or-string, `["boolean","null"]` stays a nullable boolean, and an array on a node
that has `properties`, `items` or `additionalProperties` of its own is left to crdgen. A narrowing that
remains (crdgen's `AcceptanceNarrowed` warning) is written to the controller log when the CRD is generated.

| Key | Default | Meaning |
|---|---|---|
| `compositionTypePolicy.actions` | `Deny` | The binding's `validationActions`: `Deny`, `Warn` or `Warn,Audit` (a typed enum; any other value fails the chart's schema). |

To roll out in observe mode, install with `Warn` or `Warn,Audit`, read the warnings and audit events,
then set `Deny`. The chart passes the value to the controller as `COMPOSITION_TYPE_POLICY_ACTIONS`;
set the chart value, not the env key (the chart's `env` map is open, so a mistyped key there would be
accepted and ignored; setting `COMPOSITION_TYPE_POLICY_ACTIONS` in `env` fails the render). A
policy addresses every property by index (`'name' in m`, `m['name']`), so any property name is checked,
a `-`, `.`, `/`, `__`, a reserved word or a leading digit included (Kubernetes' escaping, `__dash__`,
is accepted in a policy but never fires, measured on 1.36). What the policy does **not** reach is a
number|string union inside a `oneOf`/`anyOf` that is not itself the union, a `not`, an
`if`/`then`/`else`, `patternProperties`, `additionalItems`, a tuple `items` or `dependencies`: such a field
is untyped and accepts any value, and the `NumberOrStringPolicyChecked` message names each ("N field(s)
accept any value because the policy cannot name where they are: ..."). A policy whose CEL does not
type-check is reported on the CompositionDefinition (condition `NumberOrStringPolicyChecked`).

## `chartInspector.*`

Its own image (`krateo-platformops/chart-inspector`, tag tracks `appVersion`),
replicas/HPA/PDB, probes (**must** stay on `:8081` — the server listens there; `:80`
probes liveness-killed every pod, observed live), `service.port: 8081`, and generous
CPU (`requests: 1`, `limits: 2`) because it renders whole umbrellas inside
core-provider's ~30s `/rbac` timeout. `env.HOME=/tmp` works around Helm's
writable-home requirement.

### `chartInspector.kinds` — the kinds chart-inspector may read

A chart can look up anything in the cluster while it is rendered, so chart-inspector may by default read every kind.
With a list it reads only kinds that are named.

Use `report` for now. With `on`, a kind that an administrator still has to name is shown with a general reason; a later
version gives it a reason of its own.

| Key | Default | Notes |
|---|---|---|
| `chartInspector.kinds.mode` | `off` | `off`: every kind. `report`: still every kind, and it is logged and counted what `on` would not allow. `on`: the kinds of the list and the kinds of the cluster's CRDs. |
| `chartInspector.kinds.additional` | `[]` | More kinds for the list, by API group and plural name. Needed for APIs of another API server, such as `metrics.k8s.io`: they have no CRD. |

```yaml
chartInspector:
  kinds:
    mode: "on"
    additional:
      - apiGroup: metrics.k8s.io
        resources: [nodes, pods]
```

- **Kubernetes' own kinds** stand in the chart by name, without their subresources. **Secrets are among them:** a chart
  that brings or looks up a Secret could not be rendered otherwise.
- **The kinds of CRDs** stand in a second ClusterRole, `<release>-chart-inspector-<namespace>-crds`, which core-provider
  writes: the plural names of all CRDs, for get, list and watch. It is updated about a second after a CRD comes or
  goes, and CRDs that come together share one write. Before core-provider starts the controller of a new definition, the
  definition's kind is in it. A change by hand is undone. 5,000 CRDs fit.
- **Until a kind is in it** the composition waits: `ChartRenderable` is `False` with reason `InspectorUnavailable`, and
  the message begins with "waiting until chart-inspector may read". An installed composition keeps its `Ready` for 5
  minutes meanwhile, a new one stays `Creating`. While core-provider is down, the kinds of new CRDs wait.
- **A kind of another API server** that nobody listed is refused, with the kind and this setting in the message.
- **A kind the cluster doesn't have** is answered as before. Helm refuses the lookup, unless the chart asks
  `.Capabilities.APIVersions.Has` first.
- **Start with `report`.** It writes the second role already, so the change to `on` leaves no gap. Straight from `off` to
  `on`, chart-inspector lacks the kinds of CRDs until the new core-provider has started (12 seconds in a test), and
  compositions that are checked in that time can be `Unavailable` until their next check. chart-inspector logs
  `the chart reads a kind that chartInspector.kinds.mode "on" would not allow`, once for each chart version and kind, and
  counts each such render in `chartinspector.unlisted_kinds`. No names or contents of objects are in either.
- **Back to `off`, or to an older chart:** Helm removes the binding, and Kubernetes then removes the second role.
  An older chart does not know `chartInspector.kinds` and refuses it: take it out of your values first.
- **Remote targets:** the copy of chart-inspector on a target reads every kind in every mode.
- `on` needs `serviceAccount.create: true`. Otherwise chart-inspector runs under the same account as core-provider.

## `errorTexts.*` — what a composition says when its chart refuses the values

When a chart refuses a composition's values, `ChartRenderable` is `False`, and its message says what happened
and where. It does not repeat what the chart or helm wrote.

| The chart refuses with | Reason | The message |
|---|---|---|
| its `values.schema.json` | `ValuesSchemaViolation` | The values do not satisfy the schema. `status.refusedValues` names the fields, when they can be named; `helm template` with the same values shows helm's own text. |
| `fail`, `required`, or a template error | `TemplateRefused` | The file and the line, for example `The blueprint refused these values, in web/templates/cm.yaml:3; its own text is not shown here`. |
| `fail` or `required`, chart on the list | `TemplateRefused` | The author's sentence, for example `The blueprint refused these values: choose a size (web/templates/cm.yaml:3)`. |

| Key | Default | Notes |
|---|---|---|
| `errorTexts.checkedCharts` | `[]` | Charts whose own sentences are shown. List a chart when all its sentences are fixed text, so none prints a value. |
| `errorTexts.additionalCheckedCharts` | `[]` | Joined to the first list, so a platform adds its own charts without repeating it. |

One entry per line:

```yaml
errorTexts:
  checkedCharts:
    - oci://ghcr.io/example/charts/web >=1.2.0 <=1.4.0
    - oci://ghcr.io/example/charts/web =1.5.0-rc.1
    - oci://ghcr.io/example/charts/shop >=0.3.0 <=0.5.0 values-without-templates
```

- **Address and limits:** the chart's OCI address without a version, then limits that must all hold. **An entry needs
  an upper limit** (`<=`, `<` or `=`): end it at the last version whose sentences somebody has read. An entry without
  one does not count. The address is
  compared with the definition's `spec.chart.url` (joined with `spec.chart.repo`), not with where the chart really comes
  from: with a mirror behind the address the entry stays as it is, with a mirror written into the definition it names the mirror.
  Several lines for one address are alternatives. A pre-release counts only when an entry names exactly that version.
- **`values-without-templates`:** for a chart that runs `tpl` on a value: its sentence may be shown only when no
  value, the chart's own defaults included, contains template text. After a failed render the defaults are not at
  hand, so for now such a chart shows the file and the line, as if it were not listed.
- **An entry that cannot be read is left out,** with a line in the log at start. A template error, as opposed to
  `fail` or `required`, is never shown, listed or not.
- **The list is the ConfigMap `<fullname>-checked-charts`,** mounted into chart-inspector and the composition
  controllers. It is in core-provider's own namespace, so a composition controller that runs in another namespace doesn't
  have it and shows the file and the line. A change counts without a restart, as soon as the kubelet has updated the file.

## `cdc.*` — defaults for every spawned composition controller

| Value | Default | Notes |
|---|---|---|
| `cdc.image.tag` | `""` | **Tracks the chart `appVersion`** — every release ships the matching CDC build (a literal pin previously let a CDC fix ship without deploying, see values.yaml history note). Set explicitly only to hold the CDC back. |
| `cdc.workers` / `cdc.resyncInterval` | unset | Optional fleet-wide floor for reconcile concurrency / resync; a definition's `spec.controller` still overrides per Kind. |
| `cdc.env` | `COMPOSITION_CONTROLLER_WORKERS: "10"`, `..._RESYNC_INTERVAL: "60s"`, `..._GRACEFUL_SHUTDOWN_TIMEOUT: "30s"`, `HOME: /tmp` | The 60s resync makes umbrella self-bootstrap advance in minutes; the drain window is one part of `cdc.terminationGracePeriodSeconds` (75; the sum is beside the value): raise both by the same amount. |
| `cdc.resources` | requests `50m`/`128Mi`, limits `512Mi` (no CPU limit) | One Deployment per composition Kind runs concurrently. `64Mi` was too low, but the 200-239Mi fleet figures in #99 were inflated by the helm-client goroutine leak (fixed separately) — sizing from them would over-reserve. The clean control (`builderpublishes`, zero compositions, never reconciles) idles at `37Mi`, so `128Mi` covers the floor plus real reconcile working room. Limits are not reserved, so `512Mi` is free headroom for a large chart render. No CPU limit — a limit on a bursty reconcile loop throttles it to zero progress (same measured finding as the engine). **Re-derive from post-fix measurements.** |
| `cdc.metrics.enabled` / `cdc.metrics.port` | `false` / `8080` | No metrics port exposed by default. Readiness is served separately on `cdc.healthProbe.port`, so probes do not depend on this. |
| `cdc.ownershipLease.duration` / `.renewDeadline` / `.retryPeriod` | `30s` / `20s` / `5s` | The ownership Lease every composition controller holds while it reconciles (#660), client-go's leaderelection timings. ONE value for both binaries: rendered under the same env names (`COMPOSITION_CONTROLLER_OWNERSHIP_LEASE_DURATION`, `_RENEW_DEADLINE`, `_RETRY_PERIOD`) into every controller's ConfigMap and into core-provider's, which measures every wait on these Leases by them (pool member freshness and its grace G = duration + 2.5 x retryPeriod, 42.5s; a controller leaving a pool). **Write load at rest:** one Lease PUT per controller per `retryPeriod`, 0.2/s at 5s (was 0.5/s at unstructured-runtime's 2s: ~25/s for 50 controllers, the largest write load of a SQLite tenant at rest). **Cost:** a pod that dies without releasing its Lease and is replaced by a differently named pod is waited for up to `duration` + 2.2 x `retryPeriod` (41s, was 19.4s: the replacement measures expiry from its own first read of the Lease and notices it at its next jittered attempt; G, 42.5s, still covers it); on a graceful rollout the Lease is released at once and the new pod takes it at its next attempt, within 2.2 x `retryPeriod` (11s, was 4.4s); an in-pod restart reacquires at once. **Benefit besides the write cut:** `renewDeadline` 20s (was 10s) doubles how long a holder tolerates slow renewals before it gives the Lease up and exits, which on a CPU-starved SQLite tenant control plane is the difference between a slow API server and a controller restart loop. Required as a set, `duration > renewDeadline > retryPeriod x 1.2`, all > 0: the chart refuses to render, and both binaries to start, otherwise. Setting the keys in `cdc.env` or `env` is refused. |

Per-definition override: `CompositionDefinition.spec.controller`
(`workers`, `resyncInterval`) tunes ONE Kind's CDC without touching the fleet
([api](./api.md)).

### CPU-saturation gating (opt-in, off by default)

Two `cdc.env` variables let a composition controller slow ITSELF down when its own CPU is saturated
(unstructured-runtime v1.12.0, #66). Nothing changes unless the first is set:

| Env var | Default | Meaning |
|---|---|---|
| `COMPOSITION_CONTROLLER_SATURATION_ENABLED` | `false` | Bound reconciles by the container's cgroup v2 `cpu.pressure`: the share of the last 10s window in which some task waited for CPU, from its cumulative "some total" counter. Local capacity starts at 1 and ramps +1 per 2s to `workers`. Pressure over the threshold for a whole 10s window halves it (minimum 1, at most once per window), and it then ramps +1 per 2s again (unstructured-runtime v1.16.0, #82). |
| `COMPOSITION_CONTROLLER_CPU_PRESSURE_THRESHOLD` | `0` (runtime default 50, provisional) | Percentage of the 10s window over which (strictly greater) the controller counts as saturated. Out of range (outside 0-100) fails startup. |

Low capacity behaves like fewer workers: a worker takes a slot before it takes work, so the queue's
order is the order work runs in, and a spec change goes ahead of a resync. Nothing is written on the
object, because the controller's own saturation is not a state of the object. With the default
`cdc.resources` (no CPU limit), `cpu.pressure` reflects contention on the node, not a quota.

**Measured cost** (unstructured-runtime#66 harness, GKE single node, one cdc at a 250m CPU limit, 64
compositions, threshold 50 against off, n=3 per arm, alternated). Raw records are on the branch
`test/66-saturation-measurement-harness`, under `hack/saturation-measure/results/`.

| | rule off | threshold 50 | cost |
|---|---|---|---|
| **core-provider 2.13.106** (the current rule, unstructured-runtime v1.16.0+, #82): steady | 400.2 s | 490.8 s | **1.23x** |
| 2.13.106: restart into a backlog | 380.8 s | 474.6 s | **1.25x** |
| 2.13.73 (the rule before #82): steady | 384 s | 544 s | 1.42x |
| 2.13.73: restart into a backlog | 344 s | 524 s | 1.52x |

#82 replaced a cut on every 1s sample of "some avg10" (a single stall kept avg10 high for several
samples, so it cut several times) with one cut per 10s window. On 2.13.106 the rule engaged: local
capacity averaged 2.8, and the container was throttled for 92% of the run, against 98.6% with the
rule off. It holds pressure less tightly than the old rule did: peak avg10 PSI was 67.5 (old rule:
50-58) and ~2% of the quota went unused (old rule: 7-10%). That is n=3 per arm, on one node, one load
shape and one limit.

**The rule is off** in this chart, and the Krateo installer doesn't turn it on. To turn it on for a platform
that the installer runs, set it in the installer's **core-provider subchart values** (the top-level
`core-provider:` block), not in an Installer CR `componentValues` entry: core-provider is a subchart of the
installer, not a pinned component, and a key set under `componentValues.core-provider` is pruned silently.
The rule's floor is 1, so it changes nothing for a controller that never runs more than one reconcile at a
time.

With `otel.enabled=true`, `unstructured_runtime.ratelimit.local.capacity` and `.saturation.input`
show what the rule is doing. See the
[metrics reference](../go/composition-dynamic-controller/telemetry/metrics-reference.md).

### Derived-RBAC cache (on by default)

Each composition controller derives its composition's RBAC by asking chart-inspector, whose answer is a
helm dry-run render that GETs every rendered object (#697). The controller remembers the answer per
composition and, while nothing that determines it has changed, re-applies the remembered rules on each
resync instead of asking again. The rules are still applied every pass, so a deleted or edited Role,
ClusterRole or binding is restored within one resync either way.

What counts as a change: the composition's values, the helm release revision, the chart (url, repo,
version, registry credentials, TLS setting), the CompositionDefinition's generation, and chart-inspector's
build version (its `X-Chart-Inspector-Version` response header; an inspector that sends none is version
`""`, so the first upgrade to one that does costs one call). A chart that mentions `lookup` anywhere in its
templates, helpers, subcharts or default values, or a composition whose own values do, is never cached:
`lookup` reads cluster state that nothing keys. The scan is deliberately wide (a comment matches); a false
positive only turns the cache off for that chart. A chart that cannot be read is treated the same way.

| Env var | Default | Meaning |
|---|---|---|
| `COMPOSITION_CONTROLLER_DERIVED_RBAC_CACHE` | `true` | `false` makes every pass ask chart-inspector, as before #697. |

### Which Secrets a definition and a target may name

Two settings limit the Secrets that objects name. Each works alone, and any combination is possible.

| Chart value | Variable | The rule |
|---|---|---|
| `secretReferences.namespace` | `SECRET_REFERENCES_NAMESPACE` | A Secret is used only in the namespace of the object that names it. |
| `secretReferences.server` | `SECRET_REFERENCES_SERVER` | A password or a token is sent only to the server that its Secret names, over https. |

The chart gives the variables to core-provider, chart-inspector and every composition controller, pools included. Each
setting has the same three values; any other value stops the programs at startup:

| Value | Meaning |
|---|---|
| `off` | The rule is not applied. The chart's default for `secretReferences.server`. |
| `report` | The rule is not applied. The chart's default for `secretReferences.namespace`. core-provider writes a Warning event `SecretReferenceWouldBeRefused` and a log line for each reference that `on` would refuse, on the CompositionDefinition or the KubernetesTarget. Once per change; after a restart of core-provider once more. |
| `on` | A refused reference is not used. The object reads `Ready=False/SecretReferenceRefused`; the message names the setting, the reference and the conditions that do not hold. |

#### `secretReferences.namespace`

| Reference | With `on` |
|---|---|
| CompositionDefinition `spec.chart.credentials.passwordRef` | The Secret is in the definition's own namespace. |
| CompositionDefinition `spec.chart.credentials.pullSecretRef` | The Secret is in the definition's own namespace. The annotation `core.krateo.io/chart-credential-allowed-namespaces` opens no other one. |
| KubernetesTarget `spec.kubeconfigRef` | The Secret is in the KubernetesTarget's own namespace. |

Nothing has to be added to a Secret for this rule. A Secret of another namespace is refused without being read, so the
message is the same whether it exists or not.

#### `secretReferences.server`

| Reference | With `on` |
|---|---|
| CompositionDefinition `spec.chart.credentials.passwordRef` | The Secret's annotation `core.krateo.io/chart-registry` is the host of `spec.chart.url`, with the port when the url has one (`ghcr.io`, `registry.example.com:5000`); no wildcard, upper and lower case are the same. The url starts with `oci://` or `https://`. `spec.chart.insecureSkipVerifyTLS` is false. |
| KubernetesTarget `spec.authnUrl` | The url starts with `https://`, and its host is the annotation `core.krateo.io/authn-host` of the Secret in `kubeconfigRef`. An empty `authnUrl` is always fine. |

`pullSecretRef` and `kubeconfigRef` need nothing for this rule: these Secrets name their servers themselves. That makes
`pullSecretRef` the better choice for a chart registry.

While this setting is `report` or `on`, the copy of a chart Secret on a remote target carries the annotation too.

#### What a refusal does

- **A reference that breaks both rules** is refused by `secretReferences.namespace`; the other rule is asked once that is
  corrected.
- **A definition with a refused chart Secret** generates and applies nothing new. What it deployed before keeps
  running, but its compositions are not upgraded and not repaired until the reference is corrected. The Role that let
  its controller read the Secret is removed, and so is a copy on a remote target, unless another definition uses it.
  Those compositions read `Ready=Unknown/ObserveFailed` and `Synced=False` meanwhile, although they run; their message
  points to the definition, whose message names the reference.
- **A definition whose target has a refused `kubeconfigRef`** doesn't contact the target.
- **A refused `authnUrl`** is the only one that doesn't stop anything: the target is used as usual, and the controllers on
  it get the default authn address. `status.connectionStatus` of the target stays `Healthy`.
- **Deleting still works.** A composition or a definition with a refused chart Secret is uninstalled as usual. A
  definition being deleted whose target has a refused `kubeconfigRef` waits with `TeardownAwaitingDecision`, and a
  KubernetesTarget with copies on it waits too, as for any target that cannot be read. Correct the reference, or
  release them with their annotation (`core.krateo.io/abandon-remote-seed`,
  `core.krateo.io/abandon-projected-credentials`).

#### Turning them on

Take one setting at a time; `namespace` first is the shorter way, because it needs no annotations.

1. Set it to `report` (`namespace` has it already). Changing a value restarts chart-inspector and every composition
   controller, and a definition can read `Creating` for a moment while its controller restarts. Do it as a step of its
   own, not together with an update.
2. Wait until every definition and target was looked at (a few minutes), and read the events
   `SecretReferenceWouldBeRefused`.
3. Correct what they name: move the Secret for `namespace`; annotate it, or use `pullSecretRef`, for `server`.
4. When there are no new events, set it to `on`.

What the settings don't reach yet:

- **A controller that is kept for an older chart version** keeps the settings it was deployed with, and the Role for the
  Secret its version names. One deployed before `on` goes on reading a Secret in another namespace, and `report` doesn't
  name that reference. So before `on`, look at `status.managed.versionInfo[].chart.credentials` too, and move the
  compositions that are still on such a version.
- **A remote target** gets a changed value with the next pass of a definition that isn't refused. Until then, and while a
  target can't be reached or its `kubeconfigRef` is refused, what runs there goes on with the old value and the copies
  it has.
- **A Secret you put on a remote target yourself** needs the annotation for `server` there too; `report` doesn't see it.

### What the derived roles allow

A composition's derived roles (`<release>-krateo-rbac`: a ClusterRole, and a Role per namespace) state their verbs per
object name. For each kind and namespace that chart-inspector reports for the chart:

- a rule without names holds the verbs of the collections the chart reads (`get`, `list`, `watch`), and `create` when
  the chart writes an object of the kind, because a create request carries no name;
- each name has the verbs of its own observations: `get`, `list`, `watch`, `update`, `patch` and `delete` for an object
  the chart writes, `get`, `list` and `watch` for one it only looks up, and the union for one it does both with. Names
  with the same verbs share one rule, so there is one rule per set of verbs.

An existing role keeps its earlier rules beside these until the removal below is `on`: without it, rules are only added.

### Stale derived-RBAC rule removal (#814)

A composition's derived roles (`<release>-krateo-rbac`) only ever gained rules: both writers, the
composition controller (cdc) and core-provider's granter, were union-only. With the switch below each writer
records, per owner, which rules it claims (annotation `provenance.rbac.krateo.io/<composition uid>`) and
removes a rule only when the release that needs the current set is deployed and no owner claims it.

| Setting | Default | Meaning |
|---|---|---|
| `COMPOSITION_CONTROLLER_RBAC_PRUNE` (cdc, set through `cdc.env`) | `off` | `off`: union-only, as before. `report`: compute, log and count (`composition_rbac_prune_total{result="would_remove"}`) what would be removed; write nothing, not even provenance. `on`: write provenance and remove. Any other value stops the controller at startup. |
| `rbacGranter.prune` (chart value, `CORE_PROVIDER_RBAC_GRANTER_PRUNE`) | `off` | The same three values for the granter (write mode only); counted as `core_provider_rbac_granter_prune_total`. Any other value stops core-provider at startup. |

**Move the two switches together.** Both writers share one claim per owner on the same object, so one writer
settling (shrinking the claim and removing rules) while the other only unions would flap rules: the unioning
writer re-adds what the settling one removes. Set `COMPOSITION_CONTROLLER_RBAC_PRUNE` and `rbacGranter.prune`
to the same value, and change them in the same rollout. (While the granter is off, or not in write mode, only
the cdc writes, and its switch alone applies.)

The cdc prunes in Observe, after the helm reconcile returned without error, only when ALL of these hold: this
pass did no helm write; the release is `deployed` at the revision the set was computed for; chart-inspector
answered this pass; the chart the release runs is the one chart-inspector rendered; the controller is not
retiring; the management policy allows update; every object the render dropped is deleted, because deleting it takes
the rule that names it. An object whose deletion fails stays in the release, so the removal waits for it. A release can
still forget one: the rollback of an interrupted upgrade that created it, an upgrade after a failed one that Helm ran by
hand, or a lost release that is installed again. Then the rule is reduced to that object and stays until the cluster says that the object is gone, belongs to another release (or to
none), or carries `helm.sh/resource-policy: keep` (`held` with `object_not_deleted`). A rule whose objects could not be
read stays as it is (`object_unreadable`). Nothing deletes such an object by itself: delete it by hand. The granter
cannot read the objects of a chart, so its own removal does not have this check.
On a single-owner object the rules become exactly the owner's
set. On a shared object only rules no owner claims go, and only when every owner is resolved (has a readable
provenance, and is alive or proven dead by a live read of its composition). Any read error holds and removes
nothing (`..._prune_total{result="held",reason}`). It writes `status.rbacDeployedDigest` (the grant digest of the
release it left deployed); the granter prunes only when that equals its marker digest, and when its grant allows
deleting every object in the composition's `status.managed` (otherwise it holds with `release_holds_object`). See
`docs/design/rbac-prune-parity.json` for the golden table both writers are tested against.

**Exception grants are outside this (#942).** When a Role or ClusterRole is on `cdcRBACPolicy.exceptions`, the
granter (write mode) also gives the release's controller `escalate` on exactly that object, and, for a RoleBinding or ClusterRoleBinding on the list, `bind` on the role its roleRef names. Those rules are not
written to `<release>-krateo-rbac`: the cdc's derivation has no such rule, so with both writers claiming one object
they would be removed and re-added on every pass. They are written to `<release>-krateo-rbac-exceptions` (ClusterRole and
ClusterRoleBinding, and a Role and RoleBinding per namespace), which only the granter writes, exactly, with no
provenance annotation. Pruning never reads or writes them; a removed exception removes its rule, and a release
with none left has them deleted. See `docs/design/rbac-grant-contract.md`, "The list also grants".

Measure it with `composition_rbac_generation_decisions_total{reason}`: `skipped` is a pass that did not call
chart-inspector; `key_changed`, `lookup` and `unscannable` made a call (`composition_rbac_generation_total`
counts the calls).

The health rollup reads each managed child from the object the same pass's Reconcile already confirmed
(#697, plumbing v1.114.0) when that pass wrote nothing, and with its own GET otherwise. Measure it with
`composition_health_rollup_reads_total{source}`: `reused` took the object Reconcile held, `get` made a request.

### Fields a chart sets and its kind does not have

The API server drops a field that a kind does not declare and tells nobody, so the setting has no effect. A platform
version with Helm 4 applies charts in a way for which the server refuses the whole upgrade instead. To find such
charts before that, the composition controller compares every object of a release, hooks included, with the schemas
the server publishes, once per content of the release, and writes the condition `FieldsDeclared` on the composition.
It only reads: at most one request per API version the chart uses.

- `True/AllDeclared`: every field is declared.
- `False/UndeclaredFields`: the message names the objects and the fields. Not always all of an object's fields
  are named at once. Looked at again every 10 minutes, because a newer CRD can have the field.
- `Unknown/NotChecked`: some objects could not be checked; the message says which and why, for example a list
  with two entries of the same key, which Helm 4 refuses as well. Looked at again every 10 minutes.

It is a report: it changes neither `Ready` nor what is applied. The names of fields of a ConfigMap or a Secret are not
shown. To see where a platform stands, take the gauge `composition_fields_declared{reason}`, the number of compositions
by reason, summed over all controllers; or:

```sh
kubectl get compositions -A -o json | jq -r '.items[] | . as $c | .status.conditions[]? |
  select(.type == "FieldsDeclared" and .status != "True") | "\($c.kind) \($c.metadata.namespace)/\($c.metadata.name): \(.message)"'
```

## The env ConfigMap contract

The engine reads env from a ConfigMap rendered by
[`templates/configmap.yaml`](../helm/core-provider/templates/configmap.yaml):
`OTEL_*` (when enabled: `OTEL_ENABLED`, `OTEL_TRACING_ENABLED`, `OTEL_LOGS_ENABLED`,
`OTEL_EXPORT_INTERVAL`, exporter endpoint/protocol), everything under `.Values.env`
(all engine flags are env-overridable with the `CORE_PROVIDER_` prefix: `_DEBUG`,
`_SYNC` cache re-list default 10m — deliberately short so a missed watch event
self-heals without a manual restart, see the `main.go` comment — `_POLL_INTERVAL`
drift poll default 3m, `_MAX_RECONCILE_RATE` default 5, `_LEADER_ELECTION`,
`_MIN/_MAX_ERROR_RETRY_INTERVAL`), `CORE_PROVIDER_LEADER_ELECTION` (when HA), and the
`apiRefRBAC` block: `CORE_PROVIDER_SNOWPLOW_URL`, `CORE_PROVIDER_AUTHN_URL`,
`CORE_PROVIDER_APIREF_SELF_SA_NAME/_NAMESPACE`, `CORE_PROVIDER_APIREF_GROUP`,
`COMPOSITION_AUTHN_NAMESPACE`.

## The CDC asset templates (chart-owned, engine-consumed)

The engine renders every CDC from **template files mounted by this chart** into its
pod at `/tmp/assets/{cdc-deployment,cdc-configmap,cdc-rbac,json-schema-configmap,cdc-service}`
(sources under [`helm/core-provider/assets/`](../helm/core-provider/assets)). They are
not embedded in the binary: changing them re-digests and re-rolls **every** CDC on
the next reconcile — treat asset edits as a fleet-wide reconcile event
([gotchas](./internals/gotchas.md)).

Each of the five ConfigMaps (`<fullname>-cdc-deployment-`, `-cdc-configmap-`, `-rbac-configmap-`,
`-jsonschema-configmap-`, `-service-configmap-`) is **immutable and named by the digest of its own
data**, and the engine Deployment's volumes name it (#651). So an engine pod reads the templates it was
deployed with for as long as it lives: during an upgrade, a rollback or a values change the old pod keeps
its own, and the new templates take effect when the new pod takes over. Their names change with their
content, so find one by prefix or through the Deployment's volumes, and don't reference one by name from
outside the chart. While a roll is stuck, the old pod reports `FailedMount ... configmap "..." not found`:
helm has deleted the previous ConfigMaps and the kubelet keeps the files the pod already has. That is
expected, and ends with the old pod; a container restart in it keeps them too.

If that old pod is **deleted** while the roll is stuck, its ReplicaSet replaces it, and the replacement
renders the same templates or none, never the new ones. On the same node it normally starts: the kubelet
stops watching an immutable ConfigMap once it has read it and keeps it for as long as any pod on the node
names it, and the replacement arrives while the old pod is still terminating. It can't mount them
(`FailedMount`), and no engine runs until the new pod starts, when nothing on its node still holds them: on
another node, after a kubelet restart or a node reboot, if the old pod was already gone, or when the previous
chart was from before #651, whose ConfigMaps aren't immutable and so aren't kept. After a kubelet restart the
old pod itself goes on running, but a container that exits in it may not be started again. `kubectl rollout
undo` is subject to the same rule, so it normally can't mount either: use `helm rollback`, which writes the
ConfigMaps back.

The per-definition `<plural>-<version>-jsonschema-configmap` is a different object, written by the engine;
its name does not change.
