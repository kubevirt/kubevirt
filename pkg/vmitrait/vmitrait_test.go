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

package vmitrait_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/resource"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/vmitrait"
)

var _ = Describe("VMI traits", func() {
	DescribeTable("RequiresTunDevice",
		func(vmi *v1.VirtualMachineInstance, expected bool) {
			Expect(vmitrait.RequiresTunDevice(vmi)).To(Equal(expected))
		},
		Entry("pod interface attachment is unspecified", libvmi.New(), true),
		Entry("pod interface attachment is enabled",
			libvmi.New(libvmi.WithAutoAttachPodInterface(true)), true),
		Entry("pod interface attachment is disabled and no interfaces are specified",
			libvmi.New(libvmi.WithAutoAttachPodInterface(false)), false),
		Entry("an interface is specified and pod interface attachment is unspecified",
			libvmi.New(libvmi.WithInterface(v1.Interface{Name: "mynet"})), true),
		Entry("an interface is specified and pod interface attachment is enabled",
			libvmi.New(libvmi.WithInterface(v1.Interface{Name: "mynet"}), libvmi.WithAutoAttachPodInterface(true)), true),
		Entry("an interface is specified and pod interface attachment is disabled",
			libvmi.New(libvmi.WithInterface(v1.Interface{Name: "mynet"}), libvmi.WithAutoAttachPodInterface(false)), true),
	)

	Context("IsNonRoot", func() {
		It("should return false when annotation is absent and RuntimeUser is 0", func() {
			Expect(vmitrait.IsNonRoot(&v1.VirtualMachineInstance{})).To(BeFalse())
		})

		DescribeTable("should return true", func(annotations map[string]string, runtimeUser uint64) {
			vmi := &v1.VirtualMachineInstance{}
			vmi.Annotations = annotations
			vmi.Status.RuntimeUser = runtimeUser
			Expect(vmitrait.IsNonRoot(vmi)).To(BeTrue())
		},
			Entry("when the deprecated non-root annotation is present",
				map[string]string{v1.DeprecatedNonRootVMIAnnotation: ""},
				uint64(0),
			),
			Entry("when RuntimeUser is non-zero",
				nil,
				uint64(107),
			),
			Entry("when both annotation and non-zero RuntimeUser are present",
				map[string]string{v1.DeprecatedNonRootVMIAnnotation: ""},
				uint64(107),
			),
		)
	})

	DescribeTable("RequiresMemoryOverheadReservation",
		func(vmi *v1.VirtualMachineInstance, expected bool) {
			Expect(vmitrait.RequiresMemoryOverheadReservation(vmi)).To(Equal(expected))
		},
		Entry("Domain Memory reference is nil", &v1.VirtualMachineInstance{}, false),
		Entry("ReservedOverhead reference is nil",
			&v1.VirtualMachineInstance{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				Memory: &v1.Memory{},
			}}},
			false,
		),
		Entry("ReservedOverhead reference is empty",
			&v1.VirtualMachineInstance{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				Memory: &v1.Memory{ReservedOverhead: &v1.ReservedOverhead{}},
			}}},
			false,
		),
		Entry("AddedOverhead has a value",
			&v1.VirtualMachineInstance{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				Memory: &v1.Memory{ReservedOverhead: &v1.ReservedOverhead{
					AddedOverhead: new(resource.MustParse("1Gi")),
				}},
			}}},
			true,
		),
	)

	DescribeTable("RequiresLockingMemory",
		func(vmi *v1.VirtualMachineInstance, expected bool) {
			Expect(vmitrait.RequiresLockingMemory(vmi)).To(Equal(expected))
		},
		Entry("Domain Memory reference is nil", &v1.VirtualMachineInstance{}, false),
		Entry("ReservedOverhead reference is nil",
			&v1.VirtualMachineInstance{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				Memory: &v1.Memory{},
			}}},
			false,
		),
		Entry("ReservedOverhead reference is empty",
			&v1.VirtualMachineInstance{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				Memory: &v1.Memory{ReservedOverhead: &v1.ReservedOverhead{}},
			}}},
			false,
		),
		Entry("MemLock is not Required",
			&v1.VirtualMachineInstance{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				Memory: &v1.Memory{ReservedOverhead: &v1.ReservedOverhead{
					MemLock: new(v1.MemLockRequirement(v1.MemLockNotRequired)),
				}},
			}}},
			false,
		),
		Entry("MemLock is Required",
			&v1.VirtualMachineInstance{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				Memory: &v1.Memory{ReservedOverhead: &v1.ReservedOverhead{
					MemLock: new(v1.MemLockRequirement(v1.MemLockRequired)),
				}},
			}}},
			true,
		),
	)

	Context("HasVFIO", func() {
		DescribeTable("should return true when a VFIO device is present", func(vmi *v1.VirtualMachineInstance) {
			Expect(vmitrait.HasVFIO(vmi)).To(BeTrue())
		},
			Entry("with a GPU",
				libvmi.New(libvmi.WithGPU(v1.GPU{Name: "gpu1", DeviceName: "nvidia.com/gpu"})),
			),
			Entry("with a host device",
				libvmi.New(libvmi.WithHostDevice(v1.HostDevice{Name: "dev1", DeviceName: "vendor.com/device"})),
			),
			Entry("with an SRIOV interface",
				libvmi.New(
					libvmi.WithInterface(libvmi.NewInterface("sriov1", libvmi.WithSRIOVBinding())),
					libvmi.WithNetwork(&v1.Network{Name: "sriov1", Multus: &v1.MultusNetwork{NetworkName: "sriov-net"}}),
				),
			),
		)

		It("should return false when no VFIO devices are present", func() {
			Expect(vmitrait.HasVFIO(libvmi.New())).To(BeFalse())
		})
	})

	Context("HasDirectKernelBoot", func() {
		DescribeTable("should report", func(vmi *v1.VirtualMachineInstance, expected bool) {
			Expect(vmitrait.HasDirectKernelBoot(vmi)).To(Equal(expected))
		},
			Entry("true when the kernel-boot container supplies a kernel",
				libvmi.New(libvmi.WithKernelBoot("kernel-image", "/boot/vmlinuz", "/boot/initrd", "")),
				true,
			),
			Entry("true when the kernel-boot container supplies a kernel but no initrd",
				libvmi.New(libvmi.WithKernelBoot("kernel-image", "/boot/vmlinuz", "", "")),
				true,
			),
			Entry("false when the kernel-boot container supplies only an initrd",
				libvmi.New(libvmi.WithKernelBoot("kernel-image", "", "/boot/initrd", "")),
				false,
			),
			Entry("false when the kernel-boot container has no artifact paths",
				libvmi.New(libvmi.WithKernelBootContainer("kernel-image")),
				false,
			),
			Entry("false when the VMI has no kernel boot",
				libvmi.New(),
				false,
			),
			Entry("false when the VMI is nil", nil, false),
		)
	})
})
