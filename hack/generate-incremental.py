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
# Entry point for `make generate`. With KUBEVIRT_GENERATE_INCREMENTAL=true it
# skips the parts of the generate workflow whose inputs have not changed since
# the last successful run. Without it, the original full workflow runs and
# nothing else: no snapshot is taken or recorded, so the first run after
# opting in is a full one.
#
# How it works:
#   After every successful run we store a git tree hash of the whole working
#   tree (tracked + untracked, non-ignored files), taken *after* generation, so
#   it includes the generated files. On the next run we take a new snapshot and
#   diff the two:
#     - no differences            -> skip (no container is started)
#     - only pkg/, cmd/, tests/   -> partial run (hack/generate-partial.py)
#       or *.md changes
#     - anything else             -> full run (the original workflow)
#   Because the snapshot covers the whole tree, newly added generated files are
#   picked up automatically, and deleting or editing a generated file triggers
#   regeneration.
#   A snapshot is also taken before each run. If a file other than a generator
#   output differs between the two, it was edited while generate was running,
#   so the run is not recorded and the next run redoes the work.
#
# A full run is always done when:
#   - CI=true or KUBEVIRT_GENERATE_FULL=true (generate-verify sets this)
#   - there is no stored snapshot, or git has garbage-collected it
#   - environment variables affecting the output, or the ignored local config
#     files (hack/config-local.sh, hack/config-provider-*), changed

import hashlib
import os
import posixpath
import shutil
import subprocess
import sys
import tempfile
from fnmatch import fnmatchcase
from pathlib import Path

ROOT_DIR = Path(__file__).resolve().parent.parent
GINKGO_BIN = ROOT_DIR / "_out" / "tests" / "ginkgo"

# Passed to hack/generate-partial.py, which runs in the build container and
# therefore needs a path inside the repository. Listed in .gitignore.
CHANGED_DIRS_FILE = ".generate-changed-dirs"

# Environment variables that affect the generated output, with the defaults
# hack/common.sh applies, so that unset and default compare equal.
FINGERPRINT_VARS = (
    ("DOCKER_PREFIX", ""),
    ("DOCKER_TAG", ""),
    ("IMAGE_PULL_POLICY", ""),
    ("VERBOSITY", ""),
    ("KUBEVIRT_CENTOS_STREAM_VERSION", "9"),
    ("KUBEVIRT_BUILDER_IMAGE", ""),
    ("KUBEVIRT_NO_BAZEL", "false"),
    ("KUBEVIRT_RUN_UNNESTED", ""),
)

# Ignored local files that affect the generated output.
FINGERPRINT_FILES = ("hack/config-local.sh", "hack/config-provider-*")

# Changes that always need a full run, even under pkg/: inputs of protoc,
# outputs of the sync scripts, and docs/observability/metrics.md.
FULL_RUN_PATHS = (
    "*.proto",
    "pkg/handler-launcher-com/*",
    "pkg/virt-operator/resource/generate/components/data/*",
    "docs/observability/*",
)

# Changes a partial run can handle.
PARTIAL_RUN_PATHS = ("pkg/*", "cmd/*", "tests/*")

# Non-Go files written by the generate workflow. Go files are recognized by
# their name or their "Code generated ... DO NOT EDIT." header instead.
GENERATED_PATHS = (
    "BUILD.bazel",
    "*/BUILD.bazel",
    "api/openapi-spec/*",
    "api/api-rule-violations.list",
    "manifests/generated/*",
    "examples/*",
    "docs/observability/metrics.md",
    "docs_map.md",
    "staging/src/kubevirt.io/api/apitesting/testdata/HEAD/*",
    "pkg/virt-operator/resource/generate/components/data/*",
    "kubevirtci/cluster-up/*",
    "kubevirtci/hack/*",
    "kubevirtci/*.txt",
)

GENERATED_GO_HEADER_PREFIX = "// Code generated "
GENERATED_GO_HEADER_SUFFIX = " DO NOT EDIT."


def log(message):
    print(f"generate: {message}", flush=True)


def matches(path, patterns):
    """Whether path matches one of the patterns.

    Like a shell `case` pattern, `*` also matches `/`.
    """
    return any(fnmatchcase(path, pattern) for pattern in patterns)


def run(*cmd, env=None):
    """Run a command from the repository root; raise if it fails."""
    print("+ " + " ".join(cmd), flush=True)
    subprocess.run(cmd, cwd=ROOT_DIR, check=True, env=env)


def git(*args, env=None):
    """Run git from the repository root and return its stdout."""
    return subprocess.run(
        ["git", *args],
        cwd=ROOT_DIR,
        check=True,
        stdout=subprocess.PIPE,
        text=True,
        env=env,
    ).stdout


