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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"libvirt.org/go/libvirtxml"

	cmdv1 "kubevirt.io/kubevirt/pkg/handler-launcher-com/cmd/v1"
	"kubevirt.io/kubevirt/pkg/libvmi"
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
		It("should leave the domain untouched when CPU is not dedicated", func() {
			domXML := `<domain type="kvm" id="1">
  <name>kubevirt</name>
  <vcpu placement="static">2</vcpu>
  <cputune>
    <vcpupin vcpu="0" cpuset="4"></vcpupin>
    <vcpupin vcpu="1" cpuset="5"></vcpupin>
  </cputune>
</domain>`
			vmi := libvmi.New(
				libvmi.WithName("kubevirt"),
				libvmi.WithNamespace("testns"),
				libvmi.WithCPUCount(2, 0, 0),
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
			Expect(domain).To(Equal(original))
		})

		It("should use MaxSockets for topology and vCPU count when set", func() {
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
  <vcpu placement="static">4</vcpu>
  <cputune>
    <vcpupin vcpu="0" cpuset="6"></vcpupin>
    <vcpupin vcpu="1" cpuset="7"></vcpupin>
    <vcpupin vcpu="2" cpuset="8"></vcpupin>
    <vcpupin vcpu="3" cpuset="9"></vcpupin>
  </cputune>
  <cpu>
    <topology sockets="2" cores="2" threads="1"></topology>
  </cpu>
</domain>`
			vmi := libvmi.New(
				libvmi.WithName("kubevirt"),
				libvmi.WithNamespace("testns"),
				libvmi.WithCPUCount(2, 0, 0),
				libvmi.WithDedicatedCPUPlacement(),
			)
			vmi.Spec.Domain.CPU.MaxSockets = 2

			c := &convertertypes.ConverterContext{
				CPUSet: []int{6, 7, 8, 9},
				Topology: &cmdv1.Topology{NumaCells: []*cmdv1.Cell{{
					Id: 0,
					Cpus: []*cmdv1.CPU{
						{Id: 6, Siblings: []uint32{6}},
						{Id: 7, Siblings: []uint32{7}},
						{Id: 8, Siblings: []uint32{8}},
						{Id: 9, Siblings: []uint32{9}},
					},
				}}},
			}

			var domain libvirtxml.Domain
			Expect(domain.Unmarshal(domXML)).To(Succeed())

			Expect(cpuhook.CPUDedicatedHook(c, vmi, &domain)).To(Succeed())

			newXML, err := domain.Marshal()
			Expect(err).NotTo(HaveOccurred())
			Expect(newXML).To(MatchXML(expectedXML))
		})

		It("should preserve existing CPU fields while updating topology", func() {
			domXML := `<domain type="kvm" id="1">
  <name>kubevirt</name>
  <vcpu placement="static">2</vcpu>
  <cputune>
    <vcpupin vcpu="0" cpuset="4"></vcpupin>
    <vcpupin vcpu="1" cpuset="5"></vcpupin>
  </cputune>
  <cpu mode="host-passthrough">
    <topology sockets="1" cores="2" threads="1"></topology>
  </cpu>
</domain>`
			vmi := libvmi.New(
				libvmi.WithName("kubevirt"),
				libvmi.WithNamespace("testns"),
				libvmi.WithCPUCount(2, 0, 0),
				libvmi.WithDedicatedCPUPlacement(),
			)
			c := &convertertypes.ConverterContext{
				CPUSet: []int{6, 7},
				Topology: &cmdv1.Topology{NumaCells: []*cmdv1.Cell{{
					Id:   0,
					Cpus: []*cmdv1.CPU{{Id: 6, Siblings: []uint32{6}}, {Id: 7, Siblings: []uint32{7}}},
				}}},
			}

			var domain libvirtxml.Domain
			Expect(domain.Unmarshal(domXML)).To(Succeed())

			Expect(cpuhook.CPUDedicatedHook(c, vmi, &domain)).To(Succeed())

			Expect(domain.CPU).NotTo(BeNil())
			Expect(domain.CPU.Mode).To(Equal("host-passthrough"))
			Expect(domain.CPU.Topology).NotTo(BeNil())
			Expect(domain.CPU.Topology.Cores).To(Equal(2))
			Expect(domain.CPU.Topology.Sockets).To(Equal(1))
			Expect(domain.CPU.Topology.Threads).To(Equal(1))
		})

		It("should return an error when the target CPUSet does not match requested vCPUs", func() {
			domXML := `<domain type="kvm" id="1">
  <name>kubevirt</name>
  <vcpu placement="static">2</vcpu>
  <cputune>
    <vcpupin vcpu="0" cpuset="4"></vcpupin>
    <vcpupin vcpu="1" cpuset="5"></vcpupin>
  </cputune>
</domain>`
			vmi := libvmi.New(
				libvmi.WithName("kubevirt"),
				libvmi.WithNamespace("testns"),
				libvmi.WithCPUCount(2, 0, 0),
				libvmi.WithDedicatedCPUPlacement(),
			)
			c := &convertertypes.ConverterContext{
				CPUSet: []int{6},
				Topology: &cmdv1.Topology{NumaCells: []*cmdv1.Cell{{
					Id:   0,
					Cpus: []*cmdv1.CPU{{Id: 6, Siblings: []uint32{6}}},
				}}},
			}

			var domain libvirtxml.Domain
			Expect(domain.Unmarshal(domXML)).To(Succeed())

			Expect(cpuhook.CPUDedicatedHook(c, vmi, &domain)).To(HaveOccurred())
		})
	})
})
