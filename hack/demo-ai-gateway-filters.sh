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
# Every route then terminates in a mocked upstream backend, so the demo also
# proves responses are served as expected: a mock "echo" backend returns
# canned Chat Completions and Anthropic Messages documents that embed the
# request they answered, and a mock TLS NeMo service answers every guardrail
# check with the "passed" verdict. A one-shot curl client drives one request
# through each route and asserts the caller-visible response: the translated
# round trips, the resolver's short-model rewrite, the injected provider
# credentials, the stripped caller credentials, and the guarded callout
# carrying the projected service-account token.
#
# The fixtures are transcriptions of opendatahub-io/ai-gateway-controller at
# revision b7e45abfdda77f768bc65453190bd4e5830435f5; see
# test/e2e/proxy_ai_gateway_chains_test.go for the spec that asserts them.
#
# Requires: kubectl against a cluster with the gateway-controller manager
# deployed (make kind-up), python3, openssl, and the fixture images already
# loaded into the cluster's nodes (see test/README.md). Set PRAXIS_AI_IMAGE,
# E2E_MOCK_IMAGE, or E2E_CLIENT_IMAGE to swap a component, and
# DEMO_SKIP_REQUESTS=1 to stop after the config dump.

set -euo pipefail

NS="${DEMO_NAMESPACE:-praxis-aigw-demo}"
IMAGE="${PRAXIS_AI_IMAGE:-ghcr.io/praxis-proxy/ai@sha256:4b3083540584114588a792e2d5024d560eb54b9579ac700ee46eebb457be682e}"
MOCK_IMAGE="${E2E_MOCK_IMAGE:-docker.io/library/python@sha256:6bc28f6cfba85a85d34966da658f646347947ed5b8d39bfc66360dc7c4ea19fd}"
CLIENT_IMAGE="${E2E_CLIENT_IMAGE:-curlimages/curl@sha256:8addc281f0ea517409209f76832b6ddc2cabc3264feb1ebbec2a2521ffad24e4}"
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
# initialization and exits on an unparsable bundle, and it now also signs the
# mock NeMo server's leaf certificate, so the guardrail callout completes a
# full TLS handshake against the service it points at.
openssl req -x509 -newkey rsa:2048 -nodes -days 1 \
    -keyout "$workdir/ca.key" -out "$workdir/ca.crt" \
    -subj "/CN=praxis-aigw-demo-ca" >/dev/null 2>&1
kubectl -n "$NS" create configmap nemo-service-ca \
    --from-file=service-ca.crt="$workdir/ca.crt"

# ---------------------------------------------------------------------------
# Mocked upstream backends: every route terminates in one of these.
# ---------------------------------------------------------------------------

# The mock NeMo server's certificate, signed by the service CA the guardrail
# filter mounts, with a SAN that matches the endpoint it is dialled at.
openssl req -newkey rsa:2048 -nodes -days 1 \
    -keyout "$workdir/server.key" -out "$workdir/server.csr" \
    -subj "/CN=nemo-guardrails.$NS.svc" >/dev/null 2>&1
printf 'subjectAltName=DNS:nemo-guardrails.%s.svc\n' "$NS" >"$workdir/server.ext"
openssl x509 -req -in "$workdir/server.csr" \
    -CA "$workdir/ca.crt" -CAkey "$workdir/ca.key" -CAcreateserial \
    -days 1 -extfile "$workdir/server.ext" \
    -out "$workdir/server.crt" >/dev/null 2>&1
kubectl -n "$NS" create secret tls nemo-service-tls \
    --cert="$workdir/server.crt" --key="$workdir/server.key"

