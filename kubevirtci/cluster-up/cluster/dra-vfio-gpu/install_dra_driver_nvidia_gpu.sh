#!/usr/bin/env bash
#
# This file is part of the KubeVirt project
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Copyright The KubeVirt Authors.
#

set -e
set -o pipefail

# KUBEVIRT_USE_DRA_VFIO_GPU is the single switch for the driver, so that calling
# this script from a cluster that does not want it is a no-op.
if [[ "${KUBEVIRT_USE_DRA_VFIO_GPU:-false}" != "true" ]]; then
    echo "KUBEVIRT_USE_DRA_VFIO_GPU is not true, not installing dra-driver-nvidia-gpu"
    exit 0
fi

: "${KUBEVIRT_PROVIDER:?FATAL: missing KUBEVIRT_PROVIDER}"

SCRIPT_PATH="$(dirname "$(realpath "$0")")"
: "${KUBEVIRTCI_CONFIG_PATH:="$(cd "${SCRIPT_PATH}/../../.." && pwd)/_ci-configs"}"
source "${SCRIPT_PATH}/../../../hack/detect_cri.sh"
source "${SCRIPT_PATH}/../../../hack/ensure_helm.sh"

CRI_BIN="${CRI_BIN:-$(detect_cri)}"

DRA_DRIVER_CHART="${DRA_DRIVER_CHART:-oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu}"
DRA_DRIVER_REPO_URL="${DRA_DRIVER_REPO_URL:-}"
DRA_DRIVER_VERSION="${DRA_DRIVER_VERSION:-0.5.1}"
DRA_DRIVER_RELEASE="${DRA_DRIVER_RELEASE:-dra-driver-nvidia-gpu}"
DRA_DRIVER_NAMESPACE="${DRA_DRIVER_NAMESPACE:-dra-driver-nvidia-gpu}"
DRA_DRIVER_HELM_ARGS="${DRA_DRIVER_HELM_ARGS:---set featureGates.PassthroughSupport=true --set featureGates.DeviceMetadata=true}"
DRA_DRIVER_NAME="${DRA_DRIVER_NAME:-gpu.nvidia.com}"
DRA_DEVICE_CLASS="${DRA_DEVICE_CLASS:-vfio.gpu.nvidia.com}"
DRA_DRIVER_ROOT="${DRA_DRIVER_ROOT:-}"
GPU_NODES="${GPU_NODES:-}"
GPU_RESOURCES_OVERRIDE="${GPU_RESOURCES_OVERRIDE:-auto}"
RESOURCESLICE_TIMEOUT="${RESOURCESLICE_TIMEOUT:-300}"

KUBECONFIG="${KUBEVIRTCI_CONFIG_PATH}/${KUBEVIRT_PROVIDER}/.kubeconfig"
export KUBECONFIG
KUBECTL="${KUBEVIRTCI_CONFIG_PATH}/${KUBEVIRT_PROVIDER}/.kubectl --kubeconfig=${KUBECONFIG}"

function _kubectl() {
    ${KUBECTL} "$@"
}

function cluster_preflight() {
    if ! _kubectl get --raw /livez >/dev/null 2>&1; then
        echo "FATAL: cluster is not reachable/healthy" >&2
        return 1
    fi

    if ! _kubectl api-resources --api-group=resource.k8s.io -o name | grep -q '^resourceslices'; then
        echo "FATAL: cluster does not serve resource.k8s.io/resourceslices (DRA not enabled?)" >&2
        return 1
    fi
}

function resolve_gpu_nodes() {
    if [[ -n "${GPU_NODES}" ]]; then
        echo "${GPU_NODES}"
        return 0
    fi
    _kubectl get nodes -o jsonpath='{.items[*].metadata.name}'
}

