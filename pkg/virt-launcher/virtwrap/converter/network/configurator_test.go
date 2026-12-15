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

package network_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/network"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/device"
)

var _ = Describe("Network Domain Configurator", func() {
	const (
		network1Name = "test-network1"
		nad1Name     = "test-nad1"

		tapBasedBindingPluginName = "tap-based-binding"
	)

	const (
		sockets = 2
		cores   = 4
		threads = 2

		expectedQueueCountForVirtio = uint(sockets * cores * threads)
	)

	const virtioModel = "virtio-non-transitional"

	DescribeTable("Should not configure interfaces",
		func(
			vmi *v1.VirtualMachineInstance,
			domainAttachmentByInterfaceName map[string]string,
		) {
			configurator := network.NewDomainConfigurator(
				network.WithDomainAttachmentByInterfaceName(domainAttachmentByInterfaceName),
				network.WithUseLaunchSecuritySEV(false),
				network.WithUseLaunchSecurityPV(false),
				network.WithROMTuningSupport(false),
				network.WithVirtioModel(virtioModel),
			)

			var domain api.Domain
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())
			Expect(domain).To(Equal(api.Domain{}))
		},
		Entry("when no interfaces are specified", libvmi.New(), nil),
		Entry(
			"when only an SR-IOV interface is specified",
			libvmi.New(
				libvmi.WithInterface(libvmi.NewInterface(network1Name, libvmi.WithSRIOVBinding())),
				libvmi.WithNetwork(libvmi.MultusNetwork(network1Name, nad1Name)),
			),
			nil,
		),
		Entry(
			"when an interface using a non-tap binding plugin is specified",
			libvmi.New(
				libvmi.WithInterface(
					libvmi.NewInterface(v1.DefaultPodNetwork().Name, libvmi.WithBindingPlugin(v1.PluginBinding{Name: "passt"})),
				),
				libvmi.WithNetwork(v1.DefaultPodNetwork()),
			),
			nil,
		),
		Entry(
			"when an absent interface is specified",
			libvmi.New(
				libvmi.WithInterface(v1.Interface{Name: network1Name, State: v1.InterfaceStateAbsent}),
				libvmi.WithNetwork(libvmi.MultusNetwork(network1Name, nad1Name)),
			),
			map[string]string{network1Name: string(v1.Tap)},
		),
	)

	DescribeTable("Should configure interfaces with tap-based binding",
		func(vmi *v1.VirtualMachineInstance) {
			networkName := vmi.Spec.Domain.Devices.Interfaces[0].Name
			domainAttachmentByInterfaceName := map[string]string{
				networkName: string(v1.Tap),
			}

			configurator := network.NewDomainConfigurator(
				network.WithDomainAttachmentByInterfaceName(domainAttachmentByInterfaceName),
				network.WithUseLaunchSecuritySEV(false),
				network.WithUseLaunchSecurityPV(false),
				network.WithROMTuningSupport(false),
				network.WithVirtioModel(virtioModel),
			)

			var domain api.Domain
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())

			expectedDomain := newDomainWithIfaces(
				[]api.Interface{
					newDomainInterface(networkName, virtioModel, withTypeEthernet()),
				},
			)
			Expect(domain).To(Equal(expectedDomain))
		},
		Entry(
			"when a primary interface is specified",
			libvmi.New(
				libvmi.WithInterface(libvmi.NewInterface(v1.DefaultPodNetwork().Name, libvmi.WithMasqueradeBinding())),
				libvmi.WithNetwork(v1.DefaultPodNetwork()),
			),
		),
		Entry(
			"when a secondary interface using bridge binding is specified",
			libvmi.New(
				libvmi.WithInterface(libvmi.NewInterface(network1Name, libvmi.WithBridgeBinding())),
				libvmi.WithNetwork(libvmi.MultusNetwork(network1Name, nad1Name)),
			),
		),
		Entry(
			"when an interface using a tap based binding plugin is specified",
			libvmi.New(
				libvmi.WithInterface(
					libvmi.NewInterface(
						network1Name,
						libvmi.WithBindingPlugin(v1.PluginBinding{Name: tapBasedBindingPluginName}),
					),
				),
				libvmi.WithNetwork(libvmi.MultusNetwork(network1Name, nad1Name)),
			),
		),
	)

	It("should configure interface with a PCI address", func() {
		const pciAddress = "0000:81:01.0"

		vmi := libvmi.New(
			libvmi.WithInterface(
				libvmi.NewInterface(network1Name, libvmi.WithBridgeBinding(), libvmi.WithPciAddress(pciAddress)),
			),
			libvmi.WithNetwork(libvmi.MultusNetwork(network1Name, nad1Name)),
		)

		configurator := network.NewDomainConfigurator(
			network.WithDomainAttachmentByInterfaceName(map[string]string{network1Name: string(v1.Tap)}),
			network.WithUseLaunchSecuritySEV(false),
			network.WithUseLaunchSecurityPV(false),
			network.WithROMTuningSupport(false),
			network.WithVirtioModel(virtioModel),
		)

		var domain api.Domain
		Expect(configurator.Configure(vmi, &domain)).To(Succeed())

		expectedAddress, err := device.NewPciAddressField(pciAddress)
		Expect(err).ToNot(HaveOccurred())

		expectedDomain := newDomainWithIfaces([]api.Interface{
			newDomainInterface(network1Name, virtioModel, withTypeEthernet(), withAddress(expectedAddress)),
		})
		Expect(domain).To(Equal(expectedDomain))
	})

	DescribeTable("should configure interface ROM",
		func(romTuningSupported bool, bootOrder *uint, expectedInterface api.Interface) {
			iface := libvmi.NewInterface(network1Name, libvmi.WithBridgeBinding())
			iface.BootOrder = bootOrder

			vmi := libvmi.New(
				libvmi.WithInterface(iface),
				libvmi.WithNetwork(libvmi.MultusNetwork(network1Name, nad1Name)),
			)

			configurator := network.NewDomainConfigurator(
				network.WithDomainAttachmentByInterfaceName(map[string]string{network1Name: string(v1.Tap)}),
				network.WithUseLaunchSecuritySEV(false),
				network.WithUseLaunchSecurityPV(false),
				network.WithROMTuningSupport(romTuningSupported),
				network.WithVirtioModel(virtioModel),
			)

			var domain api.Domain
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())

			expectedDomain := newDomainWithIfaces([]api.Interface{expectedInterface})
			Expect(domain).To(Equal(expectedDomain))
		},
		Entry(
			"disabled when ROM tuning is supported and no boot order is specified",
			true, nil,
			newDomainInterface(network1Name, virtioModel, withTypeEthernet(), withRomDisabled()),
		),
		Entry(
			"left unset when ROM tuning is not supported",
			false, nil,
			newDomainInterface(network1Name, virtioModel, withTypeEthernet()),
		),
		Entry(
			"left unset when a boot order is specified",
			true, new(uint(1)),
			newDomainInterface(network1Name, virtioModel, withTypeEthernet(), withBootOrder(1)),
		),
	)

	It("should disable interface ROM and set IOMMU when launch security is enabled, even with a boot order", func() {
		iface := libvmi.NewInterface(network1Name, libvmi.WithBridgeBinding())
		iface.BootOrder = new(uint(1))

		vmi := libvmi.New(
			libvmi.WithInterface(iface),
			libvmi.WithNetwork(libvmi.MultusNetwork(network1Name, nad1Name)),
		)

		configurator := network.NewDomainConfigurator(
			network.WithDomainAttachmentByInterfaceName(map[string]string{network1Name: string(v1.Tap)}),
			network.WithUseLaunchSecuritySEV(true),
			network.WithUseLaunchSecurityPV(false),
			network.WithROMTuningSupport(true),
			network.WithVirtioModel(virtioModel),
		)

		var domain api.Domain
		Expect(configurator.Configure(vmi, &domain)).To(Succeed())

		expectedDomain := newDomainWithIfaces([]api.Interface{
			newDomainInterface(network1Name, virtioModel, withTypeEthernet(), withBootOrder(1), withRomDisabled(), withIOMMUDriver()),
		})
		Expect(domain).To(Equal(expectedDomain))
	})

	DescribeTable("should configure link state",
		func(linkState v1.InterfaceState, expectedInterface api.Interface) {
			ifaceWithLinkState := libvmi.NewInterface(network1Name, libvmi.WithBridgeBinding(), libvmi.WithState(linkState))

			vmi := libvmi.New(
				libvmi.WithInterface(ifaceWithLinkState),
				libvmi.WithNetwork(libvmi.MultusNetwork(network1Name, nad1Name)),
			)

			configurator := network.NewDomainConfigurator(
				network.WithDomainAttachmentByInterfaceName(map[string]string{network1Name: string(v1.Tap)}),
				network.WithUseLaunchSecuritySEV(false),
				network.WithUseLaunchSecurityPV(false),
				network.WithROMTuningSupport(false),
				network.WithVirtioModel(virtioModel),
			)

			var domain api.Domain
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())

			expectedDomain := newDomainWithIfaces([]api.Interface{expectedInterface})
			Expect(domain).To(Equal(expectedDomain))
		},
		Entry(
			"when link state spec is up",
			v1.InterfaceStateLinkUp,
			newDomainInterface(network1Name, virtioModel, withTypeEthernet()),
		),
		Entry(
			"when link state spec is down",
			v1.InterfaceStateLinkDown,
			newDomainInterface(network1Name, virtioModel, withTypeEthernet(), withLinkState("down")),
		),
	)

	DescribeTable("multi-queue", func(model string, expectedInterface api.Interface) {
		ifaceWithModel := libvmi.NewInterface(network1Name, libvmi.WithBridgeBinding(), libvmi.WithModel(model))

		vmi := libvmi.New(
			libvmi.WithCPUCount(cores, threads, sockets),
			libvmi.WithNetworkInterfaceMultiQueue(true),
			libvmi.WithInterface(ifaceWithModel),
			libvmi.WithNetwork(libvmi.MultusNetwork(network1Name, nad1Name)),
		)

		configurator := network.NewDomainConfigurator(
			network.WithDomainAttachmentByInterfaceName(map[string]string{network1Name: string(v1.Tap)}),
			network.WithUseLaunchSecuritySEV(false),
			network.WithUseLaunchSecurityPV(false),
			network.WithROMTuningSupport(false),
			network.WithVirtioModel(virtioModel),
		)

		var domain api.Domain
		Expect(configurator.Configure(vmi, &domain)).To(Succeed())

		expectedDomain := newDomainWithIfaces([]api.Interface{expectedInterface})
		Expect(domain).To(Equal(expectedDomain))
	},
		Entry(
			"should be configured when model is empty (implicit virtio)",
			"",
			newDomainInterface(network1Name, virtioModel, withTypeEthernet(), withVHostDriver(expectedQueueCountForVirtio)),
		),
		Entry(
			"should be configured when model is virtio",
			v1.VirtIO,
			newDomainInterface(network1Name, virtioModel, withTypeEthernet(), withVHostDriver(expectedQueueCountForVirtio)),
		),
		Entry(
			"should not be configured when model is non-virtio",
			"e1000",
			newDomainInterface(network1Name, "e1000", withTypeEthernet()),
		),
	)

	It("should cap the number of queues to the maximum", func() {
		const (
			capCores   uint32 = 512
			capThreads uint32 = 2
			capSockets uint32 = 1
		)

		ifaceWithModel := libvmi.NewInterface(network1Name, libvmi.WithBridgeBinding(), libvmi.WithModel(v1.VirtIO))

		vmi := libvmi.New(
			libvmi.WithCPUCount(capCores, capThreads, capSockets),
			libvmi.WithNetworkInterfaceMultiQueue(true),
			libvmi.WithInterface(ifaceWithModel),
			libvmi.WithNetwork(libvmi.MultusNetwork(network1Name, nad1Name)),
		)

		configurator := network.NewDomainConfigurator(
			network.WithDomainAttachmentByInterfaceName(map[string]string{network1Name: string(v1.Tap)}),
			network.WithUseLaunchSecuritySEV(false),
			network.WithUseLaunchSecurityPV(false),
			network.WithROMTuningSupport(false),
			network.WithVirtioModel(virtioModel),
		)

		var domain api.Domain
		Expect(configurator.Configure(vmi, &domain)).To(Succeed())

		expectedDomain := newDomainWithIfaces([]api.Interface{
			newDomainInterface(network1Name, virtioModel, withTypeEthernet(), withVHostDriver(uint(network.MultiQueueMaxQueues))),
		})
		Expect(domain).To(Equal(expectedDomain))
	})
})

