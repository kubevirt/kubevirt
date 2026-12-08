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
	"encoding/xml"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/compute"
)

var _ = Describe("Controllers Domain Configurator", func() {
	const (
		usbNeeded                       = true
		pciHole64ConfigurationSupported = true
	)

	DescribeTable("should configure USB and SCSI controllers", func(
		vmi *v1.VirtualMachineInstance,
		isUSBNeeded bool,
		autoThreads int,
		expectedControllers []api.Controller,
	) {
		var domain api.Domain

		Expect(compute.NewControllersDomainConfigurator(
			compute.ControllersWithUSBNeeded(isUSBNeeded),
			compute.ControllersWithSCSIModel("test-model"),
			compute.ControllersWithSCSIIOThreads(uint(autoThreads)),
			compute.ControllersWithUseLaunchSecuritySEV(false),
			compute.ControllersWithUseLaunchSecurityPV(false),
			compute.ControllersWithVirtioSerialModel("virtio-test-model"),
		).Configure(vmi, &domain)).To(Succeed())

		expectedDomain := api.Domain{
			Spec: api.DomainSpec{
				Devices: api.Devices{
					Controllers: expectedControllers,
				},
			},
		}
		Expect(domain).To(Equal(expectedDomain))
	},
		Entry("when USB is NOT needed and disk hotplug is disabled",
			libvmi.New(withHotplugDisabled()),
			!usbNeeded,
			0,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when USB is needed and disk hotplug is disabled",
			libvmi.New(withHotplugDisabled()),
			usbNeeded,
			0,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "qemu-xhci"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when USB is NOT needed and disk hotplug is enabled",
			libvmi.New(),
			!usbNeeded,
			0,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when USB is needed and disk hotplug is enabled",
			libvmi.New(),
			usbNeeded,
			0,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "qemu-xhci"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when VMI has SCSI disk and disk hotplug is disabled",
			libvmi.New(withHotplugDisabled(), libvmi.WithDisk("scsi-disk", v1.DiskBusSCSI)),
			!usbNeeded,
			0,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when VMI has SCSI disk and disk hotplug is enabled",
			libvmi.New(libvmi.WithDisk("scsi-disk", v1.DiskBusSCSI)),
			!usbNeeded,
			0,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when VMI has SCSI disk and USB is needed",
			libvmi.New(libvmi.WithDisk("scsi-disk", v1.DiskBusSCSI)),
			usbNeeded,
			0,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "qemu-xhci"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when VMI has SCSI disk with auto iothread policy and Virtio disk, VMI has 4 IO threads",
			libvmi.New(
				libvmi.WithCPURequest("4"),
				libvmi.WithIOThreadsPolicy(v1.IOThreadsPolicyAuto),
				libvmi.WithDisk("scsi-disk", v1.DiskBusSCSI),
				libvmi.WithDisk("virtio-disk", v1.DiskBusVirtio),
			),
			!usbNeeded,
			4,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model", Driver: &api.ControllerDriver{
					Queues: pointer.P[uint](4), IOThreads: createIOThreadList(4),
				}},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when VMI has SCSI disk with auto iothread policy where total auto threads exceed VMI's virtqueues",
			libvmi.New(
				libvmi.WithCPURequest("2"),
				libvmi.WithIOThreadsPolicy(v1.IOThreadsPolicyAuto),
				libvmi.WithDisk("scsi-disk", v1.DiskBusSCSI),
				libvmi.WithDisk("virtio-disk", v1.DiskBusVirtio),
			),
			!usbNeeded,
			4,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				// we should expect to see the SCSI Drive only gets allocated IOThreads capped at total vCPUS
				{Type: "scsi", Index: "0", Model: "test-model", Driver: &api.ControllerDriver{
					Queues: pointer.P[uint](2), IOThreads: createIOThreadList(2),
				}},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when VMI is using shared iothread policy with SCSI disk and Virtio disks",
			libvmi.New(
				libvmi.WithIOThreadsPolicy(v1.IOThreadsPolicyShared),
				libvmi.WithDisk("scsi-disk", v1.DiskBusSCSI),
				libvmi.WithDisk("virtio-disk1", v1.DiskBusVirtio),
				libvmi.WithDisk("virtio-disk2", v1.DiskBusVirtio),
			),
			!usbNeeded,
			1,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model", Driver: &api.ControllerDriver{
					Queues: pointer.P[uint](1), IOThread: pointer.P[uint](1),
				}},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when VMI has SCSI disk and VMI has no IOThreads",
			libvmi.New(libvmi.WithDisk("scsi-disk", v1.DiskBusSCSI)),
			!usbNeeded,
			0,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
	)

	DescribeTable("should respect block multi-queue settings on the SCSI controller",
		func(setting *bool, totalThreads uint, withPolicy, withIOMMU bool, expectedDriver *api.ControllerDriver) {
			vmi := libvmi.New(
				libvmi.WithDisk("scsi-disk", v1.DiskBusSCSI),
				libvmi.WithCPUCount(1, 2, 3),
			)
			vmi.Spec.Domain.Devices.BlockMultiQueue = setting
			if withPolicy {
				vmi.Spec.Domain.IOThreadsPolicy = new(v1.IOThreadsPolicyAuto)
			}
			var domain api.Domain
			Expect(compute.NewControllersDomainConfigurator(
				compute.ControllersWithSCSIModel("virtio-scsi"),
				compute.ControllersWithSCSIIOThreads(totalThreads),
				compute.ControllersWithUseLaunchSecuritySEV(withIOMMU),
			).Configure(vmi, &domain)).To(Succeed())

			var scsiController api.Controller
			Expect(domain.Spec.Devices.Controllers).To(ContainElement(HaveField("Type", "scsi"), &scsiController))
			Expect(scsiController.Driver).To(Equal(expectedDriver))
		},
		Entry("omitted without IOThreads keeps queues unspecified", nil, uint(0), true, false, nil),
		Entry("true without IOThreads keeps existing queue configuration", new(true), uint(0), true, false, nil),
		Entry("false without IOThreads requests one queue", new(false), uint(0), true, false, &api.ControllerDriver{
			Queues: new(uint(1)),
		}),
		Entry("false caps IOThreads to a single queue", new(false), uint(4), true, false, &api.ControllerDriver{
			Queues: new(uint(1)), IOThread: new(uint(1)),
		}),
		Entry("true retains multiple IOThreads and the complete CPU topology", new(true), uint(4), true, false, &api.ControllerDriver{
			Queues: new(uint(6)), IOThreads: createIOThreadList(4),
		}),
		Entry("omitted retains existing queues and multiple IOThreads", nil, uint(4), true, false, &api.ControllerDriver{
			Queues: new(uint(6)), IOThreads: createIOThreadList(4),
		}),
		Entry("omitted without a policy keeps queues unspecified", nil, uint(4), false, false, nil),
		Entry("true without a policy keeps queues unspecified", new(true), uint(4), false, false, nil),
		Entry("false without a policy requests one queue", new(false), uint(4), false, false, &api.ControllerDriver{
			Queues: new(uint(1)),
		}),
		Entry("omitted preserves IOMMU without adding queues", nil, uint(0), true, true, &api.ControllerDriver{IOMMU: "on"}),
		Entry("true preserves IOMMU without adding queues", new(true), uint(0), true, true, &api.ControllerDriver{IOMMU: "on"}),
		Entry("false preserves IOMMU with a single queue", new(false), uint(0), true, true, &api.ControllerDriver{
			IOMMU: "on", Queues: new(uint(1)),
		}),
		Entry("false preserves IOMMU when capping IOThreads", new(false), uint(4), true, true, &api.ControllerDriver{
			IOMMU: "on", Queues: new(uint(1)), IOThread: new(uint(1)),
		}),
	)

	DescribeTable("should configure PCI controller based on arch support and annotation", func(
		vmi *v1.VirtualMachineInstance,
		supportsPCIHole64Configuration bool,
		expectedControllers []api.Controller,
		expectedSysInfo []api.SysInfo,
	) {
		var domain api.Domain

		configurator := compute.NewControllersDomainConfigurator(
			compute.ControllersWithUSBNeeded(!usbNeeded),
			compute.ControllersWithSCSIModel("test-model"),
			compute.ControllersWithSCSIIOThreads(0),
			compute.ControllersWithUseLaunchSecuritySEV(false),
			compute.ControllersWithUseLaunchSecurityPV(false),
			compute.ControllersWithPCIHole64ConfigurationSupport(supportsPCIHole64Configuration),
			compute.ControllersWithVirtioSerialModel("virtio-test-model"),
		)
		Expect(configurator.Configure(vmi, &domain)).To(Succeed())

		expected := newDomainWithControllers(expectedControllers)
		expected.Spec.SysInfo = expectedSysInfo
		Expect(domain).To(Equal(expected))
	},
		Entry("when arch does not support PCIHole64 disabling, annotation not set",
			libvmi.New(),
			!pciHole64ConfigurationSupported,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			},
			nil),
		Entry("when arch does not support PCIHole64 disabling, annotation set",
			libvmi.New(libvmi.WithAnnotation(v1.DisablePCIHole64, "true")),
			!pciHole64ConfigurationSupported,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			},
			nil),
		Entry("when arch supports PCIHole64 disabling, annotation not set",
			libvmi.New(),
			pciHole64ConfigurationSupported,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			},
			nil),
		Entry("when arch supports PCIHole64 disabling, annotation set to false",
			libvmi.New(libvmi.WithAnnotation(v1.DisablePCIHole64, "false")),
			pciHole64ConfigurationSupported,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			},
			nil),
		Entry("when arch supports PCIHole64 disabling and annotation is true",
			libvmi.New(libvmi.WithAnnotation(v1.DisablePCIHole64, "true")),
			pciHole64ConfigurationSupported,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "pci", Index: "0", Model: "pcie-root", PCIHole64: &api.PCIHole64{Value: 0, Unit: "KiB"}},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			},
			[]api.SysInfo{{Type: "fwcfg", Entries: []api.Entry{{Name: "opt/org.seabios/pci64", Value: "no"}}}}),
	)
	It("should serialize the SeaBIOS fwcfg entry as its own sysinfo element", func() {
		var domain api.Domain

		configurator := compute.NewControllersDomainConfigurator(
			compute.ControllersWithPCIHole64ConfigurationSupport(pciHole64ConfigurationSupported),
		)
		vmi := libvmi.New(libvmi.WithAnnotation(v1.DisablePCIHole64, "true"))
		Expect(configurator.Configure(vmi, &domain)).To(Succeed())

		buf, err := xml.Marshal(domain.Spec)
		Expect(err).ToNot(HaveOccurred())

		Expect(string(buf)).To(ContainSubstring(
			`<sysinfo type="fwcfg"><entry name="opt/org.seabios/pci64">no</entry></sysinfo>`,
		))
	})

	DescribeTable("should configure PCI controller based on passthrough PCI hole64 sizing", func(
		vmi *v1.VirtualMachineInstance,
		passthroughPCIHole64KiB uint,
		expectedControllers []api.Controller,
		expectedSysInfo []api.SysInfo,
	) {
		var domain api.Domain

		configurator := compute.NewControllersDomainConfigurator(
			compute.ControllersWithUSBNeeded(!usbNeeded),
			compute.ControllersWithSCSIModel("test-model"),
			compute.ControllersWithSCSIIOThreads(0),
			compute.ControllersWithUseLaunchSecuritySEV(false),
			compute.ControllersWithUseLaunchSecurityPV(false),
			compute.ControllersWithPCIHole64ConfigurationSupport(pciHole64ConfigurationSupported),
			compute.ControllersWithPassthroughPCIHole64KiB(passthroughPCIHole64KiB),
			compute.ControllersWithVirtioSerialModel("virtio-test-model"),
		)
		Expect(configurator.Configure(vmi, &domain)).To(Succeed())

		expected := newDomainWithControllers(expectedControllers)
		expected.Spec.SysInfo = expectedSysInfo
		Expect(domain).To(Equal(expected))
	},
		Entry("when the passthrough hole size is 0",
			libvmi.New(),
			uint(0),
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}, nil),
		Entry("when the passthrough hole size is above 0",
			libvmi.New(),
			uint(536870912),
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "pci", Index: "0", Model: "pcie-root", PCIHole64: &api.PCIHole64{Value: 536870912, Unit: "KiB"}},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}, nil),
		Entry("when the disable annotation wins over a non-zero passthrough hole size",
			libvmi.New(libvmi.WithAnnotation(v1.DisablePCIHole64, "true")),
			uint(536870912),
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "scsi", Index: "0", Model: "test-model"},
				{Type: "pci", Index: "0", Model: "pcie-root", PCIHole64: &api.PCIHole64{Value: 0, Unit: "KiB"}},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}, []api.SysInfo{{Type: "fwcfg", Entries: []api.Entry{{Name: "opt/org.seabios/pci64", Value: "no"}}}}),
	)

	DescribeTable("should set IOMMU on SCSI and virtio-serial controllers when launch security is active",
		func(useLaunchSecuritySEV, useLaunchSecurityPV bool, vmi *v1.VirtualMachineInstance, autoThreads int, expectedDomain api.Domain) {
			var domain api.Domain

			Expect(compute.NewControllersDomainConfigurator(
				compute.ControllersWithUSBNeeded(false),
				compute.ControllersWithSCSIModel("test-model"),
				compute.ControllersWithSCSIIOThreads(uint(autoThreads)),
				compute.ControllersWithUseLaunchSecuritySEV(useLaunchSecuritySEV),
				compute.ControllersWithUseLaunchSecurityPV(useLaunchSecurityPV),
				compute.ControllersWithVirtioSerialModel("virtio-test-model"),
			).Configure(vmi, &domain)).To(Succeed())

			Expect(domain).To(Equal(expectedDomain))
		},
		Entry("when SEV is active, SCSI and virtio-serial get IOMMU driver",
			true, false,
			libvmi.New(),
			0,
			newDomainWithControllers([]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{
					Type: "scsi", Index: "0", Model: "test-model",
					Driver: &api.ControllerDriver{IOMMU: "on"},
				},
				{
					Type: "virtio-serial", Index: "0", Model: "virtio-test-model",
					Driver: &api.ControllerDriver{IOMMU: "on"},
				},
			})),
		Entry("when PV is active, SCSI and virtio-serial get IOMMU driver",
			false, true,
			libvmi.New(),
			0,
			newDomainWithControllers([]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{
					Type: "scsi", Index: "0", Model: "test-model",
					Driver: &api.ControllerDriver{IOMMU: "on"},
				},
				{
					Type: "virtio-serial", Index: "0", Model: "virtio-test-model",
					Driver: &api.ControllerDriver{IOMMU: "on"},
				},
			})),
		Entry("when SEV is active with SCSI IOThreads, IOMMU is preserved alongside IOThread and Queues",
			true, false,
			libvmi.New(
				libvmi.WithDisk("scsi-disk", v1.DiskBusSCSI),
				libvmi.WithDisk("virtio-disk", v1.DiskBusVirtio),
			),
			4,
			newDomainWithControllers([]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{
					Type: "scsi", Index: "0", Model: "test-model",
					Driver: &api.ControllerDriver{
						IOMMU: "on",
					},
				},
				{
					Type: "virtio-serial", Index: "0", Model: "virtio-test-model",
					Driver: &api.ControllerDriver{IOMMU: "on"},
				},
			})),
	)

	DescribeTable("should configure virtio-serial controller based on serial console setting", func(
		vmiOpts []libvmi.Option,
		expectedControllers []api.Controller,
	) {
		var domain api.Domain

		// withHotplugDisabled() is applied to all entries to prevent the SCSI controller
		// from being added (hotplug enabled triggers SCSI), keeping the test focused on the
		// virtio-serial controller only.
		vmi := libvmi.New(append([]libvmi.Option{withHotplugDisabled()}, vmiOpts...)...)

		configurator := compute.NewControllersDomainConfigurator(
			compute.ControllersWithUSBNeeded(!usbNeeded),
			compute.ControllersWithVirtioSerialModel("virtio-test-model"),
			compute.ControllersWithUseLaunchSecuritySEV(false),
			compute.ControllersWithUseLaunchSecurityPV(false),
		)
		Expect(configurator.Configure(vmi, &domain)).To(Succeed())

		Expect(domain).To(Equal(newDomainWithControllers(expectedControllers)))
	},
		Entry("when serial console is enabled by default (nil)",
			nil,
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when serial console is explicitly enabled",
			[]libvmi.Option{libvmi.WithAutoattachSerialConsole(true)},
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
				{Type: "virtio-serial", Index: "0", Model: "virtio-test-model"},
			}),
		Entry("when serial console is disabled",
			[]libvmi.Option{libvmi.WithAutoattachSerialConsole(false)},
			[]api.Controller{
				{Type: "usb", Index: "0", Model: "none"},
			}),
	)
})

func createIOThreadList(threadRange int) *api.DiskIOThreads {
	iothreads := &api.DiskIOThreads{}
	for id := 1; id <= threadRange; id++ {
		iothreads.IOThread = append(iothreads.IOThread, api.DiskIOThread{Id: uint32(id)})
	}
	return iothreads
}

func newDomainWithControllers(controllers []api.Controller) api.Domain {
	return api.Domain{
		Spec: api.DomainSpec{
			Devices: api.Devices{
				Controllers: controllers,
			},
		},
	}
}

func withHotplugDisabled() libvmi.Option {
	return func(vmi *v1.VirtualMachineInstance) {
		vmi.Spec.Domain.Devices.DisableHotplug = true
	}
}
