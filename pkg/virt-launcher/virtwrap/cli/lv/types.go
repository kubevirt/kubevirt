/*
 * Pure-Go copies of the libvirt constants and structs virt-launcher uses.
 * The numeric values match libvirt. This package does not link libvirt.so.
 *
 * Copyright The KubeVirt Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 */

package lv

import "fmt"

type ConnectCredentialType int
type ConnectDomainEventAgentLifecycleReason int
type ConnectDomainEventAgentLifecycleState int
type ConnectDomainEventBlockJobStatus int
type ConnectGetAllDomainStatsFlags uint
type ConnectListAllDomainsFlags uint
type DomainBlockCommitFlags uint
type DomainBlockJobAbortFlags uint
type DomainBlockJobType int
type DomainBlockResizeFlags uint
type DomainCheckpointCreateFlags uint
type DomainCoreDumpFlags uint
type DomainCoreDumpFormat int
type DomainCrashedReason int
type DomainCreateFlags uint
type DomainDestroyFlags uint
type DomainDeviceModifyFlags uint
type DomainDirtyRateCalcFlags uint
type DomainDirtyRateStatus uint
type DomainDiskErrorCode int
type DomainEventCrashedDetailType int
type DomainEventDefinedDetailType int
type DomainEventResumedDetailType int
type DomainEventStartedDetailType int
type DomainEventStoppedDetailType int
type DomainEventSuspendedDetailType int
type DomainEventType int
type DomainGetJobStatsFlags uint
type DomainGuestInfoTypes int
type DomainJobOperationType int
type DomainJobType int
type DomainMemoryStatTags int
type DomainMigrateFlags uint
type DomainModificationImpact int
type DomainNostateReason int
type DomainPausedReason int
type DomainQemuAgentCommandTimeout int
type DomainRebootFlagValues uint
type DomainRunningReason int
type DomainShutdownFlags uint
type DomainShutdownReason int
type DomainShutoffReason int
type DomainSnapshotCreateFlags uint
type DomainState int
type DomainStatsTypes int
type DomainUndefineFlagsValues int
type DomainVcpuFlags uint
type DomainXMLFlags uint
type DomainAuthorizedSSHKeysFlags uint
type DomainBackupBeginFlags uint
type DomainBlockJobInfoFlags uint
type DomainFDAssociateFlags uint
type DomainSetTimeFlags uint
type DomainSetUserPasswordFlags uint
type ErrorDomain int
type ErrorLevel int
type ErrorNumber int
type StreamFlags uint
type VcpuState int

