# Praxis Gateway Controller Documentation

The controller for the core Praxis control plane API (`praxis.io/v1alpha1`):
it translates Proxy and Policy resources into the ConfigMap, Deployment and
Service the Praxis gateway runtime needs.

## User documentation

| Document | Contents |
|---|---|
| [Getting started](getting-started.md) | From a kind cluster to serving traffic; the status progression a converging Proxy goes through. |
| [API reference](api-reference.md) | Proxy and Policy fields, defaults, constraints; the admission-vs-controller validation split; immutability rules; generated resources. |
| [Status reference](status-reference.md) | Every condition type and reason the controllers write, the status fields, and what status deliberately does not claim. |
| [Operations](operations.md) | The reload/rollout/scale matrix, rollback semantics, unresolved-reference polling, RBAC footprint, security posture, known limitations. |
| [File dependencies guide](guides/file-dependencies.md) | Worked examples for `praxis://files` references: an inline filter's upstream client certificate, and a referenced Policy's attribute file. |

## Other documentation

- [Design docs](design/) — the AI Gateway layer (`aigateway.praxis.io`) and
  forward-looking core API proposals. Design docs describe intent and
  proposals; the documents above describe shipped behavior.
- [Test structure](../test/README.md) — what the integration and e2e suites
  prove, and where a new test belongs.
- [CONTRIBUTING](../CONTRIBUTING.md) — pull request gates and conventions.

These documents cover the core `praxis.io/v1alpha1` API. The AI Gateway
layer (`aigateway.praxis.io`: Tenant, AIGateway) is developed in the same
repository; its design docs are in [design/](design/).
