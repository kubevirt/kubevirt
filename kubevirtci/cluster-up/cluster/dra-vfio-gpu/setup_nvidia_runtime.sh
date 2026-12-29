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

# Helpers sourced by kind/common.sh when KUBEVIRT_USE_DRA_VFIO_GPU=true.
# Configures the NVIDIA container runtime (with fallback to the default OCI
# runtime) and injects the host/GPU/VFIO extraMounts into kind.yaml so that
# dra-driver-nvidia-gpu can discover and prepare physical NVIDIA GPUs for VFIO
# passthrough inside a kind node.

function dra_vfio_gpu::host_root() {
    if [[ -n "${HOST_ROOT:-}" ]]; then
        echo "${HOST_ROOT}"
    elif [[ -d /host ]]; then
        echo "/host"
    else
        echo "/"
    fi
}

# Where on the node (relative to host_root) is the NVIDIA driver userspace?
# "" when installed directly on the host, "/run/nvidia/driver" when the GPU
# operator runs the driver as a container whose rootfs is mounted there.
function dra_vfio_gpu::detect_host_driver_subpath() {
    local host_root
    host_root="$(dra_vfio_gpu::host_root)"
    host_root="${host_root%/}"

    local sub f
    for sub in "" /run/nvidia/driver; do
        for f in \
            "${host_root}${sub}"/usr/lib64/libnvidia-ml.so.1 \
            "${host_root}${sub}"/usr/lib/*/libnvidia-ml.so.1 \
            "${host_root}${sub}"/usr/local/nvidia/lib64/libnvidia-ml.so.1; do
            if [[ -e "${f}" ]]; then
                echo "${sub}"
                return 0
            fi
        done
    done
    echo ""
}

function dra_vfio_gpu::install_nvidia_container_toolkit() {
    if command -v nvidia-container-runtime >/dev/null 2>&1; then
        echo "nvidia-container-runtime is already installed: $(command -v nvidia-container-runtime)"
        return 0
    fi

    if ! command -v dnf >/dev/null 2>&1; then
        echo "WARN: nvidia-container-runtime not found and dnf is unavailable; skipping toolkit install" >&2
        return 1
    fi

    echo "Installing nvidia-container-toolkit..."
    curl -fsSL https://nvidia.github.io/libnvidia-container/stable/rpm/nvidia-container-toolkit.repo \
        -o /etc/yum.repos.d/nvidia-container-toolkit.repo || return 1
    dnf install -y nvidia-container-toolkit || return 1
    nvidia-ctk --version || true
}

# Configure podman to use the NVIDIA container runtime so that kind node
# containers started with the accept-nvidia-visible-devices-as-volume-mounts
# convention get the host driver libraries and /dev/nvidia* injected.
# Must be called in the current shell (not a subshell) because it exports
# CONTAINERS_CONF_OVERRIDE for the subsequent `kind create cluster` call.
function dra_vfio_gpu::configure_podman_nvidia_runtime() {
    local host_root driver_subpath driver_root
    host_root="$(dra_vfio_gpu::host_root)"
    driver_subpath="$(dra_vfio_gpu::detect_host_driver_subpath)"
    driver_root="${host_root%/}${driver_subpath}"
    driver_root="${driver_root:-/}"
    echo "NVIDIA driver userspace root: '${driver_root}'"

    local cfg="/etc/nvidia-container-runtime/config.toml"
    mkdir -p "$(dirname "${cfg}")"
    cat >"${cfg}" <<EOF
accept-nvidia-visible-devices-as-volume-mounts = true

[nvidia-container-cli]
# The driver userspace libraries live on the node, not in this container.
root = "${driver_root}"
# Do not touch device cgroups when running inside a privileged container.
no-cgroups = true

[nvidia-container-runtime]
mode = "legacy"
runtimes = ["crun", "runc"]
EOF

    local runtime_bin
    runtime_bin="$(command -v nvidia-container-runtime)"
    local conf_override="${KUBEVIRTCI_CONFIG_PATH}/${KUBEVIRT_PROVIDER}/containers-nvidia.conf"
    mkdir -p "$(dirname "${conf_override}")"
    cat >"${conf_override}" <<EOF
[engine]
runtime = "nvidia"

[engine.runtimes]
nvidia = ["${runtime_bin}"]
EOF

    # Force podman to pick up the NVIDIA runtime regardless of system/user
    # containers.conf precedence (kind invokes plain "podman").
    export CONTAINERS_CONF_OVERRIDE="${conf_override}"
    echo "Configured podman default OCI runtime: $(podman info --format '{{.Host.OCIRuntime.Name}}' 2>&1 || true)"

    # Smoke test: verify a plain container actually starts with the NVIDIA
    # runtime. If the hook fails here, every `podman run` (including kind node
    # creation) would fail, so fall back to the default OCI runtime — the kind
    # node is privileged (all /dev/nvidia*) and gets the host root at /host.
    local smoke_image="${DRA_VFIO_GPU_SMOKE_IMAGE:-registry.fedoraproject.org/fedora-minimal:latest}"
    echo "Smoke testing podman NVIDIA runtime with ${smoke_image}..."
    if ! podman run --rm --runtime nvidia \
        -v /dev/null:/var/run/nvidia-container-devices/all \
        "${smoke_image}" \
        sh -c 'ls -la /dev/nvidia* ; ls /usr/lib64/libnvidia-ml* 2>&1 || true'; then
        echo "WARN: podman NVIDIA runtime smoke test failed; keeping default OCI runtime for kind node" >&2
        rm -f "${conf_override}"
        unset CONTAINERS_CONF_OVERRIDE
        echo "Default OCI runtime restored to: $(podman info --format '{{.Host.OCIRuntime.Name}}' 2>&1 || true)"
    fi
}

function dra_vfio_gpu::setup_runtime() {
    if [[ "${KUBEVIRT_USE_DRA_VFIO_GPU:-false}" != "true" ]]; then
        return 0
    fi

    if [[ "${CRI_BIN}" != "podman" ]]; then
        echo "CRI_BIN=${CRI_BIN}: skipping podman NVIDIA runtime configuration (using /host mount for driver root)"
        return 0
    fi

    if ! dra_vfio_gpu::install_nvidia_container_toolkit; then
        echo "WARN: continuing without nvidia-container-toolkit; kind node will rely on /host mount" >&2
        return 0
    fi

    if ! dra_vfio_gpu::configure_podman_nvidia_runtime; then
        echo "WARN: podman NVIDIA runtime configuration failed; kind node will rely on /host mount" >&2
        unset CONTAINERS_CONF_OVERRIDE
    fi
}

function dra_vfio_gpu::add_extra_mounts() {
    if [[ "${KUBEVIRT_USE_DRA_VFIO_GPU:-false}" != "true" ]]; then
        return 0
    fi

    local kind_cfg="${KUBEVIRTCI_CONFIG_PATH}/${KUBEVIRT_PROVIDER}/kind.yaml"
    local host_root
    host_root="$(dra_vfio_gpu::host_root)"

    cat <<EOF >>"${kind_cfg}"
  - containerPath: /var/run/nvidia-container-devices/all
    hostPath: /dev/null
EOF

    if [[ -d "${host_root}" ]]; then
        cat <<EOF >>"${kind_cfg}"
  - containerPath: /host
    hostPath: ${host_root}
    readOnly: true
EOF
    fi

    # Mount /dev/vfio so that VFIO group device nodes created by vfio-pci on
    # the host (and /dev/vfio/vfio) are visible inside the kind node container.
    # Avoid duplicating the mount if the vgpu provider already added it.
    if [[ ! "${KUBEVIRT_PROVIDER}" =~ vgpu.* ]]; then
        if [[ ! -d /dev/vfio ]] && command -v modprobe >/dev/null 2>&1; then
            modprobe vfio-pci 2>/dev/null || true
        fi
        if [[ -d /dev/vfio ]]; then
            cat <<EOF >>"${kind_cfg}"
  - containerPath: /dev/vfio
    hostPath: /dev/vfio
EOF
        fi
    fi
}
