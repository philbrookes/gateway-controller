# AGENTS.md

This file provides guidance to coding agents when working with code in this repository.

AI tools may assist with implementation, but do not add Claude or another AI tool as a commit collaborator, co-author, or signatory. Commit sign-off belongs to the human contributor responsible for the change.

## What This Is

A Kubernetes controller managing gateway policies and
configuration, written in Go. It implements the control
plane for AI Gateway data plane implementations.

## Layout

Two API layers, each with its API types and its controllers in
matching directories:

| Layer | API | Controllers | Group |
| --- | --- | --- | --- |
| Praxis | `api/praxis/v1alpha1` | `pkg/controller/praxis` | `praxis.io` |
| AI Gateway | `api/aigateway/v1alpha1` | `pkg/controller/aigateway` | `aigateway.praxis.io` |

The AI Gateway layer is a facade that lowers to the praxis API, so the
dependency runs one way only: **the praxis layer must never import
anything under `aigateway`.** A `depguard` rule in `.golangci.yml`
enforces this; put shared code in the praxis layer, not the other way
round.

New praxis controller code belongs under `pkg/controller/praxis`, not a
sibling of it. RBAC is generated per layer from recursive paths
(`./pkg/controller/praxis/...`), so a `+kubebuilder:rbac` marker only
reaches `config/rbac/role.yaml` if it lives inside the layer directory.

The praxis layer can be imported as a Go module by downstream
controllers, so its exported surface is a contract: see
[docs/PRAXIS_CORE_IMPORT.md](docs/PRAXIS_CORE_IMPORT.md), and
`examples/praxis-core-consumer`, which `make verify` compiles against
that surface on every change.

## Repo Skill

Any agent working in this repository — writing or changing code, reviewing a
PR, creating or triaging issues, investigating behaviour, designing API
changes — must load the `gateway-controller-craft` skill
(`.agents/skills/gateway-controller-craft/SKILL.md`). It is the domain layer
on top of the generic agent-skills and defines the eight correctness axes
every change here is assessed against: cache footprint and resource access,
reconciliation and convergence, watches and dependency changes, scale and
resource size, status correctness, ownership and deletion, API and security
boundaries, and verification suite selection.

The skill is canonical in `.agents/skills/`. `.goose/skills/` and
`.claude/skills/` hold relative symlinks to it so goose and Claude Code
discover it natively — keep them symlinks, and edit the file under
`.agents/`.

## Requirements

- Go 1.20+
- kubectl for cluster interaction
- kind for local testing
- golangci-lint for linting
- controller-gen for CRD and RBAC generation
- envtest for integration tests

## Key Commands

```console
make build              # build the manager binary
make test               # comprehensive test suite (verify, lint, test-unit, test-integration, kind-up, test-e2e)
make test-unit          # unit tests (hermetic, no cluster)
make test-integration   # integration tests with envtest
make test-e2e           # e2e tests (requires kind cluster)
make lint               # run golangci-lint
make lint-extra         # lint workflows and scripts
make fmt                # run go fmt
make vet                # run go vet
make manifests          # generate CRD and RBAC manifests
make generate           # generate deepcopy implementations
make verify             # verify generated code is committed
make verify-praxis-core-consumer  # check the praxis layer is importable
make kind-up            # create kind cluster and deploy
make kind-down          # delete kind cluster
```

## Code Quality Standards

From praxis-proxy conventions:

- All commits must be cryptographically signed (GPG/SSH)
- All commits must have `Signed-off-by` trailer (`git commit -s`)
- Conventional commit format: `type(scope): summary`
- New features require unit and integration tests
- No AI-authored or AI-signed-off commits accepted
- PRs limited to 750 lines of production code (tests/docs excluded)
- PR descriptions required (what & why)

## Generated Code

CRD and RBAC manifests in `config/crd/bases/` and
`config/rbac/` are generated. When modifying API types:

```console
make generate   # generate deepcopy and stubs
make manifests  # regenerate CRD and RBAC
make verify     # fail if changes not committed
```

All generated code must be committed.

## Testing

See [test structure guide](test/README.md) for the complete testing strategy:

- **Integration tests** (`make test-integration`): resource validation and
  controller logic using envtest
  - CRD schema and CEL validation
  - Controller reconciliation without a real cluster
- **E2E tests** (`make test-e2e`): real user scenarios on a real Kubernetes
  cluster
  - Multi-resource workflows and user journeys
  - Operational validation (RBAC, cleanup, finalizers)
  - Functional assertions, not just resource readiness

New tests should be added to the appropriate suite based on scope. See
[test/README.md](test/README.md) for details.

## API Types

- Comments on exported fields become the CRD `description` and appear in
  `kubectl explain`. Describe what the field is, not why it changed

## Controller Implementation Patterns

When modifying controllers or adding new ones:

**Registration:**
- Register through the layer's `AddToManager(mgr, Options{})`, not by
  constructing reconcilers at the call site. A new controller is added
  inside that function, so every caller picks it up
- `PolicyReconciler.SetupWithManager` installs the field indexes both
  praxis controllers use, as a side effect of its own registration, so
  do not install them separately
- `ProxyReconciler` needs an `APIReader` as well as a `Client`:
  referenced Secrets are read uncached, because this controller requests
  only `get` on Secrets and a cached read would start an informer whose
  list/watch is denied. `AddToManager` supplies it; tests must pass one
  too or the Secret path nil-panics

**Status updates:**
- Use `Patch` with `client.MergeFrom(resource.DeepCopy())` instead of `Update`
- Safer for concurrent updates; multiple controllers can update different status fields
- Example: `r.Status().Patch(ctx, obj, patch)`

**Validation:**
- Keep controller validation minimal: only runtime dependencies and business logic
- Schema constraints (Minimum, Maximum, Enum, required fields) are enforced by the apiserver
- CEL validation rules (x-kubernetes-validations) are enforced at admission time
- Don't duplicate apiserver validation in the controller

**Logging:**
- Use `log.V(1).Info("reconciling {resource}", "name", req.Name, "namespace", req.Namespace)` at the start (debug level)
- Use `log.Error(err, "...")` only for actual failures
- Include resource identifiers (name, namespace) in log messages

**Status conditions:**
- Use `meta.SetStatusCondition` with a `metav1.Condition` literal; leave `LastTransitionTime` unset
- Use the condition type and reason constants the resource's API package declares
- Always include a human-readable message
- Set `observedGeneration` to `resource.Generation`

## Project Conventions

See [development conventions] for the full guide:
- Code style and organization
- Testing requirements
- Documentation standards
- PR review process

[development conventions]: https://github.com/praxis-proxy/conventions/blob/main/docs/conventions.md
