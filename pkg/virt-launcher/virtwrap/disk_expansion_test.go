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

	v1 "kubevirt.io/api/core/v1"
	api2 "kubevirt.io/client-go/api"

	virtpointer "kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/disksource"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/testing"
)

const existingFilePath = "/dev/null"

var _ = Describe("Disk expansion", func() {
	var (
		ctrl        *gomock.Controller
		mockLibvirt *testing.Libvirt
		manager     *LibvirtDomainManager
		devicePath  string
	)

	const gb = 1024 * 1024 * 1024

	pvcBackedVMI := func(diskName string) *v1.VirtualMachineInstance {
		vmi := api2.NewMinimalVMI("test-vmi")
		vmi.Status.VolumeStatus = []v1.VolumeStatus{
			{
				Name:                      diskName,
				PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{},
			},
		}
		return vmi
	}

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		mockLibvirt = testing.NewLibvirt(ctrl)
		manager = &LibvirtDomainManager{
			guestDiskSizes: map[string]int64{},
		}
		devicePath = filepath.Join(GinkgoT().TempDir(), "device")
		Expect(os.WriteFile(devicePath, nil, 0o600)).To(Succeed())
		Expect(os.Truncate(devicePath, 2*gb)).To(Succeed())
	})

	It("should seed map with PVC capacity on first sync without calling BlockResize", func() {
		capacity := int64(2 * gb)
		domain := &api.Domain{
			Spec: api.DomainSpec{
				Devices: api.Devices{
					Disks: []api.Disk{{
						Source:   api.DiskSource{Dev: devicePath},
						Alias:    api.NewUserDefinedAlias("disk0"),
						Capacity: &capacity,
					}},
				},
			},
		}
		vmi := pvcBackedVMI("disk0")

		manager.expandDisksOnline(mockLibvirt.VirtDomain, domain, vmi)

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(capacity))
	})

	It("should not call BlockResize when capacity unchanged", func() {
		capacity := int64(2 * gb)
		manager.guestDiskSizes["disk0"] = capacity

		domain := &api.Domain{
			Spec: api.DomainSpec{
				Devices: api.Devices{
					Disks: []api.Disk{{
						Source:   api.DiskSource{Dev: devicePath},
						Alias:    api.NewUserDefinedAlias("disk0"),
						Capacity: &capacity,
					}},
				},
			},
		}
		vmi := pvcBackedVMI("disk0")

		manager.expandDisksOnline(mockLibvirt.VirtDomain, domain, vmi)
	})

	It("should resize a block-backed disk to the size of its device, not of its volume", func() {
		oldCapacity := int64(1 * gb)
		newCapacity := int64(2*gb + 16<<20)
		manager.guestDiskSizes["disk0"] = oldCapacity

		domain := &api.Domain{
			Spec: api.DomainSpec{
				Devices: api.Devices{
					Disks: []api.Disk{{
						Source:   api.DiskSource{Dev: devicePath},
						Alias:    api.NewUserDefinedAlias("disk0"),
						Capacity: &newCapacity,
					}},
				},
			},
		}
		vmi := pvcBackedVMI("disk0")

		mockLibvirt.DomainEXPECT().BlockResize(devicePath, uint64(2*gb), libvirt.DOMAIN_BLOCK_RESIZE_BYTES).Return(nil)

		manager.expandDisksOnline(mockLibvirt.VirtDomain, domain, vmi)

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(newCapacity))
	})

	It("should not call BlockResize when capacity decreases", func() {
		oldCapacity := int64(2 * gb)
		newCapacity := int64(1 * gb)
		manager.guestDiskSizes["disk0"] = oldCapacity

		domain := &api.Domain{
			Spec: api.DomainSpec{
				Devices: api.Devices{
					Disks: []api.Disk{{
						Source:   api.DiskSource{Dev: devicePath},
						Alias:    api.NewUserDefinedAlias("disk0"),
						Capacity: &newCapacity,
					}},
				},
			},
		}
		vmi := pvcBackedVMI("disk0")

		manager.expandDisksOnline(mockLibvirt.VirtDomain, domain, vmi)

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(oldCapacity))
	})

	It("should not update map when BlockResize fails", func() {
		oldCapacity := int64(1 * gb)
		newCapacity := int64(2 * gb)
		manager.guestDiskSizes["disk0"] = oldCapacity

		domain := &api.Domain{
			Spec: api.DomainSpec{
				Devices: api.Devices{
					Disks: []api.Disk{{
						Source:   api.DiskSource{Dev: devicePath},
						Alias:    api.NewUserDefinedAlias("disk0"),
						Capacity: &newCapacity,
					}},
				},
			},
		}
		vmi := pvcBackedVMI("disk0")

		mockLibvirt.DomainEXPECT().BlockResize(gomock.Any(), gomock.Any(), gomock.Any()).
			Times(1).Return(fmt.Errorf("resize failed"))

		manager.expandDisksOnline(mockLibvirt.VirtDomain, domain, vmi)

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(oldCapacity))
	})

	It("should track PVC capacity for file-backed disks", func() {
		capacity := int64(42 * gb)
		domain := &api.Domain{
			Spec: api.DomainSpec{
				Devices: api.Devices{
					Disks: []api.Disk{{
						FilesystemOverhead: virtpointer.P(v1.Percent("0.05")),
						Capacity:           &capacity,
						Source:             api.DiskSource{File: existingFilePath},
						Alias:              api.NewUserDefinedAlias("disk0"),
					}},
				},
			},
		}
		vmi := pvcBackedVMI("disk0")

		manager.expandDisksOnline(mockLibvirt.VirtDomain, domain, vmi)

		Expect(manager.guestDiskSizes["disk0"]).To(Equal(capacity))
	})

	It("should skip disks without PVC backing", func() {
		capacity := int64(2 * gb)
		domain := &api.Domain{
			Spec: api.DomainSpec{
				Devices: api.Devices{
					Disks: []api.Disk{{
						Source:   api.DiskSource{Dev: devicePath},
						Alias:    api.NewUserDefinedAlias("disk0"),
						Capacity: &capacity,
					}},
				},
			},
		}
		vmi := api2.NewMinimalVMI("test-vmi")

		manager.expandDisksOnline(mockLibvirt.VirtDomain, domain, vmi)

		Expect(manager.guestDiskSizes).To(BeEmpty())
	})

	It("should skip disks without capacity", func() {
		domain := &api.Domain{
			Spec: api.DomainSpec{
				Devices: api.Devices{
					Disks: []api.Disk{{
						Source: api.DiskSource{Dev: devicePath},
						Alias:  api.NewUserDefinedAlias("disk0"),
					}},
				},
			},
		}
		vmi := pvcBackedVMI("disk0")

		manager.expandDisksOnline(mockLibvirt.VirtDomain, domain, vmi)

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
