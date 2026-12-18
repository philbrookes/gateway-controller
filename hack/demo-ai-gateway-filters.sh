#!/usr/bin/env bash
# Guided demo: the AI Gateway Controller filter chains, end to end (issue
# #94).
#
# This script walks a presenter through the whole story. It creates a kind
# cluster — or reuses one that already exists, or rides the current kubectl
# context — makes sure the gateway-controller manager is deployed, deploys
# the four AI Gateway filter-chain fixtures — the pre-auth "bbr" chain, the
# shared post-auth "ipp" chain with Anthropic translation, the ExternalModel
# chain with its routing overlay and provider credentials, and the NeMo
# guardrail chain with the caller token and service CA — as real Proxy
# resources in one namespace, waits until every proxy reports Ready (a
# fresh Praxis pod loaded the generated config and completed filter
# initialization), prints each generated config.yaml the controller
# published, and drives one request through every route.
#
# Every route terminates in a mocked upstream backend, so the demo proves
# responses are served as expected: a mock "echo" backend returns canned
# Chat Completions and Anthropic Messages documents that embed the request
# they answered, and a mock TLS NeMo service answers every guardrail check
# with the "passed" verdict. Each proof asserts the caller-visible response:
# the translated round trips, the resolver's short-model rewrite, the
# injected provider credentials, the stripped caller credentials, and the
# guarded callout carrying the projected service-account token.
#
# The walkthrough pauses between stages — press Enter to continue — and
# prompts for the fields a presenter is most likely to tune, each answered
# with a default by just pressing Enter. A run without a terminal on stdin
# skips every prompt and pause and takes the defaults; DEMO_ASSUME_TTY=1
# keeps the prompts alive on piped stdin. When the demo finishes it offers
# to tidy up: delete the demo namespace and, only if this run created it,
# the kind cluster (DEMO_CLEANUP overrides the offer).
#
# The fixtures are transcriptions of opendatahub-io/ai-gateway-controller at
# revision b7e45abfdda77f768bc65453190bd4e5830435f5; see
# test/e2e/proxy_ai_gateway_chains_test.go for the spec that asserts them.
#
# Requires: kind, kubectl, make, python3, openssl, and podman or docker.
# Creating a new cluster builds and deploys the manager from this checkout
# and installs MetalLB from upstream, so it needs network access too.
#
# Knobs (all optional):
#   DEMO_CLUSTER_MODE    auto | new | existing | current (default auto:
#                        ask when interactive; otherwise reuse an existing
#                        kind cluster, creating one only if none exists)
#   DEMO_CLUSTER_NAME    kind cluster to create or reuse; default
#                        gateway-controller-demo when creating, the dev
#                        cluster (or the first kind cluster found) when
#                        reusing
#   DEMO_CLEANUP         auto | always | never (default auto: ask when
#                        interactive, otherwise print the commands and
#                        clean up nothing)
#   DEMO_ASSUME_TTY=1    read prompts and pauses from stdin without a tty
#   DEMO_NAMESPACE       demo namespace (default praxis-aigw-demo)
#   DEMO_NAMESPACE_REPLACE=1  replace an existing demo namespace without
#                        asking; without it an interactive run still asks,
#                        and an unattended run refuses and exits
#   PRAXIS_AI_IMAGE      Praxis data-plane image (digest-pinned default)
#   E2E_MOCK_IMAGE       python image for the mocked upstreams
#   E2E_CLIENT_IMAGE     curl image for the demo requests
#   DEMO_WAIT_TIMEOUT    how long to wait for proxies to report Ready
#   DEMO_SKIP_REQUESTS=1 stop after the config dump

set -euo pipefail

# The JSON proofs lean on `assert`; under PYTHONOPTIMIZE the interpreter
# strips those, and the demo could report success for a wrong answer.
# Scrub it for every proof this script runs.
unset PYTHONOPTIMIZE

# ---------------------------------------------------------------------------
# Guided-walkthrough scaffolding: narration helpers, prompts with defaults,
# pauses, cluster selection, and a kubectl wrapper that aims every call at
# the chosen cluster without touching the caller's current-context.
# ---------------------------------------------------------------------------

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [[ -t 1 && -z "${NO_COLOR:-}" ]]; then
    C_RESET=$'\033[0m' C_DIM=$'\033[2m' C_BOLD=$'\033[1m'
    C_CYAN=$'\033[36m' C_GREEN=$'\033[32m'
else
    C_RESET='' C_DIM='' C_BOLD='' C_CYAN='' C_GREEN=''
fi

is_interactive() { [[ "${DEMO_ASSUME_TTY:-0}" == "1" || -t 0 ]]; }

say() { printf '%s\n' "$*"; }
step() { say "${C_BOLD}${C_CYAN}=== ${*} ===${C_RESET}"; }
note() { printf '%s%s%s\n' "$C_DIM" "note: ${*}" "$C_RESET" >&2; }
done_line() { say "${C_GREEN}${*}${C_RESET}"; }

# pause_demo holds the stage until Enter so the presenter can talk through
# what just landed, or what is about to run. Skipped without a tty.
pause_demo() {
    local reply
    if is_interactive; then
        printf '%s' "${C_DIM}[Enter to continue]${C_RESET} " >&2
        read -r reply || true
        # a tty echoes the caller's Enter; a pipe does not, so end the
        # prompt line there to keep captured transcripts readable
        [[ -t 0 ]] || printf '\n' >&2
    fi
}

