# Test Structure

This directory contains two complementary test suites with distinct purposes and
scopes.

## API layers

The repository ships two API layers, and the tests are organised around that
split:

- **Praxis** (`praxis.io`): Proxy, Policy. The gateway runtime and its
  configuration.
- **AI Gateway** (`aigateway.praxis.io`): Tenant, AIGateway, ModelProvider,
  Model and the rest of the v1alpha1 design. A facade that lowers to the
  praxis layer.

Both layers are user-facing. Neither is an implementation detail of the other,
and both earn e2e scenarios of their own.

Kubernetes built-ins the controllers create — Deployments, Services, ConfigMaps
— are the implementation detail. Assert on them only where a scenario cannot
otherwise tell whether the controller did its job.

## Integration Tests (`./integration`)

**Purpose:** Validate API resources (CRDs) and their controllers using `envtest`,
without a real Kubernetes cluster.

**Scope:**

- Schema validation: required fields, enum values, min/max constraints
- CEL validation rules: business logic enforced at the apiserver level
- Defaulting, and what survives a write: a field the schema does not describe
  is pruned silently, so only a read-back proves it persists
- Controller reconciliation logic: state management, dependency resolution,
  condition updates
- Fast and local. `make test-integration` runs this suite; `make test` runs
  everything, including e2e. All controllers in the repository run together in
  one envtest environment

**Test organization:**

- Two files per resource type: `{resource}_crd_test.go` for apiserver-level
  behaviour, `{resource}_controller_test.go` for reconciliation behaviour
- CRD tests verify that invalid specs are rejected, valid specs are accepted,
  defaults are applied, and submitted fields are read back unchanged
- Controller tests verify conditions, error handling, dependency resolution
- Assert a field in whichever suite owns the behaviour. A field the controller
  never reads belongs in the CRD tests: reconciling it would assert nothing
  and would imply controller involvement that does not exist
- Assert on `reason` as well as `status`; a condition that is False for the
  wrong reason is a defect the status alone will not catch
- Reach for the unstructured client only when the typed one cannot produce the
  absent key under test. `Proxy.spec` is untagged, so the typed client always
  marshals it and an absent `spec` needs unstructured; a struct tagged
  `omitzero` is omitted at its zero value and the typed client is enough

**Expected tests:**

- Schema constraint violations (required fields, range checks, enums)
- CEL validation rule violations (business logic constraints)
- Applied defaults, and nested optional fields surviving a write
- Controller state transitions
- Dependency resolution between resources

## E2E Tests (`./e2e`)

**Purpose:** Test real user scenarios end-to-end against a real Kubernetes
cluster, with the manager deployed as it ships.

**Scope:**

- Real Kubernetes environment: RBAC permissions, service accounts, the
  manager's own Deployment, actual controller reconciliation
- Functional assertions: does the thing the resource describes actually work?
  Resource readiness alone is an integration-suite question
- Operational validation: resource cleanup, finalizers, ownership semantics
- Multi-resource workflows and user journeys within a layer
- Slower, integration-heavy, runs before release

**Test organization:**

- One test file per scenario (e.g. `proxy_test.go`)
- Scenario-driven naming: each test file tells a story about what users can do
- Tests exercise multiple resources working together
- Keep each scenario's specs to the fields its own story needs. A scenario is
  a minimal happy path for that story, not a survey of every field the
  resources accept — exercising a populated spec is the integration suite's
  job. Capabilities belonging to another story arrive with their own
  scenario rather than being bolted onto an existing one

**Expected test scenarios:**

- **manager_test.go**: the deployed manager becomes available and stays healthy
- **proxy_test.go**: a Proxy serves traffic, and configuration changes reach
  the runtime
- **proxy_observability_test.go** checks metrics, filter timing, access logs,
  hot reload and pod replacement when the log stream changes.

