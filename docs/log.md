---
type: Log
title: core-provider — log
description: Curated chronological history of core-provider — notable changes, decisions and incidents; release notes stay in GitHub Releases.
resource: oci://ghcr.io/krateo-platformops/charts/core-provider
tags: [history, changelog]
timestamp: 2026-08-07T00:00:00Z
---

# Log

Curated history — the moves that shaped the component, newest last within each era.
Release notes stay in GitHub Releases; the design record behind most entries is
under [docs/design/](./design).

## Origins

core-provider began in the upstream Krateo org as the KCO engine, with the
composition-dynamic-controller, chart-inspector and the Helm chart as **separate
repos**. The consolidation audit
([archive](./audit/core-provider-consolidation-plan.md)) mapped fork reality against
the upstream roadmap and set the direction for everything below.

## 2.0.0 — de-webhooked + multicluster (2026-06-14)

- Dropped all admission/conversion webhooks: generated CRDs use `None` conversion;
  the `krateo.io/composition-version` label moved to an in-apiserver
  `MutatingAdmissionPolicy` → **Kubernetes >= 1.36 floor**
  ([design](./design/multicluster-compositions.md), conversion note).
- **Local + remote deployment**: `spec.deploy.targetRef` → `KubernetesTarget` →
  kubeconfig Secret; controller projection puts the generated CRD + RBAC + CDC on
  the spoke while CR/secrets/status stay on the hub.

## 2.3.0 — composition status projection (2026-06-20)

- `spec.statusDataTemplate` (`${ jq }` mappings under `.status`) + `spec.apiRef`
  (RESTAction resolved via snowplow, exposed as `.api`), with status-schema
  injection and the authn allowlist handshake
  ([design](./design/composition-status-projection.md)).

## The remote line — Path A to the mirror (2026-07)

