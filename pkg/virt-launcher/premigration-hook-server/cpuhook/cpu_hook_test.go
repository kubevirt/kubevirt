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
 */

package cpuhook_test

import (
	"encoding/xml"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"libvirt.org/go/libvirtxml"

	v1 "kubevirt.io/api/core/v1"

	cmdv1 "kubevirt.io/kubevirt/pkg/handler-launcher-com/cmd/v1"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/virt-launcher/premigration-hook-server/cpuhook"
	convertertypes "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/types"
)

var _ = Describe("Premigration Hook Server", func() {
	Context("CPU Dedicated Hook", func() {
		It("should change CPU pinning according to migration metadata", func() {
			domXML := `<domain type="kvm" id="1">
  <name>kubevirt</name>
  <vcpu placement="static">2</vcpu>
  <cputune>
    <vcpupin vcpu="0" cpuset="4"></vcpupin>
    <vcpupin vcpu="1" cpuset="5"></vcpupin>
  </cputune>
</domain>`
			expectedXML := `<domain type="kvm" id="1">
  <name>kubevirt</name>
  <vcpu placement="static">2</vcpu>
  <cputune>
    <vcpupin vcpu="0" cpuset="6"></vcpupin>
    <vcpupin vcpu="1" cpuset="7"></vcpupin>
  </cputune>
  <cpu>
    <topology sockets="1" cores="2" threads="1"></topology>
  </cpu>
</domain>`

			By("creating a VMI with dedicated CPU cores")
			vmi := libvmi.New(
				libvmi.WithName("kubevirt"),
				libvmi.WithNamespace("testns"),
				libvmi.WithCPUCount(2, 0, 0),
				libvmi.WithDedicatedCPUPlacement(),
			)

			By("making up a target topology and CPU set")
			topology := &cmdv1.Topology{NumaCells: []*cmdv1.Cell{{
				Id: 0,
				Cpus: []*cmdv1.CPU{
					{
						Id:       6,
						Siblings: []uint32{6},
					},
					{
						Id:       7,
						Siblings: []uint32{7},
					},
				},
			}}}
			c := &convertertypes.ConverterContext{
				CPUSet:   []int{6, 7},
				Topology: topology,
			}

			By("parsing the input domain XML")
			var domain libvirtxml.Domain
			err := domain.Unmarshal(domXML)
			Expect(err).NotTo(HaveOccurred(), "failed to parse input domain XML")

			By("running the CPU dedicated hook")
			err = cpuhook.CPUDedicatedHook(c, vmi, &domain)
			Expect(err).NotTo(HaveOccurred(), "failed to modify domain")

			By("marshaling the modified domain back to XML")
			newXML, err := domain.Marshal()
			Expect(err).NotTo(HaveOccurred(), "failed to marshal modified domain")

			By("ensuring the generated XML is accurate")
			Expect(newXML).To(MatchXML(expectedXML), "the target XML is not as expected")
		})

		It("should leave the domain features untouched", func() {
			// avic, emsr_bitmap and xmm_input cannot be represented by api.Features
			domXML := `<domain type="kvm" id="1">
  <name>kubevirt</name>
  <vcpu placement="static">2</vcpu>
  <cputune>
    <vcpupin vcpu="0" cpuset="4"></vcpupin>
    <vcpupin vcpu="1" cpuset="5"></vcpupin>
  </cputune>
  <features>
    <hyperv mode="custom">
      <relaxed state="on"/>
      <avic state="on"/>
      <emsr_bitmap state="on"/>
      <xmm_input state="on"/>
    </hyperv>
    <kvm>
      <hint-dedicated state="on"/>
    </kvm>
  </features>
</domain>`
			vmi := libvmi.New(
				libvmi.WithName("kubevirt"),
				libvmi.WithNamespace("testns"),
				libvmi.WithCPUCount(2, 0, 0),
				libvmi.WithDedicatedCPUPlacement(),
				libvmi.WithArchitecture("amd64"),
			)
			c := &convertertypes.ConverterContext{
				CPUSet: []int{6, 7},
				Topology: &cmdv1.Topology{NumaCells: []*cmdv1.Cell{{
					Id:   0,
					Cpus: []*cmdv1.CPU{{Id: 6, Siblings: []uint32{6}}, {Id: 7, Siblings: []uint32{7}}},
				}}},
			}

			var domain, original libvirtxml.Domain
			Expect(domain.Unmarshal(domXML)).To(Succeed())
			Expect(original.Unmarshal(domXML)).To(Succeed())

			Expect(cpuhook.CPUDedicatedHook(c, vmi, &domain)).To(Succeed())

			Expect(domain.Features).To(Equal(original.Features))
		})

		DescribeTable("should pin vCPUs, the emulator thread and IOThreads to the target CPUs",
			func(vmi *v1.VirtualMachineInstance, cpuSet []int, domXML, expectedCPUTune string) {
				domain := runCPUDedicatedHook(vmi, singleCellTopology(cpuSet...), cpuSet, domXML)
				Expect(canonicalXML(domain.CPUTune)).To(Equal(canonicalXML(parseXML[libvirtxml.DomainCPUTune](expectedCPUTune))))
			},
			Entry("with an isolated emulator thread sharing its CPU with the IOThread",
				newDedicatedVMI(2, libvmi.WithIsolateEmulatorThread(), libvmi.WithIOThreadsPolicy(v1.IOThreadsPolicyShared)),
				[]int{2, 3, 4},
				`<domain><iothreads>1</iothreads></domain>`,
				`<cputune>
  <vcpupin vcpu="0" cpuset="2"/>
  <vcpupin vcpu="1" cpuset="3"/>
  <emulatorpin cpuset="4"/>
  <iothreadpin iothread="1" cpuset="4"/>
</cputune>`,
			),
			Entry("with an emulator thread completed to even parity",
				newDedicatedVMI(2, libvmi.WithIsolateEmulatorThread(), libvmi.WithAnnotation(v1.EmulatorThreadCompleteToEvenParity, "")),
				[]int{2, 3, 4, 5},
				`<domain/>`,
				`<cputune>
  <vcpupin vcpu="0" cpuset="2"/>
  <vcpupin vcpu="1" cpuset="3"/>
  <emulatorpin cpuset="4,5"/>
</cputune>`,
			),
			Entry("with at least as many IOThreads as vCPUs",
				newDedicatedVMI(2, libvmi.WithIOThreadsPolicy(v1.IOThreadsPolicyAuto)),
				[]int{2, 3},
				`<domain><iothreads>3</iothreads></domain>`,
				`<cputune>
  <vcpupin vcpu="0" cpuset="2"/>
  <vcpupin vcpu="1" cpuset="3"/>
  <iothreadpin iothread="1" cpuset="3"/>
  <iothreadpin iothread="2" cpuset="2"/>
  <iothreadpin iothread="3" cpuset="3"/>
</cputune>`,
			),
			Entry("with fewer IOThreads than vCPUs",
				newDedicatedVMI(4, libvmi.WithIOThreadsPolicy(v1.IOThreadsPolicyAuto)),
				[]int{2, 3, 4, 5},
				`<domain><iothreads>2</iothreads></domain>`,
				`<cputune>
  <vcpupin vcpu="0" cpuset="2"/>
  <vcpupin vcpu="1" cpuset="3"/>
  <vcpupin vcpu="2" cpuset="4"/>
  <vcpupin vcpu="3" cpuset="5"/>
  <iothreadpin iothread="1" cpuset="2,3"/>
  <iothreadpin iothread="2" cpuset="4,5"/>
</cputune>`,
			),
			Entry("with supplemental pool IOThreads and an isolated emulator thread",
				newDedicatedVMI(2,
					libvmi.WithIsolateEmulatorThread(),
					libvmi.WithIOThreadsPolicy(v1.IOThreadsPolicySupplementalPool),
					libvmi.WithIOThreads(v1.DiskIOThreads{SupplementalPoolThreadCount: pointer.P(uint32(2))}),
				),
				[]int{2, 3, 4, 5, 6},
				`<domain><iothreads>2</iothreads></domain>`,
				`<cputune>
  <vcpupin vcpu="0" cpuset="2"/>
  <vcpupin vcpu="1" cpuset="3"/>
  <emulatorpin cpuset="6"/>
  <iothreadpin iothread="1" cpuset="4"/>
  <iothreadpin iothread="2" cpuset="5"/>
</cputune>`,
			),
			Entry("with hotpluggable sockets, pinning only the enabled vCPUs",
				newDedicatedVMI(1, libvmi.WithCPUCount(1, 1, 2), libvmi.WithMaxSockets(4)),
				[]int{2, 3},
				`<domain>
  <vcpus>
    <vcpu id="0" enabled="yes"/>
    <vcpu id="1" enabled="yes"/>
    <vcpu id="2" enabled="no"/>
    <vcpu id="3" enabled="no"/>
  </vcpus>
</domain>`,
				`<cputune>
  <vcpupin vcpu="0" cpuset="2"/>
  <vcpupin vcpu="1" cpuset="3"/>
</cputune>`,
			),
		)

		Context("with NUMA passthrough", func() {
			const hugepagesDomainXML = `<domain>
  <memoryBacking>
    <hugepages/>
  </memoryBacking>
  <numatune>
    <memory mode="strict" nodeset="5,6"/>
    <memnode cellid="0" mode="strict" nodeset="5"/>
    <memnode cellid="1" mode="strict" nodeset="6"/>
  </numatune>
</domain>`

			newNUMAPassthroughVMI := func() *v1.VirtualMachineInstance {
				return newDedicatedVMI(4,
					libvmi.WithNUMAGuestMappingPassthrough(),
					libvmi.WithHugepages("2Mi"),
					libvmi.WithGuestMemory("128Mi"),
				)
			}

			DescribeTable("should pin the guest NUMA cells' memory to the host NUMA cells of their vCPUs",
				func(topology *cmdv1.Topology, cpuSet []int, expectedNUMATune string) {
					domain := runCPUDedicatedHook(newNUMAPassthroughVMI(), topology, cpuSet, hugepagesDomainXML)
					Expect(canonicalXML(domain.NUMATune)).To(Equal(canonicalXML(parseXML[libvirtxml.DomainNUMATune](expectedNUMATune))))
				},
				Entry("on two host NUMA cells",
					&cmdv1.Topology{NumaCells: []*cmdv1.Cell{
						{Id: 0, Cpus: cpus(2, 3)},
						{Id: 1, Cpus: cpus(4, 5)},
					}},
					[]int{2, 3, 4, 5},
					`<numatune>
  <memory mode="strict" nodeset="0,1"/>
  <memnode cellid="0" mode="strict" nodeset="0"/>
  <memnode cellid="1" mode="strict" nodeset="1"/>
</numatune>`,
				),
				Entry("on the last two of four host NUMA cells",
					&cmdv1.Topology{NumaCells: []*cmdv1.Cell{
						{Id: 0, Cpus: cpus(0, 1)},
						{Id: 1, Cpus: cpus(2, 3)},
						{Id: 2, Cpus: cpus(4, 5)},
						{Id: 3, Cpus: cpus(6, 7)},
					}},
					[]int{4, 5, 6, 7},
					`<numatune>
  <memory mode="strict" nodeset="2,3"/>
  <memnode cellid="0" mode="strict" nodeset="2"/>
  <memnode cellid="1" mode="strict" nodeset="3"/>
</numatune>`,
				),
			)

			It("should fail without hugepages", func() {
				vmi := newDedicatedVMI(2, libvmi.WithNUMAGuestMappingPassthrough())
				c := &convertertypes.ConverterContext{CPUSet: []int{2, 3}, Topology: singleCellTopology(2, 3)}

				Expect(cpuhook.CPUDedicatedHook(c, vmi, &libvirtxml.Domain{})).To(
					MatchError(ContainSubstring("passing through a numa topology is restricted to VMIs with hugepages enabled")))
			})
		})

		It("should keep the source numatune without NUMA passthrough", func() {
			const domXML = `<domain>
  <numatune>
    <memory mode="strict" nodeset="0"/>
  </numatune>
</domain>`
			domain := runCPUDedicatedHook(newDedicatedVMI(2), singleCellTopology(2, 3), []int{2, 3}, domXML)

			Expect(canonicalXML(domain.NUMATune)).To(Equal(canonicalXML(parseXML[libvirtxml.Domain](domXML).NUMATune)))
		})
	})
})