const (
	// ConnectCredentialType
	CRED_AUTHNAME   ConnectCredentialType = 2
	CRED_PASSPHRASE ConnectCredentialType = 5
	// ConnectDomainEventAgentLifecycleReason
	CONNECT_DOMAIN_EVENT_AGENT_LIFECYCLE_REASON_CHANNEL ConnectDomainEventAgentLifecycleReason = 2
	// ConnectDomainEventAgentLifecycleState
	CONNECT_DOMAIN_EVENT_AGENT_LIFECYCLE_STATE_CONNECTED    ConnectDomainEventAgentLifecycleState = 1
	CONNECT_DOMAIN_EVENT_AGENT_LIFECYCLE_STATE_DISCONNECTED ConnectDomainEventAgentLifecycleState = 2
	// ConnectDomainEventBlockJobStatus
	DOMAIN_BLOCK_JOB_CANCELED  ConnectDomainEventBlockJobStatus = 2
	DOMAIN_BLOCK_JOB_COMPLETED ConnectDomainEventBlockJobStatus = 0
	DOMAIN_BLOCK_JOB_FAILED    ConnectDomainEventBlockJobStatus = 1
	DOMAIN_BLOCK_JOB_READY     ConnectDomainEventBlockJobStatus = 3
	// ConnectGetAllDomainStatsFlags
	CONNECT_GET_ALL_DOMAINS_STATS_NOWAIT  ConnectGetAllDomainStatsFlags = 536870912
	CONNECT_GET_ALL_DOMAINS_STATS_PAUSED  ConnectGetAllDomainStatsFlags = 32
	CONNECT_GET_ALL_DOMAINS_STATS_RUNNING ConnectGetAllDomainStatsFlags = 16
	// ConnectListAllDomainsFlags
	CONNECT_LIST_DOMAINS_ACTIVE   ConnectListAllDomainsFlags = 1
	CONNECT_LIST_DOMAINS_INACTIVE ConnectListAllDomainsFlags = 2
	// DomainBlockCommitFlags
	DOMAIN_BLOCK_COMMIT_ACTIVE DomainBlockCommitFlags = 4
	// DomainBlockJobAbortFlags
	DOMAIN_BLOCK_JOB_ABORT_PIVOT DomainBlockJobAbortFlags = 2
	// DomainBlockJobType
	DOMAIN_BLOCK_JOB_TYPE_ACTIVE_COMMIT DomainBlockJobType = 4
	DOMAIN_BLOCK_JOB_TYPE_COPY          DomainBlockJobType = 2
	DOMAIN_BLOCK_JOB_TYPE_UNKNOWN       DomainBlockJobType = 0
	// DomainBlockResizeFlags
	DOMAIN_BLOCK_RESIZE_BYTES    DomainBlockResizeFlags = 1
	DOMAIN_BLOCK_RESIZE_CAPACITY DomainBlockResizeFlags = 2
	// DomainCheckpointCreateFlags
	DOMAIN_CHECKPOINT_CREATE_REDEFINE          DomainCheckpointCreateFlags = 1
	DOMAIN_CHECKPOINT_CREATE_REDEFINE_VALIDATE DomainCheckpointCreateFlags = 4
	// DomainCoreDumpFlags
	DUMP_BYPASS_CACHE DomainCoreDumpFlags = 4
	DUMP_MEMORY_ONLY  DomainCoreDumpFlags = 16
	// DomainCoreDumpFormat
	DOMAIN_CORE_DUMP_FORMAT_RAW DomainCoreDumpFormat = 0
	// DomainCrashedReason
	DOMAIN_CRASHED_PANICKED DomainCrashedReason = 1
	DOMAIN_CRASHED_UNKNOWN  DomainCrashedReason = 0
	// DomainCreateFlags
	DOMAIN_NONE         DomainCreateFlags = 0
	DOMAIN_START_PAUSED DomainCreateFlags = 1
	// DomainDestroyFlags
	DOMAIN_DESTROY_GRACEFUL DomainDestroyFlags = 1
	// DomainDeviceModifyFlags
	DOMAIN_DEVICE_MODIFY_CONFIG DomainDeviceModifyFlags = 2
	DOMAIN_DEVICE_MODIFY_LIVE   DomainDeviceModifyFlags = 1
	// DomainDirtyRateCalcFlags
	DOMAIN_DIRTYRATE_MODE_PAGE_SAMPLING DomainDirtyRateCalcFlags = 0
	// DomainDirtyRateStatus
	DOMAIN_DIRTYRATE_MEASURED  DomainDirtyRateStatus = 2
	DOMAIN_DIRTYRATE_MEASURING DomainDirtyRateStatus = 1
	DOMAIN_DIRTYRATE_UNSTARTED DomainDirtyRateStatus = 0
	// DomainDiskErrorCode
	DOMAIN_DISK_ERROR_NONE     DomainDiskErrorCode = 0
	DOMAIN_DISK_ERROR_NO_SPACE DomainDiskErrorCode = 2
	DOMAIN_DISK_ERROR_UNSPEC   DomainDiskErrorCode = 1
	// DomainEventCrashedDetailType
	DOMAIN_EVENT_CRASHED_CRASHLOADED DomainEventCrashedDetailType = 1
	DOMAIN_EVENT_CRASHED_PANICKED    DomainEventCrashedDetailType = 0
	// DomainEventDefinedDetailType
	DOMAIN_EVENT_DEFINED_ADDED DomainEventDefinedDetailType = 0
	// DomainEventResumedDetailType
	DOMAIN_EVENT_RESUMED_MIGRATED DomainEventResumedDetailType = 1
	DOMAIN_EVENT_RESUMED_UNPAUSED DomainEventResumedDetailType = 0
	// DomainEventStartedDetailType
	DOMAIN_EVENT_STARTED_BOOTED   DomainEventStartedDetailType = 0
	DOMAIN_EVENT_STARTED_MIGRATED DomainEventStartedDetailType = 1
	// DomainEventStoppedDetailType
	DOMAIN_EVENT_STOPPED_MIGRATED DomainEventStoppedDetailType = 3
	DOMAIN_EVENT_STOPPED_SHUTDOWN DomainEventStoppedDetailType = 0
	// DomainEventSuspendedDetailType
	DOMAIN_EVENT_SUSPENDED_PAUSED DomainEventSuspendedDetailType = 0
	// DomainEventType
	DOMAIN_EVENT_CRASHED   DomainEventType = 8
	DOMAIN_EVENT_DEFINED   DomainEventType = 0
	DOMAIN_EVENT_RESUMED   DomainEventType = 4
	DOMAIN_EVENT_SHUTDOWN  DomainEventType = 6
	DOMAIN_EVENT_STARTED   DomainEventType = 2
	DOMAIN_EVENT_STOPPED   DomainEventType = 5
	DOMAIN_EVENT_SUSPENDED DomainEventType = 3
	DOMAIN_EVENT_UNDEFINED DomainEventType = 1
	// DomainGetJobStatsFlags
	DOMAIN_JOB_STATS_COMPLETED      DomainGetJobStatsFlags = 1
	DOMAIN_JOB_STATS_KEEP_COMPLETED DomainGetJobStatsFlags = 2
	// DomainGuestInfoTypes
	DOMAIN_GUEST_INFO_FILESYSTEM DomainGuestInfoTypes = 16
	DOMAIN_GUEST_INFO_HOSTNAME   DomainGuestInfoTypes = 8
	DOMAIN_GUEST_INFO_INTERFACES DomainGuestInfoTypes = 64
	DOMAIN_GUEST_INFO_LOAD       DomainGuestInfoTypes = 128
	DOMAIN_GUEST_INFO_OS         DomainGuestInfoTypes = 2
	DOMAIN_GUEST_INFO_TIMEZONE   DomainGuestInfoTypes = 4
	DOMAIN_GUEST_INFO_USERS      DomainGuestInfoTypes = 1
	// DomainJobOperationType
	DOMAIN_JOB_OPERATION_BACKUP        DomainJobOperationType = 9
	DOMAIN_JOB_OPERATION_MIGRATION_IN  DomainJobOperationType = 4
	DOMAIN_JOB_OPERATION_MIGRATION_OUT DomainJobOperationType = 5
	DOMAIN_JOB_OPERATION_UNKNOWN       DomainJobOperationType = 0
	// DomainJobType
	DOMAIN_JOB_BOUNDED   DomainJobType = 1
	DOMAIN_JOB_CANCELLED DomainJobType = 5
	DOMAIN_JOB_COMPLETED DomainJobType = 3
	DOMAIN_JOB_FAILED    DomainJobType = 4
	DOMAIN_JOB_NONE      DomainJobType = 0
	DOMAIN_JOB_UNBOUNDED DomainJobType = 2
	// DomainMemoryStatTags
	DOMAIN_MEMORY_STAT_ACTUAL_BALLOON DomainMemoryStatTags = 6
	DOMAIN_MEMORY_STAT_AVAILABLE      DomainMemoryStatTags = 5
	DOMAIN_MEMORY_STAT_DISK_CACHES    DomainMemoryStatTags = 10
	DOMAIN_MEMORY_STAT_MAJOR_FAULT    DomainMemoryStatTags = 2
	DOMAIN_MEMORY_STAT_MINOR_FAULT    DomainMemoryStatTags = 3
	DOMAIN_MEMORY_STAT_NR             DomainMemoryStatTags = 13
	DOMAIN_MEMORY_STAT_RSS            DomainMemoryStatTags = 7
	DOMAIN_MEMORY_STAT_SWAP_IN        DomainMemoryStatTags = 0
	DOMAIN_MEMORY_STAT_SWAP_OUT       DomainMemoryStatTags = 1
	DOMAIN_MEMORY_STAT_UNUSED         DomainMemoryStatTags = 4
	DOMAIN_MEMORY_STAT_USABLE         DomainMemoryStatTags = 8
	// DomainMigrateFlags
	MIGRATE_AUTO_CONVERGE  DomainMigrateFlags = 8192
	MIGRATE_COMPRESSED     DomainMigrateFlags = 2048
	MIGRATE_LIVE           DomainMigrateFlags = 1
	MIGRATE_NON_SHARED_INC DomainMigrateFlags = 128
	MIGRATE_PARALLEL       DomainMigrateFlags = 131072
	MIGRATE_PAUSED         DomainMigrateFlags = 32
	MIGRATE_PEER2PEER      DomainMigrateFlags = 2
	MIGRATE_PERSIST_DEST   DomainMigrateFlags = 8
	MIGRATE_POSTCOPY       DomainMigrateFlags = 32768
	MIGRATE_UNSAFE         DomainMigrateFlags = 512
	// DomainModificationImpact
	DOMAIN_AFFECT_CONFIG  DomainModificationImpact = 2
	DOMAIN_AFFECT_CURRENT DomainModificationImpact = 0
	DOMAIN_AFFECT_LIVE    DomainModificationImpact = 1
	// DomainNostateReason
	DOMAIN_NOSTATE_UNKNOWN DomainNostateReason = 0
	// DomainPausedReason
	DOMAIN_PAUSED_CRASHED         DomainPausedReason = 10
	DOMAIN_PAUSED_DUMP            DomainPausedReason = 4
	DOMAIN_PAUSED_FROM_SNAPSHOT   DomainPausedReason = 7
	DOMAIN_PAUSED_IOERROR         DomainPausedReason = 5
	DOMAIN_PAUSED_MIGRATION       DomainPausedReason = 2
	DOMAIN_PAUSED_POSTCOPY        DomainPausedReason = 12
	DOMAIN_PAUSED_POSTCOPY_FAILED DomainPausedReason = 13
	DOMAIN_PAUSED_SAVE            DomainPausedReason = 3
	DOMAIN_PAUSED_SHUTTING_DOWN   DomainPausedReason = 8
	DOMAIN_PAUSED_SNAPSHOT        DomainPausedReason = 9
	DOMAIN_PAUSED_STARTING_UP     DomainPausedReason = 11
	DOMAIN_PAUSED_UNKNOWN         DomainPausedReason = 0
	DOMAIN_PAUSED_USER            DomainPausedReason = 1
	DOMAIN_PAUSED_WATCHDOG        DomainPausedReason = 6
	// DomainQemuAgentCommandTimeout
	DOMAIN_QEMU_AGENT_COMMAND_DEFAULT DomainQemuAgentCommandTimeout = -1
	// DomainRebootFlagValues
	DOMAIN_REBOOT_ACPI_POWER_BTN DomainRebootFlagValues = 1
	DOMAIN_REBOOT_GUEST_AGENT    DomainRebootFlagValues = 2
	// DomainRunningReason
	DOMAIN_RUNNING_UNKNOWN DomainRunningReason = 0
	// DomainShutdownFlags
	DOMAIN_SHUTDOWN_DEFAULT DomainShutdownFlags = 0
	// DomainShutdownReason
	DOMAIN_SHUTDOWN_UNKNOWN DomainShutdownReason = 0
	DOMAIN_SHUTDOWN_USER    DomainShutdownReason = 1
	// DomainShutoffReason
	DOMAIN_SHUTOFF_CRASHED       DomainShutoffReason = 3
	DOMAIN_SHUTOFF_DESTROYED     DomainShutoffReason = 2
	DOMAIN_SHUTOFF_FAILED        DomainShutoffReason = 6
	DOMAIN_SHUTOFF_FROM_SNAPSHOT DomainShutoffReason = 7
	DOMAIN_SHUTOFF_MIGRATED      DomainShutoffReason = 4
	DOMAIN_SHUTOFF_SAVED         DomainShutoffReason = 5
	DOMAIN_SHUTOFF_SHUTDOWN      DomainShutoffReason = 1
	DOMAIN_SHUTOFF_UNKNOWN       DomainShutoffReason = 0
	// DomainSnapshotCreateFlags
	DOMAIN_SNAPSHOT_CREATE_ATOMIC      DomainSnapshotCreateFlags = 128
	DOMAIN_SNAPSHOT_CREATE_DISK_ONLY   DomainSnapshotCreateFlags = 16
	DOMAIN_SNAPSHOT_CREATE_NO_METADATA DomainSnapshotCreateFlags = 4
	// DomainState
	DOMAIN_BLOCKED     DomainState = 2
	DOMAIN_CRASHED     DomainState = 6
	DOMAIN_NOSTATE     DomainState = 0
	DOMAIN_PAUSED      DomainState = 3
	DOMAIN_PMSUSPENDED DomainState = 7
	DOMAIN_RUNNING     DomainState = 1
	DOMAIN_SHUTDOWN    DomainState = 4
	DOMAIN_SHUTOFF     DomainState = 5
	// DomainStatsTypes
	DOMAIN_STATS_BALLOON   DomainStatsTypes = 4
	DOMAIN_STATS_BLOCK     DomainStatsTypes = 32
	DOMAIN_STATS_CPU_TOTAL DomainStatsTypes = 2
	DOMAIN_STATS_DIRTYRATE DomainStatsTypes = 512
	DOMAIN_STATS_INTERFACE DomainStatsTypes = 16
	DOMAIN_STATS_STATE     DomainStatsTypes = 1
	DOMAIN_STATS_VCPU      DomainStatsTypes = 8
	// DomainUndefineFlagsValues
	DOMAIN_UNDEFINE_CHECKPOINTS_METADATA DomainUndefineFlagsValues = 16
	DOMAIN_UNDEFINE_KEEP_NVRAM           DomainUndefineFlagsValues = 8
	// DomainVcpuFlags
	DOMAIN_VCPU_CONFIG DomainVcpuFlags = 2
	DOMAIN_VCPU_LIVE   DomainVcpuFlags = 1
	// DomainXMLFlags
	DOMAIN_XML_INACTIVE   DomainXMLFlags = 2
	DOMAIN_XML_MIGRATABLE DomainXMLFlags = 8
	// ErrorLevel
	ERR_ERROR ErrorLevel = 2
	// ErrorNumber
	ERR_AGENT_COMMAND_FAILED      ErrorNumber = 113
	ERR_AGENT_COMMAND_TIMEOUT     ErrorNumber = 112
	ERR_AGENT_UNRESPONSIVE        ErrorNumber = 86
	ERR_ARGUMENT_UNSUPPORTED      ErrorNumber = 74
	ERR_AUTH_CANCELLED            ErrorNumber = 79
	ERR_AUTH_FAILED               ErrorNumber = 45
	ERR_CHECKPOINT_INCONSISTENT   ErrorNumber = 109
	ERR_INTERNAL_ERROR            ErrorNumber = 1
	ERR_INVALID_CONN              ErrorNumber = 6
	ERR_INVALID_DOMAIN_CHECKPOINT ErrorNumber = 102
	ERR_NO_DOMAIN                 ErrorNumber = 42
	ERR_NO_DOMAIN_CHECKPOINT      ErrorNumber = 103
	ERR_NO_MEMORY                 ErrorNumber = 2
	ERR_NO_SUPPORT                ErrorNumber = 3
	ERR_OK                        ErrorNumber = 0
	ERR_OPERATION_INVALID         ErrorNumber = 55
	ERR_OPERATION_UNSUPPORTED     ErrorNumber = 84
	ERR_RPC                       ErrorNumber = 39
	ERR_SYSTEM_ERROR              ErrorNumber = 38
)

