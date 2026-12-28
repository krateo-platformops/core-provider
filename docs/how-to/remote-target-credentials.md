---
type: Usage
title: "How-to: credentials for remote deployment targets (ESO)"
description: Wiring a KubernetesTarget's kubeconfig Secret with External Secrets Operator — the contract, target-side RBAC, and rotation recipes.
resource: kubernetestargets.core.krateo.io
tags: [how-to, multicluster, eso, credentials]
timestamp: 2026-08-07T00:00:00Z
---

# How-to: credentials for remote deployment targets (with External Secrets Operator)

When a `CompositionDefinition` references a remote cluster via
`spec.deploy.targetRef`, core-provider resolves the named **namespaced
`KubernetesTarget`** (in the `CompositionDefinition`'s OWN namespace), then the kubeconfig
Secret it points at. core-provider is a **pure
consumer of a native Kubernetes Secret**: it reads the kubeconfig on every reconcile and
re-reconciles promptly when the Secret (or the KubernetesTarget) changes — watches are
wired in the controller. It does **not** mint or rotate credentials itself — that is
delegated to your secret manager via **External Secrets Operator (ESO)**.

## The contract

```yaml
# Namespaced: lives in the SAME namespace as every CompositionDefinition that
# references it (targetRef is resolved in the referencing object's own namespace).
apiVersion: core.krateo.io/v1alpha1
kind: KubernetesTarget
metadata:
  name: prod-eu
  namespace: demo-system
spec:
  kubeconfigRef:
    name: prod-eu-kubeconfig     # a native Secret in the management cluster
    namespace: demo-system
    key: kubeconfig              # key holding a complete kubeconfig
---
apiVersion: core.krateo.io/v1alpha1
kind: CompositionDefinition
metadata:
  name: fireworksapp-remote
  namespace: demo-system
spec:
  chart:
    url: https://example.com/fireworks-app-0.1.0.tgz
  deploy:
    targetRef:
      name: prod-eu             # the KubernetesTarget above, same namespace
```

The Secret value under `key` must be a complete kubeconfig that authenticates to the
target cluster (a token+`server`(+`ca.crt`) Secret shape — the form ESO mints for
ServiceAccount tokens — is also accepted since #36). See **RBAC for the target identity** below for what it needs to be able
to do.

## RBAC for the target identity

In the target, the bound identity installs the generated **CustomResourceDefinition**,
the **composition-dynamic-controller** (`Deployment` + `Service` + `ConfigMap` +
`ServiceAccount`), the **RBAC** that controller runs as (`Role`/`ClusterRole` +
bindings), **mirrors each hub Composition onto the spoke** (it creates and updates the
`composition.krateo.io` instance there, reads its status back, and deletes the mirrors it owns), seeds
the shadow `CompositionDefinition` (`core.krateo.io`), and cleans up on delete.

A `ClusterRole` covering this is in
[`remote-target-rbac.yaml`](remote-target-rbac.yaml). It grants exactly the calls core-provider sends
to a spoke, and tests hold it to the code (the real mirror, seed and teardown paths run against an
apiserver as an identity bound to this role). A role copied from an earlier release that grants
`composition.krateo.io` only `get`/`list`/`watch`/`delete` is refused at the first mirror with
`<kind>.composition.krateo.io is forbidden: ... cannot create resource`; the role needs `create` and
`update` there too. **Important caveat:** because the
RBAC it creates for the controller carries permissions *derived from each chart*, the
target identity must be allowed to grant them. Kubernetes privilege-escalation
prevention therefore requires `bind` **and** `escalate` on `rbac.authorization.k8s.io`
(already in the manifest) — without them, creating a Role/ClusterRole whose permissions
exceed the identity's own is rejected. For this reason a fully-static least-privilege
role is not achievable in the general case; `cluster-admin` is the simplest equivalent,
and the provided `ClusterRole` is the tightest practical alternative.

The identity must also be able to `get` the core `namespaces` resource (the manifest above grants it):
core-provider reads the target's `kube-system` Namespace UID to tell the target from the hub cluster
(`TargetIsHub`) before any write. A credential that can read `/version` but not that Namespace turns the
target `AuthFailed`. It also reads (`get`, `list`) the objects it would seed, to report which are not its own
(the `SeedOwnership` condition, see [kubernetestarget-reasons.md](../kubernetestarget-reasons.md)), and it
only updates or deletes what carries `core.krateo.io/seeded-by-hub` for its own hub. A target Namespace
without that label is never deleted.

Bind it to the target ServiceAccount referenced by your kubeconfig:

```bash
kubectl apply -f remote-target-rbac.yaml
kubectl create clusterrolebinding core-provider-remote \
  --clusterrole=core-provider-remote-target \
  --serviceaccount=kube-system:core-provider-remote
```

## Rotation model

- **ESO owns rotation.** It syncs the kubeconfig (or a token rendered into a kubeconfig)
  from your backing store (Vault, AWS/GCP/Azure secret managers, …) into the Secret above,
  refreshing on `spec.refreshInterval`.
- **core-provider reacts.** It re-reads the Secret each reconcile and the controller's
  Secret watch enqueues the `CompositionDefinition` as soon as the Secret changes, so a
  rotation is picked up promptly rather than at the next poll.
- **No bespoke renewal loop** lives in core-provider (design decision): the management
  cluster never holds a standing token-minting process; that responsibility is ESO's.

## Recipe A — sync an existing kubeconfig from a secret store

Store a ready kubeconfig in your backing store (e.g. Vault key
`secret/clusters/prod-eu` field `kubeconfig`) and sync it:

```yaml
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: prod-eu-kubeconfig
  namespace: demo-system
spec:
  refreshInterval: 1h
  secretStoreRef:
    name: vault-backend
    kind: SecretStore
  target:
    name: prod-eu-kubeconfig          # matches kubeconfigRef.name
    creationPolicy: Owner
  data:
  - secretKey: kubeconfig             # matches kubeconfigRef.key
    remoteRef:
      key: secret/clusters/prod-eu
      property: kubeconfig
```

## Recipe B — render a ServiceAccount token into a kubeconfig (rotating token)

When the backing store holds the target API endpoint, CA, and a (rotating) ServiceAccount
token separately, use ESO templating to assemble the kubeconfig. ESO re-renders on each
refresh, so token rotation flows straight through to core-provider:

```yaml
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: prod-eu-kubeconfig
  namespace: demo-system
spec:
  refreshInterval: 30m
  secretStoreRef:
    name: vault-backend
    kind: SecretStore
  target:
    name: prod-eu-kubeconfig
    creationPolicy: Owner
    template:
      engineVersion: v2
      data:
        kubeconfig: |
          apiVersion: v1
          kind: Config
          clusters:
          - name: prod-eu
            cluster:
              server: {{ .server }}
              certificate-authority-data: {{ .ca }}
          contexts:
          - name: prod-eu
            context: { cluster: prod-eu, user: core-provider }
          current-context: prod-eu
          users:
          - name: core-provider
            user:
              token: {{ .token }}
  data:
  - { secretKey: server, remoteRef: { key: secret/clusters/prod-eu, property: server } }
  - { secretKey: ca,     remoteRef: { key: secret/clusters/prod-eu, property: ca } }
  - { secretKey: token,  remoteRef: { key: secret/clusters/prod-eu, property: token } }
```

> Tip: provision the target ServiceAccount + RBAC and mint its (short-lived, rotating)
> token in the target cluster out-of-band (CI, a cluster-bootstrap job, or the cloud
> provider's IRSA/Workload-Identity flow), publishing the token to your secret store.
> core-provider only consumes the resulting kubeconfig.

## Target prerequisite: the composition-version policy

core-provider hosts no admission webhooks. Generated CRDs use `None` conversion, and the
`krateo.io/composition-version` label (which core-provider relies on for per-version
listing and migration) is stamped by a cluster-wide **`MutatingAdmissionPolicy`** —
in-apiserver CEL, no webhook server or cert.

Because composition **instances are created in the target cluster**, that policy must
exist **in the target**, not just the management cluster. For remote targets core-provider
**projects the policy into the target automatically** during bootstrap (create-if-absent,
alongside the generated CRD + RBAC + CDC), so no manual onboarding step is required. The
target credential must therefore allow creating `MutatingAdmissionPolicy` /
`MutatingAdmissionPolicyBinding` (cluster-scoped, group `admissionregistration.k8s.io`) in
addition to CRDs, RBAC and Deployments.

The projection is create-if-absent: if you prefer to manage the policy declaratively
yourself (or already ship it via a chart), an existing policy in the target is left
untouched. To install it explicitly, apply the `core-provider-target` chart (in this
monorepo at [`helm/target-chart/`](../../helm/target-chart); published per release) into
the target cluster:

```bash
helm install core-provider-target oci://ghcr.io/krateo-platformops/charts/core-provider-target \
  --version <X.Y.Z> --kube-context <target-cluster>
```

**Requirement:** the GA `MutatingAdmissionPolicy` API (`admissionregistration.k8s.io/v1`)
needs **Kubernetes ≥ 1.36** on the management cluster **and every target**. See
[`../design/multicluster-compositions.md`](../design/multicluster-compositions.md).

## Chart URL reachability (remote targets)

The composition's chart `packageURL` is resolved on the **management** cluster and passed through to
the projected `composition-dynamic-controller` **unchanged**. The cdc runs on the **target**, so the
chart URL must be reachable **from the target**:

- ✅ Public OCI / HTTPS registries (`ghcr.io`, `registry-1.docker.io`, a public chart host).
- ❌ A management-cluster-local URL — a Service DNS (`*.svc`, `*.cluster.local`), `localhost`, or a
  loopback / RFC-1918 / link-local IP — resolves on the hub but **not** on the spoke.

core-provider validates this: when a `CompositionDefinition` targets a remote cluster and the resolved
chart URL is cluster-local, it does **not** project the composition and instead sets an
`Unavailable` condition with reason **`RemoteChartUnreachable`** on the CR:

```
status.conditions:
  - type: Ready
    status: "False"
    reason: RemoteChartUnreachable
    message: 'chart "oci://...svc.cluster.local:5000/..." is cluster-local to the management
      cluster and unreachable from the remote target; publish it to a spoke-reachable registry
      (public OCI/HTTPS)'
```

**Fix:** publish the chart to a registry both clusters can reach. There is no in-cluster URL rewrite —
mirroring a hub-local registry to the spoke is out of scope by design.

## Accepted credential Secret shapes

core-provider is a pure consumer of native Secrets — it never mints or rotates credentials (that is
delegated to ESO). The `kubeconfigRef` Secret is read on every reconcile and may take either shape:

1. **kubeconfig blob** — a full kubeconfig under `kubeconfigRef.key`, whose user carries its
   credential **inline in the Secret**: a `token`, or `client-certificate-data` + `client-key-data`.
   A kubeconfig whose user sets `exec` or `auth-provider`, or points at a file (`tokenFile`,
   `client-certificate`, `client-key`), is **refused** before any client is built: the
   KubernetesTarget is `Ready=False` with reason `CredentialsNotExplicit`, because credentials must be
   explicit, carried in the Secret (nothing relies on a cloud metadata server, node identity or a
   file on the pod). A file set beside its inline variant is refused too. Only the user of the
   kubeconfig's `current-context` is judged. Managed clusters (GKE/EKS/AKS) are reached keylessly
   through shape (2): a token minted and rotated outside core-provider.

2. **token + server (+ ca.crt)** — the shape ESO emits when it mints and rotates a target
   ServiceAccount token via the TokenRequest API. No kubeconfig assembly needed; keys:
   - `token`  — the (short-lived, ESO-rotated) bearer token
   - `server` — the target API server URL, e.g. `https://spoke.example.com:6443`
   - `ca.crt` — the target cluster CA (optional; omit only for an already-trusted endpoint)

Shape (2) lets an `ExternalSecret` sync a minted SA token straight into the reference — no
TokenRequest renewal loop in core-provider. `kubeconfigRef.key` may stay `kubeconfig` (its absence is
what triggers the token-form fallback). Rotation on either shape is picked up automatically (the
Secret is re-read every reconcile and watched); `status.target.kubeconfigSecretResourceVersion`
records which version the last successful probe used.

With `secretReferences.namespace: "on"` the Secret must be in the KubernetesTarget's own namespace; otherwise it is not
read, and the target reads `SecretReferenceRefused`. With `secretReferences.server: "on"`, a `spec.authnUrl` must be
https, and the Secret names its host in the annotation `core.krateo.io/authn-host`. See [configuration.md](../configuration.md).

## Chart credentials projected onto a target, and deleting the target

A remote definition's chart credential Secret (`spec.chart.credentials.passwordRef`, or
`pullSecretRef`) is copied to the target so the controller there can pull a private chart. The
`KubernetesTarget` holds the finalizer `core.krateo.io/projected-credentials` from before the first
copy is written, because its kubeconfig is the only way to remove the copies later.

Deleting the target is therefore **refused** while copies are live (or cannot be listed because the
target is unreachable). Its `ProjectedCredentials` condition says why: `ProjectedCredentialsLive`
lists each copy as `namespace/name (used by <definition namespace>.<name>)`, never a value. Delete or
retarget the definitions; once the copies are gone the deletion completes by itself.

To delete the target anyway, for instance because the cluster is gone, annotate it with the reason:

```
kubectl annotate kubernetestarget -n <ns> <name> core.krateo.io/abandon-projected-credentials="cluster decommissioned"
```

The finalizer is then released, the copies are left on the target, and the `ProjectedCredentials`
condition (reason `ProjectedCredentialsAbandoned`), a Warning event and the log record your reason and
which copies were left behind. An empty reason does not count. The reasons are listed in
[kubernetestarget-reasons.md](../kubernetestarget-reasons.md).

## Re-checking a target now

A target is probed on every reconcile (every 2 minutes when healthy, 30 seconds when down). To probe now,
set a new value on the annotation `core.krateo.io/probe-requested-at` and wait until
`status.lastProbeRequest` equals it; `lastProbeTime`, `connectionStatus` and the Ready reason and message
are then that probe's result. See the KubernetesTarget section of [api.md](../api.md).

```
kubectl annotate --overwrite kubernetestarget -n <ns> <name> core.krateo.io/probe-requested-at="$(date -u +%FT%TZ)"
```

## Deleting a remote definition whose target cannot be reached

Deleting a remote `CompositionDefinition` removes what core-provider seeded on its target, and only what
it seeded: it first identifies the target (the UID of its `kube-system` Namespace) so it never deletes on
a cluster it cannot tell from the hub. When the target cannot be reached or identified, or its
KubernetesTarget or kubeconfig Secret cannot be read (a deleted or revoked kubeconfig), nothing is
deleted, the finalizer is held, and the definition's `Ready` condition reads `False` with reason
`TeardownAwaitingDecision`. It is terminal until a person acts: restore the target and the deletion
completes by itself, or annotate the definition with a reason to release it:

```
kubectl annotate compositiondefinition -n <ns> <name> core.krateo.io/abandon-remote-seed="cluster decommissioned"
```

The definition is then released and **nothing is deleted on the target**: whatever core-provider seeded
there stays, and so do the mirrors of its compositions. The compositions of this definition on the hub are
deleted, as in any other deletion. If its compositions run on several targets, only those that cannot be
reached are skipped; the others are cleaned. Each skipped target is named in a Warning event
(`RemoteMirrorsAbandoned`). An audit record (`composition.remote.abandon`, on the definition) records the release, and a Warning event records your reason. An
empty reason does not count, and the condition's message says one is required. The annotation skips only
this wait: when the target can be reached, the ownership-checked teardown runs exactly as without it. The
reasons are listed in [cd-ready-reasons.md](../cd-ready-reasons.md).