# Kind mounts /sys read-only by default. dra-driver-nvidia-gpu with
# PassthroughSupport needs writable /sys to unbind GPUs from nvidia and bind
# them to vfio-pci, and libvirt/virt-launcher needs /dev/vfio/vfio accessible.
function prepare_kind_nodes_for_vfio() {
    [[ "${KUBEVIRT_PROVIDER}" == kind-* ]] || return 0

    local node
    for node in $1; do
        echo "Preparing kind node '${node}' for VFIO passthrough..."
        "${CRI_BIN}" exec "${node}" mount -o remount,rw /sys
        "${CRI_BIN}" exec "${node}" sh -c 'if [ -e /dev/vfio/vfio ]; then chmod 666 /dev/vfio/vfio; fi'
    done
}

function label_gpu_nodes() {
    local node
    for node in $1; do
        echo "Labelling GPU node '${node}' with nvidia.com/gpu.present=true"
        _kubectl label node "${node}" nvidia.com/gpu.present=true --overwrite
    done
}

function device_plugin_present() {
    if _kubectl get nodes -o jsonpath='{range .items[*]}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}' 2>/dev/null | grep -q '[1-9]'; then
        echo "a node advertises nvidia.com/gpu (device plugin)"
        return 0
    fi
    if _kubectl get ds -A -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null | grep -Eq 'nvidia.*device-plugin'; then
        echo "an nvidia device plugin DaemonSet exists"
        return 0
    fi
    return 1
}

function gpu_resources_override_args() {
    local why
    case "${GPU_RESOURCES_OVERRIDE}" in
        true)
            echo "--set gpuResourcesEnabledOverride=true"
            ;;
        false) ;;
        *)
            if why="$(device_plugin_present)"; then
                echo "NOTE: not setting gpuResourcesEnabledOverride: ${why}" >&2
            else
                echo "No NVIDIA device plugin found, setting gpuResourcesEnabledOverride=true" >&2
                echo "--set gpuResourcesEnabledOverride=true"
            fi
            ;;
    esac
}

# Where, as seen from the node, is the NVIDIA driver userspace (NVML)?
# DRA_DRIVER_ROOT overrides. On kind clusters, probe the node's own root and
# the host root mounted at /host and return the first that has libnvidia-ml;
# default to "/".
function detect_driver_root() {
    local probe_node="$1"

    if [[ -n "${DRA_DRIVER_ROOT}" ]]; then
        echo "${DRA_DRIVER_ROOT}"
        return 0
    fi
    if [[ "${KUBEVIRT_PROVIDER}" != kind-* ]]; then
        echo "/"
        return 0
    fi

    local root
    for root in "" /host /host/run/nvidia/driver /run/nvidia/driver; do
        if "${CRI_BIN}" exec "${probe_node}" sh -c \
            "for f in ${root}/usr/lib64/libnvidia-ml.so.1 ${root}/usr/lib/*/libnvidia-ml.so.1 ${root}/usr/local/nvidia/lib64/libnvidia-ml.so.1; do [ -e \"\$f\" ] && echo \"found \$f\" >&2 && exit 0; done; exit 1"; then
            echo "${root:-/}"
            return 0
        fi
        echo "no libnvidia-ml under '${root:-/}' in ${probe_node}" >&2
    done
    echo "/"
}

function create_privileged_driver_namespace() {
    _kubectl get namespace "${DRA_DRIVER_NAMESPACE}" >/dev/null 2>&1 || _kubectl create namespace "${DRA_DRIVER_NAMESPACE}"
    _kubectl label namespace "${DRA_DRIVER_NAMESPACE}" \
        pod-security.kubernetes.io/enforce=privileged \
        pod-security.kubernetes.io/warn=privileged \
        pod-security.kubernetes.io/audit=privileged \
        --overwrite
}