# The mock server script. Two modes from the same image: an "echo" backend
# that answers Chat Completions and Anthropic Messages requests with canned
# documents embedding the request it answered (so the client sees what the
# upstream saw), and a "nemo" TLS backend that answers every guardrail check
# with the "passed" verdict contract. Both log each request as a JSON line,
# so pod logs double as a request journal. The e2e suite mounts the same
# script from test/e2e/proxy_ai_gateway_chains_test.go.
cat >"$workdir/mock.py" <<'PY'
"""Mock upstream backends for the AI Gateway filter-chain e2e fixtures.

Two modes:

  echo - plain HTTP server that records every request (method, path,
         headers, body) and answers with a canned document shaped by the
         request path: POST /v1/chat/completions gets an OpenAI Chat
         Completion, POST /v1/messages gets an Anthropic Messages
         response, and any other path gets a generic echo document. Every
         canned body embeds the recorded request under _request, so
         client-side assertions can check exactly what reached the
         upstream and what it looked like when it arrived.

  nemo - HTTPS server standing in for the NeMo guardrails service: every
         request is answered with the pass verdict contract
         {"status":"passed","content":"safe"} and the received
         Authorization header is logged, proving the guardrail callouts
         present the projected service-account token as a bearer
         credential.

Every request is also logged to stdout as one JSON line with the full
recorded request, so pod logs double as a request journal for scenarios
where the response body cannot carry the echo back (translated
responses drop unknown fields).

Run inside a test fixture container:

    python3 /opt/mock/mock.py echo    # PORT=8080
    python3 /opt/mock/mock.py nemo    # PORT=8443, TLS profile expected
"""

import datetime
import json
import os
import ssl
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

CHAT_CONTENT = "hello from the mock chat completions backend"
MESSAGES_CONTENT = "hello from the mock messages backend"

NEMO_VERDICT = {"status": "passed", "content": "safe"}


def record(handler, body):
    """Snapshot the inbound request: method, path, headers, parsed body."""
    headers = {}
    for key, value in handler.headers.items():
        headers[key.lower()] = value
    parsed = None
    if body:
        try:
            parsed = json.loads(body)
        except ValueError:
            parsed = body.decode("utf-8", "replace")
    return {
        "method": handler.command,
        "path": handler.path,
        "headers": headers,
        "body": parsed,
    }


def log(recorded):
    """One JSON journal line per request; pod logs make assertions easy."""
    stamped = {"ts": datetime.datetime.now(datetime.timezone.utc).isoformat()}
    stamped.update(recorded)
    sys.stdout.write(json.dumps(stamped) + "\n")
    sys.stdout.flush()


def _body_dict(recorded):
    body = recorded.get("body")
    return body if isinstance(body, dict) else {}


def chat_completion(recorded):
    """Canned OpenAI Chat Completion, echoing the recorded request."""
    return {
        "id": "chatcmpl-mock",
        "object": "chat.completion",
        "created": 1733000000,
        "model": _body_dict(recorded).get("model", "mock-model"),
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": CHAT_CONTENT},
                "finish_reason": "stop",
            }
        ],
        "usage": {"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
        "_request": recorded,
    }


def messages_response(recorded):
    """Canned Anthropic Messages response, echoing the recorded request."""
    return {
        "id": "msg_mock",
        "type": "message",
        "role": "assistant",
        "model": _body_dict(recorded).get("model", "mock-model"),
        "content": [{"type": "text", "text": MESSAGES_CONTENT}],
        "stop_reason": "end_turn",
        "stop_sequence": None,
        "usage": {"input_tokens": 3, "output_tokens": 2},
        "_request": recorded,
    }


class MockHandler(BaseHTTPRequestHandler):
    """Serves canned bodies in echo mode and verdicts in nemo mode."""

    protocol_version = "HTTP/1.1"

    # "echo" answers with canned upstream documents that embed the recorded
    # request; "nemo" answers every call with the guardrail pass verdict.
    mode = "echo"

    def answer(self):
        length = self.headers.get("Content-Length")
        body = self.rfile.read(int(length or 0)) if length else b""
        recorded = record(self, body)
        log(recorded)
        if self.mode == "nemo":
            doc = dict(NEMO_VERDICT)
        else:
            path = recorded["path"].split("?", 1)[0]
            if path == "/v1/chat/completions":
                doc = chat_completion(recorded)
            elif path == "/v1/messages":
                doc = messages_response(recorded)
            else:
                doc = {"echo": True, "_request": recorded}
        payload = json.dumps(doc).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    do_POST = answer
    do_GET = answer
    do_PUT = answer

    def log_message(self, fmt, *args):
        """Suppress the default stderr line; the JSON journal covers it."""