# ask VAR 'prompt' 'default' sets VAR from stdin. Prompts go to stderr so
# piping stdout to tee keeps the transcript narrative-only. Empty input or
# EOF takes the default; non-interactive runs take the default silently.
ask() {
    local var="$1" prompt="$2" default="$3" reply=""
    if is_interactive; then
        printf '%s [%s]: ' "$prompt" "$default" >&2
        read -r reply || true
        reply="${reply:-$default}"
        [[ -t 0 ]] || printf '\n' >&2
    else
        reply="$default"
    fi
    printf -v "$var" '%s' "$reply"
}

# ask_yesno 'question' yes|no returns 0 when the answer (or default) is yes.
ask_yesno() {
    local question="$1" default="${2:-yes}" reply="" hint="[y/N]"
    if [[ "$default" == "yes" ]]; then hint="[Y/n]"; fi
    if is_interactive; then
        printf '%s %s ' "$question" "$hint" >&2
        read -r reply || true
        reply="${reply:-$default}"
        [[ -t 0 ]] || printf '\n' >&2
    else
        reply="$default"
    fi
    case "$reply" in
        [yY] | [yY][eE][sS]) return 0 ;;
        *) return 1 ;;
    esac
}

# Every kubectl in the walkthrough routes through here. KCONTEXT is the kind
# context of the chosen cluster, or empty to use the caller's current one.
KCONTEXT=""
kubectl() {
    if [[ -n "$KCONTEXT" ]]; then
        command kubectl --context "$KCONTEXT" "$@"
    else
        command kubectl "$@"
    fi
}

# ---------------------------------------------------------------------------
# Knobs.
# ---------------------------------------------------------------------------

NS="${DEMO_NAMESPACE:-praxis-aigw-demo}"
IMAGE="${PRAXIS_AI_IMAGE:-ghcr.io/praxis-proxy/ai@sha256:4b3083540584114588a792e2d5024d560eb54b9579ac700ee46eebb457be682e}"
MOCK_IMAGE="${E2E_MOCK_IMAGE:-docker.io/library/python@sha256:6bc28f6cfba85a85d34966da658f646347947ed5b8d39bfc66360dc7c4ea19fd}"
CLIENT_IMAGE="${E2E_CLIENT_IMAGE:-curlimages/curl@sha256:8addc281f0ea517409209f76832b6ddc2cabc3264feb1ebbec2a2521ffad24e4}"
WAIT_TIMEOUT="${DEMO_WAIT_TIMEOUT:-240s}"
CLUSTER_MODE="${DEMO_CLUSTER_MODE:-auto}"
CLUSTER_NAME="${DEMO_CLUSTER_NAME:-}"
CLEANUP="${DEMO_CLEANUP:-auto}"
PROXIES=(pre-auth post-auth external-model guardrails)

case "$CLUSTER_MODE" in
    auto | new | existing | current) ;;
    *)
        echo "DEMO_CLUSTER_MODE must be auto, new, existing, or current" >&2
        exit 2
        ;;
esac
case "$CLEANUP" in
    auto | always | never) ;;
    *)
        echo "DEMO_CLEANUP must be auto, always, or never" >&2
        exit 2
        ;;
esac
case "${DEMO_NAMESPACE_REPLACE:-0}" in
    0 | 1) ;;
    *)
        echo "DEMO_NAMESPACE_REPLACE must be 0 or 1" >&2
        exit 2
        ;;
esac

workdir="$(mktemp -d)"
cluster_created=0
cluster_node_id=""
demo_complete=0
proxy_pid=""
# On an early exit the teardown offer at the end never runs, so say so:
# everything already deployed stays behind for inspection.
cleanup_on_exit() {
    local rc=$?
    rm -rf "$workdir"
    if [[ -n "$proxy_pid" ]]; then
        kill "$proxy_pid" 2>/dev/null || true
    fi
    if ((rc != 0 && demo_complete == 0)); then
        note "the demo stopped early; whatever it had deployed is left in place"
        note "for inspection (namespace '${NS}', cluster '${CLUSTER_NAME:-current}')."
    fi
}
trap cleanup_on_exit EXIT

