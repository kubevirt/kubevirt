/* Licensed under the Apache License, Version 2.0 (the "License");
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
 * Copyright the KubeVirt Authors.
 *
 */

package arch

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
)

var _ = Describe("Arch Converter", func() {
	DescribeTable("Should create a new archConverter for the correct architecture", func(arch string, result Converter) {
		ac := NewConverter(arch)

		Expect(ac).To(Equal(result))
	},
		Entry("amd64", "amd64", converterAMD64{}),
		Entry("arm64", "arm64", converterARM64{}),
		Entry("s390x", "s390x", converterS390X{}),
		Entry("unknown", "unknown", converterAMD64{}),
	)

	Context("IsUSBNeeded on AMD64", func() {
		It("should require a USB controller on amd64 when an input device has an empty bus", func() {
			vmi := libvmi.New()
			vmi.Spec.Domain.Devices.Inputs = []v1.Input{{}}
			ac := NewConverter("amd64")
			Expect(ac.IsUSBNeeded(vmi)).To(BeTrue())
		})
	})

	DescribeTable("HasVMCoreInfo", func(arch string, expected bool) {
		Expect(NewConverter(arch).HasVMCoreInfo()).To(Equal(expected))
	},
		Entry("amd64", "amd64", true),
		Entry("arm64", "arm64", true),
		Entry("s390x", "s390x", false),
	)
})
