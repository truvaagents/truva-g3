#!/bin/bash
# Adapted from my-tool/stock-market-tool; all deployment uses shared helpers.
set -eo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TRUVAG3_ROOT="${TRUVAG3_ROOT:-$(cd "$SCRIPT_DIR/../.." && pwd)}"
EXAMPLES_DIR="$TRUVAG3_ROOT/examples"
CLUSTER_NAME="${CLUSTER_NAME:-truvag3-demo-$(whoami)}"
NAMESPACE=truvag3-examples
APP_NAME=github-repository-tool
PORT=8394
HOST=github-repository-tool.localhost
# Help is entirely offline; source the standard helpers for actual commands.
case "${1:-help}" in
    help|--help|-h) ;;
    *) source "$EXAMPLES_DIR/k8-deployment/setup-env-lib.sh" ;;
esac
cd "$SCRIPT_DIR"

log_info() { printf '[INFO] %s\n' "$1"; }
log_success() { printf '[SUCCESS] %s\n' "$1"; }
log_warn() { printf '[WARN] %s\n' "$1" >&2; }
fail() { printf '[ERROR] %s\n' "$1" >&2; exit 1; }

load_env() {
    # New credential files are private; existing files are never overwritten.
    umask 077
    truvag3_load_env "$SCRIPT_DIR/.env"
}

build_mode() {
    case "${TRUVAG3_BUILD_MODE:-release}" in
        release|workspace) printf '%s\n' "${TRUVAG3_BUILD_MODE:-release}" ;;
        *) fail 'TRUVAG3_BUILD_MODE must be release or workspace' ;;
    esac
}

build_app() (
    local mode workspace_dir
    mode="$(build_mode)"
    log_info "Building $APP_NAME ($mode)"
    if [ "$mode" = workspace ]; then
        workspace_dir="$(mktemp -d "${TMPDIR:-/tmp}/truvag3-repository-tool.XXXXXX")"
        trap 'rm -f "$workspace_dir/go.work" "$workspace_dir/go.work.sum"; rmdir "$workspace_dir"' EXIT
        (cd "$workspace_dir" && GOWORK=off go work init "$SCRIPT_DIR" \
            "$TRUVAG3_ROOT/core" "$TRUVAG3_ROOT/resilience" "$TRUVAG3_ROOT/telemetry")
        GOWORK="$workspace_dir/go.work" go build -o "$SCRIPT_DIR/$APP_NAME" .
    else
        GOWORK=off go build -o "$SCRIPT_DIR/$APP_NAME" .
    fi
)

build_docker() {
    local mode
    mode="$(build_mode)"
    truvag3_detect_container_runtime
    if [ "$mode" = workspace ]; then
        truvag3_build_docker "$APP_NAME:latest" "$SCRIPT_DIR/Dockerfile.workspace" "$TRUVAG3_ROOT"
    else
        truvag3_build_docker "$APP_NAME:latest" "$SCRIPT_DIR/Dockerfile" "$SCRIPT_DIR"
    fi
}

