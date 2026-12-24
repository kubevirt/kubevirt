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
# Copyright 2017 Red Hat, Inc.
#

set -ex
shopt -s extglob

export TIMESTAMP=${TIMESTAMP:-1}

export KUBEVIRT_DEPLOY_NP="${KUBEVIRT_DEPLOY_NP:-true}"
export WORKSPACE="${WORKSPACE:-$PWD}"
export IMAGE_PULL_POLICY="${IMAGE_PULL_POLICY:-IfNotPresent}"
readonly ARTIFACTS_PATH="${ARTIFACTS-$WORKSPACE/exported-artifacts}"
readonly TEMPLATES_SERVER="gs://kubevirt-vm-images"
readonly BAZEL_CACHE="${BAZEL_CACHE:-http://bazel-cache.kubevirt-prow.svc.cluster.local:8080/kubevirt.io/kubevirt}"
readonly SRIOV_TEST_LANE="$(<./kubevirtci/stable_provider.txt)"
readonly VGPU_TEST_LANE="$(<./kubevirtci/stable_provider.txt)"

readonly NETWORK_SMOKE_LABELS="conformance"

source hack/config-default.sh

# Skip if it's docs changes only
# Only if we are in CI, and this is a non-batch change
if [[ ${CI} == "true" && -n "$PULL_BASE_SHA" && -n "$PULL_PULL_SHA" && "$JOB_NAME" != *"rehearsal"* && "$JOB_NAME" != *"test-subset"* ]]; then
    SKIP_PATTERN="^(docs/|\.github/)|(OWNERS|OWNERS_ALIASES|.*\.(md|txt))$"
    CI_GIT_ALL_CHANGES=$(git diff --name-only ${PULL_BASE_SHA}...${PULL_PULL_SHA})
    CI_GIT_NO_DOCS_CHANGES=$(cat <<<$CI_GIT_ALL_CHANGES | grep -vE "$SKIP_PATTERN" || :)
    if [[ -z "$CI_GIT_NO_DOCS_CHANGES" ]]; then
        echo "Aborting as there were only none-code related changes detected."
        exit 0
    fi
    RPM_CHANGES=$(echo "$CI_GIT_ALL_CHANGES" | grep -E '^(rpm/|rpms\.json|MODULE\.bazel)' || :)
fi

if [ -z $TARGET ]; then
  echo "FATAL: TARGET must be non empty"
  exit 1
fi

add_feature_gate() {
  if [ -z "$FEATURE_GATES" ]; then
    export FEATURE_GATES="$1"
  else
    export FEATURE_GATES="$FEATURE_GATES,$1"
  fi
}

export KUBEVIRT_DEPLOY_CDI=true
if [[ ! $TARGET =~ .*kind.* ]]; then
  add_feature_gate "NodeRestriction"
  export KUBEVIRT_PSA="true"
fi

# as with sig-compute-serial lane all sig-compute periodic lanes need to
# have the Plugins feature gate enabled as well, since the Serial tests are not
# split out from the sig-compute as in presubmit jobs
if [[ $JOB_NAME =~ ^(rehearsal-)?periodic-kubevirt-e2e-k8s-.*-sig-compute(-root)?$ ]]; then
  add_feature_gate "Plugins"
fi