The pinned Praxis image lacks the OTLP exporter, so the E2E suite does
not check whether a collector receives spans.
[praxis-proxy/praxis#1808](https://github.com/praxis-proxy/praxis/issues/1808)
tracks enabling the exporter in standard builds.

### Writing an E2E scenario

The Proxy deletion spec shows the pattern. It records the owned children and
running workload, deletes the Proxy, then checks that the children disappear
and the surviving Policy drops its tracking entry. A final check that the
namespace is still active rules out namespace teardown as the cause.
See the [Proxy deletion spec](e2e/proxy_deletion_test.go).

1. **Give each `It` one user-visible outcome.** Keep phases together when a
   later assertion depends on earlier state. Give independent capabilities
   their own specs.
2. **Keep the action and its proof visible in the spec.** Use `By` to name
   meaningful transitions. A reader scanning the `It` block should see what
   the user does and which observation would make the test fail.
3. **Establish the baseline that makes the result meaningful.** Before
   testing collection, observe that the children exist and have the expected
   owner. Before testing hot reload, observe the original response and
   record the serving Pod's identity and restart counts.
4. **Wait for a specific result.** Read fresh state inside `Eventually`,
   pass the polling context to each request, and bound each wait. When
   checking deletion by name, require `apierrors.IsNotFound(err)` so a
   failed API connection cannot satisfy the assertion. Use `Consistently`
   when the claim is that behaviour holds throughout an observation window.
5. **Keep helpers close to their callers.** Extract fixture construction,
   repeated lookups, and diagnostics. Share a helper across specs when they
   need the same behaviour and handle failures the same way. Register
   `DeferCleanup` when creating the fixture and collect failure diagnostics
   before deleting it.

### Host requirements for the hot-reload scenario

The hot-reload scenario proves the full reload chain: the controller renders
the updated configuration into the ConfigMap, the kubelet projects it into
the pod's mounted volume, and the running Praxis reloads without a pod
restart. The spec waits on the two halves separately — a publication
assertion that fails fast and names the controller, and a propagation wait
whose timeout names kubelet projection or the runtime's config watcher — so
a failure says which half blocked. The budgets live next to the scenario
(`proxyPublishTimeout`, `proxyReloadTimeout` in `proxy_test.go`).

The runtime half has a host requirement. Praxis watches its configuration
with inotify, and inotify instances are a per-uid kernel budget
(`fs.inotify.max_user_instances`, 128 by default). kind nodes run privileged
in the host user namespace, so pod processes share that budget with
everything else on the machine — IDEs, file indexers, desktop daemons. When
the budget is exhausted the Praxis config watcher fails to start (in the
pod's startup logs: `failed to start config file watcher ... No file
descriptors available`) and hot reload never happens: the runtime keeps
serving its startup configuration while the ConfigMap and the mounted file
are already up to date. CI does not hit this because its runners start with
an empty budget.

If the scenario times out in its propagation phase:

1. Read the failing assertion's message — it names the half that blocked.
   Publication failures are controller-side; the propagation message means
   the ConfigMap was published and the break is downstream.
2. Read the diagnostics the spec prints on failure: Proxy status
   (conditions, revisions), the published ConfigMap content, and the Praxis
   startup logs — the watcher error above appears at startup, before
   request logging floods the log tail.
3. Check the host budget: `sysctl fs.inotify.max_user_instances`, and
   per-uid inotify file-descriptor counts (only your own processes are
   visible without root): `find /proc/[0-9]*/fd -lname 'anon_inode:inotify'
   -printf '%u\n' | sort | uniq -c`. Treat the count as an estimate: it
   counts descriptors, and a duplicated descriptor overcounts a single
   instance, so a count at or above the limit suggests exhaustion without
   proving it.

Raise and persist the limit on the host running kind — to at least 1024,
and never below the current value: a host already configured above 1024
should keep its higher limit, since lowering it can starve other watchers
on the machine.

```console
sysctl fs.inotify.max_user_instances
echo fs.inotify.max_user_instances=1024 | sudo tee /etc/sysctl.d/99-inotify.conf
sudo sysctl -w fs.inotify.max_user_instances=1024
```

Measured on the reference environment (single-node kind on podman): the
controller publishes in ~2s, kubelet volume projection takes ~40s, and the
scenario passes in ~80s — the four-minute reload budget is roughly 3x the
healthy chain. A watcher that fails at startup never recovers until the pod
restarts; a polling fallback for that failure belongs to the Praxis runtime,
not this controller.

### The AI Gateway filter-chain fixtures

`proxy_ai_gateway_chains_test.go` proves the Core API renders usable Praxis
configuration for the filter chains a downstream controller — the AI Gateway
Controller, pinned at revision
`b7e45abfdda77f768bc65453190bd4e5830435f5` — deploys for its users
([#94](https://github.com/praxis-proxy/gateway-controller/issues/94)):
four fixtures (the pre-auth `bbr` chain, the shared post-auth `ipp` chain
with Anthropic translation, the ExternalModel chain with its routing overlay
and provider credentials, and the NeMo guardrail chain with its caller token
and service CA) each deploy a real Proxy, wait for a fresh pod to load the
generated config, finish filter initialization, and report `Ready`; then the
specs assert the published config preserved the reference chains' filter
order, settings, and conditions — and that every `praxis://files/…`
reference and service-account token projection resolved to a mounted file
with the expected content, readable by the runtime user, checked inside the
container via `pods/exec`.

Each route is then served end to end against a mocked upstream: every spec
deploys a mock echo backend answering Chat Completions, Anthropic Messages,
and passthrough requests with canned documents that embed the request it
served, and the guardrail spec's NeMo Service selects a TLS mock answering
every guardrail check with the pass verdict. The specs drive a request
through each proxy from an ephemeral curl pod and assert the caller-visible
answer — proving the model resolver rewrites the body model, the Messages
translation pair round-trips, each overlay candidate is selected with its
provider credential injected and the caller's own credentials stripped, and
both guardrail phases call out over TLS presenting the projected
service-account token. Canned answers embed what the upstream saw, and the
mock's pod log doubles as a request journal where translated answers drop
the echo. Design notes, the fixture-by-fixture upstream citations, and the
proxy-mode adaptations forced on the references live in
[docs/planning/issue-94-ai-gateway-e2e.md](../docs/planning/issue-94-ai-gateway-e2e.md).

These fixtures run the AI Praxis build, pinned by digest
(`praxisAIImageDigest` in the test file): the suite's default image is the
core proxy build, which rejects the AI Gateway filter types as unknown.
`PRAXIS_AI_IMAGE` overrides the pin, mirroring the `PRAXIS_IMAGE`
convention. The kind node pulls the image from the registry on first use (it
is large); to pre-load it into an existing cluster instead, pull the pinned
digest locally, save a **tagged** archive of it, and then add the digest
reference inside every node that can run the fixtures — a digest-saved
archive leaves unnamed alias records that leave fixture pods in
`CreateContainerError` on containerd (see the planning doc), while the
retag lets each node resolve the pinned digest without a registry. The
snippets assume a Podman-backed kind cluster: pin the same provider for
the `kind load` calls (`KIND_EXPERIMENTAL_PROVIDER=podman`) and use
`docker` instead of `podman` for a Docker-backed cluster:

```console
podman pull ghcr.io/praxis-proxy/ai@sha256:4b3083540584114588a792e2d5024d560eb54b9579ac700ee46eebb457be682e
podman tag ghcr.io/praxis-proxy/ai@sha256:4b3083540584114588a792e2d5024d560eb54b9579ac700ee46eebb457be682e ghcr.io/praxis-proxy/ai:demo-preload
podman save ghcr.io/praxis-proxy/ai:demo-preload -o /tmp/praxis-ai.tar
KIND_EXPERIMENTAL_PROVIDER=podman kind load image-archive /tmp/praxis-ai.tar --name gateway-controller-dev
for node in $(podman ps --format '{{.Names}}' | grep '^gateway-controller-dev-'); do
    podman exec "$node" ctr -n k8s.io images tag --force \
        ghcr.io/praxis-proxy/ai:demo-preload ghcr.io/praxis-proxy/ai@sha256:4b3083540584114588a792e2d5024d560eb54b9579ac700ee46eebb457be682e
done
```

The mocked backends run a pinned Python 3.13 Alpine image
(`mockImageDigest` in the test file; `E2E_MOCK_IMAGE` overrides it, and
`make test-e2e` sets it). Pre-load it the same way — pull the pinned
digest, save a **tagged** archive of it, and add the digest reference
inside the node:

```console
podman pull docker.io/library/python@sha256:6bc28f6cfba85a85d34966da658f646347947ed5b8d39bfc66360dc7c4ea19fd
podman tag docker.io/library/python@sha256:6bc28f6cfba85a85d34966da658f646347947ed5b8d39bfc66360dc7c4ea19fd docker.io/library/python:demo-preload
podman save docker.io/library/python:demo-preload -o /tmp/mock-python.tar
KIND_EXPERIMENTAL_PROVIDER=podman kind load image-archive /tmp/mock-python.tar --name gateway-controller-dev
for node in $(podman ps --format '{{.Names}}' | grep '^gateway-controller-dev-'); do
    podman exec "$node" ctr -n k8s.io images tag --force \
        docker.io/library/python:demo-preload docker.io/library/python@sha256:6bc28f6cfba85a85d34966da658f646347947ed5b8d39bfc66360dc7c4ea19fd
done
```

The demo's request pass runs its curl pods on a pinned `curlimages/curl`
image (`E2E_CLIENT_IMAGE`); pre-load it the same way when the cluster has
no registry access:

```console
podman pull curlimages/curl@sha256:8addc281f0ea517409209f76832b6ddc2cabc3264feb1ebbec2a2521ffad24e4
podman tag curlimages/curl@sha256:8addc281f0ea517409209f76832b6ddc2cabc3264feb1ebbec2a2521ffad24e4 curlimages/curl:demo-preload
podman save curlimages/curl:demo-preload -o /tmp/curl.tar
KIND_EXPERIMENTAL_PROVIDER=podman kind load image-archive /tmp/curl.tar --name gateway-controller-dev
for node in $(podman ps --format '{{.Names}}' | grep '^gateway-controller-dev-'); do
    podman exec "$node" ctr -n k8s.io images tag --force \
        curlimages/curl:demo-preload curlimages/curl@sha256:8addc281f0ea517409209f76832b6ddc2cabc3264feb1ebbec2a2521ffad24e4
done
```

Run the scenario alone:

```console
make kind-up
make test-e2e GINKGO_FLAGS="--focus 'AI Gateway Controller filter chains'"
```

`hack/demo-ai-gateway-filters.sh` performs the same story with plain
kubectl — create the fixture dependencies, deploy the mocked backends
(the shared `test/e2e/testdata/mock.py` fixture the e2e suite embeds),
apply the four Proxies, wait for readiness, print each `config.yaml` the
controller generated, and exercise every route against its mocked upstream
with the same request proofs (`DEMO_SKIP_REQUESTS=1` stops after the
configuration) — for demoing the configuration without the test suite.

The demo is guided: it offers to create a kind cluster of its own (or reuse
an existing one), pauses between stages to explain what is happening,
prompts for the fields a presenter might tune — namespace, images, waits —
each with a default accepted by just pressing Enter, and finishes by
offering to tidy up, deleting the cluster too, but only if this run created
it. Without a terminal the run takes every default silently; set
`DEMO_ASSUME_TTY=1` to keep the prompts alive on piped stdin,
`DEMO_CLUSTER_MODE=new|existing|current` to pick the cluster treatment up
front, and `DEMO_CLEANUP=always|never` to decide the tidy-up without
asking. The run refuses to replace a namespace that already exists when
unattended — set `DEMO_NAMESPACE_REPLACE=1` to opt into the replacement.
A cluster the demo creates pulls the pinned fixture images from
their registries as its pods start, so it needs network access; to demo
offline, pre-load the images with the snippets above and reuse a cluster
that already has them. The curl client image only matters for the request
pass — `DEMO_SKIP_REQUESTS=1` runs the demo configuration-only without it.

## Test Execution

```bash
# Integration tests (fast, frequent)
make test-integration

# E2E tests (slow, pre-release)
# test-e2e neither starts a cluster nor deploys the manager: it runs against
# whichever kubeconfig context is selected, so bring one up first.
make kind-up
make test-e2e
```

## Philosophy

- **Integration tests** answer: "Does this resource validate and behave
  correctly in isolation?"
- **E2E tests** answer: "Can a user successfully deploy and operate the
  system?"

Key difference: integration tests use `envtest`, which runs a real
`kube-apiserver` and `etcd` without the rest of a cluster. That is why schema
and CEL validation are meaningful there. E2E tests use a full Kubernetes
cluster, adding real RBAC, networking, a deployed manager, and operational
semantics.

As new resources are added:

1. Add integration tests in `./integration/{resource}_crd_test.go` and
   `./integration/{resource}_controller_test.go`
2. Extend an e2e scenario to include the new resource where it belongs to an
   existing story, or add a scenario where it tells a new one
3. Add functional assertions as the system becomes testable end-to-end