def git_path(name):
    """Absolute path of a file inside the git directory."""
    return ROOT_DIR / git("rev-parse", "--git-path", name).strip()


def snapshot_tree():
    """Return a git tree hash of the current working tree.

    Starting from a copy of the real index lets git skip re-hashing files
    whose stat info did not change, which keeps this fast even with a large
    vendor/ directory.
    """
    with tempfile.TemporaryDirectory() as tmp:
        tmp_index = Path(tmp) / "index"
        index = git_path("index")
        if index.is_file():
            shutil.copyfile(index, tmp_index)
        env = {**os.environ, "GIT_INDEX_FILE": str(tmp_index)}
        git("add", "-A", ".", env=env)
        return git("write-tree", env=env).strip()


def tree_exists(tree):
    return (
        subprocess.run(
            ["git", "cat-file", "-e", f"{tree}^{{tree}}"],
            cwd=ROOT_DIR,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        ).returncode
        == 0
    )


def env_fingerprint():
    """Hash the inputs that are not part of the git tree."""
    digest = hashlib.sha256()
    for name, default in FINGERPRINT_VARS:
        digest.update(f"{name}={os.environ.get(name) or default}\n".encode())
    for pattern in FINGERPRINT_FILES:
        for path in sorted(ROOT_DIR.glob(pattern)):
            if path.is_file():
                digest.update(f"{path.relative_to(ROOT_DIR)}\n".encode())
                digest.update(path.read_bytes())
    return digest.hexdigest()


def generate_env():
    """Variable assignments passed to the generate scripts in the container."""
    names = ("DOCKER_PREFIX", "DOCKER_TAG", "IMAGE_PULL_POLICY", "VERBOSITY")
    return " ".join(f"{name}={os.environ.get(name, '')}" for name in names)


def ensure_ginkgo():
    if not os.access(GINKGO_BIN, os.X_OK):
        run("hack/dockerized", "hack/build-ginkgo.sh")


def run_full():
    """The original `make generate` workflow.

    bazel-race.sh sets `race = "on"` on go_test rules. It has to run again
    after gazelle, because gazelle creates the BUILD files of new packages:
    without this, a new package would only get `race = "on"` on the *next*
    run, and with caching that next run is skipped.
    """
    run("hack/dockerized", "hack/build-ginkgo.sh")
    run("hack/dockerized", f"{generate_env()} ./hack/generate.sh")
    run(
        "hack/dockerized",
        "./hack/bazel-generate.sh && hack/bazel-fmt.sh && ./hack/bazel-race.sh",
        env={**os.environ, "SYNC_VENDOR": "true"},
    )
    run("hack/dockerized", "hack/sync-kubevirtci.sh")
    run("hack/dockerized", "hack/common-instancetypes/sync.sh")
    run("hack/dockerized", "hack/virt-template/sync.sh")
    run("./hack/update-generated-api-testdata.sh")
    run("./hack/gen-docs-map.py")


def run_partial(dirs):
    """Regenerate only what changes under pkg/, cmd/ or tests/ can affect.

    One container call: generate-partial.py, formatting, then bazel-race.
    bazel-fmt.sh runs gazelle on pkg/ tools/ tests/ cmd/, which covers these
    changes; the repo-wide gazelle in bazel-generate.sh is only needed for
    vendor/.
    """
    ensure_ginkgo()
    changed_dirs_file = ROOT_DIR / CHANGED_DIRS_FILE
    changed_dirs_file.write_text("".join(f"{d}\n" for d in dirs))
    try:
        run(
            "hack/dockerized",
            f"{generate_env()} ./hack/generate-partial.py {CHANGED_DIRS_FILE}"
            " && hack/bazel-fmt.sh && ./hack/bazel-race.sh",
        )
    finally:
        changed_dirs_file.unlink(missing_ok=True)


def changed_paths(old, new):
    """Return (status, path) for each path that differs between two trees."""
    out = git(
        "-c", "core.quotePath=false",
        "diff", "--name-status", "--no-renames", "-z", old, new,
    )
    fields = out.split("\0")
    return list(zip(fields[0::2], fields[1::2]))


def classify_changes(old, new):
    """Return the mode (skip, partial or full) for the changes between two
    snapshots, and for a partial run the sorted directories with changed Go
    files."""
    mode = "skip"
    dirs = set()
    for _, path in changed_paths(old, new):
        if matches(path, FULL_RUN_PATHS):
            log(f"{path} changed, running full generate")
            return "full", []
        if matches(path, PARTIAL_RUN_PATHS):
            mode = "partial"
            if path.endswith(".go"):
                dirs.add(posixpath.dirname(path))
        elif fnmatchcase(path, "*.md"):
            # Documentation feeds no generator except gen-docs-map.py, which
            # generate() runs on every run.
            pass
        else:
            log(f"{path} changed, running full generate")
            return "full", []
    return mode, sorted(dirs)


