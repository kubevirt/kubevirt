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

package hostdisk_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/storage/diskimg"
	hostdisk "kubevirt.io/kubevirt/pkg/storage/host-disk"
)

var _ = Describe("HostDisk", func() {
	Describe("Images", func() {
		It("should only return images for DiskOrCreate HostDisks", func() {
			vmi := libvmi.New(
				libvmi.WithHostDisk("exists", "/data/exists/disk.img", v1.HostDiskExists),
				libvmi.WithHostDiskAndCapacity("create", "/data/create/my.img", v1.HostDiskExistsOrCreate, "64Mi"),
				libvmi.WithHostDisk("unknown", "/data/unknown/disk.img", "UnknownType"),
				libvmi.WithPersistentVolumeClaim("pvc", "claim"),
			)

			Expect(hostdisk.Images(vmi)).To(Equal([]diskimg.Image{{
				Dir:  hostdisk.GetMountedHostDiskDir("create"),
				Name: "my.img",
				Size: 64 << 20,
			}}))
		})

		It("should round up a capacity that is not a whole number of bytes", func() {
			vmi := libvmi.New(libvmi.WithHostDiskAndCapacity("create", "/data/create/my.img", v1.HostDiskExistsOrCreate, "1.1Gi"))

			images := hostdisk.Images(vmi)
			Expect(images).To(HaveLen(1))
			Expect(images[0].Size).To(Equal(int64(1181116007)))
		})
	})
})
