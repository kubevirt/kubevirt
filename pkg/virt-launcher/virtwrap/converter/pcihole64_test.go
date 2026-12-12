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

package converter_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/util/hardware"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/arch"
	convertertypes "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/types"
)

// pciHoleTestBARStart is a non-zero placeholder start address: a sysfs
// resource line with a 0 start is treated as an unused BAR slot and skipped.
const pciHoleTestBARStart = uint64(0x100000000)

// 64-bit, prefetchable, memory BAR flags (see PCI64BitPrefetchableBARBytes).
const pciHoleTestBARFlags = uint64(0x0000020c)

// writeCPUInfo points hardware.CPUInfoPath at a fake /proc/cpuinfo so
// host-passthrough tests do not depend on the real test machine's CPU.
func writeCPUInfo(vendorID string, physBits uint64) {
	cpuinfo := fmt.Sprintf("processor\t: 0\nvendor_id\t: %s\naddress sizes\t: %d bits physical, 48 bits virtual\n", vendorID, physBits)
	path := filepath.Join(GinkgoT().TempDir(), "cpuinfo")
	Expect(os.WriteFile(path, []byte(cpuinfo), 0o600)).To(Succeed())
	hardware.CPUInfoPath = path
}

var _ = Describe("passthrough PCI 64-bit hole sizing", func() {
	var devicesPath string

	BeforeEach(func() {
		devicesPath = GinkgoT().TempDir()
		previousPath := hardware.PciBasePath
		hardware.PciBasePath = devicesPath
		DeferCleanup(func() {
			hardware.PciBasePath = previousPath
		})

		previousCPUInfoPath := hardware.CPUInfoPath
		DeferCleanup(func() {
			hardware.CPUInfoPath = previousCPUInfoPath
		})
		// Default to a wide, non-AMD host so host-passthrough tests do not
		// depend on the real test machine's /proc/cpuinfo.
		writeCPUInfo("GenuineIntel", 52)
	})

	writeBAR := func(bdf string, barBytes uint64) {
		devicePath := filepath.Join(devicesPath, bdf)
		Expect(os.MkdirAll(devicePath, 0o700)).To(Succeed())
		end := pciHoleTestBARStart + barBytes - 1
		resource := fmt.Sprintf("0x%016x 0x%016x 0x%08x\n", pciHoleTestBARStart, end, pciHoleTestBARFlags)
		Expect(os.WriteFile(filepath.Join(devicePath, "resource"), []byte(resource), 0o600)).To(Succeed())
	}

	// pciHostDevice builds an api.HostDevice whose Source.Address renders
	// back to bdf via hardware.PCIAddressToString, e.g. "0000:81:00.0".
	pciHostDevice := func(bdf string) api.HostDevice {
		parts := strings.SplitN(bdf, ":", 3)
		slotFunc := strings.SplitN(parts[2], ".", 2)
		return api.HostDevice{
			Type: api.HostDevicePCI,
			Source: api.HostDeviceSource{
				Address: &api.Address{
					Type:     api.AddressPCI,
					Domain:   "0x" + parts[0],
					Bus:      "0x" + parts[1],
					Slot:     "0x" + slotFunc[0],
					Function: "0x" + slotFunc[1],
				},
			},
		}
	}

	convert := func(vmi *v1.VirtualMachineInstance, context *convertertypes.ConverterContext) uint {
		v1.SetObjectDefaults_VirtualMachineInstance(vmi)
		context.HypervisorDeviceAvailable = true
		domain := &api.Domain{}
		Expect(converter.Convert_v1_VirtualMachineInstance_To_api_Domain(vmi, domain, context)).To(Succeed())
		for _, controller := range domain.Spec.Devices.Controllers {
			if controller.Type == "pci" && controller.Model == "pcie-root" {
				Expect(controller.PCIHole64).NotTo(BeNil())
				Expect(controller.PCIHole64.Unit).To(Equal("KiB"))
				Expect(controller.PCIHole64.Value).To(BeNumerically(">", 0))
				return controller.PCIHole64.Value
			}
		}
		return 0
	}

	newContext := func() *convertertypes.ConverterContext {
		return &convertertypes.ConverterContext{Architecture: arch.NewConverter("amd64")}
	}

	It("returns 0 when there are no passthrough devices", func() {
		vmi := libvmi.New()

		Expect(convert(vmi, newContext())).To(Equal(uint(0)))
	})

	It("returns 0 when the required hole fits in QEMU's default", func() {
		writeBAR("0000:81:00.0", 16<<30) // 16 GiB
		vmi := libvmi.New()
		hostDevices := []api.HostDevice{pciHostDevice("0000:81:00.0")}

		context := newContext()
		context.GPUHostDevices = hostDevices
		Expect(convert(vmi, context)).To(Equal(uint(0)))
	})

	DescribeTable("configures the aperture only on supported architectures", func(architecture string, expectedKiB uint) {
		const bdf = "0000:81:00.0"
		writeBAR(bdf, 256<<30)
		vmi := libvmi.New(libvmi.WithCPUModel(v1.CPUModeHostPassthrough))
		context := &convertertypes.ConverterContext{
			Architecture:   arch.NewConverter(architecture),
			GPUHostDevices: []api.HostDevice{pciHostDevice(bdf)},
		}
		Expect(convert(vmi, context)).To(Equal(expectedKiB))
	},
		Entry("amd64", "amd64", uint(512)<<20),
		Entry("arm64", "arm64", uint(0)),
		Entry("s390x", "s390x", uint(0)),
	)

	It("sums BARs across GPU and generic host device lists on a host-passthrough CPU", func() {
		writeBAR("0000:81:00.0", 256<<30)
		writeBAR("0000:82:00.0", 256<<30)
		vmi := libvmi.New(libvmi.WithCPUModel(v1.CPUModeHostPassthrough))
		gpuDevices := []api.HostDevice{pciHostDevice("0000:81:00.0")}
		genericDevices := []api.HostDevice{pciHostDevice("0000:82:00.0")}

		context := newContext()
		context.GPUHostDevices = gpuDevices
		context.GenericHostDevices = genericDevices
		Expect(convert(vmi, context)).To(Equal(uint(1) << 30)) // 1 TiB in KiB
	})

	It("includes SR-IOV host device BARs in the sizing", func() {
		writeBAR("0000:81:00.0", 256<<30)
		writeBAR("0000:83:00.0", 256<<30)
		vmi := libvmi.New(libvmi.WithCPUModel(v1.CPUModeHostPassthrough))
		gpuDevices := []api.HostDevice{pciHostDevice("0000:81:00.0")}
		sriovDevices := []api.HostDevice{pciHostDevice("0000:83:00.0")}

		context := newContext()
		context.GPUHostDevices = gpuDevices
		context.SRIOVDevices = sriovDevices
		Expect(convert(vmi, context)).To(Equal(uint(1) << 30)) // 1 TiB in KiB
	})

	DescribeTable("Q35 aperture address space",
		func(vendor string, physBits uint64, guest, maxGuest string, barGiB uint64, expectedKiB uint) {
			writeCPUInfo(vendor, physBits)
			const bdf = "0000:81:00.0"
			writeBAR(bdf, barGiB<<30)
			vmi := libvmi.New(libvmi.WithCPUModel(v1.CPUModeHostPassthrough), libvmi.WithGuestMemory(guest))
			if maxGuest != "" {
				libvmi.WithMaxGuest(maxGuest)(vmi)
			}
			context := newContext()
			context.GPUHostDevices = []api.HostDevice{pciHostDevice(bdf)}
			Expect(convert(vmi, context)).To(Equal(expectedKiB))
		},
		Entry("rejects an aperture that triggers AMD relocation", "AuthenticAMD", uint64(41), "64Gi", "", uint64(512), uint(0)),
		Entry("fits the same aperture without AMD relocation", "GenuineIntel", uint64(41), "64Gi", "", uint64(512), uint(1)<<30),
		Entry("fits exactly after AMD relocation below the Q35 RAM split", "AuthenticAMD", uint64(41), "2815Mi", "", uint64(512), uint(1)<<30),
		Entry("rejects the relocated aperture at the Q35 RAM split", "AuthenticAMD", uint64(41), "2816Mi", "", uint64(512), uint(0)),
		Entry("rejects the aperture with 512 GiB of RAM", "GenuineIntel", uint64(40), "512Gi", "", uint64(256), uint(0)),
		Entry("fits exactly with 510 GiB of RAM", "GenuineIntel", uint64(40), "510Gi", "", uint64(256), uint(512)<<20),
		Entry("fits at the AMD reserved range boundary", "AuthenticAMD", uint64(40), "498Gi", "", uint64(256), uint(512)<<20),
		Entry("relocates once the aperture reaches the AMD reserved range", "AuthenticAMD", uint64(40), "499Gi", "", uint64(256), uint(0)),
		Entry("fits with hotplug below the Q35 RAM split", "GenuineIntel", uint64(40), "2814Mi", "510Gi", uint64(256), uint(512)<<20),
		Entry("rejects a hotplug reservation at the Q35 RAM split", "GenuineIntel", uint64(40), "2816Mi", "510Gi", uint64(256), uint(0)),
	)

	It("skips the override on a non-host-passthrough CPU when the hole would exceed the default phys-bits", func() {
		writeBAR("0000:81:00.0", 256<<30)
		writeBAR("0000:82:00.0", 256<<30)
		vmi := libvmi.New(libvmi.WithGuestMemory("64Gi"))
		gpuDevices := []api.HostDevice{pciHostDevice("0000:81:00.0")}
		genericDevices := []api.HostDevice{pciHostDevice("0000:82:00.0")}

		context := newContext()
		context.GPUHostDevices = gpuDevices
		context.GenericHostDevices = genericDevices
		Expect(convert(vmi, context)).To(Equal(uint(0)))
	})

	// With 2098 GiB of high RAM and a 1 TiB hole, the aperture ends at
	// 3126 GiB on Intel and 4146 GiB after relocation on AMD. Only the
	// Intel layout fits within the 4 TiB limit.
	It("accounts for the AMD HyperTransport reserved range on a host-passthrough AMD CPU", func() {
		writeCPUInfo("AuthenticAMD", 42)
		writeBAR("0000:81:00.0", 512<<30) // 512 GiB of BARs -> 1 TiB hole
		vmi := libvmi.New(libvmi.WithCPUModel(v1.CPUModeHostPassthrough), libvmi.WithGuestMemory("2100Gi"))
		hostDevices := []api.HostDevice{pciHostDevice("0000:81:00.0")}

		context := newContext()
		context.GPUHostDevices = hostDevices
		Expect(convert(vmi, context)).To(Equal(uint(0)))
	})

	It("does not apply the AMD reserved-range relocation on a host-passthrough Intel CPU", func() {
		writeCPUInfo("GenuineIntel", 42)
		writeBAR("0000:81:00.0", 512<<30) // 512 GiB of BARs -> 1 TiB hole
		vmi := libvmi.New(libvmi.WithCPUModel(v1.CPUModeHostPassthrough), libvmi.WithGuestMemory("2100Gi"))
		hostDevices := []api.HostDevice{pciHostDevice("0000:81:00.0")}

		context := newContext()
		context.GPUHostDevices = hostDevices
		Expect(convert(vmi, context)).To(Equal(uint(1) << 30)) // 1 TiB in KiB
	})

	It("falls back to the default phys-bits when the host CPU cannot be read", func() {
		hardware.CPUInfoPath = filepath.Join(GinkgoT().TempDir(), "does-not-exist")
		writeBAR("0000:81:00.0", 512<<30) // 512 GiB of BARs -> 1 TiB hole
		vmi := libvmi.New(libvmi.WithCPUModel(v1.CPUModeHostPassthrough), libvmi.WithGuestMemory("64Gi"))
		hostDevices := []api.HostDevice{pciHostDevice("0000:81:00.0")}

		// Even before relocation, high RAM ends at 66 GiB. The 1 TiB
		// hole exceeds the fallback 40-bit limit.
		context := newContext()
		context.GPUHostDevices = hostDevices
		Expect(convert(vmi, context)).To(Equal(uint(0)))
	})

	It("ignores mediated devices when sizing the aperture for PCI devices", func() {
		const bdf = "0000:81:00.0"
		writeBAR(bdf, 256<<30)
		vmi := libvmi.New(libvmi.WithCPUModel(v1.CPUModeHostPassthrough))
		context := newContext()
		context.GPUHostDevices = []api.HostDevice{pciHostDevice(bdf)}
		context.GenericHostDevices = []api.HostDevice{{Type: api.HostDeviceMDev}}

		Expect(convert(vmi, context)).To(Equal(uint(512) << 20))
	})

	It("skips the aperture override when any PCI device's BARs cannot be read", func() {
		const bdf = "0000:81:00.0"
		writeBAR(bdf, 256<<30)
		vmi := libvmi.New(libvmi.WithCPUModel(v1.CPUModeHostPassthrough))
		context := newContext()
		context.GPUHostDevices = []api.HostDevice{pciHostDevice(bdf), pciHostDevice("0000:82:00.0")}

		Expect(convert(vmi, context)).To(Equal(uint(0)))
	})

	It("does not report a fit when converting the hole to bytes would overflow uint64", func() {
		vmi := libvmi.New()

		// pciHoleKiB<<10 overflows a uint64 here; a naive comparison would
		// wrap around to a small value and incorrectly report a fit.
		fits, _ := converter.FitsGuestPhysAddressSpace(vmi, uint64(1)<<60)

		Expect(fits).To(BeFalse())
	})

	It("does not report a fit for a hole whose end could overflow uint64", func() {
		// The byte size fits, but adding even the 4 GiB start would wrap.
		fits, _ := converter.FitsGuestPhysAddressSpace(libvmi.New(), (uint64(1)<<54)-1)

		Expect(fits).To(BeFalse())
	})
})
