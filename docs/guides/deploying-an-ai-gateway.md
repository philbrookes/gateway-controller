# Deploying an AI Gateway

Stand up a Praxis-backed AI gateway with the `aigateway.praxis.io/v1alpha1`
API: declare a `Tenant`, declare an `AIGateway`, and confirm it is serving.

This is a starting point for the AI Gateway layer, not a complete tour of it.
The layer is being built out, so the guide covers what works today and says
plainly where a capability is selected but not yet implemented.

Two things this guide deliberately does not do:

- **It does not publish a model.** Enabling inference opens the endpoint and
  routes the inference paths; the models reachable through it are declared by
  Model and ModelProvider resources, covered by their own feature.
- **It does not enforce authentication.** `spec.governance.authentication` is
  accepted and validated against the Tenant, but no authentication filter is
  generated yet.

For the underlying `praxis.io` Proxy and Policy API that this layer lowers
onto, see [Getting started](../getting-started.md).

## Prerequisites

- A Kubernetes cluster with the controller and its CRDs installed
  (`make kind-up` for a local kind cluster, or `make deploy IMG=<your-image>`
  against an existing one).
- `kubectl`.

Check both CRDs are present and the manager is running:

```console
$ kubectl -n gateway-controller-system get deployment
NAME                                    READY   UP-TO-DATE   AVAILABLE   AGE
gateway-controller-controller-manager   1/1     1            1           43s

$ kubectl get crd | grep aigateway.praxis.io
aigateways.aigateway.praxis.io   Namespaced   v1alpha1(storage)   ...
tenants.aigateway.praxis.io      Namespaced   v1alpha1(storage)   ...
```

The examples below all use one namespace, which you create yourself:

```console
$ kubectl create namespace praxis-ai-demo
```

Save each manifest below to a file and apply it with `kubectl apply -f <file>`.