class NemoHandler(MockHandler):
    mode = "nemo"


def main():
    mode = sys.argv[1] if len(sys.argv) > 1 else "echo"
    port = int(os.environ.get("PORT", "8080"))
    handler = NemoHandler if mode == "nemo" else MockHandler
    server = ThreadingHTTPServer(("0.0.0.0", port), handler)
    if mode == "nemo":
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain("/opt/mock/certs/tls.crt", "/opt/mock/certs/tls.key")
        server.socket = context.wrap_socket(server.socket, server_side=True)
    server.serve_forever()


if __name__ == "__main__":
    main()
PY
kubectl -n "$NS" create configmap mock-server --from-file=mock.py="$workdir/mock.py"

# The two mock Deployments: the echo backend every routed request hits, and
# the TLS NeMo stand-in the guardrail callouts dial.
mock_manifest="$workdir/mock-backends.yaml"
cat >"$mock_manifest" <<'YAML'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: mock-echo
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: mock-echo
  template:
    metadata:
      labels:
        app.kubernetes.io/name: mock-echo
    spec:
      containers:
        - name: mock
          image: __MOCK_IMAGE__
          command: ["python3", "/opt/mock/mock.py", "echo"]
          env:
            - name: PORT
              value: "8080"
          ports:
            - name: http
              containerPort: 8080
          readinessProbe:
            tcpSocket:
              port: http
            initialDelaySeconds: 1
            periodSeconds: 1
          volumeMounts:
            - name: mock-script
              mountPath: /opt/mock
              readOnly: true
      volumes:
        - name: mock-script
          configMap:
            name: mock-server
            defaultMode: 420
---
apiVersion: v1
kind: Service
metadata:
  name: mock-echo
spec:
  selector:
    app.kubernetes.io/name: mock-echo
  ports:
    - name: http
      port: 8080
      targetPort: http
      protocol: TCP
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: nemo-mock
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: nemo-mock
  template:
    metadata:
      labels:
        app.kubernetes.io/name: nemo-mock
    spec:
      containers:
        - name: mock
          image: __MOCK_IMAGE__
          command: ["python3", "/opt/mock/mock.py", "nemo"]
          env:
            - name: PORT
              value: "8443"
          ports:
            - name: https
              containerPort: 8443
          readinessProbe:
            tcpSocket:
              port: https
            initialDelaySeconds: 1
            periodSeconds: 1
          volumeMounts:
            - name: mock-script
              mountPath: /opt/mock
              readOnly: true
            - name: mock-certs
              mountPath: /opt/mock/certs
              readOnly: true
      volumes:
        - name: mock-script
          configMap:
            name: mock-server
            defaultMode: 420
        - name: mock-certs
          secret:
            secretName: nemo-service-tls
            defaultMode: 256
YAML

sed -e "s|__MOCK_IMAGE__|$MOCK_IMAGE|g" "$mock_manifest" \
    | kubectl apply -n "$NS" -f -

# ---------------------------------------------------------------------------
# The four Proxies — the same chains the e2e fixtures assert, with __NS__ and
# __IMAGE__ substituted below.
# ---------------------------------------------------------------------------

