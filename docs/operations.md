# Operations Guide

How the controller behaves in operation: what changes reach the running
gateway and how, what happens when things fail, and the resource-access and
security posture it runs with. The [status reference](status-reference.md)
covers what status reports; this covers what the controller actually does.

## Configuration changes: the reload matrix

The controller renders the Praxis configuration into the ConfigMap the pods
mount, and the pod template carries a `praxis.io/startup-revision` annotation
hashing the settings the runtime cannot reload
(`computeStartupRevision` hashes `spec.listeners`, `spec.admin`,
`spec.insecureOptions`, `spec.image`, and `spec.secretEnv`). The two
mechanisms produce three change classes:

| Spec change | Mechanism | Pod impact |
|---|---|---|
| Filter chain contents — filters, inline configs, conditions, chain-level conditions, policy filter options | ConfigMap update only | **Hot reload**: Praxis's config watcher reloads without restarting pods. |
| `inlineFilter.files` declarations | None — not acted on | **No effect**: accepted by the schema but not resolved or mounted yet ([#93](https://github.com/praxis-proxy/gateway-controller/issues/93)). |
| `listeners` (name, port, bind, TLS), `admin`, `insecureOptions`, `image`, `secretEnv` | Pod template change (startup revision) | **Rollout**: replacement pods start with the new settings; old pods drain. |
| `replicas` | Deployment scale | **Scale**: no template change, no restart. |
| `service.type` | Service update only | None — the Service type changes; pods are untouched. |

Notes:

- ConfigMap projection is asynchronous: the kubelet propagates the updated
  volume to running pods on its own schedule, so a hot reload is not
  immediate. The e2e suite allows four minutes for the propagation plus
  reload.
- A filter-chain change during a rollout applies to the replacement pods at
  startup and to surviving pods via hot reload.
- Bad configuration at startup prevents the pod becoming ready: the readiness
  probe (a TCP connect against a listener the kubelet can reach) only passes
  once Praxis has bound its listeners. A failed **hot** reload leaves Praxis
  serving its previous configuration.
- Policy *document* content does not change the rendered ConfigMap — the
  rendered entry points at the document's mount path — so document edits
  propagate only when document delivery is implemented (see
  [known limitations](#known-limitations)).

## Rollback

To roll back configuration, restore the Proxy spec (for example, re-apply the
previous manifest) — and, if a referenced Policy's `spec.filter` was edited,
restore that Policy too: rendering copies the policy's filter options into
the proxy's ConfigMap, so restoring the Proxy alone does not revert them. The
controller converges back: filter-only changes hot reload back;
restart-requiring changes roll out replacement pods.

A Deployment rollback (`kubectl rollout undo`) is **not** a configuration
rollback: it only returns the pod template, while the live ConfigMap still
carries the current rendered configuration. Replacement pods started by a
Deployment rollback load the *current* config. Restore the Proxy spec instead.

## Unresolved references

Referenced Secrets are not watched. While a reference is unresolved, the
reconcile polls for it every 30 seconds; after a successful reconcile no
poll is scheduled, so a Secret deleted later is unnoticed until another
event triggers a reconcile — `ResolvedRefs=True` goes stale in the
meantime. Policies are watched: their create, edit, deletion, and
recreation events enqueue the referencing proxies. Proxy updates that
change only `.status` reconcile nothing: the proxy controller filters
them out, and the policy controller's Proxy watch enqueues policies
only on Proxy creation, deletion, and spec (generation) changes. The
behavior when a reference is missing:

- A referenced **Policy** missing at render time fails the render:
  `Accepted=False`, `ResolvedRefs=False` (reason `ConfigRenderError`), and the
  last valid configuration stays published — running pods keep serving it.
  When the Policy is created, its create event enqueues every referencing
  proxy, which re-renders (`enqueuePolicyCreateProxies`); when it is deleted,
  the delete event enqueues the same re-render — it finds the referencing
  proxies through the Proxy-side reference index, which outlives the Policy —
  and that re-render fails the same way while `Programmed` retains its value:
  it reports that a configuration reached the ConfigMap, which the failed
  render left untouched.
- A referenced **Secret** (TLS certificate or `secretEnv`) missing or lacking
  a key: `ResolvedRefs=False` (reason `UnresolvedRefs`), and the reconcile
  requeues every **30 seconds** (`unresolvedRefRequeueInterval`) to poll for
  it. A Secret that cannot be read (for example, `Forbidden`) reports the
  same way. Nothing is published while a reference is unresolved — the
  controller does not publish a pod that would block on a missing Secret
  volume or env key. The last valid configuration stays published and its
  pods keep serving it; a replacement pod depends on the Secrets the
  retained Deployment references, so an unresolved reference in a spec
  change that has not published does not block replacement — only a Secret
  the published configuration itself needs, once missing, does.
- Editing a referenced Policy bumps its generation, which re-renders every
  referencing proxy. Deleting a referenced Policy enqueues them too (see
  above); a delete and recreate close enough together can be collapsed by
  the workqueue into a single reconcile that sees only the replacement.
  Recreating a Policy is announced by the create event, which re-renders
  referencing proxies and re-records the new incarnation's UID.

Across many broken proxies, each polls every 30 seconds — real API server
load to budget for.

## Resource access and RBAC

The manager's ClusterRole (`config/rbac/role.yaml`, generated from the
controller's markers) grants exactly:

| Resource | Verbs |
|---|---|
| `proxies`, `policies` (praxis.io) | get, list, watch (+ create/update/patch/delete on `proxies`) |
| `proxies/status`, `policies/status` | get, update, patch |
| `proxies/finalizers` | update |
| `configmaps`, `services`, `deployments` | get, list, watch, create, update, patch, delete |
| `secrets` | **get only** — never list or watch |

The access posture behind those grants:

- **Secrets are never cached.** Each reference resolves as one direct `Get`;
  no Secret informer ever starts, so no cluster-wide Secret watch runs in the
  manager. The get-only RBAC grant makes a regressed Secret informer fail its
  list/watch loudly.
- **Child caches are label-scoped** on `app.kubernetes.io/managed-by:
  gateway-controller`, bounding each informer to this controller's children
  (three per Proxy). Owned children and Secrets are read through the direct
  client because the scoped cache reports unlabeled or foreign objects as
  absent — which also keeps the adoption guard and the
  `default/kubernetes` Service family read working.
- **Proxy and Policy informers stay unscoped** — their count is the
  controller's own usage.
- Lists against the custom resources go through field indexes
  (`.spec.filterChains.policyRef`, `.status.programmedBy`), not unbounded
  namespace lists.

## Secret handling

The controller checks only **key presence** for referenced Secrets (`tls.crt`
/ `tls.key` for certificates, the named key for `secretEnv`). Secret values
never appear in status, conditions, logs, or the rendered configuration. The
workload receives Secret material only through Kubernetes' own projection:
environment variables (`secretEnv`) and volume mounts (TLS certificates).

Changing a Secret's *content* does not trigger a reconcile (Secrets are not
watched). Mounted TLS files are updated by the kubelet's projection;
environment variable values are fixed at pod start, so a new projected value
reaches the runtime only when a pod starts. Any `spec.secretEnv` change
edits the pod template and rolls out new pods (the field is part of the
startup revision).

## Security posture

The manager Deployment (`config/manager/manager.yaml`) runs:

- non-root, with a read-only root filesystem
- all capabilities dropped, `seccompProfile: RuntimeDefault`,
  `allowPrivilegeEscalation: false`
- leader election, health probes on `:8081`
- resource requests 10m CPU / 64Mi memory, limits 500m / 128Mi

The admin interface of the Praxis runtime performs no authentication; the
controller only publishes non-loopback admin binds when
`insecureOptions.allowPublicAdmin` is set (see the
[API reference](api-reference.md#admin-and-insecure-options)).

The other `insecureOptions` — `allowPrivateEndpoints` and
`allowPrivateUpstreams` — relax the runtime's private-address (SSRF)
protections; see the [API reference](api-reference.md#admin-and-insecure-options).

Condition messages that quote spec content (validation errors, render errors,
unresolved references) are truncated to the API server's 32 KiB condition
limit on a rune boundary.

## Deletion and cleanup

- **Children** (ConfigMap, Deployment, Service) carry controller owner
  references and the managed-by label; the cluster's garbage collector
  deletes them with the Proxy.
- **Referenced-but-unowned objects** (Policies, Secrets) are not touched by
  Proxy deletion.
- **Policy status**: dropping a policy reference from a Proxy spec removes
  the proxy from the policy's `programmedBy` — including references from
  other namespaces, found through the `programmedBy` field index — and a
  policy left with no proxies reports `Programmed=False` (`NotRendered`).

## Known limitations

Current behavior, tracked in issues — documented as-is, not promised:

- **Policy documents are not delivered to the proxy workload**
  ([#111](https://github.com/praxis-proxy/gateway-controller/issues/111)).
  A proxy with a policy reference renders and publishes its configuration
  (`Accepted=True`, `Programmed=True`, and the policy reports the proxy in
  `programmedBy`), but the runtime has no document to load, so the pod never
  becomes ready. Until this lands, use inline filters for runnable proxies
  (`config/samples/proxy/proxy.yaml` documents the same caveat).
- **Filter-entry `files` are accepted but not acted on**
  ([#93](https://github.com/praxis-proxy/gateway-controller/issues/93)).
  The schema validates `inlineFilter.files` references, but the controller
  does not yet resolve `praxis://files/<name>` URIs, rewrite them in the
  rendered configuration, or mount the backing Secrets/ConfigMaps — a
  declared file changes nothing the proxy workload receives. Delivery is
  phased; the schema and the path-resolution helpers have landed, and wiring
  them into reconciliation is tracked in the
  [plan](https://github.com/praxis-proxy/gateway-controller/blob/main/docs/planning/core-file-references-plan.md).
- **Deleting a Proxy leaves stale `programmedBy` entries** on the policies it
  referenced
  ([#103](https://github.com/praxis-proxy/gateway-controller/issues/103)).
  Proxy deletion itself removes nothing: the only writer of `programmedBy` is
  the referencing proxy's own reconcile, which no longer runs. The entries
  clear when the Policy is deleted, or when a Proxy recreated under the same
  namespace/name reconciles without the reference. `usedBy` does converge —
  the policy controller recomputes it from live proxy specs on every policy
  reconcile.
- **Filter types are not validated against the Praxis build**
  ([#83](https://github.com/praxis-proxy/gateway-controller/issues/83)):
  an unknown filter type renders and publishes; the pod fails to start.
- **No per-pod reload acknowledgement**: `publishedRevision` records
  completed writes; nothing observes that a running pod reloaded a
  hot-reloaded configuration (see [status non-claims](status-reference.md#non-claims)).

## Scaling notes

- A rendered proxy ConfigMap embeds the rendered entry of every referenced
  policy (its typed filter options; the documents themselves are not yet
  delivered), so N proxies referencing one policy duplicate its rendered
  options N times. `usedBy`/`programmedBy` grow with usage on the policy
  side.
- N proxies referencing one popular policy each patch that policy's status;
  optimistic-lock conflicts convert to workqueue retries. A policy
  referenced by very many proxies serializes its status writes.
- Every proxy with an unresolved Secret reference polls every 30 seconds
  (see [unresolved references](#unresolved-references)).

Measured limits: the e2e suite proves single-proxy convergence, hot reload,
and listener rollout on kind, with a four-minute budget for ConfigMap
projection plus reload. Multi-thousand-proxy behavior is inferred, not
measured.

## Operator metrics

The manager serves Prometheus metrics on plain HTTP port 8080 (disabled by
default; the shipped Deployment enables it): reconcile outcomes per
controller, unresolved-reference polling load, failed child publications by
stage, and policy status-write conflicts by writer. The
[README](../README.md#operator-metrics) documents the full set, what each
metric claims, and how to scrape it.
