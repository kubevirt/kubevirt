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

function dra_vfio_gpu::state_dir() {
    echo "${KUBEVIRTCI_CONFIG_PATH}/${KUBEVIRT_PROVIDER}/.dra-vfio-gpu"
}

function dra_vfio_gpu::host_root() {
    if [[ -n "${HOST_ROOT:-}" ]]; then
        echo "${HOST_ROOT}"
    elif [[ -d /host ]]; then
        echo "/host"
    else
        echo "/"
    fi
}

# Snapshot initial PCI driver bindings for all NVIDIA devices (0x10de) once per
# cluster lifecycle so cluster-down can rebind any GPU left on vfio-pci.
function dra_vfio_gpu::snapshot_gpu_pci_drivers() {
    local state_dir snapshot_file
    state_dir="$(dra_vfio_gpu::state_dir)"
    snapshot_file="${state_dir}/gpu-pci-drivers"
    [[ -f "${snapshot_file}" || ! -d /sys/bus/pci/devices ]] && return 0

    mkdir -p "${state_dir}"
    : >"${snapshot_file}"
    local dev drv_link drv
    for dev in /sys/bus/pci/devices/*; do
        [[ -r "${dev}/vendor" && "$(cat "${dev}/vendor" 2>/dev/null)" == "0x10de" ]] || continue
        drv_link="$(readlink "${dev}/driver" 2>/dev/null || true)"
        drv="${drv_link:+$(basename "${drv_link}")}"
        echo "$(basename "${dev}") ${drv:-none}" >>"${snapshot_file}"
    done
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
# Uses an isolated config.toml and wrapper scripts under the provider state dir
# so /etc/nvidia-container-runtime/config.toml on the host is never modified.
# Must be called in the current shell (not a subshell) because it exports
# CONTAINERS_CONF_OVERRIDE for the subsequent `kind create cluster` call.
function dra_vfio_gpu::configure_podman_nvidia_runtime() {
    local host_root driver_subpath driver_root state_dir
    host_root="$(dra_vfio_gpu::host_root)"
    driver_subpath="$(dra_vfio_gpu::detect_host_driver_subpath)"
    driver_root="${host_root%/}${driver_subpath}"
    driver_root="${driver_root:-/}"
    state_dir="$(dra_vfio_gpu::state_dir)"
    echo "NVIDIA driver userspace root: '${driver_root}'"

    local cfg="${state_dir}/nvidia-container-runtime/config.toml"
    local runtime_bin hook_bin runtime_wrapper hook_wrapper
    runtime_bin="$(command -v nvidia-container-runtime)"
    hook_bin="$(command -v nvidia-container-runtime-hook || command -v nvidia-container-toolkit || true)"
    runtime_wrapper="${state_dir}/nvidia-container-runtime-wrapper"
    hook_wrapper="${state_dir}/nvidia-container-runtime-hook-wrapper"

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

    if [[ -n "${hook_bin}" ]]; then
        cat >"${hook_wrapper}" <<EOF
#!/usr/bin/env bash
export NVIDIA_CTK_CONFIG_FILE_PATH=$(printf '%q' "${cfg}")
export XDG_CONFIG_HOME=$(printf '%q' "${state_dir}")
exec $(printf '%q' "${hook_bin}") -config $(printf '%q' "${cfg}") "\$@"
EOF
        chmod +x "${hook_wrapper}"
        cat >>"${cfg}" <<EOF

[nvidia-container-runtime-hook]
path = "${hook_wrapper}"
EOF
    fi

    cat >"${runtime_wrapper}" <<EOF
#!/usr/bin/env bash
export NVIDIA_CTK_CONFIG_FILE_PATH=$(printf '%q' "${cfg}")
export XDG_CONFIG_HOME=$(printf '%q' "${state_dir}")
exec $(printf '%q' "${runtime_bin}") "\$@"
EOF
    chmod +x "${runtime_wrapper}"

    local conf_override="${KUBEVIRTCI_CONFIG_PATH}/${KUBEVIRT_PROVIDER}/containers-nvidia.conf"
    mkdir -p "$(dirname "${conf_override}")"
    cat >"${conf_override}" <<EOF
[engine]
runtime = "nvidia"

[engine.runtimes]
nvidia = ["${runtime_wrapper}"]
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
        rm -f "${conf_override}" "${runtime_wrapper}" "${hook_wrapper}"
        rm -rf "${state_dir}/nvidia-container-runtime"
        unset CONTAINERS_CONF_OVERRIDE
        echo "Default OCI runtime restored to: $(podman info --format '{{.Host.OCIRuntime.Name}}' 2>&1 || true)"
    fi
}

function dra_vfio_gpu::setup_runtime() {
    if [[ "${KUBEVIRT_USE_DRA_VFIO_GPU:-false}" != "true" ]]; then
        return 0
    fi

    dra_vfio_gpu::snapshot_gpu_pci_drivers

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

    dra_vfio_gpu::snapshot_gpu_pci_drivers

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

# Rebind any NVIDIA PCI device whose driver differs from the pre-cluster-up
# snapshot (e.g. left on vfio-pci after an aborted test run) and remove the
# isolated .dra-vfio-gpu state directory.
function dra_vfio_gpu::cleanup_host() {
    local state_dir snapshot_file
    state_dir="$(dra_vfio_gpu::state_dir)"
    snapshot_file="${state_dir}/gpu-pci-drivers"

    if [[ -f "${snapshot_file}" && -d /sys/bus/pci/devices ]]; then
        local -a to_rebind=()
        local bdf orig_drv dev drv_link cur_drv
        while read -r bdf orig_drv; do
            dev="/sys/bus/pci/devices/${bdf}"
            [[ -n "${bdf}" && -d "${dev}" ]] || continue
            drv_link="$(readlink "${dev}/driver" 2>/dev/null || true)"
            cur_drv="${drv_link:+$(basename "${drv_link}")}"
            cur_drv="${cur_drv:-none}"
            if [[ "${cur_drv}" != "${orig_drv}" ]]; then
                to_rebind+=("${bdf} ${cur_drv} ${orig_drv}")
            fi
        done <"${snapshot_file}"

        if [[ "${#to_rebind[@]}" -gt 0 ]]; then
            local remounted_sys=false
            if [[ ! -w /sys/bus/pci/drivers_probe ]] && mount -o remount,rw /sys 2>/dev/null; then
                remounted_sys=true
            fi

            echo "Restoring ${#to_rebind[@]} NVIDIA PCI device(s) to original host driver..."
            local entry
            for entry in "${to_rebind[@]}"; do
                read -r bdf cur_drv orig_drv <<<"${entry}"
                printf '\n' >"/sys/bus/pci/devices/${bdf}/driver_override" 2>/dev/null || true
                if [[ "${cur_drv}" != "none" ]]; then
                    printf '%s' "${bdf}" >"/sys/bus/pci/drivers/${cur_drv}/unbind" 2>/dev/null || true
                fi
            done
            for entry in "${to_rebind[@]}"; do
                read -r bdf cur_drv orig_drv <<<"${entry}"
                if [[ "${orig_drv}" != "none" ]]; then
                    printf '%s' "${bdf}" >"/sys/bus/pci/drivers/${orig_drv}/bind" 2>/dev/null \
                        || printf '%s' "${bdf}" >/sys/bus/pci/drivers_probe 2>/dev/null || true
                fi
            done

            if [[ "${remounted_sys}" == "true" ]]; then
                mount -o remount,ro /sys 2>/dev/null || true
            fi
        fi
    fi

    rm -rf "${state_dir}" "${KUBEVIRTCI_CONFIG_PATH}/${KUBEVIRT_PROVIDER}/containers-nvidia.conf"
    unset CONTAINERS_CONF_OVERRIDE
}