func newDomainWithIfaces(interfaces []api.Interface) api.Domain {
	return api.Domain{
		Spec: api.DomainSpec{
			Devices: api.Devices{
				Interfaces: interfaces,
			},
		},
	}
}

type option func(iface *api.Interface)

func newDomainInterface(networkName, modelType string, options ...option) api.Interface {
	newIface := api.Interface{
		Alias: api.NewUserDefinedAlias(networkName),
		Model: &api.Model{Type: modelType},
	}

	for _, f := range options {
		f(&newIface)
	}

	return newIface
}

func withTypeEthernet() option {
	return func(iface *api.Interface) {
		iface.Type = "ethernet"
	}
}

func withVHostDriver(queues uint) option {
	return func(iface *api.Interface) {
		iface.Driver = &api.InterfaceDriver{Name: "vhost", Queues: new(queues)}
	}
}

func withLinkState(state string) option {
	return func(iface *api.Interface) {
		iface.LinkState = &api.LinkState{State: state}
	}
}

func withAddress(addr *api.Address) option {
	return func(iface *api.Interface) {
		iface.Address = addr
	}
}

func withRomDisabled() option {
	return func(iface *api.Interface) {
		iface.Rom = &api.Rom{Enabled: "no"}
	}
}

func withBootOrder(order uint) option {
	return func(iface *api.Interface) {
		iface.BootOrder = &api.BootOrder{Order: order}
	}
}

func withIOMMUDriver() option {
	return func(iface *api.Interface) {
		iface.Driver = &api.InterfaceDriver{Name: "vhost", IOMMU: "on"}
	}
}
