/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 *
 */

package featuregate

const (
	CPUManager            = "CPUManager"
	IgnitionGate          = "ExperimentalIgnitionSupport"
	HypervStrictCheckGate = "HypervStrictCheck"
	SidecarGate           = "Sidecar"
	HostDevicesGate       = "HostDevices"

	// Owner: sig-storage
	// Alpha: v0.30.0
	// Beta: v1.3.0
	SnapshotGate = "Snapshot"

	HostDiskGate = "HostDisk"

	// Owner: sig-storage
	// Alpha: v1.7.0
	// Beta: v1.10.0
	//
	// UtilityVolumes enables utility volumes feature which provides a general capability
	// of hot-plugging volumes directly into the virt-launcher Pod for operational workflows
	UtilityVolumesGate = "UtilityVolumes"

	DownwardMetricsFeatureGate = "DownwardMetrics"
	Root                       = "Root"

	// Owner: sig-compute / @alancaldelas
	// Alpha: v0.49.0
	// Beta: v1.9.0
	WorkloadEncryptionSEV = "WorkloadEncryptionSEV"
	WorkloadEncryptionTDX = "WorkloadEncryptionTDX"

	// Owner: sig-compute / @0xFelix
	// Alpha: v0.59.0
	// Beta: v1.10.0
	//
	// VSOCK enables the AF_VSOCK host-guest communication channel for VMs.
	VSOCKGate = "VSOCK"

	// AlignCPUsGate allows emulator thread to assign two extra CPUs if needed to complete even parity.
	AlignCPUsGate = "AlignCPUs"

	// Owner: @xpivarc
	// Alpha: v1.3.0
	// Beta: v1.6.0
	//
	// NodeRestriction enables Kubelet's like NodeRestriction but for Kubevirt's virt-handler.
	// This feature requires following Kubernetes feature gate "ServiceAccountTokenPodNodeInfo". The feature gate is available
	// in Kubernetes 1.30 as Beta and was graduated in 1.32.
	NodeRestrictionGate = "NodeRestriction"

	// Owner: @Barakmor1
	// Alpha: v1.6.0
	// Beta: v1.7.0
	//
	// ImageVolume The ImageVolume FG in KubeVirt uses Kubernetes ImageVolume FG to eliminate
	// the need for an extra container for containerDisk, improving security by avoiding
	// bind mounts in virt-handler.
	ImageVolume = "ImageVolume"

	// Owner: sig-storage / @ShellyKa13
	// Alpha: v1.6.0
	// Beta: v1.10.0
	//
	// IncrementalBackup feature gate enables creating full and incremental backups for virtual machines.
	// These backups leverage libvirt's native backup capabilities, providing a storage-agnostic solution.
	// To support incremental backups, a QCOW2 overlay must be created on top of the VM's raw disk image.
	IncrementalBackupGate = "IncrementalBackup"

	// Owner: @noamasu
	// Alpha: v1.10.0
	//
	// ExternalVMSnapshot feature gate enables online VM snapshots taken with a QEMU
	// external snapshot transaction. The guest is only frozen while the qcow2 overlays
	// are put in place, and the VolumeSnapshots are then taken of the read-only base images.
	ExternalVMSnapshotGate = "ExternalVMSnapshot"

	// Owner: @alromeros
	// Alpha: v1.10.0
	//
	// OfflineIncrementalBackup extends IncrementalBackup to stopped VMs, serving
	// persisted QCOW2 dirty bitmaps via qemu-nbd from a non-privileged export pod.
	// Requires IncrementalBackup to be enabled.
	OfflineIncrementalBackupGate = "OfflineIncrementalBackup"

	VirtIOFSStorageVolumeGate = "EnableVirtioFsStorageVolumes"

	// Owner: @alaypatel07
	// Alpha: v1.6.0
	// Beta: v1.9.0
	//
	// GPUsWithDRAGate allows users to create VMIs with DRA provisioned GPU devices
	GPUsWithDRAGate = "GPUsWithDRA"

	// Owner: @alaypatel07
	// Alpha: v1.6.0
	// Beta: v1.9.0
	//
	// HostDevicesWithDRAGate allows users to create VMIs with DRA provisioned Host devices
	HostDevicesWithDRAGate = "HostDevicesWithDRA"

	// Owner: @sreeja1725
	// Alpha: v1.10.0
	//
	// CPUsWithDRAGate allows users to create VMIs with DRA provisioned CPUs.
	// Do not disable this gate while a live migration is in progress. virt-handler re-reads it on
	// each sync, so turning it off reports a VMI that holds a CPU claim as migratable, and the
	// migration fails later in virt-controller.
	CPUsWithDRAGate = "CPUsWithDRA"

	// Owner: @mresvanis
	// Alpha: v1.6.0
	//
	// PCINUMAAwareTopologyEnabled enables NUMA-aware PCIe topology mapping for passthrough devices
	PCINUMAAwareTopologyEnabled = "PCINUMAAwareTopology"

	// Owner: SIG network
	// Alpha: v1.9.0
	// Beta: v1.10.0
	//
	// NetworkDevicesWithDRAGate allows users to create VMIs with DRA provisioned Network devices
	// specified in spec.networks with resourceClaim type. This enables DRA-managed network
	// resources to be attached to VMs using the natural networks API.
	NetworkDevicesWithDRAGate = "NetworkDevicesWithDRA"

	// Owner: sig-compute / @awels
	// Alpha: v1.6.0
	//
	// DecentralizedLiveMigration enables live migration across namespaces
	// with separate source and target VirtualMachineInstanceMigration resources.
	DecentralizedLiveMigration = "DecentralizedLiveMigration"

	// Owner: sig-compute / @awels
	// Alpha: v1.10.0
	//
	// CrossClusterMigrationProxy enables network proxy support in synchronization controllers
	// for cross-cluster live migrations. When enabled along with crossClusterNetwork configuration,
	// sync controllers attach to both in-cluster and cross-cluster networks and proxy migration
	// traffic between them. This reduces IP address requirements on the cross-cluster network
	// from N×(M+2) to N×2 addresses (where N=clusters, M=virt-handlers per cluster).
	CrossClusterMigrationProxy = "CrossClusterMigrationProxy"

	// Owner: sig-storage / @alromeros
	// Alpha: v1.6.0
	//
	// ObjectGraph introduces a new subresource for VMs and VMIs.
	// This subresource returns a structured list of k8s objects that are related
	// to the specified VM or VMI, enabling better dependency tracking.
	ObjectGraph = "ObjectGraph"

	// Owner: sig-storage / @mhenriks
	// Alpha: v1.6.0
	// Beta: v1.9.0
	//
	// DeclarativeHotplugVolumes enables adding/removing volumes declaratively
	// also implicitly handles inject/eject CDROM
	DeclarativeHotplugVolumesGate = "DeclarativeHotplugVolumes"

	// Owner: @harshitgupta1337
	// Alpha: v1.8.0
	// This feature is disabled by default. When enabled, it allows using
	// hypervisors other than KVM for running VMs.
	// Details of the new hypervisors should be specified via the
	// HypervisorConfigurations field in KubeVirtConfiguration.
	ConfigurableHypervisor = "ConfigurableHypervisor"

	// Owner: sig-compute / @MarSik
	// Alpha: v1.8.0
	// Beta: v1.9.0
	//
	// RebootPolicy enables setting the RebootPolicy field on VMI's DomainSpec
	// which allows terminating the VMI on guest reboot instead of silently rebooting,
	// enabling the VM controller to recreate the VMI with updated configuration.
	RebootPolicy = "RebootPolicy"

	// Owner: sig-compute / @0xFelix
	// Template enables the deployment of virt-template components by virt-operator.
	// Alpha: v1.8.0
	// Beta: v1.9.0
	Template = "Template"

	// Owner: sig-storage / @mhenriks
	// Alpha: v1.8.0
	// Beta: v1.10.0
	//
	// ContainerPathVolumes enables exposing virt-launcher volumeMount paths to the VM
	// via virtiofs. This allows VMs to access credentials and tokens injected into pods
	// by external systems such as AWS IRSA, Azure Workload Identity, or TEE attestation.
	ContainerPathVolumesGate = "ContainerPathVolumes"

	// Enables using the spec.domain.memory.ReservedOverhead field which
	// can specify some required memory overhead as well as whether VM
	// memory (and overhead) needs to be locked or not
	// Owner: sig-compute / @bgartzi
	// Alpha: v1.8.0
	ReservedOverheadMemlock = "ReservedOverheadMemlock"

	// Owner: @orenc1
	// Alpha: v1.8.0
	// Beta: v1.9.0
	//
	// OptOutRoleAggregation enables the RoleAggregationStrategy field in KubeVirtConfiguration,
	// allowing users to opt out of aggregating KubeVirt ClusterRoles to the default Kubernetes roles.
	OptOutRoleAggregation = "OptOutRoleAggregation"

	// Owner: @csomani1
	// Alpha: v1.8.0
	//
	// The MDevVGPULiveMigration fg enables the vGPU hook to run for vGPU live migrations, allowing the
	// target XML's mdev UUID to be mutated.
	MDevVGPULiveMigration = "MDevVGPULiveMigration"

	// Owner: sig-compute / @enp0s3
	// Alpha: v1.9.0
	//
	// VMStatsCollector enables the additional guest agent polling workers
	// (frequent/medium/infrequent tiers) that collect raw monitoring data
	// for the GetVMStats gRPC RPC.
	VMStatsCollector = "VMStatsCollector"

	// Owner: sig-compute, sig-storage / @0xFelix
	// Alpha: v1.9.0
	//
	// OCIExport enables exporting VM disks as OCI image layout TAR archives.
	OCIExport = "OCIExport"

	// Owner: @iholder101
	// Alpha: v1.9.0
	//
	// Plugins enables the Plugin CRD for declarative VM extension
	// via domain hooks, node hooks, and admission references (VEP-190).
	PluginsGate = "Plugins"

	// Owner: sig-compute / @fanzhangio
	// Alpha: v1.9.0
	// GraceIOVirtualization enables GPU passthrough optimized for NVIDIA Grace
	// platforms (i.e ARM64 architectures by utilizing SMMUv3 IOMMU).
	// It utilizes SMMUv3 IOMMU, IOMMUFD device binding on ARM64, and ACPI Generic Initiator NUMA topology.
	GraceIOVirtualization = "GraceIOVirtualization"

	// Owner: sig-compute / @fossedihelm
	// Alpha: v1.9.0
	//
	// IOMMUFD enables the IOMMUFD device plugin for passthrough devices.
	// When enabled, virt-controller requests devices.kubevirt.io/iommufd for
	// every launcher pod. Nodes without /dev/iommu (kernel <6.2) will report
	// unhealthy devices, making pods unschedulable there.
	// This feature also emits domain-level <iommufd enabled='yes' fdgroup='iommu'/>
	// and uses virDomainFDAssociate, which require a libvirt/QEMU stack that supports
	// fdgroup-based IOMMUFD, currently libvirt >= 12.2. Enable this gate only on
	// clusters where target nodes and virt-launcher images provide compatible
	// kernel, libvirt, and QEMU support.
	IOMMUFDGate = "IOMMUFD"

	// Owner: sig-compute / @lyarwood
	// Alpha: v1.9.0
	//
	// FirmwareAutoSelection uses libvirt's firmware auto-selection feature for
	// EFI Secure Boot instead of hardcoded OVMF firmware paths.
	FirmwareAutoSelection = "FirmwareAutoSelection"

	// Owner: @aseeef
	// Alpha: v1.9.0
	//
	// MigrationStallDetection enables iteration-aligned stall detection and migration convergence tuning.
	MigrationStallDetection = "MigrationStallDetection"

	// Owner: @michalskrivanek
	// Alpha: v1.10.0
	//
	// MigrationDowntimeTuning enables iteration-aware downtime ramping for live
	// migration convergence via the ExperimentalMigrationOptions.DowntimeTuning field.
	MigrationDowntimeTuning = "MigrationDowntimeTuning"

	// Owner: sig-compute / @lyarwood
	// Alpha: v1.9.0
	//
	// CrossArchitectureVirtualization enables cross-architecture VM execution.
	// When enabled, VMs can run on nodes with a different CPU architecture than
	// the guest (e.g., ARM64 guests on AMD64 hosts) via software emulation or
	// hardware-accelerated virtualization. Independent of useEmulation.
	// See VEP #172.
	CrossArchitectureVirtualization = "CrossArchitectureVirtualization"

	// Owner: sig-network
	// Alpha: v1.9.0
	// Beta: v1.11.0
	//
	// PortRangesSpec enables the portRanges field, initially only on masquerade interfaces,
	// allowing compact specification of contiguous port intervals to forward to the VM guest.
	PortRangesSpec = "PortRangesSpec"

	// Owner: sig-compute / @bmordeha
	// Alpha: v1.10.0
	//
	// TLSGroupPreferences enables the Groups field on TLSConfiguration,
	// allowing cluster administrators to configure TLS supported groups
	// (elliptic curves) negotiated during TLS handshakes across all virt
	// pod endpoints. When disabled, the Groups field is ignored and Go's
	// default curve preferences apply.
	TLSGroupPreferences = "TLSGroupPreferences"

	// Owner: sig-storage / @dsanatar
	// Alpha: v1.10.0
	//
	// SCSIMultiIOThread enables iothread virtqueue mapping for virtio-scsi devices
	// by leveraging IOThreadsPolicy to allocate thread pools to the SCSI Controller Driver.
	SCSIMultiIOThread = "SCSIMultiIOThread"

	// Owner: sig-compute / @lyarwood
	// Alpha: v1.10.0
	//
	// ARM64SecureBoot enables UEFI Secure Boot for ARM64 guests using
	// libvirt firmware auto-selection and the QEMU uefi-vars device.
	// Requires QEMU 10.0+, libvirt with uefi-vars/varstore support,
	// and edk2-aarch64 firmware with Secure Boot templates. These
	// components are only available in CentOS Stream 10 based
	// virt-launcher images.
	ARM64SecureBoot = "ARM64SecureBoot"

	// Owner: sig-storage / @alromeros
	// Alpha: v1.10.0
	//
	// DeclarativeVMState enables the declarative virtualMachineState API field,
	// which references or templates the PVC that backs the VirtualMachineState
	// (persistent UEFI, TPM and CBT state). The gate controls API admission only:
	// VMs already created with the field keep using the declarative path even if
	// the gate is later disabled.
	DeclarativeVMState = "DeclarativeVMState"

	// Owner: sig-compute
	// Alpha: v1.10.0
	//
	// ContinuousDirtyRateMetric enables continuous collection of
	// kubevirt_vmi_dirty_rate_bytes_per_second for every running VMI.
	//
	// The metric is backed by libvirt's dirty rate calculation, which runs
	// QEMU's calc-dirty-rate in page-sampling mode. That mode reads random
	// guest pages, including pages the guest has never touched, which costs
	// the host: with THP each read installs the huge zero page over the whole
	// 2 MB region containing it, and on a host under memory pressure every
	// sampled page that has been swapped out is faulted back in. Because the
	// metric is collected on an interval, that cost is paid for the lifetime
	// of every VMI, whether or not it is ever migrated.
	//
	// Dirty rate during an actual migration is reported separately by
	// kubevirt_vmi_migration_dirty_memory_rate_bytes, which is derived from
	// libvirt's DomainJobInfo and costs nothing extra, so this gate does not
	// affect migration observability.
	//
	// This gate is expected to evolve: a pending QEMU change avoids
	// populating guest RAM while sampling, and KubeVirt may instead adopt a
	// mode that does not read guest memory at all, such as dirty-ring.
	ContinuousDirtyRateMetric = "ContinuousDirtyRateMetric"
)