type DomainBlockInfo struct {
	Capacity   uint64
	Allocation uint64
	Physical   uint64
}

type DomainBlockJobInfo struct {
	Type      DomainBlockJobType
	Bandwidth uint64
	Cur       uint64
	End       uint64
}

type DomainDiskError struct {
	Disk  string
	Error DomainDiskErrorCode
}

type DomainEventAgentLifecycle struct {
	State  ConnectDomainEventAgentLifecycleState
	Reason ConnectDomainEventAgentLifecycleReason
}

type DomainEventBlockJob struct {
	Disk   string
	Type   DomainBlockJobType
	Status ConnectDomainEventBlockJobStatus
}

type DomainEventDeviceAdded struct {
	DevAlias string
}

type DomainEventDeviceRemoved struct {
	DevAlias string
}

type DomainEventJobCompleted struct {
	Info DomainJobInfo
}

type DomainEventLifecycle struct {
	Event DomainEventType
	// TODO: we can make Detail typesafe somehow ?
	Detail int
}

type DomainEventMemoryDeviceSizeChange struct {
	Alias string
	Size  uint64
	Flags uint
}

type DomainEventMigrationIteration struct {
	Iteration int
}

type DomainGuestInfo struct {
	Users       []DomainGuestInfoUser
	OS          *DomainGuestInfoOS
	TimeZone    *DomainGuestInfoTimeZone
	HostnameSet bool
	Hostname    string
	FileSystems []DomainGuestInfoFileSystem
	Disks       []DomainGuestInfoDisk
	Interfaces  []DomainGuestInfoInterface
	Load        *DomainGuestInfoLoad
}

