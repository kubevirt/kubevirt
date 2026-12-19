# Core and virtualization-stack admission

Admission currently combines core API/controller invariants and default
libvirt/QEMU restrictions. Separating these is preparatory work: the installed
default admission chain must retain its validation, defaults, error ordering and
lifecycle behavior throughout the extraction. This does not introduce a public
configuration API or enable alternative-stack admission by itself.

## Composition boundaries

`ValidateVirtualMachineInstanceSpec` remains the full validation entry point.
`ValidateVirtualMachineInstanceSpecCore` omits only the default-stack rules
already separated in that function. **It is not yet a stack-neutral validator.**
Mixed helpers remain active until their shared and backend constraints can be
separated safely. `VMICreateAdmitter.SpecValidation` allows composition of the
primary spec validator; nil preserves full default-stack behavior. Its existing
additive validators, schema checks, feature gates, metadata, mandatory fields,
Hyper-V checks and architecture checks continue to run.

VM, replica-set and pool admission, volume requests (including VM/status) and
normal VMI admission continue calling the full validator. Selecting the retained
validator for VMI CREATE alone does not alter any other path.

The central validator retains the original evaluation/cause order. Moving every
core check ahead of every backend check would change observable errors, so the
initial implementation selects backend checks at their existing positions.

## Extraction inventory

Paths below are relative to `pkg/virt-api/webhooks/validating-webhook/admitters/`
unless otherwise specified. All central spec rows run through the full entry
point for VMI creation and embedded VM/replica-set/pool templates. VM volume
requests reuse that entry point as well. The retained-validator composition is covered by unit tests; the unchanged
API baseline exercises the installed full-validation path for every caller.

| Rule or behavior | Ownership / implementation | Context and next destination |
| --- | --- | --- |
| `validateEmulatedMachine` | Extracted default-stack restriction | Per-architecture allowlist from ClusterConfig; retain Go until policy parameter/selection support is defined |
| `validateCPUIsolatorThread` | Extracted default-stack restriction | Emulator-thread/dedicated-placement combination; candidate object-local stack policy |
| `validateCPUFeaturePolicies` | Extracted default-stack restriction | CPU feature policy allowlist; candidate stack VAP |
| `validateInputDevices` | Extracted default-stack restriction | Input type/bus allowlists; candidate stack VAP |
| `validateMDEVRamFB` | Extracted default-stack restriction | Multiple RAMFB display constraint; candidate stack VAP |
| `validateIOThreadsPolicy` | Split in place | Default-stack policy allowlist; retained positive supplemental thread count |
| `validateSoundDevices` | Split in place | Default-stack model allowlist; retained required device name |
| Host/subdomain DNS, CPU/memory quantity bounds, request/limit relationship, affinity, topology spread, probe/DNS syntax, service-account syntax | Retained core candidates | Keep active; inspect individual subchecks before further movement |
| Guest memory, CPU pinning/NUMA/hotplug, realtime, firmware/ACPI, boot order, domain/disks, volumes, credentials | Mixed or pending | Keep active; separate core shape/reference checks from backend limitations |
| Network and DRA validators, migration, launch security, VSOCK, reservations, virtiofs, video/panic, memory overhead/emulation/declarative-state gates | Mixed or pending | Keep active; ownership follows retained components and contracts, not package names |
| VMI metadata, node-ownership/update restrictions, feature gates and mandatory fields | Retained | Outer admitter checks; no resource-level webhook disablement introduced |
| Status/volume requests, migrations, snapshot/contents, restore, backup/export, clone, instance types/preferences, eviction | Pending detailed extraction | Current admission remains installed; do not classify whole configurations by resource name |

## Defaulting and lifecycle inventory

