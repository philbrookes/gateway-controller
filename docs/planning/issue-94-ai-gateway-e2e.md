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

The issue recorded traffic correctness out of scope, but by owner direction
the scenario now proves route serving as well: every route terminates in a
mocked upstream backend (section below), and the specs drive a request
through each proxy, asserting the answer each chain produced. What stays out
of scope is the part mocks cannot prove: authentication against real
providers (the fake credentials stop at the mock), rate limiting, guardrail
enforcement beyond the pass path, hot reload, and credential rotation.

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
the same filters deploy as a Praxis proxy serving listeners itself. Six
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
4. **Every chain gains a routing tail: a `router` plus `load_balancer`
   pointing at the mocked echo backend.** The reference deployments route
   through Envoy's own cluster configuration; a proxy-mode chain must carry
   its route and upstream itself. The ExternalModel chain needs only the
   `load_balancer` — `intelligent_route` already sets the routing context to
   the "external-model" cluster both overlay candidates name.
5. **The ExternalModel chain's identity guard drops `authorization` and
   `x-api-key` from its removal list.** In the pinned proxy-mode build a
   `headers` filter's `request_remove` entries apply as deferred removals
   at upstream dispatch — after later filters' additions — so a guard
   ahead of `credential_inject` erases the injected provider credential.
   `credential_inject` removes the caller's credential headers itself, so
   the guard keeps only the MaaS identity headers and the caller's
   credentials still never reach the upstream. The shared post-auth and
   guardrail chains keep the full list: no filter re-adds those headers, so
   the deferred removal is the intended strip. (Established by isolating
   the behaviour in a podman lab running the pinned build against variants
   of the rendered fixture config.)