type DomainGuestInfoDisk struct {
	NameSet       bool
	Name          string
	PartitionSet  bool
	Partition     bool
	AliasSet      bool
	Alias         string
	GuestAliasSet bool
	GuestAlias    string
	Dependencies  []DomainGuestInfoDiskDependency
	SerialSet     bool
	Serial        string
	GuestBusSet   bool
	GuestBus      string
}

type DomainGuestInfoDiskDependency struct {
	NameSet bool
	Name    string
}

type DomainGuestInfoFileSystem struct {
	MountPointSet bool
	MountPoint    string
	NameSet       bool
	Name          string
	FSTypeSet     bool
	FSType        string
	TotalBytesSet bool
	TotalBytes    uint64
	UsedBytesSet  bool
	UsedBytes     uint64
	Disks         []DomainGuestInfoFileSystemDisk
}

type DomainGuestInfoFileSystemDisk struct {
	AliasSet  bool
	Alias     string
	SerialSet bool
	Serial    string
	DeviceSet bool
	Device    string
}

type DomainGuestInfoIPAddress struct {
	TypeSet   bool
	Type      string
	AddrSet   bool
	Addr      string
	PrefixSet bool
	Prefix    uint
}

type DomainGuestInfoInterface struct {
	NameSet   bool
	Name      string
	HwaddrSet bool
	Hwaddr    string
	Addrs     []DomainGuestInfoIPAddress
}

