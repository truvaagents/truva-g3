#!/bin/bash
# Dependency Advisory Tool Setup Script
# Provides commands for building, running, and deploying the tool

set -e -o pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m' # No Color

# Configuration
CLUSTER_NAME="truvag3-demo-$(whoami)"
NAMESPACE="truvag3-examples"
APP_NAME="dependency-advisory-tool"
PORT=${PORT:-8405}
REDIS_URL=${REDIS_URL:-redis://localhost:6379}
EXAMPLES_DIR="$(dirname "$SCRIPT_DIR")"
source "$EXAMPLES_DIR/k8-deployment/setup-env-lib.sh"

print_header() {
    echo -e "${BLUE}================================================${NC}"
    echo -e "${BLUE}  Dependency Advisory Tool - $1${NC}"
    echo -e "${BLUE}================================================${NC}"
}

print_success() {
    echo -e "${GREEN}[SUCCESS]${NC} $1"
}

print_error() {
    echo -e "${RED}[ERROR]${NC} $1"
}

print_info() {
    echo -e "${YELLOW}[INFO]${NC} $1"
}

# Load .env file if it exists
load_env() { truvag3_load_env "$SCRIPT_DIR/.env"; }

check_command() {
    if ! command -v $1 &> /dev/null; then
        print_error "$1 is not installed"
        echo "Please install $1 and try again"
        exit 1
    fi
}

# Build the tool
cmd_build() {
    print_header "Building Dependency Advisory Tool"

    print_info "Running go mod tidy..."
    GOWORK=off go mod tidy

    print_info "Building binary..."
    GOWORK=off go build -o dependency-advisory-tool .

    print_success "Build completed: dependency-advisory-tool"
}

# Run the tool locally
cmd_run() {
    print_header "Running Dependency Advisory Tool"

    load_env

    if [ -z "$REDIS_URL" ]; then
        print_error "REDIS_URL environment variable is required"
        print_info "Set it in .env file or export it: export REDIS_URL=redis://localhost:6379"
        exit 1
    fi

    # Build first
    cmd_build

    print_info "Starting dependency-advisory-tool on port $PORT..."
    print_info "Redis connection configured"
    echo ""

    ./dependency-advisory-tool
}

# Build Docker image
# Usage: cmd_docker_build [--no-cache]
cmd_docker_build() {
    local no_cache=""
    [ "${DOCKER_NO_CACHE:-}" = "true" ] && no_cache="--no-cache"

    truvag3_detect_container_runtime
    if [ -f "$EXAMPLES_DIR/../core/go.mod" ] && [ -f "$EXAMPLES_DIR/../telemetry/go.mod" ]; then
        truvag3_build_docker "$APP_NAME:latest" \
            "$SCRIPT_DIR/Dockerfile.workspace" "$(dirname "$EXAMPLES_DIR")" $no_cache
    else
        truvag3_build_docker "$APP_NAME:latest" \
            "$SCRIPT_DIR/Dockerfile" "$SCRIPT_DIR" $no_cache
    fi
}

# Create Kind cluster with port mappings for monitoring
cmd_cluster() { truvag3_create_cluster; }

# Setup monitoring infrastructure
cmd_infra() {
    load_env
    (unset REDIS_URL OTEL_EXPORTER_OTLP_ENDPOINT; truvag3_setup_infra)
}

# Setup config as Kubernetes ConfigMap (captures TRUVAG3_*, APP_ENV, DEV_MODE, + tool-specific vars).
# The shared helper includes only TRUVAG3_* and its curated list automatically,
# so every ADVISORY_TOOL_* setting must be named here. The tool needs no AI or
# advisory API key; optional Redis authentication still belongs in a Secret.
setup_config() {
    truvag3_create_tool_secret "$APP_NAME-secrets" "$NAMESPACE" \
        TRUVAG3_REDIS_USERNAME TRUVAG3_REDIS_PASSWORD \
        TRUVAG3_REDIS_SENTINEL_USERNAME TRUVAG3_REDIS_SENTINEL_PASSWORD
    truvag3_create_configmap "dependency-advisory-tool-env-config" "$NAMESPACE" "$SCRIPT_DIR/.env" \
        ADVISORY_TOOL_OSV_BASE_URL ADVISORY_TOOL_PRIVATE_MODULE_PREFIXES \
        ADVISORY_TOOL_PRIVATE_PACKAGE_PREFIXES \
        ADVISORY_TOOL_MAX_REQUEST_BYTES ADVISORY_TOOL_MAX_MANIFEST_BYTES \
        ADVISORY_TOOL_MAX_COMPONENTS ADVISORY_TOOL_MAX_ADVISORY_DETAILS \
        ADVISORY_TOOL_DETAIL_CONCURRENCY ADVISORY_TOOL_MAX_FINDINGS \
        ADVISORY_TOOL_MAX_UPSTREAM_REQUESTS ADVISORY_TOOL_MAX_UPSTREAM_RESPONSE_BYTES \
        ADVISORY_TOOL_MAX_DETAIL_TEXT_BYTES ADVISORY_TOOL_UPSTREAM_TIMEOUT \
        ADVISORY_TOOL_OPERATION_TIMEOUT
}

# Deploy to Kubernetes
cmd_deploy() {
    print_header "Deploying to Kubernetes"

    load_env

    # Build Docker image first
    cmd_docker_build

    truvag3_load_to_kind "$APP_NAME:latest"

    # Create namespace
    kubectl create namespace $NAMESPACE --dry-run=client -o yaml | kubectl apply -f -

    # Setup config
    setup_config

    # Apply Kubernetes manifests
    print_info "Applying Kubernetes manifests..."
    kubectl apply -f k8-deployment.yaml

    # The image tag and envFrom references are stable across deployments.
    # Restart so an existing pod actually receives the new image/configuration.
    kubectl rollout restart "deployment/$APP_NAME" -n "$NAMESPACE"
    print_info "Waiting for deployment to be ready..."
    if kubectl rollout status "deployment/$APP_NAME" -n "$NAMESPACE" --timeout=120s; then
        print_success "$APP_NAME deployed successfully!"
    else
        print_error "Deployment failed. Checking logs..."
        kubectl logs -n $NAMESPACE -l app=$APP_NAME --tail=20
        exit 1
    fi

    print_info "Check status: kubectl get pods -n $NAMESPACE -l app=$APP_NAME"
}

# Full deployment: cluster + infrastructure + tool
cmd_full_deploy() {
    print_header "Full Deployment"

    load_env

    # Step 1: Create Kind cluster
    cmd_cluster

    # Step 2: Setup monitoring infrastructure
    cmd_infra

    # Step 3: Deploy tool
    cmd_deploy

    echo "Deploy complete. Tool is accessible within the cluster via ClusterIP."
}

# Run tests
cmd_test() {
    set -o pipefail
    print_header "Testing Dependency Advisory Tool"
    command -v jq >/dev/null || { print_error "jq is required for response assertions"; return 1; }
    local failed=0 capability pf_pid
    kubectl port-forward -n "$NAMESPACE" svc/dependency-advisory-tool-service 8405:80 >/dev/null 2>&1 &
    pf_pid=$!
    sleep 3
    if ! curl -fsS http://localhost:8405/health | jq -e '.status == "healthy"' >/dev/null; then failed=1; fi
    if ! curl -fsS http://localhost:8405/api/capabilities | jq -e 'if type == "array" then length > 0 else (.capabilities | length > 0) end' >/dev/null; then failed=1; fi
    for capability in check_manifest_advisories check_package_advisories get_advisory; do
        if ! curl -fsS "http://localhost:8405/api/capabilities/$capability/schema" | jq -e '.type == "object"' >/dev/null; then
            print_error "Schema check failed: $capability"
            failed=1
        fi
    done
    if ! curl -fsS -X POST http://localhost:8405/api/capabilities/check_package_advisories \
        -H 'Content-Type: application/json' \
        -d '{"ecosystem":"Go","packages":[{"name":"golang.org/x/net","version":"v0.60.0"}]}' \
        | jq -e '.success == true and .data.components_checked == 1 and (.data.findings | type == "array")' >/dev/null; then
        print_error "Advisory capability check failed"
        failed=1
    fi
    kill "$pf_pid" 2>/dev/null || true
    return "$failed"
}

# Port forward for tool only
cmd_forward() {
    truvag3_forward "dependency-advisory-tool-service" 8405 80
}

# Port forward for tool and monitoring
cmd_forward_all() {
    truvag3_forward_all \
        "dependency-advisory-tool-service:8405:80" \
        "grafana:3000:80" \
        "prometheus:9090:9090" \
        "jaeger-query:16686:80"
}

# View logs
cmd_logs() {
    print_header "Viewing Logs"

    kubectl logs -n $NAMESPACE -l app=$APP_NAME -f --tail=100
}

# Check status
cmd_status() {
    print_header "Deployment Status"

    echo "Dependency Advisory Tool Pod:"
    kubectl get pods -n $NAMESPACE -l app=$APP_NAME
    echo ""
    echo "Dependency Advisory Tool Service:"
    kubectl get svc -n $NAMESPACE -l app=$APP_NAME
    echo ""
    echo "Monitoring Pods:"
    kubectl get pods -n $NAMESPACE -l "app in (prometheus,grafana,otel-collector,jaeger)"
}

# Rollout - restart deployment to pick up new secrets/config
cmd_rollout() {
    print_header "Rolling Out Deployment"

    local rebuild=false

    # Check for --build flag
    if [ "${2:-}" = "--build" ] || [ "${2:-}" = "build" ]; then
        rebuild=true
    fi

    # Load env to update secrets
    load_env

    # Update config from .env
    print_info "Updating config from .env..."
    setup_config

    # Rebuild if requested
    if [ "$rebuild" = true ]; then
        print_info "Rebuilding Docker image..."
        cmd_docker_build

        truvag3_load_to_kind "$APP_NAME:latest"
    fi

    kubectl apply -f "$SCRIPT_DIR/k8-deployment.yaml"

    # Restart deployment
    print_info "Restarting deployment..."
    kubectl rollout restart deployment/$APP_NAME -n $NAMESPACE

    print_info "Waiting for rollout to complete..."
    if kubectl rollout status deployment/$APP_NAME -n $NAMESPACE --timeout=120s; then
        print_success "Rollout complete!"
    else
        print_error "Rollout failed"
        kubectl logs -n $NAMESPACE -l app=$APP_NAME --tail=20
        exit 1
    fi
}

# Clean up tool only
cmd_clean() {
    print_header "Cleaning Up Dependency Advisory Tool"

    print_info "Removing tool deployment..."
    kubectl delete -f "$SCRIPT_DIR/k8-deployment.yaml" --ignore-not-found
    kubectl delete configmap "$APP_NAME-env-config" -n "$NAMESPACE" --ignore-not-found
    kubectl delete secret "$APP_NAME-secrets" -n "$NAMESPACE" --ignore-not-found
    print_success "dependency-advisory-tool cleanup complete"
}

# Clean up everything including cluster
cmd_clean_all() {
    print_header "Cleaning Up Everything"

    # Kill port forwards
    pkill -f "kubectl.*port-forward.*$NAMESPACE" 2>/dev/null || true

    # Delete tool
    kubectl delete -f k8-deployment.yaml --ignore-not-found 2>/dev/null || true

    # Delete Kind cluster
    if kind get clusters 2>/dev/null | grep -q "^${CLUSTER_NAME}$"; then
        print_info "Deleting Kind cluster $CLUSTER_NAME..."
        truvag3_delete_cluster
    fi

    print_success "Full cleanup complete"
}

# Reuse deployment so image loading, configuration and readiness stay identical.
cmd_rebuild() {
    DOCKER_NO_CACHE=true cmd_deploy
}

# Show help
cmd_help() {
    echo "Dependency Advisory Tool Setup Script"
    echo ""
    echo "Usage: ./setup.sh <command>"
    echo ""
    echo "Local Development Commands:"
    echo "  build         Build the dependency-advisory-tool binary"
    echo "  run           Build and run the tool locally"
    echo ""
    echo "Kubernetes Cluster Commands:"
    echo "  cluster       Create Kind cluster with port mappings"
    echo "  infra         Setup monitoring infrastructure (Prometheus, Grafana, Jaeger)"
    echo "  full-deploy   Complete deployment: cluster + infra + tool"
    echo ""
    echo "Kubernetes Deployment Commands:"
    echo "  docker-build  Build Docker image"
    echo "  deploy        Build, load, and deploy to Kubernetes"
    echo "  rebuild       Rebuild with --no-cache and redeploy (fresh dependencies)"
    echo "  test          Run test requests against deployed tool"
    echo "  forward       Port forward the tool service only"
    echo "  forward-all   Port forward tool + monitoring dashboards"
    echo "  logs          View tool logs"
    echo "  status        Check deployment status"
    echo "  rollout       Restart deployment to pick up new secrets/config"
    echo "                Use --build flag to rebuild Docker image first"
    echo "  clean         Remove tool deployment only"
    echo "  clean-all     Delete Kind cluster and all resources"
    echo "  help          Show this help message"
    echo ""
    echo "Environment Variables:"
    echo "  REDIS_URL         Redis connection URL (required for run)"
    echo "  PORT              HTTP server port (default: 8405)"
    echo "  TRUVAG3_REDIS_*    Optional Redis connection/authentication settings"
    echo "  No AI provider or advisory API key is required."
    echo ""
    echo "Examples:"
    echo "  ./setup.sh full-deploy    # One-click full deployment"
    echo "  ./setup.sh deploy         # Deploy to existing cluster"
    echo "  ./setup.sh forward-all    # Access all dashboards"
    echo "  ./setup.sh test           # Run capability tests"
    echo "  REDIS_URL=redis://localhost:6379 ./setup.sh run"
}

# Main entry point
case "${1:-help}" in
    build)
        cmd_build
        ;;
    run)
        cmd_run
        ;;
    docker-build)
        load_env
        cmd_docker_build
        ;;
    cluster)
        cmd_cluster
        ;;
    infra)
        cmd_infra
        ;;
    deploy)
        cmd_deploy
        ;;
    rebuild)
        cmd_rebuild
        ;;
    full-deploy)
        cmd_full_deploy
        ;;
    test)
        cmd_test
        ;;
    forward)
        cmd_forward
        ;;
    forward-all)
        cmd_forward_all
        ;;
    logs)
        cmd_logs
        ;;
    status)
        cmd_status
        ;;
    rollout)
        cmd_rollout "$@"
        ;;
    clean)
        cmd_clean
        ;;
    clean-all)
        cmd_clean_all
        ;;
    help|--help|-h)
        cmd_help
        ;;
    *)
        print_error "Unknown command: $1"
        cmd_help
        exit 1
        ;;
esac
