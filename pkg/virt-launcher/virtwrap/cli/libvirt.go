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

package cli

import (
	"io"
	"os"
	"time"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli/lv"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/stats"
)

const ConnectionTimeout = 15 * time.Second
const ConnectionInterval = 500 * time.Millisecond

type Connection interface {
	LookupDomainByName(name string) (VirDomain, error)
	DomainDefineXML(xml string) (VirDomain, error)
	Close() (int, error)
	DomainEventJobCompletedRegister(callback JobCompletedEventCallback) error
	DomainEventLifecycleRegister(callback LifecycleEventCallback) error
	DomainEventRebootRegister(callback RebootEventCallback) error
	DomainEventDeviceAddedRegister(callback DeviceAddedEventCallback) error
	DomainEventDeviceRemovedRegister(callback DeviceRemovedEventCallback) error
	DomainEventMigrationIterationRegister(callback MigrationIterationEventCallback) (int, error)
	AgentEventLifecycleRegister(callback AgentLifecycleEventCallback) error
	VolatileDomainEventDeviceRemovedRegister(domain VirDomain, callback DeviceRemovedEventCallback) (int, error)
	VolatileDomainEventBlockJobRegister(callback BlockJobEventCallback) (int, error)
	DomainEventMemoryDeviceSizeChangeRegister(callback MemoryDeviceSizeChangeEventCallback) error
	DomainEventDeregister(registrationID int) error
	ListAllDomains(flags lv.ConnectListAllDomainsFlags) ([]VirDomain, error)
	NewStream(flags lv.StreamFlags) (Stream, error)
	SetReconnectChan(reconnect chan bool)
	QemuAgentCommand(command string, domainName string) (string, error)
	GetAllDomainStats(statsTypes lv.DomainStatsTypes, flags lv.ConnectGetAllDomainStatsFlags) ([]lv.DomainStats, error)
	// helper method, not found in libvirt
	// We add this helper to
	// 1. avoid to expose to the client code the libvirt-specific return type, see docs in stats/ subpackage
	// 2. transparently handling the addition of the memory stats, currently (libvirt 4.9) not handled by the bulk stats API
	GetDomainStats(statsTypes lv.DomainStatsTypes, l *stats.DomainJobInfo, flags lv.ConnectGetAllDomainStatsFlags) ([]*stats.DomainStats, error)
	GetDomainDirtyRate(calculationDuration time.Duration, flags lv.DomainDirtyRateCalcFlags) ([]*stats.DomainStatsDirtyRate, error)
	GetQemuVersion() (string, error)
	GetSEVInfo() (*api.SEVNodeParameters, error)
}

type Stream interface {
	io.ReadWriteCloser
}

type VirDomain interface {
	GetState() (lv.DomainState, int, error)
	CreateWithFlags(flags lv.DomainCreateFlags) error
	Suspend() error
	Resume() error
	BlockResize(disk string, size uint64, flags lv.DomainBlockResizeFlags) error
	GetBlockInfo(disk string, flags uint32) (*lv.DomainBlockInfo, error)
	BlockCommit(disk string, base string, top string, bandwidth uint64, flags lv.DomainBlockCommitFlags) error
	BlockJobAbort(disk string, flags lv.DomainBlockJobAbortFlags) error
	GetBlockJobInfo(disk string, flags lv.DomainBlockJobInfoFlags) (*lv.DomainBlockJobInfo, error)
	AttachDeviceFlags(xml string, flags lv.DomainDeviceModifyFlags) error
	UpdateDeviceFlags(xml string, flags lv.DomainDeviceModifyFlags) error
	DetachDeviceFlags(xml string, flags lv.DomainDeviceModifyFlags) error
	DestroyFlags(flags lv.DomainDestroyFlags) error
	ShutdownFlags(flags lv.DomainShutdownFlags) error
	Reboot(flags lv.DomainRebootFlagValues) error
	Reset(flags uint32) error
	UndefineFlags(flags lv.DomainUndefineFlagsValues) error
	GetName() (string, error)
	GetUUIDString() (string, error)
	GetXMLDesc(flags lv.DomainXMLFlags) (string, error)
	MigrateToURI3(string, *lv.DomainMigrateParameters, lv.DomainMigrateFlags) error
	MigrateStartPostCopy(flags uint32) error
	MigrateSetMaxDowntime(downtime uint64, flags uint32) error
	MemoryStats(nrStats uint32, flags uint32) ([]lv.DomainMemoryStat, error)
	GetJobStats(flags lv.DomainGetJobStatsFlags) (*lv.DomainJobInfo, error)
	GetJobInfo() (*lv.DomainJobInfo, error)
	GetGuestInfo(types lv.DomainGuestInfoTypes, flags uint32) (*lv.DomainGuestInfo, error)
	GetDiskErrors(flags uint32) ([]lv.DomainDiskError, error)
	SetTime(secs int64, nsecs uint, flags lv.DomainSetTimeFlags) error
	SetUserPassword(user string, password string, flags lv.DomainSetUserPasswordFlags) error
	AuthorizedSSHKeysSet(user string, keys []string, flags lv.DomainAuthorizedSSHKeysFlags) error
	AbortJob() error
	Free() error
	CoreDumpWithFormat(to string, format lv.DomainCoreDumpFormat, flags lv.DomainCoreDumpFlags) error
	PinVcpuFlags(vcpu uint, cpuMap []bool, flags lv.DomainModificationImpact) error
	PinEmulator(cpumap []bool, flags lv.DomainModificationImpact) error
	SetVcpusFlags(vcpu uint, flags lv.DomainVcpuFlags) error
	GetLaunchSecurityInfo(flags uint32) (*lv.DomainLaunchSecurityParameters, error)
	SetLaunchSecurityState(params *lv.DomainLaunchSecurityStateParameters, flags uint32) error
	FDAssociate(name string, files []os.File, flags lv.DomainFDAssociateFlags) error
	FSFreeze(mounts []string, flags uint32) error
	FSThaw(mounts []string, flags uint32) error
	Screenshot(stream Stream, screen, flags uint32) (string, error)
	BackupBegin(backupXML string, checkpointXML string, flags lv.DomainBackupBeginFlags) error
	CreateCheckpointXML(xmlConfig string, flags lv.DomainCheckpointCreateFlags) (*lv.DomainCheckpoint, error)
	CreateSnapshotXML(xmlConfig string, flags lv.DomainSnapshotCreateFlags) (*lv.DomainSnapshot, error)
}

func IsDown(domState lv.DomainState) bool {
	switch domState {
	case lv.DOMAIN_NOSTATE, lv.DOMAIN_SHUTDOWN, lv.DOMAIN_SHUTOFF, lv.DOMAIN_CRASHED:
		return true

	}
	return false
}

func IsPaused(domState lv.DomainState) bool {
	switch domState {
	case lv.DOMAIN_PAUSED:
		return true

	}
	return false
}