type DomainGuestInfoLoad struct {
	Load1MSet  bool
	Load1M     float64
	Load5MSet  bool
	Load5M     float64
	Load15MSet bool
	Load15M    float64
}

type DomainGuestInfoOS struct {
	IDSet            bool
	ID               string
	NameSet          bool
	Name             string
	PrettyNameSet    bool
	PrettyName       string
	VersionSet       bool
	Version          string
	VersionIDSet     bool
	VersionID        string
	KernelReleaseSet bool
	KernelRelease    string
	KernelVersionSet bool
	KernelVersion    string
	MachineSet       bool
	Machine          string
	VariantSet       bool
	Variant          string
	VariantIDSet     bool
	VariantID        string
}

type DomainGuestInfoTimeZone struct {
	NameSet   bool
	Name      string
	OffsetSet bool
	Offset    int
}

type DomainGuestInfoUser struct {
	NameSet      bool
	Name         string
	DomainSet    bool
	Domain       string
	LoginTimeSet bool
	LoginTime    uint64
}

type DomainJobInfo struct {
	Type                      DomainJobType
	TimeElapsedSet            bool
	TimeElapsed               uint64
	TimeElapsedNetSet         bool
	TimeElapsedNet            uint64
	TimeRemainingSet          bool
	TimeRemaining             uint64
	DowntimeSet               bool
	Downtime                  uint64
	DowntimeNetSet            bool
	DowntimeNet               uint64
	SetupTimeSet              bool
	SetupTime                 uint64
	DataTotalSet              bool
	DataTotal                 uint64
	DataProcessedSet          bool
	DataProcessed             uint64
	DataRemainingSet          bool
	DataRemaining             uint64
	MemTotalSet               bool
	MemTotal                  uint64
	MemProcessedSet           bool
	MemProcessed              uint64
	MemRemainingSet           bool
	MemRemaining              uint64
	MemConstantSet            bool
	MemConstant               uint64
	MemNormalSet              bool
	MemNormal                 uint64
	MemNormalBytesSet         bool
	MemNormalBytes            uint64
	MemBpsSet                 bool
	MemBps                    uint64
	MemDirtyRateSet           bool
	MemDirtyRate              uint64
	MemPageSizeSet            bool
	MemPageSize               uint64
	MemIterationSet           bool
	MemIteration              uint64
	DiskTotalSet              bool
	DiskTotal                 uint64
	DiskProcessedSet          bool
	DiskProcessed             uint64
	DiskRemainingSet          bool
	DiskRemaining             uint64
	DiskBpsSet                bool
	DiskBps                   uint64
	CompressionCacheSet       bool
	CompressionCache          uint64
	CompressionBytesSet       bool
	CompressionBytes          uint64
	CompressionPagesSet       bool
	CompressionPages          uint64
	CompressionCacheMissesSet bool
	CompressionCacheMisses    uint64
	CompressionOverflowSet    bool
	CompressionOverflow       uint64
	AutoConvergeThrottleSet   bool
	AutoConvergeThrottle      int
	OperationSet              bool
	Operation                 DomainJobOperationType
	MemPostcopyReqsSet        bool
	MemPostcopyReqs           uint64
	JobSuccessSet             bool
	JobSuccess                bool
	DiskTempUsedSet           bool
	DiskTempUsed              uint64
	DiskTempTotalSet          bool
	DiskTempTotal             uint64
	ErrorMessageSet           bool
	ErrorMessage              string
	VFIODataTransferredSet    bool
	VFIODataTransferred       uint64
}

