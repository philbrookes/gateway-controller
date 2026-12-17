# Getting Started

This walkthrough takes you from an empty machine to a Praxis gateway serving
traffic on a kind cluster, through the status progression a Proxy goes
through as it converges. The main walkthrough's commands and rollout
snapshots come from a kind cluster; outputs are trimmed for brevity.
Illustrative status examples are labelled explicitly.

Commands are separated from their output, so GitHub's copy button copies
the command alone — ready to paste. Where a short sequence has to run
together, it stays in one block; the output to expect follows it in a
block of its own, with editorial comments inside output blocks marked
with `#`.

For what each status field means — and what it deliberately does not claim —
see the [status reference](status-reference.md). For field-by-field
constraints, see the [API reference](api-reference.md).

## Prerequisites

- [kind](https://kind.sigs.k8s.io/)
- Docker (or Podman; `CONTAINER_ENGINE` selects it, defaulting to whichever
  is found first)
- kubectl
- Go 1.26+ (to build the controller image)

## 1. Start a cluster with the controller

```console
make kind-up
```

`make kind-up` builds the manager image, creates the `gateway-controller-dev`
kind cluster, installs MetalLB, and deploys the controller into it. If your
environment has both Docker and Podman, force the engine kind should use:

```console
make kind-up CONTAINER_ENGINE=docker
```

If `KIND_EXPERIMENTAL_PROVIDER` is exported in your shell (common on
Podman-based setups), it overrides this choice for kind itself — unset it or
set it to match:

```console
make kind-up CONTAINER_ENGINE=docker KIND_EXPERIMENTAL_PROVIDER=docker
```

Point kubectl at the cluster and check the manager:

```console
kubectl config use-context kind-gateway-controller-dev
```

```text
Switched to context "kind-gateway-controller-dev".
```

```console
kubectl -n gateway-controller-system get deployment
```

```text
NAME                                    READY   UP-TO-DATE   AVAILABLE   AGE
gateway-controller-controller-manager   1/1     1            1           33s
```

```console
kubectl get crd | grep praxis.io
```

```text
policies.praxis.io             Namespaced   v1alpha1   ...   46s
proxies.praxis.io              Namespaced   v1alpha1   ...   46s
```

On an existing cluster you can instead build an image, push it, and apply
`config/` with kustomize (`make deploy IMG=<your-image>`); the walkthrough
below is identical from here on.

## 2. Run your first Proxy

A Proxy needs an image, at least one listener, and at least one filter chain.
This example answers every request with a fixed response; a referenced
Policy works too (see [section 8](#8-reference-a-policy)) — the inline
filter keeps the first example minimal:

```console
kubectl create namespace praxis-demo
```

```text
namespace/praxis-demo created
```

```console
cat <<'EOF' | kubectl apply -f -
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: demo
  namespace: praxis-demo
spec:
  image: ghcr.io/praxis-proxy/praxis@sha256:02a5e7f8b7999516e5311cb80deb40b43dd30ef98e0a1a8c92d6d6fdd15ace2b
  replicas: 1
  filterChains:
    - name: main
      filters:
        - name: hello
          inlineFilter:
            type: static_response
            config:
              status: 200
              body: "hello from praxis v1"
  listeners:
    - name: http
      port: 8080
      filterChains: [main]
EOF
```

```text
proxy.praxis.io/demo created
```

The image above is the digest-pinned runtime the e2e suite uses
(`PRAXIS_E2E_IMAGE` in the Makefile); any Praxis runtime image your operator
approves works, as long as it meets the runtime contract: it must tolerate
running as the pinned uid 100 / group 101 and a read-only root filesystem,
because every generated pod runs with `runAsNonRoot: true` and
`readOnlyRootFilesystem: true` (see the
[operations guide](operations.md#generated-workload-pods)).

## 3. Watch it converge

The controller validates the spec, renders the configuration, resolves
references, publishes the ConfigMap, Deployment and Service, and tracks the
rollout — each stage reporting into status, in this order:

```console
kubectl -n praxis-demo get proxy demo -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
```

```text
Accepted      True  Valid           Proxy specification is valid
ResolvedRefs  True  ResolvedRefs    All references resolved
Programmed    True  ConfigPublished Configuration published to ConfigMap, Deployment, and Service
Ready         True  DeploymentReady 1/1 replicas ready
```

`kubectl -n praxis-demo describe proxy demo` shows the same conditions with
transition times, and the generated children:

```console
kubectl -n praxis-demo get deploy,svc,configmap
```

```text
NAME                   READY   UP-TO-DATE   AVAILABLE   AGE
deployment.apps/demo   1/1     1            1           15s

NAME           TYPE        CLUSTER-IP      EXTERNAL-IP   PORT(S)    AGE
service/demo   ClusterIP   10.96.110.223   <none>        8080/TCP   15s

NAME                         DATA   AGE
configmap/demo-config        1      15s
```

The controller owns `demo` (Deployment), `demo` (Service) and `demo-config`
(ConfigMap); they are garbage collected with the Proxy. One Service port per
listener, named after it.

## 4. Serve traffic

```console
kubectl -n praxis-demo port-forward service/demo 18080:8080 &
```

Once the port-forward is up:

```console
curl http://localhost:18080/
```

```text
hello from praxis v1
```

## 5. Change filters: hot reload

Filter-chain changes update the mounted ConfigMap; the running Praxis
watches its configuration and reloads **without restarting pods**. (Merge
patches replace lists, so the patch carries the full chain.)

```console
kubectl -n praxis-demo patch proxy demo --type=merge -p '{"spec":{"filterChains":[{"name":"main","filters":[{"name":"hello","inlineFilter":{"type":"static_response","config":{"status":200,"body":"hello from praxis v2"}}}]}]}}'
```

```text
proxy.praxis.io/demo patched
```

The response does not change right away — the mounted ConfigMap lags
behind the patch, because the kubelet projects mounted ConfigMaps
asynchronously:

```console
curl http://localhost:18080/
```

```text
hello from praxis v1
```

Under a minute later, with no pod replacement, the same request returns the
new body:

```console
curl http://localhost:18080/
```

```text
hello from praxis v2
```

```console
kubectl -n praxis-demo get pods -o custom-columns='NAME:.metadata.name,RESTARTS:.status.containerStatuses[0].restartCount'
```

```text
NAME                    RESTARTS
demo-55ccc67cb4-b5t5j   0
```

ConfigMap projection is asynchronous — the kubelet propagates the updated
volume on its own schedule (the e2e suite budgets four minutes), so a hot
reload is not immediate.

### Example: a rejected update with ready pods

Your Proxy has **the configuration you requested** and **a workload currently
running**. Those can differ when an update fails. Each condition answers a
different question:

- `Accepted`: could the controller validate and render your configuration?
- `ResolvedRefs`: could it resolve the referenced resources, such as Policies?
- `Programmed`: did it publish the configuration and workload resources?
- `Ready`: does the Deployment match your requested startup settings, with
  the required replicas ready?

A **generation** is the version number Kubernetes gives each spec edit.
Each condition's `observedGeneration` identifies the spec version it describes.
Inspect the generations as well as the condition values:

```console
kubectl -n praxis-demo get proxy demo -o jsonpath='{.metadata.generation}{"\n"}{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.observedGeneration}{"\t"}{.message}{"\n"}{end}'
```

For an illustrative example, suppose generation **2** is serving
`hello from praxis v2`. You submit generation **3**, requesting
`hello from praxis v3` and referencing a Policy named `missing-guard` that
does not exist. The listener, image and replica count stay the same.
After the controller reports the rejection, the conditions are:

```text
TYPE          STATUS REASON            OBSERVED GENERATION
Accepted      False  ConfigRenderError  3
ResolvedRefs  False  ConfigRenderError  3
Programmed    True   ConfigPublished    2
Ready         True   DeploymentReady   3
```

`Accepted` and `ResolvedRefs` report that the new configuration failed; their
messages name `missing-guard`. `Programmed` still describes the successful
publication of generation 2. `Ready` describes a fresh observation at generation
3: the existing workload still matches the requested startup settings because
this filter-only edit requires no restart.

**You still receive `hello from praxis v2`. `Ready=True` does not mean your
`v3` update succeeded.** Neither revision field advances because the missing
Policy prevented rendering a new configuration. The `Ready` message also
identifies the condition blocking publication:

> 1/1 replicas ready. Configuration publication is blocked by Accepted=False
> (ConfigRenderError); the ready workload matches the requested startup settings,
> which does not confirm the latest filter configuration is active

If that rejected edit also changes the listener port, the existing Deployment
still uses the old port. `Ready` becomes `False/RollingOut` at generation 3,
even though the old workload can continue serving on the old port. Here
`RollingOut` means the workload has not reached the requested settings;
publication is blocked, so it does not establish that a rollout has started.
The readiness message directs you to resolve the publication failure before
further workload changes can be applied.

Check all four conditions and their generations when assessing an update.
After fixing or removing the missing reference, the controller can publish
the valid spec. Successful publication still needs a live request to confirm
that a hot reload has reached the runtime. See the
[status reference](status-reference.md#what-each-failure-path-writes) for the
other failure paths.

## 6. Change the listener: rollout

Listener changes (port, bind address, TLS) are startup-revision changes: the
controller updates the pod template and the Deployment rolls out replacement
pods. While it rolls, `Ready` is `False` with reason `RollingOut`:

```console
kubectl -n praxis-demo patch proxy demo --type=merge -p '{"spec":{"listeners":[{"name":"http","port":8081,"filterChains":["main"]}]}}'
```

```text
proxy.praxis.io/demo patched
```

```console
kubectl -n praxis-demo get proxy demo -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}{"\t"}{.status.conditions[?(@.type=="Ready")].message}{"\n"}'
```

```text
RollingOut      1/1 updated, 1/1 ready      # while replacement pods start
```

```console
kubectl -n praxis-demo wait --for=condition=Ready proxy/demo --timeout=180s
```

```text
proxy.praxis.io/demo condition met
```

```console
kubectl -n praxis-demo get pods -o custom-columns='NAME:.metadata.name,STARTED:.status.startTime'
```

```text
NAME                    STARTED
demo-55ccc67cb4-b5t5j   2026-12-03T03:43:08Z   # old pod, terminating
demo-7f555fd6f7-bwbqw   2026-12-03T03:44:27Z   # replacement pod
```

The `RollingOut` line and the two-pod listing above are timing-dependent
snapshots: for a fast rollout like this one the transition can complete
before you run the next command, so you may see `DeploymentReady`
immediately and only one pod — not a sign anything went wrong. The
confirmation that the listener change landed is the port the Deployment's
pod template declares:

```console
kubectl -n praxis-demo get deployment demo \
  -o jsonpath='{.spec.template.spec.containers[0].ports[*].containerPort}{"\n"}'
```

```text
8081
```

```console
kubectl -n praxis-demo port-forward service/demo 18081:8081 &
```

Once the port-forward is up:

```console
curl http://localhost:18081/
```

```text
hello from praxis v2
```

The Service port follows the listener; the old pod is replaced, not
restarted. Scaling works the same way without any restart:

```console
kubectl -n praxis-demo patch proxy demo --type=merge -p '{"spec":{"replicas":2}}'
```

```text
proxy.praxis.io/demo patched
```

```console
kubectl -n praxis-demo get pods -o custom-columns='NAME:.metadata.name,STARTED:.status.startTime'
```

```text
NAME                    STARTED
demo-7f555fd6f7-bwbqw   2026-12-03T03:44:27Z
demo-7f555fd6f7-62f9j   2026-12-03T03:44:43Z   # added pod; existing pod untouched
```

```console
kubectl -n praxis-demo get proxy demo -o jsonpath='{.status.servingReplicas}{"\n"}'
```

```text
2
```

## 7. Break a reference: unresolved refs and the 30-second poll

Secrets referenced only by `secretEnv` have no event routing, so their
(re)appearance cannot trigger a reconcile. While a reference is unresolved,
the reconcile polls for it
every 30 seconds; once a reconcile succeeds the polling stops, so a Secret
deleted afterwards is not noticed until another event triggers a reconcile —
`ResolvedRefs=True` goes stale in the meantime. Listener TLS Secrets and
inline/Policy file sources are watched, so their changes trigger rechecks.
Policies are also watched: creation, edit and deletion enqueue their consumers.
Create a Proxy whose `secretEnv` points at a Secret that does not exist
yet:

```console
cat <<'EOF' | kubectl apply -f -
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: secret-demo
  namespace: praxis-demo
spec:
  image: ghcr.io/praxis-proxy/praxis@sha256:02a5e7f8b7999516e5311cb80deb40b43dd30ef98e0a1a8c92d6d6fdd15ace2b
  secretEnv:
    - name: DEMO_TOKEN
      secretRef:
        name: demo-credentials
        key: token
  filterChains:
    - name: main
      filters:
        - name: hello
          inlineFilter:
            type: static_response
            config:
              status: 200
              body: "secret demo"
  listeners:
    - name: http
      port: 8080
      filterChains: [main]
EOF
```

```text
proxy.praxis.io/secret-demo created
```

```console
kubectl -n praxis-demo get proxy secret-demo -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
```

```text
Accepted      True   Valid           Proxy specification is valid
ResolvedRefs  False  UnresolvedRefs  secretEnv "DEMO_TOKEN": secret "demo-credentials" not found
```

Nothing is published while a reference is unresolved. Create the Secret
and the next poll (within 30 seconds) resolves the reference and publishes
the children; workload readiness then follows on its own schedule — image
pull, scheduling, startup — so wait for it separately rather than expecting
it with the poll:

```console
kubectl -n praxis-demo create secret generic demo-credentials --from-literal=token=sekrit
```

```text
secret/demo-credentials created
```

```console
kubectl -n praxis-demo wait --for=condition=Ready proxy/secret-demo --timeout=180s
```

```text
proxy.praxis.io/secret-demo condition met
```

```console
kubectl -n praxis-demo get proxy secret-demo -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\n"}{end}'
```

```text
Accepted      True  Valid
ResolvedRefs  True  ResolvedRefs
Programmed    True  ConfigPublished
Ready         True  DeploymentReady
```

Secrets are only checked for **key presence** — values never reach status,
logs, or the rendered configuration. See
[Operations](operations.md#secret-handling).

## 8. Reference a Policy

A Policy carries a Praxis Policy Engine document. The controller resolves
the reference, renders the native `policy` filter, publishes the document
into a per-proxy ConfigMap whole-mounted read-only at `/etc/praxis/policies`,
and points the filter's `config_path` at the mounted file. The shipped
samples (`config/samples/proxy/{proxy,policy}.yaml`) demonstrate the full API
shape; they are schema demonstrations, not runnable configurations — they
reference Secrets that do not exist in your cluster, and the sample
document's shape is not accepted by the pinned runtime version:

```console
kubectl create namespace praxis-system
```

```console
kubectl apply -f config/samples/proxy/policy.yaml
```

```text
policy.praxis.io/llm-guardrails created
```

```console
kubectl apply -f config/samples/proxy/proxy.yaml
```

```text
proxy.praxis.io/ai-gateway created
```

```console
kubectl -n praxis-system get proxy ai-gateway -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
```

```text
Accepted      True   Valid           Proxy specification is valid
ResolvedRefs  False  UnresolvedRefs  listener "https": TLS certificate secret "gateway-tls" not found; secretEnv "OPENAI_API_KEY": secret "llm-credentials" not found; secretEnv "ANTHROPIC_API_KEY": secret "llm-credentials" not found
```

A runnable example needs a document the runtime accepts, so create a
minimal Policy and a proxy referencing it (the terminal inline filter gives
the chain a response):

```console
cat <<'EOF' | kubectl apply -f -
apiVersion: praxis.io/v1alpha1
kind: Policy
metadata:
  name: demo-guard
  namespace: praxis-system
spec:
  document: |
    engine_settings:
      dispatch: policy
---
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: policy-demo
  namespace: praxis-system
spec:
  image: ghcr.io/praxis-proxy/praxis@sha256:02a5e7f8b7999516e5311cb80deb40b43dd30ef98e0a1a8c92d6d6fdd15ace2b
  filterChains:
    - name: main
      filters:
        - name: guard
          ref:
            group: praxis.io
            kind: Policy
            name: demo-guard
        - name: reply
          inlineFilter:
            type: static_response
            config:
              status: 200
              body: "guarded"
  listeners:
    - name: http
      port: 8080
      filterChains: [main]
EOF
```

```text
policy.praxis.io/demo-guard created
proxy.praxis.io/policy-demo created
```

```console
kubectl -n praxis-system wait --for=condition=Ready proxy/policy-demo --timeout=180s
```

```text
proxy.praxis.io/policy-demo condition met
```

```console
kubectl -n praxis-system get proxy policy-demo -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\n"}{end}'
```

```text
Accepted      True   Valid
ResolvedRefs  True   ResolvedRefs
Programmed    True   ConfigPublished
Ready         True   DeploymentReady
```

The proxy converges: the document is published and mounted. Because the pod
mounts policy documents, the children are layout-keyed (see the
[API reference](api-reference.md#generated-resources)):

```console
kubectl -n praxis-system get configmaps
```

```text
NAME                                DATA   AGE
policy-demo-config-148d87a9518f     1      6s
policy-demo-policies-148d87a9518f   1      6s
```

```console
kubectl -n praxis-system get cm policy-demo-policies-148d87a9518f -o jsonpath='{.data}'
```

```text
{"praxis-system_demo-guard.yaml":"engine_settings:\n  dispatch: policy\n"}
```

```console
kubectl -n praxis-system exec deployment/policy-demo -- ls /etc/praxis/policies/
```

```text
praxis-system_demo-guard.yaml
```

and the rendered filter reads exactly that file:

```console
kubectl -n praxis-system get cm policy-demo-config-148d87a9518f -o jsonpath='{.data.config\.yaml}' | grep config_path
```

```text
  - config_path: /etc/praxis/policies/praxis-system_demo-guard.yaml
```

```console
kubectl -n praxis-system port-forward service/policy-demo 18082:8080 &
```

Once the port-forward is up:

```console
curl http://localhost:18082/
```

```text
guarded
```

Editing the Policy's document is a hot reload, like filter-chain content:
the policies ConfigMap keeps its name and is updated in place, and the
mounted projection carries the edit to running pods — no rollout, no
restart. The layout key covers the *set* of mounted documents, not their
content, so only adding or dropping a referenced policy rolls the
Deployment.

The policy side of the bookkeeping shows the difference between `usedBy`
(spec references) and `programmedBy` (published renders):

```console
kubectl -n praxis-system get policy llm-guardrails -o jsonpath='{.status}' | jq
```

```text
{
  "conditions": [
    { "type": "Accepted", "status": "True", "reason": "Valid", ... }
  ],
  "effectiveRevision": "7d31852c4f79",
  "usedBy": ["praxis-system/ai-gateway"]
}
```

```console
kubectl -n praxis-system get policy demo-guard -o jsonpath='{.status}' | jq
```

```text
{
  "conditions": [
    { "type": "Accepted",   "status": "True", "reason": "Valid",    ... },
    { "type": "Programmed", "status": "True", "reason": "Rendered", ... }
  ],
  "effectiveRevision": "564425de5156",
  "programmedBy": ["praxis-system/policy-demo"],
  "usedBy": ["praxis-system/policy-demo"]
}
```

`llm-guardrails` is in `usedBy` on the strength of `ai-gateway`'s spec
reference, but has no `Programmed` condition at all: `ai-gateway` is
unpublished (its secrets are unresolved), so no published configuration
renders it. `demo-guard` is both referenced and rendered.

## 9. What you cannot change: Service IP families

A Service's allocated IP families are immutable. Binding a listener to an
address family the existing Service does not carry is rejected before
anything is published:

```console
kubectl -n praxis-demo patch proxy demo --type=merge -p '{"spec":{"listeners":[{"name":"http","port":8081,"bindAddress":"fd00::1","filterChains":["main"]}]}}'
```

```text
proxy.praxis.io/demo patched
```

```console
kubectl -n praxis-demo get proxy demo -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
```

Illustrative status after the rejected bind change, with two existing ready
replicas:

```text
Accepted      True  Valid           Proxy specification is valid
ResolvedRefs  True  ResolvedRefs    All references resolved
Programmed    False ServiceFamilyConflict the Service praxis-demo/demo retains IPv4, but the proxy requests IPv6 (listener "http" binds fd00::1, ...); Service IP families are immutable, so revert the bindAddress or delete the Service to reallocate
Ready         False RollingOut     2/2 updated, 2/2 ready. Configuration publication is blocked by Programmed=False (ServiceFamilyConflict); resolve the publication failure before further workload changes can be applied
```

The message names the two ways out: revert the `bindAddress`, or delete the
Service to reallocate. Deleting the Service only helps on a cluster whose
Service CIDR can allocate the requested family — this walkthrough's cluster
is single-stack IPv4, where an IPv6 reallocation is impossible and reverting
the `bindAddress` is the only way out. On a dual-stack cluster
(`kubectl -o jsonpath='{.spec.ipFamilies}'` on any Service reports what it
allocates), deleting the Service re-allocates addresses and interrupts
traffic while it is recreated, so it is the heavier path either way.
`Ready` is refreshed against the current generation. Here it reports
`False/RollingOut` because the existing Deployment does not match the changed
listener's startup revision, even though its two replicas remain ready — see the
[status reference](status-reference.md#what-each-failure-path-writes).

## 10. Clean up

```console
kubectl delete namespace praxis-demo praxis-system    # children go with their proxies
make kind-down                                         # delete the cluster
```

## Where to go next

- [API reference](api-reference.md) — every field, default and constraint,
  and which side (admission or controller) enforces it.
- [Status reference](status-reference.md) — the full reason vocabulary and
  the non-claims.
- [Operations](operations.md) — the reload matrix, rollback semantics, RBAC
  footprint, and known limitations.
