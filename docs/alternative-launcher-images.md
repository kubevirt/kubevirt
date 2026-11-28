# Alternative launcher image updates

KubeVirt checks whether a launcher's version is outdated by comparing its full
`compute` container image reference with the launcher image reference configured
in virt-controller. This is one string-equality comparison, used both to set the
outdated-image marker and to select automatic image-driven workload updates;
it does not parse or order version numbers. Different references are considered
outdated even if they resolve to identical image content.

VMs using an alternative launcher image can opt out of this launcher version
check by setting this annotation in the VM's VMI template:

```yaml
spec:
  template:
    metadata:
      annotations:
        kubevirt.io/skip-launcher-version-check: "true"
```

The template defines the metadata of each newly created VMI. Setting the
annotation on the VM's own `metadata` does not configure its VMIs. The VMI's
annotation is authoritative and applies to both source and destination launchers
during migration. Pod annotations alone do not enable or disable the exemption.

Values are parsed with Go's `strconv.ParseBool`: `"1"`, `"t"`, `"T"`, `"true"`,
`"TRUE"` and `"True"` enable the exemption. `"0"`, `"f"`, `"F"`, `"false"`,
`"FALSE"` and `"False"` disable it. Missing or invalid values leave the launcher version
check enabled.

Changing the VM template affects subsequent VMIs. To change the policy for a
running instance, update `metadata.annotations` on its VMI as well. Removing the
VMI annotation restores stock-image comparison and enqueues workload-update
reconciliation even when no other workloads need updating. Remove the template
annotation too if subsequent VMIs should use stock-image comparison.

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
