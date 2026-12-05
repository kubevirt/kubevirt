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

package hardware

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "kubevirt.io/api/core/v1"
)

var _ = Describe("NVIDIA Grace PCI IDs", func() {
	DescribeTable("detects supported Grace GPU PCI IDs", func(vendorID, deviceID string, expected bool) {
		Expect(IsNVIDIAGraceGPU(vendorID, deviceID)).To(Equal(expected))
	},
		Entry("Grace GPU", "10DE", "2342", true),
		Entry("Grace GPU with sysfs prefixes", "0x10de", "0x2348", true),
		Entry("Grace GPU with mixed case", "10de", "2941", true),
		Entry("GB300 MaxQ GPU", "10DE", "31A1", true),
		Entry("GB300-252 GPU", "10DE", "31C3", true),
		Entry("GB300 GPU", "10DE", "31C2", true),
		Entry("GB300 GPU with sysfs prefixes", "0x10de", "0x31c2", true),
		Entry("non-NVIDIA device with GB300 device ID", "1AF4", "31C2", false),
		Entry("Vera Rubin GPU", "10DE", "3041", true),
		Entry("Vera Rubin GPU alternate PF ID", "10DE", "307f", true),
		Entry("Grace GPU with surrounding spaces", " 10de ", " 2342 ", true),
		Entry("empty vendor", "", "2342", false),
		Entry("empty device", "10DE", "", false),
		Entry("short vendor ID", "10D", "2342", false),
		Entry("long vendor ID", "010DE", "2342", false),
		Entry("short device ID", "10DE", "234", false),
		Entry("long device ID", "10DE", "02342", false),
		Entry("non-Grace NVIDIA GPU", "10DE", "2330", false),
		Entry("non-NVIDIA device", "1AF4", "2342", false),
	)

	DescribeTable("detects NVIDIA PCI vendor IDs", func(vendorID string, expected bool) {
		Expect(IsNVIDIAPCIVendor(vendorID)).To(Equal(expected))
	},
		Entry("uppercase vendor ID", "10DE", true),
		Entry("lowercase vendor ID", "10de", true),
		Entry("sysfs-prefixed vendor ID", "0x10DE", true),
		Entry("surrounding spaces", " 10de ", true),
		Entry("non-NVIDIA vendor ID", "1AF4", false),
		Entry("empty vendor ID", "", false),
		Entry("short vendor ID", "10D", false),
		Entry("long vendor ID", "010DE", false),
	)
	DescribeTable("parses PCI vendor selectors", func(selector string, expectedSelector PCIVendorSelector, expected bool) {
		parsedSelector, ok := ParsePCIVendorSelector(selector)
		Expect(ok).To(Equal(expected))
		if expected {
			Expect(parsedSelector).To(Equal(expectedSelector))
		}
	},
		Entry("exact selector", "10de:2342", PCIVendorSelector{VendorID: "10DE", DeviceID: "2342"}, true),
		Entry("sysfs prefixes", "0x10DE:0x2348", PCIVendorSelector{VendorID: "10DE", DeviceID: "2348"}, true),
		Entry("wildcard device selector", "10de:*", PCIVendorSelector{VendorID: "10DE", DeviceID: "*"}, true),
		Entry("missing separator", "10de2342", PCIVendorSelector{}, false),
		Entry("invalid vendor", "10dg:2342", PCIVendorSelector{}, false),
		Entry("invalid device", "10de:234g", PCIVendorSelector{}, false),
		Entry("short vendor", "10d:2342", PCIVendorSelector{}, false),
		Entry("long device", "10de:02342", PCIVendorSelector{}, false),
	)

	DescribeTable("detects Grace and ambiguous NVIDIA PCI vendor selectors", func(selector string, expectedGrace bool, expectedAmbiguous bool) {
		Expect(IsNVIDIAGracePCIVendorSelector(selector)).To(Equal(expectedGrace))
		Expect(IsAmbiguousNVIDIAPCIVendorSelector(selector)).To(Equal(expectedAmbiguous))
	},
		Entry("Grace GPU selector", "10de:2342", true, false),
		Entry("Grace GPU selector with prefixes", "0x10de:0x2941", true, false),
		Entry("GB200 GPU selector", "10de:2941", true, false),
		Entry("GB300 MaxQ selector", "10de:31a1", true, false),
		Entry("GB300-252 selector", "10de:31c3", true, false),
		Entry("GB300 GPU selector", "10de:31c2", true, false),
		Entry("NVIDIA wildcard selector", "10de:*", false, true),
		Entry("non-Grace NVIDIA selector", "10de:2330", false, false),
		Entry("non-NVIDIA wildcard selector", "1af4:*", false, false),
		Entry("malformed selector", "10de", false, false),
	)

})

