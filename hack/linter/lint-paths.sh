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
# Copyright 2026 The KubeVirt Authors.
#

build_lint_paths() {
    local -A excluded_paths=()
    local package_dirs dir path

    while IFS= read -r path; do
        [[ -n "$path" && "$path" != \#* ]] || continue
        excluded_paths["$path"]=1
    done <hack/linter/no-lint-paths.txt

    # The root pattern skips nested modules, so include the client-go subresources explicitly.
    package_dirs=$(go list -e -f '{{.Dir}}' ./... \
        ./staging/src/kubevirt.io/client-go/subresources/...)
    lint_paths=()
    while IFS= read -r dir; do
        [[ -n "$dir" ]] || continue

        if [[ "$dir" == "$PWD" ]]; then
            path=.
        elif [[ "$dir" == "$PWD/"* ]]; then
            path=${dir#"$PWD/"}
        else
            echo "go list returned a directory outside the repository: $dir" >&2
            return 1
        fi

        [[ -z ${excluded_paths[$path]:-} ]] || continue
        lint_paths+=("./$path")
    done <<<"$package_dirs"

    if ((${#lint_paths[@]} == 0)); then
        echo "no packages selected for linting" >&2
        return 1
    fi
}
