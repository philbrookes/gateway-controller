# Control Plane for Praxis Gateways

This controller will manage the Kubernetes based control plane API for Gateway implementations such as AI Gateway.

## Proxy configuration updates

Filter-chain changes update the mounted ConfigMap for Praxis to reload without
restarting pods. ConfigMap projection is asynchronous, so updates are not immediate.
Listener, admin, and insecure-option changes trigger a rollout. Replica changes
scale the Deployment without restarting existing pods. To roll back configuration,
restore the Proxy spec; a Deployment rollback leaves the live ConfigMap unchanged.

`Ready` and `servingReplicas` describe Deployment readiness. `publishedRevision`
records completed configuration and workload writes; it does not confirm that each
pod has reloaded the configuration. Bad configuration at startup prevents the
pod becoming ready. A failed hot reload leaves Praxis serving its previous
configuration.

## Policy filter references

Policy filter references render to the native policy filter: the controller
resolves the referenced `Policy`, copies its filter options into the rendered
entry, and points `config_path` at `/etc/praxis/policies/{namespace}/{name}.yaml`,
collecting each referenced document under that path. Publishing the documents to
the proxy and mounting them into the Praxis container are tracked separately, so
until then a proxy with a policy reference renders and reports `Accepted=True`
while its runtime has no policy document to load. A missing `Policy` fails
rendering with `Accepted=False` and `ResolvedRefs=False` (`ConfigRenderError`),
and the last valid configuration stays published. The controller does not yet
watch `Policy` resources, so editing or deleting a referenced `Policy` does not
re-render the proxy until another event triggers reconciliation (tracked in
[#20](https://github.com/praxis-proxy/gateway-controller/issues/20)).

## Operator metrics

The manager serves Prometheus metrics on plain HTTP, port 8080, controlled by
`--metrics-bind-address` (default `0`, disabled; the shipped Deployment passes
`:8080` and exposes it as the named `metrics` container port). The endpoint is
served by the manager process itself, so it needs no RBAC, and it carries
aggregate counters only — no object names, namespaces, or spec content appear
in any label, so the number of series is fixed. HTTP on a cluster-local port
is a deliberate choice: the metrics carry no secrets, and self-signed TLS
would force scrapers to disable certificate verification, which protects
nothing. Every pod in the cluster can reach the endpoint; restrict it with a
NetworkPolicy if your environment requires it, and use `kubectl port-forward`
for authenticated human access.

Custom metrics, registered alongside controller-runtime's built-ins:

| Metric | Labels | What it claims |
|---|---|---|
| `gateway_controller_reconcile_outcomes_total` | `controller` (`proxy`, `policy`), `outcome` | Reconciles by outcome. Unlike the built-in reconcile counter, this counts terminal-in-status failures that return no error — `validation_error`, `render_error`, `service_family_conflict`, `unresolved_refs`, `invalid_document` — which the built-in records as success. `succeeded`, `error`, and `not_found` (the no-op reconcile of a deleted object) complete the vocabulary. |
| `gateway_controller_unresolved_reference_proxies` | — | Proxies whose references are unresolved, each requeued to poll every 30s: the apiserver load that poll represents. Process state, so it reads empty until the first reconcile after a restart repopulates it. |
| `gateway_controller_publication_failures_total` | `stage` (`configmap`, `deployment`, `service`) | Failed child-resource publications by stage; the reconcile returns an error and the workqueue retries. |
| `gateway_controller_policy_status_conflicts_total` | `writer` (`policy`, `proxy`) | Optimistic-lock conflicts while patching policy status — the two-writer contention on shared policies that is otherwise silent; the workqueue retries from a fresh read. |

A labelled series appears once its first event occurs, per Prometheus
semantics: `gateway_controller_policy_status_conflicts_total` exists only
after the first conflict, for example.

The gauge is process state, so during a rollout — while old and new manager
pods both exist — scrapes of different pods can transiently disagree; the
shipped Deployment runs one replica, which bounds the effect to the rollout
window.

Operators also get controller-runtime's built-ins on the same endpoint:
`controller_runtime_reconcile_total` (per controller and result),
`controller_runtime_reconcile_errors_total`,
`controller_runtime_reconcile_time_seconds`,
`controller_runtime_active_workers`, and the `workqueue_*` family (depth,
adds, latency, retries).

### Inspecting the metrics

Forward the manager's metrics port (verified against a `make kind-up`
cluster):

```console
kubectl -n gateway-controller-system port-forward \
  pod/$(kubectl -n gateway-controller-system get pods -l control-plane=controller-manager \
    -o jsonpath='{.items[0].metadata.name}') 18080:8080
```

Then, in another terminal:

```console
$ curl -s http://127.0.0.1:18080/metrics | grep '^gateway_controller'
gateway_controller_reconcile_outcomes_total{controller="proxy",outcome="succeeded"} 80
gateway_controller_reconcile_outcomes_total{controller="proxy",outcome="unresolved_refs"} 12
gateway_controller_unresolved_reference_proxies 0
```

Values depend on cluster activity; the series names and label sets are the
contract.

### Prometheus scrape example

The endpoint needs no Service — pod discovery on the wired port suffices:

```yaml
scrape_configs:
  - job_name: gateway-controller
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_namespace]
        regex: gateway-controller-system
        action: keep
      - source_labels: [__meta_kubernetes_pod_label_control_plane]
        regex: controller-manager
        action: keep
      - source_labels: [__meta_kubernetes_pod_container_port_number]
        regex: "8080"
        action: keep
```

## Development

Run `make help` for the full target list. The common ones:

```console
make build             # build the manager binary
make test              # comprehensive test suite (verify, lint, test-unit, test-integration, kind-up, test-e2e)
make test-unit         # unit tests (hermetic, no cluster)
make test-integration  # integration tests against envtest
make test-e2e          # e2e tests (requires kind cluster)
make kind-up           # create a kind cluster and deploy the manager into it
make kind-down         # delete the cluster
make lint              # golangci-lint
make verify            # fail if generated or derived output is uncommitted
```

The e2e suite runs a real Proxy and checks initial HTTP traffic, filter reload
without pod replacement or container restart, and a listener-port rollout. It uses
the Kubernetes API Service proxy to reach the workload, so it does not test
ClusterIP routing through kube-proxy on the default cluster. The IPv6-primary
spec drives ClusterIP traffic with a pinned client image; create the dual-stack
cluster it needs with `make kind-up-ipv6`, which makes Services default to IPv6,
then run `make test-e2e`.

To run locally with Docker:

```console
make kind-up CONTAINER_ENGINE=docker
kubectl config use-context kind-gateway-controller-dev
make test-e2e
```

`make test-e2e` supplies the digest-pinned Linux/amd64 Praxis image defined in the
Makefile. ARM hosts need emulation support or a native image override.
For a local runtime build, load the image into the kind cluster and pass its image
reference as `PRAXIS_E2E_IMAGE` to Make. Direct Ginkgo or `go test` invocations must
set that environment variable explicitly. The test allows up to four minutes for
ConfigMap projection and reload, and fails if prerequisites are unavailable.

Development follows the praxis-proxy [development conventions].

See [CONTRIBUTING.md](CONTRIBUTING.md) for setup and pull request requirements.

## Two-Branch Development Model

This repository maintains two long-lived branches reflecting two API layers:

- **`main`**: The core Praxis APIs (`praxis.io`). Proxy and Policy resources
  for configuring the data plane gateway runtime.
- **`aigateway`**: The full AI Gateway stack, adding the `aigateway.praxis.io`
  layer (Tenant, AIGateway, ModelProvider, Model, MCP, Agent) on top of core.

Both branches run the full CI suite.

### Why Two Branches?

The core APIs present a smaller integration surface and will stabilise sooner.
The AI Gateway layer is a larger, still-evolving design. Keeping them on
separate branches lets consumers integrate the core layer independently,
without taking a dependency on the full stack before it is ready.

### Development Workflow

- **Core APIs and fixes** target `main`
- **AI Gateway features** target `aigateway`
- The `aigateway` branch regularly rebases onto `main` to stay current with core
  improvements
- Never merge `aigateway` back to `main`; the history flows one direction only

Shared changes (CI, documentation, shared utilities) land on `main` first, then
flow to `aigateway` via rebase.

[development conventions]: https://github.com/praxis-proxy/conventions/blob/main/docs/conventions.md