case "$TARGET" in
  *windows*)
    echo "picking the default provider for windows tests"
    ;;
  *sig-network-smoke*)
    export KUBEVIRT_NUM_NODES=3
    export KUBEVIRT_DEPLOY_CDI=false
    export KUBEVIRT_PROVIDER=${TARGET/-sig-network-smoke*/}
    ;;
  *sig-network*)
    export KUBEVIRT_WITH_DYN_NET_CTRL="${KUBEVIRT_WITH_DYN_NET_CTRL:-false}"
    export KUBEVIRT_NUM_NODES=3
    export KUBEVIRT_WITH_CNAO=true
    export KUBEVIRT_DEPLOY_NET_BINDING_CNI=true
    export KUBEVIRT_DEPLOY_CDI=false
    export KUBEVIRT_DEPLOY_ISTIO=true
    export KUBEVIRT_DEPLOY_NETWORK_RESOURCES_INJECTOR=true
    if [[ ${KUBEVIRT_SINGLE_STACK} != "true" ]]; then
      export KUBEVIRT_NUM_SECONDARY_NICS=1
      export KUBEVIRT_SECONDARY_IFACES_TO_IP=eth1
      export KUBEVIRT_DEPLOY_NET_DRA_DRIVER=true
    fi
    export KUBEVIRT_PROVIDER=${TARGET/-sig-network*/}
    if [[ "${KUBEVIRT_PROVIDER}" == "${SRIOV_TEST_LANE}" && $JOB_NAME =~ ^(rehearsal-)?(pull|periodic)-kubevirt-e2e-${SRIOV_TEST_LANE}-sig-network$ ]]; then
      export KUBEVIRT_WITH_SRIOV=true
      export KUBEVIRT_FUNC_TEST_SUITE_ARGS="${KUBEVIRT_FUNC_TEST_SUITE_ARGS} -emulated-sriov=true"
    fi
    ;;
  *sig-storage*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-storage/}
    export KUBEVIRT_STORAGE="rook-ceph-default"
    export KUBEVIRT_DEPLOY_NFS_CSI=true
    export KUBEVIRT_WITH_ETC_CAPACITY="1G"
    export FAIL_ON_VM_LOG_ERRORS=true
    add_feature_gate "OCIExport"
    ;;
  *sig-compute-realtime*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute-realtime/}
    export KUBEVIRT_HUGEPAGES_2M=512
    export KUBEVIRT_REALTIME_SCHEDULER=true
    ;;
  *sig-compute-parallel-wg-mshv-amd64*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute-parallel-wg-mshv-amd64/}
    export KUBEVIRT_COLLECT_CONTAINER_RUNTIME_DEBUG=true
    add_feature_gate "ConfigurableHypervisor"
    export HYPERVISOR="hyperv-direct"
    ;;
  *sig-compute-migrations-wg-arm64*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute-migrations-wg-arm64/}
    export KUBEVIRT_E2E_PARALLEL_NODES=3
    export KUBEVIRT_NUM_NODES=3
    export KUBEVIRT_STORAGE="rook-ceph-default"
    export KUBEVIRT_WITH_CNAO=true
    export KUBEVIRT_NUM_SECONDARY_NICS=1
    export KUBEVIRT_DEPLOY_NFS_CSI=true
    export KUBEVIRT_TEST_CONFIG="${base_dir}/tests/sig-migrations-config.json"
    source hack/config-default.sh
    ;;
  *sig-compute-migrations*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute-migrations/}
    export KUBEVIRT_E2E_PARALLEL_NODES=3
    export KUBEVIRT_NUM_NODES=3
    export KUBEVIRT_STORAGE="rook-ceph-default"
    export KUBEVIRT_WITH_CNAO=true
    export KUBEVIRT_NUM_SECONDARY_NICS=1
    export KUBEVIRT_DEPLOY_NFS_CSI=true
    export KUBEVIRT_TEST_CONFIG="${base_dir}/tests/sig-migrations-config.json"
    source hack/config-default.sh
    ;;
  *sig-compute-root*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute-root/}
    add_feature_gate "Plugins"
    ;;
  *sig-compute-serial*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute-serial/}
    add_feature_gate "Plugins"
    if [[ "${KUBEVIRT_PROVIDER}" == "${VGPU_TEST_LANE}" ]]; then
      export KUBEVIRT_WITH_VGPU_MDEV=true
      export KUBEVIRT_FUNC_TEST_SUITE_ARGS="${KUBEVIRT_FUNC_TEST_SUITE_ARGS} -emulated-vgpu-mdev=true"
    fi
    ;;
  *sig-compute-parallel*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute-parallel/}
    ;;
  *sig-compute-conformance*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute-conformance/}
    ;;
  # DRA-CEX: CEX AP-queue passthrough via Kubernetes DRA. Needs an s390x
  # node with the CEX DRA driver and a crypto queue, so it is not part of
  # wg-s390x or the generic sig-compute lanes.
  *sig-compute-dra-cex*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute-dra-cex/}
    ;;
  *sig-compute-dra-gpu*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute-dra-gpu/}
    export KUBEVIRT_USE_FAKE_VFIO=true
    export DRA_DRIVER_PROFILE=vfio-gpu
    export FAKE_PCI_DEVICES=8
    export DRA_DRIVER_NAME="vfio-gpu.example.com"
    add_feature_gate "GPUsWithDRA"
    ;;
  *sig-compute-dra-cpu*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute-dra-cpu/}
    export KUBEVIRT_USE_DRA_CPU=true
    export KUBEVIRT_NUM_NUMA_NODES=2
    export KUBEVIRT_NUM_VCPU=12
    add_feature_gate "CPUsWithDRA"
    ;;
  *sig-compute*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-compute/}
    ;;
  *sig-operator*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-operator*/}
    export KUBEVIRT_WITH_CNAO=true
    export KUBEVIRT_NUM_SECONDARY_NICS=1
    ;;
  *sig-monitoring*)
    export KUBEVIRT_PROVIDER=${TARGET/-sig-monitoring/}
    export KUBEVIRT_DEPLOY_PROMETHEUS=true
    export KUBEVIRT_STORAGE="rook-ceph-default"
    ;;
  *wg-s390x*)
    export KUBEVIRT_PROVIDER=${TARGET/-wg-s390x}
    export KUBEVIRT_WITH_CNAO=true
    export KUBEVIRT_DEPLOY_PROMETHEUS=true
    ;;
  *wg-arm64*)
    export KUBEVIRT_PROVIDER=${TARGET/-wg-arm64}
    export KUBEVIRT_COLLECT_CONTAINER_RUNTIME_DEBUG=true
    ;;
  *sev*)
    export KUBEVIRT_PROVIDER=${TARGET/-sev}
    ;;
  *secure-execution*)
    export KUBEVIRT_PROVIDER=${TARGET/-secure-execution}
    ;;
  *)
    export KUBEVIRT_PROVIDER=${TARGET}
    ;;
esac

detect_centos_stream_version

# CS10 ARM64 images support the firmware and variable store used by Secure Boot.
if [[ $TARGET =~ wg-arm64 && ${KUBEVIRT_CENTOS_STREAM_VERSION} == "10" ]]; then
  export KUBEVIRT_ARM64_SECURE_BOOT="${KUBEVIRT_ARM64_SECURE_BOOT:-true}"
fi