You do not need to install a Praxis runtime yourself. The controller renders
a digest-pinned runtime image into every gateway it provisions. An
installation overrides it with the `RELATED_IMAGE_PRAXIS` environment
variable or the manager's `--praxis-image` flag. That image is linux/amd64,
so on an ARM host the runtime pods need emulation, or an override pointing at
a native image. A replacement image must tolerate running as the pinned
uid 100 / group 101 and a read-only root filesystem — both are enforced on
every generated pod with no opt-out (see the
[operations guide](../operations.md#generated-workload-pods)).

## 1. Declare a Tenant

A `Tenant` is the ownership anchor for a set of gateways. In v1alpha1 its
isolation boundary is its own namespace, and **a namespace belongs to a
single Tenant**.

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: Tenant
metadata:
  name: team-alpha
  namespace: praxis-ai-demo
spec:
  authorizedIdentities:
    - type: OIDC
```

`spec` is optional in full: a Tenant granting nothing is a valid anchor, and
grants can be added as the tenant grows. `authorizedIdentities` lists the
authentication types this tenant's gateways are allowed to configure (`OIDC`
or `APIKey`); a gateway may use any subset.

It becomes ready immediately, having no dependencies to resolve:

```console
$ kubectl -n praxis-ai-demo get tenant team-alpha
NAME         READY   AGE
team-alpha   True    6s
```

## 2. Declare an AIGateway

An `AIGateway` names its Tenant, an endpoint, and at least one capability:

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: AIGateway
metadata:
  name: team-alpha-gw
  namespace: praxis-ai-demo
spec:
  tenantRef:
    name: team-alpha
  runtime:
    replicas: 1
  endpoint:
    port: 8080
  inference:
    chatCompletions: {}
  mcp: {}
```

| Field | Notes |
| --- | --- |
| `tenantRef` | Required and **immutable**. Resolves by name in the gateway's own namespace. |
| `endpoint.port` | Required, 1–65535. One shared listener carries every selected capability. |
| `endpoint.tls` | Optional; see [TLS](#5-serve-over-tls). |
| `runtime.replicas` | Optional, defaults to 1. |
| `inference` | Optional. Select `chatCompletions`, `responses`, or both. An empty `inference: {}` is rejected. |
| `mcp` | Optional. An empty `mcp: {}` enables it. |
| `governance` | Optional. Each `authentication` entry's `type` must appear in the Tenant's `authorizedIdentities`. |

At least one of `inference` or `mcp` must be selected.

A runnable pair of manifests lives in
[`config/samples/aigateway/`](../../config/samples/aigateway). They use their
own namespace and port, so the commands below follow the manifests above.

### What the controller creates

The gateway is a facade. The controller renders it into a `praxis.io` Proxy
named after the gateway and owns it, and the Proxy controller takes it from
there:

| Resource | Name | Notes |
| --- | --- | --- |
| `Proxy` (`praxis.io`) | `team-alpha-gw` | Named after the gateway, owned by it. |
| `Deployment` | `team-alpha-gw` | Runs `spec.runtime.replicas` runtime pods. |
| `Service` | `team-alpha-gw` | `ClusterIP`, one port per listener, here `8080/TCP`. |
| `ConfigMap` | `team-alpha-gw-config-<hash>` | The rendered runtime configuration. |

Check them with `kubectl -n praxis-ai-demo get proxy,deploy,svc,configmap`.

That Proxy, and the Deployment, Service and ConfigMap under it, are
implementation details: edit the AIGateway, not them. They are owned by the
gateway, so deleting the gateway garbage collects the lot.

Each selected capability becomes a filter chain, dispatched by method and
path on the shared listener:

| Capability | Dispatched on |
| --- | --- |
| `inference.chatCompletions` | `POST /v1/chat/completions` |
| `inference.responses` | `POST /v1/responses` |
| `mcp` | the `/mcp` path prefix |

## 3. Check it is ready

Both resources report a single `Ready` condition. The gateway's print columns
summarise it, and the condition itself carries the detail:

```console
$ kubectl -n praxis-ai-demo get aigateway
NAME            TENANTREF    READY   AGE
team-alpha-gw   team-alpha   True    2m

$ kubectl -n praxis-ai-demo get aigateway team-alpha-gw \
    -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
Ready	True	Ready	Gateway configuration is applied and the runtime is ready.
```

`Ready=True` means all of: the Tenant is ready, the governance configuration
is authorised by it, the generated configuration has been applied, and the
runtime behind it reports ready *for that configuration*.

Readiness is always read together with `observedGeneration`. A `Ready`
condition whose `observedGeneration` is behind `metadata.generation` describes
an older spec, not the one you just applied. Compare the two directly:

```console
$ kubectl -n praxis-ai-demo get aigateway team-alpha-gw \
    -o jsonpath='generation={.metadata.generation} observed={.status.conditions[0].observedGeneration}{"\n"}'
generation=1 observed=1
```

While the runtime is still starting you will see the gateway waiting on it,
which is normal:

```console
Ready	False	DependencyNotReady	Proxy "team-alpha-gw" is not ready: NoReadyReplicas: 0/1 replicas ready
```

## 4. Reach the endpoint

The Service is a `ClusterIP`, so port-forward to reach it from outside the
cluster:

```console
$ kubectl -n praxis-ai-demo port-forward service/team-alpha-gw 18080:8080 &
$ curl -s -o /dev/null -w '%{http_code}\n' -X POST http://localhost:18080/v1/chat/completions
501
```

**Expect `501 Not Implemented` today.** Selecting a capability generates the
listener and the dispatch to its chain, but the per-API processing is still
being implemented, so each chain answers 501. A 501 is the useful signal at
this stage: it proves the listener is serving on your port and that method
and path dispatch picked the right chain.

A request matching no chain answers `500` with an `Internal proxy error`
body, so a 500 on a path you expected to work means dispatch did not match:
check the method and the capability you selected. Connection refused means
the listener is not serving at all.

## 5. Serve over TLS

Create a `kubernetes.io/tls` Secret in the gateway's namespace and reference
it from the endpoint:

```yaml
spec:
  endpoint:
    port: 8443
    tls:
      certificateRef:
        name: gateway-tls
```

The Secret must hold `tls.crt` and `tls.key`, and must be in the same
namespace as the gateway. Certificate contents never reach the gateway's
status, logs or generated configuration.

Rotation needs no edit to the AIGateway: update the Secret in place. For
what rotation actually costs and how to verify it reached the listener, see
the [listener TLS guide](listener-tls.md).

## When it is not ready

Two different things can go wrong, and they surface in different places.

**Rejected when you apply it.** Structural problems are caught by the API
server, so the resource is never created and there is no status to read:

```console
$ kubectl apply -f bad-gateway.yaml
The AIGateway "bad-port-gw" is invalid: spec.endpoint.port: Invalid value: 0: spec.endpoint.port in body should be greater than or equal to 1
The AIGateway "no-capability-gw" is invalid: spec: Invalid value: at least one of inference or mcp must be configured
The AIGateway "empty-inference-gw" is invalid: spec.inference: Invalid value: at least one API (chatCompletions or responses) must be selected
The AIGateway "team-alpha-gw" is invalid: spec.tenantRef: Invalid value: tenantRef is immutable
```

**Accepted but not ready.** Everything that depends on other resources is
reported through the `Ready` condition instead. There are three reasons:

| Reason | Cause | Example message |
| --- | --- | --- |
| `DependencyNotReady` | The Tenant is missing or not ready, or the runtime is not ready for the applied configuration, including an unresolved TLS certificate. | `Tenant "missing-tenant" not found in namespace "fail-demo"` |
| `Invalid` | Governance names an authentication type the Tenant does not authorise. | `authentication type "APIKey" is not authorized by Tenant "team-alpha"` |
| `Conflict` | A Proxy already holds the gateway's name and the gateway does not control it. | `Proxy "squatted-gw" already exists and is controlled by none; refusing to adopt it` |

A Tenant uses the same vocabulary. `Conflict` there means another Tenant owns
the namespace. The one with the earliest `creationTimestamp` wins, ties
broken by name:

```console
Ready	False	Conflict	Namespace praxis-ai-demo is owned by Tenant team-alpha
```

When the gateway blames its runtime, the detail is on the Proxy it owns.
A missing TLS Secret shows both levels:

```console
$ kubectl -n praxis-ai-demo get aigateway tls-gw -o jsonpath='{.status.conditions[0].message}'
Proxy "tls-gw" is not ready: UnresolvedRefs: listener "shared": TLS certificate secret "gateway-tls" not found

$ kubectl -n praxis-ai-demo get proxy tls-gw \
    -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\n"}{end}'
Accepted	True	Valid
ResolvedRefs	False	UnresolvedRefs
```

Creating the Secret clears it; nothing needs editing on the gateway.

## Clean up

Deleting the gateway removes everything it provisioned, through the owner
reference the controller set:

```console
$ kubectl -n praxis-ai-demo delete aigateway team-alpha-gw
```

## Where to go next

- [Listener TLS guide](listener-tls.md): certificate rotation in detail.
- [Status reference](../status-reference.md): the full condition and reason
  vocabulary of the underlying `praxis.io` layer.
- [AI Gateway API design](../design/api-v1alpha1.md): the v1alpha1 design,
  including the resources still to come.
