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

var _ = Describe("Watchdog Domain Configurator", func() {
	DescribeTable("Should not configure watchdog when watchdog is unspecified", func(model string) {
		vmi := libvmi.New()
		var domain api.Domain

		configurator := compute.NewWatchdogDomainConfigurator(model)
		Expect(configurator.Configure(vmi, &domain)).To(Succeed())
		Expect(domain).To(Equal(api.Domain{}))
	},
		Entry("with i6300esb", "i6300esb"),
		Entry("when unsupported", ""),
		Entry("with diag288", "diag288"),
	)

	DescribeTable("should convert the supported watchdog models",
		func(model string, input v1.Watchdog, expectedDevice api.Watchdog) {
			vmi := libvmi.New(withWatchdog(input))
			var domain api.Domain

			configurator := compute.NewWatchdogDomainConfigurator(model)
			Expect(configurator.Configure(vmi, &domain)).To(Succeed())

			expectedDomain := api.Domain{
				Spec: api.DomainSpec{
					Devices: api.Devices{
						Watchdogs: []api.Watchdog{
							expectedDevice,
						},
					},
				},
			}
			Expect(domain).To(Equal(expectedDomain))
		},
		Entry("i6300esb",
			"i6300esb",
			v1.Watchdog{
				Name: "mywatchdog",
				WatchdogDevice: v1.WatchdogDevice{
					I6300ESB: &v1.I6300ESBWatchdog{
						Action: v1.WatchdogActionPoweroff,
					},
				},
			},
			api.Watchdog{
				Alias:  api.NewUserDefinedAlias("mywatchdog"),
				Model:  "i6300esb",
				Action: "poweroff",
			},
		),
		Entry("diag288",
			"diag288",
			v1.Watchdog{
				Name: "diagwatchdog",
				WatchdogDevice: v1.WatchdogDevice{
					Diag288: &v1.Diag288Watchdog{
						Action: v1.WatchdogActionReset,
					},
				},
			},
			api.Watchdog{
				Alias:  api.NewUserDefinedAlias("diagwatchdog"),
				Model:  "diag288",
				Action: "reset",
			},
		),
	)

	DescribeTable("should fail to convert an unsupported or invalid watchdog",
		func(model string, input v1.Watchdog, expectedErrMsg string) {
			vmi := libvmi.New(withWatchdog(input))
			var domain api.Domain

			configurator := compute.NewWatchdogDomainConfigurator(model)
			err := configurator.Configure(vmi, &domain)
			Expect(err).To(MatchError(expectedErrMsg))
		},
		Entry("model not supported",
			"",
			v1.Watchdog{Name: "unsupportedwatchdog"},
			"watchdog is not supported on this architecture",
		),
		Entry("missing I6300ESB watchdog type",
			"i6300esb",
			v1.Watchdog{Name: "emptywatchdog"},
			`watchdog "emptywatchdog" requires type "i6300esb"`,
		),
		Entry("missing Diag288 watchdog type",
			"diag288",
			v1.Watchdog{Name: "diagwatchdog"},
			`watchdog "diagwatchdog" requires type "diag288"`,
		),
	)
})

func withWatchdog(watchdog v1.Watchdog) libvmi.Option {
	return func(vmi *v1.VirtualMachineInstance) {
		vmi.Spec.Domain.Devices.Watchdog = &watchdog
	}
}