set_lane_push_targets() {
  local -r BASE_PUSH_TARGETS="virt-api virt-controller virt-handler virt-launcher virt-operator virt-synchronization-controller vm-killer"
  local -r JOB_PREFIX_PATTERN="?(rehearsal-)@(pull|periodic)-kubevirt-e2e-k8s-[0-9].[0-9][0-9]-"

  if [[ $TARGET =~ .*kind.* ]] || [[ $TARGET =~ .*arm64.* ]] || [[ $BUILD_ARCH == "crossbuild-s390x" ]]; then
    echo "Skipping lane-specific PUSH_TARGETS on kind/arm64/s390x lanes ${TARGET}"
    return
  fi

  if [[ $JOB_NAME != ${JOB_PREFIX_PATTERN}* ]]; then
    return
  fi

  case "${JOB_NAME#${JOB_PREFIX_PATTERN}}" in
    windows*)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} disks-images-provider virt-exportproxy winrmcli"
      ;;
    sig-network-smoke)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-with-test-tooling-container-disk fedora-with-test-tooling-container-disk virt-exportproxy"
      ;;
    ipv6-sig-network)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo alpine-with-test-tooling-container-disk fedora-with-test-tooling-container-disk network-passt-binding network-passt-binding-cni virt-exportproxy"
      ;;
    sig-network)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo alpine-with-test-tooling-container-disk cirros-container-disk-demo fedora-with-test-tooling-container-disk network-passt-binding network-passt-binding-cni test-network-vhostuser-dra-binding test-helpers virt-exportproxy"
      ;;
    sig-compute-migrations)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo alpine-ext-kernel-boot-demo alpine-with-test-tooling-container-disk disks-images-provider fedora-with-test-tooling-container-disk virt-exportproxy"
      ;;
    sig-compute-serial)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo alpine-with-test-tooling-container-disk disks-images-provider example-hook-sidecar example-node-hook-plugin fedora-with-test-tooling-container-disk test-launcher-hook-sidecar virt-exportproxy"
      ;;
    sig-compute-realtime)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} disks-images-provider fedora-realtime-container-disk virt-exportproxy"
      ;;
    sig-compute)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo alpine-ext-kernel-boot-demo alpine-with-test-tooling-container-disk cirros-container-disk-demo cirros-custom-container-disk-demo disks-images-provider example-cloudinit-hook-sidecar example-hook-sidecar fedora-with-test-tooling-container-disk sidecar-shim virt-exportproxy virtio-container-disk"
      # Periodic jobs execute both serial and parallel tests, they need additional targets
      if [[ $JOB_NAME == ?(rehearsal-)periodic-* ]]; then
        export PUSH_TARGETS="${PUSH_TARGETS} example-node-hook-plugin test-launcher-hook-sidecar"
      fi
      ;;
    sig-monitoring)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo disks-images-provider fedora-with-test-tooling-container-disk virt-exportproxy"
      ;;
    sig-operator)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo disks-images-provider virt-exportproxy"
      export PUSH_TARGETS_ALT="virt-api virt-controller virt-handler virt-launcher virt-operator virt-synchronization-controller virt-exportproxy"
      ;;
    sig-storage)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo alpine-with-test-tooling-container-disk disks-images-provider example-disk-mutation-hook-sidecar fedora-with-test-tooling-container-disk libguestfs-tools pr-helper test-helpers virt-exportproxy virt-exportserver virtio-container-disk"
      ;;
    vsock-local)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} disks-images-provider fedora-with-test-tooling-container-disk virt-exportproxy"
      ;;
    sig-compute-dra-cpu)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo disks-images-provider virt-exportproxy"
      ;;
    sig-compute-conformance)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo alpine-ext-kernel-boot-demo alpine-with-test-tooling-container-disk disks-images-provider fedora-with-test-tooling-container-disk virt-exportproxy"
      ;;
    sig-compute-dra-gpu)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo disks-images-provider virt-exportproxy"
      ;;
    sig-network-with-dnc)
      export PUSH_TARGETS="${BASE_PUSH_TARGETS} alpine-container-disk-demo alpine-with-test-tooling-container-disk cirros-container-disk-demo fedora-with-test-tooling-container-disk network-passt-binding network-passt-binding-cni test-helpers test-network-vhostuser-dra-binding virt-exportproxy"
      ;;
  esac

  if [[ -n "${PUSH_TARGETS:-}" ]]; then
    [[ -v PUSH_TARGETS_ALT ]] || export PUSH_TARGETS_ALT=""
    echo "Using lane-specific PUSH_TARGETS for ${JOB_NAME}: ${PUSH_TARGETS}"
  fi
}

set_lane_push_targets

# devel_alt is only needed on sig-operator lanes according to observed pulls.
if [[ ! $TARGET =~ .*sig-operator.* ]]; then
  export DOCKER_TAG_ALT=""
  echo "Disabling DOCKER_TAG_ALT for non-sig-operator lane ${TARGET}"
fi

# Single-node single-replica test lanes need nfs csi to run sig-storage tests
if [[ $KUBEVIRT_NUM_NODES = "1" && $KUBEVIRT_INFRA_REPLICAS = "1" ]]; then
  export KUBEVIRT_DEPLOY_NFS_CSI=true
fi