# delete_demo_namespace NS UID — delete the namespace only while it still
# carries UID, via a server-side deletion precondition. A name-only delete
# can hit a successor namespace that a parallel run created under the same
# name after this run's own namespace went away; kubectl delete has no UID
# flag, so the precondition travels through the raw API behind kubectl
# proxy. The proxy listens on a Unix socket inside a private mktemp
# directory — a loopback TCP port would let every local user send requests
# with this run's kubeconfig credentials — and the DELETE client speaks to
# that socket directly, so a configured http_proxy cannot intercept the
# request.
delete_demo_namespace() {
    local ns="$1" uid="$2" sockdir socket log pid rc=0 current waited
    if [[ -z "$uid" ]]; then
        echo "refusing to delete namespace '$ns' without its UID" >&2
        return 1
    fi
    sockdir="$(mktemp -d)" # mode 0700: only this user can reach the socket
    socket="$sockdir/kube.sock"
    log="$(mktemp)"
    # Launch the proxy with exec from a background subshell, so $! is the
    # proxy process itself: backgrounding the kubectl wrapper function (or
    # a `command kubectl` invocation) can leave $! pointing at a subshell,
    # and kill would then orphan the proxy behind it.
    kubectl_bin="$(command -v kubectl)"
    if [[ -n "$KCONTEXT" ]]; then
        ( exec "$kubectl_bin" --context "$KCONTEXT" proxy --unix-socket="$socket" ) >"$log" 2>/dev/null &
    else
        ( exec "$kubectl_bin" proxy --unix-socket="$socket" ) >"$log" 2>/dev/null &
    fi
    pid=$!
    proxy_pid="$pid" # reaped by the EXIT trap if this function is interrupted
    # Wait for the socket to appear rather than parsing the proxy's log
    # line, whose shape differs between TCP and Unix modes.
    for _ in {1..50}; do
        [[ -S "$socket" ]] && break
        kill -0 "$pid" 2>/dev/null || break
        sleep 0.1
    done
    if [[ ! -S "$socket" ]]; then
        echo "could not start kubectl proxy for the preconditioned delete" >&2
        kill "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
        proxy_pid=""
        rm -rf "$sockdir" "$log"
        return 1
    fi
    python3 - "$socket" "$ns" "$uid" <<'PY' || rc=$?
import http.client, json, socket, sys

sock_path, ns, uid = sys.argv[1], sys.argv[2], sys.argv[3]


class UnixHTTPConnection(http.client.HTTPConnection):
    """HTTP over the proxy's Unix socket: no TCP port to share with
    other local users, and no environment proxy can intercept it."""

    def __init__(self, path):
        super().__init__("localhost", timeout=30)
        self._path = path

    def connect(self):
        conn = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        conn.connect(self._path)
        self.sock = conn


conn = UnixHTTPConnection(sock_path)
conn.request(
    "DELETE",
    "/api/v1/namespaces/%s" % ns,
    body=json.dumps({
        "apiVersion": "v1",
        "kind": "DeleteOptions",
        "preconditions": {"uid": uid},
    }),
    headers={"Content-Type": "application/json"},
)
resp = conn.getresponse()
payload = resp.read().decode(errors="replace")
conn.close()
if not 200 <= resp.status < 300:
    sys.exit("namespace delete rejected (HTTP %d): %s"
             % (resp.status, payload))
PY
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
    proxy_pid=""
    rm -rf "$sockdir" "$log"
    if ((rc != 0)); then
        return "$rc"
    fi
    # The API delete is asynchronous; wait out the termination the way
    # `kubectl delete --wait=true` would have — but by identity, not
    # name: a successor namespace created under the same name must not
    # restart (and eventually time out) the wait.
    waited=0
    while ((waited < ${WAIT_TIMEOUT%s})); do
        if ! current="$(kubectl get namespace "$ns" \
                --ignore-not-found -o jsonpath='{.metadata.uid}' 2>/dev/null)"; then
            echo "could not check whether namespace '$ns' is gone" >&2
            return 1
        fi
        if [[ -z "$current" || "$current" != "$uid" ]]; then
            return 0
        fi
        sleep 1
        waited=$((waited + 1))
    done
    echo "namespace '$ns' did not disappear within $WAIT_TIMEOUT" >&2
    return 1
}

# verify_namespace NS UID — abort when the namespace no longer carries UID:
# a parallel run that replaced it mid-walkthrough must not receive this
# run's fixture writes. Each check bounds (it cannot eliminate) the
# check-then-act race, and every deployment step re-verifies.
verify_namespace() {
    local ns="$1" uid="$2" current
    if ! current="$(kubectl get namespace "$ns" \
            --ignore-not-found -o jsonpath='{.metadata.uid}' 2>/dev/null)" \
        || [[ -z "$current" ]]; then
        echo "namespace '$ns' disappeared mid-run; refusing to continue" >&2
        return 1
    fi
    if [[ "$current" != "$uid" ]]; then
        echo "namespace '$ns' was replaced mid-run (UID changed from the one" >&2
        echo "this run created); refusing to continue" >&2
        return 1
    fi
}

# ---------------------------------------------------------------------------
# The walkthrough.
# ---------------------------------------------------------------------------

step "Praxis AI Gateway: filter chains, demoed end to end"
say "This walkthrough deploys the four AI Gateway filter-chain fixtures as"
say "real Proxy resources, waits for the controller to render each one's"
say "configuration, shows that configuration, and serves one request through"
say "every route against a mocked upstream, proving what each filter chain"
say "did to the request and to the answer:"
say "  1. pre-auth        headers and url rewrite in front of the router"
say "  2. post-auth       identity guard plus Anthropic translation"
say "  3. external-model  routing overlay plus provider credentials"
say "  4. guardrails      NeMo guardrails around a projected token"
pause_demo

# --- the cluster ------------------------------------------------------------
step "Cluster"
say "First, a Kubernetes cluster with the gateway-controller manager running."

