/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// This scenario proves the Core API renders usable Praxis configuration for
// the filter chains the AI Gateway Controller deploys for its users
// (issue #94): https://github.com/praxis-proxy/gateway-controller/issues/94
//
// The fixtures reproduce, as Core API Proxy resources, the four chains the
// AI Gateway Controller renders at the pinned upstream revision
// b7e45abfdda77f768bc65453190bd4e5830435f5 — each fixture's builder cites its
// upstream file:
//
//   - the pre-auth "bbr" chain (opendatahub-io/ai-gateway-controller
//     config/manifests/praxis-extproc/base/config/configmap.yaml,
//     pre-extproc.yaml),
//   - the generated post-auth "ipp" chain with Anthropic translation
//     (pkg/tenant/extproc.go, sharedExtProcConfig with apiTranslation),
//   - the generated ExternalModel "post-auth" chain with routing-overlay and
//     credential files (pkg/tenant/extproc.go, extprocPostAuthConfig,
//     extprocCredentials, and pkg/envelope/envelope.go for the overlay
//     document),
//   - the generated NeMo guardrail filters with their caller-token and
//     service-CA file dependencies (pkg/tenant/nemocaller.go,
//     compileNemoExtproc/nemoFilterEntry, and pkg/tenant/nemoauth.go,
//     mountNemoAuth).
//
// The chains keep the upstream filter order, settings, and request/response
// conditions. Six adaptations are forced by proxy mode, where the deployed
// Praxis serves listeners itself instead of running as an Envoy ExtProc:
//
//   - The extproc "server" blocks (grpc/health/metrics addresses, metrics_auth,
//     serving TLS) are deployment facts of the ExtProc packaging that the
//     Core Proxy API does not render; the controller renders listeners
//     instead, and per-filter body bounds still carry their upstream values.
//   - Selection-header `conditions` on ai_guardrails (and the trailing
//     headers filter that strips those selectors) are omitted: proxy mode
//     classifies ai_guardrails as a security filter and refuses to start a
//     pipeline where it can be bypassed for non-matching requests. Everything
//     else about the reference form — the provider settings, both phases, and
//     the token/CA file dependencies — is preserved.
//   - openai_chat_completions_to_anthropic drops its api_translation_enabled
//     field: the pinned proxy-mode build rejects it as an unknown field, and
//     the filter's presence already enables translation. The surrounding body
//     bounds keep their upstream values.
//   - Every chain gains a routing tail — a router plus load_balancer pointing
//     at the mocked echo backend. The reference deployments route through
//     Envoy's own cluster configuration; a proxy-mode chain must carry its
//     route and upstream itself. The ExternalModel chain needs only the
//     load_balancer: intelligent_route already sets the routing context to
//     the "external-model" cluster both overlay candidates name.
//   - The ExternalModel chain's MaaS identity guard drops authorization and
//     x-api-key from its removal list. In the pinned proxy-mode build a
//     headers filter's request_remove entries apply as deferred removals at
//     upstream dispatch, clobbering headers a later filter set — a guard
//     removing those names ahead of credential_inject erases the injected
//     provider credential. credential_inject removes the caller's credential
//     headers itself, so the guard keeps only the MaaS identity headers and
//     the caller's credentials still never reach the upstream. The shared
//     post-auth and guardrail chains keep the full list: no filter re-adds
//     those headers, so the deferred removal is the intended strip.
//   - The guardrail chain gains an ai_operation filter ahead of its
//     ai_guardrails pair (upstream's own nemo-guardrails example documents
//     the ordering): proxy-mode ai_guardrails extracts request and response
//     messages through the operation identity ai_operation publishes, where
//     Envoy's ExtProc mode carried it on the protocol.
//
// Every route is then exercised against a mocked upstream: each spec deploys
// a mock echo backend (mockScript below, byte-identical to the script
// hack/demo-ai-gateway-filters.sh deploys) answering Chat Completions and
// Anthropic Messages requests with canned documents that embed the request
// it answered, and the guardrail fixture's NeMo Service selects a TLS mock
// answering every guardrail check with the pass verdict. Each spec sends a
// request through the proxy from an ephemeral curl pod and asserts the
// caller-visible answer, proving the chains not only initialize but serve:
// the resolver rewrites the body model, the Messages translation pair
// round-trips, each overlay candidate is selected with its provider
// credential injected and the caller's own credentials stripped, and both
// guardrail phases call out over TLS presenting the projected service-account
// token. Canned answers embed what the upstream saw (under "_request"), so
// the assertions cover both directions; where a translated answer drops the
// echo, the mock's pod log is the request journal instead.
//
// Out of scope (per the issue) remain: authentication against real providers
// — the fake credentials stop at the mock — rate limiting, guardrail
// enforcement beyond the pass path, hot reload, and credential rotation.
// Each fixture also asserts that a fresh Praxis pod loads the generated
// configuration, completes filter initialization, and becomes ready — plus
// explicit checks that every file reference resolves to a mounted file with
// the expected content, readable by the runtime user, because startup does
// not necessarily open every file a filter selects lazily.

const (
	// aiGatewayRevision is the AI Gateway Controller commit every fixture
	// below is transcribed from. It is recorded here so a later upstream
	// change can be diffed against the exact sources the fixtures pinned.
	aiGatewayRevision = "b7e45abfdda77f768bc65453190bd4e5830435f5"

	// praxisAIImageDigest is the pinned Praxis runtime carrying the AI
	// Gateway filter set (llmisvc_model_provider_resolver, json_body,
	// stream_usage_inject, the Anthropic translation filters,
	// intelligent_route, credential_inject, ai_guardrails). The suite's
	// default image (praxisImage()) is the core proxy build, which rejects
	// these filter types as unknown; these fixtures need the AI build.
	// Pinned by digest for the same reason DefaultImage is: this controller
	// renders native configuration, so the runtime must understand what this
	// controller's version emits. Bump the digest together with any fixture
	// change that needs a newer runtime.
	//
	// ghcr.io/praxis-proxy/ai v0.14.0, linux/amd64, source revision
	// 3afe6ebcfb193eec1b4a18c792e30fb4e5242b86; every fixture in this file
	// was validated against a live run of this image.
	praxisAIImageDigest = "ghcr.io/praxis-proxy/ai@sha256:4b3083540584114588a792e2d5024d560eb54b9579ac700ee46eebb457be682e"

	// aiGatewayMaxBodyBytes is the 10 MiB body bound the AI Gateway
	// Controller renders on its generated post-auth chains (maxBodyBytes,
	// from the ODH default of the Deployment-pairing annotations).
	aiGatewayMaxBodyBytes = int64(1048576 * 10)

	// mockImageDigest is the pinned Python 3.13 Alpine image the mocked
	// upstream backends run on (the mockScript below). Pinned by digest like
	// the runtime images so the fixtures never depend on a mutable tag, and
	// preloadable into the kind node by digest. E2E_MOCK_IMAGE overrides it
	// (the E2E_CLIENT_IMAGE convention), and make test-e2e sets it.
	mockImageDigest = "docker.io/library/python@sha256:6bc28f6cfba85a85d34966da658f646347947ed5b8d39bfc66360dc7c4ea19fd"

	// Canned answer texts the mock echo backend embeds in its responses. The
	// specs assert them exactly because only the corresponding handler (Chat
	// Completions or Anthropic Messages) emits them, so the text is also the
	// record of which upstream path actually served the request.
	mockChatContent     = "hello from the mock chat completions backend"
	mockMessagesContent = "hello from the mock messages backend"
)

// praxisAIImage returns the Praxis AI runtime image for these fixtures: the
// pinned digest unless PRAXIS_AI_IMAGE overrides it (the same override
// convention the suite's praxisImage() follows for PRAXIS_IMAGE).
func praxisAIImage() string {
	return cmp.Or(os.Getenv("PRAXIS_AI_IMAGE"), praxisAIImageDigest)
}

// mockImage returns the mocked-backend image for these fixtures: the pinned
// digest unless E2E_MOCK_IMAGE overrides it, mirroring how make test-e2e
// exports the default.
func mockImage() string {
	return cmp.Or(os.Getenv("E2E_MOCK_IMAGE"), mockImageDigest)
}

// mockScript is the mock server both backends run, embedded here
// byte-identical to the script hack/demo-ai-gateway-filters.sh deploys
// (extracted and diffed against the demo's heredoc; keep the two in
// sync or copy the demo's script back over). Its module docstring
// documents the two modes and the JSON journal contract.
const mockScript = `"""Mock upstream backends for the AI Gateway filter-chain e2e fixtures.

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
import socket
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


class DualStackHTTPServer(ThreadingHTTPServer):
    """Bind once, serve both families: an IPv6 socket with V6ONLY off
    answers on IPv6 pod addresses and IPv4-mapped clients alike, which
    the IPv6-primary e2e cluster requires (its kubelet probes target the
    pod's IPv6 address, never served by an IPv4 wildcard bind)."""

    address_family = socket.AF_INET6

    def server_bind(self):
        self.socket.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 0)
        super().server_bind()


def main():
    mode = sys.argv[1] if len(sys.argv) > 1 else "echo"
    port = int(os.environ.get("PORT", "8080"))
    handler = NemoHandler if mode == "nemo" else MockHandler
    server = DualStackHTTPServer(("::", port), handler)
    if mode == "nemo":
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain("/opt/mock/certs/tls.crt", "/opt/mock/certs/tls.key")
        server.socket = context.wrap_socket(server.socket, server_side=True)
    server.serve_forever()


if __name__ == "__main__":
    main()
`

// ---------------------------------------------------------------------------
// Mocked upstream backends
// ---------------------------------------------------------------------------

// mockPodLabels labels a mock backend's pods by its fixture name, so the
// Services select them and the specs can find the pod behind the journal.
func mockPodLabels(name string) map[string]string {
	return map[string]string{mockNameLabel: name}
}

// mockScriptConfigMap builds the ConfigMap every mock container mounts at
// /opt/mock: one file, the same script the demo deploys, byte-identical so
// the two deployments cannot drift apart.
func mockScriptConfigMap(namespace string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mockScriptConfigMapName, Namespace: namespace},
		Data:       map[string]string{mockScriptKey: mockScript},
	}
}

// echoCluster builds the load_balancer cluster entry that reaches the
// fixture namespace's echo backend under the given cluster name. The
// trusted_private_endpoints designation opts the cluster in to the RFC1918
// address the Service resolves to — the same allowance the reference
// configurations make for their in-cluster upstreams. Values are shaped as
// they decode from the published config ([]any), so the same map is the
// expected value for structural assertions.
func echoCluster(clusterName, namespace string) map[string]any {
	return map[string]any{
		"name":                      clusterName,
		"endpoints":                 []any{fmt.Sprintf("%s.%s.svc:%d", mockEchoName, namespace, mockEchoPort)},
		"trusted_private_endpoints": []any{fmt.Sprintf("%s.%s.svc", mockEchoName, namespace)},
	}
}

// mockRouter is the router half of the proxy-mode routing tail: one route
// selecting the mocked echo backend for every path. The reference
// deployments route through Envoy's own cluster configuration; a
// proxy-mode chain must carry its route and upstream itself.
func mockRouter() fixtureFilter {
	return fixtureFilter{name: "mock-router", filter: inlineFilter("router", map[string]any{
		"routes": []map[string]any{{"path_prefix": "/", "cluster": mockEchoName}},
	})}
}

