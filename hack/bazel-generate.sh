#!/usr/bin/env bash

source hack/common.sh
source hack/bootstrap.sh
source hack/config.sh

# remove the libnbd BUILD file to regenerate it each time
rm -f vendor/libguestfs.org/libnbd/BUILD.bazel
# cel.dev/expr ships upstream workspace files that create a workspace boundary,
# preventing gazelle from generating BUILD files for this directory
rm -f vendor/cel.dev/expr/BUILD.bazel
rm -f vendor/cel.dev/expr/WORKSPACE vendor/cel.dev/expr/WORKSPACE.bzlmod vendor/cel.dev/expr/MODULE.bazel

# generate BUILD files
bazel run \
    --config=${ARCHITECTURE} ${BAZEL_CS_CONFIG} \
    //:gazelle -- --exclude kubevirtci/cluster-up

# inject changes to libnbd BUILD file
bazel run \
    --config=${ARCHITECTURE} ${BAZEL_CS_CONFIG} \
    -- :buildozer 'add cdeps //:libnbd-libs' //vendor/libguestfs.org/libnbd/:go_default_library

# align BAZEL files to a single format
bazel run \
    --config=${ARCHITECTURE} ${BAZEL_CS_CONFIG} \
    //:buildifier
