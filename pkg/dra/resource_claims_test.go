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

package dra

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8sv1 "k8s.io/api/core/v1"

	v1 "kubevirt.io/api/core/v1"
)

var _ = Describe("ResourceClaims", func() {
	DescribeTable("should convert VMI resourceClaims to Pod resourceClaims",
		func(resourceClaims []v1.VirtualMachineInstanceResourceClaim, expected []k8sv1.PodResourceClaim) {
			Expect(toPodResourceClaims(resourceClaims)).To(Equal(expected))
		},
		Entry("nil resourceClaims",
			nil,
			nil,
		),
		Entry("empty resourceClaims",
			[]v1.VirtualMachineInstanceResourceClaim{},
			nil,
		),
		Entry("direct and template resourceClaims",
			[]v1.VirtualMachineInstanceResourceClaim{
				{
					Name:              "direct-claim",
					ResourceClaimName: new("resource-claim"),
				},
				{
					Name:                      "template-claim",
					ResourceClaimTemplateName: new("resource-claim-template"),
				},
			},
			[]k8sv1.PodResourceClaim{
				{
					Name:              "direct-claim",
					ResourceClaimName: new("resource-claim"),
				},
				{
					Name:                      "template-claim",
					ResourceClaimTemplateName: new("resource-claim-template"),
				},
			},
		),
	)

	Describe("PodResourceClaimsForVMI", func() {
		It("should append generated CPU pod claim when enabled", func() {
			vmi := &v1.VirtualMachineInstance{
				Name: "testvmi", Namespace: "default",
				Spec: v1.VirtualMachineInstanceSpec{
					Domain: v1.DomainSpec{
						CPU: &v1.CPU{DedicatedCPUPlacement: true},
					},
				},
			}
			Expect(PodResourceClaimsForVMI(vmi, true, nil)).To(Equal([]k8sv1.PodResourceClaim{
				{
					Name:              CPUClaimRefName,
					ResourceClaimName: new(CPUResourceClaimName(vmi.Name)),
				},
			}))
		})

		It("should merge referenced user claims with generated CPU claim", func() {
			vmi := &v1.VirtualMachineInstance{
				Name: "testvmi",
				Spec: v1.VirtualMachineInstanceSpec{
					ResourceClaims: []v1.VirtualMachineInstanceResourceClaim{
						{Name: "net-claim", ResourceClaimName: new("net-rc")},
						{Name: "unused-claim", ResourceClaimName: new("unused-rc")},
					},
					Domain: v1.DomainSpec{
						CPU: &v1.CPU{DedicatedCPUPlacement: true},
					},
				},
			}
			containers := []k8sv1.Container{
				containerWithClaims(k8sv1.ResourceClaim{Name: "net-claim"}, k8sv1.ResourceClaim{Name: CPUClaimRefName}),
			}
			Expect(PodResourceClaimsForVMI(vmi, true, containers)).To(Equal([]k8sv1.PodResourceClaim{
				{Name: "net-claim", ResourceClaimName: new("net-rc")},
				{
					Name:              CPUClaimRefName,
					ResourceClaimName: new(CPUResourceClaimName(vmi.Name)),
				},
			}))
		})

		It("should not append CPU claim when generation is disabled", func() {
			vmi := &v1.VirtualMachineInstance{
				Name: "testvmi",
				Spec: v1.VirtualMachineInstanceSpec{
					Domain: v1.DomainSpec{
						CPU: &v1.CPU{DedicatedCPUPlacement: true},
					},
				},
			}
			Expect(PodResourceClaimsForVMI(vmi, false, nil)).To(BeNil())
		})

		DescribeTable("should only declare claims referenced by a container",
			func(containers []k8sv1.Container, expected []k8sv1.PodResourceClaim) {
				vmi := &v1.VirtualMachineInstance{
					Name: "testvmi",
					Spec: v1.VirtualMachineInstanceSpec{
						ResourceClaims: []v1.VirtualMachineInstanceResourceClaim{
							{Name: "direct-claim", ResourceClaimName: new("rc")},
							{Name: "template-claim", ResourceClaimTemplateName: new("rct")},
						},
					},
				}
				Expect(PodResourceClaimsForVMI(vmi, false, containers)).To(Equal(expected))
			},
			Entry("no claim is referenced",
				[]k8sv1.Container{containerWithClaims()},
				nil,
			),
			Entry("several requests of one claim are referenced",
				[]k8sv1.Container{containerWithClaims(
					k8sv1.ResourceClaim{Name: "direct-claim", Request: "req1"},
					k8sv1.ResourceClaim{Name: "direct-claim", Request: "req2"},
				)},
				[]k8sv1.PodResourceClaim{{Name: "direct-claim", ResourceClaimName: new("rc")}},
			),
			Entry("only a sidecar references a claim",
				[]k8sv1.Container{
					containerWithClaims(),
					containerWithClaims(k8sv1.ResourceClaim{Name: "template-claim"}),
				},
				[]k8sv1.PodResourceClaim{{Name: "template-claim", ResourceClaimTemplateName: new("rct")}},
			),
			Entry("claims are referenced in a different order than declared",
				[]k8sv1.Container{
					containerWithClaims(k8sv1.ResourceClaim{Name: "template-claim"}),
					containerWithClaims(k8sv1.ResourceClaim{Name: "direct-claim"}),
				},
				[]k8sv1.PodResourceClaim{
					{Name: "direct-claim", ResourceClaimName: new("rc")},
					{Name: "template-claim", ResourceClaimTemplateName: new("rct")},
				},
			),
		)
	})

	Describe("CPUsFromDRA", func() {
		dedicatedCPUVMI := &v1.VirtualMachineInstance{
			Name: "testvmi",
			Spec: v1.VirtualMachineInstanceSpec{
				Domain: v1.DomainSpec{
					CPU: &v1.CPU{DedicatedCPUPlacement: true},
				},
			},
		}

		It("should report false while the gate is disabled", func() {
			Expect(CPUsFromDRA(dedicatedCPUVMI, false)).To(BeFalse())
		})

		It("should report true for a dedicated CPU VMI while the gate is enabled", func() {
			Expect(CPUsFromDRA(dedicatedCPUVMI, true)).To(BeTrue())
		})

		It("should report false for a shared CPU VMI while the gate is enabled", func() {
			vmi := &v1.VirtualMachineInstance{Name: "testvmi"}
			Expect(CPUsFromDRA(vmi, true)).To(BeFalse())
		})

		It("should report false for NUMA guest mapping passthrough while the gate is enabled", func() {
			vmi := &v1.VirtualMachineInstance{
				Name: "testvmi",
				Spec: v1.VirtualMachineInstanceSpec{
					Domain: v1.DomainSpec{
						CPU: &v1.CPU{
							DedicatedCPUPlacement: true,
							NUMA: &v1.NUMA{
								GuestMappingPassthrough: &v1.NUMAGuestMappingPassthrough{},
							},
						},
					},
				},
			}
			Expect(CPUsFromDRA(vmi, true)).To(BeFalse())
		})
	})

	Describe("PodCPUsFromDRA", func() {
		It("should report false for a nil pod", func() {
			Expect(PodCPUsFromDRA(nil)).To(BeFalse())
		})

		It("should report false for a pod without the CPU claim reference", func() {
			pod := &k8sv1.Pod{
				Spec: k8sv1.PodSpec{
					ResourceClaims: []k8sv1.PodResourceClaim{
						{Name: "net-claim", ResourceClaimName: new("net-rc")},
					},
				},
			}
			Expect(PodCPUsFromDRA(pod)).To(BeFalse())
		})

		It("should report true for a pod declaring the CPU claim reference", func() {
			pod := &k8sv1.Pod{
				Spec: k8sv1.PodSpec{
					ResourceClaims: []k8sv1.PodResourceClaim{
						{Name: "net-claim", ResourceClaimName: new("net-rc")},
						{Name: CPUClaimRefName, ResourceClaimName: new(CPUResourceClaimName("testvmi"))},
					},
				},
			}
			Expect(PodCPUsFromDRA(pod)).To(BeTrue())
		})
	})
})

func containerWithClaims(claims ...k8sv1.ResourceClaim) k8sv1.Container {
	return k8sv1.Container{Resources: k8sv1.ResourceRequirements{Claims: claims}}
}