// mockLoadBalancer is the load_balancer half of the proxy-mode routing
// tail, dialing the mocked echo backend.
func mockLoadBalancer(namespace string) fixtureFilter {
	return fixtureFilter{name: "mock-load-balancer", filter: inlineFilter("load_balancer", map[string]any{
		"clusters": []map[string]any{echoCluster(mockEchoName, namespace)},
	})}
}

// externalModelLoadBalancer closes the ExternalModel chain with only the
// load_balancer: intelligent_route already sets the routing context to the
// "external-model" cluster both overlay candidates name, so no router picks
// a route again. The cluster reaches the mocked echo backend too — the
// candidates differ in path, translation, and credential, not in
// destination.
func externalModelLoadBalancer(namespace string) fixtureFilter {
	return fixtureFilter{name: "mock-load-balancer", filter: inlineFilter("load_balancer", map[string]any{
		"clusters": []map[string]any{echoCluster("external-model", namespace)},
	})}
}

// mockEchoDeployment builds the echo backend Deployment: one replica running
// mockScript in echo mode behind a TCP readiness probe, with the script
// mounted read-only from the mock-server ConfigMap.
func mockEchoDeployment(namespace string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: mockEchoName, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: mockPodLabels(mockEchoName)},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: mockPodLabels(mockEchoName)},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "mock",
						Image:   mockImage(),
						Command: []string{"python3", "/opt/mock/mock.py", "echo"},
						Env:     []corev1.EnvVar{{Name: "PORT", Value: strconv.Itoa(mockEchoPort)}},
						Ports: []corev1.ContainerPort{{
							Name: "http", ContainerPort: int32(mockEchoPort),
						}},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{
								Port: intstr.FromString("http"),
							}},
							InitialDelaySeconds: 1,
							PeriodSeconds:       1,
						},
						VolumeMounts: []corev1.VolumeMount{{
							Name: "mock-script", MountPath: "/opt/mock", ReadOnly: true,
						}},
					}},
					Volumes: []corev1.Volume{{
						Name: "mock-script",
						VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: mockScriptConfigMapName},
							DefaultMode:          new(int32(0o644)),
						}},
					}},
				},
			},
		},
	}
}

// mockEchoService builds the Service the routing tails dial; the manifest
// endpoints are its DNS name.
func mockEchoService(namespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: mockEchoName, Namespace: namespace},
		Spec: corev1.ServiceSpec{
			Selector: mockPodLabels(mockEchoName),
			Ports: []corev1.ServicePort{{
				Name: "http", Port: int32(mockEchoPort),
				TargetPort: intstr.FromString("http"), Protocol: corev1.ProtocolTCP,
			}},
		},
	}
}

// nemoTLSSecret builds the serving certificate Secret the guardrails
// stand-in presents, typed the way the kubelet mounts TLS Secrets for pods.
func nemoTLSSecret(namespace string, certPEM, keyPEM []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: nemoServiceTLSSecret, Namespace: namespace},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       certPEM,
			corev1.TLSPrivateKeyKey: keyPEM,
		},
	}
}

// nemoMockDeployment builds the TLS guardrails stand-in: the same mock
// script in "nemo" mode, on HTTPS, with the script and the serving
// certificate mounted. The defaultMode on the Secret projection (0400)
// matches the demo deployment's read-only serving posture.
func nemoMockDeployment(namespace string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: nemoMockName, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: mockPodLabels(nemoMockName)},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: mockPodLabels(nemoMockName)},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "mock",
						Image:   mockImage(),
						Command: []string{"python3", "/opt/mock/mock.py", "nemo"},
						Env:     []corev1.EnvVar{{Name: "PORT", Value: strconv.Itoa(nemoMockPort)}},
						Ports: []corev1.ContainerPort{{
							Name: "https", ContainerPort: int32(nemoMockPort),
						}},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{
								Port: intstr.FromString("https"),
							}},
							InitialDelaySeconds: 1,
							PeriodSeconds:       1,
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "mock-script", MountPath: "/opt/mock", ReadOnly: true},
							{Name: "nemo-certs", MountPath: "/opt/mock/certs", ReadOnly: true},
						},
					}},
					Volumes: []corev1.Volume{
						{
							Name: "mock-script",
							VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{Name: mockScriptConfigMapName},
								DefaultMode:          new(int32(0o644)),
							}},
						},
						{
							Name: "nemo-certs",
							VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName:  nemoServiceTLSSecret,
								DefaultMode: new(int32(0o400)),
							}},
						},
					},
				},
			},
		},
	}
}

// nemoService builds the fixture's NeMo Service, selecting the guardrails
// stand-in's pods so the ai_guardrails callouts complete real handshakes and
// answers behind it.
func nemoService(namespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: nemoServiceName, Namespace: namespace},
		Spec: corev1.ServiceSpec{
			Selector: mockPodLabels(nemoMockName),
			Ports: []corev1.ServicePort{{
				Name: "https", Port: int32(nemoMockPort),
				TargetPort: intstr.FromString("https"), Protocol: corev1.ProtocolTCP,
			}},
		},
	}
}

// deployMockEcho deploys the echo backend every routed request ultimately
// hits: the script ConfigMap, the echo Deployment, and the Service the
// routing tails dial. Cleanup rides on the fixture namespace.
func deployMockEcho(ctx context.Context, namespace string) {
	GinkgoHelper()
	ExpectWithOffset(1, k8sClient.Create(ctx, mockScriptConfigMap(namespace))).To(Succeed())
	ExpectWithOffset(1, k8sClient.Create(ctx, mockEchoDeployment(namespace))).To(Succeed())
	ExpectWithOffset(1, k8sClient.Create(ctx, mockEchoService(namespace))).To(Succeed())
}

// deployNemoMock deploys the TLS guardrails stand-in the fixture's NeMo
// Service selects: a serving certificate signed by the spec's CA (the bundle
// the ai_guardrails filters trust) plus the stand-in Deployment. Requires
// the script ConfigMap deployMockEcho created.
func deployNemoMock(ctx context.Context, namespace string, certPEM, keyPEM []byte) {
	GinkgoHelper()
	ExpectWithOffset(1, k8sClient.Create(ctx, nemoTLSSecret(namespace, certPEM, keyPEM))).To(Succeed())
	ExpectWithOffset(1, k8sClient.Create(ctx, nemoMockDeployment(namespace))).To(Succeed())
}

// expectMockReady waits for a mock Deployment's one replica to roll out, so
// the Service behind it has ready endpoints before requests target them.
func expectMockReady(ctx context.Context, namespace, deployment string) {
	GinkgoHelper()
	key := client.ObjectKey{Namespace: namespace, Name: deployment}
	Eventually(func(gom Gomega, ctx context.Context) {
		got := &appsv1.Deployment{}
		gom.Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		gom.Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
		gom.Expect(got.Status.UpdatedReplicas).To(Equal(int32(1)))
		gom.Expect(got.Status.ReadyReplicas).To(Equal(int32(1)))
	}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
}

// guardedRequestHeaders lists the MaaS identity and caller-credential headers
// the AI Gateway Controller strips on its post-auth chains before any routing
// or credential injection runs (pkg/tenant/extproc_headers.go at the pinned
// revision: "a superset of maas-controller's deny-client-identity-headers ...
// trusted values are injected under those names after authentication"). Keep
// this list in sync with upstream.
var guardedRequestHeaders = []string{
	"authorization",
	"x-api-key",
	"x-origin-cluster",
	"x-maas-username",
	"x-maas-username-oc",
	"x-maas-username-token",
	"x-maas-group",
	"x-maas-group-oc",
	"x-maas-group-token",
	"x-maas-keyname",
	"x-maas-key-id",
	"x-maas-subscription",
	"x-maas-subscription-rate-limit-id",
	"x-maas-cost-center",
	"x-maas-organization-id",
	"x-maas-identity",
	"x-maas-admin-scope",
	"x-maas-tenant",
	"x-maas-invocation-mode",
	"x-maas-policy-revision",
	"x-maas-responses-owner",
	"x-maas-return-all-models",
	"x-maas-model",
}

// ---------------------------------------------------------------------------
// Fixture resource constants
// ---------------------------------------------------------------------------

// The fixture resources follow the AI Gateway Controller's own naming so the
// generated references look the way its tenant render makes them look.
const (
	providerOpenAISecret    = "openai-example-credentials"
	providerAnthropicSecret = "anthropic-example-credentials" //nolint:gosec // fixture Secret name, not a credential value
	// providerOpenAIToken and providerAnthropicAPIKey are exact byte strings
	// with no trailing newline, so the pod content check can hash them
	// without guessing the mounted file's ending. They are fake: visibly
	// fixture-prefixed values, never real credentials.
	providerOpenAIToken     = "sk-openai-fixture-token" //nolint:gosec // fake static bytes for the pod content check
	providerAnthropicAPIKey = "sk-ant-fixture-key"      //nolint:gosec // fake static bytes for the pod content check

	routingOverlayName = "routing-overlay"
	routingOverlayFile = "routing-overlay.json"

	nemoCallerServiceAccount = "nemo-caller"
	nemoTokenName            = "nemo"
	nemoServiceName          = "nemo-guardrails"
	nemoServiceCAConfigMap   = "nemo-service-ca"
	nemoServiceCAKey         = "service-ca.crt"
	nemoGuardrailsConfigID   = "example-guardrail-config"

	// The mocked upstream backends every route terminates in: an echo
	// backend (mockEchoName) answering Chat Completions, Anthropic
	// Messages, and passthrough requests with canned documents, and a TLS
	// NeMo stand-in (nemoMockName) answering every guardrail check with
	// the pass verdict. Both run mockScript. mockNameLabel carries their
	// name on pod labels; the nemo Service selects the stand-in's pods.
	mockEchoName            = "mock-echo"
	mockScriptConfigMapName = "mock-server"
	mockScriptKey           = "mock.py"
	nemoMockName            = "nemo-mock"
	nemoServiceTLSSecret    = "nemo-service-tls" //nolint:gosec // fixture Secret name, not a credential value
	mockNameLabel           = "app.kubernetes.io/name"
	mockEchoPort            = 8080
	nemoMockPort            = 8443
)

// ---------------------------------------------------------------------------
// Condition and filter-entry builders
// ---------------------------------------------------------------------------

func unlessPrefix(prefix string) praxisv1alpha1.RequestCondition {
	return praxisv1alpha1.RequestCondition{Unless: &praxisv1alpha1.RequestMatch{PathPrefix: &prefix}}
}

func unlessPath(path string) praxisv1alpha1.RequestCondition {
	return praxisv1alpha1.RequestCondition{Unless: &praxisv1alpha1.RequestMatch{Path: &path}}
}

func whenPath(path string) praxisv1alpha1.RequestCondition {
	return praxisv1alpha1.RequestCondition{When: &praxisv1alpha1.RequestMatch{Path: &path}}
}

func whenResponseHeaders(headers map[string]string) praxisv1alpha1.ResponseCondition {
	return praxisv1alpha1.ResponseCondition{When: &praxisv1alpha1.ResponseMatch{Headers: headers}}
}

// fixtureFilter declares one filter use the way the reference configs do:
// a filter type with its inline settings, plus the request/response
// conditions it runs under.
type fixtureFilter struct {
	name      string
	filter    *praxisv1alpha1.InlineFilter
	reqConds  []praxisv1alpha1.RequestCondition
	respConds []praxisv1alpha1.ResponseCondition
}

func (f fixtureFilter) entry() praxisv1alpha1.FilterEntry {
	return praxisv1alpha1.FilterEntry{
		Name:               f.name,
		InlineFilter:       f.filter,
		Conditions:         f.reqConds,
		ResponseConditions: f.respConds,
	}
}

// fixtureChain assembles a named chain from filter uses. The API renders
// filters in list order, so the fixtures preserve the reference order by
// construction and the specs assert it on the published config.
func fixtureChain(name string, filters ...fixtureFilter) praxisv1alpha1.ProxyFilterChain {
	entries := make([]praxisv1alpha1.FilterEntry, 0, len(filters))
	for _, filter := range filters {
		entries = append(entries, filter.entry())
	}
	return praxisv1alpha1.ProxyFilterChain{Name: name, Filters: entries}
}

// inlineFilter builds the inline filter for a use with settings. A nil config
// renders the bare filter line, matching upstream uses that carry only a
// filter type (request_id).
func inlineFilter(filterType string, config map[string]any,
	files ...praxisv1alpha1.FileReference,
) *praxisv1alpha1.InlineFilter {
	inline := &praxisv1alpha1.InlineFilter{Type: filterType, Files: files}
	if config != nil {
		raw, err := json.Marshal(config)
		if err != nil {
			Fail(fmt.Sprintf("marshal %s fixture config: %v", filterType, err))
		}
		inline.Config = &runtime.RawExtension{Raw: raw}
	}
	return inline
}

// configMapFile and secretFile declare named file dependencies addressed in
// config as praxis://files/<refName>, sourced from one key. The fixture names
// mirror the reference names so the resolved paths are recognizable.
func configMapFile(refName, source, key string) praxisv1alpha1.FileReference {
	return praxisv1alpha1.FileReference{
		Name:         refName,
		ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: source, Key: &key},
	}
}

