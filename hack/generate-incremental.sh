#!/usr/bin/env bash
#
# Used by `make generate`. Skips `make generate-full` when nothing changed
# since the last successful run.
#
# After each successful run we store a git tree hash of the whole working tree
# (tracked and untracked, non-ignored files), taken after generation so that it
# includes the generated files. If the next run's snapshot is identical, there
# is nothing to do. This is best effort: generate-verify always runs the full
# workflow.

set -e

source hack/common.sh

cd "${KUBEVIRT_DIR}"

state="$(git rev-parse --git-path kubevirt-generate-state)"

# Hash the working tree. Starting from a copy of the real index lets git skip
# re-hashing files whose stat info did not change, which keeps this fast.
snapshot() {
    local index
    index="$(mktemp)"
    cp "$(git rev-parse --git-path index)" "${index}"
    GIT_INDEX_FILE="${index}" git add -A . >/dev/null
    GIT_INDEX_FILE="${index}" git write-tree
    rm -f "${index}"
}

# Inputs that are not part of the working tree.
fingerprint() {
    {
        echo "DOCKER_PREFIX=${DOCKER_PREFIX}"
        echo "DOCKER_TAG=${DOCKER_TAG}"
        echo "IMAGE_PULL_POLICY=${IMAGE_PULL_POLICY}"
        echo "VERBOSITY=${VERBOSITY}"
        echo "KUBEVIRT_CENTOS_STREAM_VERSION=${KUBEVIRT_CENTOS_STREAM_VERSION}"
        echo "KUBEVIRT_BUILDER_IMAGE=${KUBEVIRT_BUILDER_IMAGE}"
        echo "KUBEVIRT_NO_BAZEL=${KUBEVIRT_NO_BAZEL}"
        echo "KUBEVIRT_RUN_UNNESTED=${KUBEVIRT_RUN_UNNESTED}"
        echo "CSV_GENERATOR_EXTRA_FLAGS=${CSV_GENERATOR_EXTRA_FLAGS}"
        cat hack/config-local.sh hack/config-provider-* 2>/dev/null || true
    } | sha256sum | cut -d' ' -f1
}

current="$(snapshot) $(fingerprint)"
if [ -f "${state}" ] && [ "$(cat "${state}")" = "${current}" ]; then
    echo "generate: nothing changed since the last successful run, skipping"
    # _out/ is ignored by git, so make sure ginkgo still exists.
    if [ ! -x "${OUT_DIR}/tests/ginkgo" ]; then
        hack/dockerized hack/build-ginkgo.sh
    fi
    exit 0
fi

make generate-full
echo "$(snapshot) $(fingerprint)" >"${state}"
