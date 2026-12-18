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

	golibvirt "github.com/digitalocean/go-libvirt"
	"libvirt.org/go/libvirt"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
)

// Domain is one libvirt domain handle. The RPC identity is the name, UUID, and id
// returned by virtqemud. Free is a no-op because the handle is not a C allocation.
type Domain struct {
	conn *Connection
	dom  golibvirt.Domain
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

func formatUUID(id golibvirt.UUID) string {
	b := id[:]
	return fmt.Sprintf("%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7],
		b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
}

func (d *Domain) Free() error { return nil }

func (d *Domain) GetState() (libvirt.DomainState, int, error) {
	state, reason, err := d.conn.lv.DomainGetState(d.dom, 0)
	if err != nil {
		return libvirt.DOMAIN_NOSTATE, 0, asLibvirtError(err)
	}
	return libvirt.DomainState(state), int(reason), nil
}

func (d *Domain) CreateWithFlags(flags libvirt.DomainCreateFlags) error {
	dom, err := d.conn.lv.DomainCreateWithFlags(d.dom, uint32(flags))
	if err != nil {
		return asLibvirtError(err)
	}
	d.dom = dom
	return nil
}

func (d *Domain) Suspend() error {
	return asLibvirtError(d.conn.lv.DomainSuspend(d.dom))
}

func (d *Domain) Resume() error {
	return asLibvirtError(d.conn.lv.DomainResume(d.dom))
}

func (d *Domain) ShutdownFlags(flags libvirt.DomainShutdownFlags) error {
	return asLibvirtError(d.conn.lv.DomainShutdownFlags(d.dom, golibvirt.DomainShutdownFlagValues(flags)))
}

func (d *Domain) DestroyFlags(flags libvirt.DomainDestroyFlags) error {
	return asLibvirtError(d.conn.lv.DomainDestroyFlags(d.dom, golibvirt.DomainDestroyFlagsValues(flags)))
}

func (d *Domain) UndefineFlags(flags libvirt.DomainUndefineFlagsValues) error {
	return asLibvirtError(d.conn.lv.DomainUndefineFlags(d.dom, golibvirt.DomainUndefineFlagsValues(flags)))
}

func (d *Domain) Reboot(flags libvirt.DomainRebootFlagValues) error {
	return asLibvirtError(d.conn.lv.DomainReboot(d.dom, golibvirt.DomainRebootFlagValues(flags)))
}

func (d *Domain) Reset(flags uint32) error {
	return asLibvirtError(d.conn.lv.DomainReset(d.dom, flags))
}

func (d *Domain) GetXMLDesc(flags libvirt.DomainXMLFlags) (string, error) {
	xml, err := d.conn.lv.DomainGetXMLDesc(d.dom, golibvirt.DomainXMLFlags(flags))
	if err != nil {
		return "", asLibvirtError(err)
	}
	return xml, nil
}

func (d *Domain) AttachDeviceFlags(xml string, flags libvirt.DomainDeviceModifyFlags) error {
	return asLibvirtError(d.conn.lv.DomainAttachDeviceFlags(d.dom, xml, uint32(flags)))
}

func (d *Domain) UpdateDeviceFlags(xml string, flags libvirt.DomainDeviceModifyFlags) error {
	return asLibvirtError(d.conn.lv.DomainUpdateDeviceFlags(d.dom, xml, golibvirt.DomainDeviceModifyFlags(flags)))
}

func (d *Domain) DetachDeviceFlags(xml string, flags libvirt.DomainDeviceModifyFlags) error {
	return asLibvirtError(d.conn.lv.DomainDetachDeviceFlags(d.dom, xml, uint32(flags)))
}

func (d *Domain) BlockResize(disk string, size uint64, flags libvirt.DomainBlockResizeFlags) error {
	return asLibvirtError(d.conn.lv.DomainBlockResize(d.dom, disk, size, golibvirt.DomainBlockResizeFlags(flags)))
}

func (d *Domain) SetVcpusFlags(vcpu uint, flags libvirt.DomainVcpuFlags) error {
	return asLibvirtError(d.conn.lv.DomainSetVcpusFlags(d.dom, uint32(vcpu), uint32(flags)))
}

func (d *Domain) PinVcpuFlags(vcpu uint, cpuMap []bool, flags libvirt.DomainModificationImpact) error {
	return asLibvirtError(d.conn.lv.DomainPinVcpuFlags(d.dom, uint32(vcpu), cpuMapBytes(cpuMap), uint32(flags)))
}

func (d *Domain) PinEmulator(cpuMap []bool, flags libvirt.DomainModificationImpact) error {
	return asLibvirtError(d.conn.lv.DomainPinEmulator(d.dom, cpuMapBytes(cpuMap), golibvirt.DomainModificationImpact(flags)))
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

func (d *Domain) SetTime(secs int64, nsecs uint, flags libvirt.DomainSetTimeFlags) error {
	return asLibvirtError(d.conn.lv.DomainSetTime(d.dom, secs, uint32(nsecs), golibvirt.DomainSetTimeFlags(flags)))
}

func (d *Domain) SetUserPassword(user string, password string, flags libvirt.DomainSetUserPasswordFlags) error {
	return asLibvirtError(d.conn.lv.DomainSetUserPassword(d.dom, golibvirt.OptString{user}, golibvirt.OptString{password}, golibvirt.DomainSetUserPasswordFlags(flags)))
}

func (d *Domain) AuthorizedSSHKeysSet(user string, keys []string, flags libvirt.DomainAuthorizedSSHKeysFlags) error {
	return asLibvirtError(d.conn.lv.DomainAuthorizedSshKeysSet(d.dom, user, keys, uint32(flags)))
}

func (d *Domain) AbortJob() error {
	return asLibvirtError(d.conn.lv.DomainAbortJob(d.dom))
}

func (d *Domain) MigrateStartPostCopy(flags uint32) error {
	return asLibvirtError(d.conn.lv.DomainMigrateStartPostCopy(d.dom, flags))
}

func (d *Domain) MigrateSetMaxDowntime(downtime uint64, flags uint32) error {
	return asLibvirtError(d.conn.lv.DomainMigrateSetMaxDowntime(d.dom, downtime, flags))
}

func (d *Domain) MigrateToURI3(uri string, params *libvirt.DomainMigrateParameters, flags libvirt.DomainMigrateFlags) error {
	_, err := d.conn.lv.DomainMigratePerform3Params(d.dom, golibvirt.OptString{uri}, migrateTypedParams(params), nil, golibvirt.DomainMigrateFlags(flags))
	return asLibvirtError(err)
}

func (d *Domain) FSFreeze(mounts []string, flags uint32) error {
	_, err := d.conn.lv.DomainFsfreeze(d.dom, mounts, flags)
	return asLibvirtError(err)
}

func (d *Domain) FSThaw(mounts []string, flags uint32) error {
	_, err := d.conn.lv.DomainFsthaw(d.dom, mounts, flags)
	return asLibvirtError(err)
}

func (d *Domain) CoreDumpWithFormat(to string, format libvirt.DomainCoreDumpFormat, flags libvirt.DomainCoreDumpFlags) error {
	return asLibvirtError(d.conn.lv.DomainCoreDumpWithFormat(d.dom, to, uint32(format), golibvirt.DomainCoreDumpFlags(flags)))
}

func (d *Domain) BlockCommit(disk string, base string, top string, bandwidth uint64, flags libvirt.DomainBlockCommitFlags) error {
	return asLibvirtError(d.conn.lv.DomainBlockCommit(d.dom, disk, optString(base), optString(top), bandwidth, golibvirt.DomainBlockCommitFlags(flags)))
}

func (d *Domain) BlockJobAbort(disk string, flags libvirt.DomainBlockJobAbortFlags) error {
	return asLibvirtError(d.conn.lv.DomainBlockJobAbort(d.dom, disk, golibvirt.DomainBlockJobAbortFlags(flags)))
}

func (d *Domain) GetBlockJobInfo(disk string, flags libvirt.DomainBlockJobInfoFlags) (*libvirt.DomainBlockJobInfo, error) {
	found, typ, bandwidth, cur, end, err := d.conn.lv.DomainGetBlockJobInfo(d.dom, disk, uint32(flags))
	if err != nil {
		return nil, asLibvirtError(err)
	}
	if found == 0 {
		return &libvirt.DomainBlockJobInfo{}, nil
	}
	return &libvirt.DomainBlockJobInfo{
		Type:      libvirt.DomainBlockJobType(typ),
		Bandwidth: bandwidth,
		Cur:       cur,
		End:       end,
	}, nil
}

func (d *Domain) MemoryStats(nrStats uint32, flags uint32) ([]libvirt.DomainMemoryStat, error) {
	stats, err := d.conn.lv.DomainMemoryStats(d.dom, nrStats, flags)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	out := make([]libvirt.DomainMemoryStat, len(stats))
	for i, stat := range stats {
		out[i] = libvirt.DomainMemoryStat{Tag: stat.Tag, Val: stat.Val}
	}
	return out, nil
}

func (d *Domain) GetJobInfo() (*libvirt.DomainJobInfo, error) {
	typ, elapsed, remaining, dataTotal, dataProcessed, dataRemaining, memTotal, memProcessed, memRemaining, fileTotal, fileProcessed, fileRemaining, err := d.conn.lv.DomainGetJobInfo(d.dom)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return &libvirt.DomainJobInfo{
		Type:             libvirt.DomainJobType(typ),
		TimeElapsedSet:   true,
		TimeElapsed:      elapsed,
		TimeRemainingSet: true,
		TimeRemaining:    remaining,
		DataTotalSet:     true,
		DataTotal:        dataTotal,
		DataProcessedSet: true,
		DataProcessed:    dataProcessed,
		DataRemainingSet: true,
		DataRemaining:    dataRemaining,
		MemTotalSet:      true,
		MemTotal:         memTotal,
		MemProcessedSet:  true,
		MemProcessed:     memProcessed,
		MemRemainingSet:  true,
		MemRemaining:     memRemaining,
		DiskTotalSet:     true,
		DiskTotal:        fileTotal,
		DiskProcessedSet: true,
		DiskProcessed:    fileProcessed,
		DiskRemainingSet: true,
		DiskRemaining:    fileRemaining,
	}, nil
}

func (d *Domain) GetJobStats(flags libvirt.DomainGetJobStatsFlags) (*libvirt.DomainJobInfo, error) {
	typ, params, err := d.conn.lv.DomainGetJobStats(d.dom, golibvirt.DomainGetJobStatsFlags(flags))
	if err != nil {
		return nil, asLibvirtError(err)
	}
	info := jobInfoFromParams(params)
	info.Type = libvirt.DomainJobType(typ)
	return info, nil
}

func (d *Domain) BackupBegin(backupXML string, checkpointXML string, flags libvirt.DomainBackupBeginFlags) error {
	return asLibvirtError(d.conn.lv.DomainBackupBegin(d.dom, backupXML, optString(checkpointXML), golibvirt.DomainBackupBeginFlags(flags)))
}

func optString(value string) golibvirt.OptString {
	if value == "" {
		return nil
	}
	return golibvirt.OptString{value}
}

func (d *Domain) GetBlockInfo(disk string, flags uint32) (*libvirt.DomainBlockInfo, error) {
	allocation, capacity, physical, err := d.conn.lv.DomainGetBlockInfo(d.dom, disk, flags)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return &libvirt.DomainBlockInfo{Allocation: allocation, Capacity: capacity, Physical: physical}, nil
}

func (d *Domain) GetGuestInfo(types libvirt.DomainGuestInfoTypes, flags uint32) (*libvirt.DomainGuestInfo, error) {
	params, err := d.conn.lv.DomainGetGuestInfo(d.dom, uint32(types), flags)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return guestInfoFromParams(params), nil
}

func (d *Domain) GetDiskErrors(flags uint32) ([]libvirt.DomainDiskError, error) {
	const maxErrors = 256
	found, _, err := d.conn.lv.DomainGetDiskErrors(d.dom, maxErrors, flags)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	out := make([]libvirt.DomainDiskError, len(found))
	for i, diskErr := range found {
		out[i] = libvirt.DomainDiskError{
			Disk:  diskErr.Disk,
			Error: libvirt.DomainDiskErrorCode(diskErr.RemoteError),
		}
	}
	return out, nil
}

func (d *Domain) GetLaunchSecurityInfo(flags uint32) (*libvirt.DomainLaunchSecurityParameters, error) {
	params, err := d.conn.lv.DomainGetLaunchSecurityInfo(d.dom, flags)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return launchSecurityFromParams(params), nil
}

func (d *Domain) SetLaunchSecurityState(params *libvirt.DomainLaunchSecurityStateParameters, flags uint32) error {
	return asLibvirtError(d.conn.lv.DomainSetLaunchSecurityState(d.dom, launchSecurityStateParams(params), flags))
}

func (d *Domain) FDAssociate(name string, files []os.File, flags libvirt.DomainFDAssociateFlags) error {
	return asLibvirtError(d.conn.lv.DomainFdAssociateFiles(d.dom, name, uint32(flags), files))
}

func (d *Domain) Screenshot(stream cli.Stream, screen, flags uint32) (string, error) {
	writer, ok := stream.(interface {
		io.Writer
	})
	if stream == nil || !ok {
		return "", fmt.Errorf("pure-go libvirt client: screenshot stream is not writable")
	}
	mime, err := d.conn.lv.DomainScreenshot(d.dom, writer, screen, flags)
	if err != nil {
		return "", asLibvirtError(err)
	}
	if len(mime) == 0 {
		return "", nil
	}
	return mime[0], nil
}

func (d *Domain) CreateCheckpointXML(xmlConfig string, flags libvirt.DomainCheckpointCreateFlags) (*libvirt.DomainCheckpoint, error) {
	// Callers free the returned cgo object. This client has nothing to free.
	if _, err := d.conn.lv.DomainCheckpointCreateXML(d.dom, xmlConfig, uint32(flags)); err != nil {
		return nil, asLibvirtError(err)
	}
	return nil, nil
}

func (d *Domain) CreateSnapshotXML(xmlConfig string, flags libvirt.DomainSnapshotCreateFlags) (*libvirt.DomainSnapshot, error) {
	if _, err := d.conn.lv.DomainSnapshotCreateXML(d.dom, xmlConfig, uint32(flags)); err != nil {
		return nil, asLibvirtError(err)
	}
	return nil, nil
}