type DomainLaunchSecurityParameters struct {
	SEVMeasurementSet bool
	SEVMeasurement    string
	SEVAPIMajorSet    bool
	SEVAPIMajor       uint
	SEVAPIMinorSet    bool
	SEVAPIMinor       uint
	SEVBuildIDSet     bool
	SEVBuildID        uint
	SEVPolicySet      bool
	SEVPolicy         uint
	SEVSNPPolicySet   bool
	SEVSNPPolicy      uint64
}

type DomainLaunchSecurityStateParameters struct {
	SEVSecretSet           bool
	SEVSecret              string
	SEVSecretHeaderSet     bool
	SEVSecretHeader        string
	SEVSecretSetAddressSet bool
	SEVSecretSetAddress    uint64
}

type DomainMemoryStat struct {
	Tag int32
	Val uint64
}

type DomainMigrateParameters struct {
	URISet                       bool
	URI                          string
	DestNameSet                  bool
	DestName                     string
	DestXMLSet                   bool
	DestXML                      string
	PersistXMLSet                bool
	PersistXML                   string
	BandwidthSet                 bool
	Bandwidth                    uint64
	GraphicsURISet               bool
	GraphicsURI                  string
	ListenAddressSet             bool
	ListenAddress                string
	MigrateDisksSet              bool
	MigrateDisks                 []string
	DisksPortSet                 bool
	DisksPort                    int
	CompressionSet               bool
	Compression                  string
	CompressionMTLevelSet        bool
	CompressionMTLevel           int
	CompressionMTThreadsSet      bool
	CompressionMTThreads         int
	CompressionMTDThreadsSet     bool
	CompressionMTDThreads        int
	CompressionXBZRLECacheSet    bool
	CompressionXBZRLECache       uint64
	AutoConvergeInitialSet       bool
	AutoConvergeInitial          int
	AutoConvergeIncrementSet     bool
	AutoConvergeIncrement        int
	ParallelConnectionsSet       bool
	ParallelConnections          int
	TLSDestinationSet            bool
	TLSDestination               string
	DisksURISet                  bool
	DisksURI                     string
	CompressionZlibLevelSet      bool
	CompressionZlibLevel         int
	CompressionZstdLevelSet      bool
	CompressionZstdLevel         int
	MigrateDisksDetectZeroesSet  bool
	MigrateDisksDetectZeroes     bool // Deprecated: wrong type & unused. Delete in v2.nnn
	MigrateDisksDetectZeroesList []string
	BandwidthAvailSwitchoverSet  bool
	BandwidthAvailSwitchover     uint64
	MigrateDisksTargetZeroSet    bool
	MigrateDisksTargetZero       []string
}

type DomainStats struct {
	State     *DomainStatsState
	Cpu       *DomainStatsCPU
	Balloon   *DomainStatsBalloon
	Vcpu      []DomainStatsVcpu
	Net       []DomainStatsNet
	Block     []DomainStatsBlock
	Perf      *DomainStatsPerf
	Memory    *DomainStatsMemory
	DirtyRate *DomainStatsDirtyRate
	IOThread  []DomainStatsIOThread
}

