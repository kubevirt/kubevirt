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

package purego

import (
	"fmt"
	"io"
	"os"

	libvirt "github.com/vladikr/go-libvirt"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli/lv"
)

// Domain is one libvirt domain handle. The RPC identity is the name, UUID, and id
// returned by virtqemud. Free is a no-op because the handle is not a C allocation.
type Domain struct {
	conn *Connection
	dom  libvirt.Domain
}

var _ cli.VirDomain = (*Domain)(nil)

func (d *Domain) GetName() (string, error) {
	if d.dom.Name == "" {
		return "", fmt.Errorf("libvirt domain has no name")
	}
	return d.dom.Name, nil
}

func (d *Domain) GetUUIDString() (string, error) {
	return formatUUID(d.dom.UUID), nil
}

func formatUUID(id [16]byte) string {
	b := id[:]
	return fmt.Sprintf("%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7],
		b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
}

func (d *Domain) Free() error { return nil }

func (d *Domain) GetState() (lv.DomainState, int, error) {
	state, reason, err := d.conn.rpc().State(d.dom)
	if err != nil {
		return lv.DOMAIN_NOSTATE, 0, asLibvirtError(err)
	}
	return lv.DomainState(state), int(reason), nil
}

func (d *Domain) CreateWithFlags(flags lv.DomainCreateFlags) error {
	dom, err := d.conn.rpc().Create(d.dom, uint32(flags))
	if err != nil {
		return asLibvirtError(err)
	}
	d.dom = dom
	return nil
}

func (d *Domain) Suspend() error {
	return asLibvirtError(d.conn.rpc().Suspend(d.dom))
}

func (d *Domain) Resume() error {
	return asLibvirtError(d.conn.rpc().Resume(d.dom))
}

func (d *Domain) ShutdownFlags(flags lv.DomainShutdownFlags) error {
	return asLibvirtError(d.conn.rpc().Shutdown(d.dom, uint32(flags)))
}

func (d *Domain) DestroyFlags(flags lv.DomainDestroyFlags) error {
	return asLibvirtError(d.conn.rpc().Destroy(d.dom, uint32(flags)))
}

func (d *Domain) UndefineFlags(flags lv.DomainUndefineFlagsValues) error {
	return asLibvirtError(d.conn.rpc().Undefine(d.dom, uint32(flags)))
}

func (d *Domain) Reboot(flags lv.DomainRebootFlagValues) error {
	return asLibvirtError(d.conn.rpc().Reboot(d.dom, uint32(flags)))
}

func (d *Domain) Reset(flags uint32) error {
	return asLibvirtError(d.conn.rpc().Reset(d.dom, flags))
}

func (d *Domain) GetXMLDesc(flags lv.DomainXMLFlags) (string, error) {
	xml, err := d.conn.rpc().XML(d.dom, uint32(flags))
	if err != nil {
		return "", asLibvirtError(err)
	}
	return xml, nil
}

func (d *Domain) AttachDeviceFlags(xml string, flags lv.DomainDeviceModifyFlags) error {
	return asLibvirtError(d.conn.rpc().AttachDevice(d.dom, xml, uint32(flags)))
}

func (d *Domain) UpdateDeviceFlags(xml string, flags lv.DomainDeviceModifyFlags) error {
	return asLibvirtError(d.conn.rpc().UpdateDevice(d.dom, xml, uint32(flags)))
}

func (d *Domain) DetachDeviceFlags(xml string, flags lv.DomainDeviceModifyFlags) error {
	return asLibvirtError(d.conn.rpc().DetachDevice(d.dom, xml, uint32(flags)))
}

func (d *Domain) BlockResize(disk string, size uint64, flags lv.DomainBlockResizeFlags) error {
	return asLibvirtError(d.conn.rpc().BlockResize(d.dom, disk, size, uint32(flags)))
}

func (d *Domain) SetVcpusFlags(vcpu uint, flags lv.DomainVcpuFlags) error {
	return asLibvirtError(d.conn.rpc().SetVcpus(d.dom, uint32(vcpu), uint32(flags)))
}

func (d *Domain) PinVcpuFlags(vcpu uint, cpuMap []bool, flags lv.DomainModificationImpact) error {
	return asLibvirtError(d.conn.rpc().PinVcpu(d.dom, uint32(vcpu), cpuMapBytes(cpuMap), uint32(flags)))
}

func (d *Domain) PinEmulator(cpuMap []bool, flags lv.DomainModificationImpact) error {
	return asLibvirtError(d.conn.rpc().PinEmulator(d.dom, cpuMapBytes(cpuMap), uint32(flags)))
}

func cpuMapBytes(cpus []bool) []byte {
	if len(cpus) == 0 {
		return []byte{}
	}
	out := make([]byte, (len(cpus)+7)/8)
	for i, on := range cpus {
		if on {
			out[i/8] |= 1 << uint(i%8)
		}
	}
	return out
}

func (d *Domain) SetTime(secs int64, nsecs uint, flags lv.DomainSetTimeFlags) error {
	return asLibvirtError(d.conn.rpc().SetTime(d.dom, secs, uint32(nsecs), uint32(flags)))
}

func (d *Domain) SetUserPassword(user string, password string, flags lv.DomainSetUserPasswordFlags) error {
	return asLibvirtError(d.conn.rpc().SetUserPassword(d.dom, user, password, uint32(flags)))
}

func (d *Domain) AuthorizedSSHKeysSet(user string, keys []string, flags lv.DomainAuthorizedSSHKeysFlags) error {
	return asLibvirtError(d.conn.rpc().SetAuthorizedSSHKeys(d.dom, user, keys, uint32(flags)))
}

func (d *Domain) AbortJob() error {
	return asLibvirtError(d.conn.rpc().AbortJob(d.dom))
}

func (d *Domain) MigrateStartPostCopy(flags uint32) error {
	return asLibvirtError(d.conn.rpc().MigrateStartPostCopy(d.dom, flags))
}

func (d *Domain) MigrateSetMaxDowntime(downtime uint64, flags uint32) error {
	return asLibvirtError(d.conn.rpc().SetMaxDowntime(d.dom, downtime, flags))
}

func (d *Domain) MigrateToURI3(uri string, params *lv.DomainMigrateParameters, flags lv.DomainMigrateFlags) error {
	return asLibvirtError(d.conn.rpc().Migrate(d.dom, uri, migrateTypedParams(params), uint32(flags)))
}

func (d *Domain) FSFreeze(mounts []string, flags uint32) error {
	_, err := d.conn.rpc().Freeze(d.dom, mounts, flags)
	return asLibvirtError(err)
}

func (d *Domain) FSThaw(mounts []string, flags uint32) error {
	_, err := d.conn.rpc().Thaw(d.dom, mounts, flags)
	return asLibvirtError(err)
}

func (d *Domain) CoreDumpWithFormat(to string, format lv.DomainCoreDumpFormat, flags lv.DomainCoreDumpFlags) error {
	return asLibvirtError(d.conn.rpc().CoreDump(d.dom, to, uint32(format), uint32(flags)))
}

func (d *Domain) BlockCommit(disk string, base string, top string, bandwidth uint64, flags lv.DomainBlockCommitFlags) error {
	return asLibvirtError(d.conn.rpc().BlockCommit(d.dom, disk, base, top, bandwidth, uint32(flags)))
}

func (d *Domain) BlockJobAbort(disk string, flags lv.DomainBlockJobAbortFlags) error {
	return asLibvirtError(d.conn.rpc().BlockJobAbort(d.dom, disk, uint32(flags)))
}

func (d *Domain) GetBlockJobInfo(disk string, flags lv.DomainBlockJobInfoFlags) (*lv.DomainBlockJobInfo, error) {
	info, err := d.conn.rpc().BlockJobInfo(d.dom, disk, uint32(flags))
	if err != nil {
		return nil, asLibvirtError(err)
	}
	if !info.Found {
		return &lv.DomainBlockJobInfo{}, nil
	}
	return &lv.DomainBlockJobInfo{
		Type:      lv.DomainBlockJobType(info.Type),
		Bandwidth: info.Bandwidth,
		Cur:       info.Current,
		End:       info.End,
	}, nil
}

func (d *Domain) MemoryStats(nrStats uint32, flags uint32) ([]lv.DomainMemoryStat, error) {
	stats, err := d.conn.rpc().MemoryStats(d.dom, nrStats, flags)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	out := make([]lv.DomainMemoryStat, len(stats))
	for i, stat := range stats {
		out[i] = lv.DomainMemoryStat{Tag: stat.Tag, Val: stat.Value}
	}
	return out, nil
}

func (d *Domain) GetJobInfo() (*lv.DomainJobInfo, error) {
	info, err := d.conn.rpc().GetJobInfo(d.dom)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return &lv.DomainJobInfo{
		Type:             lv.DomainJobType(info.Type),
		TimeElapsedSet:   true,
		TimeElapsed:      info.TimeElapsed,
		TimeRemainingSet: true,
		TimeRemaining:    info.TimeRemaining,
		DataTotalSet:     true,
		DataTotal:        info.DataTotal,
		DataProcessedSet: true,
		DataProcessed:    info.DataProcessed,
		DataRemainingSet: true,
		DataRemaining:    info.DataRemaining,
		MemTotalSet:      true,
		MemTotal:         info.MemTotal,
		MemProcessedSet:  true,
		MemProcessed:     info.MemProcessed,
		MemRemainingSet:  true,
		MemRemaining:     info.MemRemaining,
		DiskTotalSet:     true,
		DiskTotal:        info.FileTotal,
		DiskProcessedSet: true,
		DiskProcessed:    info.FileProcessed,
		DiskRemainingSet: true,
		DiskRemaining:    info.FileRemaining,
	}, nil
}

func (d *Domain) GetJobStats(flags lv.DomainGetJobStatsFlags) (*lv.DomainJobInfo, error) {
	typ, params, err := d.conn.rpc().GetJobStats(d.dom, uint32(flags))
	if err != nil {
		return nil, asLibvirtError(err)
	}
	info := jobInfoFromParams(params)
	info.Type = lv.DomainJobType(typ)
	return info, nil
}

func (d *Domain) BackupBegin(backupXML string, checkpointXML string, flags lv.DomainBackupBeginFlags) error {
	return asLibvirtError(d.conn.rpc().BackupBegin(d.dom, backupXML, checkpointXML, uint32(flags)))
}

func (d *Domain) GetBlockInfo(disk string, flags uint32) (*lv.DomainBlockInfo, error) {
	info, err := d.conn.rpc().BlockInfo(d.dom, disk, flags)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return &lv.DomainBlockInfo{Allocation: info.Allocation, Capacity: info.Capacity, Physical: info.Physical}, nil
}

func (d *Domain) GetGuestInfo(types lv.DomainGuestInfoTypes, flags uint32) (*lv.DomainGuestInfo, error) {
	params, err := d.conn.rpc().GetGuestInfo(d.dom, uint32(types), flags)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return guestInfoFromParams(params), nil
}

func (d *Domain) GetDiskErrors(flags uint32) ([]lv.DomainDiskError, error) {
	const maxErrors = 256
	found, err := d.conn.rpc().DiskErrors(d.dom, maxErrors, flags)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	out := make([]lv.DomainDiskError, len(found))
	for i, diskErr := range found {
		out[i] = lv.DomainDiskError{
			Disk:  diskErr.Disk,
			Error: lv.DomainDiskErrorCode(diskErr.Error),
		}
	}
	return out, nil
}

func (d *Domain) GetLaunchSecurityInfo(flags uint32) (*lv.DomainLaunchSecurityParameters, error) {
	params, err := d.conn.rpc().LaunchSecurityInfo(d.dom, flags)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return launchSecurityFromParams(params), nil
}

func (d *Domain) SetLaunchSecurityState(params *lv.DomainLaunchSecurityStateParameters, flags uint32) error {
	return asLibvirtError(d.conn.rpc().SetLaunchSecurity(d.dom, launchSecurityStateParams(params), flags))
}

func (d *Domain) FDAssociate(name string, files []os.File, flags lv.DomainFDAssociateFlags) error {
	ptrs := make([]*os.File, len(files))
	for i := range files {
		ptrs[i] = &files[i]
	}
	return asLibvirtError(d.conn.rpc().FDAssociate(d.dom, name, uint32(flags), ptrs))
}

func (d *Domain) Screenshot(stream cli.Stream, screen, flags uint32) (string, error) {
	writer, ok := stream.(io.Writer)
	if stream == nil || !ok {
		return "", fmt.Errorf("pure-go libvirt client: screenshot stream is not writable")
	}
	mime, image, err := d.conn.rpc().Screenshot(d.dom, screen, flags)
	if err != nil {
		return "", asLibvirtError(err)
	}
	if _, err := writer.Write(image); err != nil {
		return "", err
	}
	return mime, nil
}

func (d *Domain) CreateCheckpointXML(xmlConfig string, flags lv.DomainCheckpointCreateFlags) (*lv.DomainCheckpoint, error) {
	// Callers free the returned cgo object. This client has nothing to free.
	if err := d.conn.rpc().CheckpointXML(d.dom, xmlConfig, uint32(flags)); err != nil {
		return nil, asLibvirtError(err)
	}
	return nil, nil
}

func (d *Domain) CreateSnapshotXML(xmlConfig string, flags lv.DomainSnapshotCreateFlags) (*lv.DomainSnapshot, error) {
	if err := d.conn.rpc().SnapshotXML(d.dom, xmlConfig, uint32(flags)); err != nil {
		return nil, asLibvirtError(err)
	}
	return nil, nil
}
