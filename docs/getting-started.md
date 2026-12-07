# Getting Started

This walkthrough takes you from an empty machine to a Praxis gateway serving
traffic on a kind cluster, through the status progression a Proxy goes
through as it converges. Every command and every status transition shown
here was executed against this repository's controller on a kind cluster;
outputs are real, trimmed only for brevity.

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
$ make kind-up
```

`make kind-up` builds the manager image, creates the `gateway-controller-dev`
kind cluster, installs MetalLB, and deploys the controller into it. If your
environment has both Docker and Podman, force the engine kind should use:

```console
$ make kind-up CONTAINER_ENGINE=docker
```

If `KIND_EXPERIMENTAL_PROVIDER` is exported in your shell (common on
Podman-based setups), it overrides this choice for kind itself — unset it or
set it to match: `make kind-up CONTAINER_ENGINE=docker
KIND_EXPERIMENTAL_PROVIDER=docker`.

Point kubectl at the cluster and check the manager:

```console
$ kubectl config use-context kind-gateway-controller-dev
Switched to context "kind-gateway-controller-dev".

$ kubectl -n gateway-controller-system get deployment
NAME                                    READY   UP-TO-DATE   AVAILABLE   AGE
gateway-controller-controller-manager   1/1     1            1           33s

$ kubectl get crd | grep praxis.io
policies.praxis.io             Namespaced   v1alpha1   ...   46s
proxies.praxis.io              Namespaced   v1alpha1   ...   46s
```

On an existing cluster you can instead build an image, push it, and apply
`config/` with kustomize (`make deploy IMG=<your-image>`); the walkthrough
below is identical from here on.

## 2. Run your first Proxy

A Proxy needs an image, at least one listener, and at least one filter chain.
Until Policy document delivery lands
([#111](https://github.com/praxis-proxy/gateway-controller/issues/111)),
runnable proxies use **inline filters** — this example answers every request
with a fixed response:

```console
$ kubectl create namespace praxis-demo
namespace/praxis-demo created

$ cat <<'EOF' | kubectl apply -f -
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
proxy.praxis.io/demo created
```

The image above is the digest-pinned runtime the e2e suite uses
(`PRAXIS_E2E_IMAGE` in the Makefile); any Praxis runtime image your operator
approves works.

## 3. Watch it converge

The controller validates the spec, renders the configuration, resolves
references, publishes the ConfigMap, Deployment and Service, and tracks the
rollout — each stage reporting into status, in this order:

```console
$ kubectl -n praxis-demo get proxy demo -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
Accepted      True  Valid           Proxy specification is valid
ResolvedRefs  True  ResolvedRefs    All references resolved
Programmed    True  ConfigPublished Configuration rendered to ConfigMap
Ready         True  DeploymentReady 1/1 replicas ready
```

`kubectl -n praxis-demo describe proxy demo` shows the same conditions with
transition times, and the generated children:

```console
$ kubectl -n praxis-demo get deploy,svc,configmap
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
$ kubectl -n praxis-demo port-forward service/demo 18080:8080 &
$ curl http://localhost:18080/
hello from praxis v1
```

## 5. Change filters: hot reload

Filter-chain changes update the mounted ConfigMap; the running Praxis
watches its configuration and reloads **without restarting pods**. (Merge
patches replace lists, so the patch carries the full chain.)

```console
$ kubectl -n praxis-demo patch proxy demo --type=merge -p '{"spec":{"filterChains":[{"name":"main","filters":[{"name":"hello","inlineFilter":{"type":"static_response","config":{"status":200,"body":"hello from praxis v2"}}}]}]}}'
proxy.praxis.io/demo patched

$ curl http://localhost:18080/
hello from praxis v1          # not yet — ConfigMap projection is asynchronous

# ...under a minute later, with no pod replacement:

$ curl http://localhost:18080/
hello from praxis v2

