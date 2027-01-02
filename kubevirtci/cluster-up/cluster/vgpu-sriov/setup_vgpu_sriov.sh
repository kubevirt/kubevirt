#!/usr/bin/env bash
set -euo pipefail

SCRIPT_PATH=$(dirname "$(realpath "$0")")
KUBEVIRTCI_PATH=${KUBEVIRTCI_PATH:-$(cd "$SCRIPT_PATH/../.." && pwd)}
KUBEVIRTCI_PATH="$(cd "$KUBEVIRTCI_PATH" && pwd)/"
if [ -z "${KUBEVIRT_PROVIDER:-}" ]; then
    echo 'KUBEVIRT_PROVIDER is not set' >&2
    exit 1
fi

LABEL_KEY=vgpu_sriov_capable
LABEL_VALUE=true
ssh_to_node() {
    "${KUBEVIRTCI_PATH}/ssh.sh" "$@"
}

run_step() {
    local label=$1
    shift
    local log
    log=$(mktemp)

    printf '  %-30s' "$label"
    if "$@" >"$log" 2>&1; then
        echo OK
        rm -f "$log"
    else
        echo FAILED >&2
        cat "$log" >&2
        rm -f "$log"
        return 1
    fi
}

install_build_deps() {
    local node=$1
    ssh_to_node "$node" "if test -f /lib/modules/\$(uname -r)/build/Makefile && command -v gcc >/dev/null && command -v make >/dev/null && rpm -q elfutils-libelf-devel >/dev/null 2>&1; then exit 0; fi; sudo dnf install -y kernel-devel-\$(uname -r) gcc make elfutils-libelf-devel"
    ssh_to_node "$node" "test -f /lib/modules/\$(uname -r)/build/Makefile && command -v make && command -v gcc"
}

copy_module_source() {
    local node=$1
    local encoded

    encoded=$(tar -C "$SCRIPT_PATH" -cz configure_node.sh \
        fake-iommu/{Makefile,fake-iommu.c} fake-pci/{Makefile,fake-pci-sriov.c} \
        -C "$SCRIPT_PATH/../vgpu-nvidia" \
        fake-nvidia-provider | base64 | tr -d '\n')
    ssh_to_node "$node" "sudo rm -rf /tmp/vgpu-sriov && sudo mkdir -p /tmp/vgpu-sriov && printf '%s' '$encoded' | base64 -d | sudo tar xzf - -C /tmp/vgpu-sriov"
}

compile_module() {
    local node=$1

    ssh_to_node "$node" 'cd /tmp/vgpu-sriov && bash configure_node.sh build'
    ssh_to_node "$node" 'test -s /tmp/vgpu-sriov/fake-iommu/fake-iommu.ko && test -s /tmp/vgpu-sriov/fake-pci/fake-pci-sriov.ko && test -s /tmp/vgpu-sriov/fake-nvidia-provider/fake-nvidia-provider.ko'
}

load_module() {
    ssh_to_node "$1" 'cd /tmp/vgpu-sriov && bash configure_node.sh load'
}

verify_module() {
    ssh_to_node "$1" 'cd /tmp/vgpu-sriov && bash configure_node.sh verify'
}

label_node() {
    kubectl label node "$1" "$LABEL_KEY=$LABEL_VALUE" --overwrite >/dev/null
}

unlabel_node() {
    local value

    value=$(kubectl get node "$1" -o "jsonpath={.metadata.labels.$LABEL_KEY}") || return
    if [ -n "$value" ]; then
        kubectl label node "$1" "$LABEL_KEY-" >/dev/null
    fi
}

setup_node_vgpu() {
    local node=$1

    echo "$node:"
    unlabel_node "$node"
    run_step 'Install build dependencies' install_build_deps "$node"
    run_step 'Copy module source' copy_module_source "$node"
    run_step 'Build kernel modules' compile_module "$node"
    run_step 'Load kernel modules' load_module "$node"
    run_step 'Verify PF and VFs' verify_module "$node"
    run_step 'Label worker node' label_node "$node"
}

check_module_status() {
    local node=$1
    echo "===== Module status on $node ====="
    ssh_to_node "$node" "lsmod | grep -E 'fake_(iommu|pci|nvidia_provider)' || true"
    ssh_to_node "$node" "lspci -Dnn | grep 'faca:' || true"
}

unload_module() {
    local node=$1
    echo "===== Unloading modules from $node ====="
    ssh_to_node "$node" 'if test -d /sys/module/fake_pci_sriov; then sudo rmmod fake-pci-sriov; fi'
    ssh_to_node "$node" 'if test -d /sys/module/fake_iommu; then sudo rmmod fake-iommu; fi'
    ssh_to_node "$node" 'if ! test -d /sys/module/fake_pci && test -d /sys/module/fake_nvidia_provider; then sudo rmmod fake-nvidia-provider; fi'
    unlabel_node "$node"
}

usage() {
    echo "Usage: $0 [setup|compile|load|unload|status|deps] [node]"
}

get_worker_nodes() {
    kubectl get nodes -l node-role.kubernetes.io/worker -o custom-columns=:.metadata.name --no-headers
}

dispatch_node_command() {
    case "$1" in
        setup)
            setup_node_vgpu "$2"
            ;;
        compile)
            copy_module_source "$2"
            compile_module "$2"
            ;;
        load)
            load_module "$2"
            ;;
        unload)
            unload_module "$2"
            ;;
        status)
            check_module_status "$2"
            ;;
        deps)
            install_build_deps "$2"
            ;;
    esac
}

command=${1:-setup}
target_node=${2:-}

if (( $# > 2 )); then
    usage
    exit 1
fi

case "$command" in
    setup|compile|load|unload|status|deps)
        ;;
    help|-h|--help)
        usage
        exit 0
        ;;
    *)
        usage >&2
        exit 1
        ;;
esac

nodes=${target_node:-$(get_worker_nodes)}
if [ -z "$nodes" ]; then
    echo 'ERROR: No worker nodes found.' >&2
    exit 1
fi

for node in $nodes; do
    dispatch_node_command "$command" "$node"
done