var _ = Describe("Configurable Grace PCI IDs", func() {
	It("preserves built-in classification with an empty configuration", func() {
		ids, err := NewGracePCIDeviceIDs(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(ids.Contains("0x10de", "0x2941")).To(BeTrue())
		Expect(ids.Contains("10de", "31c2")).To(BeTrue())
		Expect(ids.Contains("10de", "ffff")).To(BeFalse())
		Expect((GracePCIDeviceIDs{}).MatchesSelector("10de:3041")).To(BeTrue())
	})

	It("uses a normalized union without sharing mutable configuration", func() {
		additional := []string{"10de:ffff", "1af4:abcd"}
		ids, err := NewGracePCIDeviceIDs(additional)
		Expect(err).NotTo(HaveOccurred())
		additional[0] = "10de:fffe"

		Expect(ids.Contains("0x10DE", "0xFFFF")).To(BeTrue())
		Expect(ids.MatchesSelector("10DE:ffff")).To(BeTrue())
		Expect(ids.Contains("1AF4", "ABCD")).To(BeTrue())
		Expect(ids.Contains("1af4", "ffff")).To(BeFalse())
		Expect(ids.Contains("10de", "fffe")).To(BeFalse())
		Expect(ids.MatchesSelector("10de:*")).To(BeFalse())
		Expect(ids.MatchesSelector("10de")).To(BeFalse())
		Expect((GracePCIDeviceIDs{}).Contains("10de", "ffff")).To(BeFalse())

		Expect(ids.IsAmbiguousSelector("10de:*")).To(BeTrue())
		Expect(ids.IsAmbiguousSelector("1af4:*")).To(BeTrue())
		Expect(ids.IsAmbiguousSelector("1af4:abcd")).To(BeFalse())
		Expect(ids.IsAmbiguousSelector("1234:*")).To(BeFalse())

		other, err := NewGracePCIDeviceIDs([]string{"10de:fffe"})
		Expect(err).NotTo(HaveOccurred())
		Expect(other.Contains("10de", "ffff")).To(BeFalse())
		Expect(other.Contains("10de", "fffe")).To(BeTrue())
	})

	DescribeTable("rejects invalid or redundant additional IDs", func(additional []string, message string) {
		_, err := NewGracePCIDeviceIDs(additional)
		Expect(err).To(MatchError(ContainSubstring(message)))
	},
		Entry("built-in", []string{"10de:2941"}, "built-in"),
		Entry("built-in GB300", []string{"10DE:31c3"}, "built-in"),
		Entry("normalized duplicates", []string{"10de:fffe", "10DE:FFFE"}, "duplicates"),
		Entry("wildcard", []string{"10de:*"}, "exact hexadecimal"),
		Entry("empty", []string{""}, "exact hexadecimal"),
		Entry("short", []string{"10de:fff"}, "exact hexadecimal"),
		Entry("prefix", []string{"0x10de:0xffff"}, "exact hexadecimal"),
		Entry("spaces", []string{" 10de:ffff "}, "exact hexadecimal"),
		Entry("subsystem", []string{"10de:ffff:10de:0001"}, "exact hexadecimal"),
		Entry("invalid hex", []string{"10de:gggg"}, "exact hexadecimal"),
	)
})

var _ = Describe("Configurable Grace admission expectations", func() {
	It("keeps existing configuration usable when an ID becomes built in", func() {
		ids, err := GracePCIDeviceIDsForRuntime([]string{"10de:2941", "10de:ffff"})
		Expect(err).NotTo(HaveOccurred())
		Expect(ids.Contains("10de", "2941")).To(BeTrue())
		Expect(ids.Contains("10de", "ffff")).To(BeTrue())
		_, err = NewGracePCIDeviceIDs([]string{"10de:2941", "10de:ffff"})
		Expect(err).To(HaveOccurred())
	})

	It("records only configured and permitted additional devices", func() {
		vmi := &v1.VirtualMachineInstance{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{Devices: v1.Devices{
			GPUs:        []v1.GPU{{Name: "extra", DeviceName: "test/extra"}, {Name: "builtin", DeviceName: "test/builtin"}, {Name: "unpermitted", DeviceName: "test/unpermitted"}},
			HostDevices: []v1.HostDevice{{Name: "extra", DeviceName: "test/extra"}},
		}}}}
		config := &v1.KubeVirtConfiguration{
			GraceIOVirtualization: &v1.GraceIOVirtualizationConfiguration{AdditionalPCIDeviceIDs: []string{"10de:ffff"}},
			PermittedHostDevices:  &v1.PermittedHostDevices{PciHostDevices: []v1.PciHostDevice{{ResourceName: "test/extra", PCIVendorSelector: "10de:ffff"}, {ResourceName: "test/builtin", PCIVendorSelector: "10de:2941"}}},
		}
		requests, err := AdditionalGraceDeviceRequests(vmi, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(requests).To(Equal(map[string]string{"gpu-extra": "10DE:FFFF", "hostdevice-extra": "10DE:FFFF"}))
		vmi.Annotations = map[string]string{v1.GraceAdditionalDeviceAliasesAnnotation: `{"gpu-extra":"10DE:FFFF","hostdevice-extra":"10DE:FFFF"}`}
		recorded, err := GraceAdditionalDeviceRequests(vmi)
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(Equal(requests))
		config.GraceIOVirtualization = nil
		requests, err = AdditionalGraceDeviceRequests(vmi, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(requests).To(BeEmpty())
		recorded, err = GraceAdditionalDeviceRequests(vmi)
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).NotTo(BeEmpty())
	})
	It("rejects configurable resources with multiple PCI identities", func() {
		vmi := &v1.VirtualMachineInstance{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{Devices: v1.Devices{GPUs: []v1.GPU{{Name: "extra", DeviceName: "test/extra"}}}}}}
		config := &v1.KubeVirtConfiguration{
			GraceIOVirtualization: &v1.GraceIOVirtualizationConfiguration{AdditionalPCIDeviceIDs: []string{"10de:ffff"}},
			PermittedHostDevices: &v1.PermittedHostDevices{PciHostDevices: []v1.PciHostDevice{
				{ResourceName: "test/extra", PCIVendorSelector: "10de:ffff"},
				{ResourceName: "test/extra", PCIVendorSelector: "10de:2941"},
			}},
		}
		_, err := AdditionalGraceDeviceRequests(vmi, config)
		Expect(err).To(MatchError(ContainSubstring("must map to one exact PCI identity")))
	})

	DescribeTable("rejects malformed admission expectations", func(value string) {
		vmi := &v1.VirtualMachineInstance{}
		vmi.Annotations = map[string]string{v1.GraceAdditionalDeviceAliasesAnnotation: value}
		_, err := GraceAdditionalDeviceRequests(vmi)
		Expect(err).To(HaveOccurred())
	}, Entry("invalid JSON", "x"), Entry("empty", "{}"), Entry("null", "null"), Entry("unknown alias", `{"gpu-missing":"10DE:FFFF"}`))
})
