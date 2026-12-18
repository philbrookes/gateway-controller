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
         Authorization header is journaled as a one-way fingerprint
         (see record), proving the guardrail callouts present the
         projected service-account token as a bearer credential without
         the live token ever reaching the journal.

Every request is also logged to stdout as one JSON line with the full
recorded request, so pod logs double as a request journal for scenarios
where the response body cannot carry the echo back (translated
responses drop unknown fields). In nemo mode the journal never carries
the bearer credential itself: record reduces each Authorization field
value to "Bearer sha256:<digest of the raw credential>", and assertions
prove the credential's identity by comparing that digest with one
computed from the mounted token file. Repeated header fields are
recorded as lists rather than collapsed, so a duplicated credential
cannot pass for a single one.

Run inside a test fixture container:

    python3 /opt/mock/mock.py echo    # PORT=8080
    python3 /opt/mock/mock.py nemo    # PORT=8443, TLS profile expected
"""

import datetime
import hashlib
import json
import os
import socket
import ssl
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

CHAT_CONTENT = "hello from the mock chat completions backend"
MESSAGES_CONTENT = "hello from the mock messages backend"

NEMO_VERDICT = {"status": "passed", "content": "safe"}


def fingerprint_bearer(value):
    """Reduce an Authorization header to a non-secret record of what it
    carried: a bearer credential becomes "Bearer sha256:<sha256 hex of
    the credential>", anything else "<redacted>". A journal reader learns
    that a credential was presented and can prove its identity by
    comparing the digest with one computed from the expected token —
    never the credential itself."""
    if value.startswith("Bearer "):
        credential = value[len("Bearer "):].encode()
        return "Bearer sha256:" + hashlib.sha256(credential).hexdigest()
    return "<redacted>"


def record(handler, body):
    """Snapshot the inbound request: method, path, headers, parsed body.
    Repeated header fields are kept as a list, so a regression that
    appends a credential instead of replacing the caller's cannot hide
    behind last-write-wins; the consumers assert single string values
    and fail loudly on a list. Handlers whose mode redacts credentials
    (the nemo stand-in receives the caller's live service-account token)
    get every Authorization value reduced to its fingerprint before
    anything is recorded or logged."""
    headers = {}
    for key, value in handler.headers.items():
        key = key.lower()
        if key in headers:
            existing = headers[key]
            if isinstance(existing, list):
                existing.append(value)
            else:
                headers[key] = [existing, value]
        else:
            headers[key] = value
    if getattr(handler, "redact_authorization", False):
        auth = headers.get("authorization")
        if auth is not None:
            if isinstance(auth, list):
                headers["authorization"] = [fingerprint_bearer(v) for v in auth]
            else:
                headers["authorization"] = fingerprint_bearer(auth)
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

    # True in handlers that receive live credentials: everything they
    # record has the Authorization header reduced to a fingerprint.
    redact_authorization = False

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
    redact_authorization = True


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