function install_driver() {
    local probe_node="$1"
    local helm_bin
    helm_bin="$(ensure_helm)"

    if [[ "${DRA_DRIVER_CHART}" != oci://* && -n "${DRA_DRIVER_REPO_URL}" ]]; then
        "${helm_bin}" repo add "${DRA_DRIVER_CHART%%/*}" "${DRA_DRIVER_REPO_URL}"
        "${helm_bin}" repo update
    fi

    local -a version_flag=()
    if [[ -n "${DRA_DRIVER_VERSION}" ]]; then
        version_flag=(--version "${DRA_DRIVER_VERSION}")
    fi

    local override_args driver_root
    override_args="$(gpu_resources_override_args)"
    driver_root="$(detect_driver_root "${probe_node}")"
    echo "Using nvidiaDriverRoot=${driver_root}"

    local -a helm_args=(
        upgrade --install "${DRA_DRIVER_RELEASE}" "${DRA_DRIVER_CHART}"
        "${version_flag[@]}"
        --kubeconfig "${KUBECONFIG}"
        --namespace "${DRA_DRIVER_NAMESPACE}"
        --set "nvidiaDriverRoot=${driver_root}"
        --set resources.gpus.enabled=true
        --set gpuResourcesEnabledOverride=true
        --set featureGates.PassthroughSupport=true
        --set featureGates.DeviceMetadata=true
        --set resources.computeDomains.enabled=false
        --set "kubeletPlugin.tolerations[0].operator=Exists"
    )

    set -f

    "${helm_bin}" "${helm_args[@]}" ${override_args} ${DRA_DRIVER_HELM_ARGS} --wait --timeout 5m
    set +f
}

function wait_for_resourceslices() {
    echo "Waiting up to ${RESOURCESLICE_TIMEOUT}s for DeviceClass ${DRA_DEVICE_CLASS} and VFIO ResourceSlices from ${DRA_DRIVER_NAME}..."
    local deadline=$((SECONDS + RESOURCESLICE_TIMEOUT))
    while ((SECONDS < deadline)); do
        if _kubectl get deviceclass "${DRA_DEVICE_CLASS}" >/dev/null 2>&1; then
            local vfio_count
            vfio_count=$(_kubectl get resourceslices \
                --field-selector "spec.driver=${DRA_DRIVER_NAME}" \
                -o jsonpath='{range .items[*]}{range .spec.devices[*]}{.attributes.type.string}{"\n"}{end}{end}' 2>/dev/null \
                | grep -cx 'vfio' || true)
            if [[ "${vfio_count:-0}" -gt 0 ]]; then
                echo "Found DeviceClass ${DRA_DEVICE_CLASS} and ${vfio_count} VFIO GPU device(s) in ResourceSlices for ${DRA_DRIVER_NAME}"
                return 0
            fi
        fi
        sleep 5
    done

    echo "FATAL: DeviceClass ${DRA_DEVICE_CLASS} or VFIO GPU devices in ResourceSlices for ${DRA_DRIVER_NAME} did not appear" >&2
    _kubectl get deviceclasses >&2 || true
    _kubectl get resourceslices -o wide >&2 || true
    _kubectl get pods -n "${DRA_DRIVER_NAMESPACE}" -o wide >&2 || true
    _kubectl describe pods -n "${DRA_DRIVER_NAMESPACE}" >&2 || true
    _kubectl logs -n "${DRA_DRIVER_NAMESPACE}" -l app.kubernetes.io/name=dra-driver-nvidia-gpu --all-containers --tail=100 >&2 || true
    return 1
}

function main() {
    echo "===== Configuring cluster for NVIDIA VFIO GPU DRA ====="
    cluster_preflight

    local gpu_nodes first_node
    gpu_nodes="$(resolve_gpu_nodes)"
    if [[ -z "${gpu_nodes}" ]]; then
        echo "FATAL: no Kubernetes nodes found" >&2
        exit 1
    fi
    first_node="${gpu_nodes%% *}"

    prepare_kind_nodes_for_vfio "${gpu_nodes}"
    label_gpu_nodes "${gpu_nodes}"
    create_privileged_driver_namespace

    echo ""
    echo "===== Installing dra-driver-nvidia-gpu ====="
    install_driver "${first_node}"

    echo ""
    echo "===== Waiting for dra-driver-nvidia-gpu VFIO ResourceSlices ====="
    wait_for_resourceslices

    echo ""
    echo "===== dra-driver-nvidia-gpu is ready ====="
    _kubectl get deviceclass "${DRA_DEVICE_CLASS}"
    _kubectl get pods -n "${DRA_DRIVER_NAMESPACE}" -o wide
    _kubectl get resourceslices -o wide
}

main "$@"
