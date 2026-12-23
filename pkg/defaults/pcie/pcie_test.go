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

package pcie

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/pointer"
)

var _ = Describe("SupportsPCIeHotplug", func() {
	DescribeTable("should report PCIe hotplug support based on architecture and machine type",
		func(arch string, machineType *string, expected bool) {
			spec := &v1.VirtualMachineInstanceSpec{
				Architecture: arch,
			}
			if machineType != nil {
				spec.Domain.Machine = &v1.Machine{Type: *machineType}
			}
			Expect(SupportsPCIeHotplug(spec)).To(Equal(expected))
		},
		Entry("amd64 with q35", "amd64", pointer.P("pc-q35-3.0"), true),
		Entry("amd64 with no machine type", "amd64", nil, true),
		Entry("amd64 with i440fx", "amd64", pointer.P("pc-i440fx-2.12"), false),
		Entry("arm64 with virt", "arm64", pointer.P("virt"), true),
		Entry("arm64 with versioned virt", "arm64", pointer.P("virt-6.2"), true),
		Entry("arm64 with no machine type", "arm64", nil, true),
		Entry("empty arch with q35", "", pointer.P("pc-q35-3.0"), true),
		Entry("empty arch with no machine type", "", nil, true),
		Entry("s390x", "s390x", nil, false),
		Entry("ppc64le", "ppc64le", nil, false),
	)
})