type DomainStatsBalloon struct {
	CurrentSet        bool
	Current           uint64
	MaximumSet        bool
	Maximum           uint64
	SwapInSet         bool
	SwapIn            uint64
	SwapOutSet        bool
	SwapOut           uint64
	MajorFaultSet     bool
	MajorFault        uint64
	MinorFaultSet     bool
	MinorFault        uint64
	UnusedSet         bool
	Unused            uint64
	AvailableSet      bool
	Available         uint64
	RssSet            bool
	Rss               uint64
	UsableSet         bool
	Usable            uint64
	LastUpdateSet     bool
	LastUpdate        uint64
	DiskCachesSet     bool
	DiskCaches        uint64
	HugetlbPgAllocSet bool
	HugetlbPgAlloc    uint64
	HugetlbPgFailSet  bool
	HugetlbPgFail     uint64
}

type DomainStatsBlock struct {
	NameSet           bool
	Name              string
	BackingIndexSet   bool
	BackingIndex      uint
	PathSet           bool
	Path              string
	RdReqsSet         bool
	RdReqs            uint64
	RdBytesSet        bool
	RdBytes           uint64
	RdTimesSet        bool
	RdTimes           uint64
	WrReqsSet         bool
	WrReqs            uint64
	WrBytesSet        bool
	WrBytes           uint64
	WrTimesSet        bool
	WrTimes           uint64
	FlReqsSet         bool
	FlReqs            uint64
	FlTimesSet        bool
	FlTimes           uint64
	ErrorsSet         bool
	Errors            uint64
	AllocationSet     bool
	Allocation        uint64
	CapacitySet       bool
	Capacity          uint64
	PhysicalSet       bool
	Physical          uint64
	ThresholdSet      bool
	Threshold         uint64
	Limits            DomainStatsBlockLimits
	TimedStats        []DomainStatsBlockTimedStats
	LatencyHistograms DomainStatsBlockLatencyHistograms
}

type DomainStatsBlockLatencyHistogram struct {
	Bins []DomainStatsBlockLatencyHistogramBin
}

type DomainStatsBlockLatencyHistogramBin struct {
	Start    uint64
	StartSet bool
	Value    uint64
	ValueSet bool
}

type DomainStatsBlockLatencyHistograms struct {
	Read       *DomainStatsBlockLatencyHistogram
	Write      *DomainStatsBlockLatencyHistogram
	ZoneAppend *DomainStatsBlockLatencyHistogram
	Flush      *DomainStatsBlockLatencyHistogram
}

type DomainStatsBlockLimits struct {
	RequestAlignment          uint64
	RequestAlignmentSet       bool
	DiscardMax                uint64
	DiscardMaxSet             bool
	DiscardAlignment          uint64
	DiscardAlignmentSet       bool
	WriteZeroesMax            uint64
	WriteZeroesMaxSet         bool
	WriteZeroesAlignment      uint64
	WriteZeroesAlignmentSet   bool
	TransferOptimal           uint64
	TransferOptimalSet        bool
	TransferMax               uint64
	TransferMaxSet            bool
	TransferHwMax             uint64
	TransferHwMaxSet          bool
	IovMax                    uint64
	IovMaxSet                 bool
	IovHwMax                  uint64
	IovHwMaxSet               bool
	MemoryAlignmentMinimal    uint64
	MemoryAlignmentMinimalSet bool
	MemoryAlignmentOptimal    uint64
	MemoryAlignmentOptimalSet bool
}

type DomainStatsBlockTimedStats struct {
	IntervalLength             uint64
	IntervalLengthSet          bool
	RdLatencyMin               uint64
	RdLatencyMinSet            bool
	RdLatencyMax               uint64
	RdLatencyMaxSet            bool
	RdLatencyAvg               uint64
	RdLatencyAvgSet            bool
	WrLatencyMin               uint64
	WrLatencyMinSet            bool
	WrLatencyMax               uint64
	WrLatencyMaxSet            bool
	WrLatencyAvg               uint64
	WrLatencyAvgSet            bool
	ZoneAppendLatencyMin       uint64
	ZoneAppendLatencyMinSet    bool
	ZoneAppendLatencyMax       uint64
	ZoneAppendLatencyMaxSet    bool
	ZoneAppendLatencyAvg       uint64
	ZoneAppendLatencyAvgSet    bool
	FlushLatencyMin            uint64
	FlushLatencyMinSet         bool
	FlushLatencyMax            uint64
	FlushLatencyMaxSet         bool
	FlushLatencyAvg            uint64
	FlushLatencyAvgSet         bool
	RdQueueDepthAvg            float64
	RdQueueDepthAvgSet         bool
	WrQueueDepthAvg            float64
	WrQueueDepthAvgSet         bool
	ZoneAppendQueueDepthAvg    float64
	ZoneAppendQueueDepthAvgSet bool
}

type DomainStatsCPU struct {
	TimeSet                bool
	Time                   uint64
	UserSet                bool
	User                   uint64
	SystemSet              bool
	System                 uint64
	HaltPollSuccessTimeSet bool
	HaltPollSuccessTime    uint64
	HaltPollFailTimeSet    bool
	HaltPollFailTime       uint64
	CacheMonitors          []DomainStatsCPUCacheMonitor
}

