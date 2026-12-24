#!/bin/bash

set -xeo pipefail

# Default values for env vars, can be overridden by user input
KVM_HYPERVISOR_DEVICE="kvm"
KVM_VIRTTYPE="kvm"

if [ -z "$HYPERVISOR_DEVICE" ] || [ -z "$PREFERRED_VIRTTYPE" ]; then
    echo "Warning: Env vars HYPERVISOR_DEVICE or PREFERRED_VIRTTYPE not set. Defaulting to KVM values for both vars"
    echo "Currently specified values: HYPERVISOR_DEVICE='$HYPERVISOR_DEVICE', PREFERRED_VIRTTYPE='$PREFERRED_VIRTTYPE'"
    HYPERVISOR_DEVICE="$KVM_HYPERVISOR_DEVICE"
    PREFERRED_VIRTTYPE="$KVM_VIRTTYPE"
fi

ARCH=$(uname -m)
MACHINE=q35
if [ "$ARCH" == "aarch64" ]; then
  MACHINE=virt
elif [ "$ARCH" == "s390x" ]; then
  MACHINE=s390-ccw-virtio
elif [ "$ARCH" != "x86_64" ]; then
  exit 0
fi

set +o pipefail

HYPERVISOR_DEV_PATH="/dev/${HYPERVISOR_DEVICE}"
HYPERVISOR_DEV_MINOR=$(grep -w ${HYPERVISOR_DEVICE} /proc/misc | cut -f 1 -d' ')
set -o pipefail

VIRTTYPE=qemu

if [ ! -e "$HYPERVISOR_DEV_PATH" ] && [ -n "$HYPERVISOR_DEV_MINOR" ]; then
  mknod "$HYPERVISOR_DEV_PATH" c 10 "$HYPERVISOR_DEV_MINOR"
fi

if [ -e "$HYPERVISOR_DEV_PATH" ]; then
    chmod o+rw "$HYPERVISOR_DEV_PATH"
    VIRTTYPE=${PREFERRED_VIRTTYPE}
fi

if [ -e /dev/sev ]; then
  # QEMU requires RW access to query SEV capabilities
  chmod o+rw /dev/sev
fi

virtqemud -d

EXPAND_CPU_FEATURES=""
if virsh domcapabilities --help 2>&1 | grep -q -- '--expand-cpu-features'; then
   EXPAND_CPU_FEATURES="--expand-cpu-features"
fi

SUPPORTED_CPU_FEATURES=""
if virsh domcapabilities --help 2>&1 | grep -q -- '--supported-cpu-features'; then
   SUPPORTED_CPU_FEATURES="--supported-cpu-features"
fi

virsh domcapabilities --machine $MACHINE --arch $ARCH --virttype $VIRTTYPE $EXPAND_CPU_FEATURES > /var/lib/kubevirt-node-labeller/virsh_domcapabilities.xml

# hypervisor-cpu-baseline command only works on x86 and s390x
if [ "$ARCH" == "x86_64" ] || [ "$ARCH" == "s390x" ]; then
   virsh domcapabilities --machine $MACHINE --arch $ARCH --virttype $VIRTTYPE $EXPAND_CPU_FEATURES $SUPPORTED_CPU_FEATURES | virsh hypervisor-cpu-baseline --features /dev/stdin --machine $MACHINE --arch $ARCH --virttype $VIRTTYPE > /var/lib/kubevirt-node-labeller/supported_features.xml
fi

virsh capabilities > /var/lib/kubevirt-node-labeller/capabilities.xml

# Detect cross-architecture emulation capabilities by probing for the
# cross-arch QEMU emulator via virsh domcapabilities. The resulting XML
# file is read by the node labeller to decide whether to advertise the
# cross-arch vm-arch label.
if [ "$ARCH" == "x86_64" ]; then
  virsh domcapabilities --machine virt --arch aarch64 --virttype qemu > /var/lib/kubevirt-node-labeller/virsh_domcapabilities_aarch64.xml 2>/dev/null || true
elif [ "$ARCH" == "aarch64" ]; then
  virsh domcapabilities --machine q35 --arch x86_64 --virttype qemu > /var/lib/kubevirt-node-labeller/virsh_domcapabilities_x86_64.xml 2>/dev/null || true
fi

# virtqemud probed QEMU above and wrote its capability cache under /var/cache
# or /run. Keep those files for virt-handler. It seeds them into each
# virt-launcher so libvirt does not repeat the probe on the first domain
# define. Launchers do not mount this directory: a shared cache would let one
# pod change what the next VM trusts.
#
# This is only a cache. Everything the script needed to do is already done at
# this point, so nothing below may change the exit status: a node that loses
# virt-handler because a copy failed is far worse than a node that probes QEMU
# once per VM. The subshell keeps the relaxed errexit local to this block.
(
    set +e +o pipefail

    caps_out=/var/lib/kubevirt-node-labeller/qemu-capabilities
    mkdir -p "$caps_out" || exit 0

    for caps_dir in \
        /var/cache/libvirt/qemu/capabilities \
        /run/libvirt/qemu/cache/capabilities \
        /var/run/libvirt/qemu/cache/capabilities
    do
        [ -d "$caps_dir" ] || continue
        for caps_file in "$caps_dir"/*.xml; do
            [ -f "$caps_file" ] || continue
            base=$(basename -- "$caps_file")
            # Stage and rename, so virt-handler never reads a half-written
            # file if the node-labeller runs again while a VM is starting.
            if cp -- "$caps_file" "${caps_out}/.${base}.tmp"; then
                chmod 0644 "${caps_out}/.${base}.tmp" &&
                    mv -f "${caps_out}/.${base}.tmp" "${caps_out}/${base}"
            fi
            rm -f "${caps_out}/.${base}.tmp"
        done
    done
    exit 0
) || true
