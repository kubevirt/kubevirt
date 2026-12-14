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

package storage

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"libvirt.org/go/libvirt"
	"libvirt.org/go/libvirtxml"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
)

var _ = Describe("Migration overlay sizes", func() {
	const (
		disk0Size = int64(1073741824)
		disk1Size = int64(2147483648)
	)

	plainDisk := api.Disk{
		Source: api.DiskSource{File: "/disks/disk1/disk.img"},
		Target: api.DiskTarget{Device: "vdb"},
		Alias:  api.NewUserDefinedAlias("disk1"),
	}

	overlayDisk := api.Disk{
		Source: api.DiskSource{
			File:      "/cbt/disk0/overlay.qcow2",
			DataStore: &api.DataStore{Source: &api.DiskSource{Dev: "/dev/disk0"}},
		},
		Target: api.DiskTarget{Device: "vda"},
		Alias:  api.NewUserDefinedAlias("disk0"),
	}

	var (
		mockConn   *cli.MockConnection
		mockDomain *cli.MockVirDomain
	)

	BeforeEach(func() {
		ctrl := gomock.NewController(GinkgoT())
		mockConn = cli.NewMockConnection(ctrl)
		mockDomain = cli.NewMockVirDomain(ctrl)
	})

	It("should record the sizes of the disks that have an overlay on the live domain", func() {
		mockConn.EXPECT().GetDiskSizes().Return(map[string]uint64{"vda": uint64(disk0Size)}, nil)
		mockDomain.EXPECT().SetMetadata(
			libvirt.DOMAIN_METADATA_ELEMENT,
			`<disks><disk name="disk0" size="1073741824"></disk></disks>`,
			"kubevirt-migration",
			"http://kubevirt.io/migration",
			libvirt.DOMAIN_AFFECT_LIVE,
		).Return(nil)

		Expect(RecordMigrationOverlaySizes(mockConn, mockDomain, []api.Disk{overlayDisk, plainDisk})).To(Succeed())
	})

	It("should fail when libvirt doesn't report the size of an overlay", func() {
		mockConn.EXPECT().GetDiskSizes().Return(map[string]uint64{}, nil)

		Expect(RecordMigrationOverlaySizes(mockConn, mockDomain, []api.Disk{overlayDisk})).ToNot(Succeed())
	})

	It("should record nothing without overlays", func() {
		Expect(RecordMigrationOverlaySizes(mockConn, mockDomain, []api.Disk{plainDisk})).To(Succeed())
	})

	It("should read the sizes from a domain as libvirt formats them", func() {
		domain := &libvirtxml.Domain{Metadata: &libvirtxml.DomainMetadata{XML: `
    <kubevirt xmlns="http://kubevirt.io">
      <uid>test-uid</uid>
    </kubevirt>
    <kubevirt-migration:disks xmlns:kubevirt-migration="http://kubevirt.io/migration">
      <kubevirt-migration:disk name="disk0" size="1073741824"/>
      <kubevirt-migration:disk name="disk1" size="2147483648"/>
    </kubevirt-migration:disks>
  `}}

		Expect(MigrationOverlaySizes(domain)).To(Equal(map[string]int64{"disk0": disk0Size, "disk1": disk1Size}))
	})

	It("should read no sizes from a domain that carries none", func() {
		Expect(MigrationOverlaySizes(&libvirtxml.Domain{})).To(BeEmpty())
	})
})