$ kubectl -n praxis-demo get pods -o custom-columns='NAME:.metadata.name,RESTARTS:.status.containerStatuses[0].restartCount'
NAME                    RESTARTS
demo-55ccc67cb4-b5t5j   0
```

ConfigMap projection is asynchronous — the kubelet propagates the updated
volume on its own schedule (the e2e suite budgets four minutes), so a hot
reload is not immediate.

## 6. Change the listener: rollout

Listener changes (port, bind address, TLS) are startup-revision changes: the
controller updates the pod template and the Deployment rolls out replacement
pods. While it rolls, `Ready` is `False` with reason `RollingOut`:

```console
$ kubectl -n praxis-demo patch proxy demo --type=merge -p '{"spec":{"listeners":[{"name":"http","port":8081,"filterChains":["main"]}]}}'
proxy.praxis.io/demo patched

$ kubectl -n praxis-demo get proxy demo -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}{"\t"}{.status.conditions[?(@.type=="Ready")].message}{"\n"}'
RollingOut      1/1 updated, 1/1 ready      # while replacement pods start

$ kubectl -n praxis-demo wait --for=condition=Ready proxy/demo --timeout=180s
proxy.praxis.io/demo condition met

$ kubectl -n praxis-demo get pods -o custom-columns='NAME:.metadata.name,STARTED:.status.startTime'
NAME                    STARTED
demo-55ccc67cb4-b5t5j   2026-12-03T03:43:08Z   # old pod, terminating
demo-7f555fd6f7-bwbqw   2026-12-03T03:44:27Z   # replacement pod
```

The `RollingOut` line and the two-pod listing above are timing-dependent
snapshots: for a fast rollout like this one the transition can complete
before you run the next command, so you may see `DeploymentReady`
immediately and only one pod — not a sign anything went wrong. The
confirmation that the listener change landed is the serving pod's actual
port:

```console
$ kubectl -n praxis-demo get pod -l app.kubernetes.io/instance=demo \
  -o jsonpath='{.items[0].spec.containers[0].ports[*].containerPort}{"\n"}'
8081

$ kubectl -n praxis-demo port-forward service/demo 18081:8081 &
$ curl http://localhost:18081/
hello from praxis v2
```

The Service port follows the listener; the old pod is replaced, not
restarted. Scaling works the same way without any restart:

```console
$ kubectl -n praxis-demo patch proxy demo --type=merge -p '{"spec":{"replicas":2}}'
proxy.praxis.io/demo patched

$ kubectl -n praxis-demo get pods -o custom-columns='NAME:.metadata.name,STARTED:.status.startTime'
NAME                    STARTED
demo-7f555fd6f7-bwbqw   2026-12-03T03:44:27Z
demo-7f555fd6f7-62f9j   2026-12-03T03:44:43Z   # added pod; existing pod untouched

$ kubectl -n praxis-demo get proxy demo -o jsonpath='{.status.servingReplicas}{"\n"}'
2
```

## 7. Break a reference: unresolved refs and the 30-second poll

Referenced Secrets are not watched, so their (re)appearance cannot trigger
a reconcile — the controller polls for them. (Policies are watched: a
Policy's creation, edit, or deletion enqueues the proxies referencing it.)
Create a Proxy whose `secretEnv` points at a Secret that does not exist
yet:

```console
$ cat <<'EOF' | kubectl apply -f -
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
proxy.praxis.io/secret-demo created

$ kubectl -n praxis-demo get proxy secret-demo -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
Accepted      True   Valid           Proxy specification is valid
ResolvedRefs  False  UnresolvedRefs  secretEnv "DEMO_TOKEN": secret "demo-credentials" not found
```

Nothing is published while a reference is unresolved. Create the Secret and
the proxy converges on the next poll (within 30 seconds):

```console
$ kubectl -n praxis-demo create secret generic demo-credentials --from-literal=token=sekrit
secret/demo-credentials created

$ kubectl -n praxis-demo get proxy secret-demo -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\n"}{end}'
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
the reference, renders the native policy filter pointing at
`/etc/praxis/policies/{namespace}/{name}.yaml`, and records the proxy on the
policy's `programmedBy`. The shipped samples
(`config/samples/proxy/{proxy,policy}.yaml`) demonstrate the full API shape;
they are schema demonstrations, not runnable configurations (they reference
Secrets that do not exist in your cluster):