func secretFile(refName, source, key string) praxisv1alpha1.FileReference {
	return praxisv1alpha1.FileReference{
		Name:      refName,
		SecretRef: &praxisv1alpha1.FileSourceRef{Name: source, Key: &key},
	}
}

// headersRemoveFilter builds the headers-strip filter the reference chains
// open with (and the cleanup form they close with).
func headersRemoveFilter(entry string, remove []string, conds ...praxisv1alpha1.RequestCondition) fixtureFilter {
	return fixtureFilter{
		name:     entry,
		filter:   inlineFilter("headers", map[string]any{"request_remove": remove}),
		reqConds: conds,
	}
}

// ---------------------------------------------------------------------------
// Fixture chains
// ---------------------------------------------------------------------------

// preAuthChain transcribes the vendored pre-auth chain
// (config/manifests/praxis-extproc/base/config/configmap.yaml at the pinned
// revision, pre-extproc.yaml, chain "bbr"): strip any caller-supplied routing
// header, promote the JSON body "model" into that header, then resolve the
// model provider from it. The chain closes with the proxy-mode routing tail
// (the adaptation this file's header documents) so requests served on it
// reach the mocked echo backend and the spec can prove what the resolver did.
func preAuthChain(namespace string) praxisv1alpha1.ProxyFilterChain {
	filters := []fixtureFilter{
		headersRemoveFilter("strip-incoming-model-header", []string{"X-Gateway-Model-Name"}),
		{name: "extract-body-model", filter: inlineFilter("json_body", map[string]any{
			"request_extract": []map[string]any{{"pointer": "/model", "header": "X-Gateway-Model-Name"}},
			"on_invalid":      "continue",
		})},
		{name: "resolve-model-provider", filter: inlineFilter("llmisvc_model_provider_resolver", map[string]any{
			"header": "X-Gateway-Model-Name",
		})},
		mockRouter(),
		mockLoadBalancer(namespace),
	}
	return fixtureChain("bbr", filters...)
}

// maasHeadersGuardConditions reproduces the reference chain's path exemptions
// (pkg/tenant/extproc.go sharedExtProcConfig): the MaaS identity headers are
// stripped only for paths outside the management API surface.
func maasHeadersGuardConditions() []praxisv1alpha1.RequestCondition {
	return []praxisv1alpha1.RequestCondition{
		unlessPrefix("/maas-api/v1"),
		unlessPrefix("/maas-api/health"),
		unlessPrefix("/v1/models"),
		unlessPrefix("/v1/subscriptions"),
		unlessPrefix("/v1/api-keys"),
		unlessPath("/v1/me"),
	}
}

// postAuthChain transcribes the shared post-auth chain with Anthropic
// translation (pkg/tenant/extproc.go, sharedExtProcConfig with
// apiTranslation=true at the pinned revision): the MaaS header guard, usage
// reporting, the Anthropic Messages API to OpenAI chat translation pair with
// their request gates, and the key/path cleanup that keeps the translated
// requests provider-shaped. The chain closes with the proxy-mode routing
// tail (see the header comment) so the spec can prove the translation pair
// end to end against the mocked echo backend.
func postAuthChain(namespace string) praxisv1alpha1.ProxyFilterChain {
	messagesGate := []praxisv1alpha1.RequestCondition{whenPath("/v1/messages")}
	sseGate := []praxisv1alpha1.ResponseCondition{
		whenResponseHeaders(map[string]string{"content-type": "text/event-stream"}),
	}
	filters := []fixtureFilter{
		headersRemoveFilter("maas-headers-guard", guardedRequestHeaders, maasHeadersGuardConditions()...),
		{name: "request-id", filter: inlineFilter("request_id", nil)},
		{name: "stream-usage", filter: inlineFilter("stream_usage_inject", map[string]any{
			"max_body_bytes": aiGatewayMaxBodyBytes,
		})},
		{
			name: "anthropic-messages-request",
			filter: inlineFilter("anthropic_messages_request", map[string]any{
				"on_invalid": "reject",
			}),
			reqConds: messagesGate,
		},
		{
			name: "anthropic-messages-to-chat",
			filter: inlineFilter("anthropic_messages_to_chat_completions", map[string]any{
				"max_body_bytes": int64(1048576),
			}),
			reqConds: messagesGate,
		},
		{
			name: "anthropic-messages-to-chat-stream",
			filter: inlineFilter("anthropic_messages_to_chat_completions_stream", map[string]any{
				"max_partial_event_bytes": aiGatewayMaxBodyBytes,
				"max_tool_blocks":         int64(10000),
			}),
			reqConds:  messagesGate,
			respConds: sseGate,
		},
		headersRemoveFilter("strip-messages-api-key", []string{"x-api-key"}, messagesGate...),
		{
			name: "rewrite-messages-path",
			filter: inlineFilter("path_rewrite", map[string]any{
				"replace": map[string]any{
					"pattern":     "^/v1/messages$",
					"replacement": "/v1/chat/completions",
				},
			}),
			reqConds: messagesGate,
		},
		mockRouter(),
		mockLoadBalancer(namespace),
	}
	return fixtureChain("ipp", filters...)
}

// guardIdentityHeaders is the ExternalModel guard's adaptation of the
// upstream removal list: the MaaS identity headers without the caller
// credential headers (authorization, x-api-key). A proxy-mode headers filter
// applies its removals at upstream dispatch, after later filters' additions
// (see the header comment), so a guard ahead of credential_inject must not
// name the headers credential_inject sets. credential_inject removes the
// caller's own credential headers itself, so they are still stripped — just
// at the point where the strip cannot clobber the injection.
func guardIdentityHeaders() []string {
	identity := make([]string, 0, len(guardedRequestHeaders))
	for _, header := range guardedRequestHeaders {
		if header == "authorization" || header == "x-api-key" {
			continue
		}
		identity = append(identity, header)
	}
	return identity
}

// externalModelChain transcribes the ExternalModel chain
// (pkg/tenant/extproc.go extprocPostAuthConfig + extprocCredentials at the
// pinned revision): strip caller credentials, route from the tenant's
// routing-overlay document, report usage, translate chat completions to the
// Anthropic Messages API, and inject the selected provider's credential from
// its mounted Secret file. The file references are expressed as Core API
// FileReferences: the overlay becomes a ConfigMap projection and the
// credentials become Secret projections, resolved by the controller into the
// per-chain files mount the runtime reads. The chain closes with the
// proxy-mode load_balancer tail (see the header comment).
func externalModelChain(namespace string) praxisv1alpha1.ProxyFilterChain {
	filters := []fixtureFilter{
		// The identity guard stays first, but — the proxy-mode adaptation
		// documented in this file's header — it strips only the MaaS
		// identity headers: its removals apply at upstream dispatch and
		// would erase the provider credential credential_inject sets below.
		// credential_inject removes the caller's credential headers itself,
		// so the caller's own credentials still never reach the upstream.
		headersRemoveFilter("maas-headers-guard", guardIdentityHeaders()),
		{
			name: "intelligent-route",
			filter: inlineFilter("intelligent_route", map[string]any{
				"overlay_file":          "praxis://files/" + routingOverlayName,
				"model_header":          "X-Gateway-Model-Name",
				"provider_hop_clusters": []string{"external-model"},
				"reload":                map[string]any{"enabled": true, "debounce_ms": int64(500)},
			},
				configMapFile(routingOverlayName, routingOverlayName, routingOverlayFile)),
		},
		{name: "stream-usage", filter: inlineFilter("stream_usage_inject", map[string]any{
			"max_body_bytes": aiGatewayMaxBodyBytes,
		})},
		{
			name: "chat-to-anthropic-stream",
			filter: inlineFilter("openai_chat_completions_to_anthropic_stream", map[string]any{
				"max_partial_event_bytes": int64(1048576),
				"max_tool_blocks":         int64(256),
			}),
		},
		// api_translation_enabled is omitted: the pinned proxy-mode runtime
		// rejects it as an unknown field, and the filter's presence already
		// enables translation.
		{name: "chat-to-anthropic", filter: inlineFilter("openai_chat_completions_to_anthropic", map[string]any{
			"max_request_body_bytes":  aiGatewayMaxBodyBytes,
			"max_response_body_bytes": int64(1048576),
		})},
		{
			name: "inject-provider-credentials",
			filter: inlineFilter("credential_inject", map[string]any{
				"credentials": []map[string]any{
					{
						// The bearer_token strategy fixes Authorization
						// itself: a header key on the entry makes the whole
						// config invalid, so the fixture omits it exactly as
						// extproc.go guards its emit.
						"name":      providerOpenAISecret,
						"namespace": namespace,
						"key":       "token",
						"strategy":  "bearer_token",
						"file":      "praxis://files/" + providerOpenAISecret,
					},
					{
						"name":      providerAnthropicSecret,
						"namespace": namespace,
						"key":       "api-key",
						"strategy":  "apikey",
						"header":    "x-api-key",
						"file":      "praxis://files/" + providerAnthropicSecret,
					},
				},
			},
				secretFile(providerOpenAISecret, providerOpenAISecret, "token"),
				secretFile(providerAnthropicSecret, providerAnthropicSecret, "api-key")),
		},
		externalModelLoadBalancer(namespace),
	}
	return fixtureChain("post-auth", filters...)
}

