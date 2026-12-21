#!/bin/bash
set -euo pipefail
set -x
CURRENT_PATH=$(dirname "$0")

# shellcheck source=/dev/null
source "${CURRENT_PATH}/../../common.sh"

DEMO_MODE=true make -C "${REPO_ROOT}" deploy

apply_manifests_with_retries openpe.yaml workload.yaml
