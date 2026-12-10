# Libvirt validation extraction (draft)

This draft implements the CRD CEL extraction step of the
[pluggable virtualization stacks VEP](https://github.com/kubevirt/enhancements/pull/311).
It adds no webhook-derived rules and does not split admission webhooks.

The existing `ContainerPathVolumeSource.readOnly` rule (`self == true`) moves to
`libvirt-containerpath-readonly.kubevirt.io`, one VAP with one denying binding.
It covers VMI, VM, VMIRS, VMPool and VirtualMachineSnapshotContent on CREATE and
UPDATE, including served legacy versions. CRD defaulting and path safety remain.
The policy preserves unchanged atomic-volume-list ratcheting. Extracting the
restriction does not implement writable sharing in the runtime.

## Operator deployment

`GenerateCurrentInstallStrategy` includes `NewLibvirtValidatingAdmissionPolicies`
and `NewLibvirtValidatingAdmissionPolicyBindings` unconditionally, alongside the
existing operator-managed VAPs. Normal strategy serialization and reconciliation
create and update these resources, inject operator ownership/version metadata,
and remove obsolete resources. There is no separate manifest installation step.
The binding currently applies cluster-wide; alternative-stack selection is not
implemented by this draft. No new feature gate or configuration field is added.

**The CRD-to-VAP handoff remains unresolved.** The current reconciler updates
CRDs before policies and bindings. The existing API-availability flags also skip
policy/binding reconciliation when those APIs are unavailable. Inclusion in the
install strategy therefore does not establish continuous enforcement during
installation or upgrade. Before merging CRD removal, define and test activation
before schema relaxation, API availability requirements and safe rollback
ordering. Merely moving the create calls earlier does not establish enforcement
across API servers. Keep the CRD restriction until that handoff is safe.

## Commit and test structure

The first commit adds the policy, binding and install-strategy integration.
The second removes the CRD marker and its five generated copies. The third
extends the existing integration framework with
`WithLibvirtValidatingAdmissionPolicies()` and enables it for the storage suite.
The original storage test assertions remain unchanged; framework startup waits
for enforcement before running them. There is no separate VAP integration suite.

Only the read-only rule is selected for extraction here. The interface-model
allow-list proposed in #19775 was still unmerged when checked on 2026-12-10.
Existing snapshot and plugin rules require an API ownership decision before
extraction. Future selected validations should receive their own VAP and binding.
