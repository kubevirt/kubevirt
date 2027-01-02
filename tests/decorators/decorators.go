package decorators

import . "github.com/onsi/ginkgo/v2"

var (
	Quarantine  = Label("QUARANTINE")
	Periodic    = Label("PERIODIC")
	Conformance = Label("conformance")

	/* SIGs */

	SigCompute             = Label("sig-compute")
	SigOperator            = Label("sig-operator")
	SigNetwork             = Label("sig-network")
	SigStorage             = Label("sig-storage")
	SigComputeInstancetype = Label("sig-compute-instancetype")
	SigComputeRealtime     = Label("sig-compute-realtime")
	SigComputeMigrations   = Label("sig-compute-migrations")
	SigMonitoring          = Label("sig-monitoring")
	SigPerformance         = Label("sig-performance")

	/* HW */

	GPU    = Label("GPU")
	VGPU   = Label("VGPU")
	DRAGPU = Label("DRA-GPU")
	// DRACEX is CEX AP-queue passthrough via Kubernetes DRA.
	// These tests require s390x and the CEX DRA driver; see TARGET sig-compute-dra-cex.
	DRACEX          = Label("DRA-CEX")
	DRANetwork      = Label("DRA-Network")
	DRACPU          = Label("DRA-CPU")
	SEV             = Label("SEV")
	SEVES           = Label("SEVES")
	SEVSNP          = Label("SEVSNP")
	SecureExecution = Label("secure-execution")
	SRIOV           = Label("SRIOV")
	StorageReq      = Label("storage-req")
	Multus          = Label("Multus")
	Macvtap         = Label("Macvtap")
	Invtsc          = Label("Invtsc")
	KSMRequired     = Label("KSM-required")
	ACPI            = Label("ACPI")

	/* Deployment */

	SingleReplica = Label("single-replica")
	MultiReplica  = Label("multi-replica")

	/* Features */

	CPUModel                             = Label("cpumodel")
	VSOCK                                = Label("vsock")
	ConfigVolumesVirtiofs                = Label("config-volumes-virtiofs")
	StorageVolumesVirtiofs               = Label("storage-volumes-virtiofs")
	Sysprep                              = Label("Sysprep")
	Windows                              = Label("Windows")
	Networking                           = Label("Networking")
	VMIlifecycle                         = Label("VMIlifecycle")
	Expose                               = Label("Expose")
	Reenlightenment                      = Label("Reenlightenment")
	TscFrequencies                       = Label("TscFrequencies")
	HostDiskGate                         = Label("HostDiskGate")
	VMX                                  = Label("VMX")
	Upgrade                              = Label("Upgrade")
	Istio                                = Label("Istio")
	InPlaceHotplugNICs                   = Label("in-place-hotplug-NICs")
	MigrationBasedHotplugNICs            = Label("migration-based-hotplug-NICs")
	NetCustomBindingPlugins              = Label("netCustomBindingPlugins")
	InterfacePorts                       = Label("interface-ports")
	NetworkCIDR                          = Label("network-cidr")
	PortRanges                           = Label("PortRanges")
	IPv6                                 = Label("IPv6")
	RequiresTwoSchedulableNodes          = Label("requires-two-schedulable-nodes")
	RequiresThreeSchedulableNodes        = Label("requires-three-schedulable-nodes")
	RequiresDedicatedWorkerNodes         = Label("requires-dedicated-worker-nodes")
	VMLiveUpdateRolloutStrategy          = Label("VMLiveUpdateRolloutStrategy")
	USB                                  = Label("USB")
	RequiresTwoWorkerNodesWithCPUManager = Label("requires-two-worker-nodes-with-cpu-manager")
	RequiresNodeWithCPUManager           = Label("requires-node-with-cpu-manager")
	RequiresDualStackCluster             = Label("requires-dual-stack-cluster")
	RequiresHugepages2Mi                 = Label("requireHugepages2Mi")
	RequiresHugepages1Gi                 = Label("requireHugepages1Gi")
	GuestAgentProbes                     = Label("guest-agent-probes")
	ImageVolume                          = Label("ImageVolume")
	RebootPolicy                         = Label("RebootPolicy")
	RequiresPrometheusRule               = Label("RequiresPrometheusRule")

	/* Storage classes */

	// RequiresRWXFilesystemStorage requires a storage class with ReadWriteMany Filesystem storage support
	RequiresRWXFilesystemStorage = Label("rwxfs")
	// RequiresSnapshotStorageClass requires a storage class with support for snapshots
	RequiresSnapshotStorageClass = Label("RequiresSnapshotStorageClass")
	// RequiresWFFCStorageClass requires a storage class with support for WFFC bindingMode
	RequiresWFFCStorageClass = Label("RequiresWFFCStorageClass")
	// RequiresNoSnapshotStorageClass requires a storage class without support for snapshots
	RequiresNoSnapshotStorageClass = Label("RequiresNoSnapshotStorageClass")
	// RequiresRWXBlock requires a storage class with ReadWriteMany Block support
	RequiresRWXBlock = Label("RequiresRWXBlock")
	// RequiresRWOFsVMStateStorageClass requires the VMStateStorageClass to be set to ReadWriteOnce Filesystem storage class
	RequiresRWOFsVMStateStorageClass = Label("RequiresRWOFsVMStateStorageClass")
	// RequiresRWXFsVMStateStorageClass requires the VMStateStorageClass to be set to ReadWriteMany Filesystem storage class
	RequiresRWXFsVMStateStorageClass = Label("RequiresRWXFsVMStateStorageClass")
	// RequiresPersistentReservation requires the Persistent Reservation to be enabled on the kubevirt level
	RequiresPersistentReservation = Label("RequiresPersistentReservation")
	// RequiresPlugins requires the Plugins feature gate to be enabled on the kubevirt level
	RequiresPlugins = Label("RequiresPlugins")
	// RequiresVSOCKLocalNamespace requires nodes with net.vsock.child_ns_mode set to local
	RequiresVSOCKLocalNamespace = Label("RequiresVSOCKLocalNamespace")
	// RequiresVSOCKGlobalNamespace requires nodes with net.vsock.child_ns_mode unset or set to global
	RequiresVSOCKGlobalNamespace = Label("RequiresVSOCKGlobalNamespace")
	// RequiresOCIExport requires the OCIExport feature gate to be enabled on the kubevirt level
	RequiresOCIExport = Label("RequiresOCIExport")

	// RequiresBlockStorage requires a storage class with Block storage support
	RequiresBlockStorage = Label("RequiresBlockStorage")
	// RequiresRWOFileSystemStorageClass requires a storage class with ReadWriteOnce Filesystem support
	RequiresRWOFileSystemStorageClass = Label("RequiresRWOFileSystemStorageClass")
	// StorageCritical tests that ensure sig-storage functionality which are conformance-unready
	StorageCritical = Label("StorageCritical")
	// RequiresVolumeExpansion requires a storage class with volume expansion support
	RequiresVolumeExpansion = Label("RequiresVolumeExpansion")
	// RequiresDecentralizedLiveMigration request the feature gate is enabled
	RequiresDecentralizedLiveMigration = Label("RequiresDecentralizedLiveMigration")
	// RequiresCrossClusterMigrationProxy requires the CrossClusterMigrationProxy feature gate to be enabled
	RequiresCrossClusterMigrationProxy = Label("RequiresCrossClusterMigrationProxy")

	/* Provisioner */

	// RequiresSizeRoundUp requires a provisioner that rounds up the size of the volume
	RequiresSizeRoundUp = Label("RequiresSizeRoundUp")

	// RequiresDiscardSupport requires a storage backend that supports discard/TRIM.
	RequiresDiscardSupport = Label("RequiresDiscardSupport")

	/* architecture working groups */

	WgS390x = Label("wg-s390x")
	WgArm64 = Label("wg-arm64")

	RequiresAMD64           = Label("requires-amd64")
	RequiresS390X           = Label("requires-s390x")
	RequiresARM64           = Label("requires-arm64")
	RequiresARM64SecureBoot = Label("requires-arm64-secure-boot")

	RequiresCrossArchEmulation = Label("requires-cross-arch-emulation")

	// Virtctl related tests
	Virtctl = Label("virtctl")

	// NoFlakeCheck decorates tests that are not compatible with the
	// check-tests-for-flakes test lane due to infrastructure constraints
	// (e.g. missing storage classes, special hardware requirements).
	//
	// This decorator must NOT be used on tests that are flaky — flaky tests
	// must be quarantined instead (see docs/quarantine.md).
	//
	// When applying this decorator, authors must document the reason in the
	// commit message or an inline comment explaining why the test cannot run
	// on the flake-check lane.
	//
	// See also: https://groups.google.com/g/kubevirt-dev/c/7z5TXJwmcrs
	NoFlakeCheck = Label("no-flake-check")
	// FlakeCheck decorates tests that are dedicated to the check-tests-for-flakes test lane.
	FlakeCheck = Label("flake-check")

	// Disruptive indicates that the test may cause a disruption to the cluster's normal operation
	Disruptive = Label("disruptive")

	// LargeStoragePoolRequired indicates that the test may fail in a cluster with a low storage pool capacity.
	// This decorator can be used to skip the test as the failure might not indicate a functional problem.
	LargeStoragePoolRequired = Label("large-storage-pool-required")

	// OncePerOrderedCleanup decorates Ordered tests to only cleanup after the last
	// test in an Ordered container.
	// Currently, in pilot mode, restricted to SIG-Network and virtctl only.
	OncePerOrderedCleanup = Label("OncePerOrderedCleanup")

	/* Platform */

	// OpenShift decorator is used for tests that can only run on OpenShift clusters
	// (e.g., tests requiring SecurityContextConstraints, Routes)
	OpenShift = Label("OpenShift")
)