if [ ! -d "kubevirtci/cluster-up/cluster/$KUBEVIRT_PROVIDER" ]; then
  echo "The cluster provider $KUBEVIRT_PROVIDER does not exist"
  exit 1
fi

if [[ $TARGET =~ vgpu.* ]]; then
  export KUBEVIRT_NUM_NODES=1
else
  export KUBEVIRT_NUM_NODES=${KUBEVIRT_NUM_NODES:-2}
fi

# Give the nodes enough memory to run tests in parallel, including tests which involve fedora
export KUBEVIRT_MEMORY_SIZE=${KUBEVIRT_MEMORY_SIZE:-11264M}

export RHEL_NFS_DIR=${RHEL_NFS_DIR:-/var/lib/stdci/shared/kubevirt-images/rhel7}
export RHEL_LOCK_PATH=${RHEL_LOCK_PATH:-/var/lib/stdci/shared/download_rhel_image.lock}
export WINDOWS_NFS_DIR=${WINDOWS_NFS_DIR:-/var/lib/stdci/shared/kubevirt-images/windows2016}
export WINDOWS_LOCK_PATH=${WINDOWS_LOCK_PATH:-/var/lib/stdci/shared/download_windows_image.lock}
export WINDOWS_SYSPREP_NFS_DIR=${WINDOWS_SYSPREP_NFS_DIR:-/var/lib/stdci/shared/kubevirt-images/windows2012_syspreped}
export WINDOWS_SYSPREP_LOCK_PATH=${WINDOWS_SYSPREP_LOCK_PATH:-/var/lib/stdci/shared/download_windows_syspreped_image.lock}
export KUBEVIRT_NFS_DIR=${KUBEVIRT_NFS_DIR:-/var/lib/containers/nfs-data}

wait_for_download_lock() {
  local max_lock_attempts=60
  local lock_wait_interval=60

  for ((i = 0; i < $max_lock_attempts; i++)); do
      if (set -o noclobber; > $1) 2> /dev/null; then
          echo "Acquired lock: $1"
          return
      fi
      sleep $lock_wait_interval
  done
  echo "Timed out waiting for lock: $1" >&2
  exit 1
}

safe_download() (
    # Download files into shared locations using a lock.
    # The lock will be released as soon as this subprocess will exit
    local lockfile="${1:?Lockfile was not specified}"
    local download_from="${2:?Download from was not specified}"
    local download_to="${3:?Download to was not specified}"
    local timeout_sec="${4:-3600}"

    touch "$lockfile"
    exec {fd}< "$lockfile"
    flock -e  -w "$timeout_sec" "$fd" || {
        echo "ERROR: Timed out after $timeout_sec seconds waiting for lock" >&2
        exit 1
    }

    local remote_sha1_url="${download_from}.sha1"
    local local_sha1_file="${download_to}.sha1"
    local remote_sha1
    local retry=3
    # Remote file includes only sha1 w/o filename suffix
    for i in $(seq 1 $retry);
    do
      remote_sha1="$(gcloud storage cat ${remote_sha1_url})"
      if [[ "$remote_sha1" != "" ]]; then
        break
      fi
    done

    if [[ "$(cat "$local_sha1_file")" != "$remote_sha1" ]]; then
        echo "${download_to} is not up to date, corrupted or doesn't exist."
        echo "Downloading file from: ${remote_sha1_url}"
        gcloud storage cp $download_from $download_to
        sha1sum "$download_to" | cut -d " " -f1 > "$local_sha1_file"
        [[ "$(cat "$local_sha1_file")" == "$remote_sha1" ]] || {
            echo "${download_to} is corrupted"
            return 1
        }
    else
        echo "${download_to} is up to date"
    fi
)


if [[ $TARGET =~ windows_sysprep.* ]]; then
  # Create images directory
  if [[ ! -d $WINDOWS_SYSPREP_NFS_DIR ]]; then
    mkdir -p $WINDOWS_SYSPREP_NFS_DIR
  fi

  # Download Windows image
  win_image_url="${TEMPLATES_SERVER}/windows2012_syspreped.img"
  win_image="$WINDOWS_SYSPREP_NFS_DIR/disk.img"
  safe_download "$WINDOWS_SYSPREP_LOCK_PATH" "$win_image_url" "$win_image" || exit 1
elif [[ $TARGET =~ windows.* ]]; then
  # Create images directory
  if [[ ! -d $WINDOWS_NFS_DIR ]]; then
    mkdir -p $WINDOWS_NFS_DIR
  fi

  # Download Windows image
  win_image_url="${TEMPLATES_SERVER}/win01.img"
  win_image="$WINDOWS_NFS_DIR/disk.img"
  safe_download "$WINDOWS_LOCK_PATH" "$win_image_url" "$win_image" || exit 1
fi

kubectl() { KUBEVIRTCI_VERBOSE=false kubevirtci/cluster-up/kubectl.sh "$@"; }
cli() { kubevirtci/cluster-up/cli.sh "$@"; }

determine_cri_bin() {
    if [ "${KUBEVIRTCI_RUNTIME}" = "podman" ]; then
        echo podman
    elif [ "${KUBEVIRTCI_RUNTIME}" = "docker" ]; then
        echo docker
    else
        if curl --unix-socket "${XDG_RUNTIME_DIR}/podman/podman.sock" http://d/v3.0.0/libpod/info >/dev/null 2>&1; then
            echo podman
        elif docker ps >/dev/null 2>&1; then
            echo docker
        else
            >&2 echo "no working container runtime found. Neither docker nor podman seems to work."
            exit 1
        fi
    fi
}

