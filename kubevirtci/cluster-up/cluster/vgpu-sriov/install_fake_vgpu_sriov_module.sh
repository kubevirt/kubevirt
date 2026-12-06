#!/usr/bin/env bash
set -euo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
KUBEVIRT_PROVIDER=${KUBEVIRT_PROVIDER:?Set KUBEVIRT_PROVIDER to the running cluster provider}

echo "Installing PCI-backed fake vGPU SR-IOV provider on ${KUBEVIRT_PROVIDER} worker nodes..."
"$script_dir/setup_vgpu_sriov.sh" setup "$@"
echo "PCI-backed fake vGPU SR-IOV provider installed on ${KUBEVIRT_PROVIDER} worker nodes."