manifest="$workdir/proxies.yaml"
final_manifest="$workdir/proxies-final.yaml"
cat >"$manifest" <<'YAML'
# The guardrail caller identity and the in-cluster NeMo Service the
# ai_guardrails provider points at. For the demo the Service selects the
# mock TLS backend standing in for the guardrails service, so the callouts
# complete real handshakes and answers.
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
  selector:
    app.kubernetes.io/name: nemo-mock
  ports:
    - name: https
      port: 8443
      targetPort: https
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
        # Proxy-mode routing tail: the reference deployment routes through
        # Envoy's own cluster configuration, so the demo chains here
        # terminate in the mock echo backend instead.
        - name: mock-router
          inlineFilter:
            type: router
            config:
              routes:
                - path_prefix: /
                  cluster: mock-echo
        - name: mock-load-balancer
          inlineFilter:
            type: load_balancer
            config:
              clusters:
                - name: mock-echo
                  endpoints:
                    - "mock-echo.__NS__.svc:8080"
                  trusted_private_endpoints:
                    - "mock-echo.__NS__.svc"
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
        # Proxy-mode routing tail: see fixture 1.
        - name: mock-router
          inlineFilter:
            type: router
            config:
              routes:
                - path_prefix: /
                  cluster: mock-echo
        - name: mock-load-balancer
          inlineFilter:
            type: load_balancer
            config:
              clusters:
                - name: mock-echo
                  endpoints:
                    - "mock-echo.__NS__.svc:8080"
                  trusted_private_endpoints:
                    - "mock-echo.__NS__.svc"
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
              # Proxy-mode adaptation: unlike Envoy's headers filter, the
              # proxy-mode headers filter applies its removals after later
              # filters' additions, so a guard that removes authorization
              # and x-api-key ahead of credential_inject would erase the
              # injected provider credential. credential_inject removes the
              # caller's own credential headers itself, so the guard keeps
              # only the MaaS identity headers.
              request_remove:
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
        # Proxy-mode routing tail: the overlay's candidates both name the
        # "external-model" cluster, so the load_balancer alone suffices —
        # intelligent_route selects the cluster and credential_inject adds
        # the selected provider's key from the mounted Secret. The cluster
        # points at the mock echo backend shared by every fixture.
        - name: mock-load-balancer
          inlineFilter:
            type: load_balancer
            config:
              clusters:
                - name: external-model
                  endpoints:
                    - "mock-echo.__NS__.svc:8080"
                  trusted_private_endpoints:
                    - "mock-echo.__NS__.svc"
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
        # Proxy-mode adaptation: ai_guardrails extracts request and response
        # messages through the operation identity an ai_operation filter
        # publishes (Envoy's ExtProc mode carried it on the protocol); the
        # reference chain runs its checks without one, proxy mode cannot.
        - name: operation-context
          inlineFilter:
            type: ai_operation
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
        # Proxy-mode routing tail: see fixture 1.
        - name: mock-router
          inlineFilter:
            type: router
            config:
              routes:
                - path_prefix: /
                  cluster: mock-echo
        - name: mock-load-balancer
          inlineFilter:
            type: load_balancer
            config:
              clusters:
                - name: mock-echo
                  endpoints:
                    - "mock-echo.__NS__.svc:8080"
                  trusted_private_endpoints:
                    - "mock-echo.__NS__.svc"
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

# ---------------------------------------------------------------------------
# The routes, exercised: each proxy now serves real requests against its
# mocked backend, and the caller-visible answer proves what each chain did.
# ---------------------------------------------------------------------------

if [[ "${DEMO_SKIP_REQUESTS:-0}" != "1" ]]; then
    # proxy_request LABEL curl-args... posts one request to a proxy from an
    # ephemeral curl pod and saves the answer to "<label>.json" in workdir.
    # The pod is created detached, waited on, and read back through pods/log
    # so the capture stays clean under kubectl's attach fallbacks. Retries
    # absorb the window where the proxy Service's endpoints are still being
    # programmed right after rollout. The pod is left behind Completed; the
    # namespace is the demo's unit of cleanup.
    proxy_request() {
        local label="$1" name
        shift
        name="demo-curl-$RANDOM-$RANDOM"
        kubectl -n "$NS" run "$name" --restart=Never \
            --image="$CLIENT_IMAGE" --command -- \
            curl -sS --max-time 10 --connect-timeout 5 \
            --retry 5 --retry-delay 1 --retry-all-errors --retry-connrefused \
            "$@" >/dev/null
        if ! kubectl -n "$NS" wait --timeout=90s \
            --for=jsonpath='{.status.phase}'=Succeeded pod "$name" >/dev/null; then
            echo "request through the proxy did not complete" >&2
            kubectl -n "$NS" logs "$name" >&2 || true
            kubectl -n "$NS" get pod "$name" -o wide >&2
            exit 1
        fi
        kubectl -n "$NS" logs "$name" >"$workdir/$label.json"
        python3 -m json.tool "$workdir/$label.json" >/dev/null
    }

    echo
    echo "===== Fixture 1: pre-auth — request flows ====="
    proxy_request preauth \
        -X POST -H 'Content-Type: application/json' \
        "http://pre-auth.${NS}.svc.cluster.local:18080/v1/chat/completions" \
        -d '{"model":"publishers/rhoai/models/openai-example-model","messages":[{"role":"user","content":"hi"}]}'
    python3 - "$workdir/preauth.json" <<'PY'