collect_debug_logs() {
    local containers

    local cri_bin="$(determine_cri_bin)"

    containers=( $("${cri_bin}" ps -a --format '{{ .Names }}') )
    for container in "${containers[@]}"; do
        echo "======== $container ========"
        "${cri_bin}" logs "$container"
    done
}

build_images() {
    # build all images with the basic repeat logic
    # probably because load on the node, possible situation when the bazel
    # fails to download artifacts, to avoid job fails because of it,
    # we repeat the build images action
    local tries=3
    for i in $(seq 1 $tries); do
        make bazel-build-images && return
        rc=$?
    done

    return $rc
}

check_for_panics() {
    set +x
    local ret=0
    if [ -d "${ARTIFACTS_PATH}" ]; then
        local panic_files=$(grep -rlE --color=never -i "\bpanic(ked)?\b" "${ARTIFACTS_PATH}" 2>/dev/null | \
            while IFS= read -r file; do
                grep -vE 'panicked:\s*false|<testcase\b|Simulated virt-launcher crash' "$file" 2>/dev/null | grep -qiE "\bpanic(ked)?\b" || continue
                echo "$file"
            done)
        if [ -n "$panic_files" ]; then
            echo ""
            echo "================================"
            echo "ERROR: Found panic in test output"
            echo "Files:"
            if [[ -n "${PULL_NUMBER}" && -n "${JOB_NAME}" && -n "${BUILD_ID}" ]]; then
                while IFS= read -r file; do
                    local relative_path="${file#/logs/}"
                    echo "https://storage.googleapis.com/kubevirt-prow/pr-logs/pull/kubevirt_kubevirt/${PULL_NUMBER}/${JOB_NAME}/${BUILD_ID}/${relative_path}"
                done <<< "$panic_files"
            else
                echo "$panic_files"
            fi
            echo "================================"
            ret=1
        fi
    fi
    set -x
    return $ret
}

export NAMESPACE="${NAMESPACE:-kubevirt}"

# Make sure that the VM is properly shut down on exit
trap '{ ret=$?; check_for_panics || { [ "$ret" -eq 0 ] && ret=3; }; make cluster-down || true; exit $ret; }' EXIT SIGINT SIGTERM SIGSTOP

if [ "$CI" != "true" ]; then
  make cluster-down
fi

# Create .bazelrc to use 4 jobs, remote cache and disable progress output.
# Seed ci.bazelrc with /etc/bazel.bazelrc if it exists so the Bazel remote
# cache configuration written by create_bazel_cache_rcs.sh during bootstrap
# is propagated into the hack/dockerized builder container (which only sees
# files rsync'd from the source tree).
cp /etc/bazel.bazelrc ci.bazelrc 2>/dev/null || : >ci.bazelrc
cat >>ci.bazelrc <<EOF
build --jobs=4
build --noshow_progress
EOF
# Use --remote_download_toplevel for bandwidth savings, but skip it when
# RPMs change since novel OCI image action hashes need their transitive
# inputs downloaded to build locally.
if [[ -z "${RPM_CHANGES:-}" ]]; then
    echo "build --remote_download_toplevel" >>ci.bazelrc
fi

echo "=== ci.bazelrc ==="
cat ci.bazelrc
echo "=================="

# Build and test images with a custom image name prefix
export IMAGE_PREFIX_ALT=${IMAGE_PREFIX_ALT:-kv-}

if [[ -n "${PUSH_TARGETS:-}" ]]; then
  echo "Skipping bazel-build-images because lane-specific PUSH_TARGETS are set"
else
  build_images
fi

trap '{ collect_debug_logs; }' ERR
make cluster-up
trap - ERR

# Wait for nodes to become ready
set +e
kubectl get nodes --no-headers
kubectl_rc=$?
while [ $kubectl_rc -ne 0 ] || [ -n "$(kubectl get nodes --no-headers | grep NotReady)" ]; do
    echo "Waiting for all nodes to become ready ..."
    kubectl get nodes --no-headers
    kubectl_rc=$?
    sleep 10
done
set -e

echo "Nodes are ready:"
kubectl get nodes

ionice --class idle make cluster-sync

# OpenShift is running important containers under default namespace
namespaces=(kubevirt default)
if [[ $NAMESPACE != "kubevirt" ]]; then
  namespaces+=($NAMESPACE)
fi

timeout=300
sample=30

for i in ${namespaces[@]}; do
  # Wait until kubevirt pods are running or completed
  current_time=0
  while [ -n "$(kubectl get pods -n $i --no-headers | grep -v -E 'Running|Completed')" ]; do
    echo "Waiting for kubevirt pods to enter the Running/Completed state ..."
    kubectl get pods -n $i --no-headers | >&2 grep -v -E 'Running|Completed' || true
    sleep $sample

    current_time=$((current_time + sample))
    if [ $current_time -gt $timeout ]; then
      echo "Dump kubevirt state:"
      make dump
      exit 1
    fi
  done

  # Make sure all containers are ready
  current_time=0
  while [ -n "$(kubectl get pods -n $i --field-selector=status.phase==Running -o'custom-columns=status:status.containerStatuses[*].ready' --no-headers | grep false)" ]; do
    echo "Waiting for KubeVirt containers to become ready ..."
    kubectl get pods -n $i --field-selector=status.phase==Running -o'custom-columns=status:status.containerStatuses[*].ready' --no-headers | grep false || true
    sleep $sample

    current_time=$((current_time + sample))
    if [ $current_time -gt $timeout ]; then
      echo "Dump kubevirt state:"
      make dump
      exit 1
    fi
  done
  kubectl get pods -n $i