def has_generated_go_header(tree, path):
    result = subprocess.run(
        ["git", "cat-file", "-p", f"{tree}:{path}"],
        cwd=ROOT_DIR,
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        text=True,
        errors="replace",
    )
    if result.returncode != 0:
        return False
    for line in result.stdout.splitlines()[:30]:
        if line.startswith(GENERATED_GO_HEADER_PREFIX) and line.endswith(
            GENERATED_GO_HEADER_SUFFIX
        ):
            return True
    return False


def is_generator_output(status, path, pre, post):
    """Whether a path that changed between the snapshots before and after a
    run can have been written by the generate workflow.

    Errs on the side of "no": a wrongly rejected path only means the run is
    not recorded and the next run redoes the work.
    """
    if path.startswith("vendor/"):
        return path.endswith("/BUILD.bazel")
    if path.endswith("_suite_test.go"):
        # Created by bootstrap-ginkgo.sh; never modified by it.
        return status == "A"
    if fnmatchcase(path, "*generated*.go"):
        return True
    if path.endswith(".go"):
        # Go convention for generated files (client-gen, mockgen, protoc,
        # ...). For a deleted file, look at its content before the run.
        return has_generated_go_header(pre if status == "D" else post, path)
    return matches(path, GENERATED_PATHS)


def find_edit_during_run(pre, post):
    """Return the first path that changed between the snapshots taken before
    and after a run and that the run cannot have written itself, i.e. a file
    edited while generate was running; None if there is none."""
    for status, path in changed_paths(pre, post):
        if not is_generator_output(status, path, pre, post):
            return path
    return None


def read_state(state_file):
    try:
        fields = state_file.read_text().split()
    except FileNotFoundError:
        return "", ""
    if len(fields) != 2:
        return "", ""
    return fields[0], fields[1]


def generate():
    # Not opted in: run the original workflow and nothing else. No snapshot
    # is taken or recorded, so the first incremental run is a full one.
    if os.environ.get("KUBEVIRT_GENERATE_INCREMENTAL") != "true":
        run_full()
        return

    state_file = git_path("kubevirt-generate-state")
    old_tree, old_env = read_state(state_file)
    new_tree = None
    dirs = []

    if (
        os.environ.get("CI") == "true"
        or os.environ.get("KUBEVIRT_GENERATE_FULL") == "true"
    ):
        log("full generate requested")
        mode = "full"
    elif not old_tree or not tree_exists(old_tree):
        log("no previous successful run found, running full generate")
        mode = "full"
    elif old_env != env_fingerprint():
        log("environment or local config changed, running full generate")
        mode = "full"
    else:
        new_tree = snapshot_tree()
        mode, dirs = classify_changes(old_tree, new_tree)

    # Snapshot of the inputs this run sees, compared against the tree after
    # the run to detect edits made while it was running.
    if new_tree is None:
        new_tree = snapshot_tree()

    # If a step fails, an exception propagates and the stored snapshot is
    # left as it is: the next run diffs against the last *successful* run,
    # which still covers everything that changed since then, including
    # anything the failed run wrote.
    if mode == "skip":
        ensure_ginkgo()
        log(
            "no generator inputs changed since the last successful run, "
            "skipping (docs_map.md is still refreshed)"
        )
        log("set KUBEVIRT_GENERATE_FULL=true to force a full run")
    elif mode == "partial":
        log("only pkg/, cmd/ or tests/ changed, running partial generate")
        run_partial(dirs)
    else:
        run_full()

    # docs_map.md lists the names of the files under docs/, so adding,
    # renaming or removing a doc changes it even when classify_changes skips.
    # The script takes milliseconds and needs no container, so run it every
    # time.
    if mode != "full":
        run("./hack/gen-docs-map.py")

    # Files edited while generate was running were not seen by the
    # generators. Recording the snapshot would treat them as up to date, so
    # keep the previous state instead and let the next run pick them up.
    post_tree = snapshot_tree()
    edited = find_edit_during_run(new_tree, post_tree)
    if edited:
        log(
            f"{edited} changed while generate was running; "
            "not recording this run, the next run will redo the work"
        )
        return
    state_file.write_text(f"{post_tree} {env_fingerprint()}\n")


def main():
    os.chdir(ROOT_DIR)
    try:
        generate()
    except subprocess.CalledProcessError as e:
        cmd = e.cmd if isinstance(e.cmd, str) else " ".join(e.cmd)
        print(
            f"generate: '{cmd}' failed with exit code {e.returncode}",
            file=sys.stderr,
        )
        return e.returncode or 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