profile_source() {
    local selected="${REPOSITORY_TOOL_PROFILES_FILE-profiles/repositories.json}"
    case "$selected" in
        /*) printf '%s\n' "$selected" ;;
        *) printf '%s/%s\n' "$SCRIPT_DIR" "$selected" ;;
    esac
}

validate_config() {
    local profile
    profile="$(profile_source)"
    [ -f "$profile" ] || fail "Repository profile file does not exist: $profile"
    command -v jq >/dev/null || fail 'jq is required to validate profile JSON'
    jq -e '.profiles | type == "array" and length > 0' "$profile" >/dev/null || fail 'profiles must be a nonempty JSON array'
    if [ -n "${GITHUB_APP_ID:-}${GITHUB_APP_INSTALLATION_ID:-}${GITHUB_APP_PRIVATE_KEY_FILE:-}" ]; then
        [ -z "${GITHUB_TOKEN:-}" ] || fail 'Choose either GitHub App credentials or GITHUB_TOKEN'
        [[ ${GITHUB_APP_ID:-} =~ ^[1-9][0-9]*$ ]] || fail 'Set a positive GITHUB_APP_ID'
        [[ ${GITHUB_APP_INSTALLATION_ID:-} =~ ^[1-9][0-9]*$ ]] || fail 'Set a positive GITHUB_APP_INSTALLATION_ID'
        [ -f "${GITHUB_APP_PRIVATE_KEY_FILE:-}" ] && [ -r "$GITHUB_APP_PRIVATE_KEY_FILE" ] || fail 'GITHUB_APP_PRIVATE_KEY_FILE must name a readable private key file'
    else
        [ -n "${GITHUB_TOKEN:-}" ] || fail 'Configure GitHub App credentials or GITHUB_TOKEN in .env'
    fi
    if jq -e '.profiles[] | select(.allow_draft_pr == true)' "$profile" >/dev/null; then
        [ -n "${REPOSITORY_TOOL_COMMIT_AUTHOR_NAME:-}" ] || fail 'Set REPOSITORY_TOOL_COMMIT_AUTHOR_NAME before publication'
        [ -n "${REPOSITORY_TOOL_COMMIT_AUTHOR_EMAIL:-}" ] || fail 'Set REPOSITORY_TOOL_COMMIT_AUTHOR_EMAIL before publication'
    fi
    if jq -e '.profiles[] | select(.require_review == true)' "$profile" >/dev/null; then
        [ -n "${REPOSITORY_TOOL_REVIEWER_ID:-}" ] || fail 'Configure REPOSITORY_TOOL_REVIEWER_ID before signed draft publication'
        [ -n "${REPOSITORY_TOOL_REVIEW_PUBLIC_KEY:-}" ] || fail 'Configure the trusted reviewer public key before signed draft publication'
    fi
    log_success 'Configuration inputs present; startup performs full typed policy validation'
}

setup_config() {
    # The shared helper auto-includes framework settings. Custom simple values
    # must be named explicitly. Author strings and profile content use the
    # dedicated ConfigMaps below; profiles are copied without shell parsing.
    truvag3_create_configmap "$APP_NAME-env-config" "$NAMESPACE" "$SCRIPT_DIR/.env" \
        REPOSITORY_TOOL_REVIEWER_ID \
        REPOSITORY_TOOL_REVIEW_PUBLIC_KEY \
        REPOSITORY_TOOL_MAX_FILE_BYTES REPOSITORY_TOOL_MAX_CHANGE_BYTES \
        REPOSITORY_TOOL_MAX_CHANGE_FILES REPOSITORY_TOOL_MAX_TITLE_BYTES \
        REPOSITORY_TOOL_MAX_BODY_BYTES REPOSITORY_TOOL_MAX_COMMIT_MESSAGE_BYTES \
        REPOSITORY_TOOL_MAX_PUBLICATION_KEY_BYTES REPOSITORY_TOOL_MAX_AUTHOR_NAME_BYTES \
        REPOSITORY_TOOL_MAX_AUTHOR_EMAIL_BYTES REPOSITORY_TOOL_MAX_REQUEST_BYTES \
        REPOSITORY_TOOL_LIST_PAGE_SIZE REPOSITORY_TOOL_MAX_LIST_PAGE_SIZE \
        REPOSITORY_TOOL_MAX_GITHUB_RESPONSE_BYTES REPOSITORY_TOOL_MAX_GITHUB_REQUESTS \
        REPOSITORY_TOOL_GITHUB_QUOTA_SCOPE \
        REPOSITORY_TOOL_GITHUB_TIMEOUT REPOSITORY_TOOL_OPERATION_TIMEOUT \
        REPOSITORY_TOOL_READ_MAX_ATTEMPTS REPOSITORY_TOOL_MAX_PUBLICATION_RECORDS \
        REPOSITORY_TOOL_MAX_PUBLICATION_INPUT_BUNDLES \
        REPOSITORY_TOOL_MAX_TREE_ENTRIES REPOSITORY_TOOL_MAX_RANGE_LINES \
        REPOSITORY_TOOL_MAX_RANGE_SOURCE_BYTES REPOSITORY_TOOL_MAX_SEARCH_FILES \
        REPOSITORY_TOOL_MAX_SEARCH_RESULTS REPOSITORY_TOOL_MAX_REVIEW_COMMENTS \
        REPOSITORY_TOOL_MAX_REVIEW_BODY_BYTES REPOSITORY_TOOL_MAX_REVIEW_RECORDS \
        REPOSITORY_TOOL_MAX_COMMENT_THREAD_PAGES REPOSITORY_TOOL_MAX_COMMENT_THREAD_COMMENTS \
        REPOSITORY_TOOL_MAX_COMMENT_THREAD_BYTES REPOSITORY_TOOL_READINESS_TIMEOUT
    local mounted_key=""
    local key_args=()
    if [ -n "${GITHUB_APP_PRIVATE_KEY_FILE:-}" ]; then
        mounted_key=/var/run/secrets/github-app/private-key.pem
        key_args+=("--from-file=private-key.pem=$GITHUB_APP_PRIVATE_KEY_FILE")
    fi
    # Server-side apply avoids storing another copy of the PEM in annotations.
    # Applying an empty Secret on a switch back to PAT removes the old key.
    kubectl create secret generic "$APP_NAME-app-key" -n "$NAMESPACE" "${key_args[@]}" \
        --dry-run=client -o yaml | kubectl apply --server-side --field-manager="$APP_NAME-setup" -n "$NAMESPACE" -f -
    kubectl create configmap "$APP_NAME-author-config" -n "$NAMESPACE" \
        --from-literal="GITHUB_APP_ID=${GITHUB_APP_ID:-}" \
        --from-literal="GITHUB_APP_INSTALLATION_ID=${GITHUB_APP_INSTALLATION_ID:-}" \
        --from-literal="GITHUB_APP_PRIVATE_KEY_FILE=$mounted_key" \
        --from-literal="REPOSITORY_TOOL_COMMIT_AUTHOR_NAME=${REPOSITORY_TOOL_COMMIT_AUTHOR_NAME:-}" \
        --from-literal="REPOSITORY_TOOL_COMMIT_AUTHOR_EMAIL=${REPOSITORY_TOOL_COMMIT_AUTHOR_EMAIL:-}" \
        --dry-run=client -o yaml | kubectl apply -n "$NAMESPACE" -f -
    kubectl create configmap "$APP_NAME-profiles" -n "$NAMESPACE" \
        --from-file="repositories.json=$(profile_source)" \
        --dry-run=client -o yaml | kubectl apply -n "$NAMESPACE" -f -
    truvag3_create_tool_secret "$APP_NAME-secrets" "$NAMESPACE" GITHUB_TOKEN \
        TRUVAG3_REDIS_USERNAME TRUVAG3_REDIS_PASSWORD \
        TRUVAG3_REDIS_SENTINEL_USERNAME TRUVAG3_REDIS_SENTINEL_PASSWORD
}

setup_journal() {
    kubectl apply -f "$SCRIPT_DIR/k8-journal.yaml"
    kubectl rollout status statefulset/github-repository-journal -n "$NAMESPACE" --timeout=180s
}

deploy_k8s() {
    kubectl create namespace "$NAMESPACE" --dry-run=client -o yaml | kubectl apply -f -
    setup_journal
    setup_config
    kubectl apply -f "$SCRIPT_DIR/k8-deployment.yaml"
    kubectl rollout restart "deployment/$APP_NAME" -n "$NAMESPACE"
    kubectl rollout status "deployment/$APP_NAME" -n "$NAMESPACE" --timeout=180s
    log_success "$APP_NAME ready at http://$HOST (journal preserved across rollouts)"
}

deploy() {
    load_env
    validate_config
    build_docker
    truvag3_load_to_kind "$APP_NAME:latest"
    deploy_k8s
}

rollout() {
    load_env
    validate_config
    deploy_k8s
}

setup_shared_infra() {
    # Preserve feature flags while preventing local addresses from overriding
    # the shared infrastructure's in-cluster service endpoints.
    (unset REDIS_URL OTEL_EXPORTER_OTLP_ENDPOINT; truvag3_setup_infra)
}

smoke_test() {
    local capability listing
    local expected=(
        list_repository_profiles list_repository_files read_repository_file
        list_open_pull_requests get_pull_request_changes create_draft_pull_request
        reconcile_repository_publication get_repository_publication_inputs
        resolve_repository_revision find_repository_files read_repository_file_range
        search_repository_text list_pull_request_comments create_pull_request_review
        get_pull_request_comment_context reply_to_pull_request_comment reconcile_pull_request_comment_reply
    )
    curl --fail --silent --show-error "http://$HOST/health" >/dev/null
    curl --fail --silent --show-error "http://$HOST/ready" >/dev/null
    listing="$(curl --fail --silent --show-error "http://$HOST/api/capabilities")"
    jq -e --args '([.[].name] | sort) == ($ARGS.positional | sort) and
        all(.[]; .schema_endpoint == ("/api/capabilities/" + .name + "/schema"))' \
        "${expected[@]}" <<< "$listing" >/dev/null || fail 'Live capability names or schema paths differ from the expected contract'
    for capability in "${expected[@]}"; do
        curl --fail --silent --show-error "http://$HOST/api/capabilities/$capability/schema" | \
            jq -e --arg name "$capability" '.title == $name and .type == "object" and
                (.properties | type == "object") and .additionalProperties == false' >/dev/null \
            || fail "Missing or invalid schema for $capability"
    done
    curl --fail --silent --show-error -H 'Content-Type: application/json' -d '{}' \
        "http://$HOST/api/capabilities/list_repository_profiles" | jq -e '.success == true and (.data.profiles | length > 0)' >/dev/null
    log_success "Health, readiness, ${#expected[@]} capability schemas and configured profiles passed (no GitHub writes)"
}

clean() {
    kubectl delete -f "$SCRIPT_DIR/k8-deployment.yaml" --ignore-not-found
    kubectl delete configmap "$APP_NAME-env-config" "$APP_NAME-author-config" "$APP_NAME-profiles" -n "$NAMESPACE" --ignore-not-found
    kubectl delete secret "$APP_NAME-secrets" "$APP_NAME-app-key" -n "$NAMESPACE" --ignore-not-found
    log_warn 'Publication journal and PVC retained. GitHub branches/PRs are untouched.'
}

journal_cleanup() {
    [ "${1:-}" = --confirm-journal-data-loss ] || fail 'Requires: journal-cleanup --confirm-journal-data-loss; deletes retained publication records'
    local replicas
    replicas="$(kubectl get deployment "$APP_NAME" -n "$NAMESPACE" --ignore-not-found -o jsonpath='{.spec.replicas}')"
    [ -z "$replicas" ] || [ "$replicas" = 0 ] || fail 'Run clean first: publication writers must be stopped before deleting the journal'
    [ -z "$(kubectl get pods -n "$NAMESPACE" -l "app=$APP_NAME" -o name)" ] || fail 'Wait for every tool pod to terminate before deleting the journal'
    kubectl delete -f "$SCRIPT_DIR/k8-journal.yaml" --ignore-not-found
    log_warn 'Journal StatefulSet, Service and PVC deleted. Records may be unrecoverable; old publication guarantees no longer apply.'
}

show_help() {
    printf '%s\n' 'GitHub Repository Tool — setup.sh <command>' \
        '  init-config       Create private .env from template without overwriting' \
        '  validate          Check config inputs locally; startup validates full policy' \
        '  build | run       Build locally; run uses configured Redis endpoints' \
        '  docker-build      Build image (TRUVAG3_BUILD_MODE=release|workspace)' \
        '  cluster | infra   Shared Kind/infra bootstrap via the standard helpers' \
        '  full-deploy       Bootstrap shared infra, then build/load/deploy tool+journal' \
        '  deploy | rebuild  Build/load/deploy; rebuild forces --no-cache' \
        '  rollout           Refresh config/profile/secret and restart without build' \
        '  test | verify     Read-only smoke checks / local ingress verification' \
        '  status | logs     Deployment state / follow tool logs' \
        '  forward           Fallback port-forward on 8394' \
        '  forward-all       Forward tool and monitoring dashboards' \
        '  journal-forward   Forward dedicated journal on localhost:6380' \
        '  clean             Remove tool resources; preserve journal/PVC' \
        '  journal-cleanup --confirm-journal-data-loss   DELETE journal/PVC' \
        '  help              No arguments also shows help' \
        'Default build mode: release (published v0.6.1); workspace selects local modules.' \
        'Access: http://github-repository-tool.localhost (trusted local cluster only).'
}

case "${1:-help}" in
    help|--help|-h) show_help ;;
    init-config|setup) load_env ;;
    validate) load_env; validate_config ;;
    build) build_app ;;
    run) load_env; validate_config; build_app; exec "$SCRIPT_DIR/$APP_NAME" ;;
    docker|docker-build) build_docker ;;
    deploy) deploy ;;
    rebuild) DOCKER_NO_CACHE=true deploy ;;
    rollout) rollout ;;
    cluster) truvag3_create_cluster ;;
    infra) load_env; setup_shared_infra ;;
    full-deploy) load_env; validate_config; truvag3_create_cluster; setup_shared_infra; deploy ;;
    test) smoke_test ;;
    verify) truvag3_verify_ingress "$HOST" ;;
    status) kubectl get deployment,pods,service,ingress -n "$NAMESPACE" -l "app=$APP_NAME"; kubectl get statefulset,pvc -n "$NAMESPACE" -l app=github-repository-journal ;;
    logs) kubectl logs -n "$NAMESPACE" -l "app=$APP_NAME" --tail=100 -f ;;
    forward) truvag3_forward "$APP_NAME-service" 8394 80 ;;
    forward-all) truvag3_forward_all "$APP_NAME-service:8394:80" grafana:3000:80 prometheus:9090:9090 jaeger-query:16686:80 ;;
    journal-forward) truvag3_forward github-repository-journal 6380 6379 ;;
    clean|cleanup) clean ;;
    journal-cleanup) journal_cleanup "${2:-}" ;;
    *) show_help >&2; fail "Unknown command: $1" ;;
esac