done

kubectl version

mkdir -p "$ARTIFACTS_PATH"
export KUBEVIRT_E2E_PARALLEL="${KUBEVIRT_E2E_PARALLEL:-true}"
# arm64 e2e test lane use kind provider
if [[ $TARGET =~ .*kind.* ]]; then
  # MSHV tests do not require serial execution
  if ! [[ $TARGET =~ .*wg-mshv.* ]]; then
    export KUBEVIRT_E2E_PARALLEL=false
  fi
else
  if [[ $TARGET =~ .*k3d.* ]] || [[ $TARGET =~ wg-arm64 ]]; then
    export KUBEVIRT_E2E_PARALLEL=false
  fi
fi

ginkgo_params="--no-color"

# Tests triggered by a Prow batch should stop after the first failure to save CI resources
if [[ -n ${PROW_JOB_ID:-} && ${JOB_TYPE} == "batch" ]]; then
  ginkgo_params="$ginkgo_params --fail-fast"
fi

# Prepare PV for Windows testing
if [[ $TARGET =~ windows.* ]]; then
  if [[ $TARGET =~ windows_sysprep.* ]]; then
    disk_name=disk-windows-sysprep
    os_label=windows-sysprep
  else
    disk_name=disk-windows
    os_label=windows
  fi
  kubectl create -f - <<EOF
---
apiVersion: v1
kind: PersistentVolume
metadata:
  name: $disk_name
  labels:
    kubevirt.io/test: $os_label
spec:
  capacity:
    storage: 35Gi
  accessModes:
    - ReadWriteOnce
  nfs:
    server: "nfs"
    path: /
  # W/A https://issues.redhat.com/browse/RHEL-129836
  mountOptions:
    - nfsvers=4.1
  storageClassName: windows
EOF
fi

# add_to_label_filter appends the given label and separator to
# $label_filter which is passed to Ginkgo --filter-label flag.
# How to use:
# - Run tests with label
#     add_to_label_filter '(mylabel)' ','
# - Dont run tests with label:
#     add_to_label_filter '(!mylabel)' '&&'
add_to_label_filter() {
  local label=$1
  local separator=$2
  if [[ -z $label_filter ]]; then
    label_filter="${1}"
  else
    label_filter="${label_filter}${separator}${1}"
  fi
}

