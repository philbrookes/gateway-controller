#!/usr/bin/env bash
# Demo: generate the AI Gateway Controller's Praxis configuration through
# the Core API (issue #94).
#
# This script deploys the four AI Gateway filter-chain fixtures — the pre-auth
# "bbr" chain, the shared post-auth "ipp" chain with Anthropic translation,
# the ExternalModel chain with its routing overlay and provider credentials,
# and the NeMo guardrail chain with the caller token and service CA — as real
# Proxy resources in one namespace, waits until every proxy reports Ready
# (a fresh Praxis pod loaded the generated config and completed filter
# initialization), then prints each generated config.yaml the controller
# published.
#
# The fixtures are transcriptions of opendatahub-io/ai-gateway-controller at
# revision b7e45abfdda77f768bc65453190bd4e5830435f5; see
# test/e2e/proxy_ai_gateway_chains_test.go for the spec that asserts them.
#
# Requires: kubectl against a cluster with the gateway-controller manager
# deployed (make kind-up), python3, openssl. Set PRAXIS_AI_IMAGE to run a
# different AI-build Praxis than the pinned digest.

set -euo pipefail

NS="${DEMO_NAMESPACE:-praxis-aigw-demo}"
IMAGE="${PRAXIS_AI_IMAGE:-ghcr.io/praxis-proxy/ai@sha256:4b3083540584114588a792e2d5024d560eb54b9579ac700ee46eebb457be682e}"
WAIT_TIMEOUT="${DEMO_WAIT_TIMEOUT:-240s}"
PROXIES=(pre-auth post-auth external-model guardrails)

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

echo "Namespace: $NS"
echo "Runtime image: $IMAGE"

if kubectl get namespace "$NS" >/dev/null 2>&1; then
    echo "Deleting existing namespace $NS ..."
    kubectl delete namespace "$NS" --wait=true
fi
kubectl create namespace "$NS"

# ---------------------------------------------------------------------------
# Fixture dependencies: provider credentials, routing overlay, caller
# identity, and the NeMo service CA.
# ---------------------------------------------------------------------------

kubectl -n "$NS" create secret generic openai-example-credentials \
    --from-literal=token=sk-openai-fixture-token
kubectl -n "$NS" create secret generic anthropic-example-credentials \
    --from-literal=api-key=sk-ant-fixture-key

# The routing-overlay document: the envelope intelligent_route verifies at
# snapshot initialization — schema_version, a content-addressed revision
# whose value must be the SHA-256 of the canonical (sorted-key, compact)
# JSON of the overlay's candidates/local_site/network, scope, provenance,
# and the overlay itself.
overlay_file="$workdir/routing-overlay.json"
python3 - "$NS" "$overlay_file" <<'PY'
import hashlib
import json
import sys

namespace, out_path = sys.argv[1], sys.argv[2]

overlay = {
    "candidates": [
        {
            "cluster": "external-model",
            "credential": {
                "strategy": "bearer_token",
                "secretRef": {
                    "name": "openai-example-credentials",
                    "namespace": namespace,
                    "key": "token",
                },
            },
            "api_format": "openai-chat",
            "path": "/v1/chat/completions",
            "target_model": "openai-example-model",
            "fresh": True,
            "kind": "inference_model",
            "name": "openai-example-model",
            "site": "example-site",
            "stable_id": "openai-example-model/provider-openai-example",
        },
        {
            "cluster": "external-model",
            "credential": {
                "strategy": "apikey",
                "secretRef": {
                    "name": "anthropic-example-credentials",
                    "namespace": namespace,
                    "key": "api-key",
                },
            },
            "api_format": "messages",
            "path": "/v1/messages",
            "target_model": "anthropic-example-model",
            "fresh": True,
            "kind": "inference_model",
            "name": "anthropic-example-model",
            "site": "example-site",
            "stable_id": "anthropic-example-model/provider-anthropic-example",
        },
    ],
    "local_site": "example-site",
    "network": "example-network",
}

digest_input = {key: overlay[key] for key in ("candidates", "local_site", "network")
                if key in overlay}