6. **The guardrail chain gains an `ai_operation` filter ahead of its
   `ai_guardrails` pair.** Proxy-mode `ai_guardrails` extracts request and
   response messages through the operation identity an `ai_operation`
   filter publishes; without one it fails closed ("request extraction
   requires an ai_operation match"). Envoy's ExtProc protocol carried the
   identity instead, which is why the reference chain needs none — and
   upstream's own nemo-guardrails example runs `ai_operation` first, so
   the ordering is upstream-sourced, not invented.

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

## Mocked upstream backends and route serving

Every route terminates in a mocked upstream so the specs can prove responses
are served as expected. Two backends run one shared script — the single
fixture `test/e2e/testdata/mock.py`, embedded as `mockScript` by the suite
and deployed as-is by the demo, so the two consumers cannot drift apart:

- an **echo backend** (Service `mock-echo`, port 8080): plain HTTP,
  recording every request (method, path, headers, body) into the response
  it answers with — POST `/v1/chat/completions` gets a canned OpenAI Chat
  Completion, POST `/v1/messages` a canned Anthropic Messages response,
  anything else a generic echo. Every canned body embeds the recorded
  request under `_request`, so a client-side parse proves both directions
  at once: what the caller received and what the upstream saw.
- a **NeMo stand-in** (Deployment `nemo-mock`, port 8443, TLS): the
  fixture's NeMo Service selects its pods, and every request is answered
  with the pass verdict contract `{"status":"passed","content":"safe"}`.

Both mock containers also log every request as one JSON line, so pod logs
double as a request journal — the fallback proof where translated answers
drop the `_request` echo (the anthropic candidate's journal record shows the
translated `/v1/messages` request with the candidate's api key and content
blocks) and the record of the guardrail callouts (`/v1/checks` with the
projected service-account JWT presented as a bearer). The NeMo stand-in
never journals the credential itself: the Authorization header is reduced
to `Bearer sha256:<digest of the credential>` at record time, and the
proofs compare that digest with one the proxy pod computed from the
mounted token file.

What each route's request proves:

| Fixture | Request | Proves |
| --- | --- | --- |
| pre-auth | Chat Completions with a publisher-ID body model | the echo backend answers; the resolver rewrote the body model to the short name; the promoted routing header is not forwarded upstream |
| post-auth | Anthropic Messages call | a Messages-shaped answer came back (translation pair round-trip); upstream saw a chat request with the flattened content (journal) |
| post-auth | POST to `/v1/anything` with caller credentials | the generic echo answers; the guard stripped `authorization`/`x-api-key`/`x-maas-username` before the upstream |
| external-model | Chat Completions selecting the openai candidate | the injected `Bearer sk-openai-fixture-token` reached the upstream; no `x-api-key`; the caller's own credentials never arrived |
| external-model | Chat Completions selecting the anthropic candidate | the answer came back as a Chat Completion with the Messages handler's canned text and merged usage; the journal shows the `/v1/messages` request with the anthropic api key and translated body |
| guardrails | Chat Completions | the answer round-tripped through both guardrail phases; both callouts presented the projected JWT as a bearer over TLS |

The mock backends run a pinned Python 3.13 Alpine image
(`E2E_MOCK_IMAGE`, set by `make test-e2e`; pre-load instructions in
`test/README.md`), and requests originate from the suite's pinned curl image
in ephemeral client pods — the deterministic capture pattern the demo uses
(create detached, wait for terminal phase, read through `pods/log`).

## Verification

- The scenario runs under `make test-e2e` and is the only suite that can
  prove this contract: config publication + rollout + runtime
  initialization + in-pod file readability + request serving are all
  live-cluster behaviour.
- What it cannot prove is everything beyond the mocks: real-provider
  authentication (the fake credentials stop at the mock), rate limiting,
  guardrail verdict enforcement beyond the pass path, hot reload, and
  credential rotation.
- Diagnostics on failure come from the scenario's `dumpProxyDiagnostics`
  wiring plus the spec assertions themselves: Proxy status and revisions,
  the published config document, pod events, and startup logs — and on the
  traffic path, the failing assertion quotes the raw answer the proxy
  produced, while the mock journals hold the upstream-side evidence.

## Demo

`hack/demo-ai-gateway-filters.sh` generates the same configuration story
with plain kubectl: it creates the fixture resources in one namespace —
secrets, the routing-overlay ConfigMap (digest computed with the same
formula), the NeMo caller identity and CA, the mocked backends — applies
the four Proxies, waits for readiness, prints each rendered `config.yaml`
from the ConfigMap the controller published, and exercises every route
against its mocked upstream with the same request proofs
(`DEMO_SKIP_REQUESTS=1` stops after the configuration). It exists to demo
a scenario, not to replace the spec.

The demo is a guided walkthrough: it offers to create a kind cluster of its
own (or reuse an existing one, or ride the current kubectl context), pauses
between stages to explain what is happening, prompts for the fields a
presenter might tune — cluster and namespace names, component images, the
readiness wait, whether to run the traffic pass — each with a default
accepted by just pressing Enter, and offers at the end to tidy up, deleting
the cluster only when this run created it. `DEMO_CLEANUP=always|never`
decides the tidy-up without asking, `DEMO_ASSUME_TTY=1` keeps the prompts
alive on piped stdin, and without a terminal every prompt and pause takes
its default silently.

A cluster the demo creates pulls the pinned fixture images from their
registries as the pods start, and the demo deliberately does **not**
`kind load` them first. Loading an archive saved from a digest reference
through `kind load image-archive` leaves unnamed alias image records (repo
`import-<date>`, no tag) that poison pod creation on the containerd 2.3.4
kind v0.33 nodes: every fixture pod sticks in `CreateContainerError` with
"failed to check if this is a checkpoint image" because the checkpoint
check resolves the image through the alias, which the CRI image service
cannot serve — and removing the aliases does not recover the node. This
was observed live: the pre-loaded fixtures failed exactly this way, while
a second new cluster left untouched served the whole demo from registry
pulls. Tag-based loads (and the explicit digest-name aliasing in
`test/README.md`'s recipes) behave; use them up-front and demo against an
existing cluster when offline.
