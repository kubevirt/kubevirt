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

package compute_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/compute"
)

var _ = Describe("IOMMU Domain Configurator", func() {
	expectIntelIOMMU := []api.IOMMUDevice{{
		Model: "intel",
		Driver: &api.IOMMUDriver{
			IntRemap:    "on",
			CachingMode: "on",
			EIM:         "on",
		},
	}}

	newVMI := func(opts ...libvmi.Option) *v1.VirtualMachineInstance {
		vmi := libvmi.New(opts...)
		vmi.Spec.Domain.Machine = &v1.Machine{Type: "q35"}
		return vmi
	}

	newVMIWithSRIOV := func(opts ...libvmi.Option) *v1.VirtualMachineInstance {
		vmi := newVMI(opts...)
		vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{{
			Name: "sriov",
			InterfaceBindingMethod: v1.InterfaceBindingMethod{
				SRIOV: &v1.InterfaceSRIOV{},
			},
		}}
		return vmi
	}

	configure := func(vmi *v1.VirtualMachineInstance, hotplugSupported bool) *api.Domain {
		domain := &api.Domain{}
		configurator := compute.NewIOMMUDomainConfigurator(
			compute.IOMMUWithHotplugSupported(hotplugSupported),
		)
		Expect(configurator.Configure(vmi, domain)).To(Succeed())
		return domain
	}

	Context("x86 with a q35 machine type", func() {
		DescribeTable("should add an Intel IOMMU with caching mode enabled only when required",
			func(vmi *v1.VirtualMachineInstance, hotplugSupported bool, expectedIOMMU []api.IOMMUDevice) {
				Expect(configure(vmi, hotplugSupported).Spec.Devices.IOMMU).To(Equal(expectedIOMMU))
			},
			Entry("with a PCI host device and a vCPU maximum above 255",
				newVMI(libvmi.WithArchitecture("amd64"), libvmi.WithCPUCount(1, 1, 64), libvmi.WithMaxSockets(256),
					libvmi.WithHostDevice(v1.HostDevice{Name: "hostdev0", DeviceName: "vendor.com/nic"})),
				true, expectIntelIOMMU,
			),
			Entry("with a GPU and a vCPU maximum above 255",
				newVMI(libvmi.WithArchitecture("amd64"), libvmi.WithCPUCount(1, 1, 64), libvmi.WithMaxSockets(256),
					libvmi.WithGPU(v1.GPU{Name: "gpu0", DeviceName: "vendor.com/vgpu"})),
				true, expectIntelIOMMU,
			),
			Entry("with an SR-IOV interface and a vCPU maximum above 255",
				newVMIWithSRIOV(libvmi.WithArchitecture("amd64"), libvmi.WithCPUCount(1, 1, 64), libvmi.WithMaxSockets(256)),
				true, expectIntelIOMMU,
			),
			Entry("with a PCI host device and a vCPU maximum of exactly 255",
				newVMI(libvmi.WithArchitecture("amd64"), libvmi.WithCPUCount(1, 1, 63), libvmi.WithMaxSockets(255),
					libvmi.WithHostDevice(v1.HostDevice{Name: "hostdev0", DeviceName: "vendor.com/nic"})),
				true, nil,
			),
			Entry("with a PCI host device and no CPU hotplug range",
				newVMI(libvmi.WithArchitecture("amd64"), libvmi.WithCPUCount(1, 1, 64),
					libvmi.WithHostDevice(v1.HostDevice{Name: "hostdev0", DeviceName: "vendor.com/nic"})),
				true, nil,
			),
			Entry("without CPU hotplug support, even above 255 total vCPUs",
				newVMI(libvmi.WithArchitecture("amd64"), libvmi.WithCPUCount(1, 1, 64), libvmi.WithMaxSockets(256),
					libvmi.WithHostDevice(v1.HostDevice{Name: "hostdev0", DeviceName: "vendor.com/nic"})),
				false, nil,
			),
			Entry("with a vCPU maximum above 255 but no assignable devices",
				newVMI(libvmi.WithArchitecture("amd64"), libvmi.WithCPUCount(1, 1, 64), libvmi.WithMaxSockets(256)),
				true, nil,
			),
		)
	})

	It("should not add an IOMMU when the machine type is not q35", func() {
		vmi := newVMI(libvmi.WithArchitecture("amd64"), libvmi.WithCPUCount(1, 1, 64), libvmi.WithMaxSockets(256),
			libvmi.WithHostDevice(v1.HostDevice{Name: "hostdev0", DeviceName: "vendor.com/nic"}))
		vmi.Spec.Domain.Machine = &v1.Machine{Type: "pc-i440fx-2.12"}
		Expect(configure(vmi, true).Spec.Devices.IOMMU).To(BeEmpty())
	})

	It("should not add an IOMMU on architectures without Intel IOMMU support", func() {
		vmi := newVMI(libvmi.WithArchitecture("arm64"), libvmi.WithCPUCount(1, 1, 64), libvmi.WithMaxSockets(256),
			libvmi.WithHostDevice(v1.HostDevice{Name: "hostdev0", DeviceName: "vendor.com/nic"}))
		Expect(configure(vmi, true).Spec.Devices.IOMMU).To(BeEmpty())
	})
})