# The cluster inventory comes from kind itself, not the kubeconfig: a kind
# cluster whose `kind-<name>` context is missing still exists, and treating
# it as absent would let a `new`-mode run claim to have created — and later
# offer to delete — a cluster that `make kind-up` actually reused. The
# kubeconfig contexts still pick the default cluster name, because a
# cluster without a context cannot be used without regenerating one.
kind_clusters=()
if command -v kind >/dev/null 2>&1; then
    # Resolve the provider exactly as `make kind-up` does — the same
    # engine must serve discovery, creation, and teardown, or a
    # CONTAINER_ENGINE the demo cannot see makes it list clusters from
    # the wrong provider and reject a live cluster as absent. An explicit
    # KIND_EXPERIMENTAL_PROVIDER stays the override.
    if [[ -n "${KIND_EXPERIMENTAL_PROVIDER:-}" ]]; then
        kind_provider="$KIND_EXPERIMENTAL_PROVIDER"
    else
        kind_provider="$(basename "$(cd "$repo_root" \
            && make -s --no-print-directory print-container-engine 2>/dev/null \
            || command -v podman || command -v docker || echo unknown)")"
    fi
    mapfile -t kind_clusters < <(
        KIND_EXPERIMENTAL_PROVIDER="$kind_provider" kind get clusters 2>/dev/null)
fi
kubeconfig_kind_names=()
mapfile -t kubeconfig_kind_names < <(kubectl config get-contexts -o name | sed -n 's/^kind-//p')
have_kind_cluster() {
    local candidate="$1" name
    for name in "${kind_clusters[@]}"; do
        if [[ "$name" == "$candidate" ]]; then return 0; fi
    done
    return 1
}

# cluster_control_plane_id NAME — the provider container ID of the
# cluster's control-plane node: the instance identity of the cluster,
# which a replacement cluster created under the same name cannot inherit.
cluster_control_plane_id() {
    local engine
    engine="$(command -v "${kind_provider:-}" 2>/dev/null)" || return 1
    "$engine" ps --format '{{.ID}} {{.Names}}' 2>/dev/null \
        | awk -v n="$1-control-plane" '$2 == n {print $1}'
}

