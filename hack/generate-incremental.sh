#!/usr/bin/env bash
#
# Used by `make generate`.
#
# After each successful run we store a git tree hash of the whole working tree
# (tracked and untracked, non-ignored files), taken after generation so that it
# includes the generated files. The next run diffs its own snapshot against it:
#   - nothing changed                -> skip
#   - only pkg/, cmd/, tests/ files  -> partial run (GENERATE_PARTIAL=true)
#   - anything else                  -> make generate-full
# This is best effort: generate-verify always runs the full workflow.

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

# Changes under pkg/, cmd/ and tests/ that still need a full run: protoc
# inputs and outputs, and the outputs of the sync scripts.
needs_full() {
    grep -qE '\.proto$|\.pb\.go$|^pkg/handler-launcher-com/|^pkg/virt-operator/resource/generate/components/data/' <<<"$1"
}

ensure_ginkgo() {
    # _out/ is ignored by git, so the snapshot does not cover it.
    if [ ! -x "${OUT_DIR}/tests/ginkgo" ]; then
        hack/dockerized hack/build-ginkgo.sh
    fi
}

old_tree="" old_env=""
if [ -f "${state}" ]; then
    read -r old_tree old_env <"${state}" || true
fi

changed=all
if [ -n "${old_tree}" ] && [ "${old_env}" = "$(fingerprint)" ]; then
    changed=$(git -c core.quotePath=false diff --name-only --no-renames "${old_tree}" "$(snapshot)") || changed=all
fi

if [ -z "${changed}" ]; then
    echo "generate: nothing changed since the last successful run, skipping"
    ensure_ginkgo
    exit 0
elif ! grep -qvE '^(pkg|cmd|tests)/' <<<"${changed}" && ! needs_full "${changed}"; then
    # go generate runs only in pkg/ and tests/ (see hack/generate.sh), and
    # only in directories that still exist.
    what=$(grep -E '^(pkg|tests)/.*\.go$' <<<"${changed}" | xargs -r -n1 dirname | sort -u |
        while read -r dir; do [ -d "${dir}" ] && echo "${dir}"; done | xargs)
    echo "generate: only pkg/, cmd/ or tests/ changed, running partial generate"
    ensure_ginkgo
    # bazel-fmt.sh runs gazelle on pkg/, cmd/ and tests/, which creates BUILD
    # files for new packages; bazel-race.sh runs again afterwards so they get
    # `race = "on"` as well.
    hack/dockerized "DOCKER_PREFIX=${DOCKER_PREFIX} DOCKER_TAG=${DOCKER_TAG} IMAGE_PULL_POLICY=${IMAGE_PULL_POLICY} VERBOSITY=${VERBOSITY} GENERATE_PARTIAL=true WHAT='${what}' ./hack/generate.sh && hack/bazel-fmt.sh && ./hack/bazel-race.sh"
else
    make generate-full
fi

echo "$(snapshot) $(fingerprint)" >"${state}"
