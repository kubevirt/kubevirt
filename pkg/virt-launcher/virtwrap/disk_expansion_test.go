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
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"libvirt.org/go/libvirt"

	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1 "kubevirt.io/api/core/v1"
	api2 "kubevirt.io/client-go/api"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/disksource"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/testing"
)

var _ = Describe("Disk expansion", func() {
	var (
		ctrl        *gomock.Controller
		mockLibvirt *testing.Libvirt
		manager     *LibvirtDomainManager
		devicePath  string
		imagePath   string
	)

	const gb = 1024 * 1024 * 1024

	pvcBackedVMI := func(diskName string, capacity int64) *v1.VirtualMachineInstance {
		storage := k8sv1.ResourceList{k8sv1.ResourceStorage: *resource.NewQuantity(capacity, resource.BinarySI)}
		vmi := api2.NewMinimalVMI("test-vmi")
		vmi.Status.VolumeStatus = []v1.VolumeStatus{{
			Name: diskName,
			PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
				Capacity:           storage,
				Requests:           storage,
				FilesystemOverhead: new(v1.Percent("0.05")),
			},
		}}
		return vmi
	}

	specWithDisk := func(disk api.Disk) *api.DomainSpec {
		disk.Alias = api.NewUserDefinedAlias("disk0")
		disk.Target.Device = "vda"
		return &api.DomainSpec{Devices: api.Devices{Disks: []api.Disk{disk}}}
	}

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		mockLibvirt = testing.NewLibvirt(ctrl)
		manager = &LibvirtDomainManager{
			virConn:        mockLibvirt.VirtConnection,
			guestDiskSizes: map[string]int64{},
		}
		devicePath = filepath.Join(GinkgoT().TempDir(), "device")
		Expect(os.WriteFile(devicePath, nil, 0o600)).To(Succeed())
		Expect(os.Truncate(devicePath, 2*gb)).To(Succeed())
		imagePath = filepath.Join(GinkgoT().TempDir(), "disk.img")
		Expect(os.WriteFile(imagePath, nil, 0o600)).To(Succeed())
	})

	It("should not resize a disk that has its volume's size on first sync", func() {
		capacity := int64(2 * gb)

		mockLibvirt.ConnectionEXPECT().GetDiskSizes().Return(map[string]uint64{"vda": 2 * gb}, nil)

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{Dev: devicePath}}), pvcBackedVMI("disk0", capacity))

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(capacity))
	})

	It("should resize a disk that is smaller than its volume on first sync", func() {
		capacity := int64(2 * gb)

		mockLibvirt.ConnectionEXPECT().GetDiskSizes().Return(map[string]uint64{"vda": 1 * gb}, nil)
		mockLibvirt.DomainEXPECT().BlockResize(devicePath, uint64(2*gb), libvirt.DOMAIN_BLOCK_RESIZE_BYTES).Return(nil)

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{Dev: devicePath}}), pvcBackedVMI("disk0", capacity))

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(capacity))
	})

	It("should not call BlockResize when capacity unchanged", func() {
		capacity := int64(2 * gb)
		manager.guestDiskSizes["disk0"] = capacity

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{Dev: devicePath}}), pvcBackedVMI("disk0", capacity))

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(capacity))
	})

	It("should resize a block-backed disk to the size of its device, not of its volume", func() {
		oldCapacity := int64(1 * gb)
		newCapacity := int64(2*gb + 16<<20)
		manager.guestDiskSizes["disk0"] = oldCapacity

		mockLibvirt.ConnectionEXPECT().GetDiskSizes().Return(map[string]uint64{"vda": 1 * gb}, nil)
		mockLibvirt.DomainEXPECT().BlockResize(devicePath, uint64(2*gb), libvirt.DOMAIN_BLOCK_RESIZE_BYTES).Return(nil)

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{Dev: devicePath}}), pvcBackedVMI("disk0", newCapacity))

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(newCapacity))
	})

	It("should not resize a disk that already has its volume's size when capacity changes", func() {
		oldCapacity := int64(1 * gb)
		newCapacity := int64(2 * gb)
		manager.guestDiskSizes["disk0"] = oldCapacity

		mockLibvirt.ConnectionEXPECT().GetDiskSizes().Return(map[string]uint64{"vda": 2 * gb}, nil)

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{Dev: devicePath}}), pvcBackedVMI("disk0", newCapacity))

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(newCapacity))
	})

	It("should not shrink a disk when capacity decreases", func() {
		oldCapacity := int64(2 * gb)
		newCapacity := int64(1 * gb)
		manager.guestDiskSizes["disk0"] = oldCapacity

		mockLibvirt.ConnectionEXPECT().GetDiskSizes().Return(map[string]uint64{"vda": 2 * gb}, nil)

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{File: imagePath}}), pvcBackedVMI("disk0", newCapacity))

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(newCapacity))
	})

	It("should not update map when BlockResize fails", func() {
		oldCapacity := int64(1 * gb)
		newCapacity := int64(2 * gb)
		manager.guestDiskSizes["disk0"] = oldCapacity

		mockLibvirt.ConnectionEXPECT().GetDiskSizes().Return(map[string]uint64{"vda": 1 * gb}, nil)
		mockLibvirt.DomainEXPECT().BlockResize(gomock.Any(), gomock.Any(), gomock.Any()).
			Times(1).Return(fmt.Errorf("resize failed"))

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{Dev: devicePath}}), pvcBackedVMI("disk0", newCapacity))

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(oldCapacity))
	})

	It("should not shrink a file-backed disk", func() {
		capacity := int64(42 * gb)

		mockLibvirt.ConnectionEXPECT().GetDiskSizes().Return(map[string]uint64{"vda": uint64(capacity)}, nil)

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{File: imagePath}}), pvcBackedVMI("disk0", capacity))

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(capacity))
	})

	It("should resize a file-backed disk that is smaller than its volume allows", func() {
		capacity := int64(42 * gb)

		mockLibvirt.ConnectionEXPECT().GetDiskSizes().Return(map[string]uint64{"vda": 1}, nil)
		mockLibvirt.DomainEXPECT().BlockResize(imagePath, gomock.Not(uint64(0)), libvirt.DOMAIN_BLOCK_RESIZE_BYTES).Return(nil)

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{File: imagePath}}), pvcBackedVMI("disk0", capacity))

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(capacity))
	})

	It("should get the sizes of all the disks at once", func() {
		capacity := int64(2 * gb)
		vmi := pvcBackedVMI("disk0", capacity)
		vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, pvcBackedVMI("disk1", capacity).Status.VolumeStatus...)
		spec := specWithDisk(api.Disk{Source: api.DiskSource{Dev: devicePath}})
		spec.Devices.Disks = append(spec.Devices.Disks, api.Disk{
			Alias:  api.NewUserDefinedAlias("disk1"),
			Target: api.DiskTarget{Device: "vdb"},
			Source: api.DiskSource{File: imagePath},
		})

		mockLibvirt.ConnectionEXPECT().GetDiskSizes().Return(map[string]uint64{"vda": 1 * gb, "vdb": 2 * gb}, nil)
		mockLibvirt.DomainEXPECT().BlockResize(devicePath, uint64(2*gb), libvirt.DOMAIN_BLOCK_RESIZE_BYTES).Return(nil)

		manager.expandDisksOnline(mockLibvirt.VirtDomain, spec, vmi)

		Expect(manager.guestDiskSizes).To(Equal(map[string]int64{"disk0": capacity, "disk1": capacity}))
	})

	It("should not update map when libvirt doesn't report the size of a disk", func() {
		mockLibvirt.ConnectionEXPECT().GetDiskSizes().Return(map[string]uint64{}, nil)

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{Dev: devicePath}}), pvcBackedVMI("disk0", 2*gb))

		Expect(manager.guestDiskSizes).To(BeEmpty())
	})

	It("should not update map when getting the sizes fails", func() {
		mockLibvirt.ConnectionEXPECT().GetDiskSizes().Return(nil, fmt.Errorf("stats failed"))

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{Dev: devicePath}}), pvcBackedVMI("disk0", 2*gb))

		Expect(manager.guestDiskSizes).To(BeEmpty())
	})

	It("should skip CD-ROMs", func() {
		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Device: "cdrom", Source: api.DiskSource{Dev: devicePath}}), pvcBackedVMI("disk0", 2*gb))

		Expect(manager.guestDiskSizes).To(BeEmpty())
	})

	It("should skip read-only disks", func() {
		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{ReadOnly: &api.ReadOnly{}, Source: api.DiskSource{Dev: devicePath}}), pvcBackedVMI("disk0", 2*gb))

		Expect(manager.guestDiskSizes).To(BeEmpty())
	})

	It("should skip disks without PVC backing", func() {
		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{Dev: devicePath}}), api2.NewMinimalVMI("test-vmi"))

		Expect(manager.guestDiskSizes).To(BeEmpty())
	})

	It("should skip disks without capacity", func() {
		vmi := pvcBackedVMI("disk0", 2*gb)
		vmi.Status.VolumeStatus[0].PersistentVolumeClaimInfo.Capacity = nil

		manager.expandDisksOnline(mockLibvirt.VirtDomain, specWithDisk(api.Disk{Source: api.DiskSource{Dev: devicePath}}), vmi)

		Expect(manager.guestDiskSizes).To(BeEmpty())
	})

	Context("sizeLimit", func() {
		const mib = int64(1024 * 1024)

		file := api.DiskSource{File: "/test/disk.img"}

		DescribeTable("should leave the filesystem overhead out of a file, aligned to 1MiB", func(source api.DiskSource) {
			size, err := sizeLimit(disksource.Resolve(api.Disk{Source: source}), 100*mib, new(v1.Percent("0.055")))
			Expect(err).ToNot(HaveOccurred())
			Expect(size).To(Equal(94 * mib))
		},
			Entry("without an overlay", file),
			Entry("under an overlay", api.DiskSource{
				File:      "/test/overlay.qcow2",
				DataStore: &api.DataStore{Type: "file", Source: &file},
			}),
		)

		DescribeTable("should fail for a file when", func(capacity int64, overhead *v1.Percent) {
			_, err := sizeLimit(disksource.Resolve(api.Disk{Source: file}), capacity, overhead)
			Expect(err).To(HaveOccurred())
		},
			Entry("there is no filesystem overhead", 100*mib, nil),
			Entry("the filesystem overhead is out of range", 100*mib, new(v1.Percent("3.14"))),
			Entry("the filesystem overhead is not a number", 100*mib, new(v1.Percent("abcdefg"))),
			Entry("the volume is smaller than 1MiB", int64(1024), new(v1.Percent("0.055"))),
		)

		It("should return the size of a block device", func() {
			ds := disksource.Resolve(api.Disk{Source: api.DiskSource{Dev: devicePath}})
			size, err := sizeLimit(ds, 100*mib, new(v1.Percent("0.055")))
			Expect(err).ToNot(HaveOccurred())
			Expect(size).To(Equal(int64(2 * gb)))
		})

		It("should return the size of the block device under an overlay", func() {
			ds := disksource.Resolve(api.Disk{Source: api.DiskSource{
				File:      "/test/overlay.qcow2",
				DataStore: &api.DataStore{Type: "block", Source: &api.DiskSource{Dev: devicePath}},
			}})
			size, err := sizeLimit(ds, 100*mib, new(v1.Percent("0.055")))
			Expect(err).ToNot(HaveOccurred())
			Expect(size).To(Equal(int64(2 * gb)))
		})

		It("should fail for a block device that is not there", func() {
			_, err := sizeLimit(disksource.Resolve(api.Disk{Source: api.DiskSource{Dev: "/dev/nonexistent"}}), 100*mib, new(v1.Percent("0.055")))
			Expect(err).To(HaveOccurred())
		})
	})
})
