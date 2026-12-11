#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROUTER_IMAGE="${ROUTER_IMAGE:-quay.io/openperouter/router:main}"

OPENPEROUTER_IMAGE="${OPENPEROUTER_IMAGE:-$ROUTER_IMAGE}"

source "$SCRIPT_DIR/../clab/common.sh"

log_info() {
    echo "[INFO] $*"
}

log_warn() {
    echo "[WARN] $*"
}

log_error() {
    echo "[ERROR] $*"
}

load_image_to_node() {
    local NODE="$1"
    local IMAGE="$2"
    local TEMP_TAR="/tmp/$(basename $IMAGE | tr '/:' '_')-update.tar"

    log_info "    Loading image $IMAGE..."
    $CONTAINER_ENGINE_CLI save "$IMAGE" -o "$TEMP_TAR" 2>/dev/null || {
        log_warn "Failed to save image $IMAGE"
        return 1
    }

    if [[ -f "$TEMP_TAR" ]]; then
        $CONTAINER_ENGINE_CLI cp "$TEMP_TAR" "$NODE:/var/tmp/image-update.tar"
        $CONTAINER_ENGINE_CLI exec "$NODE" podman load -i /var/tmp/image-update.tar
        $CONTAINER_ENGINE_CLI exec "$NODE" rm /var/tmp/image-update.tar
        rm "$TEMP_TAR"
        log_info "    Image $IMAGE loaded successfully"
        return 0
    fi
    return 1
}

verify_grout_tap() {
    local node="$1"

    $CONTAINER_ENGINE_CLI exec "$node" podman inspect grout | jq -e --arg image "$ROUTER_IMAGE" '
        .[0] |
        .ImageName == $image and
        (.Args | index("--test-mode") != null and index("--verbose") != null and
            index("--socket-mode") != null and index("0666") != null) and
        ([
            "GROUT_FIB4_ALGORITHM=DUMMY",
            "GROUT_FIB6_ALGORITHM=DUMMY",
            "GROUT_MAX_MTU=9500",
            "GROUT_SOCK_PATH=/var/run/grout/grout.sock",
            "GROUT_OVERRIDE_RP_FILTER=true",
            "GROUT_MAX_IFACES=128",
            "GROUT_MEMPOOL_CHUNK_SIZE=16384",
            "GROUT_MAX_NEXTHOPS=4096",
            "GROUT_MAX_ROUTES=4096",
            "GROUT_MAX_FDB_ENTRIES=512",
            "GROUT_MAX_CONNTRACKS=128",
            "GROUT_PORT_QUEUE_SIZE=128"
        ] - .Config.Env | length == 0) and
        ([.Mounts[].Destination] | index("/dev/hugepages") == null and index("/dev/vfio") == null)
    ' >/dev/null &&
    $CONTAINER_ENGINE_CLI exec "$node" podman inspect controller | jq -e '
        .[0].Args | index("--grout-tap-underlay") != null
    ' >/dev/null &&
    $CONTAINER_ENGINE_CLI exec "$node" podman exec grout /bin/sh -c 'test -c /dev/net/tun' &&
    $CONTAINER_ENGINE_CLI exec "$node" podman exec grout grcli -e
}

if [[ $# -lt 1 ]]; then
    log_error "Usage: $0 <kind-cluster-name>"
    log_error "Example: $0 my-cluster"
    exit 1
fi

CLUSTER_NAME="$1"

NODES=$(${KIND_COMMAND} get nodes --name "$CLUSTER_NAME" 2>/dev/null)
if [[ -z "$NODES" ]]; then
    log_error "No nodes found for kind cluster: $CLUSTER_NAME"
    log_error "Please check that the cluster exists with: ${KIND_COMMAND} get clusters"
    exit 1
fi

for NODE in $NODES; do
    log_info "Deploying to node: $NODE"

    load_image_to_node "$NODE" "$OPENPEROUTER_IMAGE"
    if [[ "$OPENPEROUTER_IMAGE" != "$ROUTER_IMAGE" ]]; then
        load_image_to_node "$NODE" "$ROUTER_IMAGE"
    fi

    log_info "  Installing the bootstrap unit..."
    $CONTAINER_ENGINE_CLI cp "$SCRIPT_DIR/openperouter-bootstrap.service" \
        "$NODE:/etc/systemd/system/openperouter-bootstrap.service"
    $CONTAINER_ENGINE_CLI exec "$NODE" bash -c "mkdir -p /etc/systemd/system/openperouter-bootstrap.service.d && \
        printf '[Service]\nEnvironment=OPENPEROUTER_IMAGE=%s\n' '$OPENPEROUTER_IMAGE' \
        > /etc/systemd/system/openperouter-bootstrap.service.d/image.conf"
    $CONTAINER_ENGINE_CLI exec "$NODE" systemctl daemon-reload
    $CONTAINER_ENGINE_CLI exec "$NODE" systemctl enable openperouter-bootstrap.service

    # A redeploy is meant to be a reboot. Rebooting kind nodes is not
    # practical, so emulate it: stop the runtime, then rerun bootstrap.
    log_info "  Running bootstrap..."
    $CONTAINER_ENGINE_CLI exec "$NODE" systemctl stop routerpod-pod.service controllerpod-pod.service 2>/dev/null || true
    if ! $CONTAINER_ENGINE_CLI exec "$NODE" systemctl restart openperouter-bootstrap.service; then
        log_error "Bootstrap failed on $NODE"
        $CONTAINER_ENGINE_CLI exec "$NODE" journalctl -u openperouter-bootstrap.service --no-pager -n 50 || true
        if [[ "${GROUT_TAP_FIXTURE:-false}" == true ]]; then
            $CONTAINER_ENGINE_CLI exec "$NODE" journalctl -u grout.service -u frr.service -u controller.service --no-pager -n 100 || true
        fi
        exit 1
    fi

    if [[ "${GROUT_TAP_FIXTURE:-false}" == true ]]; then
        if ! verify_grout_tap "$NODE"; then
            log_error "Effective Grout TAP settings differ from the CI profile on $NODE"
            $CONTAINER_ENGINE_CLI exec "$NODE" podman inspect grout controller
            exit 1
        fi
    fi

    echo ""
done

# Show status for all nodes
log_info "Deployment complete! Showing service status for all nodes:"
echo ""

for NODE in $NODES; do
    log_info "Status for $NODE:"
    $CONTAINER_ENGINE_CLI exec "$NODE" systemctl status routerpod-pod.service --no-pager -l 2>&1 || true
    echo ""
    $CONTAINER_ENGINE_CLI exec "$NODE" systemctl status controllerpod-pod.service --no-pager -l 2>&1 || true
    echo ""
    log_info "Running containers on $NODE:"
    $CONTAINER_ENGINE_CLI exec "$NODE" podman ps --format "table {{.Names}}\t{{.Status}}\t{{.Image}}" 2>&1 || true
    echo ""
done