label_filter="${KUBEVIRT_LABEL_FILTER}"
# Set label_filter only if KUBEVIRT_E2E_FOCUS, KUBEVIRT_E2E_SKIP and KUBEVIRT_LABEL_FILTER are not set.
if [[ -z ${KUBEVIRT_E2E_FOCUS} && -z ${KUBEVIRT_E2E_SKIP} && -z ${label_filter} ]]; then
  echo "WARN: Ongoing deprecation of the keyword matchers and updating them with ginkgo Label decorators"
  if [[ $TARGET =~ windows_sysprep.* ]]; then
    label_filter='(Sysprep)'
  elif [[ $TARGET =~ windows.* ]]; then
    # Run only Windows tests
    label_filter='(Windows)'
  elif [[ $TARGET =~ sig-network-smoke ]]; then
    label_filter="(sig-network && (${NETWORK_SMOKE_LABELS}))"
  elif [[ $TARGET =~ sig-network ]]; then
    label_filter='(sig-network,netCustomBindingPlugins)'
    if [[ ! $JOB_NAME =~ ^(rehearsal-)?(pull|periodic)-kubevirt-e2e-${SRIOV_TEST_LANE}-sig-network$ ]]; then
      add_to_label_filter "(!SRIOV)" "&&"
    fi
    if [[ $KUBEVIRT_WITH_DYN_NET_CTRL == "true" ]]; then
      add_to_label_filter "(!migration-based-hotplug-NICs)" "&&"
    else
      add_to_label_filter "(!in-place-hotplug-NICs)" "&&"
    fi
    if [[ $SKIP_SMOKE == "true" ]]; then
      add_to_label_filter "(!(${NETWORK_SMOKE_LABELS}))" "&&"
    fi
  elif [[ $TARGET =~ sig-storage ]]; then
    label_filter='(sig-storage)'
  elif [[ $TARGET =~ wg-s390x ]]; then
    label_filter='(wg-s390x) && !(requires-amd64) && !(secure-execution)'
  elif [[ $TARGET =~ wg-arm64 ]]; then
    label_filter='(wg-arm64 && !(ACPI,requires-two-schedulable-nodes,cpumodel,requires-two-worker-nodes-with-cpu-manager,requires-amd64))'
  elif [[ $TARGET =~ vgpu.* ]]; then
    label_filter='(VGPU)'
  elif [[ $TARGET =~ sev.* ]]; then
    label_filter='(SEV)'
  elif [[ $TARGET =~ secure-execution ]]; then
    label_filter='(secure-execution)'
  elif [[ $TARGET =~ sig-compute-realtime ]]; then
    label_filter='(sig-compute-realtime) && !(SEV, SEVES, secure-execution)'
  elif [[ $TARGET =~ sig-compute-migrations ]]; then
    label_filter='(sig-compute-migrations && !(GPU,VGPU)) && !(SEV, SEVES, secure-execution)'
  elif [[ $TARGET =~ sig-compute-serial ]]; then
    export KUBEVIRT_E2E_PARALLEL=false
    label_filter='((sig-compute && Serial) && !(GPU,DRA-GPU,DRA-CPU,DRA-CEX,sig-compute-migrations) && !(SEV, SEVES, secure-execution))'
    if [[ "${KUBEVIRT_WITH_VGPU_MDEV}" != "true" ]]; then
      add_to_label_filter '(!VGPU)' '&&'
    fi
  elif [[ $TARGET =~ sig-compute-parallel ]]; then
    label_filter='(sig-compute && !(Serial,GPU,VGPU,sig-compute-migrations,sig-storage,storage-req) && !(SEV, SEVES, secure-execution))'
  elif [[ $TARGET =~ sig-compute-conformance ]]; then
    label_filter='(sig-compute && conformance)'
  elif [[ $TARGET =~ sig-compute-dra-cex ]]; then
    export KUBEVIRT_E2E_PARALLEL=false
    label_filter='(DRA-CEX)'
  elif [[ $TARGET =~ sig-compute-dra-gpu ]]; then
    export KUBEVIRT_E2E_PARALLEL=false
    label_filter='(DRA-GPU)'
  elif [[ $TARGET =~ sig-compute-dra-cpu ]]; then
    label_filter='(DRA-CPU)'
  elif [[ $TARGET =~ sig-compute ]]; then
    label_filter='(sig-compute && !(GPU,VGPU,sig-compute-migrations,sig-storage,DRA-GPU,DRA-CPU,DRA-CEX) && !(SEV, SEVES, secure-execution))'
  elif [[ $TARGET =~ sig-monitoring ]]; then
    label_filter='(sig-monitoring)'
  elif [[ $TARGET =~ sig-operator ]]; then
    if [[ $TARGET =~ sig-operator-upgrade ]]; then
      label_filter='(Upgrade)'
    elif [[ $TARGET =~ sig-operator-configuration ]]; then
      label_filter='(sig-operator && !(Upgrade))'
    else
      label_filter='(sig-operator)'
    fi
  elif [[ $TARGET =~ gpu.* ]]; then
    label_filter='(GPU)'
  else
    label_filter='(!(Multus,SRIOV,Macvtap,GPU,VGPU,netCustomBindingPlugins,DRA-CEX))'
  fi

  # execute tests labelled as PERIODIC only on periodic test lanes (according to lane name)
  if [[ ! $JOB_NAME =~ .*periodic.* ]]; then
    add_to_label_filter "(!PERIODIC)" "&&"
  fi

  if [[ ! $TARGET =~ windows.* ]]; then
    add_to_label_filter "(!Windows)" "&&"
    add_to_label_filter "(!Sysprep)" "&&"
  fi

  # sig-compute-dra-cex runs on s390x, so keep requires-s390x tests.
  if [[ ! $TARGET =~ wg-s390x ]] && [[ ! $TARGET =~ secure-execution ]] && [[ ! $TARGET =~ dra-cex ]]; then
    add_to_label_filter "(!requires-s390x)" "&&"
  fi

  if [[ ! $TARGET =~ wg-arm64 ]]; then
    add_to_label_filter "(!requires-arm64)" "&&"
  fi

  if [[ ${KUBEVIRT_CROSS_ARCH_EMULATION} != "true" ]]; then
    add_to_label_filter "(!requires-cross-arch-emulation)" "&&"
  fi

  if [[ ${KUBEVIRT_ARM64_SECURE_BOOT} != "true" ]]; then
    add_to_label_filter "(!requires-arm64-secure-boot)" "&&"
  fi

  if [[ $KUBEVIRT_PROVIDER =~ k8s-1\.3[1-4] ]]; then
    add_to_label_filter "(!ImageVolume)" "&&"
  fi

  vmstate_sc=$(jq -r .storageVMState "${kubevirt_test_config}")
  if [[ "${vmstate_sc}" == "rook-ceph-block" ]]; then
    # ceph block doesn't do RWX FS
    add_to_label_filter '(!RequiresRWXFsVMStateStorageClass)' '&&'
  fi

fi

# Single-node single-replica test lanes obviously can't run live migrations,
# but also currently lack the requirements for SRIOV, GPU, Macvtap and MDEVs.
if [[ $KUBEVIRT_NUM_NODES = "1" && $KUBEVIRT_INFRA_REPLICAS = "1" ]]; then
  add_to_label_filter '(!(SRIOV,GPU,Macvtap,VGPU,sig-compute-migrations,requires-two-schedulable-nodes))' '&&'
  add_to_label_filter '!(multi-replica)' '&&'
else
  add_to_label_filter '!(single-replica)' '&&'
fi

# IP-family label filters derived from the actual cluster, in one authoritative
# place (mirrors tests/libnet cluster detection). Ground truth first; env vars
# are consulted only as a fallback when the cluster can't be probed.
handler_ips=$(kubectl get pods -n "${namespace}" -l kubevirt.io=virt-handler \
  -o jsonpath='{.items[0].status.podIPs[*].ip}')