// guardrailChain transcribes the guardrail-equipped post-auth chain
// (pkg/tenant/nemocaller.go compileNemoExtproc/nemoFilterEntry inserted into
// the shared post-auth chain, with the caller mounts from
// pkg/tenant/nemoauth.go mountNemoAuth at the pinned revision): the
// provider's request check and response check as two phase-scoped filters,
// reading the caller's service-account token and the service CA from their
// mounts.
// The selection-header conditions and the trailing selector-strip headers
// filter are dropped — the proxy-mode adaptation recorded in this file's
// header — an ai_operation filter is added ahead of the pair (the other
// proxy-mode adaptation), the NeMo Service is a private in-cluster upstream
// so the reference configuration's allow_private_upstreams carries over, and
// the chain closes with the proxy-mode routing tail.
func guardrailChain(namespace string) praxisv1alpha1.ProxyFilterChain {
	provider := map[string]any{
		"type":       "nemo",
		"endpoint":   fmt.Sprintf("https://%s.%s.svc:8443/v1/checks", nemoServiceName, namespace),
		"guardrails": map[string]any{"config_ids": []string{nemoGuardrailsConfigID}},
		"token_file": serviceAccountTokenPath(nemoTokenName),
		"tls":        map[string]any{"ca_file": "praxis://files/" + nemoServiceCAConfigMap},
		"timeout_ms": int64(1000),
	}
	filters := []fixtureFilter{
		headersRemoveFilter("maas-headers-guard", guardedRequestHeaders),
		{name: "request-id", filter: inlineFilter("request_id", nil)},
		// Proxy-mode adaptation (this file's header comment): proxy-mode
		// ai_guardrails extracts the messages to check through the
		// operation identity an ai_operation filter publishes — Envoy's
		// ExtProc protocol carried it instead. Upstream's own
		// nemo-guardrails example runs this filter ahead of its guardrails.
		{name: "operation-context", filter: inlineFilter("ai_operation", nil)},
		// input check: request phase only.
		{name: "nemo-input-check", filter: inlineFilter("ai_guardrails", map[string]any{
			"provider": provider,
			"phase":    map[string]any{"request": true, "response": false},
		},
			configMapFile(nemoServiceCAConfigMap, nemoServiceCAConfigMap, nemoServiceCAKey))},
		// output check: response phase only. The reference walks response
		// hooks from the end of the chain back; with both checks present the
		// order here matches its placement.
		{name: "nemo-output-check", filter: inlineFilter("ai_guardrails", map[string]any{
			"provider": provider,
			"phase":    map[string]any{"request": false, "response": true},
		},
			configMapFile(nemoServiceCAConfigMap, nemoServiceCAConfigMap, nemoServiceCAKey))},
		{name: "stream-usage", filter: inlineFilter("stream_usage_inject", map[string]any{
			"max_body_bytes": aiGatewayMaxBodyBytes,
		})},
		mockRouter(),
		mockLoadBalancer(namespace),
	}
	return fixtureChain("guardrails", filters...)
}

// serviceAccountTokenPath mirrors the controller's service-account token
// projection layout (serviceaccount_tokens.go serviceAccountProjectionRoot):
// the projection root, the declaration name, then the token file.
func serviceAccountTokenPath(name string) string {
	return "/var/run/praxis/service-account-tokens/" + name + "/token"
}

// ---------------------------------------------------------------------------
// Routing overlay document
// ---------------------------------------------------------------------------

// routingOverlayConfigMap builds the routing-overlay ConfigMap the
// ExternalModel fixture mounts for intelligent_route. The document is the
// routing-overlay envelope the AI Gateway Controller generates
// (pkg/envelope/envelope.go at the pinned revision): two candidates — an
// OpenAI chat upstream and an Anthropic Messages upstream — with their
// provider credentials referenced by Secret, and a content-addressed
// revision the runtime verifies at snapshot initialization.
func routingOverlayConfigMap(namespace string) *corev1.ConfigMap {
	overlay := map[string]any{
		"candidates": []any{
			map[string]any{
				"cluster": "external-model",
				"credential": map[string]any{
					"strategy": "bearer_token",
					"secretRef": map[string]any{
						"name":      providerOpenAISecret,
						"namespace": namespace,
						"key":       "token",
					},
				},
				"api_format":   "openai-chat",
				"path":         "/v1/chat/completions",
				"target_model": "openai-example-model",
				"fresh":        true,
				"kind":         "inference_model",
				"name":         "openai-example-model",
				"site":         "example-site",
				"stable_id":    "openai-example-model/provider-openai-example",
			},
			map[string]any{
				"cluster": "external-model",
				"credential": map[string]any{
					"strategy": "apikey",
					"secretRef": map[string]any{
						"name":      providerAnthropicSecret,
						"namespace": namespace,
						"key":       "api-key",
					},
				},
				"api_format":   "messages",
				"path":         "/v1/messages",
				"target_model": "anthropic-example-model",
				"fresh":        true,
				"kind":         "inference_model",
				"name":         "anthropic-example-model",
				"site":         "example-site",
				"stable_id":    "anthropic-example-model/provider-anthropic-example",
			},
		},
		"local_site": "example-site",
		"network":    "example-network",
	}
	// The revision is content-addressed: the runtime recomputes the
	// semantic digest at snapshot initialization and rejects a mismatch,
	// so this fixture's document must carry the digest of exactly the
	// overlay below.
	digest := overlaySemanticDigest(overlay)
	envelope := map[string]any{
		"schema_version": "1.0.0",
		"revision": map[string]any{
			"kind": "content_addressed", "algorithm": "sha256", "value": digest,
		},
		"content_digest": map[string]any{"algorithm": "sha256", "value": digest},
		"scope": map[string]any{
			"network":    "example-network",
			"gateway":    "example-gateway",
			"namespace":  namespace,
			"local_site": "example-site",
		},
		"provenance": map[string]any{
			"producer": "gateway-controller-e2e-fixture",
			// producer_version records the AI Gateway Controller revision
			// the fixtures transcribe, so the document's provenance points
			// at the pinned source rather than this repository's version.
			"producer_version":  "fixture@" + aiGatewayRevision,
			"source_name":       "example-network",
			"source_uid":        "fixture-source-uid",
			"source_generation": int64(1),
			"rendered_at":       "2026-12-10T08:00:00Z",
		},
		"overlay": overlay,
	}
	document, err := json.Marshal(envelope)
	if err != nil {
		Fail(fmt.Sprintf("marshal routing-overlay envelope: %v", err))
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: routingOverlayName, Namespace: namespace},
		Data: map[string]string{
			routingOverlayFile: string(document) + "\n",
		},
	}
}

// jcsSharedAtomPattern is the substring of strings this fixture keeps its
// overlay atoms within so that Go's sorted-key JSON encoder and the runtime's
// RFC 8785 (JCS) canonicalizer emit byte-identical text: printable ASCII
// (\x21-\x7e) without the double quote (\x22) or backslash (\x5c), booleans,
// and no numbers. Go escapes HTML only when SetEscapeHTML is enabled, sorts
// map keys bytewise (which equals RFC 8785's UTF-16 order over this ASCII
// alphabet), and — same as JCS — emits no other escapes inside the range;
// disagreements (control characters, U+2028/U+2029) all fall outside the
// pattern.
var jcsSharedAtomPattern = regexp.MustCompile(`^[\x21\x23-\x5b\x5d-\x7e]*$`)

// overlaySemanticDigest computes the content digest the AI Gateway runtime
// verifies at snapshot initialization (praxis-ai
// filters/src/routing/overlay.rs compute_semantic_digest): SHA-256 over the
// canonical JSON form of the digest-relevant overlay fields — candidates,
// local_site, network, and selection_policy when present. The fixture's
// alphabet restriction (jcsSharedAtomPattern) makes the Go encoder's output
// byte-identical to the runtime's canonicalizer, and the runtime's own
// re-verification at init is the backstop that turns any drift here into a
// loud startup failure rather than a silent mismatch.
func overlaySemanticDigest(overlay map[string]any) string {
	GinkgoHelper()
	input := map[string]any{
		"candidates": overlay["candidates"],
		"local_site": overlay["local_site"],
		"network":    overlay["network"],
	}
	if policy, ok := overlay["selection_policy"]; ok {
		input["selection_policy"] = policy
	}

	var violations []string
	verifyOverlayAtoms(input, "overlay", &violations)
	ExpectWithOffset(1, violations).To(BeEmpty(),
		"overlay fixture atoms must stay within the shared canonical alphabet: %v",
		violations)

	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	ExpectWithOffset(1, encoder.Encode(input)).To(Succeed())
	digest := sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
	return hex.EncodeToString(digest[:])
}

// verifyOverlayAtoms rejects every digest input the two canonicalizations
// might disagree on: strings outside jcsSharedAtomPattern, and anything that
// is not a string, bool, list, or map (numbers in particular).
func verifyOverlayAtoms(value any, where string, violations *[]string) {
	switch decoded := value.(type) {
	case map[string]any:
		for key, item := range decoded {
			if !jcsSharedAtomPattern.MatchString(key) {
				*violations = append(*violations, fmt.Sprintf("%s key %q", where, key))
			}
			verifyOverlayAtoms(item, where+"."+key, violations)
		}
	case []any:
		for i, item := range decoded {
			verifyOverlayAtoms(item, fmt.Sprintf("%s[%d]", where, i), violations)
		}
	case string:
		if !jcsSharedAtomPattern.MatchString(decoded) {
			*violations = append(*violations, fmt.Sprintf("%s: %q", where, decoded))
		}
	case bool:
		// Bools canonicalize identically in both encoders.
	default:
		*violations = append(*violations, fmt.Sprintf("%s: non-boolean/atom value %T", where, value))
	}
}

// ---------------------------------------------------------------------------
// Fixture namespace and proxy
// ---------------------------------------------------------------------------

// aiGatewayFixtureNamespace creates a generate-named namespace for one
// fixture and wires the shared failure diagnostics before cleanup.
func aiGatewayFixtureNamespace(ctx context.Context, prefix string) *corev1.Namespace {
	GinkgoHelper()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix}}
	ExpectWithOffset(1, k8sClient.Create(ctx, namespace)).To(Succeed())
	DeferCleanup(func(ctx context.Context) error {
		if CurrentSpecReport().Failed() {
			dumpProxyDiagnostics(ctx, namespace.Name)
		}
		return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
	})
	return namespace
}

// fixtureProxy assembles the Proxy carrying these chains: the pinned AI
// runtime image, one replica, and a single wildcard-bound HTTP listener so
// the controller's TCP readiness probe targets it (no separate readiness
// listener is rendered).
func fixtureProxy(name, namespace string, chains ...praxisv1alpha1.ProxyFilterChain) *praxisv1alpha1.Proxy {
	chainRefs := make([]string, 0, len(chains))
	for _, chain := range chains {
		chainRefs = append(chainRefs, chain.Name)
	}
	return &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: praxisv1alpha1.ProxySpec{
			Image:    praxisAIImage(),
			Replicas: new(int32(1)),
			Listeners: []praxisv1alpha1.Listener{{
				Name:         "http",
				Port:         proxyInitialPort,
				FilterChains: chainRefs,
			}},
			FilterChains: chains,
		},
	}
}

// ---------------------------------------------------------------------------
// The scenario
// ---------------------------------------------------------------------------

