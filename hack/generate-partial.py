#!/usr/bin/env python3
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
# Incremental variant of hack/generate.sh, called by
# hack/generate-incremental.py when the only changes since the last
# successful `make generate` are under pkg/, cmd/ or tests/ (outside the paths
# that feed protoc or the sync scripts). Runs inside the build container.
#
# Such changes cannot affect the API code generators (swagger-doc,
# deepcopy-gen, client-gen, openapi-gen, controller-gen, ...) or protoc, so
# those are skipped. What still runs:
#   - go generate, only in the changed directories that contain directives
#   - deepcopy-gen for pkg/virt-launcher/virtwrap/api, if it changed
#   - ginkgo suite bootstrapping
#   - the generator tools (manifests, CSV, OpenAPI spec, docs, examples)
#
# hack/generate-incremental.py runs bazel-fmt.sh and bazel-race.sh afterwards.
#
# Usage: hack/generate-partial.py <file with one changed directory per line>

import os
import re
import subprocess
import sys
from pathlib import Path

ROOT_DIR = Path(__file__).resolve().parent.parent
VIRTWRAP_API_DIR = "pkg/virt-launcher/virtwrap/api"
GO_GENERATE_DIRECTIVE = re.compile(r"^//go:generate", re.MULTILINE)


def run(*cmd, env):
    """Run a command from the repository root; raise if it fails."""
    print("+ " + " ".join(cmd), flush=True)
    subprocess.run(cmd, cwd=ROOT_DIR, check=True, env=env)


def common_sh_env():
    """Return the environment for the generators and the build tags.

    hack/generate.sh gets GOFLAGS (-mod=vendor) and KUBEVIRT_GO_BUILD_TAGS
    from sourcing hack/common.sh. Read them the same way instead of
    duplicating that logic here.
    """
    out = subprocess.run(
        [
            "bash",
            "-c",
            'source hack/common.sh >/dev/null'
            ' && printf "%s\\0%s" "${GOFLAGS}" "${KUBEVIRT_GO_BUILD_TAGS}"',
        ],
        cwd=ROOT_DIR,
        check=True,
        stdout=subprocess.PIPE,
        text=True,
    ).stdout
    goflags, build_tags = out.split("\0")
    return {**os.environ, "GOFLAGS": goflags}, build_tags


def has_go_generate_directives(directory):
    """Whether a Go file directly in the directory has a //go:generate line.

    hack/generate.sh only runs go generate for pkg/, staging/ and tests/;
    staging/ changes always take the full path.
    """
    rel = directory.relative_to(ROOT_DIR).as_posix()
    if not (rel.startswith("pkg/") or rel.startswith("tests/")):
        return False
    return any(
        GO_GENERATE_DIRECTIVE.search(path.read_text(errors="replace"))
        for path in directory.glob("*.go")
        if path.is_file()
    )


def main():
    if len(sys.argv) != 2 or not Path(sys.argv[1]).is_file():
        print(f"usage: {sys.argv[0]} <changed-dirs-file>", file=sys.stderr)
        return 1
    changed_dirs = Path(sys.argv[1]).read_text().split("\n")

    env, build_tags = common_sh_env()

    for rel in filter(None, changed_dirs):
        directory = ROOT_DIR / rel
        # The directory may have been deleted since the last run.
        if not directory.is_dir():
            continue

        has_directives = has_go_generate_directives(directory)
        if not has_directives and rel != VIRTWRAP_API_DIR:
            continue

        # Same cleanup hack/generate.sh does for all of pkg/, scoped to this
        # directory, so that removed directives do not leave stale files
        # behind.
        if rel.startswith("pkg/"):
            for path in directory.glob("*generated*.go"):
                if path.is_file():
                    print(f"+ rm {path.relative_to(ROOT_DIR)}", flush=True)
                    path.unlink()

        if has_directives:
            run("go", "generate", "-tags", build_tags, f"./{rel}", env=env)

        if rel == VIRTWRAP_API_DIR:
            run(
                "deepcopy-gen",
                "--output-file", "deepcopy_generated.go",
                "--go-header-file",
                str(ROOT_DIR / "hack/boilerplate/boilerplate.go.txt"),
                f"./{VIRTWRAP_API_DIR}",
                env=env,
            )

    run(str(ROOT_DIR / "hack/bootstrap-ginkgo.sh"), env=env)
    run(str(ROOT_DIR / "hack/generate-tools.sh"), env=env)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except subprocess.CalledProcessError as e:
        print(
            f"generate-partial: '{' '.join(e.cmd)}' failed with exit code "
            f"{e.returncode}",
            file=sys.stderr,
        )
        sys.exit(e.returncode or 1)
