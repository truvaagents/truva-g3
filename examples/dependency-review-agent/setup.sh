#!/bin/bash
set -e -o pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EXAMPLES_DIR="$(dirname "$SCRIPT_DIR")"
TRUVAG3_ROOT="$(dirname "$EXAMPLES_DIR")"
APP_NAME="dependency-review-agent"
NAMESPACE="truvag3-examples"
CLUSTER_NAME="truvag3-demo-$(whoami)"
source "$EXAMPLES_DIR/k8-deployment/setup-env-lib.sh"

build_image() {
    truvag3_detect_container_runtime
    if [[ -d "$TRUVAG3_ROOT/orchestration" && -d "$TRUVAG3_ROOT/core" ]]; then
        truvag3_build_docker "$APP_NAME:latest" "$SCRIPT_DIR/Dockerfile.workspace" "$TRUVAG3_ROOT" "${1:-}"
    else
        truvag3_build_docker "$APP_NAME:latest" "$SCRIPT_DIR/Dockerfile" "$SCRIPT_DIR" "${1:-}"
    fi
    truvag3_load_to_kind "$APP_NAME:latest" "$CLUSTER_NAME"
}

apply_config() {
    truvag3_load_env "$SCRIPT_DIR/.env"
    local expected_context="kind-$CLUSTER_NAME"
    if [[ "$(kubectl config current-context)" != "$expected_context" ]]; then
        printf 'Select the %s context before deploying this example.\n' "$expected_context" >&2
        return 1
    fi
    kubectl create namespace "$NAMESPACE" --dry-run=client -o yaml | kubectl apply -f -
    truvag3_create_secret "ai-provider-keys-$APP_NAME" "$NAMESPACE" \
        TRUVAG3_REDIS_USERNAME TRUVAG3_REDIS_PASSWORD \
        TRUVAG3_REDIS_SENTINEL_USERNAME TRUVAG3_REDIS_SENTINEL_PASSWORD
    truvag3_create_configmap "$APP_NAME-env-config" "$NAMESPACE" "$SCRIPT_DIR/.env"
    truvag3_prepare_agent_skills "$SCRIPT_DIR/skills/packages"
    kubectl apply -f "$SCRIPT_DIR/k8-deployment.yaml"
    kubectl -n "$NAMESPACE" rollout restart "deployment/$APP_NAME"
    kubectl -n "$NAMESPACE" rollout status "deployment/$APP_NAME" --timeout=120s
}

case "${1:-help}" in
    deploy) truvag3_load_env "$SCRIPT_DIR/.env"; build_image; apply_config ;;
    rebuild) truvag3_load_env "$SCRIPT_DIR/.env"; build_image --no-cache; apply_config ;;
    rollout) apply_config ;;
    full-deploy)
        truvag3_load_env "$SCRIPT_DIR/.env"
        truvag3_detect_container_runtime
        truvag3_create_cluster "$CLUSTER_NAME"
        (unset REDIS_URL OTEL_EXPORTER_OTLP_ENDPOINT; truvag3_setup_infra)
        build_image
        apply_config
        ;;
    skills-sync)
        truvag3_load_env "$SCRIPT_DIR/.env"
        truvag3_sync_agent_skills "$SCRIPT_DIR/skills/packages"
        ;;
    skills-check)
        truvag3_load_env "$SCRIPT_DIR/.env"
        truvag3_check_agent_skills "$SCRIPT_DIR/skills/packages"
        ;;
    clean|cleanup)
        kubectl delete -f "$SCRIPT_DIR/k8-deployment.yaml" --ignore-not-found
        kubectl delete configmap "$APP_NAME-env-config" -n "$NAMESPACE" --ignore-not-found
        kubectl delete secret "ai-provider-keys-$APP_NAME" -n "$NAMESPACE" --ignore-not-found
        printf '%s\n' "Removed $APP_NAME resources; shared infrastructure, scan state and published skills retained."
        ;;
    status) kubectl -n "$NAMESPACE" rollout status "deployment/$APP_NAME" --timeout=30s ;;
    logs) kubectl -n "$NAMESPACE" logs "deployment/$APP_NAME" ;;
    forward) truvag3_forward "$APP_NAME-service" 8398 80 ;;
    help|-h|--help)
        printf '%s\n' "Usage: $0 {deploy|rebuild|rollout|full-deploy|skills-sync|skills-check|status|logs|forward|clean}"
        ;;
    *) printf 'Unknown command. Run %s help.\n' "$0" >&2; exit 2 ;;
esac
