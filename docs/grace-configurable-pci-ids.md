# Configuring additional Grace PCI IDs

This bugfix draft extends Grace device classification for compatible devices
whose exact PCI identities are absent from the built-in table. Adding an ID
does not establish device compatibility or qualification.

After all virt-api, virt-controller, virt-handler and launcher components have
been upgraded, add exact hexadecimal vendor/device pairs to the KubeVirt CR:

```yaml
spec:
  configuration:
    graceIOVirtualization:
      additionalPCIDeviceIDs:
        - "10de:ffff" # Synthetic example; replace with the verified device ID.
```

The existing GraceIOVirtualization, PCINUMAAwareTopology and IOMMUFD feature
gates and all Grace VM requirements still apply. Configure the corresponding
exact permittedHostDevices selector separately; this list does not authorize
allocation. A configurable resource must identify a single exact PCI identity.
Both GPU and PCI host-device requests are supported. Wildcards, prefixes,
subsystem selectors, duplicates and IDs already built into this version are
rejected on CR updates. Matching is case-insensitive. Existing configuration
remains usable if an upgrade promotes a configured ID into the built-in table;
remove that redundant entry before a later CR update.

Admission reserves `kubevirt.io/grace-additional-device-aliases` to record only
the aliases and exact identities relying on the additional list. Users must not
set or change this annotation. Launch verifies the current configuration and
actual assigned PCI identity. Removing an ID or permitted resource before
launch produces an explicit error; correct configuration and recreate the VMI.
After domain definition, the launcher retains its Grace configuration snapshot,
so a CR update does not rewrite a running guest's topology. A newly created
VMI uses current configuration. Existing migration restrictions are unchanged.

Enable additional IDs only after the complete component rollout. The internal
protocol rejects old handlers for marked requests, and the launcher command
line rejects an old launcher image for such requests. These checks cannot make
an entirely old control plane understand the new field. Before rollback, remove
additional-ID workloads and configuration; do not rely on old binaries to
preserve the new contract.

The change adds an optional API field and additive handler/launcher protocol
fields. It changes classification, not QEMU/libvirt capabilities, feature-gate
maturity, auto-SMMU or vCMDQ. Backport acceptance still requires maintainer
review. Hardware boot, driver and workload validation are required on each
intended stack. The implementation's internal admission annotation deliberately
requires a corresponding clarification to enhancements PR #466.
