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

const noDefaultInputBus v1.InputBus = ""

var _ = Describe("Input Device Configurator", func() {
	Context("User-specified input devices", func() {
		DescribeTable("should configure user-specified input devices", func(tabletBus, keyboardBus, bus v1.InputBus, expectedModel string) {
			vmi := libvmi.New(libvmi.WithTablet("my-tablet", bus), libvmi.WithAutoattachGraphicsDevice(false))
			var domain api.Domain

			configurator := compute.NewInputDeviceDomainConfigurator(tabletBus, keyboardBus)
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())

			expectedDomain := api.Domain{
				Spec: api.DomainSpec{
					Devices: api.Devices{
						Inputs: []api.Input{
							{
								Type:  "tablet",
								Bus:   bus,
								Alias: api.NewUserDefinedAlias("my-tablet"),
								Model: expectedModel,
							},
						},
					},
				},
			}
			Expect(domain).To(Equal(expectedDomain))
		},
			Entry("with USB bus and no default devices", noDefaultInputBus, noDefaultInputBus, v1.InputBusUSB, ""),
			Entry("with USB bus and a default USB tablet and keyboard", v1.InputBusUSB, v1.InputBusUSB, v1.InputBusUSB, ""),
			Entry("with USB bus and a default virtio keyboard", noDefaultInputBus, v1.InputBusVirtio, v1.InputBusUSB, ""),
			Entry("with virtio bus and no default devices", noDefaultInputBus, noDefaultInputBus, v1.InputBusVirtio, v1.VirtIO),
			Entry("with virtio bus and a default USB tablet and keyboard", v1.InputBusUSB, v1.InputBusUSB, v1.InputBusVirtio, v1.VirtIO),
			Entry("with virtio bus and a default virtio keyboard", noDefaultInputBus, v1.InputBusVirtio, v1.InputBusVirtio, v1.VirtIO),
		)

		DescribeTable("should return error for invalid input devices", func(bus v1.InputBus, deviceType v1.InputType, expectedError string) {
			vmi := libvmi.New()
			vmi.Spec.Domain.Devices.Inputs = []v1.Input{
				{
					Name: "invalid",
					Type: deviceType,
					Bus:  bus,
				},
			}
			var domain api.Domain

			configurator := compute.NewInputDeviceDomainConfigurator("", "")
			err := configurator.Configure(vmi, &domain)
			Expect(err).To(MatchError(ContainSubstring(expectedError)))
		},
			Entry("unsupported bus", v1.InputBus("ps2"), v1.InputTypeTablet, "unsupported bus"),
			Entry("unsupported type", v1.InputBusUSB, v1.InputType("keyboard"), "unsupported type"),
		)
	})

	Context("Default input devices", func() {
		DescribeTable("should add default input devices when AutoattachGraphicsDevice is nil or true",
			func(tabletBus, keyboardBus v1.InputBus, autoattachGraphicsDevice *bool, expectedInputDevices []api.Input) {
				vmi := libvmi.New()
				vmi.Spec.Domain.Devices.AutoattachGraphicsDevice = autoattachGraphicsDevice
				var domain api.Domain

				configurator := compute.NewInputDeviceDomainConfigurator(tabletBus, keyboardBus)
				Expect(configurator.Configure(vmi, &domain)).To(Succeed())

				expectedDomain := api.Domain{Spec: api.DomainSpec{Devices: api.Devices{Inputs: expectedInputDevices}}}
				Expect(domain).To(Equal(expectedDomain))
			},
			Entry("with no defaults when nil", noDefaultInputBus, noDefaultInputBus, nil, nil),
			Entry("with no defaults when true", noDefaultInputBus, noDefaultInputBus, new(true), nil),
			Entry("with a USB tablet and keyboard when nil", v1.InputBusUSB, v1.InputBusUSB, nil, []api.Input{
				{Type: "tablet", Bus: "usb"},
				{Type: "keyboard", Bus: "usb"},
			}),
			Entry("with a USB tablet and keyboard when true", v1.InputBusUSB, v1.InputBusUSB, new(true), []api.Input{
				{Type: "tablet", Bus: "usb"},
				{Type: "keyboard", Bus: "usb"},
			}),
			Entry("with a virtio keyboard when nil", noDefaultInputBus, v1.InputBusVirtio, nil, []api.Input{
				{Type: "keyboard", Bus: "virtio"},
			}),
			Entry("with a virtio keyboard when true", noDefaultInputBus, v1.InputBusVirtio, new(true), []api.Input{
				{Type: "keyboard", Bus: "virtio"},
			}),
		)

		DescribeTable("should not add default input devices when AutoattachGraphicsDevice is false",
			func(tabletBus, keyboardBus v1.InputBus) {
				vmi := libvmi.New()
				vmi.Spec.Domain.Devices.AutoattachGraphicsDevice = new(false)
				var domain api.Domain

				configurator := compute.NewInputDeviceDomainConfigurator(tabletBus, keyboardBus)
				Expect(configurator.Configure(vmi, &domain)).To(Succeed())

				Expect(domain).To(Equal(api.Domain{}))
			},
			Entry("with no defaults", noDefaultInputBus, noDefaultInputBus),
			Entry("with a USB tablet and keyboard", v1.InputBusUSB, v1.InputBusUSB),
			Entry("with a virtio keyboard", noDefaultInputBus, v1.InputBusVirtio),
		)
	})
})