# The default reuse candidate must be both live (kind lists it) and
# usable (a kubeconfig context exists for it): a stale context must not
# be the default while a live, contextualized cluster sits unused, and a
# live cluster without a context cannot be reached at all.
preferred_existing=""
if ((${#kubeconfig_kind_names[@]})); then
    for name in "${kubeconfig_kind_names[@]}"; do
        if ! have_kind_cluster "$name"; then
            continue
        fi
        if [[ -z "$preferred_existing" ]]; then
            preferred_existing="$name"
        fi
        if [[ "$name" == "gateway-controller-dev" ]]; then
            preferred_existing="$name"
            break
        fi
    done
fi
if [[ -z "$preferred_existing" ]] && ((${#kind_clusters[@]})); then
    preferred_existing="${kind_clusters[0]}"
fi

case "$CLUSTER_MODE" in
    auto)
        if is_interactive; then
            if ((${#kind_clusters[@]})); then
                say "kind clusters already present on this machine:"
                for name in "${kind_clusters[@]}"; do say "  $name"; done
            fi
            if ask_yesno "Create a brand-new kind cluster for this demo" yes; then
                CLUSTER_MODE=new
            elif ((${#kind_clusters[@]})); then
                CLUSTER_MODE=existing
            else
                CLUSTER_MODE=current
            fi
        elif ((${#kind_clusters[@]})); then
            CLUSTER_MODE=existing
        else
            CLUSTER_MODE=new
        fi
        ;;
esac

case "$CLUSTER_MODE" in
    new)
        ask CLUSTER_NAME "Name for the kind cluster to create" \
            "${CLUSTER_NAME:-gateway-controller-demo}"
        cluster_preexisting=0
        if have_kind_cluster "$CLUSTER_NAME"; then
            cluster_preexisting=1
            note "a kind cluster named '$CLUSTER_NAME' already exists, so this run"
            note "reuses it — and will not offer to delete it at the end"
        fi
        if ((cluster_preexisting)); then
            # Reusing a pre-existing cluster must not silently become a
            # cluster-wide rollout: make kind-up reapplies MetalLB,
            # reconfigures kube-proxy, and (re)deploys the manager. The
            # manager check below decides what happens next; with a
            # manager already running, this run deploys nothing
            # cluster-wide.
            KCONTEXT="kind-$CLUSTER_NAME"
        else
            say "Creating the cluster and deploying the controller onto it:"
            say "make kind-up builds the manager from this checkout, creates the"
            say "kind cluster, installs MetalLB, and waits for the rollout. This"
            say "takes a few minutes ..."
            # setup-kind.sh reports whether it created the cluster or reused
            # an existing one (KIND_CLUSTER_CREATED=0|1). Trust that marker
            # over the inventory snapshot above: another invocation can
            # create the cluster between the snapshot and this call, and
            # only a cluster this run is confirmed to have created may be
            # deleted at the end. A missing marker means the run deletes
            # nothing.
            kind_up_log="$(mktemp)"
            (cd "$repo_root" && make kind-up KIND_CLUSTER_NAME="$CLUSTER_NAME") </dev/null 2>&1 | tee "$kind_up_log"
            cluster_created="$(sed -n 's/^KIND_CLUSTER_CREATED=\([01]\)$/\1/p' "$kind_up_log" | tail -n 1)"
            cluster_created="${cluster_created:-0}"
            rm -f "$kind_up_log"
            if ((cluster_created)); then
                # The instance identity the teardown binding checks: a
                # replacement cluster another invocation creates under
                # the same name carries a different node container.
                cluster_node_id="$(cluster_control_plane_id "$CLUSTER_NAME")" || true
            fi
            KCONTEXT="kind-$CLUSTER_NAME"
        fi
        ;;
    existing)
        if ((!${#kind_clusters[@]})); then
            echo "kind lists no clusters; run with DEMO_CLUSTER_MODE=new" >&2
            echo "to create one, or DEMO_CLUSTER_MODE=current to use the current context" >&2
            exit 2
        fi
        ask CLUSTER_NAME "kind cluster to use" "${CLUSTER_NAME:-$preferred_existing}"
        if ! have_kind_cluster "$CLUSTER_NAME"; then
            echo "kind lists no cluster named '$CLUSTER_NAME'" >&2
            exit 2
        fi
        say "Reusing the existing kind cluster '$CLUSTER_NAME' (the demo never"
        say "deletes a cluster it did not create)."
        KCONTEXT="kind-$CLUSTER_NAME"
        ;;
    current)
        # Pin the context for the rest of the walkthrough: a later context
        # switch by the caller must not redirect later steps or the printed
        # cleanup command to another cluster.
        KCONTEXT="$(kubectl config current-context 2>/dev/null || true)"
        say "Using the current kubectl context '${KCONTEXT:-<none>}', pinned"
        say "for the rest of the walkthrough."
        ;;
esac

if ! kubectl get --raw=/readyz >/dev/null 2>&1; then
    echo "could not reach the Kubernetes API at ${KCONTEXT:-the current context}" >&2
    exit 1
fi

# The demo is the controller rendering configuration for the Proxies, so
# its manager must be up before anything else.
if ! kubectl -n gateway-controller-system get deployment \
        gateway-controller-controller-manager >/dev/null 2>&1; then
    if [[ "$CLUSTER_MODE" == "current" ]]; then
        echo "the current context has no gateway-controller manager deployed;" >&2
        echo "deploy it (make deploy) and rerun, or let the demo create a" >&2
        echo "cluster of its own (DEMO_CLUSTER_MODE=new)" >&2
        exit 1
    fi
    if ((cluster_created)); then
        # This run created the cluster, so retrying the rollout continues
        # this run's own creation; the kind-up deployment failed midway.
        say "No gateway-controller manager on '$CLUSTER_NAME' yet;"
        say "redeploying it (make kind-up) ..."
    elif ! is_interactive; then
        # make kind-up mutates the whole cluster — MetalLB, kube-proxy,
        # the manager — so an unattended run must not roll that out onto
        # a cluster it did not create; the interactive prompt below is
        # the consent.
        echo "no gateway-controller manager on '$CLUSTER_NAME'; an unattended run" >&2
        echo "will not deploy onto a cluster it did not create. Run 'make kind-up" >&2
        echo "KIND_CLUSTER_NAME=$CLUSTER_NAME' by hand, or let the demo create a" >&2
        echo "cluster of its own (DEMO_CLUSTER_MODE=new)" >&2
        exit 1
    elif ! ask_yesno "No gateway-controller manager on '$CLUSTER_NAME' yet; deploy it now (make kind-up)" yes; then
        echo "deploy the manager first (make kind-up), then rerun the demo" >&2
        exit 1
    fi
    (cd "$repo_root" && make kind-up KIND_CLUSTER_NAME="$CLUSTER_NAME") </dev/null
fi
say "Waiting for the controller manager to report Available ..."
kubectl -n gateway-controller-system wait --for=condition=Available \
    deployment/gateway-controller-controller-manager --timeout=300s
done_line "Cluster ready: ${CLUSTER_NAME:-current context} (kubectl context ${KCONTEXT:-unchanged}), manager Available."
pause_demo

# A cluster this run created starts with bare nodes, so its kubelet pulls
# the fixture images — pinned digests, IfNotPresent — from their registries
# as the pods start. The demo deliberately does NOT `kind load` those
# digests first: kind's image-archive import leaves unnamed alias records
# that make containerd 2.3.4 fail pod creation once the kubelet pulls the
# same content by digest ("failed to check if this is a checkpoint
# image"). For an offline presentation, preload the images by hand first —
# test/README.md documents the tag-based recipe — and reuse a cluster that
# already has them.
if ((cluster_created)); then
    say "The new cluster's nodes will pull the fixture images from their"
    say "registries as the pods start."
fi

# --- the knobs a presenter might change -------------------------------------
step "Demo settings"
say "Everything below has a default — press Enter to take it."
ask NS "Namespace to deploy the demo into" "$NS"
ask IMAGE "Praxis data-plane image" "$IMAGE"
ask MOCK_IMAGE "Image for the mocked upstream backends" "$MOCK_IMAGE"
ask CLIENT_IMAGE "Image for the demo curl client" "$CLIENT_IMAGE"
ask WAIT_TIMEOUT "How long to wait for proxies to become Ready" "$WAIT_TIMEOUT"
# Plain seconds with an optional s: the namespace-delete wait parses the
# number out of this value, and every kubectl wait takes the same form.
case "${WAIT_TIMEOUT%s}" in
    '' | *[!0-9]*)
        echo "DEMO_WAIT_TIMEOUT must be a number of seconds, e.g. 240s" >&2
        exit 2
        ;;
esac
run_requests=1
if [[ "${DEMO_SKIP_REQUESTS:-0}" == "1" ]]; then
    run_requests=0
elif is_interactive; then
    if ask_yesno "Serve a request through every route at the end" yes; then
        run_requests=1
    else
        run_requests=0
    fi
fi
say
say "Effective settings for this run:"
say "  cluster:        ${CLUSTER_NAME:-current context} (mode $CLUSTER_MODE)"
say "  namespace:      $NS"
say "  praxis image:   $IMAGE"
say "  mock image:     $MOCK_IMAGE"
say "  curl image:     $CLIENT_IMAGE"
say "  Ready timeout:  $WAIT_TIMEOUT"
if ((run_requests)); then
    say "  live traffic:   yes"
else
    say "  live traffic:   skipped (config dump only)"
fi

created_ns_uid=""
if kubectl get namespace "$NS" >/dev/null 2>&1; then
    # Bind the replacement delete to the UID just shown for confirmation:
    # if another run swaps the namespace out from under this one before the
    # delete lands, the precondition fails instead of taking its successor.
    existing_ns_uid="$(kubectl get namespace "$NS" -o jsonpath='{.metadata.uid}')"
    replace_namespace=0
    if [[ "${DEMO_NAMESPACE_REPLACE:-0}" == "1" ]]; then
        # Explicit opt-in: replacing a whole namespace destroys everything
        # in it, so an unattended run refuses unless the caller said so,
        # and an explicit knob answers for the caller directly.
        replace_namespace=1
    elif is_interactive; then
        if ask_yesno "Namespace '$NS' already exists; delete and recreate it" yes; then
            replace_namespace=1
        fi
    else
        echo "namespace '$NS' already exists; an unattended run refuses to" >&2
        echo "replace it — rerun with DEMO_NAMESPACE_REPLACE=1 to opt in, or" >&2
        echo "with DEMO_NAMESPACE=<something fresh> or delete it by hand first" >&2
        exit 1
    fi
    if ((replace_namespace)); then
        say "Deleting namespace $NS (waiting for it to disappear) ..."
        delete_demo_namespace "$NS" "$existing_ns_uid"
    else
        echo "leaving the existing namespace '$NS' untouched; rerun the demo" >&2
        echo "with DEMO_NAMESPACE=<something fresh> or delete it by hand first" >&2
        exit 1
    fi
fi
created_ns_uid="$(kubectl create namespace "$NS" -o jsonpath='{.metadata.uid}')"

# From here on, every deployment step first re-verifies the namespace still
# carries the UID this run created: a parallel run that replaces the
# namespace mid-walkthrough must not receive this run's fixture writes.
verify_namespace "$NS" "$created_ns_uid"

step "Fixture dependencies"
say "Creating the demo's supporting objects: provider credentials, the routing"
say "overlay, the caller identity, and the service CA — the quiet kubectl"
say "burst below, each annotated with the role it plays."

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
            # The candidate's client-facing name is what requests select;
            # the target model diverges from it on purpose, so the demo
            # proves the resolver rewrites the request model to the
            # target instead of passing the client's model through.
            "target_model": "anthropic-example-target-model",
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

# The mock server script, shared with the e2e suite: the demo and the
# tests deploy the very same file, so the journal contract and the
# credential redaction cannot drift apart between the two.
mock_script="$repo_root/test/e2e/testdata/mock.py"
if [[ ! -r "$mock_script" ]]; then
    echo "mock server fixture not found: $mock_script" >&2
    exit 1
fi
kubectl -n "$NS" create configmap mock-server --from-file=mock.py="$mock_script"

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

step "The mocked upstream backends"
say "Every route needs something to answer it. The echo backend records what"
say "each request looked like when it reached 'upstream' and answers with a"
say "canned Chat Completions or Anthropic Messages document embedding that"
say "request; the TLS NeMo stand-in passes every guardrail check. Both keep a"
say "JSON journal in their pod logs — the proofs later read that journal back."
pause_demo

verify_namespace "$NS" "$created_ns_uid"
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

step "The four filter-chain fixtures, as Proxy resources"
say "Now the Proxy resources themselves — the same chains the e2e fixtures"
say "assert, each rendered by the controller into the config the data plane"
say "loads:"
say "  pre-auth        headers + url rewrite in front of the router"
say "  post-auth       identity guard + Anthropic translation"
say "  external-model  routing overlay + candidate credential injection"
say "  guardrails      NeMo guardrails around a projected service token"
say "Applying these; the controller reacts by rendering each proxy's config"
say "and rolling its Praxis pod."
pause_demo

sed -e "s/__NS__/$NS/g" -e "s|__IMAGE__|$IMAGE|g" "$manifest" > "$final_manifest"

verify_namespace "$NS" "$created_ns_uid"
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

say
say "Every proxy reported Ready: its Praxis pod loaded the generated config"
say "and finished filter initialization. Here is that config for each proxy,"
say "straight from the ConfigMap the controller published — pause at each one"
say "to point at the filters, routes, and upstreams the chain became."

for proxy in "${PROXIES[@]}"; do
    pause_demo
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

if ((run_requests)); then
    verify_namespace "$NS" "$created_ns_uid"
    step "Live traffic: one request through every route"
    say "A throwaway curl pod sends one request per route through the proxy"
    say "Service into its mocked upstream. The proof after each call asserts"
    say "what the chain did: the translated round trips, the resolver's model"
    say "rewrite, the injected and stripped credentials, and the guarded"
    say "callout's bearer token."
    pause_demo

    # Proxy readiness above proves the Praxis runtimes; the mocked backends
    # may still be pulling their images, so give both a bounded wait before
    # aiming traffic at them. The config-only path stays independent of it.
    kubectl -n "$NS" wait --for=condition=Available \
        deployment/mock-echo deployment/nemo-mock \
        --timeout="$WAIT_TIMEOUT" >/dev/null

    # proxy_request LABEL curl-args... posts one request to a proxy from an
    # ephemeral curl pod and saves the answer to "<label>.json" in workdir.
    # The pod is created detached, waited on, and read back through pods/log
    # so the capture stays clean under kubectl's attach fallbacks. Retries
    # absorb the window where the proxy Service's endpoints are still being
    # programmed right after rollout — and the answer lands in a file inside
    # the pod, printed only after curl succeeds, because a failed attempt
    # that had already written part of its body to stdout would leave those
    # bytes in front of the retry's answer. The pod is left behind
    # Completed; the namespace is the demo's unit of cleanup.
    proxy_request() {
        local label="$1" name
        shift
        name="demo-curl-$RANDOM-$RANDOM"
        # $@ in the script below expands inside the pod's sh, not here.
        # shellcheck disable=SC2016
        kubectl -n "$NS" run "$name" --restart=Never \
            --image="$CLIENT_IMAGE" --command -- \
            sh -c 'curl -sS --fail-with-body --max-time 10 --connect-timeout 5 \
                --retry 5 --retry-delay 1 --retry-all-errors --retry-connrefused \
                --output /tmp/response.json "$@"; rc=$?; cat /tmp/response.json; exit $rc' \
            -- "$@" >/dev/null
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
    pause_demo
    proxy_request preauth \
        -X POST -H 'Content-Type: application/json' \
        "http://pre-auth:18080/v1/chat/completions" \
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
    pause_demo
    proxy_request postauth-messages \
        -X POST -H 'Content-Type: application/json' \
        -H 'x-api-key: sk-ant-caller-key' -H 'x-maas-username: demo-user' \
        -H 'anthropic-version: 2023-06-01' \
        "http://post-auth:18080/v1/messages" \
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
        "http://post-auth:18080/v1/anything" \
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
    pause_demo
    proxy_request external-openai \
        -X POST -H 'Content-Type: application/json' \
        -H 'X-Gateway-Model-Name: openai-example-model' \
        -H 'Authorization: Bearer caller-key' -H 'x-api-key: caller-key' \
        "http://external-model:18080/v1/chat/completions" \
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
        "http://external-model:18080/v1/chat/completions" \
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
    kubectl -n "$NS" logs deployment/mock-echo --tail=20 >"$workdir/mock-echo-journal.log"
    python3 - "$workdir/mock-echo-journal.log" <<'PY'
import json, sys

entry = None
for line in open(sys.argv[1]):
    if not line.strip():
        continue
    try:
        rec = json.loads(line)
    except ValueError:
        continue
    if rec.get("path", "").startswith("/v1/messages"):
        entry = rec
assert entry is not None, "the mock journal has no /v1/messages record"
headers = {k.lower(): v for k, v in entry["headers"].items()}
assert headers.get("x-api-key") == "sk-ant-fixture-key", \
    "the anthropic candidate must present its provider api key: %r" % headers
assert "authorization" not in headers, \
    "the caller bearer credential must not reach the upstream: %r" % headers
assert entry["body"]["model"] == "anthropic-example-target-model", entry["body"]
print("OK: the anthropic candidate presented its provider api key, rewrote the")
print("   request to its target model, and the caller credential never")
print("   reached the upstream")
print(json.dumps(entry, indent=2))
PY

    echo
    echo "===== Fixture 4: guardrails — request flows ====="
    pause_demo
    proxy_request guardrails \
        -X POST -H 'Content-Type: application/json' \
        "http://guardrails:18080/v1/chat/completions" \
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
    kubectl -n "$NS" logs deployment/nemo-mock >"$workdir/nemo-journal.log"
    # The mock fingerprints the bearer credential in its journal (see the
    # fixture's docstring), so the token never reaches the pod logs or this
    # transcript. Prove identity by comparing that fingerprint with one the
    # proxy pod itself computed from the mounted token: only the digest
    # crosses the exec stream.
    nemo_token_path="/var/run/praxis/service-account-tokens/nemo/token"
    mounted_digest="$(kubectl -n "$NS" exec deploy/guardrails -c praxis -- \
        /bin/sh -c "test -r '$nemo_token_path' && sha256sum < '$nemo_token_path'" \
        | awk '{print $1}')"
    if [[ -z "$mounted_digest" ]]; then
        echo "could not fingerprint the mounted nemo token in the proxy pod" >&2
        exit 1
    fi
    python3 - "$workdir/nemo-journal.log" "$mounted_digest" <<'PY'
import json, sys

records = []
for line in open(sys.argv[1]):
    line = line.strip()
    if not line:
        continue
    try:
        records.append(json.loads(line))
    except ValueError:
        continue
expected_auth = "Bearer sha256:" + sys.argv[2]

# The guardrail callouts carry an explicit rail_types marker: match one
# journal record per phase by that marker instead of counting callouts,
# so a duplicated input retry cannot stand in for a missing output
# phase.
input_phase = None
output_phase = None
for rec in records:
    if not rec.get("path", "").startswith("/v1/checks"):
        continue
    body = rec.get("body") or {}
    rails = (body.get("guardrails") or {}).get("rail_types") or []
    if "input" in rails and input_phase is None:
        input_phase = rec
    if "output" in rails and output_phase is None:
        output_phase = rec

assert input_phase is not None, "the input guardrail phase never called out"
assert output_phase is not None, "the output guardrail phase never called out"

# The input check carries the caller's message and the output check the
# answer, so a mislabelled callout cannot stand in for the real phase.
for phase, rec, role in (("input", input_phase, "user"),
                         ("output", output_phase, "assistant")):
    body = rec.get("body") or {}
    messages = body.get("messages") or []
    assert any(m.get("role") == role for m in messages), \
        "the %s guardrail phase carried no %s message: %r" % (phase, role, messages)

# Each phase must have presented exactly the projected service-account
# token: the journal's fingerprint must equal the digest the proxy pod
# computed from its mounted token file. A different JWT-shaped value
# fails this comparison.
for phase, rec in (("input", input_phase), ("output", output_phase)):
    auth = (rec.get("headers") or {}).get("authorization", "")
    assert auth == expected_auth, \
        "the %s callout did not present the projected service-account " \
        "token (journal fingerprint: %r)" % (phase, auth)
    print(json.dumps(rec, indent=2))
print("OK: both phases called out over TLS presenting exactly the projected")
print("   service-account token (fingerprinted in the journal above, matching")
print("   the digest computed from the token mounted into the proxy pod)")
PY
fi

echo
step "Demo finished"
demo_complete=1
if ((run_requests)); then
    say "Every route in $NS served a request end to end through its mocked"
    say "upstream, and each answer carried the proof of what its filter chain"
    say "did to the request along the way."
else
    say "Every proxy in $NS is Ready with the generated configuration shown"
    say "above; this run skipped the live-traffic pass."
fi

# Tidy-up: offer to remove the namespace, and the cluster too — but only
# one this run created, never a pre-existing kind cluster. DEMO_CLEANUP
# decides without asking when set: `always` cleans up unconditionally,
# `never` (and any non-interactive `auto` run) only prints the commands.
delete_namespace=0
delete_cluster=0
case "$CLEANUP" in
    always)
        delete_namespace=1
        delete_cluster=$cluster_created
        ;;
    never) ;;
    auto)
        if is_interactive; then
            if ask_yesno "Tidy up: delete the demo namespace '$NS'" yes; then
                delete_namespace=1
            fi
            if ((cluster_created)); then
                if ask_yesno "Delete the kind cluster '$CLUSTER_NAME' too (this run created it)" yes; then
                    delete_cluster=1
                fi
            fi
        fi
        ;;
esac

namespace_hint="kubectl"
if [[ -n "$KCONTEXT" ]]; then
    namespace_hint="kubectl --context $KCONTEXT"
fi

ns_delete_rc=0
if ((delete_namespace)); then
    say "Deleting namespace $NS ..."
    delete_demo_namespace "$NS" "$created_ns_uid" || ns_delete_rc=$?
    if ((ns_delete_rc != 0)); then
        note "namespace '$NS' could not be deleted (exit $ns_delete_rc);"
        note "continuing with the cluster teardown"
    fi
else
    say "Namespace $NS was kept; to remove it by hand:"
    say "  $namespace_hint delete namespace $NS"
fi
if [[ "$CLUSTER_MODE" != "current" ]]; then
    if ((delete_cluster)); then
        # Teardown is bound to the cluster instance this run created, not
        # just its name: the creation marker says this run built a cluster
        # with this name, not that the name still refers to that cluster.
        # A replacement created under the same name by another invocation
        # carries a different control-plane node container; refuse to
        # delete what this run did not create.
        current_node_id="$(cluster_control_plane_id "$CLUSTER_NAME")"
        if [[ -n "$cluster_node_id" && "$current_node_id" == "$cluster_node_id" ]]; then
            say "Deleting kind cluster $CLUSTER_NAME (make kind-down) ..."
            (cd "$repo_root" && make kind-down KIND_CLUSTER_NAME="$CLUSTER_NAME") </dev/null
        else
            say "Kind cluster $CLUSTER_NAME no longer looks like the cluster this"
            say "run created (the control-plane node container changed or could"
            say "not be identified); leaving it untouched. To remove it by hand"
            say "after checking:"
            say "  make kind-down KIND_CLUSTER_NAME=$CLUSTER_NAME"
        fi
    elif ((cluster_created)); then
        say "Kind cluster $CLUSTER_NAME was kept (this run created it); to remove"
        say "it by hand:"
        say "  make kind-down KIND_CLUSTER_NAME=$CLUSTER_NAME"
    else
        say "Kind cluster $CLUSTER_NAME predates this demo, so it was left"
        say "untouched."
    fi
fi
if ((ns_delete_rc != 0)); then
    exit "$ns_delete_rc"
fi
say
done_line "End of demo — thanks for watching."
