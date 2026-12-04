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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/compute"
)

var _ = Describe("Graphics Domain Configurator", func() {
	Context("AutoattachGraphicsDevice", func() {
		DescribeTable("should not configure video and VNC when AutoattachGraphicsDevice is false", func(defaultVideoModel string) {
			vmi := libvmi.New(libvmi.WithAutoattachGraphicsDevice(false))

			domain := api.Domain{}
			configurator := compute.NewGraphicsDomainConfigurator(defaultVideoModel, false)
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())

			Expect(domain).To(Equal(api.Domain{}))
		},
			Entry("with default VGA", "vga"),
			Entry("with default virtio", v1.VirtIO),
		)

		DescribeTable("should configure video and VNC", func(defaultVideoModel string, autoAttach *bool, expectedVideo api.Video) {
			vmi := libvmi.New(libvmi.WithUID("test-uid"))
			vmi.Spec.Domain.Devices.AutoattachGraphicsDevice = autoAttach

			domain := api.Domain{}
			configurator := compute.NewGraphicsDomainConfigurator(defaultVideoModel, false)
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())

			expectedDomain := api.Domain{
				Spec: api.DomainSpec{
					Devices: api.Devices{
						Video: []api.Video{expectedVideo},
						Graphics: []api.Graphics{
							{
								Type: "vnc",
								Listen: &api.GraphicsListen{
									Type:   "socket",
									Socket: "/var/run/kubevirt-private/test-uid/virt-vnc",
								},
							},
						},
					},
				},
			}

			Expect(domain).To(Equal(expectedDomain))
		},
			Entry("VGA when AutoattachGraphicsDevice is true", "vga", new(true), newExpectedVGAVideoDevice()),
			Entry("virtio when AutoattachGraphicsDevice is true", v1.VirtIO, new(true), newExpectedVirtioVideoDevice()),
			Entry("VGA when AutoattachGraphicsDevice is nil", "vga", nil, newExpectedVGAVideoDevice()),
			Entry("virtio when AutoattachGraphicsDevice is nil", v1.VirtIO, nil, newExpectedVirtioVideoDevice()),
		)
	})

	Context("Cross-architecture emulation", func() {
		It("should disable graphics when cross-arch emulation is enabled", func() {
			vmi := libvmi.New()
			domain := api.Domain{}
			configurator := compute.NewGraphicsDomainConfigurator("vga", true)
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())

			Expect(domain.Spec.Devices.Graphics).To(BeNil())
			Expect(domain.Spec.Devices.Video).To(BeNil())
		})
	})

	Context("Video device configuration", func() {
		DescribeTable("Should use user-specified video type when provided", func(defaultVideoModel string) {
			vmi := libvmi.New(libvmi.WithVideo("virtio"))
			var domain api.Domain

			configurator := compute.NewGraphicsDomainConfigurator(defaultVideoModel, false)
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())

			expectedDomain := api.Domain{
				Spec: api.DomainSpec{
					Devices: api.Devices{
						Video: []api.Video{
							{
								Model: api.VideoModel{
									Type:  "virtio",
									Heads: new(uint(1)),
									VRam:  new(uint(16384)),
								},
							},
						},
						Graphics: []api.Graphics{
							{
								Type: "vnc",
								Listen: &api.GraphicsListen{
									Type:   "socket",
									Socket: fmt.Sprintf("/var/run/kubevirt-private/%s/virt-vnc", vmi.ObjectMeta.UID),
								},
							},
						},
					},
				},
			}

			Expect(domain).To(Equal(expectedDomain))
		},
			Entry("with default VGA", "vga"),
			Entry("with default Bochs", "bochs"),
			Entry("with default virtio", v1.VirtIO),
		)

		It("should configure default VGA with VRAM", func() {
			vmi := libvmi.New()
			var domain api.Domain

			configurator := compute.NewGraphicsDomainConfigurator("vga", false)
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())

			expectedDomain := api.Domain{
				Spec: api.DomainSpec{
					Devices: api.Devices{
						Video: []api.Video{
							{
								Model: api.VideoModel{
									Type:  "vga",
									Heads: new(uint(1)),
									VRam:  new(uint(16384)),
								},
							},
						},
						Graphics: []api.Graphics{
							{
								Type: "vnc",
								Listen: &api.GraphicsListen{
									Type:   "socket",
									Socket: fmt.Sprintf("/var/run/kubevirt-private/%s/virt-vnc", vmi.ObjectMeta.UID),
								},
							},
						},
					},
				},
			}

			Expect(domain).To(Equal(expectedDomain))
		})

		It("should configure default Bochs without VRAM", func() {
			vmi := libvmi.New()
			var domain api.Domain

			configurator := compute.NewGraphicsDomainConfigurator("bochs", false)
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())

			expectedDomain := api.Domain{
				Spec: api.DomainSpec{
					Devices: api.Devices{
						Video: []api.Video{
							{
								Model: api.VideoModel{
									Type:  "bochs",
									Heads: new(uint(1)),
								},
							},
						},
						Graphics: []api.Graphics{
							{
								Type: "vnc",
								Listen: &api.GraphicsListen{
									Type:   "socket",
									Socket: fmt.Sprintf("/var/run/kubevirt-private/%s/virt-vnc", vmi.ObjectMeta.UID),
								},
							},
						},
					},
				},
			}

			Expect(domain).To(Equal(expectedDomain))
		})
	})
})

func newExpectedVGAVideoDevice() api.Video {
	return api.Video{
		Model: api.VideoModel{
			Type:  "vga",
			Heads: new(uint(1)),
			VRam:  new(uint(16384)),
		},
	}
}

func newExpectedVirtioVideoDevice() api.Video {
	return api.Video{
		Model: api.VideoModel{
			Type:  v1.VirtIO,
			Heads: new(uint(1)),
		},
	}
}
