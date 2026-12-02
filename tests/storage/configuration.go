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
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/tests/console"
	"kubevirt.io/kubevirt/tests/decorators"
	"kubevirt.io/kubevirt/tests/flags"
	"kubevirt.io/kubevirt/tests/framework/kubevirt"
	"kubevirt.io/kubevirt/tests/libnode"
	"kubevirt.io/kubevirt/tests/libvmifact"
	"kubevirt.io/kubevirt/tests/libvmops"
	"kubevirt.io/kubevirt/tests/libwait"
	"kubevirt.io/kubevirt/tests/testsuite"
)

var _ = Describe("[sig-storage] Storage configuration", decorators.SigStorage, decorators.StorageReq, func() {
	var virtClient kubecli.KubevirtClient

	BeforeEach(func() {
		virtClient = kubevirt.Client()
	})

	Context("Block size configuration set", Serial, func() {
		var (
			pvc *k8sv1.PersistentVolumeClaim
			vmi *v1.VirtualMachineInstance
		)

		BeforeEach(func() {
			vmi = nil

			nodeName := libnode.GetNodeNameWithHandler()
			address, device := CreateSCSIDisk(nodeName, []string{
				"sector_size=1024", "physblk_exp=2", "lbpu=1", "unmap_granularity=64",
			})
			DeferCleanup(RemoveSCSIDisk, nodeName, address)

			var (
				pv  *k8sv1.PersistentVolume
				err error
			)
			pv, pvc, err = CreatePVandPVCwithSCSIDisk(nodeName, device, testsuite.GetTestNamespace(nil),
				"scsi-disks-blocksize", "scsipv", "scsipvc")
			if pv != nil {
				DeferCleanup(func() {
					Expect(virtClient.CoreV1().PersistentVolumes().Delete(context.Background(), pv.Name, metav1.DeleteOptions{})).To(Succeed())
				})
			}
			Expect(err).ToNot(HaveOccurred(), "Failed to create PV and PVC for scsi disk")
		})

		AfterEach(func() {
			if vmi == nil {
				return
			}
			err := virtClient.VirtualMachineInstance(vmi.Namespace).Delete(context.Background(), vmi.Name, metav1.DeleteOptions{})
			Expect(err).To(Or(
				Not(HaveOccurred()),
				MatchError(errors.IsNotFound, "errors.IsNotFound"),
			))
			Expect(libwait.WaitForVirtualMachineToDisappearWithTimeout(vmi, 180*time.Second)).To(Succeed())
		})

		It("[test_id:6966]Should expose the volume block sizes to the guest when set to match volume", func() {
			const diskSerial = "matchvolume"
			vmi = libvmifact.NewAlpineWithTestTooling(
				libvmi.WithNamespace(testsuite.GetTestNamespace(nil)),
				libvmi.WithPersistentVolumeClaim("blocksize", pvc.Name,
					libvmi.WithDiskMatchVolumeBlockSize(),
					func(d *v1.Disk) { d.Serial = diskSerial },
				),
			)
			vmi = libvmops.RunVMIAndExpectLaunchIgnoreWarnings(vmi, flags.StartupTimeoutSecondsXLarge())
			Expect(console.LoginToAlpine(vmi)).To(Succeed())

			output, err := console.RunCommandAndStoreOutput(vmi, fmt.Sprintf(
				"lsblk --nodeps -bno log-sec,phy-sec,disc-gran /dev/disk/by-id/virtio-%s",
				diskSerial), 30*time.Second)
			Expect(err).ToNot(HaveOccurred())

			var logical, physical, discard uint
			_, err = fmt.Sscan(output, &logical, &physical, &discard)
			Expect(err).ToNot(HaveOccurred(), "unexpected guest output %q", output)

			Expect(logical).To(Equal(uint(1024)), "logical block size")
			Expect(physical).To(Equal(uint(4096)), "physical block size")
			Expect(discard).To(Equal(uint(65536)), "discard granularity")
		})
	})
})
