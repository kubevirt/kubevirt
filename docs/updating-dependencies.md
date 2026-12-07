# Updating Dependencies

## Updating golang dependencies

Run `make deps-update` to simply update the golang dependencies to their latest
states. If specific changes are needed, first manipulate our main
[go.mod](../go.mod). Dependencies for
[staging/client-go](../staging/src/kubevirt.io/client-go) are located in a
separate [go.mod](../staging/src/kubevirt.io/client-go/go.mod). Changing in the
staging area will be inherited by the main go.mod when running `make
deps-update`.
To update k8s dependencies please follow [update-k8s-dependencies](update-k8s-dependencies.md)

## Updating RPM test dependencies

We can build our own base images for various architectures with bazel without
the need of machines of that architecture. Our test container base images are
defined in [images/BUILD.bazel](../images/BUILD.bazel). If you need to add new
RPMs into the test base image, you can simply add the RPM package to
[hack/rpm-deps.sh](../hack/rpm-deps.sh) and run `make rpm-deps` afterwards.

`make rpm-deps` can periodically be run to just update to the latest RPM
packages. The resolved RPMs are recorded in [rpms.json](../rpms.json), which
Bazel consumes through [MODULE.bazel](../MODULE.bazel), and the `rpmtree`
targets in [rpm/BUILD.bazel](../rpm/BUILD.bazel) are updated. RPM definitions
that are no longer needed are pruned from `rpms.json`. The updated `rpmtree`
dependencies are the base for the test image containers.

RPMs are resolved against CentOS Stream 9 by default. `make rpm-deps-cs9` and
`make rpm-deps-cs10` resolve against a specific CentOS Stream version, and
`make rpm-deps-all` runs both.

To update the RPM repositories in use, change
[rpm/repo-cs9.yaml](../rpm/repo-cs9.yaml) or
[rpm/repo-cs10.yaml](../rpm/repo-cs10.yaml), depending on the CentOS Stream
version.

This is an example entry for CentOS Stream 9 BaseOS on `aarch64`:

```yaml
- arch: aarch64
  baseurl: http://mirror.stream.centos.org/9-stream/BaseOS/aarch64/os/
  name: centos/stream9-baseos-aarch64
  gpgkey: https://www.centos.org/keys/RPM-GPG-KEY-CentOS-Official
```

Here the corresponding entry for `x86_64`:

```yaml
- arch: x86_64
  baseurl: http://mirror.stream.centos.org/9-stream/BaseOS/x86_64/os/
  name: centos/stream9-baseos-x86_64
  gpgkey: https://www.centos.org/keys/RPM-GPG-KEY-CentOS-Official
```

Additional repositories can be passed to `make rpm-deps` with `CUSTOM_REPO`,
see [custom-rpms.md](custom-rpms.md).

More information can be found at [bazeldnf](https://github.com/rmohr/bazeldnf).

## Updating libvirt and libvirt-devel RPM dependencies

Works the same way like for the RPM test dependencies.

## Verifying RPMs

`bazeldnf` does some initial checks based on sha256. Notably the metalink,
repomd.xml and the packages XML are verified.  These checks happen whenever
`make rpm-deps` is run. However, since we have no guarantee to still have the
same RPMs available on subsequent runs, it is hard to check based on this the
validity of the content in CI. RPM repos use therefore GPG signing to verify
the origin of the content.

Therefore, local and CI verification based on gpg keys can be performed by
executing the `make verify-rpm-deps` command.

## Onboarding new architectures

* Create architecture specific entries in [rpm/repo-cs9.yaml](../rpm/repo-cs9.yaml),
[rpm/repo-cs10.yaml](../rpm/repo-cs10.yaml) and
[hack/rpm-deps.sh](../hack/rpm-deps.sh).
* Adjust the select clauses on all container entries to choose the right
  target architecture and the right base image.
* Add architecture specific entries to [.bazelrc](../.bazelrc)
* Running `make rpm-deps` requires a sandbox environment, which is also updated from the previous command. You need to either run the command on an already onboarded architecture or updating the sandbox manually, by sourcing the variables from `hack/rpm-deps.sh` and running the bazeldnf command.
```bash
bazel run --config=${ARCHITECTURE} \
        //:bazeldnf -- rpmtree \
        --lockfile rpms.json --configname kubevirt-rpms \
        --public --nobest \
        --name sandboxroot_s390x${TARGET_SUFFIX} --arch s390x \
        --basesystem ${BASESYSTEM} \
        ${bazeldnf_repos} \
        $centos_main \
        $centos_extra \
        $sandboxroot_main
```

`TARGET_SUFFIX` is `_cs9` or `_cs10`, depending on
`KUBEVIRT_CENTOS_STREAM_VERSION`.

For x86_64 libvirt-devel dependencies exist for linking and unit-testing.
Updating or adding such targets for other architectures is only necessary if
the unit tests are supposed to be executed on the target platform. Otherwise it
is sufficient to only create images for the target-platform with libvirt
dependencies installed.
