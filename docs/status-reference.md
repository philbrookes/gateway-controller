# Status Reference

This reference documents the status the controllers write for `praxis.io/v1alpha1`
Proxy and Policy resources: every condition type, every reason string the
controllers emit, every status field, and — most importantly — what each claim
does **not** mean. Status is the contract between the controller and whoever
reads it; overstated status is a defect.

The condition types are declared in
[`api/praxis/v1alpha1/common_types.go`](../api/praxis/v1alpha1/common_types.go);
the reasons are written by
[`pkg/controller/praxis/proxy_controller.go`](../pkg/controller/praxis/proxy_controller.go)
and
[`pkg/controller/praxis/policy_controller.go`](../pkg/controller/praxis/policy_controller.go).

Conditions follow the Kubernetes `metav1.Condition` shape (`type`, `status`,
`reason`, `message`, `observedGeneration`, `lastTransitionTime`). Reason strings
are stable identifiers: alert and tooling on the **reason**, not the message,
which is human-oriented and may be truncated to the API server's 32 KiB
condition limit (`truncateToRuneBoundary`, `maxConditionMessageLen`).

## Proxy status

A Proxy's status is written by exactly one controller (the proxy controller).
All four condition types are set on it.

### Condition types

| Type | Meaning |
|---|---|
| `Accepted` | The spec is valid and the configuration rendered. |
| `ResolvedRefs` | Every referenced object (Policy, Secret) was found with the required keys. |
| `Programmed` | The rendered configuration and workload were written to the cluster. |
| `Ready` | The Deployment finished rolling out the startup revision. |

The intended steady state is `Accepted=True`, `ResolvedRefs=True`,
`Programmed=True`, `Ready=True`, with `status.observedGeneration` equal to
`metadata.generation`. A Proxy converges through these conditions in order:
each stage's failure is reported before the next stage runs.

### Reason vocabulary

Every reason the proxy controller writes, and what it claims:

| Condition | Status | Reason | Claims |
|---|---|---|---|
| `Accepted` | `True` | `Valid` | The spec passed controller validation and the native configuration rendered. |
| `Accepted` | `False` | `ValidationError` | The spec failed controller-side validation. All four conditions are set `False` with this reason. |
| `Accepted` | `False` | `ConfigRenderError` | Rendering the native configuration failed (for example: a referenced Policy does not exist, or an inline filter config sets a controller-reserved key). |
| `ResolvedRefs` | `True` | `ResolvedRefs` | All references resolved: Policies during rendering; Secrets (TLS certificates, `secretEnv`) and file sources (the Secrets and ConfigMaps behind `praxis://files`) against the cluster. |
| `ResolvedRefs` | `False` | `ConfigRenderError` | Rendering failed — reported here even when every reference resolves (for example, an inline filter config setting a controller-reserved key). |
| `ResolvedRefs` | `False` | `UnresolvedRefs` | A referenced Secret or file source (Secret or ConfigMap behind `praxis://files`) is missing, lacks a required key, or cannot be read (for example, `Forbidden`). The controller requeues every 30 seconds to poll for it. |
| `ResolvedRefs` | `False` | `ValidationError` | The spec failed validation (set together with the other conditions). |
| `Programmed` | `True` | `ConfigPublished` | The ConfigMap, Deployment, and Service writes all succeeded. `publishedRevision` was assigned. |
| `Programmed` | `False` | `ServiceFamilyConflict` | A `bindAddress` change conflicts with the IP families the existing Service retains; the change is rejected before anything is published. |
| `Programmed` | `False` | `ValidationError` | The spec failed validation (set together with the other conditions). |
| `Ready` | `True` | `DeploymentReady` | The Deployment rolled out the startup revision: replicas, updated replicas, and ready replicas all equal the desired count. |
| `Ready` | `False` | `NoReadyReplicas` | The Deployment is missing, or zero of the desired replicas are ready. |
| `Ready` | `False` | `RollingOut` | A rollout is in progress: some replicas are updated/ready but the rollout is not complete. |
| `Ready` | `False` | `ValidationError` | The spec failed validation (set together with the other conditions). |

Per-listener conditions (`status.listeners[].conditions`) currently carry only
`Programmed`:

| Condition | Status | Reason | Claims |
|---|---|---|---|
| `Programmed` | `True` | `Programmed` | This listener was rendered into the published configuration. |
| `Programmed` | `False` | `ValidationError` | The spec failed validation; the message names the validation errors. |

### What each failure path writes

Failure paths do not reset every condition. A condition whose stage did not
run retains its value from the last successful reconcile. Each condition's
`observedGeneration` shows which spec generation it was computed for — but
generation alone does not flag staleness: without a spec change, a
reconcile that sets `ResolvedRefs=False` can leave `Programmed=True`
reporting the same generation, and a cluster change no event re-checks (a
Secret deleted after the last successful reconcile) is invisible to status
until the next reconcile. Read the conditions together.

| Path | Conditions written | Other conditions |
|---|---|---|
| Spec invalid (`ValidationError`) | All four set `False`; listener `Programmed` set `False` | — |
| Render failed (`ConfigRenderError`) | `Accepted=False`, `ResolvedRefs=False` | `Programmed`, `Ready` retain previous values |
| Unresolved Secret (`UnresolvedRefs`) | `ResolvedRefs=False` | `Accepted=True` (set for this generation before the check); `Programmed`, `Ready` retain previous values |
| Family conflict (`ServiceFamilyConflict`) | `Programmed=False` | `Accepted=True`, `ResolvedRefs=True` from this generation; `Ready` retains previous value |
| Success | All four recomputed | — |

On the validation, render, unresolved-reference, and family-conflict paths the
reconcile does **not** requeue on error: the status is the report, and the next
reconcile comes from the next spec change, the Policy event path (creating,
editing, or deleting a referenced Policy enqueues every referencing proxy),
or, for unresolved references, the 30-second poll. Unexpected errors (API
failures) are returned to the workqueue and retried with backoff.

### Status fields

| Field | Writer | Meaning |
|---|---|---|
| `observedGeneration` | proxy controller | The generation this reconcile inspected. Set at the start of every reconcile, on every path. |
| `desiredRevision` | proxy controller | A 12-hex-character digest of the rendered configuration, image, and `secretEnv` — the inputs the revision identifies. Set once rendering and reference resolution succeed, **before** children are written: it records intent. |
| `publishedRevision` | proxy controller | The digest assigned only after the ConfigMap, Deployment, and Service writes all succeeded. Records completed publishes, never partial ones. |
| `servingReplicas` | proxy controller | Ready replicas reported by the Deployment (`0` when the Deployment is missing). |
| `listeners` | proxy controller | Per-listener status: `name`, `chainOrder` (the chain names this listener executes, in pipeline order), and conditions. Rebuilt on each successful reconcile. |
| `availableFilters` | — | **Not populated in this version.** No controller writes it; treat it as reserved. |

These are values on the reconcile path: each is set in memory when its stage
runs, and the stored status carries it only once that path's status patch
succeeds — a failed or conflicted patch leaves the previously stored values
in place.

## Policy status

Policy status has **two writers**, split by field:

| Field / condition | Writer |
|---|---|
| `observedGeneration`, `effectiveRevision`, `usedBy`, `Accepted` | policy controller |
| `programmedBy`, `Programmed` | proxy controller (claims a render) and policy controller (prunes entries whose proxy no longer references the policy, including on Proxy deletion) |

Both patch with optimistic locking (`MergeFromWithOptimisticLock`): because a
merge patch replaces the conditions list wholesale, a patch computed from a
stale read conflicts instead of erasing the other writer's condition, and the
workqueue retries from a fresh read.

### Condition types

| Type | Meaning |
|---|---|
| `Accepted` | The `spec.document` parses as YAML. |
| `Programmed` | A published proxy configuration renders this policy. |

### Reason vocabulary

