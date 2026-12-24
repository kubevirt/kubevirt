export GO15VENDOREXPERIMENT := 1

KUBEVIRT_CENTOS_STREAM_VERSION ?= 9

ifeq (${CI}, true)
  # If we're running under a test lane, enable timestamps and disable progress output
  TIMESTAMP=1
  ifeq (,$(wildcard ci.bazelrc))
    $(shell echo 'build --noshow_progress' > ci.bazelrc)
  endif
endif

ifeq (${TIMESTAMP}, 1)
  SHELL = ./hack/timestamps.sh
endif

all: format bazel-build manifests

go-all: go-build manifests-no-bazel

bazel-generate:
	SYNC_VENDOR=true hack/dockerized "./hack/bazel-generate.sh"

bazel-build:
	hack/dockerized "export BUILD_ARCH=${BUILD_ARCH} && export DOCKER_TAG=${DOCKER_TAG} && export CI=${CI} && export KUBEVIRT_RELEASE=${KUBEVIRT_RELEASE} && hack/bazel-fmt.sh && ./hack/multi-arch.sh build"

bazel-build-functests:
	hack/dockerized "hack/bazel-fmt.sh && hack/bazel-build-functests.sh"

build-functests: bazel-build-functests

bazel-build-verify: bazel-build
	./hack/dockerized "hack/bazel-fmt.sh"
	./hack/verify-generate.sh
	./hack/build-verify.sh
	./hack/dockerized "hack/bazel-test.sh"

bazel-build-images:
	hack/dockerized "export BUILD_ARCH=${BUILD_ARCH} && DOCKER_PREFIX=${DOCKER_PREFIX} DOCKER_TAG=${DOCKER_TAG} DOCKER_TAG_ALT=${DOCKER_TAG_ALT} IMAGE_PREFIX=${IMAGE_PREFIX} IMAGE_PREFIX_ALT=${IMAGE_PREFIX_ALT} ./hack/multi-arch.sh build-images"

bazel-push-images:
	hack/dockerized "export BUILD_ARCH=${BUILD_ARCH} && hack/bazel-fmt.sh && DOCKER_PREFIX=${DOCKER_PREFIX} DOCKER_TAG=${DOCKER_TAG} DOCKER_TAG_ALT=${DOCKER_TAG_ALT} IMAGE_PREFIX=${IMAGE_PREFIX} IMAGE_PREFIX_ALT=${IMAGE_PREFIX_ALT} KUBEVIRT_PROVIDER=${KUBEVIRT_PROVIDER} PUSH_TARGETS='${PUSH_TARGETS}' ./hack/multi-arch.sh push-images"
	BUILD_ARCH=${BUILD_ARCH} DOCKER_PREFIX=${DOCKER_PREFIX} DOCKER_TAG=${DOCKER_TAG} hack/push-container-manifest.sh

push: bazel-push-images

bazel-test:
	hack/dockerized "hack/bazel-fmt.sh && CI=${CI} ARTIFACTS=${ARTIFACTS} WHAT=${WHAT}  hack/bazel-test.sh"

gen-proto:
	hack/dockerized "DOCKER_PREFIX=${DOCKER_PREFIX} DOCKER_TAG=${DOCKER_TAG} IMAGE_PULL_POLICY=${IMAGE_PULL_POLICY} VERBOSITY=${VERBOSITY} ./hack/gen-proto.sh"

generate:
	hack/dockerized hack/build-ginkgo.sh
	hack/dockerized "DOCKER_PREFIX=${DOCKER_PREFIX} DOCKER_TAG=${DOCKER_TAG} IMAGE_PULL_POLICY=${IMAGE_PULL_POLICY} VERBOSITY=${VERBOSITY} ./hack/generate.sh"
	SYNC_VENDOR=true hack/dockerized "./hack/bazel-generate.sh && hack/bazel-fmt.sh"
	hack/dockerized hack/sync-kubevirtci.sh
	hack/dockerized hack/common-instancetypes/sync.sh
	hack/dockerized hack/virt-template/sync.sh
	./hack/update-generated-api-testdata.sh
	./hack/gen-docs-map.py

# docs-map-verify is already covered by generate plus the tree-cleanliness
# check verify-generate.sh runs afterwards; it is kept because it fails faster
# and with a precise hint on how to refresh the map. Running it as the first
# prerequisite relies on make executing prerequisites serially and in order.
generate-verify: docs-map-verify generate
	./hack/verify-generate.sh
	./hack/check-for-binaries.sh

