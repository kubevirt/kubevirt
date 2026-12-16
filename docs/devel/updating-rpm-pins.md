# Updating pinned RPM versions

`make rpm-deps` refreshes resolved RPM dependencies while retaining the explicit
version defaults in `hack/rpm-deps.sh`. To propose new defaults as well, run:

```sh
KUBEVIRT_CENTOS_STREAM_VERSION=10 make rpm-deps RPM_DEPS_FLAGS=--update-pins
```

The equivalent command inside the builder is `bash hack/rpm-deps.sh --update-pins`.
Omit the stream selection to update CentOS Stream 9. Normal regeneration remains
unchanged. The existing project-infra RPM bumper can opt in by adding
`RPM_DEPS_FLAGS=--update-pins` to its `make rpm-deps` command; enabling the jobs
requires a separate project-infra change.

The updater derives package families and architecture requirements from the
package lists in `rpm-deps.sh`. It reads the corresponding `rpm/repo-cs*.yaml`,
loads fresh metadata with DNF, and selects the newest common epoch/version/release
for all packages and architectures sharing a pin. RPM comparison handles epochs,
numeric versions, prereleases, and snapshot versions. A `noarch` package must
appear in the repository metadata for each architecture that needs it.

Explicit nonempty version overrides, such as `EDK2_VERSION`, are preserved and do
not rewrite that pin's default. Updates apply to only the selected stream and
never downgrade a default. Missing packages, disjoint versions, or unavailable
repositories stop the update before any defaults are written. The full existing
RPM tree generation then checks dependency compatibility; common availability
alone does not guarantee a successful dependency solution. Inspect the resulting
pin and generated dependency changes together in the PR.

Pin updates require all architectures and the standard repositories. They reject
`SINGLE_ARCH`, `CUSTOM_REPO`, and cross-architecture emulation to avoid deriving
shared defaults from a partial or custom package set.

The helper uses Python's DNF and RPM bindings, already installed with DNF in the
builders, plus `python3-pyyaml`. Use a rebuilt builder containing the latter
package. To inspect candidate updates without rewriting defaults, run inside
that environment:

```sh
python3 hack/update-rpm-pins.py --stream 10 --dry-run
```

Run the focused offline tests with:

```sh
python3 hack/update-rpm-pins_test.py
```