| Condition | Status | Reason | Claims |
|---|---|---|---|
| `Accepted` | `True` | `Valid` | The document parses as YAML. The controller does not validate policy document *semantics* — only the policy engine that loads the document can do that. |
| `Accepted` | `False` | `InvalidDocument` | The document is not valid YAML; the message is the parse error. |
| `Programmed` | `True` | `Rendered` | The policy's rendered filter entry — its `config_path` and typed filter options — is part of a proxy's **published** configuration. |
| `Programmed` | `False` | `NotRendered` | No proxy references this policy in its desired spec — set when the last referencing proxy dropped the reference or was deleted; either writer uses this reason, so the condition stays coherent. Pruning follows the desired spec, not published configurations: if the last referencing proxy drops the reference but its replacement render fails, the entry is pruned while the last published ConfigMap still contains the policy. |

A newly created Policy that no Proxy references has only an `Accepted`
condition; `Programmed` appears once a proxy publishes a configuration that
renders it.

For `Programmed=True` (`Rendered`), the condition's `observedGeneration`
reports the policy generation **the render consumed** — not necessarily the
policy's current generation. The render and the status write read the
cluster at different times; if the policy is edited in between, the
condition still reports the consumed one rather than claiming the newer,
unrendered generation. For `Programmed=False` (`NotRendered`), no render is
involved: the condition reports the policy's current generation at the time
of the last removal — a dropped reference or a pruned entry.
`programmedBy` entries are `namespace/name` strings of the referencing
proxies.

### Status fields

| Field | Writer | Meaning |
|---|---|---|
| `observedGeneration` | policy controller | The generation this policy reconcile inspected. |
| `effectiveRevision` | policy controller | A 12-hex-character digest of the policy spec. |
| `usedBy` | policy controller | `namespace/name` of every Proxy whose spec references this policy — computed from the specs, whether or not those proxies have published. Sorted. |
| `programmedBy` | proxy controller (claims), policy controller (prunes) | `namespace/name` of every Proxy whose **published** configuration renders this policy. Sorted. `usedBy` and `programmedBy` differ by publication: a proxy that references but has not (yet) published appears in `usedBy` only. Entries whose proxy no longer references the policy are pruned by the policy controller, so the two fields cannot disagree about who references the policy. |

## Non-claims

These are the claims the status deliberately does **not** make. Tooling that
reads them as stronger guarantees is wrong:

- **`publishedRevision` is not runtime acknowledgement.** It records that the
  configuration and workload were written. It does not confirm that any pod
  has reloaded the configuration. There is no per-pod reload confirmation.
- **`Ready` reports Deployment rollout, not config-reload acknowledgement.**
  `DeploymentReady` means the rollout of the *startup revision* completed —
  the revision recorded in the pod template annotation. A filter-chain change
  that hot-reloads without a rollout does not flip `Ready` and is not
  acknowledged by any condition.
- **`servingReplicas` counts ready replicas** — replicas whose readiness probe
  passed. It does not confirm those replicas loaded `desiredRevision`.
- **`Accepted=True` does not mean the runtime can start.** Filter types are
  not validated against the Praxis build's registered filters (tracked in
  [#83](https://github.com/praxis-proxy/gateway-controller/issues/83)); a
  configuration the runtime rejects at startup keeps `Programmed=True` while
  the pod never becomes ready (`Ready=False`, `NoReadyReplicas`).
- **Policy `Programmed=True` does not mean the runtime loaded the policy.**
  The documents are published and mounted — the per-proxy policies ConfigMap
  is whole-mounted at `/etc/praxis/policies`, and the rendered `config_path`
  points into it — but the controller never observes the policy engine
  loading them: a document the runtime rejects at startup keeps
  `Programmed=True` while the pod fails readiness (`Ready=False`,
  `NoReadyReplicas`). See [Operations](operations.md#known-limitations).
- **`programmedBy` can lag a Proxy deletion the controller never observed** —
  the manager was down when it happened, or the enqueue was lost with it. The
  delete event itself prunes the entry on the reconcile it enqueues; a missed
  one heals only at the informer resync (controller-runtime defaults to ten
  hours) or the next event touching the policy — the same backstop `usedBy`
  relies on.

## Observing status

```console
kubectl get proxy <name> -o jsonpath='{.status.conditions}' | jq
kubectl get policy <name> -o jsonpath='{.status}' | jq
kubectl describe proxy <name>      # conditions table
kubectl get proxies -w             # print columns: Image, Replicas, Ready, Age
kubectl get policies -w            # print columns: Accepted, Age
```
