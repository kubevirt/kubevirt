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
"""Advance rpm-deps defaults using RPM ordering and per-repository availability."""
import argparse
import functools
import os
from pathlib import Path
import re
import sys
import tempfile

import dnf
import rpm
import yaml

ARCHES = ("x86_64", "aarch64", "s390x")
PIN = re.compile(r"^(    (\w+_VERSION)=\$\{\2:-)([^}]+)(\})$", re.M)
BLOCK = re.compile(r'^(\w+)="\n(.*?)^"', re.M | re.S)
PACKAGE = re.compile(r"([\w+.-]+)-\$\{(\w+_VERSION)\}")


def requirements(source):
    """Use the package lists themselves so new pinned subpackages are included."""
    result = {}
    for block, body in BLOCK.findall(source):
        arches = next(([a] for a in ARCHES if block.endswith("_" + a)), ARCHES)
        for package, pin in PACKAGE.findall(body):
            result.setdefault(pin, set()).update((package, arch) for arch in arches)
    return result


def compare(left, right):
    def label(value):
        epoch, rest = value.split(":", 1)
        version, release = rest.rsplit("-", 1)
        return epoch, version, release
    return rpm.labelCompare(label(left), label(right))


def select_version(current, available):
    common = set.intersection(*available)
    if not common:
        raise ValueError("no version is available for every required package and architecture")
    newest = max(common, key=functools.cmp_to_key(compare))
    if compare(newest, current) < 0:
        raise ValueError(f"refusing downgrade from {current} to {newest}")
    return newest


def update(source, stream, available, overrides):
    # Bound edits to the selected branch; do not change the other stream's defaults.
    start = source.index(f"    # CS{stream} pinned versions")
    end = source.index("\nelse" if stream == "10" else "\nfi", start)
    needed = requirements(source)
    changes = []

    def replace(match):
        prefix, pin, current, suffix = match.groups()
        if overrides.get(pin):
            return match.group(0)
        try:
            selected = select_version(current, [available[pair] for pair in sorted(needed[pin])])
        except (KeyError, ValueError) as error:
            raise ValueError(f"{pin}: {error}") from error
        if selected != current:
            changes.append(f"{pin}: {current} -> {selected}")
        return prefix + selected + suffix

    updated = PIN.sub(replace, source[start:end])
    return source[:start] + updated + source[end:], changes


def discover(repofile, needed, cache):
    repositories = yaml.safe_load(Path(repofile).read_text())["repositories"]
    available = {pair: set() for pairs in needed.values() for pair in pairs}
    # Separate sacks preserve the repository architecture for noarch packages.
    for arch in ARCHES:
        with dnf.Base() as base:
            base.conf.cachedir = str(Path(cache) / arch)
            base.conf.logdir = cache
            base.conf.persistdir = cache
            base.conf.substitutions["basearch"] = arch
            for index, entry in enumerate(repositories):
                if entry["arch"] != arch:
                    continue
                repo = dnf.repo.Repo(f"pins-{index}", base.conf)
                repo.baseurl = [entry["baseurl"]]
                repo.skip_if_unavailable = False
                repo.metadata_expire = 0
                base.repos.add(repo)
            base.fill_sack(load_system_repo=False)
            names = sorted({name for name, target in available if target == arch})
            for package in base.sack.query().available().filter(name=names, arch=[arch, "noarch"]):
                available[package.name, arch].add(
                    f"{package.epoch}:{package.version}-{package.release}")
    return available


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--stream", choices=("9", "10"), required=True)
    parser.add_argument("--script", default="hack/rpm-deps.sh")
    parser.add_argument("--dry-run", action="store_true", help="report changes without writing defaults")
    args = parser.parse_args()
    path = Path(args.script)
    source = path.read_text()
    with tempfile.TemporaryDirectory(prefix="rpm-pins-") as cache:
        available = discover(f"rpm/repo-cs{args.stream}.yaml", requirements(source), cache)
    updated, changes = update(source, args.stream, available, os.environ)
    # Select every pin successfully before touching the script.
    if not args.dry_run:
        path.write_text(updated)
    for change in changes:
        print(change, file=sys.stderr)


if __name__ == "__main__":
    main()