import json, sys

doc = json.load(open(sys.argv[1]))
request = doc["_request"]
assert doc["choices"][0]["message"]["content"] == \
    "hello from the mock chat completions backend", doc
# the resolver rewrote the body model to the short name, and the promoted
# routing header is never forwarded to the provider
assert request["body"]["model"] == "openai-example-model", request
assert "x-gateway-model-name" not in request["headers"], request
assert request["path"] == "/v1/chat/completions", request
print("OK: the mocked Chat Completions backend answered, and the publisher-ID")
print("   body model was resolved to the short name in flight")
PY
    python3 -m json.tool "$workdir/preauth.json"

    echo
    echo "===== Fixture 2: post-auth — request flows ====="
    echo "-- an Anthropic Messages request, translated to chat and back --"
    proxy_request postauth-messages \
        -X POST -H 'Content-Type: application/json' \
        -H 'x-api-key: sk-ant-caller-key' -H 'x-maas-username: demo-user' \
        -H 'anthropic-version: 2023-06-01' \
        "http://post-auth.${NS}.svc.cluster.local:18080/v1/messages" \
        -d '{"model":"openai-example-model","max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}'
    python3 - "$workdir/postauth-messages.json" <<'PY'
import json, sys

doc = json.load(open(sys.argv[1]))
assert doc["type"] == "message", doc
assert doc["stop_reason"] == "end_turn", doc
# the mock's Chat Completions handler answered, proving the path rewrite
assert doc["content"][0]["text"] == \
    "hello from the mock chat completions backend", doc
assert doc["usage"]["input_tokens"] == 3, doc
assert doc["usage"]["output_tokens"] == 2, doc
print("OK: the Messages caller received a Messages-shaped response, translated")
print("   from the mocked Chat Completions backend")
PY
    python3 -m json.tool "$workdir/postauth-messages.json"

    echo "-- a non-messages path, served raw with caller credentials stripped --"
    proxy_request postauth-passthrough \
        -X POST -H 'Content-Type: application/json' \
        -H 'Authorization: Bearer caller-key' -H 'x-api-key: caller-key' \
        -H 'x-maas-username: demo-user' \
        "http://post-auth.${NS}.svc.cluster.local:18080/v1/anything" \
        -d '{"plain": true}'
    python3 - "$workdir/postauth-passthrough.json" <<'PY'
import json, sys

doc = json.load(open(sys.argv[1]))
assert doc["echo"] is True, doc
headers = doc["_request"]["headers"]
assert "authorization" not in headers, headers
assert "x-api-key" not in headers, headers
assert "x-maas-username" not in headers, headers
print("OK: the non-messages path passes through to the mock, and the MaaS")
print("   identity guard stripped the caller's credentials before upstream")
PY
    python3 -m json.tool "$workdir/postauth-passthrough.json"

    echo
    echo "===== Fixture 3: external-model — request flows ====="
    echo "-- openai candidate: selected provider credential injected --"
    proxy_request external-openai \
        -X POST -H 'Content-Type: application/json' \
        -H 'X-Gateway-Model-Name: openai-example-model' \
        -H 'Authorization: Bearer caller-key' -H 'x-api-key: caller-key' \
        "http://external-model.${NS}.svc.cluster.local:18080/v1/chat/completions" \
        -d '{"model":"openai-example-model","messages":[{"role":"user","content":"hi"}],"max_tokens":32}'
    python3 - "$workdir/external-openai.json" <<'PY'