docs-map-verify:
	./hack/gen-docs-map.py --verify

apidocs:
	hack/dockerized "./hack/gen-swagger-doc/gen-swagger-docs.sh v1 html"

client-python:
	hack/dockerized "DOCKER_TAG=${DOCKER_TAG} ./hack/gen-client-python/generate.sh"

go-build:
	KUBEVIRT_NO_BAZEL=true hack/dockerized "export KUBEVIRT_VERSION=${KUBEVIRT_VERSION} && KUBEVIRT_GO_BUILD_TAGS=${KUBEVIRT_GO_BUILD_TAGS} KUBEVIRT_RELEASE=${KUBEVIRT_RELEASE} ./hack/build-go.sh install ${WHAT}" && ./hack/build-copy-artifacts.sh ${WHAT}

go-build-functests:
	hack/dockerized "export KUBEVIRT_NO_BAZEL=true && KUBEVIRT_GO_BUILD_TAGS=${KUBEVIRT_GO_BUILD_TAGS} ./hack/go-build-functests.sh"

gosec:
	hack/dockerized "GOSEC=${GOSEC} ARTIFACTS=${ARTIFACTS} ./hack/gosec.sh"

coverage:
	hack/dockerized "./hack/coverage.sh ${WHAT}"

goveralls:
	SYNC_OUT=false hack/dockerized "COVERALLS_TOKEN_FILE=${COVERALLS_TOKEN_FILE} COVERALLS_TOKEN=${COVERALLS_TOKEN} CI_NAME=prow CI_BRANCH=${PULL_BASE_REF} CI_PR_NUMBER=${PULL_NUMBER} GIT_ID=${PULL_PULL_SHA} PROW_JOB_ID=${PROW_JOB_ID} ./hack/bazel-goveralls.sh"

coverage-report:
	hack/dockerized "CI=${CI} WHAT=${WHAT} ./hack/bazel-coverage-report.sh"

go-test:
	SYNC_OUT=false KUBEVIRT_NO_BAZEL=true hack/dockerized "./hack/go-test-cache.sh restore; export KUBEVIRT_GO_BUILD_TAGS=${KUBEVIRT_GO_BUILD_TAGS} && ./hack/build-go.sh test ${WHAT}"

go-test-cache-save:
	SYNC_OUT=false KUBEVIRT_NO_BAZEL=true hack/dockerized "export KUBEVIRT_GO_BUILD_TAGS=${KUBEVIRT_GO_BUILD_TAGS} && ./hack/build-go.sh test ${WHAT} && ./hack/go-test-cache.sh save"

test: bazel-test

test-integration:
	hack/dockerized "go test -race ./tests/integration/... -count=1 -v"

fuzz:
	hack/dockerized "./hack/fuzz.sh"

integ-test:
	hack/integration-test.sh

functest: build-functests
	hack/functests.sh

dump:
	hack/dump.sh

functest-image-build: manifests build-functests
	hack/func-tests-image.sh build

functest-image-push: functest-image-build
	hack/func-tests-image.sh push

conformance:
	hack/dockerized "export KUBEVIRT_PROVIDER=${KUBEVIRT_PROVIDER} PRIMARY_NETWORK_BINDING_PLUGIN=${PRIMARY_NETWORK_BINDING_PLUGIN} SKIP_OUTSIDE_CONN_TESTS=${SKIP_OUTSIDE_CONN_TESTS} RUN_ON_ARM64_INFRA=${RUN_ON_ARM64_INFRA} SKIP_BLOCK_STORAGE_TESTS=${SKIP_BLOCK_STORAGE_TESTS} SKIP_SNAPSHOT_STORAGE_TESTS=${SKIP_SNAPSHOT_STORAGE_TESTS} KUBEVIRT_E2E_FOCUS=${KUBEVIRT_E2E_FOCUS} DOCKER_PREFIX=${DOCKER_PREFIX} DOCKER_TAG=${DOCKER_TAG} && hack/conformance.sh"

perftest: build-functests
	hack/perftests.sh

kwok-perftest: build-functests
	hack/kwok-perftests.sh

realtime-perftest: build-functests
	hack/realtime-perftests.sh

