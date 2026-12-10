# E2E scenario — Praxis starts with AI Gateway Controller filter chains

Status: implemented in `test/e2e/proxy_ai_gateway_chains_test.go`; supporting
artifacts in `hack/demo-ai-gateway-filters.sh` and the e2e section of
`test/README.md`.

Tracking: [#94](https://github.com/praxis-proxy/gateway-controller/issues/94).
Prerequisite: [#93](https://github.com/praxis-proxy/gateway-controller/issues/93)
(Proxy-owned service account token projections), merged.

## Outcome and boundaries

The scenario proves the Core API renders usable Praxis configuration for the
filter chains the AI Gateway Controller deploys for its users: each fixture
deploys a real Proxy through the Core API, waits for the fresh pod to load
the generated config, complete filter initialization, and become
`Ready`, then asserts the published config preserved the reference chain's
filter order, settings, and conditions, and that every file reference
resolved to a mounted file with the expected content, readable by the
runtime user.

Out of scope (per the issue): traffic correctness, translation behaviour,
authentication, rate limiting, guardrail enforcement, hot reload, credential
rotation. Startup and initialization are the contract; what the filters then
do to requests is other suites' business.

## Fixtures and provenance

Every fixture is a transcription of the AI Gateway Controller
(opendatahub-io/ai-gateway-controller) at revision
`b7e45abfdda77f768bc65453190bd4e5830435f5`, recorded in the test file so a
later upstream change can be diffed against the pinned sources:

| Fixture | Upstream source | What it proves |
| --- | --- | --- |
| pre-auth chain `bbr` | `config/manifests/praxis-extproc/base/config/configmap.yaml` (pre-extproc.yaml) | headers / json_body model promotion / llmisvc_model_provider_resolver initialize |
| shared post-auth chain `ipp` | `pkg/tenant/extproc.go` `sharedExtProcConfig` (apiTranslation=true) | MaaS header guard with its path exemptions, request_id, stream usage, both Anthropic Messages→chat translation variants with their request gates and SSE response gate, key/path cleanup |
| ExternalModel chain `post-auth` | `pkg/tenant/extproc.go` `extprocPostAuthConfig` + `extprocCredentials`, overlay document per `pkg/envelope/envelope.go` | intelligent_route with a mounted routing overlay, credential_inject with mounted provider secrets, chat→Anthropic translation |
| guardrail chain `guardrails` | `pkg/tenant/nemocaller.go` `compileNemoExtproc`/`nemoFilterEntry` with the mounts from `pkg/tenant/nemoauth.go` `mountNemoAuth` | ai_guardrails in both phases with the caller's projected service-account token and the service CA bundle mounted |

### Forced adaptations

The reference configs render an Envoy ExtProc server; through the Core API
the same filters deploy as a Praxis proxy serving listeners itself. Three
adaptations follow, each documented at its fixture in the test file:

1. **The extproc `server` blocks are dropped.** grpc/health/metrics
   addresses, `metrics_auth`, and serving TLS are deployment facts of the
   ExtProc packaging; the Core Proxy API renders listeners instead, and the
   per-filter body bounds keep their upstream values.
2. **The selection-header `conditions` on `ai_guardrails` are dropped**
   (together with the trailing headers filter that stripped the selectors).
   Proxy mode classifies ai_guardrails as a security filter and refuses a
   pipeline where it could be bypassed for non-matching requests: "security
   filter 'ai_guardrails' at position 0 has request conditions". The
   provider settings, both phases, and the token/CA file dependencies are
   preserved.
3. **`api_translation_enabled` is dropped** from
   `openai_chat_completions_to_anthropic`: the pinned proxy-mode build
   rejects it as an unknown field; the filter's presence enables
   translation.

## Why a different runtime image

The suite's default image (`praxisImage()`, the core praxis build) rejects
the AI Gateway filter set as unknown filter types; the fixtures need the AI
build, pinned by digest like every other runtime this repo renders config
for:

- `ghcr.io/praxis-proxy/ai@sha256:4b3083540584114588a792e2d5024d560eb54b9579ac700ee46eebb457be682e`
  — v0.14.0, linux/amd64, source revision
  `3afe6ebcfb193eec1b4a18c792e30fb4e5242b86`; only `:latest` carries the tag
  publicly, so the digest is the pin. The image's `praxis` entrypoint is a
  symlink to `praxis-ai`, matching the container command the controller
  renders, and it runs as uid 100 (`praxis`).
- Overridable with `PRAXIS_AI_IMAGE`, mirroring the suite's `PRAXIS_IMAGE`
  convention, for testing a future build without editing the fixture.
- Every fixture configuration was validated (`--validate`) and live-run
  against this image before the spec was written, proving every filter type
  initializes, the overlay snapshot watcher starts, and the credential
  strategies validate.

## File dependencies and the explicit file checks

File dependencies map to Core API features exactly as the tenant scenario
uses them: the routing overlay becomes a ConfigMap-backed
`praxis://files/…` reference, the provider credentials become Secret-backed
references, the NeMo service CA becomes a ConfigMap-backed reference, and
the caller token becomes a `spec.serviceAccountTokens` projection
(`/var/run/praxis/service-account-tokens/nemo/token`, 3600s, no audience —
the `mountNemoAuth` shape).

Because filter initialization does not necessarily open every file a filter
selects lazily, a green pod alone does not prove the mounts are usable. The
specs therefore check each file explicitly:

- at the Deployment: the projection volume (Secret/ConfigMap name, key
  items, `defaultMode` 0644, read-only mount at the expected per-chain path)
  and the service-account token projection (path, expiration, read-only),
- in the running container, via the API server's `pods/exec` subresource:
  `test -r` and a sha256 of the mounted bytes for the ConfigMap and Secret
  sources, and a JWT-shape check (three base64url segments) for the
  rotating projected token. Exec runs as the container's own user (uid 100),
  so the read itself proves runtime-user readability.

## The routing-overlay digest port

The runtime carries the AI Gateway envelope contract
(`praxis-ai filters/src/routing/overlay.rs`): the overlay's
`revision.value` must be the SHA-256 of the RFC 8785 (JCS) canonical form of
the digest-relevant fields (`candidates`, `local_site`, `network`,
`selection_policy` when present), and it re-verifies the digest at snapshot
initialization. The fixture computes the digest in Go: with the fixture
documents restricted to printable ASCII without quote or backslash, booleans
only, and no numbers, Go's sorted-key JSON encoder (with
`SetEscapeHTML(false)`) is byte-identical to the JCS canonicalizer, and the
anchor verifier (`overlaySemanticDigest`) enforces that alphabet so a
future fixture edit outside it fails loudly at build time instead of as an
opaque startup failure. The Go port was checked byte-for-byte against an
independent canonicalizer and against a live-validated envelope document.
The runtime's own init-time recheck remains the execution backstop: a
drifted builder yields a proxy that fails in status, loudly.

## Verification

- The scenario runs under `make test-e2e` and is the only suite that can
  prove this contract: config publication + rollout + runtime
  initialization + in-pod file readability are all live-cluster behaviour.
- It cannot prove what the filters do to traffic; those behaviours stay out
  of scope per the issue.
- Diagnostics on failure come from the scenario's `dumpProxyDiagnostics`
  wiring plus the spec assertions themselves: Proxy status and revisions,
  the published config document, pod events, and startup logs.

## Demo

`hack/demo-ai-gateway-filters.sh` generates the same configuration story
with plain kubectl: it creates the fixture resources in one namespace —
secrets, the routing-overlay ConfigMap (digest computed with the same
formula), the NeMo caller identity and CA — applies the four Proxies, waits
for readiness, and prints each rendered `config.yaml` from the ConfigMap the
controller published. It exists to demo a scenario, not to replace the spec.