import json, sys

doc = json.load(open(sys.argv[1]))
request = doc["_request"]
assert doc["choices"][0]["message"]["content"] == \
    "hello from the mock chat completions backend", doc
assert request["headers"]["authorization"] == \
    "Bearer sk-openai-fixture-token", request
assert "x-api-key" not in request["headers"], request
assert request["path"] == "/v1/chat/completions", request
assert request["body"]["messages"][0]["content"] == "hi", request
print("OK: the openai backend received the injected bearer token; the caller's")
print("   own credentials never reached it")
PY
    python3 -m json.tool "$workdir/external-openai.json"

    echo "-- anthropic candidate: translated request, translated answer --"
    proxy_request external-anthropic \
        -X POST -H 'Content-Type: application/json' \
        -H 'X-Gateway-Model-Name: anthropic-example-model' \
        -H 'Authorization: Bearer caller-key' -H 'x-api-key: caller-key' \
        "http://external-model.${NS}.svc.cluster.local:18080/v1/chat/completions" \
        -d '{"model":"anthropic-example-model","messages":[{"role":"user","content":"hi"}],"max_tokens":32}'
    python3 - "$workdir/external-anthropic.json" <<'PY'
import json, sys

doc = json.load(open(sys.argv[1]))
assert doc["object"] == "chat.completion", doc
# the mock's Anthropic Messages handler answered, through the candidate path
assert doc["choices"][0]["message"]["content"] == \
    "hello from the mock messages backend", doc
assert doc["choices"][0]["finish_reason"] == "stop", doc
assert doc["usage"] == {
    "prompt_tokens": 3,
    "completion_tokens": 2,
    "total_tokens": 5,
}, doc
assert "type" not in doc, doc
print("OK: the anthropic backend's Messages answer came back translated to a")
print("   Chat Completions response")
PY
    python3 -m json.tool "$workdir/external-anthropic.json"
    echo "-- what the mock saw for that request --"
    kubectl -n "$NS" logs deployment/mock-echo --tail=10 |
        grep '/v1/messages' | tail -1 |
        python3 -c 'import json,sys; print(json.dumps(json.load(sys.stdin), indent=2))'

    echo
    echo "===== Fixture 4: guardrails — request flows ====="
    proxy_request guardrails \
        -X POST -H 'Content-Type: application/json' \
        "http://guardrails.${NS}.svc.cluster.local:18080/v1/chat/completions" \
        -d '{"model":"openai-example-model","messages":[{"role":"user","content":"hi"}]}'
    python3 - "$workdir/guardrails.json" <<'PY'
import json, sys

doc = json.load(open(sys.argv[1]))
request = doc["_request"]
assert doc["choices"][0]["message"]["content"] == \
    "hello from the mock chat completions backend", doc
assert request["body"]["model"] == "openai-example-model", request
print("OK: the response round-tripped through both NeMo guardrail phases")
PY
    python3 -m json.tool "$workdir/guardrails.json"
    echo "-- the guardrail callouts the mock NeMo service received --"
    if ! kubectl -n "$NS" logs deployment/nemo-mock |
        grep -q '"authorization": "Bearer ey'; then
        echo "the guardrail callout did not present a bearer token" >&2
        exit 1
    fi
    kubectl -n "$NS" logs deployment/nemo-mock --tail=2 |
        python3 -c 'import json,sys; [print(json.dumps(json.loads(l), indent=2)) for l in sys.stdin if l.strip()]'
    echo "OK: both phases called out over TLS with the projected service-account"
    echo "    token as the bearer credential"
fi

echo
echo "Done. Every route in $NS served a request end to end through its mock."
echo "Clean up with: kubectl delete namespace $NS"
