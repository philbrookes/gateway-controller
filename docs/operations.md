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
`spec.insecureOptions`, `spec.image`, and `spec.secretEnv`). When a proxy
declares `files` references, the ConfigMap name is additionally keyed on the
file-mount layout: an edit that changes which files pods must mount
publishes under a new ConfigMap name and rolls the Deployment, because a
running pod cannot change its mounts. The two
mechanisms produce three change classes:

| Spec change | Mechanism | Pod impact |
|---|---|---|
| Filter chain contents — filters, inline configs, conditions, chain-level conditions, policy filter options (with the set of mounted files unchanged) | ConfigMap update only | **Hot reload**: Praxis's config watcher reloads without restarting pods. |
| `inlineFilter.files` — a change to the set of mounted files (adding, removing, or re-pointing a reference) | New layout-keyed ConfigMap and pod template | **Rollout**: pods mount files only at startup, so a mount-layout change publishes `<proxy>-config-<layout-key>` and rolls the Deployment; the previous layout's ConfigMap is pruned once the rollout completes. Reordering declarations alone is not a layout change — projection order is canonicalized. |
| `listeners` (name, port, bind, TLS), `admin`, `insecureOptions`, `image`, `secretEnv` | Pod template change (startup revision) | **Rollout**: replacement pods start with the new settings; old pods drain. |
| `replicas` | Deployment scale | **Scale**: no template change, no restart. |
| `service.type` | Service update only | None — the Service type changes; pods are untouched. |

Notes:

- ConfigMap projection is asynchronous: the kubelet propagates the updated
  volume to running pods on its own schedule, so a hot reload is not
  immediate. The e2e suite allows four minutes for the propagation plus
  reload.
- A filter-chain change during a **startup-revision** rollout applies to the
  replacement pods at startup and to surviving pods via hot reload — the
  ConfigMap name is unchanged. During a **layout** rollout it does not reach
  surviving pods: they still mount the previous layout's ConfigMap, which the
  controller no longer updates, so they keep the old configuration until
  replaced.
- Bad configuration at startup prevents the pod becoming ready: the readiness
  probe (a TCP connect against a listener the kubelet can reach) only passes
  once Praxis has bound its listeners. A failed **hot** reload leaves Praxis
  serving its previous configuration.
- Policy *document* content does not change the rendered config or the
  Deployment: the documents ConfigMap keeps its name across content edits and
  is updated in place, so the mounted projection carries the edit to running
  pods — a hot reload, like filter-chain content. A change in the *set* of
  referenced policies is a mount-layout change: new ConfigMap names and a
  rollout.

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
Deployment rollback load the *current* config. After a layout-keyed rollout
it is worse: the controller prunes the previous layout's ConfigMaps once the
rollout completes, so the undone template can reference a ConfigMap that no
longer exists — its replacement pods cannot mount any configuration.
Reconciliation restores the controller's template on the next event. Restore
the Proxy spec instead.

## Unresolved references

Referenced Secrets and file sources are not watched. While a reference is
unresolved, the reconcile polls for it every 30 seconds; after a successful
reconcile no poll is scheduled, so a Secret or file source deleted later is
unnoticed until another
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
- A declared **file source** (an inline `files` Secret or ConfigMap) missing
  or lacking an explicitly-requested key: the same `UnresolvedRefs` reporting
  and 30-second poll. A reference that selects a single `key` requires it
  even when a sibling reference mounts the whole source; a whole-source
  projection tolerates any contents. Messages name the chain, kind, source,
  and key — never values. A `praxis://files` URI that is malformed or names
  an undeclared file fails rendering instead (`ConfigRenderError`).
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
  (three per Proxy). Owned children, Secrets, and file-source ConfigMaps
  are read through the direct client because the scoped cache reports
  unlabeled or foreign objects as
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
  Deleting a Proxy converges the same way: the policy controller prunes
  `programmedBy` entries whose proxy no longer references the policy, and a
  delete the controller never observes heals at the informer resync (ten
  hours by default) or the next event touching the policy — the same
  backstop `usedBy` relies on.

## Known limitations

Current behavior, tracked in issues — documented as-is, not promised:

- **File sources are same-namespace only**
  ([#93](https://github.com/praxis-proxy/gateway-controller/issues/93)).
  Inline-filter `files` and Policy `files` are fully wired — resolved,
  mounted, and rewritten (see the [reload matrix](#configuration-changes-the-reload-matrix)) —
  but only against Secret and ConfigMap sources in the proxy's own
  namespace. Later phases of the
  [plan](https://github.com/praxis-proxy/gateway-controller/blob/main/docs/planning/core-file-references-plan.md)
  add cross-namespace sources and revision reuse.
- **Filter types are not validated against the Praxis build**
  ([#83](https://github.com/praxis-proxy/gateway-controller/issues/83)):
  an unknown filter type renders and publishes; the pod fails to start.
- **No per-pod reload acknowledgement**: `publishedRevision` records
  completed writes; nothing observes that a running pod reloaded a
  hot-reloaded configuration (see [status non-claims](status-reference.md#non-claims)).

## Scaling notes

- A rendered proxy ConfigMap embeds the rendered entry of every referenced
  policy (its typed filter options), and the per-proxy policies ConfigMap
  embeds a copy of each referenced document, so N proxies referencing one
  policy duplicate its rendered options and its document N times.
  `usedBy`/`programmedBy` grow with usage on the policy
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
