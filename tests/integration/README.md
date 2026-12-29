# Integration tests

Organize integration tests by the SIG responsible for the behavior being tested.
Each SIG directory with tests has its own Go package, Ginkgo suite entry point,
and Bazel test target.

| Directory | Coverage |
| --- | --- |
| `compute/` | VM and VMI lifecycle, controllers, and compute admission |
| `storage/` | Volumes, storage configuration, and storage admission |
| `network/` | Network configuration and network admission |
| `controlplane/` | Operator behavior, cluster configuration, and admission policies |
| `framework/` | Shared integration framework and tests of the framework itself |

Place tests with their owning SIG, including schema and admission tests. Shared
setup belongs in `framework/`; keep test scenarios in the SIG directories.
Create a suite entry point and Bazel target when adding the first tests to a SIG
directory.

The framework configures controller-runtime logging once when first constructed,
so envtest diagnostics reach Ginkgo output without logger setup in each suite.

Run all integration suites with `make test-integration`. To run one SIG's suite
in the builder environment, use, for example:

```sh
hack/dockerized "go test -race ./tests/integration/compute -count=1 -v"
```

`framework.New()` enables VirtualMachine mutating and validating webhooks and
waits for both to take effect before returning from `Start`. Use
`framework.WithoutWebhooks()` when a test needs to isolate CRD schema or CEL
validation. Controllers and tests share envtest's admin identity, which remains
subject to regular-user webhook validation.

## Admission regression baseline

Admission regression tests are established against unchanged production handlers
before separating core and default-stack admission. Keep these expectations when
refactoring; changes to admission behavior require a separate decision.

| Area | API coverage |
| --- | --- |
| VMI spec validation | Accepted/rejected machine types, CPU feature policies and emulator placement, input devices, RAMFB, I/O policy/count, sound model/name, core hostname, and ordered multiple causes |
| Embedded specs | VMI CREATE; VM, VMIRS and pool CREATE and PATCH/UPDATE through production validators |
| VM mutation | Architecture/machine defaults, firmware identifiers and preservation, PCI topology annotation and CREATE-only behavior |
| VMI mutation | Machine/CPU defaults, explicit values, PCI metadata, parity configuration/gates, TDX QGS, runtime user, finalizer and Pending initialization |
| Core VMI protection | Reserved metadata on CREATE/UPDATE, spec immutability, ordinary metadata updates and status isolation |
| VM status | Hotplug request validation and current-config template and live-VMI revalidation |
| Storage schema | containerPath readOnly omitted/true/false, relative-path and parent-traversal cases across five embeddings on CREATE and PATCH/UPDATE |

`WithVMIWebhooks()`, `WithTemplateWebhooks()` and `WithVMStatusWebhook()` opt
into production handlers beyond the default VM handlers. Startup probes check
both accepted and rejected API requests. `WithKubeVirtConfig()` and
`WithKubeVirtAnnotations()` configure the shared fake cluster configuration;
`UpdateKubeVirtConfig()` replaces it for subsequent requests. These options do
not exercise virt-operator reconciliation or real cluster configuration rollout.

VMI regular-user spec UPDATE is covered by immutability tests: it cannot expose
individual central spec validators. Template UPDATE tests cover those validators
without that outer restriction. Storage cases isolate CRD admission using
`WithoutWebhooks()`. The baseline does not claim exhaustive coverage of every
KubeVirt admission rule, real hypervisor execution, or future policy rollout.