func newDedicatedVMI(cores uint32, opts ...libvmi.Option) *v1.VirtualMachineInstance {
	return libvmi.New(append([]libvmi.Option{
		libvmi.WithName("kubevirt"),
		libvmi.WithNamespace("testns"),
		libvmi.WithCPUCount(cores, 0, 0),
		libvmi.WithDedicatedCPUPlacement(),
	}, opts...)...)
}

func cpus(ids ...int) []*cmdv1.CPU {
	var res []*cmdv1.CPU
	for _, id := range ids {
		res = append(res, &cmdv1.CPU{Id: uint32(id), Siblings: []uint32{uint32(id)}})
	}
	return res
}

func singleCellTopology(ids ...int) *cmdv1.Topology {
	return &cmdv1.Topology{NumaCells: []*cmdv1.Cell{{Id: 0, Cpus: cpus(ids...)}}}
}

func runCPUDedicatedHook(vmi *v1.VirtualMachineInstance, topology *cmdv1.Topology, cpuSet []int, domXML string) *libvirtxml.Domain {
	domain := parseXML[libvirtxml.Domain](domXML)
	c := &convertertypes.ConverterContext{CPUSet: cpuSet, Topology: topology}
	ExpectWithOffset(1, cpuhook.CPUDedicatedHook(c, vmi, domain)).To(Succeed())
	return domain
}

func parseXML[T any](s string) *T {
	var v T
	ExpectWithOffset(1, xml.Unmarshal([]byte(s), &v)).To(Succeed())
	return &v
}

// canonicalXML marshals v so values that only differ in nil and empty
// slices compare equal.
func canonicalXML(v any) string {
	out, err := xml.Marshal(v)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return string(out)
}