- **Path A self-seeding** (#32–#34): the projected CDC made self-sufficient on the
  spoke — shadow definition, chart-inspector projection, the admission policy,
  reachability + ref-counted teardown
  ([design](./design/remote-projection-self-seeding.md)).
- **KubernetesTarget grew a controller** (#35): periodic reachability probing,
  status (Healthy/Down, k8s version, credential resourceVersion); accepted
  token+server(+ca.crt) Secret shapes for ESO-minted SA tokens (#36); full spoke
  teardown on delete (#37).
- **KubernetesTarget migrated cluster-scoped → namespaced** (2026-07-14) — resolved
  in the referencing object's own namespace, creatable through snowplow's
  force-namespaced write path.
- **Remote composition mirror** (#49–#55, 2026-07-21/24): hub `Composition`s
  mirrored onto spokes (spec down, status up, per-instance fan-out via
  `krateo.io/target`, ordered cross-cluster teardown)
  ([design](./design/remote-composition-mirror.md)).
- **`RemoteInstall` retired** (#56, 2026-07-22) — it was a shim over the mirror
  model ([migration how-to](./how-to/migrate-off-remoteinstall.md)).

## Version management & RBAC automation (2026-07)

- **`spec.upgradePolicy`** (Automatic/Manual/Paused, 2026-07-10): per-definition
  control of instance migration on chart-version bumps, on top of the multi-version
  CRD + `vacuum`-storage model
  ([design](./design/composition-version-management.md)).
- **`apiRef` RBAC auto-generation**: the read-set of the referenced RESTAction
  (snowplow `GET /rbac`) is turned into RBAC for the per-composition group —
  closing the silently-failing manual grant step
  ([design](./design/apiref-rbac-generation.md)).

## Independence + monorepo fold (2026-08-03)

- Go module identity migrated to `krateo-platformops` (full independence from the
  upstream org).
- **Engine fold**: core-provider, composition-dynamic-controller and
  chart-inspector became one monorepo (`go/` modules, `helm/`, 3-image build
  matrix); CI made monorepo-aware (#64); the cross-repo CRD publish job dropped
  (#65); `global.imageRegistry` added for air-gapped installs.

## The version-lock era (2.12.x, 2026-08)

- **Observe made side-effect-free** (#67): the external-create recovery self-heals
  instead of wedging.
- **CDC + chart-inspector images track `appVersion`** (#68): a CDC fix built by a
  release now deploys with that release — the 2.12.3-chart-shipping-cdc-2.12.2 gap
  cannot recur.
- 2026-08-07: adopted the Krateo Documentation Standard (this bundle); the legacy
  `docs/{architecture,behavior,gotchas}.md` re-verified against the monorepo tree
  and moved under `docs/internals/`.

## A definition says which spec its Ready is about (2026-11)

- **`status.observedGeneration` on a CompositionDefinition** (#644): a definition whose spec had moved and
  that nobody had reconciled since read entirely healthy for an hour (acmp, 2026-11-23), because the pass
  that would have written the condition is the one that did not run. The field is the generation the
  `Ready` beside it was determined from, so the two numbers differ for as long as `Ready` is about an
  earlier spec. It is **not** written with every status write: a paused definition is written on every
  pass, and one waiting out a prune grace (#484) keeps `Ready=True` and `Synced=True` about the old
  version for minutes, and both would have read "processed" ([api](./api.md#observedgeneration)).
- **`RemoteChartUnreachable` is served** (#649): a remote definition whose chart is cluster-local to the
  management cluster read `Creating`, then `Unknown`/`NotObserved`, and never the declared reason, because
  the remote seed left Observe with an error the runtime takes for "could not tell". It now reads
  `Ready=False`/`RemoteChartUnreachable`, on a bump of a definition that worked before too (its status still
  names the version it serves), until the chart moves somewhere the spoke reaches.

## Controller pools: the index, before the first cluster uses one (2026-11)

- **A pool's index is its members' live env ConfigMaps** (#652). It was computed from the definitions'
  status, which is written only after the reconcile that deploys returns, so a member's bump never reached
  it: the new version had no controller, the old one lost its grants while the pool still ran it, and every
  member read `Unavailable`. Found by reading, before any definition named a pool. Leaving a pool now
  waits for the controller's ownership Lease before anything is revoked, and every pass of a member
  compares the pool, so a release that changes only the pool's image or sizing reaches it
  ([design](./design/cdc-pooling.md), §5c).

## A core-provider renders only the templates it was deployed with (2026-11)

- **Content-addressed template ConfigMaps** (#651): the kubelet refreshed the mounted templates in the
  *running* pod, so during an upgrade the old engine rendered the new chart's templates. On a demo tenant
  (acmp, 2026-11-24, 2.13.57 to 2.13.105) a full pod quota kept the new engine from starting: seven
  controllers came up with a lease named `<no value>` and no grant for it, and held the room the only
  process able to repair them needed. The ConfigMaps are now immutable and named by their data's digest.
  This protects upgrades **from** any earlier version too, since nothing in the old binary takes part. A
  pod that replaces a deleted old one while the roll is stuck runs the same templates (the kubelet keeps an
  immutable ConfigMap that a pod on its node still names) or can't mount them; it never runs the new ones.
- **A missing template key refuses the render** (#651, `missingkey=error`), on rows that already exist. A
  scan for `<no value>` would have missed half of it: a missing key piped through `quote` renders nothing.

## One read per child at steady state (2026-11)

- **The health rollup reuses what Reconcile already read** (#697, step c, plumbing v1.114.0): on an idle
  composition each 60 s pass read every managed child six times (chart-inspector's render, plumbing's
  Reconcile four times, the rollup once). Chart-inspector's render is cached (step a) and plumbing's four reads are
  one (v1.113.0, step b). Now Observe sets `UpgradeConfig.CollectReads`, and the rollup classifies a child from
  `ReconcileResult.Reads` instead of its own GET, **only** when Reconcile returned a result and no error, did
  not reach step 7 (`Changed` is false) and returned a non-nil `Reads`. On a Changed pass (the real Upgrade runs
  after `Reads` is taken), a nil `Reads`, a `WriteNothing` pass or an error, every child is read as before; a child
  absent from `Reads` is read too, never taken as healthy or absent. `Reads` carries Secret data and is never
  logged. Measured on envtest (Deployment, ConfigMap, CR, ClusterRole): 5 reads per child per pass before, 1 after.
  Attribute the rollup's reads with `composition_health_rollup_reads_total{source=reused|get}`.

## #402 fix 2 (credential-use) withdrawn (2026-11-29)

- **core-provider no longer holds the Secret a definition's chart credentials name** (revert of #711's and #716's
  credential-use, decided 2026-11-29). By provider-runtime v1.22.0's design (docs/design-credential-use-finalizer.md §5), a
  pull Secret deleted in a live namespace is released after DeletionGrace (60 s) even while definitions name it, to keep
  delete-and-recreate rotation working. #409 (2.13.77) already made a definition's Delete independent of its chart and
  Secret. What credential-use still protected, the Secret's namespace being deleted while a definition uses it, does not
  justify its lifecycle cost: finalizers on Secrets, a self-granted ClusterRole, a Disown-first off procedure (otherwise
  the Secrets are left undeletable), and a crash-loop with OTel off found by acmp's real-cluster proof. No cluster ever
  enabled it. Removed: the `--credential-use` / `--credential-use-index-namespace` flags, `credentialUse.*` chart values,
  the `CredentialUseUnavailable` event, the `core-provider-credential-use` ClusterRole, and the namespaces `list`/`watch` in
  the chart ClusterRole. Kept: the provider-runtime v1.22.0 bump (without a `CredentialRefsProvider` the runtime does
  nothing credential-use).

## A definition without a Kind is a candidate, not an absence (#822, 2026-12-05)

- **The mirror no longer attributes a hub composition while a remote definition of its namespace has no Kind yet.** acmp's kind run of 2.13.160 found `s10-comp-b` (annotated for target B) stamped with `s10-remote-a`'s owner labels: B had no `status.kind` when A reconciled, so A saw itself as the Kind's only definition and the single-definition fallback credited it; the stamp is permanent. Now such a definition is an unknown candidate, and the instance is unattributed for that pass (reported like any unattributed one, retried on the next). Existing wrong stamps are not repaired automatically (a recorded owner stays authoritative, Diego 2026-12-05); the detect and relabel recipe is in `design/remote-composition-mirror.md` (section 5).

## A composition's observedGeneration is the generation its conditions describe (2026-12-05)

- **`status.observedGeneration` on a composition now means the generation the stored conditions describe, refusals included** (#831). It was written only on the success path, so a refused edit left it at the last good generation and a freshness-checking reader (Helm 4's, kstatus convention) waited its whole timeout. The cdc now stamps it on every write whose `Ready` was judged against the spec it read, and not on a write that did not (chart-inspector gave no answer, a pause in effect, a pass that failed before it read the spec). Anything pairing `observedGeneration == generation` with `Ready` to mean "succeeded" must read `Ready` too. See [api.md](api.md#a-compositions-statusobservedgeneration-the-generation-its-conditions-describe-831).

## Generated composition CRDs carry krateo.io/reports-readiness (2026-12-05)

- **Every composition CRD core-provider generates is labelled `krateo.io/reports-readiness: "true"`** (plumbing v1.124.0, `conditions.LabelReportsReadiness`), on the CRD and never on objects. It declares that the cdc eventually writes `status.observedGeneration` or a `Ready` condition on every composition, including a rejected one, so the Helm 4 waiter reads an object with neither as "not yet reconciled" rather than by the kstatus default. Checked by envtest through the real controller before stamping, on the production path (chart-inspector renders first and refuses with a marked 400): values violating the schema leave `Ready=False/Unavailable` with `ChartRenderable=False/ValuesSchemaViolation`; a template fail leaves `Ready=False/Unavailable`, `ChartRenderable=False/TemplateRefused`; chart-inspector unreachable leaves `Ready=False/Creating`, `ChartRenderable=False/InspectorUnavailable`; a chart repository refusing the package leaves `Ready=Unknown/ObserveFailed`; a paused composition leaves `Ready=True/ReconcileGracefullyPaused`. The defence-in-depth path (chart-inspector accepts, then helm's own render fails) reads `Ready=False/Creating`, `ChartRenderable=True/Renderable`. None of them writes `observedGeneration`, so `Ready` is what keeps the promise. (The first version of the test measured `Creating` for the schema and template cases because its chart-inspector stand-in accepted every chart; production's refuses first.) An existing CRD without the label gets it on the next reconcile (a labels-only write); the spoke and hub CRDs of a remote definition get it through the same path. Metadata only: no spec or status schema changes.

## Features and architecture as data (2026-12-21)

- **`docs/features.yaml` and `docs/architecture.yaml`** describe what the component provides and what it runs, in the format of the krateo-docs `okf` tools. Each feature lists the test levels (unit, envtest, kind, live) at which an existing test checks it, and `levels: []` marks a feature with no such test. Go tests carry `t.Attr("okf-feature", "<id>")` as their first statement; the kind scripts under `hack/` and `scripts/` and the `exercise-*` workflows do not carry a tag yet. The architecture diagram is rendered from `architecture.yaml` by CI, not committed by hand.

## The docs bundle in CI: feature report, groups and diagram (2026-12-22)

- **Every feature of `docs/features.yaml` has a `group:`** (the six section comments), and `remote-targets` and `composition-mirror` also declare `kind`: the two `e2e-remote` tests (`TestE2E_RemoteTargeting`, `TestE2E_RemoteCompositionMirror` and its teardown) now carry `t.Attr("okf-feature", ...)`, and `e2e-remote-*.sh` write `go test -json` to `$E2E_JSON_OUT` when it is set.
- **`feature-report.yaml` builds one `okf-test-report.json` for the commit it is dispatched on, once per release (a numbered step of the release runbook), not on every merge**, from only the tagged tests, per level, with the names derived from the source by `.github/scripts/okf-tests.py` (it fails on zero tests, a `-run` that matched nothing, or a tagged group no job runs). `release-tag.yaml` attaches the report of exactly the tagged commit to the release, or warns (and warns with the failed features when the report has failing tests). The interrupted-install and upgrade-templates exercises write a JUnit file with `[feature:<id>]` test names, also on an early exit, and run in every `feature-report` (about 105 runner minutes for the whole run); the resource-policy exercise can too, but it installs RELEASED charts, so it is never run there and `resource-policy-keep` is covered by the integration test that carries the tag. See [release.md](release.md#the-feature-test-report).
- **`docs-bundle` checks the bundle on every pull request** (`okf-check` against `helm/core-provider`, mode `warn`) and renders the diagram; `docs/architecture.svg` is the committed copy of that render.

## No ambient credentials: target kubeconfigs must be explicit (#974, 2026-12-21)

- **A KubernetesTarget kubeconfig whose current-context user does not carry its credential in the Secret (`exec`, `auth-provider`, or a file: `tokenFile`, `client-certificate`, `client-key`) is refused** with the new `Ready=False` reason `CredentialsNotExplicit` (connectionStatus `Down`), before any client is built; the same refusal applies to every consumer of `clusterkube.Remote`. Inline token / client-certificate-data kubeconfigs and the token+server shape are unchanged. Managed clusters are reached keylessly through a minted and rotated token Secret (for example by External Secrets Operator). See [kubernetestarget-reasons.md](kubernetestarget-reasons.md).

## crdcheck reports schema defaults that do not reach the CRD; ParentDefaulted only where true (#983, 2026-12-22)

- **`crdcheck` lists every schema default that is dropped (no `values.yaml` key) or replaced (another value), and every `values.yaml` value the schema refuses,** with the function that fills `status.schemaDefaults` (now shared in the generation package), so the two are the same list. Text: a count line per kind, then the paths, both values for replaced ones. JSON: a `schemaDefaults` object with the status's field names and kinds, the full list. Exit code unchanged (0). See [usage.md](usage.md#schema-defaults-that-do-not-reach-the-crd).
- **`ParentDefaulted` is reported only for an object that still has `default: {}` in the final CRD.** crdgen warned before the `values.yaml` rule removed the default, so objects whose nested defaults were removed were reported as defaulted. The warnings are corrected at `GeneratedFromChart`, which the controller and crdcheck both call. On a cluster: `status.schemaWarnings` (and the Normal note Event listing non-losing warnings) lose those entries on the next reconcile; the generated CRD is byte-identical, so no CRD is written, and `SchemaFullyEnforced` does not read `ParentDefaulted`.

## A leftover controller is retired once its version leaves the CRD (#977, 2026-12-21)

- **The leaked-controller reclaim (#327) now reads the CRD live, and Observe drives it to completion.** After
  `upgradePolicy: Manual` -> `Automatic`, the old version's controller can only be retired by the reclaim, which ran once, right
  after the served-version prune, against the manager's cache. A cached CRD that still listed the pruned version gave
  `version-still-on-crd`, the controller was kept, and nothing re-ran it. A local definition's reclaim now reads the CRD from the
  apiserver (a failed read retires nothing, as before), and Observe reports `ResourceUpToDate=false` when, and only when, the
  predicate Update runs would retire something. It asks the cache first (a controller Deployment for a version the CRD does not
  carry), so a definition with nothing left over makes no extra API call. `Ready` and its reason are not touched by a leftover
  controller. Not driven from Observe: a remote definition (its Deployment list is a call to the target) and a leftover that
  only a pool member has (its list is live); both wait for the next Update, as before. A pass that pruned a version now logs the
  reclaim's outcome, `kept` and any check error included, at Info.

## Composition controller pods carry their Deployment's labels (#992, 2026-12-22)

- **The pod template of a dedicated controller now carries all six `app.kubernetes.io` labels of its Deployment** (`name`, `instance`, `version`, `component`, `part-of`, `managed-by`), and a pool's pod template adds `component` and `managed-by` to the `name`, `krateo.io/cdc-pool` and `part-of` it had. A pod can be selected by resource, version or component without parsing its name. `spec.selector` is unchanged (it is immutable): nothing that selects on `app.kubernetes.io/name` (the controller Service, the drain wait, the scale-to-zero pod list) matches a different set of pods.
- **Every composition controller restarts once** when core-provider is upgraded to this version, because its pod template changed; a release does that anyway through the image tag. The `profile-free-render-901` golden moved with the template.
## Audit records are exported by default with telemetry on, and the export says when it fails (#998, 2026-12-22)

- **`otel.auditLogs` defaults to `true`** (rendered only under `otel.enabled`: with telemetry off the chart is byte-identical; `otel.logs` and `otel.tracing` keep their defaults). Switching `otel.enabled` on for a platform that has compositions writes one Helm revision, with the upgrade hooks, per composition with `*.krateo.io` children, because `otel.tracing` is already `true` ([#999](https://github.com/krateo-platformops/core-provider/issues/999)); the chart values and [configuration.md](configuration.md#opentelemetry-otel--engine-and-every-cdc) say so.
- **The export is no longer silent, in core-provider and in the composition controller.** An INFO line at start names the endpoint; the exporter is wrapped, so an ERROR `audit records are not reaching the OTLP endpoint` (`endpoint`, `error`, `since`) is written once when it starts to fail and at most once an hour while it lasts, and an INFO `audit records reach the OTLP endpoint again` when it recovers. Fixed text, pinned by tests. A counter of the audit records written (`core_provider_audit_records_total`, `composition_audit_records_total`, by `action` and `outcome`) shows a loss anywhere on the way. The SDK reports no count of the records it drops on a full queue; the shutdown line says how many were not delivered.
- **The shutdown flush is bounded** (5 s) in both programs; before, the composition controller's and core-provider's audit flush used `context.Background()` and could use up the pod's grace period against an unreachable collector.
- **[#823](https://github.com/krateo-platformops/core-provider/issues/823):** a test with a real OTLP/HTTP receiver counts the audit records that arrive with tracing off and on, for the composition controller and for core-provider's release of an orphaned remote definition. docs/configuration.md no longer says that no audit record is exported while `otel.logs` is off (not true since `otel.auditLogs` exists, 2.13.97).
## The RBAC granter looks again when the release name or a definition arrives (#989, 2026-12-22)

- **A composition no longer waits for a timer to get its grant marker after the composition controller writes `krateo.io/release-name`.** The granter's first look often comes before that label exists; it writes nothing and used to look again after 5 minutes, because the watch passed an update only when `metadata.generation` moved and a label write does not move it. The watch now also passes an update that adds the release-name label or changes its value (not its removal, not any other label or annotation). With `COMPOSITION_CONTROLLER_RBAC_GRANT=wait` this is the difference between a first install that waits seconds and one that reads `GrantorUnavailable`.
- **A definition that appears wakes the compositions that found none.** A look that found no definition (`no_definition`) used to wait 30 minutes, and the definition's own event enqueued nobody. The granter now remembers those compositions in memory and the next definition event for their Kind (any mode) enqueues exactly them; a lookup is repeated once after the registration, so an event that fires in between is not lost.
- **The granter's definition handler no longer starts the composition watch itself: a restart with a deployed definition could stop core-provider.** The handler called `Controller.Watch`, which needs the lock that `Controller.Start` holds while it waits for that same handler to see its initial events; with a definition already deployed at start, `Start` returned an error after the cache-sync timeout (2 minutes) and the manager ended, in shadow as in write mode. The handler now only enqueues a request that names the definition; the worker starts the watch (a failed start is retried by the queue), wakes the compositions that found no definition, and does the re-subject listing. A test starts a manager with a deployed definition and a short cache-sync timeout for the granter, scale-to-zero and the apiRef Roles together. The granter is off by default.
- A settled platform gets no extra looks (counted in the envtests), and the granter's own writes do not wake the watch. **Documented** in [configuration.md](configuration.md#rbacgranter--core-provider-writes-the-derived-rbac-812-stage-2-989): the switch-over order (granter to `write`, every composition `Granted`, then `wait`), a command that lists the compositions without a marker, when the granter looks at a composition, and what `Ready` before `Granted`, `Granted` and the one "already exists" mean.
## Two definitions that share a Kind from different charts say so (#984, 2026-12-22)

- **A `KindFromOneChart` condition on every definition** names the older definition that produces the same Kind and says whether it is the same chart (`True/SameChart`), a different one (`False/DifferentChart`, same chart version, chart files differ), probably not comparable by content (`Unknown/SourcesDiffer`, another version from another source) or not comparable at all (`Unknown/ChartsNotComparable`); the oldest reads `True/NoEarlierDefinition`. `Ready` is unchanged and nothing is refused.
- **`status.chart` records `contentDigest` (sha256 over every file of the chart that was read) and `sourceDigest` (of the chart reference),** so one definition compares itself with another without fetching the other's chart. This changes the CompositionDefinition CRD: ship the `core-provider-crds` chart with or before core-provider; on an older CRD every pair reads `ChartsNotComparable`. A definition now also wakes the others of its Kind when its recorded digests change. See [api.md](api.md#statuschartcontentdigest-and-sourcedigest-and-the-kindfromonechart-condition-984).

## The schema ConfigMap of a namespace carries the owner's schema (#991, 2026-12-22)

- **Two definitions of one Kind and version in one namespace whose charts differ shared one ConfigMap, and it kept the FOLLOWER's schema for good,** while the CRD the API server validates against comes from the owner's chart: a form drawn from the ConfigMap could offer fields the API server does not know and leave out required ones. (The first description of #991, a write loop, was wrong: only the follower compared the content, so there was no loop.)
- **One publisher per namespace:** the definition that is not a follower (the owner), else the oldest follower. A follower in the owner's namespace neither writes a differing schema nor reports itself out of date because of it; a follower whose owner is in another namespace keeps its own copy there; two followers in one namespace, owner elsewhere: the oldest publishes. The owner now compares the ConfigMap's content too (one read per pass, no write or Update when it is right), so a ConfigMap an earlier version left with the follower's schema is put right without a spec change. When the owner is deleted, the definition that publishes next publishes its own schema.

## `display` on every reason of a condition other than Ready (#996, 2026-12-22)

- **`docs/cd-ready-reasons.json` says how to show each reason of a condition other than `Ready`:** a new entry-level field `display` (`none`, `info`, `warning`, `error`), next to `verdict`, declared with the reason in `internal/cdreason` (`Doc.Display`) and required by a test on every non-Ready row and refused on a Ready row. The rule: `error` only if something does not work for people now, `warning` if somebody should do something, `info` if it is good to know, `none` otherwise. The value belongs to the reason, not to the condition's type (`ApiRefRBACComplete` is left out of some pages as a whole, yet `RESTActionForbidden` is a warning).
- **Additive:** `schemaVersion` stays 1, `verdict` stays `null` on these entries, a consumer that does not know the field behaves as before, and `docs/cd-ready-reasons.registry.json` (the Ready-only registry-schema-v1 file) is unchanged.

## CRD descriptions are help text for the person using the field (#948, 2026-12-22)

- **Every description in the generated CRDs of `CompositionDefinition`, `KubernetesTarget` and `ControllerProfile` is now one or two plain sentences for the person who sets or reads the field,** because the portal builds its "Install blueprint" form from the CRD and shows them as help text. They began as developer notes: a commented-out Go line was the description of `spec.chart`, `spec.chart.url` read "Url: oci or tgz full url", `passwordRef` had 2,069 characters, and `spec` itself named a person and a date. Descriptions only: no field, default, validation, printer column or order changed (checked by comparing the three CRDs with every `description` removed).
- **The engineering notes were not deleted:** each stays in the Go comment of its field or type, unchanged, below a line that holds only `---`. controller-gen stops reading a description there (controller-tools `pkg/markers/zip.go`).
- **The texts say what the code does, which changed three of them.** An empty `spec.chart.version` is the newest stable version, for an OCI chart and for a Helm repository (it was documented as needed for both); `spec.controller.workers` and `resyncInterval` default to the installation's values, 10 and 60s in the chart as shipped (the text said 1 and 3m, the controller binary's own values); `spec.controller.resources` defaults to the chart's requests of 50m CPU and 128Mi (the text said none). `spec.upgradePolicy` now says that `krateo.io/upgrade-to-version` goes on the CompositionDefinition, not on a composition, and that its value is the served version (`v2-0-0` for chart 2.0.0); `docs/api.md` says the same and no longer says that `chart.version` is the CRD version (it is the `Chart.yaml` version of the fetched chart) or that `version` and `repo` are limited to 20 characters (64 and 256).
- **`TestGeneratedCRDDescriptionsAreForThePersonUsingThem` keeps it so.** It reads the generated CRDs, every field, and fails on a person's name, a date, an issue number, `docs/`, `gofmt`, a Go struct tag, `controller-gen`, `§`, another repository's name, a text that begins with its Go name followed by `:` or `is`, a spec field without a description, and a spec description over 400 characters. Texts that come from Kubernetes or provider-runtime types (conditions, container resources, a Secret reference's key, name and namespace) are exempt by path.

## A chart that only looks up a Namespace no longer makes the controller create or label it (#1013, 2026-12-23)

- **A Namespace the chart does not render was created, or labelled `managed-by: Helm` with this composition's release annotations, because the chart looked it up.** chart-inspector reports a `lookup` of a Namespace as a named observation narrowed to `get, list, watch`; the composition controller turned every named observation of a Namespace into "create it, and mark it for Helm to adopt", whatever the verbs. A missing Namespace was created by a template that only asks whether it exists; an existing one without a `managed-by` label (a hand-made one, a system one) was labelled; two compositions that look up the same Namespace each wrote their own release name into it on every pass. A Namespace that names another manager was already left alone (#294).
- **Now only an observation that may create the object adds the Namespace:** verbs empty (an older chart-inspector), or containing `*` or `create`. A read-only observation yields its read rule and nothing else. A Namespace the chart renders (manifest or hook), and the release's own namespace, are unchanged. core-provider's granter derives rules only and creates no Namespace, so it needed no change.
- **Recognise Namespaces labelled earlier:** label `app.kubernetes.io/managed-by: Helm` with an annotation `meta.helm.sh/release-name` naming a release whose manifest does not contain the Namespace (`helm get manifest <release> -n <ns>` has no `kind: Namespace` with that name). Existing labels and annotations are left as they are: from the object alone it cannot be told whether a release really owns the Namespace, so remove them by hand where it does not. Example: `kubectl get ns -l app.kubernetes.io/managed-by=Helm -o custom-columns=NAME:.metadata.name,RELEASE:.metadata.annotations.meta\.helm\.sh/release-name`.

## Errors on Secrets and ConfigMaps no longer include details (2026-12-23)

- **When the API server refuses a request on a Secret or a ConfigMap, the error says who asked for what, the reason, the code and the top-level field, for example `patch of Secret "ns/name" was refused: Invalid (422); details withheld, the object is a Secret`.** The code, reason, causes' types, retry delay and the name of a denying admission webhook stay, so retries, conflicts and reason checks work as before. To see the full answer, apply the same object by hand with your own rights.
- One transport (`internal/tools/secretstatus`, the same file in the three modules) does it for every client, helm's included. `rest.Config.WrapTransport` must therefore never be assigned, only extended with `Wrap`; a test refuses an assignment.
- The request log of a composition with the verbose annotation has method, path, status, duration and content type, and no bodies.

## The audit trail of a deletion has the right time, id and number; repeated conflicts are no failures (#1016, #1014, 2026-12-23)

- **A child with a provider's finalizer was recorded as deleted only after it was gone.** The controller deletes such children itself before `helm uninstall`, and recorded nothing; the uninstall then counted them, because helm tolerates a 404. The record therefore came after the external call it explains, and had no uid. Now the controller records its own DELETE when it sends it, with the uid it read and put into the request's precondition, and the uninstall leaves out what it finds gone. A 409 is read again: a replaced object is counted, a refusal by an admission webhook with that code is a failure record and never keeps the teardown waiting. The other children's records carry the uid too. No additional request, except one read after a 409.
- **A version migration left a failure for every 409 it repeated.** core-provider writes a composition's version label back and tries again when somebody else was faster. A conflict that is repeated is now counted (`conflict_retried`); only one that ended the operation is a failure record, also when the next attempt failed at its read. An attempt without an answer keeps its record, because it may have taken effect. The rule holds for all four writes core-provider repeats in a loop.
- `docs/design/audit-controller-records.md` has both rules and their limits.

## A composition held on its version gets its changes again (#1029, 2026-12-23)

- **`upgradePolicy: Manual` or `Paused` froze the values of what it kept.** When the definition moved to another chart version, forward or back, the controller of the version left behind took itself for retiring (#519): it repaired drift, held back every change to the values, every install and every recovery, and `Ready` stayed `True`. Under these policies nobody else takes over, so the change was never applied. The controller now reads the definition's policy and is retiring only when the compositions really move: `Automatic`, or `Manual` with the approval.
- **A pass stops when the composition moved meanwhile.** A pass of the old controller that began before the approval could otherwise repair "drift" against the new version's objects; a new revision was already stopped by its status conflict (#526). The read before the write that already looks for a deletion now looks at the version label too: in `Observe`, `Update`, before a failed install is repeated and before a stuck operation is recovered.
- Found by measuring the way back from a chart version with some compositions already moved.
- `docs/api.md` says how one composition can be moved ahead of the others, and what moves it back.

## Audit records survive a short absence of their receiver (#1049, 2026-12-24)

- **A batch was lost when nobody listened at the OTLP endpoint,** for example for the seconds in which a node's collector pod is replaced: the exporter repeats a request only when the receiver answers "busy", not when the connection is refused. It is now sent again for up to 5 minutes, while new records wait in the queue.
- **New gauges `core_provider_audit_records_undelivered` and `composition_audit_records_undelivered`** say how many records have not arrived. A value that stays above 0 is a loss.
- A shutdown ends the waiting: one last attempt within its limit of 5 seconds.

## A composition says when its chart sets fields that the kind does not have (#734, 2026-12-24)

- **Such a field has no effect, and nobody was told.** Helm 3 sends it, the API server drops it. Helm 4 writes with a server-side apply, which the server refuses for the same field (under every field-validation setting, so there it can't be a warning). The new condition `FieldsDeclared` on every composition names the objects and the fields while they are still harmless. Counted over the platform's own charts with default values: 2 of 80.
- **It judges by the schemas the server publishes, with the server's own conversion code, and only reads:** one GET per API version used, once per content of a release. A dry run gives the same answer (a test compares them), but for admission webhooks and the audit log it is a write. What can't be checked is `Unknown`, never "all declared"; that includes a list with two entries of one key, which an apply refuses as well.
- `docs/configuration.md` has the gauge and a command that lists the compositions concerned.
- **`docs/ready-reasons.json` has a `display` on every reason whose condition is not `Ready`** (`none`, `info`, `warning`, `error`), as `docs/cd-ready-reasons.json` has since #996, so that a page needs no list of its own to know that a `False` is no failure.

## A release whose upgrade was interrupted recovers although a definition was removed (2026-12-24)

- **A controller killed in the middle of an upgrade that removes a CompositionDefinition left its release stuck.** The controller that takes over rolls back to the last deployed revision, and Helm refuses that when the revision names a kind that is no longer served: every pass failed with `no matches for kind` and left another `pending-rollback` revision, until someone deleted those records. The rollback now leaves such objects out (plumbing `LeaveOutUnserved`), says so in the event `ObjectsLeftOut`, and the next pass upgrades as usual, with its hooks.
- **A composition that is deleted while its parent's upgrade is unfinished waits for that upgrade also with its new controller.** When the definition moves in the same upgrade, the new version's controller may take over the composition that is being deleted. It saw no version difference any more and uninstalled at once, although the parent could still have been rolled back to a revision that has the composition. A composition that is a Helm hook of its parent's chart doesn't wait: Helm itself waits for its deletion.
- Found by a test that kills the parent's controller at that moment.

## What belongs to a composition stays with it over a chart version (2026-12-24)

- **A Role or RoleBinding with an `ownerReference` to a composition was left over, or in a rare case lost, after an update.** The reference names an API version, and a composition's API versions are chart versions: the old one is removed some minutes after the update. When the composition is deleted later, Kubernetes' garbage collector can't look the owner up any more and keeps the object for ever. While it still knows the old version it gets 404 for the owner and deletes the object although the composition exists; that needs a look at the object in that short time. core-provider now moves the reference to a version that stays before the old one goes, and keeps the old one while a reference is left that can't move (#1052).
- **References whose version is already gone are repaired at the start and then every 5 minutes.** If the composition exists, the reference moves. If it doesn't, a Role or RoleBinding with the label `krateo.io/shared-composition: "true"` gets a version that Kubernetes can look up, and Kubernetes removes it. Everything else is only reported, with the event `OwnerReferenceDangling`.

## A composition is not Ready before its new children are (#1055, 2026-12-24)

- **A pass that upgraded the release judged `Ready` by the children of the revision before.** They were all ready, so the composition read `Ready=True` for some seconds, until the update recorded the new children. It is judged by what the release holds now. `status.managed` is still written by the update, so for that one pass `managedChildrenCount` is ahead of it.
- Found by logging fresh installs of a large umbrella chart second by second.

## A composition can be written with server-side apply after a chart version change (#1058, 2026-12-24)

- **After a composition moved to another chart version, `kubectl apply --server-side` on it was refused for good, also with `--force-conflicts`.** Before a server-side apply, the API server converts the object to the version named in every `managedFields` entry. The entries still named the old chart version, and that fails when the CRD no longer has it (`request to convert CR to an invalid group/version`) or when the composition sets a field that it doesn't declare (`field not declared in schema`). Every other write kept working. The composition controller now brings the entries to the composition's own version at the start of its next pass. Everybody keeps the fields they own: a composition's CRD has no conversion webhook, so a field has the same name in every version.
- The write is refused when somebody changed the composition in between, and the next pass does it. It never fails a pass.

## Every child waits for its parent's unfinished upgrade (#1059, 2026-12-24)

- **A child composition that an upgrade of its parent removed was uninstalled at once when its definition didn't move.** If that upgrade was interrupted and rolled back, the child came back without what its first release had stored. Until now only a child whose definition moved in the same upgrade waited. Now every child that a parent renders asks the parent's Helm release first, and waits while a revision is unfinished (`WaitingForParentRelease`).
- **When a later revision has the child again, its release is kept**, and the child that the parent creates again takes it over. The child waits until that revision is 5 minutes old: the recovery of an interrupted upgrade rolls back and upgrades again, and that upgrade may remove the child for good. The event `CompositionDeleted` says so.
- As before, a child doesn't wait when it is a Helm hook of its parent's chart, or when the parent itself is being uninstalled. A child that somebody deletes by hand is uninstalled at once, unless an upgrade of its parent is running.

## The access to a deleted composition goes for certain (#1061, 2026-12-24)

- **A Role or RoleBinding with the label `krateo.io/shared-composition: "true"` could stay after its composition was deleted, and keep an old API version served.** core-provider moved its reference to a served version and left the deletion to Kubernetes. The garbage collector doesn't look again at an object whose owner only changes its version, so after a restart of kube-controller-manager it never got to it. core-provider now deletes such an object itself, with the event `SharedAccessRemoved`, after two reads minutes apart that find no such composition. An object without the label, or with another owner, is only reported, as before.
- References no longer move to a version that is about to be removed.
- Found by a test with left-over roles.

## Scale to zero survives a version change (#1063, 2026-12-24)

- **After a version change, the controller of a definition with `spec.controller.scaleToZero` stayed up without instances** until the next change of the spec or a restart of core-provider. The version arrives in the status, after the spec, and only the spec change was followed. Now both are.
- **While such a controller wakes up, the definition reads `Ready=False/Creating`, not `Unavailable`.** Kubernetes starts no rollout when it scales from 0 to 1, so the wake looked like a lost pod. A controller that doesn't come up still reads `ControllerNotRunning` after 2 minutes.
- Measured on a cluster: the first instance is ready after 6.2 s with the controller at 0, and after 5.6 s with the controller running.

## A definition says since when compositions wait for a resting controller (#1064, 2026-12-24)

- **If a controller at 0 could not be started, nothing said so.** The compositions got no status, and the definition read `Ready=True/ScaledToZero`, with a composition or without. Now `status.scaleToZero.waitingSince` holds the time since when compositions wait, and `Ready` is `False/Creating`, then `False/ControllerNotRunning` after 2 minutes.
- **A resting controller's kind is looked at every 5 minutes**, not only when an event arrives. While compositions wait, it is looked at every 15 seconds; before, the time between two attempts grew to many minutes.

## Ready says when an update waits for the removal of an older version (#1068, 2026-12-24)

- **A definition that changes its chart version twice within about 7 minutes waits with the second change**: the version it left first is removed after 5 minutes, and only then is the new one added. `Ready` stayed `True/Available` with an empty message, and only `status.observedGeneration`, `status.apiVersion` and `status.servedVersionsPendingPrune` showed it. `Ready` still stays `True/Available`, since the current version keeps serving. Its message now names the version it waits for and the time.

## Four messages and a workflow say what is true (#341, #730, #787, #882, 2026-12-24)

- **"too many definitions" is gone** (#341). A composition whose definition can't be determined now says why: no definition has a status yet, none serves the kind, or several serve it at other versions, with their names.
- **Right after the install, `Ready=False/Creating` says "the release is installed; its children are checked next"** (#730). It said "Composition is up-to-date", also when a child had failed already.
- **The Event for a narrower CRD says that the cluster refuses values the chart accepts** (#787). It was listed among the notes with "nothing is lost". The Event's reason stays `SchemaGenerationNotes`.
- The workflow that publishes the test chart pushes with the shared action (#882).

## A child composition asks again when its parent's release cannot be read (2026-12-24)

- **A single failed read of the parent's release was taken for "go on".** A child composition asks its parent before it is uninstalled (#1059). When the parent's release couldn't be read, the child was uninstalled at once, also in the middle of the parent's upgrade. Now it asks again, for 2 minutes after the deletion at most, and the Event `WaitingForParentRelease` says so. After that the deletion goes on as before, so that it can always end.

## A definition is written less often (#1073, 2026-12-24)

- **Any CRD that came, went or changed a version made core-provider write every definition**, because `status.chartImages.capabilities.apiVersionsDigest` covers all APIs the cluster serves. Whoever watches definitions was woken for an unchanged image list. The stored digest now stays while the rest of `status.chartImages` does.
- **An update of core-provider wrote each definition three times**: the new digest beside the old `Ready=True`, then `Creating` while its controller was replaced, then `Available`. The first write now says `Creating` itself, so there are two. A restart without a change writes nothing, as before.

## A composition whose release is gone still deletes what it installed (2026-12-25)

- **What:** a composition that is deleted when its Helm release no longer exists deletes the objects its status records.
  Before, "no release" was read as "nothing to uninstall".
- **Which objects:** those that carry this release's `meta.helm.sh/release-name` and `release-namespace` now, with the uid
  that was read as a precondition. An object with `helm.sh/resource-policy` stays, in whatever way
  "keep" is written: Helm's uninstall leaves those too, and the drain before an uninstall and the hook Jobs now compare the same way. Objects in a namespace that is being deleted
  are left to Kubernetes.
- **Not known is not gone:** an object that can't be read or deleted fails the pass, and the finalizer stays.
  Only what is refused after the composition's own rights were released, the last step of a deletion, isn't asked again; the event names it.
- **Order:** objects with a provider's finalizer first, the rest when they are gone or the teardown grace is over. The
  chart's delete hooks can't run: they were in the release.
- **Nothing is deleted** when another composition has the same release name, when the parent replaces or restores this
  one, or when that can't be known because the parent's release is missing too.
- **Where it's reported:** the event `ReleaseLost` on the CompositionDefinition, the log, and
  `composition_teardown_without_release_objects_total`.
- **Also:** a hook Job in a namespace that is being deleted is left to Kubernetes. The controller had often lost the right to delete it by then, asked again on every pass, and kept the composition, and so the namespace, for good.
- **A deletion could wait for ever after the definition changed its version or its controller.** The rights a composition was given for its chart name the controller's ServiceAccount, and only a rendered chart moved them to the new one. When the chart refused its values or couldn't be read, the new controller had no rights to what lies outside the namespace. A deletion now moves the recorded rights without the chart.

## A composition forgets an object that is gone and no longer rendered (#1083, 2026-12-26)

- **Such an object kept a composition at `Ready=False/Creating` until the next change of its values or chart.** Something else deleted it, and the chart stopped rendering it, for instance because of a `lookup`. The pass found nothing to delete, wrote no revision, and the release went on listing the object. Now one new revision is written without it.
- An absent object that is still rendered is created again, as before. One whose existence can't be read stays in the release. Needs plumbing v1.152.0.

## Error messages when a chart refuses the values are shorter and uniform (2026-12-26)

- **What a composition shows when its chart refuses the values:** `ChartRenderable` names the file and the line, or says that the values do not satisfy the chart's schema. The sentence the chart's author wrote is shown for charts on a list (`errorTexts.checkedCharts`, `errorTexts.additionalCheckedCharts`). Conditions, events, logs and traces carry the same text.
- **chart-inspector words its errors itself, and the composition controller treats its own render the same way.** `publicerror.go` and `publicrender.go` are the two places; the controller gets its helm client from one function, and a test refuses a second one. Reasons, codes and everything that decides on an error are unchanged.
- **During an update an older chart-inspector may still answer.** It does not announce the capability `public-errors`, so the controller does not pass its text on.
- `docs/configuration.md` describes the setting.
## A refused composition has its own log line (#1020, 2026-12-26)

- **`composition refused` is written once per pass that fails because the chart can't be rendered**, with the condition's reason and the generation. An alert can match it instead of the text of an error. The keys and the cases without a line are in [cdc-events-and-logs.md](./internals/cdc-events-and-logs.md).
## A remote definition whose target is gone can be released (#1077, 2026-12-25)

- **`core.krateo.io/abandon-remote-seed` did not release the definition**, although the how-to says so. Two controllers hold a finalizer on a remote definition, and only one read the annotation. The one that mirrors the compositions reads it now, by the same rule.
- Only targets that can't be reached are skipped. The compositions on the hub are deleted as usual, and an Event `RemoteMirrorsAbandoned` names each skipped target.
## The ownership Lease goes with its controller (#1076)

- **The Lease of a removed controller stayed**, one per kind and version. It is now owned by the Role that grants it. core-provider deletes that Role after the controller has stopped, and Kubernetes then removes the Lease.
- The controller sets the owner itself, beside its announcement. For that, it may read that one Role. core-provider still has no right to delete Leases.
- A Lease that an earlier version left has no owner, and stays. It has no effect and can be deleted by hand.
## Objects that two applications share are named (#1075, 2026-12-26)

- **Two Helm releases can render the same object; each then overwrites what the other wrote, and deleting either deletes it for both.** The composition controller now says so: the Event `ObjectsShared` on the composition names the object, the log line also the other release, and `composition_shared_objects{owner}` counts such objects.
- **Nothing else changes.** An object whose former release is gone isn't reported. When the other release can't be looked up, the Event says that.
## Removing the core-provider-crds chart no longer removes the definitions (2026-12-26)

- **`helm uninstall core-provider-crds` deleted the CRDs, and with them every CompositionDefinition and what it had installed.** The three CRDs now carry `helm.sh/resource-policy: keep`. The same release name in the same namespace takes them back; Helm refuses them under another name.
- The policy takes effect once this version of the chart is installed: Helm reads it from the release that it uninstalls.

## A self-heal leaves Ready alone, and says when it never ends (#1091, #1092, 2026-12-26)

- **Every self-heal wrote `Ready=False/HelmOperationInProgress` and, a second later, `True` again.** It writes only `status.helmOperation` now. An operation for a new generation or another chart version still shows in `Ready`.
- **Two programs that fight over one field were seen by nobody**, because each repair is a success. The event `RepairedAgain`, a log line and `composition_repeated_repairs_total` say so from the fifth repair of a path within an hour. A span of time and not passes in a row, so the resync interval doesn't matter.

## A parent says when a child won't get ready by itself (#1088, 2026-12-26)

- **A child whose chart refused its values looked like one that is still starting.** Its parent said only "managed children not healthy" with the child's name, and people waited. Now the reason stands beside the name, with "does not resolve by itself", and such children come first. The parent's `Ready` keeps its status and reason. The child's own message isn't repeated.

## A new composition gets Ready without waiting for the periodic looks (2026-12-26)

- **With 2,000 compositions of one kind, a new one said `Creating` for almost ten minutes, although its objects were available after two seconds.** The look after a create or update joined the end of the periodic looks' row. unstructured-runtime v1.51.4 gives it normal priority: after changes of a spec and deletions, before the periodic looks (unstructured-runtime#198).

## A composition no longer waits in the queue twice (2026-12-27)

- **The look after a write could delete the queue mark of the periodic look that was still waiting**, and the next resync queued a second one. The entry above made it more frequent, because that look now runs first: in one measurement with 2,000 compositions (2.13.198), 1,879 stood in the queue twice after 20 minutes, against 870 before. A composition whose objects weren't available at the first look waited a whole longer round. unstructured-runtime v1.51.5 gives each mark to one event, and a pass deletes only its own (unstructured-runtime#201).

## A refused schema names its fields (#1085, 2026-12-26)

- **`status.refusedValues` lists the fields that the chart's `values.schema.json` refused**, as JSON pointers into the spec with a kind of fault, so a page can mark them in a form. Until now there was only the sentence in `ChartRenderable`.
- **The paths hold only names that the schema declares.** A key that somebody chose isn't named, and `global`, which Krateo sets, isn't listed.
- plumbing evaluates the schema a second time after helm has refused, to learn where. chart-inspector sends the list in the `details` of its answer. An older chart-inspector sends none, and the field is absent.

## A pass decodes the API description once (plumbing v1.155.0, 2026-12-26)

- **Before each Helm revision, and on every pass, Helm asks for each kind whether the API server checks unknown fields.** Every pass decoded the documents for that again, under a lock of the whole process. With 2,000 compositions, 9 of 10 workers were found there. The answer is now kept with the hash of its document. How much faster a pass gets is not measured yet.

## A chart that has only hooks is recognised after a failed install (#1098, 2026-12-26)

- **When the first install of such a chart failed, the composition stopped there.** It wasn't installed again, and when it was deleted, it stayed in deletion until an administrator removed an annotation. Helm keeps hooks out of a release's manifest, and the controller looked only there to learn whose release it is.
- When no object in the manifest names a composition, the controller now reads the owner from the values that the release was installed with. All four fields must be there: group, resource, name and namespace.
- **The release of another composition under the same name is now refused for such charts too.** Before, it could be upgraded or uninstalled.
- A manifest that can't be decoded still counts as "can't tell".

## CI: a failed download of the test API server says so (#1095, 2026-12-26)

- **`export X="$(setup-envtest …)"` hid a failed download**, and the job ended in an error about something else. `.github/scripts/envtest-assets.sh` tries four times and then fails with its own message.

## ApiResolved goes when the apiRef goes (#1099, 2026-12-26)

- **After `spec.apiRef` was removed from a definition, its compositions kept the last `ApiResolved`**, also a `False` one, because only a pass with an `apiRef` wrote the condition and nothing removed it. The next pass without an `apiRef` removes it now.

## Docs: the graceful pause needs no edit, and kubectl's cache (2026-12-27)

- **`krateo.io/gracefully-paused` takes effect by itself**, after one more Helm revision. The page said that it waits for the next change. Tested on 2.13.194.
- **After a version is no longer served, `kubectl delete --all` can find nothing and exit with 0**, because kubectl keeps the list of versions in a cache. `docs/internals/gotchas.md` says how to renew it.

## A child with an unusable pagination block counts as failed (plumbing v1.156.0, 2026-12-27)

- **A child at `Ready=False/PaginationNotWalkable` (oasgen-provider 1.24.0) made its parent look as if it were still starting.** The declaration has to be corrected, so the parent is now `Unavailable` and names the reason beside the child.
- `PaginationIncompleteAtMaxPages` still counts as "not ready yet", because a correct declaration can give it too.

## Which Secrets a definition and a target may name (`secretReferences`, 2026-12-26)

- **Two new settings, each `off`, `report` or `on`, and each on its own.** With `secretReferences.namespace`, a Secret is used only in the namespace of the object that names it (`passwordRef`, `pullSecretRef`, `kubeconfigRef`). With `secretReferences.server`, a password or a token is sent only to the server that its Secret names: `passwordRef` needs the annotation `core.krateo.io/chart-registry` on the Secret, `spec.authnUrl` of a KubernetesTarget the annotation `core.krateo.io/authn-host` on the kubeconfig Secret. `docs/configuration.md` has the tables.
- **An update refuses nothing.** `namespace` starts at `report`: a Warning event `SecretReferenceWouldBeRefused` says what `on` would refuse. `server` starts at `off`.
- **New Ready reason `SecretReferenceRefused`** on a CompositionDefinition and a KubernetesTarget. A parent composition reads such a child as failed. Deleting works as before.
- The annotation `core.krateo.io/chart-registry` travels with the copy of a chart Secret on a remote target while `secretReferences.server` is not `off`.
- **While a target's kubeconfig Secret can't be used, a definition being deleted reports its target as `Down`.** It showed the state of the management cluster.

## Deleting beside another composition's release, hooks only, and a library update (2026-12-29)

- **A composition whose Helm release name another one holds can be deleted** (#1102). It was refused without end. When it records nothing of its own, its deletion ends; the other one's release and objects aren't touched, and the event `CompositionDeleted` says why nothing was uninstalled.
- **A composition with only hooks is no longer updated on every look** (#1111). Its release has an empty manifest and so an empty digest, which was read as "never recorded".
- **A chart that writes an empty `annotations` value on its own line installs** (plumbing v1.156.1). The kyverno chart 3.9.2 does it 11 times.

## The audit queue says how many records wait (2026-12-29)

- **core-provider and the composition controllers send audit records through the queue of the audit library** (v0.36.0). It sends a request again until the endpoint has answered it, with no limit of time. Its limits, metrics and messages are in `docs/configuration.md`.
- **Metrics:** `krateo.audit.queue.waiting`, `krateo.audit.queue.waiting.oldest_age` and `krateo.audit.queue.not_sent` replace the gauges `core_provider_audit_records_undelivered` and `composition_audit_records_undelivered`.
- **Messages:** WARN `OTLP export failed` and `OTLP export works again` replace `audit records are not reaching the OTLP endpoint` and `audit records reach the OTLP endpoint again`. `audit records were not delivered before the process exited` stays, is the last line and has the exact number.
- **Every end of a composition controller goes through the same exit** (#1105): no more changes to the cluster, then the audit records (up to 15 s), then metrics, traces and logs, each with a limit. `terminationGracePeriodSeconds` and `cdc.terminationGracePeriodSeconds` are 75 now, to hold it.
- **`OTEL_EXPORTER_OTLP_ENDPOINT` is an `env` entry of the controllers whenever an endpoint is configured**, and one in `cdc.env` also wins over the agent on the node. The controllers' pods carry the label `krateo.io/controller-version`, the chart's app version.
- **The logs and audit records of a composition controller carry `service.version`**, as its metrics do.
- **Needs krateo-observability 0.1.130 or later**, which reads the new messages and counters.

## The derived role states its verbs per object name (2026-12-29)

- **The rules of `<release>-krateo-rbac` give each object name the verbs of its own observations**, one rule per set of verbs. Both writers derive them the same way (`docs/design/rbac-derivation-parity.json`). `docs/configuration.md`, "What the derived roles allow", has the rules.
- **An existing role gets the new rules beside its earlier ones.** The earlier ones go with `COMPOSITION_CONTROLLER_RBAC_PRUNE` and `rbacGranter.prune` at `on`.
- **The removal of stale rules waits until the release's dropped objects are deleted**: the controller holds with `gate_undeleted_objects`, the granter with `release_holds_object`.

## Audit records say what a role gained and lost (2026-12-29)

- **A record of a write to a Role or a ClusterRole says which permissions the write gave and took** (`krateo.audit.access.rules_added` and `rules_removed`, plumbing `kubeutil/rbacdiff`). When that isn't known, the record names both as missing; it never reads as "nothing changed".
- **The roles and bindings derived for a composition get audit records**, `rbac.apply` and `rbac.delete`, with the composition as the cause, from the composition controller and from core-provider's granter.

## A new version no longer waits for its own applications (2026-12-29)

- **A new chart version was refused for good when the definition's own applications held an older version and three versions did not fit into one CRD.** An application carries the version it was last written through. A client that names no version, such as `kubectl annotate <plural>.composition.krateo.io`, writes through the oldest one while it is still served, so an application could fall back after its move. Only a finished add moved it again.
- **Now the pass that finds no room moves those applications to the version served now.** The older version is then released, and the new one is added after the usual five minutes. A platform that is already stuck continues by itself after the update of core-provider. `upgradePolicy` still decides whether an application may move.

## A refused chart that can recover is not said to need a change (2026-12-31)

- **`ChartRenderable=False/TemplateRefused` no longer says that it does not resolve by itself** (#1005). A chart that looks something up in the cluster fails the same way while the lookup can't be answered, and recovers alone. Reason names and statuses are unchanged.
- **A parent names such a child as `(TemplateRefused: its chart refused to render)`.** `ValuesSchemaViolation` keeps "does not resolve by itself".
- **chart-inspector's readiness probe asks `/readyz`** (#415) instead of only opening the port. Liveness stays a TCP check. A `tcpSocket` or `exec` probe set in `chartInspector.readinessProbe` still replaces it.

## A write that changes nothing leaves a controller's Deployment alone (2026-12-31)

- **core-provider keeps the annotations and labels that others set on the Deployments it writes** (#1108): of a controller pool, of a single controller, and of the chart-inspector copy on a remote target. It removed `deployment.kubernetes.io/revision` with every write, Kubernetes put it back, and one write that changed nothing became three with a new `generation`.
- **What core-provider stops setting still goes.** Kubernetes records in `metadata.managedFields` who set an annotation or a label. One that only core-provider set, or that has no record, is removed as before.
- **This holds for the pod template too.** The next write of core-provider no longer removes the annotation of `kubectl rollout restart`, which restarted the pods a second time.

## The clean-up of old role rules keeps the right to delete what is still there (2026-12-31)

- **A release can forget an object that is still there.** After an ordinary upgrade it does not: an object that Helm failed to delete stays in the release, and the clean-up waits. It does after the rollback of an interrupted upgrade that had created the object, after an upgrade that follows a failed one run by hand with Helm, and after a lost release is installed again. The clean-up of old role rules (`COMPOSITION_CONTROLLER_RBAC_PRUNE` at `on`) then removed the right to delete it. Now it looks in the cluster first and keeps that right until the object is gone, belongs to somebody else, or is marked to be kept. What cannot be read counts as still there. The metric `composition_rbac_prune_total` counts it as `held`, with `object_not_deleted` or `object_unreadable`.
- **`report` still changes nothing.** The clean-up of core-provider's granter (`rbacGranter.prune`) does not have this check yet.
- **Deleting an application whose roles carry no owner label checks each role and binding first** (#300): one that a Helm release owns, or that carries `helm.sh/resource-policy`, stays. The write side refused the former already.

## A write without a version no longer takes a composition back to the old version (2026-12-31)

- **A composition that core-provider moved to the new chart version stays there when a command names no version** (#1125). Such a command goes through the version that comes first in alphabetical order, usually the older one while two are served, and the composition went back to the older version's controller until the next pass. The move now records the versions it left (`krateo.io/composition-left-versions`), and the admission policy keeps the label for writes through them.
- **Still name the version while two are served**: `kubectl annotate <plural>.<version>.composition.krateo.io <name> ...`. Without it the write still loses the fields that only the newer version has.
- **Moving one composition by hand**: the command in `docs/api.md` (`upgradePolicy`) now sets the label too. The earlier one, with an empty patch, does nothing when core-provider had already moved the composition away from that version, for example after a definition went back to an older chart version.
- **The five minutes before an old version is removed start again** when core-provider had to move a composition away from it once more. The version was removed right after that move.
- A remote target gets the new policy with the next update of one of its definitions, or with the next upgrade of the target chart.

## A refused sign-in token is replaced at once (2026-12-31)

- **core-provider and composition-dynamic-controller sign in again when snowplow answers 401** (#425), and send the request once more. They kept using the refused token until shortly before it expired, so definitions and compositions with an `apiRef` stood still for up to a token's lifetime after authn stopped accepting it.
- **Only once per request, and only for a token older than 30 seconds:** a refusal with another cause doesn't lead to a sign-in for every request. A 503 changes nothing.

## A failed upgrade is repeated after growing pauses (2026-12-31)

- **The same failing Helm attempt no longer comes six times a minute for ever** (#1071). When Kubernetes refuses an object for what it says, such as a changed selector of a Deployment, the pauses grow from 30 seconds to 10 minutes. After any other failure they grow from 1 to 30 seconds, about the longest gap there was before. The same holds for a failed first install. `docs/usage.md`, "An upgrade or install that keeps failing", has the table.
- **A change to the composition or its definition, and a requested reconciliation, are tried at once.** Drift is still repaired and a stuck release still recovered during a pause.
- **`Ready` also says when the next attempt comes.** No reason is new; the message changes only with an attempt.

## A change is handled before periodic looks at other applications (2027-01-02)

- **The controllers of compositions handle a change before the periodic looks at other compositions**, also when a look at the changed composition already waits. A change made while a pass runs gets one more pass right after it, however many changes came. unstructured-runtime v1.52.0.
- **A corrected value is tried at once.** A change ends the pause after a failed pass: five times in a row for one composition, and after that once a minute.
- **The messages of a create without an answer name one more way out** (`CreateOutcomeUnknown`, `CreateOutcomeUnresolved`, `DeletionWaitsOnCreateOutcome`). Reasons and statuses are unchanged.
- **`docs/configuration.md` says that `COMPOSITION_CONTROLLER_RBAC_GRANT=wait` is not ready for use yet** and should stay unset.

## core-provider's role lists its verbs (2027-01-02)

- **core-provider's ClusterRole lists its verbs**, and a test keeps it that way.

## chart-inspector can read listed kinds only (2027-01-02)

- **New setting `chartInspector.kinds.mode`** (`off`, `report`, `on`; `off` changes nothing). With `on`, chart-inspector reads the kinds of Kubernetes that the chart lists, and the kinds of the cluster's CRDs, which core-provider keeps in a second ClusterRole. `docs/configuration.md` has the details.
- **chart-inspector has a new answer, HTTP 503 `KindNotReadableYet`:** it may not read a kind yet. A composition waits then, as for a chart-inspector that gives no answer. No `Ready` reason is new.
- **While `Ready` is kept without an assessment, its message says "chart-inspector could not assess it"** instead of "gave no answer", in every mode.