var _ = Describe("AI Gateway Controller filter chains", func() {
	It("starts Praxis on the pre-auth chain",
		SpecTimeout(8*time.Minute), func(ctx context.Context) {
			namespace := aiGatewayFixtureNamespace(ctx, "proxy-aigw-preauth-e2e-")
			key := client.ObjectKey{Namespace: namespace.Name, Name: "pre-auth"}

			By("deploying the mocked echo backend the route terminates in")
			deployMockEcho(ctx, namespace.Name)
			expectMockReady(ctx, namespace.Name, mockEchoName)

			Expect(k8sClient.Create(ctx, fixtureProxy("pre-auth", namespace.Name, preAuthChain(namespace.Name)))).To(Succeed())

			By("waiting for the Proxy to become ready running the pre-auth chain")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("asserting the published configuration preserves the chain's settings")
			filters := readChainFilters(key, "bbr")
			expectInOrder(filters, "headers", "json_body", "llmisvc_model_provider_resolver",
				"router", "load_balancer")
			Expect(cfgGet(filters[0], "request_remove")).To(Equal(toAny([]string{"X-Gateway-Model-Name"})))
			Expect(cfgGet(filters[1], "request_extract")).To(Equal([]any{
				map[string]any{"pointer": "/model", "header": "X-Gateway-Model-Name"},
			}))
			Expect(cfgGet(filters[1], "on_invalid")).To(Equal("continue"))
			Expect(cfgGet(filters[2], "header")).To(Equal("X-Gateway-Model-Name"))
			// The proxy-mode routing tail renders with the chain: the route
			// selecting the mocked backend, and the load_balancer cluster
			// dialing it.
			Expect(cfgGet(filters[3], "routes")).To(Equal([]any{
				map[string]any{"path_prefix": "/", "cluster": mockEchoName},
			}))
			Expect(cfgGet(filters[4], "clusters")).To(Equal([]any{
				echoCluster(mockEchoName, namespace.Name),
			}))
			expectNoFileURIs(filters)

			By("serving a request through the chain, with the body model rewritten")
			doc := requestThroughProxy(ctx, namespace.Name, "pre-auth", nil,
				"/v1/chat/completions",
				`{"model":"publishers/rhoai/models/openai-example-model","messages":[{"role":"user","content":"hi"}]}`)
			request := echoedRequest(doc)
			Expect(chatMessageContent(doc)).To(Equal(mockChatContent),
				"the mocked Chat Completions backend must answer")
			Expect(requestBody(request)["model"]).To(Equal("openai-example-model"),
				"the resolver must rewrite the publisher-ID body model to the short name")
			Expect(request["path"]).To(Equal("/v1/chat/completions"))
			Expect(requestHeaders(request)).NotTo(HaveKey("x-gateway-model-name"),
				"the promoted routing header must not be forwarded upstream")
		})

	It("starts Praxis on the shared post-auth chain with the MaaS header guard and Anthropic translation variants",
		SpecTimeout(10*time.Minute), func(ctx context.Context) {
			namespace := aiGatewayFixtureNamespace(ctx, "proxy-aigw-ipp-e2e-")
			key := client.ObjectKey{Namespace: namespace.Name, Name: "post-auth"}

			By("deploying the mocked echo backend the route terminates in")
			deployMockEcho(ctx, namespace.Name)
			expectMockReady(ctx, namespace.Name, mockEchoName)

			Expect(k8sClient.Create(ctx, fixtureProxy("post-auth", namespace.Name, postAuthChain(namespace.Name)))).To(Succeed())

			By("waiting for the Proxy to become ready running the shared post-auth chain")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("asserting the published configuration preserves filter order, settings, and conditions")
			filters := readChainFilters(key, "ipp")
			expectInOrder(filters,
				"headers", "request_id", "stream_usage_inject",
				"anthropic_messages_request", "anthropic_messages_to_chat_completions",
				"anthropic_messages_to_chat_completions_stream", "headers", "path_rewrite",
				"router", "load_balancer")

			// The MaaS header guard strips the full upstream list, gated to
			// requests outside the management API surface — the generated
			// form of the reference's exemptions.
			guard := filters[0]
			Expect(cfgGet(guard, "request_remove")).To(Equal(toAny(guardedRequestHeaders)))
			Expect(guard["conditions"]).To(Equal([]any{
				map[string]any{"unless": map[string]any{"path_prefix": "/maas-api/v1"}},
				map[string]any{"unless": map[string]any{"path_prefix": "/maas-api/health"}},
				map[string]any{"unless": map[string]any{"path_prefix": "/v1/models"}},
				map[string]any{"unless": map[string]any{"path_prefix": "/v1/subscriptions"}},
				map[string]any{"unless": map[string]any{"path_prefix": "/v1/api-keys"}},
				map[string]any{"unless": map[string]any{"path": "/v1/me"}},
			}))

			Expect(cfgGet(filters[2], "max_body_bytes")).To(BeNumerically("==", aiGatewayMaxBodyBytes))

			// The Messages-API translation set: a fixed request gate on
			// /v1/messages for every member of the group.
			messagesGate := []any{map[string]any{"when": map[string]any{"path": "/v1/messages"}}}
			Expect(cfgGet(filters[3], "on_invalid")).To(Equal("reject"))
			for i := 3; i <= 7; i++ {
				Expect(filters[i]["conditions"]).To(Equal(messagesGate),
					"translation filter %d must gate on /v1/messages", i)
			}
			Expect(cfgGet(filters[5], "max_partial_event_bytes")).To(BeNumerically("==", aiGatewayMaxBodyBytes))
			Expect(cfgGet(filters[5], "max_tool_blocks")).To(BeNumerically("==", int64(10000)))
			Expect(filters[5]["response_conditions"]).To(Equal([]any{
				map[string]any{"when": map[string]any{"headers": map[string]any{"content-type": "text/event-stream"}}},
			}))
			Expect(cfgGet(filters[6], "request_remove")).To(Equal(toAny([]string{"x-api-key"})))
			Expect(cfgGet(filters[7], "replace")).To(Equal(map[string]any{
				"pattern":     "^/v1/messages$",
				"replacement": "/v1/chat/completions",
			}))
			expectNoFileURIs(filters)

			By("translating an Anthropic Messages request into chat and back")
			doc := requestThroughProxy(ctx, namespace.Name, "post-auth",
				[]string{
					"x-api-key: sk-ant-caller-key",
					"x-maas-username: demo-user",
					"anthropic-version: 2023-06-01",
				},
				"/v1/messages",
				`{"model":"openai-example-model","max_tokens":32,`+
					`"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
			Expect(doc["type"]).To(Equal("message"),
				"the caller must receive a Messages-shaped answer")
			Expect(doc["stop_reason"]).To(Equal("end_turn"))
			Expect(contentText(doc)).To(Equal(mockChatContent),
				"the mock's Chat Completions handler must have answered, proving the path rewrite")
			usage, ok := doc["usage"].(map[string]any)
			Expect(ok).To(BeTrue(), "usage must decode as an object, got %v", doc["usage"])
			Expect(usage).To(SatisfyAll(
				HaveKeyWithValue("input_tokens", BeNumerically("==", 3)),
				HaveKeyWithValue("output_tokens", BeNumerically("==", 2)),
			))
			// The translated request's shape is only visible in the mock's
			// journal — the answer carried it away translated.
			By("having served the translated request as chat completions upstream")
			entry := lastJournalEntry(mockJournal(ctx, namespace.Name, mockEchoName), "/v1/chat/completions")
			Expect(requestBody(entry)["messages"]).To(Equal([]any{
				map[string]any{"role": "user", "content": "hi"},
			}), "the translation must flatten the Messages content blocks")

			By("serving a non-messages path raw, with the caller's credentials stripped")
			doc = requestThroughProxy(ctx, namespace.Name, "post-auth",
				[]string{
					"Authorization: Bearer caller-key",
					"x-api-key: caller-key",
					"x-maas-username: demo-user",
				},
				"/v1/anything",
				`{"plain": true}`)
			Expect(doc["echo"]).To(BeTrue(), "the generic echo handler must answer an unmapped path")
			Expect(requestHeaders(echoedRequest(doc))).To(SatisfyAll(
				Not(HaveKey("authorization")),
				Not(HaveKey("x-api-key")),
				Not(HaveKey("x-maas-username")),
			), "the MaaS identity guard must strip credentials before the upstream")
		})

	It("starts Praxis on the ExternalModel chain with the routing overlay and provider credentials mounted",
		SpecTimeout(10*time.Minute), func(ctx context.Context) {
			namespace := aiGatewayFixtureNamespace(ctx, "proxy-aigw-external-e2e-")
			key := client.ObjectKey{Namespace: namespace.Name, Name: "external-model"}

			overlay := routingOverlayConfigMap(namespace.Name)
			Expect(k8sClient.Create(ctx, overlay)).To(Succeed())
			for _, credential := range []*corev1.Secret{
				{ObjectMeta: metav1.ObjectMeta{Name: providerOpenAISecret, Namespace: namespace.Name},
					Data: map[string][]byte{"token": []byte(providerOpenAIToken)}},
				{ObjectMeta: metav1.ObjectMeta{Name: providerAnthropicSecret, Namespace: namespace.Name},
					Data: map[string][]byte{"api-key": []byte(providerAnthropicAPIKey)}},
			} {
				Expect(k8sClient.Create(ctx, credential)).To(Succeed())
			}

			By("deploying the mocked echo backend the candidates terminate in")
			deployMockEcho(ctx, namespace.Name)
			expectMockReady(ctx, namespace.Name, mockEchoName)

			proxy := fixtureProxy("external-model", namespace.Name, externalModelChain(namespace.Name))
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())

			By("waiting for the Proxy to become ready running the ExternalModel chain")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			overlayPath := projectedFilePath("post-auth", namespace.Name, routingOverlayName, routingOverlayFile)
			openaiPath := projectedFilePath("post-auth", namespace.Name, providerOpenAISecret, "token")
			anthropicPath := projectedFilePath("post-auth", namespace.Name, providerAnthropicSecret, "api-key")

			By("asserting the published configuration resolves every file reference")
			filters := readChainFilters(key, "post-auth")
			expectInOrder(filters,
				"headers", "intelligent_route", "stream_usage_inject",
				"openai_chat_completions_to_anthropic_stream", "openai_chat_completions_to_anthropic",
				"credential_inject", "load_balancer")

			// The identity guard's trimmed removal list — the proxy-mode
			// adaptation this file's header documents: removals apply after
			// later filters' additions, so the guard must leave the names
			// credential_inject sets for the injected credential to survive.
			Expect(cfgGet(filters[0], "request_remove")).To(Equal(toAny(guardIdentityHeaders())))

			route := filters[1]
			Expect(cfgGet(route, "overlay_file")).To(Equal(overlayPath))
			Expect(cfgGet(route, "model_header")).To(Equal("X-Gateway-Model-Name"))
			Expect(cfgGet(route, "provider_hop_clusters")).To(Equal(toAny([]string{"external-model"})))
			reload, ok := cfgGet(route, "reload").(map[string]any)
			Expect(ok).To(BeTrue(), "intelligent_route reload must decode as a map")
			Expect(reload).To(SatisfyAll(
				HaveKeyWithValue("enabled", true),
				HaveKeyWithValue("debounce_ms", BeNumerically("==", int64(500))),
			))
			expectNoFileURIs(filters)

			entries, ok := cfgGet(filters[5], "credentials").([]any)
			Expect(ok).To(BeTrue(), "credential_inject credentials must decode as a list")
			Expect(entries).To(HaveLen(2))
			Expect(entries[0]).To(SatisfyAll(
				HaveKeyWithValue("name", providerOpenAISecret),
				HaveKeyWithValue("namespace", namespace.Name),
				HaveKeyWithValue("key", "token"),
				HaveKeyWithValue("strategy", "bearer_token"),
				HaveKeyWithValue("file", openaiPath),
				Not(HaveKey("header")),
			))
			Expect(entries[1]).To(SatisfyAll(
				HaveKeyWithValue("name", providerAnthropicSecret),
				HaveKeyWithValue("namespace", namespace.Name),
				HaveKeyWithValue("key", "api-key"),
				HaveKeyWithValue("strategy", "apikey"),
				HaveKeyWithValue("header", "x-api-key"),
				HaveKeyWithValue("file", anthropicPath),
			))
			// The chain's only tail member: intelligent_route selected the
			// "external-model" cluster, the load_balancer dials it — and the
			// cluster reaches the mocked echo backend.
			Expect(cfgGet(filters[6], "clusters")).To(Equal([]any{
				echoCluster("external-model", namespace.Name),
			}))

			By("asserting the Deployment projects each source under the chain files root")
			expectVolumeForPath(key, overlayPath, routingOverlayName, false, routingOverlayFile)
			expectVolumeForPath(key, openaiPath, providerOpenAISecret, true, "token")
			expectVolumeForPath(key, anthropicPath, providerAnthropicSecret, true, "api-key")

			By("checking every mounted file in the container as the runtime user")
			checkMountedFileInPod(ctx, namespace.Name, overlayPath, overlay.Data[routingOverlayFile])
			checkMountedFileInPod(ctx, namespace.Name, openaiPath, providerOpenAIToken)
			checkMountedFileInPod(ctx, namespace.Name, anthropicPath, providerAnthropicAPIKey)

			By("injecting the openai candidate's provider credential")
			doc := requestThroughProxy(ctx, namespace.Name, "external-model",
				[]string{
					"X-Gateway-Model-Name: openai-example-model",
					"Authorization: Bearer caller-key",
					"x-api-key: caller-key",
				},
				"/v1/chat/completions",
				`{"model":"openai-example-model","messages":[{"role":"user","content":"hi"}],"max_tokens":32}`)
			request := echoedRequest(doc)
			Expect(chatMessageContent(doc)).To(Equal(mockChatContent))
			Expect(request["path"]).To(Equal("/v1/chat/completions"))
			Expect(requestHeaders(request)["authorization"]).To(Equal("Bearer "+providerOpenAIToken),
				"the selected provider's credential must replace the caller's")
			Expect(requestHeaders(request)).NotTo(HaveKey("x-api-key"),
				"the unselected strategy must add no header")
			Expect(firstMessageContent(request)).To(Equal("hi"))

			By("translating for the anthropic candidate, and its answer back")
			doc = requestThroughProxy(ctx, namespace.Name, "external-model",
				[]string{
					"X-Gateway-Model-Name: anthropic-example-model",
					"Authorization: Bearer caller-key",
					"x-api-key: caller-key",
				},
				"/v1/chat/completions",
				`{"model":"anthropic-example-model","messages":[{"role":"user","content":"hi"}],"max_tokens":32}`)
			Expect(doc["object"]).To(Equal("chat.completion"),
				"the Messages answer must come back translated to a Chat Completion")
			Expect(chatMessageContent(doc)).To(Equal(mockMessagesContent),
				"the anthropic candidate must have reached the mock's Messages handler")
			Expect(chatFinishReason(doc)).To(Equal("stop"))
			usage, ok := doc["usage"].(map[string]any)
			Expect(ok).To(BeTrue(), "usage must decode as an object, got %v", doc["usage"])
			Expect(usage).To(SatisfyAll(
				HaveKeyWithValue("prompt_tokens", BeNumerically("==", 3)),
				HaveKeyWithValue("completion_tokens", BeNumerically("==", 2)),
				HaveKeyWithValue("total_tokens", BeNumerically("==", 5)),
			))
			Expect(doc).NotTo(HaveKey("type"),
				"top-level Anthropic answer fields must not leak into the translated answer")

			// The translated request carried the anthropic api key and the
			// candidate's target model — visible only in the journal.
			By("having served the anthropic candidate as a Messages request upstream")
			entry := lastJournalEntry(mockJournal(ctx, namespace.Name, mockEchoName), "/v1/messages")
			headers := requestHeaders(entry)
			Expect(headers["x-api-key"]).To(Equal(providerAnthropicAPIKey),
				"the anthropic strategy must present the provider's api key")
			Expect(headers).NotTo(HaveKey("authorization"),
				"the bearer strategy must not have injected for the anthropic candidate")
			Expect(requestBody(entry)["model"]).To(Equal("anthropic-example-model"),
				"the candidate's target model must be rewritten into the body")
			Expect(messagesContentText(entry)).To(Equal("hi"),
				"the chat message must be translated to Messages content blocks")
		})

	It("starts Praxis on the NeMo guardrail chain with the caller token and service CA mounted",
		SpecTimeout(10*time.Minute), func(ctx context.Context) {
			namespace := aiGatewayFixtureNamespace(ctx, "proxy-aigw-guardrails-e2e-")
			key := client.ObjectKey{Namespace: namespace.Name, Name: "guardrails"}

			// The caller identity: a dedicated ServiceAccount with no
			// bindings, the same posture the reference deployment runs in.
			Expect(k8sClient.Create(ctx, &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: nemoCallerServiceAccount, Namespace: namespace.Name},
			})).To(Succeed())

			// The CA bundle that signed the provider's serving certificate.
			// A real certificate is required: the runtime parses ca_file at
			// filter initialization and exits on an unparsable bundle, which
			// is exactly the failure mode this fixture exists to surface.
			// The same CA signs the stand-in's serving certificate below, so
			// the callouts' TLS validation succeeds for real.
			caPEM, certPEM, keyPEM := makeServerCertificate([]string{
				nemoServiceName + "." + namespace.Name + ".svc",
			})
			Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: nemoServiceCAConfigMap, Namespace: namespace.Name},
				Data:       map[string]string{nemoServiceCAKey: string(caPEM)},
			})).To(Succeed())

			// The mocked backends: the echo backend the route terminates in,
			// and the guardrails stand-in the fixture's NeMo Service selects,
			// so the ai_guardrails callouts complete real TLS handshakes and
			// real answers behind the endpoint the provider points at.
			deployMockEcho(ctx, namespace.Name)
			deployNemoMock(ctx, namespace.Name, certPEM, keyPEM)
			Expect(k8sClient.Create(ctx, nemoService(namespace.Name))).To(Succeed())
			expectMockReady(ctx, namespace.Name, mockEchoName)
			expectMockReady(ctx, namespace.Name, nemoMockName)

			proxy := fixtureProxy("guardrails", namespace.Name, guardrailChain(namespace.Name))
			// The NeMo Service is an in-cluster (private) upstream; the
			// reference configuration opts the runtime in for the callout
			// (compileNemoExtproc sets allow_private_upstreams).
			allowPrivateUpstreams := true
			proxy.Spec.InsecureOptions = &praxisv1alpha1.InsecureOptions{
				AllowPrivateUpstreams: &allowPrivateUpstreams,
			}
			// The mounted caller token: the pod's own service-account
			// identity, projected and rotated by the kubelet, read by the
			// guardrail provider on callout (mountNemoAuth's projections,
			// expressed through the Core API's serviceAccountTokens).
			proxy.Spec.ServiceAccountName = nemoCallerServiceAccount
			proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: nemoTokenName}}
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())

			By("waiting for the Proxy to become ready with both guardrail phases initialized")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			caPath := projectedFilePath("guardrails", namespace.Name, nemoServiceCAConfigMap, nemoServiceCAKey)
			tokenPath := serviceAccountTokenPath(nemoTokenName)

			By("asserting the published configuration carries the provider and its file references")
			filters := readChainFilters(key, "guardrails")
			expectInOrder(filters,
				"headers", "request_id", "ai_operation", "ai_guardrails", "ai_guardrails",
				"stream_usage_inject", "router", "load_balancer")
			endpoint := fmt.Sprintf("https://%s.%s.svc:8443/v1/checks", nemoServiceName, namespace.Name)
			for _, phase := range []struct {
				index             int
				request, response bool
			}{
				{index: 3, request: true, response: false},
				{index: 4, request: false, response: true},
			} {
				provider, ok := cfgGet(filters[phase.index], "provider").(map[string]any)
				Expect(ok).To(BeTrue(), "ai_guardrails provider must decode as a map")
				Expect(provider).To(SatisfyAll(
					HaveKeyWithValue("type", "nemo"),
					HaveKeyWithValue("endpoint", endpoint),
					HaveKeyWithValue("guardrails", map[string]any{"config_ids": []any{nemoGuardrailsConfigID}}),
					HaveKeyWithValue("token_file", tokenPath),
					HaveKeyWithValue("tls", map[string]any{"ca_file": caPath}),
					HaveKeyWithValue("timeout_ms", BeNumerically("==", int64(1000))),
				))
				Expect(cfgGet(filters[phase.index], "phase")).To(Equal(map[string]any{
					"request":  phase.request,
					"response": phase.response,
				}))
			}
			expectNoFileURIs(filters)
			Expect(readConfigDocument(key)["insecure_options"]).
				To(Equal(map[string]any{"allow_private_upstreams": true}))

			By("asserting the Deployment projects the CA ConfigMap and the service-account token")
			expectVolumeForPath(key, caPath, nemoServiceCAConfigMap, false, nemoServiceCAKey)
			expectTokenProjection(key, tokenPath)

			By("checking the CA bundle and the caller token in the container as the runtime user")
			checkMountedFileInPod(ctx, namespace.Name, caPath, string(caPEM))
			checkMountedTokenInPod(ctx, namespace.Name, tokenPath)

			By("serving a request, with both guardrail phases passing it")
			doc := requestThroughProxy(ctx, namespace.Name, "guardrails", nil,
				"/v1/chat/completions",
				`{"model":"openai-example-model","messages":[{"role":"user","content":"hi"}]}`)
			request := echoedRequest(doc)
			Expect(chatMessageContent(doc)).To(Equal(mockChatContent),
				"the answer must round-trip through both guardrail phases")
			Expect(requestBody(request)["model"]).To(Equal("openai-example-model"))

			By("having called out to the guardrail service over TLS as the caller identity")
			checks := journalEntriesWithPath(mockJournal(ctx, namespace.Name, nemoMockName), "/v1/checks")
			Expect(len(checks)).To(BeNumerically(">=", 2),
				"both guardrail phases must call out, got %d callouts", len(checks))
			for _, entry := range checks {
				auth, ok := requestHeaders(entry)["authorization"].(string)
				Expect(ok).To(BeTrue(),
					"a guardrail callout passed no bearer credential: %v", entry)
				Expect(strings.HasPrefix(auth, "Bearer ")).To(BeTrue(),
					"the guarded headers filter must have stripped the caller's credential: %q", auth)
				token := strings.TrimPrefix(auth, "Bearer ")
				Expect(strings.Split(token, ".")).To(HaveLen(3),
					"the credential must be the projected service-account JWT: %q", token)
			}
		})
})

// ---------------------------------------------------------------------------
// Assertion and access helpers
// ---------------------------------------------------------------------------

func toAny(items []string) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		out = append(out, item)
	}
	return out
}

// cfgGet reads a rendered settings key from a filter entry and fails with the
// filter's type when it is absent.
func cfgGet(filter map[string]any, key string) any {
	GinkgoHelper()
	value, ok := filter[key]
	ExpectWithOffset(1, ok).To(BeTrue(),
		"rendered filter %v is missing %q", filter["filter"], key)
	return value
}

// expectInOrder asserts that the chain's filters carry the given filter
// types in exactly this order — the upstream chains' order is part of what
// the fixtures promise to have preserved.
func expectInOrder(filters []map[string]any, want ...string) {
	GinkgoHelper()
	collected := make([]string, 0, len(filters))
	for _, filter := range filters {
		filterType, ok := filter["filter"].(string)
		if !ok {
			Fail(fmt.Sprintf("rendered filter entry %q has no string filter type (%v)",
				filter["name"], filter["filter"]))
		}
		collected = append(collected, filterType)
	}
	Expect(collected).To(Equal(want))
}

// projectedFilePath mirrors the controller's file-path derivation for a keyed
// source (filerefs.go filePath): the chain files root, the namespace, the
// source name, and the selected key.
func projectedFilePath(chain, namespace, source, key string) string {
	return fmt.Sprintf("/var/run/praxis/filter-chains/%s/files/%s/%s/%s", chain, namespace, source, key)
}

// readChainFilters reads the published configuration for the Proxy at key
// and returns the named chain's filters as decoded documents. Fails the spec
// on a missing publication, chain, or filters list.
func readChainFilters(key client.ObjectKey, chain string) []map[string]any {
	GinkgoHelper()
	doc := readConfigDocument(key)
	chains, ok := doc["filter_chains"].([]any)
	ExpectWithOffset(1, ok).To(BeTrue(), "published config has no filter_chains")
	for _, raw := range chains {
		entry, ok := raw.(map[string]any)
		ExpectWithOffset(1, ok).To(BeTrue(), "filter chain entry is not a map")
		if entry["name"] != chain {
			continue
		}
		rawFilters, ok := entry["filters"].([]any)
		ExpectWithOffset(1, ok).To(BeTrue(), "chain %q has no filters", chain)
		filters := make([]map[string]any, 0, len(rawFilters))
		for _, rawFilter := range rawFilters {
			filter, ok := rawFilter.(map[string]any)
			ExpectWithOffset(1, ok).To(BeTrue(), "filter entry is not a map")
			filters = append(filters, filter)
		}
		return filters
	}
	Fail(fmt.Sprintf("published config has no chain %q", chain))
	return nil
}

// readConfigDocument reads the ConfigMap the Proxy's Deployment mounts as
// its configuration and decodes config.yaml into generic documents.
func readConfigDocument(key client.ObjectKey) map[string]any {
	GinkgoHelper()
	ctx := context.Background()
	deployment := &appsv1.Deployment{}
	ExpectWithOffset(1, k8sClient.Get(ctx, key, deployment)).To(Succeed())
	configName := configVolumeConfigMapName(deployment)
	ExpectWithOffset(1, configName).NotTo(BeEmpty())
	config := &corev1.ConfigMap{}
	ExpectWithOffset(1, k8sClient.Get(ctx, client.ObjectKey{
		Namespace: key.Namespace, Name: configName,
	}, config)).To(Succeed())
	var doc map[string]any
	ExpectWithOffset(1, yaml.Unmarshal([]byte(config.Data["config.yaml"]), &doc)).To(Succeed())
	return doc
}

// expectNoFileURIs fails when any string in the rendered filters still
// carries a praxis:// URI: every file reference must have been rewritten to
// its projected path before publication.
func expectNoFileURIs(filters []map[string]any) {
	GinkgoHelper()
	var violations []string
	var walk func(v any, where string)
	walk = func(v any, where string) {
		switch decoded := v.(type) {
		case map[string]any:
			for key, value := range decoded {
				walk(value, where+"."+key)
			}
		case []any:
			for i, value := range decoded {
				walk(value, fmt.Sprintf("%s[%d]", where, i))
			}
		case string:
			if strings.HasPrefix(decoded, "praxis://") {
				violations = append(violations, fmt.Sprintf("%s: %s", where, decoded))
			}
		}
	}
	for i, filter := range filters {
		walk(filter, fmt.Sprintf("filters[%d] (%v)", i, filter["name"]))
	}
	if len(violations) > 0 {
		Fail(fmt.Sprintf("unresolved praxis:// file URIs in the published config: %s",
			strings.Join(violations, ", ")))
	}
}

// expectVolumeForPath asserts the Proxy's Deployment projects the source
// backing file read-only. secret selects a Secret source (else the source is
// a ConfigMap); dataKey is the single projected key, mounted as itself. The
// volume's defaultMode is asserted explicitly: the controller renders 0644
// so the runtime user can read the projection.
func expectVolumeForPath(key client.ObjectKey, file, source string, secret bool, dataKey string) {
	GinkgoHelper()
	ctx := context.Background()
	deployment := &appsv1.Deployment{}
	ExpectWithOffset(1, k8sClient.Get(ctx, key, deployment)).To(Succeed())

	var mount *corev1.VolumeMount
	for i := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
		candidate := &deployment.Spec.Template.Spec.Containers[0].VolumeMounts[i]
		if candidate.MountPath == filepath.Dir(file) {
			mount = candidate
			break
		}
	}
	if mount == nil {
		Fail(fmt.Sprintf("Deployment for %s mounts nothing at the projection directory %s",
			key, filepath.Dir(file)))
	}
	ExpectWithOffset(1, mount.ReadOnly).To(BeTrue(), "file projections must mount read-only")

	var volume *corev1.Volume
	for i := range deployment.Spec.Template.Spec.Volumes {
		if deployment.Spec.Template.Spec.Volumes[i].Name == mount.Name {
			volume = &deployment.Spec.Template.Spec.Volumes[i]
			break
		}
	}
	if volume == nil {
		Fail(fmt.Sprintf("Deployment for %s has no volume named %q for the mount at %s",
			key, mount.Name, mount.MountPath))
	}
	wantItems := []corev1.KeyToPath{{Key: dataKey, Path: dataKey}}
	if secret {
		ExpectWithOffset(1, volume.Secret).NotTo(BeNil(),
			"volume for %s must be a Secret projection", filepath.Dir(file))
		ExpectWithOffset(1, volume.Secret.SecretName).To(Equal(source))
		ExpectWithOffset(1, volume.Secret.Items).To(Equal(wantItems))
		ExpectWithOffset(1, volume.Secret.DefaultMode).NotTo(BeNil())
		ExpectWithOffset(1, *volume.Secret.DefaultMode).To(Equal(int32(0o644)))
	} else {
		ExpectWithOffset(1, volume.ConfigMap).NotTo(BeNil(),
			"volume for %s must be a ConfigMap projection", filepath.Dir(file))
		ExpectWithOffset(1, volume.ConfigMap.Name).To(Equal(source))
		ExpectWithOffset(1, volume.ConfigMap.Items).To(Equal(wantItems))
		ExpectWithOffset(1, volume.ConfigMap.DefaultMode).NotTo(BeNil())
		ExpectWithOffset(1, *volume.ConfigMap.DefaultMode).To(Equal(int32(0o644)))
	}
}

// expectTokenProjection asserts the Deployment carries the projected
// service-account-token volume mounted at the token's directory, with the
// kubelet-rotatable lifetime the reference deployment uses (mountNemoAuth:
// expirationSeconds 3600, no audience).
func expectTokenProjection(key client.ObjectKey, tokenPath string) {
	GinkgoHelper()
	ctx := context.Background()
	deployment := &appsv1.Deployment{}
	ExpectWithOffset(1, k8sClient.Get(ctx, key, deployment)).To(Succeed())

	mountDir := filepath.Dir(tokenPath)
	var mount *corev1.VolumeMount
	for i := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
		candidate := &deployment.Spec.Template.Spec.Containers[0].VolumeMounts[i]
		if candidate.MountPath == mountDir {
			mount = candidate
			break
		}
	}
	if mount == nil {
		Fail(fmt.Sprintf("Deployment for %s mounts nothing at %s", key, mountDir))
	}
	ExpectWithOffset(1, mount.ReadOnly).To(BeTrue())

	var volume *corev1.Volume
	for i := range deployment.Spec.Template.Spec.Volumes {
		if deployment.Spec.Template.Spec.Volumes[i].Name == mount.Name {
			volume = &deployment.Spec.Template.Spec.Volumes[i]
			break
		}
	}
	if volume == nil {
		Fail(fmt.Sprintf("Deployment for %s has no volume named %q for the service-account token mount",
			key, mount.Name))
	}
	ExpectWithOffset(1, volume.Projected).NotTo(BeNil())
	ExpectWithOffset(1, volume.Projected.Sources).To(HaveLen(1))
	token := volume.Projected.Sources[0].ServiceAccountToken
	ExpectWithOffset(1, token).NotTo(BeNil())
	ExpectWithOffset(1, token.Path).To(Equal("token"))
	ExpectWithOffset(1, token.ExpirationSeconds).NotTo(BeNil())
	ExpectWithOffset(1, *token.ExpirationSeconds).To(Equal(int64(3600)))
}

// checkMountedFileInPod affirms the file resolved in the rendered config is
// a real file in the running container with the expected content, readable
// by the runtime user: the exec runs as the container's own user (the
// Praxis image runs non-root), so the read itself is the permission check.
// The praxis-ai build reads some of these files at initialization, but
// lazily-selected files only open at request time, which is why the fixtures
// check the mounts explicitly.
func checkMountedFileInPod(ctx context.Context, namespace, path, wantContent string) {
	GinkgoHelper()
	pod := solePraxisPod(ctx, namespace)
	digest := sha256.Sum256([]byte(wantContent))
	script := fmt.Sprintf("test -r %s && sha256sum < %s", strconv.Quote(path), strconv.Quote(path))
	stdout, stderr, err := execInPraxisPod(ctx, namespace, pod, "/bin/sh", "-c", script)
	if err != nil {
		listing := ""
		if _, out, listErr := execInPraxisPod(ctx, namespace, pod,
			"/bin/sh", "-c", "ls -l "+strconv.Quote(filepath.Dir(path))); listErr == nil {
			listing = out
		}
		Fail(fmt.Sprintf(
			"file %s missing or unreadable to the runtime user in pod %s (exit %v, stderr %q); directory listing: %s",
			path, pod, err, stderr, listing))
	}
	// sha256sum reading stdin reports "<digest>  -"; the hash is the first
	// field.
	fields := strings.Fields(stdout)
	ExpectWithOffset(1, fields).ToNot(BeEmpty(),
		"sha256sum of %s in pod %s produced no output", path, pod)
	ExpectWithOffset(1, fields[0]).To(Equal(hex.EncodeToString(digest[:])),
		"mounted content of %s in pod %s differs from the expected bytes", path, pod)
}

// checkMountedTokenInPod asserts the projected service-account token is
// readable and looks like a Kubernetes-issued JWT: three base64url segments.
// The API server issues and rotates the exact bytes, so — unlike the
// ConfigMap and Secret sources — the fixture checks the token's shape, not
// fixed content.
func checkMountedTokenInPod(ctx context.Context, namespace, path string) {
	GinkgoHelper()
	pod := solePraxisPod(ctx, namespace)
	stdout, _, err := execInPraxisPod(ctx, namespace, pod, "/bin/sh", "-c",
		fmt.Sprintf("test -r %s && cat %s", strconv.Quote(path), strconv.Quote(path)))
	ExpectWithOffset(1, err).NotTo(HaveOccurred(),
		"token %s must be readable by the runtime user", path)
	segments := strings.Split(strings.TrimSpace(stdout), ".")
	ExpectWithOffset(1, segments).To(HaveLen(3),
		"a Kubernetes JWT has three dot-separated segments, got %q", stdout)
	for _, segment := range segments {
		ExpectWithOffset(1, segment).To(MatchRegexp(`^[A-Za-z0-9_-]+$`),
			"token segment is not base64url-encoded: %q", segment)
	}
}

// solePraxisPod returns the single ready Praxis pod of a fixture namespace.
// Each fixture runs exactly one Proxy with one replica.
func solePraxisPod(ctx context.Context, namespace string) string {
	GinkgoHelper()
	pods := &corev1.PodList{}
	ExpectWithOffset(1, k8sClient.List(ctx, pods, client.InNamespace(namespace))).To(Succeed())
	ready := []string{}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
			continue
		}
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == "praxis" && status.Ready {
				ready = append(ready, pod.Name)
			}
		}
	}
	ExpectWithOffset(1, ready).To(HaveLen(1),
		"expected exactly one ready praxis pod in %s, found %v", namespace, ready)
	return ready[0]
}

// execInPraxisPod runs command in the Praxis container through the API
// server's exec subresource, as the container's own (non-root) user.
func execInPraxisPod(ctx context.Context, namespace, pod string, command ...string) (string, string, error) {
	GinkgoHelper()
	request := coreClient.RESTClient().Post().
		Resource("pods").
		Namespace(namespace).
		Name(pod).
		SubResource("exec")
	request.VersionedParams(&corev1.PodExecOptions{
		Container: "praxis",
		Command:   command,
		Stdout:    true,
		Stderr:    true,
	}, k8sscheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(restConfig, "POST", request.URL())
	if err != nil {
		return "", "", fmt.Errorf("build exec: %w", err)
	}
	var stdout, stderr bytes.Buffer
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return stdout.String(), stderr.String(), err
}

// ---------------------------------------------------------------------------
// Request and mock-journal helpers
// ---------------------------------------------------------------------------

// requestThroughProxy posts one JSON request through a proxy's Service from
// an ephemeral curl pod and returns the decoded answer document. headers are
// raw curl -H values, so a spec controls the exact credential forms the
// chains strip. curl's own retries absorb the window where the proxy
// Service's endpoints are still programming right after rollout; the outer
// Eventually retries a failed pod or a non-JSON answer wholesale, so a
// half-programmed cluster cannot fail the spec on a single bad attempt.
func requestThroughProxy(
	ctx context.Context, namespace, proxy string, headers []string, path, body string,
) map[string]any {
	GinkgoHelper()
	clientImage := os.Getenv("E2E_CLIENT_IMAGE")
	ExpectWithOffset(1, clientImage).NotTo(BeEmpty(),
		"set E2E_CLIENT_IMAGE to an HTTP client image available to the cluster")
	url := fmt.Sprintf("http://%s.%s.svc.cluster.local:%d%s",
		proxy, namespace, proxyInitialPort, path)
	curlArgs := []string{
		"curl", "-sS", "--max-time", "10", "--connect-timeout", "5",
		"--retry", "5", "--retry-delay", "1", "--retry-all-errors", "--retry-connrefused",
		"-X", "POST", "-H", "Content-Type: application/json",
	}
	headerArgs := make([]string, 0, 2*len(headers))
	for _, header := range headers {
		headerArgs = append(headerArgs, "-H", header)
	}
	args := slices.Concat(curlArgs, headerArgs, []string{url, "-d", body})

	var document map[string]any
	Eventually(func(gom Gomega, ctx context.Context) {
		_, out := runCurlPod(ctx, namespace, clientImage, nil, args...)
		var decoded map[string]any
		err := json.Unmarshal([]byte(out), &decoded)
		gom.Expect(err).NotTo(HaveOccurred(),
			"answer through %s is not a JSON object: %s", proxy, out)
		document = decoded
	}).WithContext(ctx).WithTimeout(3 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
	return document
}

// echoedRequest returns the "_request" a mock answer embedded: the request
// exactly as the upstream received it, after every chain ran to it.
func echoedRequest(doc map[string]any) map[string]any {
	GinkgoHelper()
	request, ok := doc["_request"].(map[string]any)
	ExpectWithOffset(1, ok).To(BeTrue(), "answer %v embeds no _request", doc)
	return request
}

// requestHeaders returns the lowercased header map a recorded request
// carries.
func requestHeaders(request map[string]any) map[string]any {
	GinkgoHelper()
	headers, ok := request["headers"].(map[string]any)
	ExpectWithOffset(1, ok).To(BeTrue(), "recorded request %v carries no headers", request)
	return headers
}

// requestBody returns the object body a recorded request carries.
func requestBody(request map[string]any) map[string]any {
	GinkgoHelper()
	body, ok := request["body"].(map[string]any)
	ExpectWithOffset(1, ok).To(BeTrue(), "recorded request %v carries no object body", request)
	return body
}

// chatMessageContent reads choices[0].message.content off a Chat Completion
// document — the assistant answer text the specs assert on.
func chatMessageContent(doc map[string]any) any {
	GinkgoHelper()
	choices, ok := doc["choices"].([]any)
	ExpectWithOffset(1, ok && len(choices) > 0).To(BeTrue(), "answer %v has no choices", doc)
	choice, ok := choices[0].(map[string]any)
	ExpectWithOffset(1, ok).To(BeTrue(), "choice %v is not an object", choices[0])
	message, ok := choice["message"].(map[string]any)
	ExpectWithOffset(1, ok).To(BeTrue(), "choice %v has no message object", choice)
	content, ok := message["content"]
	ExpectWithOffset(1, ok).To(BeTrue(), "message %v has no content", message)
	return content
}

// chatFinishReason reads choices[0].finish_reason off a Chat Completion
// document — where the finish reason lives (on the choice, beside the
// message): its presence proves the translated answer carried Chat
// Completion choice semantics, not leaked Messages fields.
func chatFinishReason(doc map[string]any) any {
	GinkgoHelper()
	choices, ok := doc["choices"].([]any)
	ExpectWithOffset(1, ok && len(choices) > 0).To(BeTrue(), "answer %v has no choices", doc)
	choice, ok := choices[0].(map[string]any)
	ExpectWithOffset(1, ok).To(BeTrue(), "choice %v is not an object", choices[0])
	finish, ok := choice["finish_reason"]
	ExpectWithOffset(1, ok).To(BeTrue(), "choice %v has no finish_reason", choice)
	return finish
}

// contentText reads content[0].text from a Messages response or from the
// translated body such a request recorded — the block form both directions
// of the translation share.
func contentText(holder map[string]any) any {
	GinkgoHelper()
	content, ok := holder["content"].([]any)
	ExpectWithOffset(1, ok && len(content) > 0).To(BeTrue(), "document %v has no content blocks", holder)
	block, ok := content[0].(map[string]any)
	ExpectWithOffset(1, ok).To(BeTrue(), "content block %v is not an object", content[0])
	value, ok := block["text"]
	ExpectWithOffset(1, ok).To(BeTrue(), "content block %v has no text", block)
	return value
}

// firstMessageContent reads body.messages[0].content from a recorded
// request — how every fixture-shaped chat completion body reaches the
// upstream.
func firstMessageContent(request map[string]any) any {
	GinkgoHelper()
	messages, ok := requestBody(request)["messages"].([]any)
	ExpectWithOffset(1, ok && len(messages) > 0).To(BeTrue(), "request %v has no messages", request)
	first, ok := messages[0].(map[string]any)
	ExpectWithOffset(1, ok).To(BeTrue(), "first message %v is not an object", messages[0])
	value, ok := first["content"]
	ExpectWithOffset(1, ok).To(BeTrue(), "first message %v has no content", first)
	return value
}

// messagesContentText reads body.messages[0].content[0].text from a
// recorded request — the block form the chat→Messages translation writes.
func messagesContentText(request map[string]any) any {
	GinkgoHelper()
	messages, ok := requestBody(request)["messages"].([]any)
	ExpectWithOffset(1, ok && len(messages) > 0).To(BeTrue(), "request %v has no messages", request)
	first, ok := messages[0].(map[string]any)
	ExpectWithOffset(1, ok).To(BeTrue(), "first message %v is not an object", messages[0])
	return contentText(first)
}

// soleMockPod returns the single running mock backend pod in the fixture
// namespace, found by its name label.
func soleMockPod(ctx context.Context, namespace, name string) string {
	GinkgoHelper()
	pods := &corev1.PodList{}
	ExpectWithOffset(1, k8sClient.List(ctx, pods,
		client.InNamespace(namespace), client.MatchingLabels(mockPodLabels(name)))).To(Succeed())
	running := []string{}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning {
			running = append(running, pod.Name)
		}
	}
	ExpectWithOffset(1, running).To(HaveLen(1),
		"expected exactly one running %s mock pod in %s, found %v", name, namespace, running)
	return running[0]
}

// mockJournal returns the requests a mock backend recorded: every pod log
// line is one JSON record of the request the mock served (the journal
// contract in mockScript's module docstring).
func mockJournal(ctx context.Context, namespace, name string) []map[string]any {
	GinkgoHelper()
	pod := soleMockPod(ctx, namespace, name)
	logs, err := coreClient.Pods(namespace).
		GetLogs(pod, &corev1.PodLogOptions{Container: "mock"}).DoRaw(ctx)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "read %s mock pod logs", pod)
	entries := []map[string]any{}
	for line := range strings.SplitSeq(string(logs), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		entry := map[string]any{}
		err := json.Unmarshal([]byte(line), &entry)
		ExpectWithOffset(1, err).To(Succeed(),
			"mock journal line is not a JSON record: %q", line)
		entries = append(entries, entry)
	}
	ExpectWithOffset(1, entries).NotTo(BeEmpty(), "%s mock pod %s logged no requests", name, pod)
	return entries
}

// lastJournalEntry returns the last recorded request whose path matches.
// The last record is the one that satisfied the caller's latest attempt;
// earlier ones are abandoned client retries.
func lastJournalEntry(entries []map[string]any, path string) map[string]any {
	GinkgoHelper()
	for _, entry := range slices.Backward(entries) {
		if recorded, ok := entry["path"].(string); ok && recorded == path {
			return entry
		}
	}
	Fail(fmt.Sprintf("no recorded request with path %q among %d journal records",
		path, len(entries)))
	return nil
}

// journalEntriesWithPath narrows a journal to the records whose path
// matches.
func journalEntriesWithPath(entries []map[string]any, path string) []map[string]any {
	GinkgoHelper()
	matching := []map[string]any{}
	for _, entry := range entries {
		if recorded, ok := entry["path"].(string); ok && recorded == path {
			matching = append(matching, entry)
		}
	}
	return matching
}