func init() {
	RegisterFeatureGate(FeatureGate{Name: ImageVolume, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: CPUManager, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: IgnitionGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: HypervStrictCheckGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: SidecarGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: HostDevicesGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: SnapshotGate, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: HostDiskGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: DownwardMetricsFeatureGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: Root, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: WorkloadEncryptionSEV, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: WorkloadEncryptionTDX, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: VSOCKGate, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: AlignCPUsGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: NodeRestrictionGate, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: VirtIOFSStorageVolumeGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: GPUsWithDRAGate, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: HostDevicesWithDRAGate, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: CPUsWithDRAGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: PCINUMAAwareTopologyEnabled, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: NetworkDevicesWithDRAGate, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: DecentralizedLiveMigration, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: CrossClusterMigrationProxy, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: DeclarativeHotplugVolumesGate, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: ObjectGraph, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: UtilityVolumesGate, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: ConfigurableHypervisor, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: IncrementalBackupGate, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: OfflineIncrementalBackupGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: RebootPolicy, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: Template, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: ContainerPathVolumesGate, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: ReservedOverheadMemlock, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: OptOutRoleAggregation, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: MDevVGPULiveMigration, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: VMStatsCollector, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: OCIExport, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: PluginsGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: GraceIOVirtualization, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: IOMMUFDGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: FirmwareAutoSelection, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: MigrationStallDetection, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: MigrationDowntimeTuning, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: CrossArchitectureVirtualization, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: PortRangesSpec, State: Beta})
	RegisterFeatureGate(FeatureGate{Name: TLSGroupPreferences, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: SCSIMultiIOThread, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: ARM64SecureBoot, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: DeclarativeVMState, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: ExternalVMSnapshotGate, State: Alpha})
	RegisterFeatureGate(FeatureGate{Name: ContinuousDirtyRateMetric, State: Alpha})
}
