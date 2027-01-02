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

package virtwrap

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"syscall"

	"libvirt.org/go/libvirt"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/storage/disksize"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/disksource"
)

func (l *LibvirtDomainManager) expandDisksOnline(dom cli.VirDomain, spec *api.DomainSpec, vmi *v1.VirtualMachineInstance) {
	logger := log.Log.Object(vmi)
	diskSizes := sync.OnceValues(l.virConn.GetDiskSizes)
	for _, disk := range spec.Devices.Disks {
		pvc := expandablePVC(disk, vmi)
		if pvc == nil {
			continue
		}
		name := disk.Alias.GetName()
		capacity := storagetypes.GetDiskCapacity(pvc)
		if capacity == nil || l.guestDiskSizes[name] == *capacity {
			continue
		}
		sizes, err := diskSizes()
		if err != nil {
			logger.Reason(err).Error("failed to get the sizes of the disks")
			return
		}
		if err := expandDisk(dom, disksource.Resolve(disk), sizes[disk.Target.Device], *capacity, pvc.FilesystemOverhead); err != nil {
			logger.Reason(err).Errorf("failed to expand disk %s", name)
			continue
		}
		l.guestDiskSizes[name] = *capacity
	}
}

func expandablePVC(disk api.Disk, vmi *v1.VirtualMachineInstance) *v1.PersistentVolumeClaimInfo {
	if disk.Alias == nil || disk.Device == "cdrom" || disk.ReadOnly != nil {
		return nil
	}
	for _, vs := range vmi.Status.VolumeStatus {
		if vs.Name == disk.Alias.GetName() {
			return vs.PersistentVolumeClaimInfo
		}
	}
	return nil
}

func expandDisk(dom cli.VirDomain, ds disksource.ResolvedDiskSource, current uint64, capacity int64, overhead *v1.Percent) error {
	size, err := sizeLimit(ds, capacity, overhead)
	if err != nil {
		return err
	}
	if current == 0 {
		return fmt.Errorf("libvirt reports no size for %s", ds.SourcePath())
	}
	if current >= uint64(size) {
		return nil
	}
	return dom.BlockResize(ds.SourcePath(), uint64(size), libvirt.DOMAIN_BLOCK_RESIZE_BYTES)
}

func sizeLimit(ds disksource.ResolvedDiskSource, capacity int64, overhead *v1.Percent) (int64, error) {
	if ds.BackendIsBlock() {
		return deviceSize(ds.BackendPath())
	}
	return imageSizeLimit(ds.BackendPath(), capacity, overhead)
}

func deviceSize(path string) (int64, error) {
	device, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer device.Close()
	return device.Seek(0, io.SeekEnd)
}

func imageSizeLimit(path string, capacity int64, filesystemOverhead *v1.Percent) (int64, error) {
	if filesystemOverhead == nil {
		return 0, fmt.Errorf("no filesystem overhead for %s", path)
	}
	overhead, err := strconv.ParseFloat(string(*filesystemOverhead), 64)
	if err != nil {
		return 0, fmt.Errorf("failed to parse filesystem overhead: %w", err)
	}
	if overhead < 0 || overhead > 1 {
		return 0, fmt.Errorf("invalid filesystem overhead %f (must be between 0 and 1)", overhead)
	}

	available := capacity
	if usable, err := usableSize(path); err == nil {
		available = min(usable, available)
	}
	size := disksize.AlignImageSizeTo1MiB(int64((1-overhead)*float64(available)), nil)
	if size == 0 {
		return 0, fmt.Errorf("the volume of %s is too small for an image", path)
	}
	return size, nil
}

func usableSize(path string) (int64, error) {
	var statfs syscall.Statfs_t
	if err := syscall.Statfs(path, &statfs); err != nil {
		return 0, err
	}
	var stat syscall.Stat_t
	if err := syscall.Stat(path, &stat); err != nil {
		return 0, err
	}
	return stat.Blocks*syscall.S_BLKSIZE + int64(statfs.Bavail)*int64(statfs.Bsize), nil
}
