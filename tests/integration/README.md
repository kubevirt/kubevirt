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

## Simulating pod failures

Install a hook with `f.PodSimulator().SetHook(...)` before creating the VM.
Return `ActionSkip` to leave a pod untouched, `ActionFail` for a terminal failure,
or `ActionNotReady` for a Running pod without readiness. With no hook, the
simulator binds launcher pods and reports them Running and Ready.

`CustomStatus` replaces the generated status after binding the pod. The sandbox
failure example in `compute/vm_lifecycle_test.go` uses it to keep a pod Pending
with `PodScheduled=True` and `PodReadyToStartContainers=False`, then checks the
failure reason on both the VMI and VM. Its fixed, backdated transition timestamp
avoids waiting through the controller's grace period. This exercises condition
propagation; kubelet and CNI behavior still require end-to-end coverage.

Hooks receive a deep copy of the pod and can run repeatedly. Return stable status
for persistent failures; unchanged status does not cause another API write.
`ResetHook()` restores the default behavior for subsequent reconciliations.
Setting or resetting a hook does not requeue existing pods, and Running or terminal
pods are no longer simulated. A hook's optional delay is canceled on shutdown.
