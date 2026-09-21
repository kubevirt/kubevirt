#!/bin/bash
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
# Copyright 2019 Red Hat, Inc.
#

set -e

source hack/common.sh
source hack/bootstrap.sh
source hack/config.sh

# Core images for all architectures
default_targets="
    virt-operator
    virt-api
    virt-controller
    virt-handler
    virt-launcher
    virt-exportserver
    virt-exportproxy
    virt-synchronization-controller
    alpine-container-disk-demo
    vm-killer
    sidecar-shim
    disks-images-provider
    test-helpers
"

# libguestfs-tools: available for x86_64, aarch64, s390x (no ppc64le appliance published yet)
if [[ "${ARCHITECTURE}" != "ppc64le" && "${ARCHITECTURE}" != "crossbuild-ppc64le" ]]; then
    default_targets+="
        libguestfs-tools
    "
fi

# Test-tooling images: available for x86_64, aarch64, s390x but not ppc64le
# (no ppc64le base images exist yet)
if [[ "${ARCHITECTURE}" != "ppc64le" && "${ARCHITECTURE}" != "crossbuild-ppc64le" ]]; then
    default_targets+="
        fedora-with-test-tooling-container-disk
        alpine-with-test-tooling-container-disk
    "
fi

# Add additional images for s390x only
if [[ "${ARCHITECTURE}" == "s390x" || "${ARCHITECTURE}" == "crossbuild-s390x" ]]; then
    default_targets+="
        s390x-guestless-kernel
    "
fi

# Add additional images for x86_64 only
if [[ "${ARCHITECTURE}" != "s390x" && "${ARCHITECTURE}" != "crossbuild-s390x" &&
    "${ARCHITECTURE}" != "aarch64" && "${ARCHITECTURE}" != "crossbuild-aarch64" &&
    "${ARCHITECTURE}" != "ppc64le" && "${ARCHITECTURE}" != "crossbuild-ppc64le" ]]; then
    default_targets+="
        fedora-realtime-container-disk
        network-passt-binding-cni
        alpine-ext-kernel-boot-demo
        winrmcli
        network-passt-binding
    "
fi

# Add additional images for non-s390x, non-ppc64le architectures (x86_64 + aarch64)
if [[ "${ARCHITECTURE}" != "s390x" && "${ARCHITECTURE}" != "crossbuild-s390x" &&
    "${ARCHITECTURE}" != "ppc64le" && "${ARCHITECTURE}" != "crossbuild-ppc64le" ]]; then
    default_targets+="
        conformance
        pr-helper
        example-hook-sidecar
        example-disk-mutation-hook-sidecar
        example-cloudinit-hook-sidecar
        example-node-hook-plugin
        test-launcher-hook-sidecar
        cirros-container-disk-demo
        cirros-custom-container-disk-demo
        virtio-container-disk
        winrmcli
        network-slirp-binding
        network-passt-binding
        test-network-vhostuser-dra-binding
    "
fi

PUSH_TARGETS=(${PUSH_TARGETS:-${default_targets}})
if [[ -v PUSH_TARGETS_ALT ]]; then
    ALT_TARGETS=(${PUSH_TARGETS_ALT})
else
    ALT_TARGETS=(${PUSH_TARGETS[@]})
fi

for tag in ${docker_tag} ${docker_tag_alt}; do
    if [[ ${tag} == "${docker_tag}" ]]; then
        targets=(${PUSH_TARGETS[@]})
    else
        targets=(${ALT_TARGETS[@]})
    fi
    for target in ${targets[@]}; do

        run_with_retry bazel run \
            --config=${ARCHITECTURE} ${BAZEL_CS_CONFIG} \
            //:push-${target} -- --registry ${docker_prefix} --repository ${image_prefix}${target} --tag ${tag}

    done
done

# for the imagePrefix operator test
if [[ $image_prefix_alt ]]; then
    for target in ${ALT_TARGETS[@]}; do

        run_with_retry bazel run \
            --config=${ARCHITECTURE} ${BAZEL_CS_CONFIG} \
            //:push-${target} -- --registry ${docker_prefix} --repository ${image_prefix_alt}${target} --tag ${docker_tag}

    done
fi

rm -rf ${DIGESTS_DIR}/${ARCHITECTURE}
mkdir -p ${DIGESTS_DIR}/${ARCHITECTURE}

for target in ${PUSH_TARGETS[@]}; do
    dir=${DIGESTS_DIR}/${ARCHITECTURE}/${target}
    mkdir -p ${dir}
    touch ${dir}/${target}.image
done
