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
 */

package disk_test

import (
	"libvirt.org/go/libvirtxml"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/storage/cbt"
	"kubevirt.io/kubevirt/pkg/virt-launcher/premigration-hook-server/disk"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/storage"
)

var _ = Describe("CBTOverlays", func() {
	const (
		overlayPath = "/var/lib/libvirt/qemu/cbt/disk0.qcow2"
		fsDataPath  = "/var/run/kubevirt-private/vmi-disks/disk0/disk.img"
		blkDataPath = "/dev/disk0"
	)

	cbtDisk := func(dataStore libvirtxml.DomainDiskSource) libvirtxml.DomainDisk {
		return libvirtxml.DomainDisk{
			Alias: &libvirtxml.DomainAlias{Name: "ua-disk0"},
			Source: &libvirtxml.DomainDiskSource{
				File:      &libvirtxml.DomainDiskSourceFile{File: overlayPath},
				DataStore: &libvirtxml.DomainDiskDataStore{Source: &dataStore},
			},
		}
	}

	domainWith := func(disks ...libvirtxml.DomainDisk) *libvirtxml.Domain {
		return &libvirtxml.Domain{Devices: &libvirtxml.DomainDeviceList{Disks: disks}}
	}

	DescribeTable("should return the overlay at the path of the claim the target VMI names",
		func(dataStore libvirtxml.DomainDiskSource, dataPath string) {
			vmi := libvmi.New(libvmi.WithPersistentVolumeClaim("disk0", "dst"))
			targetOverlay := cbt.GetQCOW2OverlayPath(vmi, &vmi.Spec.Volumes[0])
			domain := domainWith(cbtDisk(dataStore))

			overlays, err := disk.CBTOverlays(vmi, domain)
			Expect(err).ToNot(HaveOccurred())
			Expect(overlays).To(ConsistOf(storage.QCOW2Overlay{Path: targetOverlay, ImagePath: dataPath}))
			Expect(domain.Devices.Disks[0].Source.File.File).To(Equal(targetOverlay))
		},
		Entry("with a filesystem data store", libvirtxml.DomainDiskSource{File: &libvirtxml.DomainDiskSourceFile{File: fsDataPath}}, fsDataPath),
		Entry("with a block data store", libvirtxml.DomainDiskSource{Block: &libvirtxml.DomainDiskSourceBlock{Dev: blkDataPath}}, blkDataPath),
	)

	It("should return the overlay with the size the source recorded for the disk", func() {
		vmi := libvmi.New(libvmi.WithPersistentVolumeClaim("disk0", "dst"))
		domain := domainWith(cbtDisk(libvirtxml.DomainDiskSource{Block: &libvirtxml.DomainDiskSourceBlock{Dev: blkDataPath}}))
		domain.Metadata = &libvirtxml.DomainMetadata{XML: `
    <kubevirt-migration:disks xmlns:kubevirt-migration="http://kubevirt.io/migration">
      <kubevirt-migration:disk name="disk0" size="1073741824"/>
      <kubevirt-migration:disk name="disk1" size="2147483648"/>
    </kubevirt-migration:disks>
  `}

		overlays, err := disk.CBTOverlays(vmi, domain)
		Expect(err).ToNot(HaveOccurred())
		Expect(overlays).To(ConsistOf(storage.QCOW2Overlay{
			Path:      cbt.GetQCOW2OverlayPath(vmi, &vmi.Spec.Volumes[0]),
			ImagePath: blkDataPath,
			Size:      1073741824,
		}))
	})

	It("should fail when the target VMI has no volume for the disk", func() {
		domain := domainWith(cbtDisk(libvirtxml.DomainDiskSource{File: &libvirtxml.DomainDiskSourceFile{File: fsDataPath}}))

		_, err := disk.CBTOverlays(libvmi.New(), domain)
		Expect(err).To(MatchError(ContainSubstring("no target volume")))
	})

	It("should ignore disks without a data store", func() {
		domain := domainWith(libvirtxml.DomainDisk{
			Alias:  &libvirtxml.DomainAlias{Name: "ua-disk0"},
			Source: &libvirtxml.DomainDiskSource{File: &libvirtxml.DomainDiskSourceFile{File: fsDataPath}},
		})

		overlays, err := disk.CBTOverlays(libvmi.New(), domain)
		Expect(err).ToNot(HaveOccurred())
		Expect(overlays).To(BeEmpty())
	})
})