```console
$ kubectl create namespace praxis-system
$ kubectl apply -f config/samples/proxy/policy.yaml
policy.praxis.io/llm-guardrails created

$ kubectl apply -f config/samples/proxy/proxy.yaml
proxy.praxis.io/ai-gateway created

$ kubectl -n praxis-system get proxy ai-gateway -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
Accepted      True   Valid           Proxy specification is valid
ResolvedRefs  False  UnresolvedRefs  listener "https": TLS certificate secret "gateway-tls" not found; secretEnv "OPENAI_API_KEY": secret "llm-credentials" not found; ...
```

A minimal proxy referencing the policy (no missing secrets) shows where the
policy path stands today:

```console
$ cat <<'EOF' | kubectl apply -f -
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
        - name: guardrails
          ref:
            group: praxis.io
            kind: Policy
            name: llm-guardrails
  listeners:
    - name: http
      port: 8080
      filterChains: [main]
EOF
proxy.praxis.io/policy-demo created

$ kubectl -n praxis-system get proxy policy-demo -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
Accepted      True  Valid           Proxy specification is valid
ResolvedRefs  True  ResolvedRefs    All references resolved
Programmed    True  ConfigPublished Configuration rendered to ConfigMap
Ready         False NoReadyReplicas 0/1 replicas ready
```

`Ready` never becomes `True` here, and that is the current, honest state of
the policy path: **the rendered configuration publishes, but the policy
document is not yet delivered into the proxy's container**, so the runtime
cannot start (it crash-loops on the missing file):

```console
$ kubectl -n praxis-system logs deployment/policy-demo | tail -1
ERROR praxis::server: fatal error; exiting error=policy: failed to read config_path /etc/praxis/policies/praxis-system/llm-guardrails.yaml: No such file or directory (os error 2)
```

Document delivery is tracked in
[#111](https://github.com/praxis-proxy/gateway-controller/issues/111). Until
it lands, use inline filters for runnable proxies.

The policy side of the bookkeeping is live, and shows the difference between
`usedBy` (spec references) and `programmedBy` (published renders):

```console
$ kubectl -n praxis-system get policy llm-guardrails -o jsonpath='{.status}' | jq
{
  "conditions": [
    { "type": "Accepted",   "status": "True", "reason": "Valid",    ... },
    { "type": "Programmed", "status": "True", "reason": "Rendered", ... }
  ],
  "effectiveRevision": "7d31852c4f79",
  "programmedBy": ["praxis-system/policy-demo"],
  "usedBy": ["praxis-system/ai-gateway", "praxis-system/policy-demo"]
}
```

`ai-gateway` is in `usedBy` (its spec references the policy) but not in
`programmedBy` (its unresolved secrets keep it unpublished).

## 9. What you cannot change: Service IP families

A Service's allocated IP families are immutable. Binding a listener to an
address family the existing Service does not carry is rejected before
anything is published:

```console
$ kubectl -n praxis-demo patch proxy demo --type=merge -p '{"spec":{"listeners":[{"name":"http","port":8081,"bindAddress":"fd00::1","filterChains":["main"]}]}}'
proxy.praxis.io/demo patched

$ kubectl -n praxis-demo get proxy demo -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
Accepted      True  Valid           Proxy specification is valid
ResolvedRefs  True  ResolvedRefs    All references resolved
Programmed    False ServiceFamilyConflict the Service praxis-demo/demo retains IPv4, but the proxy requests IPv6 (listener "http" binds fd00::1, ...); Service IP families are immutable, so revert the bindAddress or delete the Service to reallocate
Ready         True  DeploymentReady 2/2 replicas ready     # from the last successful rollout
```

The message names the two ways out: revert the `bindAddress`, or delete the
Service to reallocate. Note `Ready` keeps its previous value on this path —
see the [status reference](status-reference.md#what-each-failure-path-writes).

## 10. Clean up

```console
$ kubectl delete namespace praxis-demo praxis-system     # children go with their proxies
$ make kind-down                                          # delete the cluster
```

## Where to go next

- [API reference](api-reference.md) — every field, default and constraint,
  and which side (admission or controller) enforces it.
- [Status reference](status-reference.md) — the full reason vocabulary and
  the non-claims.
- [Operations](operations.md) — the reload matrix, rollback semantics, RBAC
  footprint, and known limitations.