type DomainStatsCPUCacheMonitor struct {
	NameSet  bool
	Name     string
	VcpusSet bool
	Vcpus    string
	Banks    []DomainStatsCPUCacheMonitorBank
}

type DomainStatsCPUCacheMonitorBank struct {
	IDSet    bool
	ID       uint
	BytesSet bool
	Bytes    uint64
}

type DomainStatsDirtyRate struct {
	CalcStatusSet         bool
	CalcStatus            int
	CalcStartTimeSet      bool
	CalcStartTime         int64
	CalcPeriodSet         bool
	CalcPeriod            int
	MegabytesPerSecondSet bool
	MegabytesPerSecond    int64
	CalcModeSet           bool
	CalcMode              string
	VCPUS                 []DomainStatsDirtyRateVCPU
}

type DomainStatsDirtyRateVCPU struct {
	MegabytesPerSecondSet bool
	MegabytesPerSecond    int64
}

type DomainStatsIOThread struct {
	PollMaxNSSet  bool
	PollMaxNS     uint64
	PollGrowSet   bool
	PollGrow      uint
	PollGrow64    uint64
	PollShrinkSet bool
	PollShrink    uint
	PollShrink64  uint64
}

type DomainStatsMemory struct {
	BandwidthMonitor []DomainStatsMemoryBandwidthMonitor
}

type DomainStatsMemoryBandwidthMonitor struct {
	NameSet  bool
	Name     string
	VCPUsSet bool
	VCPUs    string
	Nodes    []DomainStatsMemoryBandwidthMonitorNode
}

type DomainStatsMemoryBandwidthMonitorNode struct {
	IDSet         bool
	ID            uint
	BytesLocalSet bool
	BytesLocal    uint64
	BytesTotalSet bool
	BytesTotal    uint64
}

type DomainStatsNet struct {
	NameSet    bool
	Name       string
	RxBytesSet bool
	RxBytes    uint64
	RxPktsSet  bool
	RxPkts     uint64
	RxErrsSet  bool
	RxErrs     uint64
	RxDropSet  bool
	RxDrop     uint64
	TxBytesSet bool
	TxBytes    uint64
	TxPktsSet  bool
	TxPkts     uint64
	TxErrsSet  bool
	TxErrs     uint64
	TxDropSet  bool
	TxDrop     uint64
}

type DomainStatsPerf struct {
	CmtSet                   bool
	Cmt                      uint64
	MbmtSet                  bool
	Mbmt                     uint64
	MbmlSet                  bool
	Mbml                     uint64
	CacheMissesSet           bool
	CacheMisses              uint64
	CacheReferencesSet       bool
	CacheReferences          uint64
	InstructionsSet          bool
	Instructions             uint64
	CpuCyclesSet             bool
	CpuCycles                uint64
	BranchInstructionsSet    bool
	BranchInstructions       uint64
	BranchMissesSet          bool
	BranchMisses             uint64
	BusCyclesSet             bool
	BusCycles                uint64
	StalledCyclesFrontendSet bool
	StalledCyclesFrontend    uint64
	StalledCyclesBackendSet  bool
	StalledCyclesBackend     uint64
	RefCpuCyclesSet          bool
	RefCpuCycles             uint64
	CpuClockSet              bool
	CpuClock                 uint64
	TaskClockSet             bool
	TaskClock                uint64
	PageFaultsSet            bool
	PageFaults               uint64
	ContextSwitchesSet       bool
	ContextSwitches          uint64
	CpuMigrationsSet         bool
	CpuMigrations            uint64
	PageFaultsMinSet         bool
	PageFaultsMin            uint64
	PageFaultsMajSet         bool
	PageFaultsMaj            uint64
	AlignmentFaultsSet       bool
	AlignmentFaults          uint64
	EmulationFaultsSet       bool
	EmulationFaults          uint64
}

type DomainStatsState struct {
	StateSet  bool
	State     DomainState
	ReasonSet bool
	Reason    int
}

type DomainStatsVcpu struct {
	StateSet  bool
	State     VcpuState
	TimeSet   bool
	Time      uint64
	WaitSet   bool
	Wait      uint64
	HaltedSet bool
	Halted    bool
	DelaySet  bool
	Delay     uint64
}

type Error struct {
	Code    ErrorNumber
	Domain  ErrorDomain
	Message string
	Level   ErrorLevel
}

type DomainSnapshot struct{}

func (d *DomainSnapshot) Free() error { return nil }

type DomainCheckpoint struct{}

func (d *DomainCheckpoint) Free() error { return nil }

func (err ErrorNumber) Error() string {
	return fmt.Sprintf("virErrCode(%d)", err)
}

func (e DomainEventLifecycle) String() string {
	return fmt.Sprintf("Domain event=%d detail=%d", e.Event, e.Detail)
}

func (err Error) Error() string {
	return fmt.Sprintf("virError(Code=%d, Domain=%d, Message='%s')", err.Code, err.Domain, err.Message)
}

func (err Error) Is(target error) bool {
	other, ok := target.(Error)
	return ok && err.Code == other.Code && err.Message == other.Message
}