has_v4=false; has_v6=false
if [[ -n "$handler_ips" ]]; then
  for ip in $handler_ips; do [[ "$ip" == *:* ]] && has_v6=true || has_v4=true; done
else
  case "${IPFAMILY:-}" in
    ipv4)            has_v4=true ;;
    ipv6)            has_v6=true ;;
    dual|dualstack)  has_v4=true; has_v6=true ;;
    *)               if [[ "${KUBEVIRT_SINGLE_STACK}" == "true" ]]; then has_v6=true; else has_v4=true; has_v6=true; fi ;;
  esac
fi
{ $has_v4 || $has_v6; } || { echo "FATAL: could not detect cluster IP family"; exit 1; }

# A test requiring an IP family not present on the cluster can never run; skip it.
$has_v4 || add_to_label_filter '(!IPv4)' '&&'
$has_v6 || add_to_label_filter '(!IPv6)' '&&'
{ $has_v4 && $has_v6; } || add_to_label_filter '(!requires-dual-stack-cluster)' '&&'

if [[ "${KUBEVIRT_DEPLOY_NET_DRA_DRIVER}" != "true" ]]; then
  add_to_label_filter '(!DRA-Network)' '&&'
fi

# If KUBEVIRT_QUARANTINE is not set, do not run quarantined tests. When it is
# set the whole suite (quarantined and stable) will be run.
if [ -z "$KUBEVIRT_QUARANTINE" ]; then
  add_to_label_filter '(!QUARANTINE)' '&&'
fi

if [ -z "$KUBEVIRT_HUGEPAGES_2M" ]; then
  add_to_label_filter '(!requireHugepages2Mi)' '&&'
fi

if [ -z "$KUBEVIRT_HUGEPAGES_1G" ]; then
  add_to_label_filter '(!requireHugepages1Gi)' '&&'
fi

# Always override as we want to fail if anything is requiring special handling
if [[ $TARGET =~ sig-compute-conformance ]]; then
    label_filter='(sig-compute && conformance)'
fi

if [[ -z "$KUBEVIRT_SWAP_ON" || "$KUBEVIRT_SWAP_ON" == "false" ]]; then
  add_to_label_filter '(!SwapTest)' '&&'
fi

# VSOCK namespace confinement needs nodes with net.vsock.child_ns_mode set to local.
if [[ "${KUBEVIRT_VSOCK_CHILD_NS_MODE:-}" == "local" ]]; then
  add_to_label_filter '(!RequiresVSOCKGlobalNamespace)' '&&'
else
  add_to_label_filter '(!RequiresVSOCKLocalNamespace)' '&&'
fi

# OpenShift-specific tests require features not available in KubeVirtCI
# (SecurityContextConstraints, Routes). Filter them out when not on OpenShift.
if ! kubectl get clusterversion version &>/dev/null; then
  add_to_label_filter '(!OpenShift)' '&&'
fi

# Prepare RHEL PV for Template testing
if [[ $TARGET =~ os-.* ]]; then
  ginkgo_params="$ginkgo_params|Networkpolicy"

  kubectl create -f - <<EOF
---
apiVersion: v1
kind: PersistentVolume
metadata:
  name: disk-rhel
  labels:
    kubevirt.io/test: "rhel"
spec:
  capacity:
    storage: 15Gi
  accessModes:
    - ReadWriteOnce
  nfs:
    server: "nfs"
    path: /
  # W/A https://issues.redhat.com/browse/RHEL-129836
  mountOptions:
    - nfsvers=4.1
  storageClassName: rhel
EOF
fi

if [[ $TARGET =~ sig-storage ]]; then
  # sig-storage cares about persistent reservation, others don't
  kubectl patch -n ${namespace} kv kubevirt --type merge -p '
  {
    "spec": {
      "configuration": {
        "persistentReservationConfiguration": {
          "enabled": true
        }
      }
    }
  }'
  kubectl wait -n ${namespace} kv kubevirt --for condition=Available --timeout 5m
fi


# Run functional tests
FUNC_TEST_ARGS=$ginkgo_params FUNC_TEST_LABEL_FILTER="--label-filter=(!flake-check)&&(${label_filter})" make functest

# Run REST API coverage based on k8s audit log and openapi spec
if [ -n "$RUN_REST_COVERAGE" ]; then
  echo "Generating REST API coverage report"
  wget https://github.com/mfranczy/crd-rest-coverage/releases/download/v0.1.3/rest-coverage -O _out/rest-coverage
  chmod +x _out/rest-coverage
  AUDIT_LOG_PATH=${AUDIT_LOG_PATH-/var/log/k8s-audit/k8s-audit.log}
  log_dest="$ARTIFACTS_PATH/cluster-audit.log"
  cli scp "$AUDIT_LOG_PATH" - > $log_dest
  _out/rest-coverage \
    --swagger-path "api/openapi-spec/swagger.json" \
    --audit-log-path $log_dest \
    --output-path "$ARTIFACTS_PATH/rest-coverage.json" \
    --ignore-resource-version
  echo "REST API coverage report generated"
fi

# Sanity check test execution by looking at results file
./automation/assert-not-all-tests-skipped.sh "${ARTIFACTS}/junit.functest.xml"