clean:
	hack/dockerized "./hack/build-go.sh clean ${WHAT} && rm _out/* -rf"
	hack/dockerized "bazel clean --expunge"
	rm -f tools/openapispec/openapispec tools/resource-generator/resource-generator tools/manifest-templator/manifest-templator tools/vms-generator/vms-generator

distclean: clean
	hack/dockerized "rm -rf vendor/ && rm -f go.sum && GO111MODULE=on go clean -modcache"
	rm -rf vendor/

deps-update-patch:
	SYNC_VENDOR=true hack/dockerized " ./hack/dep-update.sh -- -u=patch && ./hack/bazel-generate.sh"

deps-update:
	SYNC_VENDOR=true hack/dockerized " ./hack/dep-update.sh && ./hack/bazel-generate.sh"

deps-sync:
	SYNC_VENDOR=true hack/dockerized " ./hack/dep-update.sh --sync-only && ./hack/bazel-generate.sh"

rpm-deps:
	SYNC_VENDOR=true hack/dockerized "KUBEVIRT_CENTOS_STREAM_VERSION=${KUBEVIRT_CENTOS_STREAM_VERSION} CUSTOM_REPO=${CUSTOM_REPO} SINGLE_ARCH=${SINGLE_ARCH} BASESYSTEM=${BASESYSTEM} LIBVIRT_VERSION=${LIBVIRT_VERSION} QEMU_VERSION=${QEMU_VERSION} SEABIOS_VERSION=${SEABIOS_VERSION} EDK2_VERSION=${EDK2_VERSION} LIBGUESTFS_VERSION=${LIBGUESTFS_VERSION} GUESTFSTOOLS_VERSION=${GUESTFSTOOLS_VERSION} PASST_VERSION=${PASST_VERSION} VIRTIOFSD_VERSION=${VIRTIOFSD_VERSION} SWTPM_VERSION=${SWTPM_VERSION} LIBNBD_VERSION=${LIBNBD_VERSION} KUBEVIRT_CROSS_ARCH_EMULATION=${KUBEVIRT_CROSS_ARCH_EMULATION} ./hack/rpm-deps.sh"
	$(MAKE) generate

rpm-deps-cs9:
	$(MAKE) rpm-deps KUBEVIRT_CENTOS_STREAM_VERSION=9

rpm-deps-cs10:
	$(MAKE) rpm-deps KUBEVIRT_CENTOS_STREAM_VERSION=10

rpm-deps-all:
	$(MAKE) rpm-deps-cs9
	$(MAKE) rpm-deps-cs10

bump-images:
	hack/dockerized "./hack/rpm-deps.sh && ./hack/bump-distroless.sh"

verify-rpm-deps:
	SYNC_VENDOR=true hack/dockerized " ./hack/verify-rpm-deps.sh"

build-verify:
	hack/build-verify.sh

manifests:
	hack/manifests.sh

manifests-no-bazel:
	KUBEVIRT_NO_BAZEL=true hack/manifests.sh

cluster-up:
	./hack/cluster-up.sh

cluster-down:
	./kubevirtci/cluster-up/down.sh

cluster-build:
	./hack/cluster-build.sh

cluster-clean:
	./hack/cluster-clean.sh

cluster-deploy: cluster-clean
	./hack/cluster-deploy.sh

cluster-sync:
	./hack/cluster-sync.sh

cluster-resync:
	PUSH_TARGETS="$(strip $(if $(images),$(images),$(PUSH_TARGETS) $(filter-out cluster-resync,$(MAKECMDGOALS))))" USE_HINTS="$(if $(use_hints),$(use_hints),true)" ./hack/cluster_resync.py

# Let component names after cluster-resync act as its positional image list.
.PHONY: $(filter-out cluster-resync,$(MAKECMDGOALS))
$(filter-out cluster-resync,$(MAKECMDGOALS)):

cluster-resync-test:
	python3 -m unittest discover -s hack -p 'test_cluster_resync.py'

builder-build:
	./hack/builder/build.sh

builder-publish:
	./hack/builder/publish.sh

builder-build-centos-stream-10:
	./hack/builder/build-centos-stream-10.sh

builder-publish-centos-stream-10:
	./hack/builder/publish-centos-stream-10.sh

olm-verify:
	hack/dockerized "./hack/olm.sh verify"

current-dir := $(realpath .)
rule-spec-dumper-executable := "rule-spec-dumper"

