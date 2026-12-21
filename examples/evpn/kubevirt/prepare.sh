#!/bin/bash
set -euo pipefail
set -x
CURRENT_PATH=$(dirname "$0")

# shellcheck source=/dev/null
source "${CURRENT_PATH}/../../common.sh"

DEMO_MODE=true make -C "${REPO_ROOT}" deploy

kubectl apply -f https://github.com/kubevirt/kubevirt/releases/download/v1.5.2/kubevirt-operator.yaml
kubectl apply -f https://github.com/kubevirt/kubevirt/releases/download/v1.5.2/kubevirt-cr.yaml
# Patch KubeVirt to allow scheduling on control-planes, so we can test live migration between two nodes
kubectl patch -n kubevirt kubevirt kubevirt --type merge --patch '{"spec": {"workloads": {"nodePlacement": {"tolerations": [{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}]}}}}'
kubectl wait --for=condition=Available kubevirt/kubevirt -n kubevirt --timeout=10m

apply_manifests_with_retries openpe.yaml workload.yaml
