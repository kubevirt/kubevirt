# Alternative launcher image updates

KubeVirt checks whether a launcher's version is outdated by comparing its full
`compute` container image reference with the launcher image reference configured
in virt-controller. This is one string-equality comparison, used both to set the
outdated-image marker and to select automatic image-driven workload updates;
it does not parse or order version numbers. Different references are considered
outdated even if they resolve to identical image content.

The cluster administrator must first allow per-VMI exemptions by labeling the
installation's KubeVirt CR:

```yaml
metadata:
  labels:
    kubevirt.io/allow-launcher-version-check-opt-out: "true"
```

VMs using an alternative launcher image can then request an exemption by setting
this label in the VM's VMI template:

```yaml
spec:
  template:
    metadata:
      labels:
        kubevirt.io/skip-launcher-version-check: "true"
```

Both labels must be enabled for the exemption to take effect. If the KubeVirt
CR label is missing, false or invalid, the VMI label is ignored and normal image
checks apply. The VMI label can remain present while cluster permission is
disabled. Restrict changes to the KubeVirt CR through cluster RBAC; permission
to edit a VMI alone does not authorize an exemption.

The template defines the metadata of each newly created VMI. Setting the label
on the VM's own `metadata` does not configure its VMIs. The VMI's label applies
to both source and destination launchers during migration, subject to cluster
permission. Pod labels alone do not enable or disable the exemption. Annotations
with either label's name do not configure this policy.

Both label values are parsed with Go's `strconv.ParseBool`: `"1"`, `"t"`, `"T"`, `"true"`,
`"TRUE"` and `"True"` enable that setting. `"0"`, `"f"`, `"F"`, `"false"`,
`"FALSE"` and `"False"` disable that setting. Missing or invalid values leave
the launcher version check enabled.

Changing the VM template affects subsequent VMIs. To change the policy for a
running instance, update `metadata.labels` on its VMI as well. Removing the
VMI label restores stock-image comparison and enqueues workload-update
reconciliation even when no other workloads need updating. Remove the template
label too if subsequent VMIs should use stock-image comparison.

Removing or disabling the KubeVirt CR label also reconciles existing VMIs and
restores their image-driven update eligibility under the configured workload
update strategy. Re-enabling cluster permission honors any VMI opt-out labels
still present. Enabling permission alone does not exempt unlabeled VMIs.

KubeVirt continues recording the actual launcher image in
`VMI.status.launcherContainerImageVersion`, but does not mark an exempt VMI or
its launcher pod with `kubevirt.io/outdatedLauncherImage` or initiate workload
migration or eviction because the image differs from the stock launcher. Other
workloads retain their configured automatic update behavior. Migrations
required for live updates, such as memory hotplug or volume updates, remain
enabled.

The alternative launcher provider owns image lifecycle and compatibility,
including during KubeVirt upgrades. This exemption does not establish that an
alternative launcher supports migration or a particular control-plane version.
Set the VMI policy before an automatic update can be scheduled; enabling the
exemption does not cancel updates already in progress. Image selection, such as
an admission integration replacing the compute image, remains separate from
this policy.

## Restricting opt-out requests to trusted users

The KubeVirt CR label enables exemptions cluster-wide. Once enabled, workload
owners who can set the VMI label can request an exemption. Administrators who
want to restrict that ability to trusted users can additionally deploy a
[ValidatingAdmissionPolicy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/)
and a binding, using the requesting user's groups or service-account identity
to authorize opt-out label changes.

Protect both `VirtualMachine.spec.template.metadata.labels` and
`VirtualMachineInstance.metadata.labels` on creation and update. The VM template
check is necessary because virt-controller creates VMIs using its own service
account, rather than the original user's identity. Allow required controller
operations without allowing untrusted users to bypass the policy through a VM
template. Pod labels do not control the exemption.

Validate relevant label changes so unrelated updates to already labeled
workloads remain possible. Explicitly decide who may remove or disable the
label, because doing so restores automatic image-update eligibility. Admission
policies do not retroactively validate existing objects; audit existing opt-out
labels before enabling cluster permission.

This optional, administrator-managed policy complements the KubeVirt CR gate.
KubeVirt does not install a VAP or binding for this exemption. Validate the
policy, controller identities, and VAP availability against the target cluster
versions before relying on it to restrict opt-out requests.

## Future configuration

The KubeVirt CR label provides an opt-in without a CRD schema change for
backports. A future enhancement proposal may introduce a typed setting alongside
`spec.workloadUpdateStrategy`; no such field is introduced here.