build-prom-spec-dumper:
	hack/dockerized "go build -o ${rule-spec-dumper-executable} ./hack/prom-rule-ci/rule-spec-dumper.go"

clean-prom-spec-dumper:
	rm -f ${rule-spec-dumper-executable}

prom-rules-verify: build-prom-spec-dumper
	./hack/prom-rule-ci/verify-rules.sh \
		"${current-dir}/${rule-spec-dumper-executable}" \
		"${current-dir}/hack/prom-rule-ci/prom-rules-tests.yaml"
	rm ${rule-spec-dumper-executable}

olm-push:
	hack/dockerized "DOCKER_TAG=${DOCKER_TAG} CSV_VERSION=${CSV_VERSION} QUAY_USERNAME=${QUAY_USERNAME} \
	    QUAY_PASSWORD=${QUAY_PASSWORD} QUAY_REPOSITORY=${QUAY_REPOSITORY} PACKAGE_NAME=${PACKAGE_NAME} ./hack/olm.sh push"

bump-apitesting:
	./hack/bump-apitesting.sh

bump-kubevirtci:
	./hack/bump-kubevirtci.sh

fossa:
	hack/dockerized "FOSSA_TOKEN_FILE=${FOSSA_TOKEN_FILE} ARTIFACTS=${ARTIFACTS} JOB_TYPE=${JOB_TYPE} \
		PULL_NUMBER=${PULL_NUMBER} PULL_BASE_REF=${PULL_BASE_REF} CI=${CI} ./hack/fossa.sh"

format:
	./hack/dockerized "hack/bazel-fmt.sh"

fmt: format

lint:
	hack/dockerized "hack/lint-test-cleanup-label.sh"
	hack/dockerized "hack/lint-newcirros-deprecation.sh"
	hack/dockerized "hack/golangci-lint.sh"
	hack/dockerized "monitoringlinter ./pkg/..."
	hack/dockerized "hack/license-header/license-header-check.sh"
	hack/dockerized "hack/go-fix.sh --diff"

lint-metrics:
	hack/dockerized "./hack/prom-metric-linter/metrics_collector.sh > metrics.json"
	./hack/prom-metric-linter/metric_name_linter.sh --operator-name="kubevirt" --sub-operator-name="kubevirt" --metrics-file=metrics.json
	rm metrics.json

gofumpt:
	./hack/dockerized "hack/gofumpt.sh"

gofix:
	./hack/dockerized "hack/go-fix.sh"

update-generated-api-testdata:
	./hack/update-generated-api-testdata.sh

feature-gate-report:
	hack/dockerized "bazel build //tools/feature-gate-report && \
		./bazel-bin/tools/feature-gate-report/feature-gate-report_/feature-gate-report $(FEATURE_GATE_REPORT_ARGS)"

vmlog-checker:
	@echo "Building vmlog-checker..."
	@CGO_ENABLED=0 go build -o tools/vmlog-checker/vmlog-checker tools/vmlog-checker/main.go
	@echo "Built successfully: tools/vmlog-checker/vmlog-checker"
	@echo "Usage: ./tools/vmlog-checker/vmlog-checker --log <file> [options]"

rpm-mirror-checker:
	hack/dockerized "go run ./hack/rpm-mirror-checker/rpm-mirror-checker.go"

.PHONY: \
	build-verify \
	conformance \
	go-build \
	go-test \
	go-test-cache-save \
	go-all \
	bazel-generate \
	bazel-build \
	bazel-build-images \
	bazel-push-images \
	bazel-test \
	functest-image-build \
	functest-image-push \
	test \
	clean \
	distclean \
	deps-sync \
	sync \
	manifests \
	functest \
	cluster-up \
	cluster-down \
	cluster-clean \
	cluster-deploy \
	cluster-sync \
	cluster-resync \
	cluster-resync-test \
	olm-verify \
	olm-push \
	coverage \
	goveralls \
	build-functests \
	fossa \
	realtime-perftest \
	format \
	fmt \
	lint \
	lint-metrics \
	update-generated-api-testdata \
	docs-map-verify \
	rpm-deps \
	rpm-deps-cs9 \
	rpm-deps-cs10 \
	rpm-deps-all \
	bump-apitesting \
	feature-gate-report \
	vmlog-checker \
	test-integration \
	rpm-mirror-checker \
	$(NULL)