| Rule or behavior | Boundary | Remaining work |
| --- | --- | --- |
| VM architecture resolution, including DataSource lookup | `defaults.SetVirtualMachineCoreDefaults` | Invoked before stack machine defaults; explicit architecture remains unchanged |
| VM machine type | `defaults.SetVirtualMachineDefaultStackDefaults` | `SetVirtualMachineDefaults` still composes both layers for existing non-webhook callers |
| VM machine defaults and dependent PCI topology annotation | `applyDefaultStackVMMutations` | Keep machine selection and annotation together; annotation remains CREATE-only |
| VMI PCI/emulator/QGS annotations and runtime user | `applyDefaultStackVMIMutations` | Existing call order retained after full lower-level defaulting |
| VMI finalizer, Pending phase and transition timestamp | `applyVMICreateLifecycle` | Core lifecycle remains in admission; UPDATE status protection also stays active |
| VMI full spec/API defaults, architecture-specific CPU/device defaults, Hyper-V dependencies and hotplug setup | Still mixed in `pkg/defaults` and API defaulting | Must be separated before replacing the complete defaulting pipeline |
| VM instance-type mutation and firmware identifiers | Existing behavior retained | Review backend interpretation and persistence requirements before changing ownership |
| `containerPath.readOnly` | CRD default and CEL restriction still active | Omission becomes `true` in every embedded schema; relocating validation does not remove that default |

Keep mutation ordering dependencies in one handler until field ownership and
prerequisites are explicit. Separately registered mutating webhooks must not
depend on an assumed invocation order or compete to populate the same field.

## Policies and replacement prerequisites

Current handler Node restrictions, host-device allocation restrictions and
plugin socket-subpath isolation protect component/resource ownership. Retain
them whenever their corresponding core components still own those resources.
An alternate VMM alone is not a reason to remove these protections.

The operator currently discovers VAP and binding availability separately and
skips their reconciliation when unavailable. Removing a Go/CRD rejection in
favor of a VAP therefore requires an explicit API availability and rollout
contract, including effective bindings before removal of old enforcement.
Policy existence without a binding does not enforce validation. Coordinate
containerPath extraction with kubevirt/kubevirt#20314 rather than duplicating it.
Legacy-invalid atomic volume-list ratcheting needs separate extraction coverage.

Structured Plugin admission references include MAPs, but that does not implement
an operator-owned MAP installation pipeline. MAP extraction requires supported
API versions, discovery, RBAC, generated strategy objects, bindings,
reconciliation and cleanup. Complex rules and defaults can remain in separately
selectable stack webhooks using the existing server/certificates.

Later operator selection must address already-installed webhook entries and
bindings, cached install strategies, reconciliation generation fast paths,
certificate rotation and administrator resource ownership. Shared readiness
gating and supported registration/gate transitions require their own design;
this preparatory extraction does not enable live switching.

## Verification

The integration regression baseline was established against unchanged upstream
production code before applying this refactor. Its tests and framework wiring
are retained byte for byte: no validator override or core-only admission option
is needed to make the behavior-preservation suite pass.

The baseline includes 32 validation fixtures across VMI CREATE and VM,
replica-set and pool CREATE/UPDATE, including accepted values, rejection field
paths and cause ordering. It also covers VM/VMI defaulting and mutation,
configuration-derived machine/CPU values, PCI CREATE-only behavior, emulator
parity, TDX QGS, runtime user, finalizers/status, and metadata/spec protection.
VM/status hotplug requests revalidate both templates and live VMIs. Storage
schema tests cover five embeddings with webhooks disabled to isolate CEL and
CRD defaulting.

Run `go test -race ./tests/integration/... -count=1` against both the baseline
and the refactor. Unit tests additionally verify the new composition boundary:
full validation stays the default; selecting the retained validator omits only
the extracted checks while retaining core hostname, sound-name and positive
supplemental-I/O-count validation. They do not claim the retained validator is
already stack-neutral.

These tests use a real envtest API server with production CRDs and handlers,
and a fake ClusterConfig store. They do not exercise a hypervisor, operator
reconciliation, live stack switching, or future policy availability/rollout.