canonical = json.dumps(digest_input, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
digest = hashlib.sha256(canonical.encode()).hexdigest()

envelope = {
    "schema_version": "1.0.0",
    "revision": {"kind": "content_addressed", "algorithm": "sha256", "value": digest},
    "content_digest": {"algorithm": "sha256", "value": digest},
    "scope": {
        "network": "example-network",
        "gateway": "example-gateway",
        "namespace": namespace,
        "local_site": "example-site",
    },
    "provenance": {
        "producer": "gateway-controller-demo",
        "producer_version": "fixture",
        "source_name": "example-network",
        "source_uid": "fixture-source-uid",
        "source_generation": 1,
        "rendered_at": "2026-12-10T08:00:00Z",
    },
    "overlay": overlay,
}

with open(out_path, "w") as handle:
    json.dump(envelope, handle, separators=(",", ":"))
    handle.write("\n")

print(f"routing-overlay semantic digest: {digest}")
PY

kubectl -n "$NS" create configmap routing-overlay \
    --from-file=routing-overlay.json="$overlay_file"

# A real certificate: the runtime parses the CA bundle at ai_guardrails
# initialization and exits on an unparsable bundle.
openssl req -x509 -newkey rsa:2048 -nodes -days 1 \
    -keyout "$workdir/ca.key" -out "$workdir/ca.crt" \
    -subj "/CN=praxis-aigw-demo-ca" >/dev/null 2>&1
kubectl -n "$NS" create configmap nemo-service-ca \
    --from-file=service-ca.crt="$workdir/ca.crt"

# ---------------------------------------------------------------------------
# The four Proxies — the same chains the e2e fixtures assert, with __NS__ and
# __IMAGE__ substituted below.
# ---------------------------------------------------------------------------

manifest="$workdir/proxies.yaml"
final_manifest="$workdir/proxies-final.yaml"
cat >"$manifest" <<'YAML'
# The guardrail caller identity and the in-cluster NeMo Service the
# ai_guardrails provider points at (filter initialization does not dial it).
apiVersion: v1
kind: ServiceAccount
metadata:
  name: nemo-caller
---
apiVersion: v1
kind: Service
metadata:
  name: nemo-guardrails
spec:
  ports:
    - name: https
      port: 8443
      protocol: TCP
---
# Fixture 1: the pre-auth "bbr" chain — strip the caller-supplied routing
# header, promote the JSON body "model" into it, resolve the model provider.
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: pre-auth
spec:
  image: __IMAGE__
  replicas: 1
  listeners:
    - name: http
      port: 18080
      filterChains: ["bbr"]
  filterChains:
    - name: bbr
      filters:
        - name: strip-incoming-model-header
          inlineFilter:
            type: headers
            config:
              request_remove: ["X-Gateway-Model-Name"]
        - name: extract-body-model
          inlineFilter:
            type: json_body
            config:
              request_extract:
                - pointer: /model
                  header: X-Gateway-Model-Name
              on_invalid: continue
        - name: resolve-model-provider
          inlineFilter:
            type: llmisvc_model_provider_resolver
            config:
              header: X-Gateway-Model-Name
---
# Fixture 2: the shared post-auth "ipp" chain with Anthropic translation —
# the MaaS header guard with its management-path exemptions, usage reporting,
# the Messages-to-chat translation pair with their request gates, and the
# key/path cleanup.
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: post-auth
spec:
  image: __IMAGE__
  replicas: 1
  listeners:
    - name: http
      port: 18080
      filterChains: ["ipp"]
  filterChains:
    - name: ipp
      filters:
        - name: maas-headers-guard
          inlineFilter:
            type: headers
            config:
              request_remove:
                - authorization
                - x-api-key
                - x-origin-cluster
                - x-maas-username
                - x-maas-username-oc
                - x-maas-username-token
                - x-maas-group
                - x-maas-group-oc
                - x-maas-group-token
                - x-maas-keyname
                - x-maas-key-id
                - x-maas-subscription
                - x-maas-subscription-rate-limit-id
                - x-maas-cost-center
                - x-maas-organization-id
                - x-maas-identity
                - x-maas-admin-scope
                - x-maas-tenant
                - x-maas-invocation-mode
                - x-maas-policy-revision
                - x-maas-responses-owner
                - x-maas-return-all-models
                - x-maas-model
          conditions:
            - unless:
                pathPrefix: /maas-api/v1
            - unless:
                pathPrefix: /maas-api/health
            - unless:
                pathPrefix: /v1/models
            - unless:
                pathPrefix: /v1/subscriptions
            - unless:
                pathPrefix: /v1/api-keys
            - unless:
                path: /v1/me
        - name: request-id
          inlineFilter:
            type: request_id
        - name: stream-usage
          inlineFilter:
            type: stream_usage_inject
            config:
              max_body_bytes: 10485760
        - name: anthropic-messages-request
          inlineFilter:
            type: anthropic_messages_request
            config:
              on_invalid: reject
          conditions:
            - when:
                path: /v1/messages
        - name: anthropic-messages-to-chat
          inlineFilter:
            type: anthropic_messages_to_chat_completions
            config:
              max_body_bytes: 1048576
          conditions:
            - when:
                path: /v1/messages
        - name: anthropic-messages-to-chat-stream
          inlineFilter:
            type: anthropic_messages_to_chat_completions_stream
            config:
              max_partial_event_bytes: 10485760
              max_tool_blocks: 10000
          conditions:
            - when:
                path: /v1/messages
          responseConditions:
            - when:
                headers:
                  content-type: text/event-stream
        - name: strip-messages-api-key
          inlineFilter:
            type: headers
            config:
              request_remove: ["x-api-key"]
          conditions:
            - when:
                path: /v1/messages
        - name: rewrite-messages-path
          inlineFilter:
            type: path_rewrite
            config:
              replace:
                pattern: "^/v1/messages$"
                replacement: /v1/chat/completions
          conditions:
            - when:
                path: /v1/messages
---
# Fixture 3: the ExternalModel "post-auth" chain — strip caller credentials,
# route from the mounted routing overlay, report usage, translate chat
# completions to the Anthropic Messages API, and inject the selected
# provider's credential from its mounted Secret file.
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: external-model
spec:
  image: __IMAGE__
  replicas: 1
  listeners:
    - name: http
      port: 18080
      filterChains: ["post-auth"]
  filterChains:
    - name: post-auth
      filters:
        - name: maas-headers-guard
          inlineFilter:
            type: headers
            config:
              request_remove:
                - authorization
                - x-api-key
                - x-origin-cluster
                - x-maas-username
                - x-maas-username-oc
                - x-maas-username-token
                - x-maas-group
                - x-maas-group-oc
                - x-maas-group-token
                - x-maas-keyname
                - x-maas-key-id
                - x-maas-subscription
                - x-maas-subscription-rate-limit-id
                - x-maas-cost-center
                - x-maas-organization-id
                - x-maas-identity
                - x-maas-admin-scope
                - x-maas-tenant
                - x-maas-invocation-mode
                - x-maas-policy-revision
                - x-maas-responses-owner
                - x-maas-return-all-models
                - x-maas-model
        - name: intelligent-route
          inlineFilter:
            type: intelligent_route
            config:
              overlay_file: "praxis://files/routing-overlay"
              model_header: X-Gateway-Model-Name
              provider_hop_clusters: ["external-model"]
              reload:
                enabled: true
                debounce_ms: 500
            files:
              - name: routing-overlay
                configMapRef:
                  name: routing-overlay
                  key: routing-overlay.json
        - name: stream-usage
          inlineFilter:
            type: stream_usage_inject
            config:
              max_body_bytes: 10485760
        - name: chat-to-anthropic-stream
          inlineFilter:
            type: openai_chat_completions_to_anthropic_stream
            config:
              max_partial_event_bytes: 1048576
              max_tool_blocks: 256
        - name: chat-to-anthropic
          inlineFilter:
            type: openai_chat_completions_to_anthropic
            config:
              max_request_body_bytes: 10485760
              max_response_body_bytes: 1048576
        - name: inject-provider-credentials
          inlineFilter:
            type: credential_inject
            config:
              credentials:
                - name: openai-example-credentials
                  namespace: __NS__
                  key: token
                  strategy: bearer_token
                  file: "praxis://files/openai-example-credentials"
                - name: anthropic-example-credentials
                  namespace: __NS__
                  key: api-key
                  strategy: apikey
                  header: x-api-key
                  file: "praxis://files/anthropic-example-credentials"
            files:
              - name: openai-example-credentials
                secretRef:
                  name: openai-example-credentials
                  key: token
              - name: anthropic-example-credentials
                secretRef:
                  name: anthropic-example-credentials
                  key: api-key
---
# Fixture 4: the NeMo guardrail chain — the ai_guardrails request and
# response checks, reading the caller's projected service-account token and
# the service CA from their mounts. The proxy-mode adaptations of the
# reference configuration (no selection-header conditions, no trailing
# selector-strip filter) are documented in the e2e test file.
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: guardrails
spec:
  image: __IMAGE__
  replicas: 1
  serviceAccountName: nemo-caller
  serviceAccountTokens:
    - name: nemo
  insecureOptions:
    allowPrivateUpstreams: true
  listeners:
    - name: http
      port: 18080
      filterChains: ["guardrails"]
  filterChains:
    - name: guardrails
      filters:
        - name: maas-headers-guard
          inlineFilter:
            type: headers
            config:
              request_remove:
                - authorization
                - x-api-key
                - x-origin-cluster
                - x-maas-username
                - x-maas-username-oc
                - x-maas-username-token
                - x-maas-group
                - x-maas-group-oc
                - x-maas-group-token
                - x-maas-keyname
                - x-maas-key-id
                - x-maas-subscription
                - x-maas-subscription-rate-limit-id
                - x-maas-cost-center
                - x-maas-organization-id
                - x-maas-identity
                - x-maas-admin-scope
                - x-maas-tenant
                - x-maas-invocation-mode
                - x-maas-policy-revision
                - x-maas-responses-owner
                - x-maas-return-all-models
                - x-maas-model
        - name: request-id
          inlineFilter:
            type: request_id
        - name: nemo-input-check
          inlineFilter:
            type: ai_guardrails
            config:
              provider:
                type: nemo
                endpoint: "https://nemo-guardrails.__NS__.svc:8443/v1/checks"
                guardrails:
                  config_ids: ["example-guardrail-config"]
                token_file: /var/run/praxis/service-account-tokens/nemo/token
                tls:
                  ca_file: "praxis://files/nemo-service-ca"
                timeout_ms: 1000
              phase:
                request: true
                response: false
            files:
              - name: nemo-service-ca
                configMapRef:
                  name: nemo-service-ca
                  key: service-ca.crt
        - name: nemo-output-check
          inlineFilter:
            type: ai_guardrails
            config:
              provider:
                type: nemo
                endpoint: "https://nemo-guardrails.__NS__.svc:8443/v1/checks"
                guardrails:
                  config_ids: ["example-guardrail-config"]
                token_file: /var/run/praxis/service-account-tokens/nemo/token
                tls:
                  ca_file: "praxis://files/nemo-service-ca"
                timeout_ms: 1000
              phase:
                request: false
                response: true
            files:
              - name: nemo-service-ca
                configMapRef:
                  name: nemo-service-ca
                  key: service-ca.crt
        - name: stream-usage
          inlineFilter:
            type: stream_usage_inject
            config:
              max_body_bytes: 10485760
YAML

sed -e "s/__NS__/$NS/g" -e "s|__IMAGE__|$IMAGE|g" "$manifest" > "$final_manifest"

kubectl apply -n "$NS" -f "$final_manifest"

echo
echo "Waiting up to $WAIT_TIMEOUT for every proxy to load its config and report Ready ..."
if ! kubectl -n "$NS" wait --for=condition=Ready \
    proxy/pre-auth proxy/post-auth proxy/external-model proxy/guardrails \
    --timeout="$WAIT_TIMEOUT"; then
    echo "Not every proxy became Ready. Diagnostics:" >&2
    kubectl -n "$NS" get proxies -o wide >&2
    kubectl -n "$NS" get pods >&2
    kubectl -n "$NS" get events --sort-by=.lastTimestamp | tail -20 >&2
    exit 1
fi

echo
kubectl -n "$NS" get proxies -o wide

# ---------------------------------------------------------------------------
# The payoff: the generated configuration itself.
# ---------------------------------------------------------------------------

configmap_for() {
    local proxy="$1" name
    for name in $(kubectl -n "$NS" get deployment "$proxy" \
        -o jsonpath='{.spec.template.spec.volumes[*].configMap.name}'); do
        case "$name" in
            "$proxy"-config*)
                echo "$name"
                return 0
                ;;
        esac
    done
    echo "no generated config ConfigMap found for Proxy $proxy" >&2
    return 1
}

for proxy in "${PROXIES[@]}"; do
    echo
    echo "=================== generated config for $proxy ==================="
    configmap="$(configmap_for "$proxy")"
    kubectl -n "$NS" get configmap "$configmap" -o jsonpath='{.data.config\.yaml}'
    echo
done

echo
echo "Done. The four proxies are serving in namespace $NS."
echo "Clean up with: kubectl delete namespace $NS"
