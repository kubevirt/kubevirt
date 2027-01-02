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

package snapshot

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1 "kubevirt.io/api/core/v1"
)

var _ = Describe("Applied CPU and memory configuration", func() {
	DescribeTable("waits for live updates to finish", func(
		currentSockets uint32, requestedMemory string,
		changing v1.VirtualMachineInstanceConditionType, changingStatus corev1.ConditionStatus, ready bool,
	) {
		vmi := &v1.VirtualMachineInstance{
			Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				CPU:    &v1.CPU{Sockets: 2, MaxSockets: 4},
				Memory: &v1.Memory{Guest: new(resource.MustParse("4Gi")), MaxGuest: new(resource.MustParse("8Gi"))},
			}},
			Status: v1.VirtualMachineInstanceStatus{
				Phase:              v1.Running,
				CurrentCPUTopology: &v1.CPUTopology{Sockets: currentSockets},
			},
		}
		if requestedMemory != "" {
			vmi.Status.Memory = &v1.MemoryStatus{GuestRequested: new(resource.MustParse(requestedMemory))}
		}
		if changing != "" {
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{{Type: changing, Status: changingStatus}}
		}
		Expect(cpuAndMemoryReadyForSnapshot(vmi)).To(Equal(ready))
	},
		Entry("settled", uint32(2), "4Gi", v1.VirtualMachineInstanceConditionType(""), corev1.ConditionUnknown, true),
		Entry("CPU update pending or retrying after failure", uint32(1), "4Gi",
			v1.VirtualMachineInstanceConditionType(""), corev1.ConditionUnknown, false),
		Entry("memory update pending", uint32(2), "2Gi", v1.VirtualMachineInstanceConditionType(""), corev1.ConditionUnknown, false),
		Entry("memory status missing", uint32(2), "", v1.VirtualMachineInstanceConditionType(""), corev1.ConditionUnknown, false),
		Entry("CPU change condition active", uint32(2), "4Gi", v1.VirtualMachineInstanceVCPUChange, corev1.ConditionTrue, false),
		Entry("memory change condition active", uint32(2), "4Gi", v1.VirtualMachineInstanceMemoryChange, corev1.ConditionTrue, false),
		Entry("memory change failed", uint32(2), "2Gi", v1.VirtualMachineInstanceMemoryChange, corev1.ConditionFalse, true),
		Entry("memory change failed without applied status", uint32(2), "", v1.VirtualMachineInstanceMemoryChange, corev1.ConditionFalse, false),
	)

	It("keeps restart-only fields while capturing applied values and explicit resources", func() {
		boot := &v1.VirtualMachineSpec{Template: &v1.VirtualMachineInstanceTemplateSpec{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
			CPU:    &v1.CPU{Sockets: 1, Cores: 1, Threads: 1, Model: "host-model"},
			Memory: &v1.Memory{Guest: new(resource.MustParse("2Gi"))},
			Resources: v1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("2Gi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("3Gi")},
			},
		}}}}
		vmi := &v1.VirtualMachineInstance{
			Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				CPU:    &v1.CPU{Sockets: 2, Cores: 1, Threads: 1, Model: "pending-model"},
				Memory: &v1.Memory{Guest: new(resource.MustParse("4Gi"))},
				Resources: v1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("300m"), corev1.ResourceMemory: resource.MustParse("4Gi")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("5Gi")},
				},
			}},
			Status: v1.VirtualMachineInstanceStatus{
				CurrentCPUTopology: &v1.CPUTopology{Sockets: 2, Cores: 1, Threads: 1},
				Memory:             &v1.MemoryStatus{GuestRequested: new(resource.MustParse("4Gi"))},
			},
		}
		captureAppliedCPUAndMemory(boot, vmi)
		spec := &boot.Template.Spec
		Expect(spec.Domain.CPU.Sockets).To(Equal(uint32(2)))
		Expect(spec.Domain.CPU.Model).To(Equal("host-model"))
		Expect(spec.Domain.Memory.Guest.Equal(resource.MustParse("4Gi"))).To(BeTrue())
		Expect(spec.Domain.Resources.Requests.Cpu().Equal(resource.MustParse("300m"))).To(BeTrue())
		Expect(spec.Domain.Resources.Requests.Memory().Equal(resource.MustParse("4Gi"))).To(BeTrue())
		Expect(spec.Domain.Resources.Limits.Memory().Equal(resource.MustParse("5Gi"))).To(BeTrue())
		Expect(spec.Domain.Resources.Limits.Cpu().IsZero()).To(BeTrue())
	})

	It("captures the requested guest after a partial memory unplug", func() {
		boot := &v1.VirtualMachineSpec{Template: &v1.VirtualMachineInstanceTemplateSpec{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
			Memory:    &v1.Memory{Guest: new(resource.MustParse("2Gi"))},
			Resources: v1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("3Gi")}},
		}}}}
		vmi := &v1.VirtualMachineInstance{
			Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				Resources: v1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")}},
			}},
			Status: v1.VirtualMachineInstanceStatus{Memory: &v1.MemoryStatus{
				GuestCurrent:   new(resource.MustParse("3584Mi")),
				GuestRequested: new(resource.MustParse("3Gi")),
			}},
		}
		captureAppliedCPUAndMemory(boot, vmi)
		Expect(boot.Template.Spec.Domain.Memory.Guest.Equal(resource.MustParse("3Gi"))).To(BeTrue())
		Expect(boot.Template.Spec.Domain.Resources.Limits.Memory().Equal(resource.MustParse("4Gi"))).To(BeTrue())
	})

	It("captures the applied guest and current host request after failed memory hotplug", func() {
		boot := &v1.VirtualMachineSpec{Template: &v1.VirtualMachineInstanceTemplateSpec{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
			Memory:    &v1.Memory{Guest: new(resource.MustParse("2Gi"))},
			Resources: v1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")}},
		}}}}
		vmi := &v1.VirtualMachineInstance{
			Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				Memory:    &v1.Memory{Guest: new(resource.MustParse("4Gi")), MaxGuest: new(resource.MustParse("8Gi"))},
				Resources: v1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")}},
			}},
			Status: v1.VirtualMachineInstanceStatus{
				Phase:      v1.Running,
				Memory:     &v1.MemoryStatus{GuestRequested: new(resource.MustParse("2Gi")), GuestCurrent: new(resource.MustParse("2Gi"))},
				Conditions: []v1.VirtualMachineInstanceCondition{{Type: v1.VirtualMachineInstanceMemoryChange, Status: corev1.ConditionFalse}},
			},
		}
		Expect(cpuAndMemoryReadyForSnapshot(vmi)).To(BeTrue())
		captureAppliedCPUAndMemory(boot, vmi)
		Expect(boot.Template.Spec.Domain.Memory.Guest.Equal(resource.MustParse("2Gi"))).To(BeTrue())
		Expect(boot.Template.Spec.Domain.Resources.Requests.Memory().Equal(resource.MustParse("4Gi"))).To(BeTrue())
	})

	It("pins omitted guest memory when a failed hotplug changes its default", func() {
		applied := resource.MustParse("2Gi")
		boot := &v1.VirtualMachineSpec{Template: &v1.VirtualMachineInstanceTemplateSpec{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
			Resources: v1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: applied.DeepCopy()}},
		}}}}
		vmi := &v1.VirtualMachineInstance{
			Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				Memory:    &v1.Memory{Guest: new(resource.MustParse("4Gi")), MaxGuest: new(resource.MustParse("8Gi"))},
				Resources: v1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")}},
			}},
			Status: v1.VirtualMachineInstanceStatus{
				Memory: &v1.MemoryStatus{GuestAtBoot: &applied, GuestRequested: &applied},
			},
		}
		captureAppliedCPUAndMemory(boot, vmi)
		Expect(boot.Template.Spec.Domain.Memory.Guest.Equal(applied)).To(BeTrue())
		Expect(boot.Template.Spec.Domain.Resources.Requests.Memory().Equal(resource.MustParse("4Gi"))).To(BeTrue())
	})

	It("normalizes explicit dedicated CPU resources", func() {
		boot := &v1.VirtualMachineSpec{Template: &v1.VirtualMachineInstanceTemplateSpec{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
			CPU: &v1.CPU{Sockets: 1, Cores: 1, Threads: 1, DedicatedCPUPlacement: true},
			Resources: v1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		}}}}
		vmi := &v1.VirtualMachineInstance{Status: v1.VirtualMachineInstanceStatus{CurrentCPUTopology: &v1.CPUTopology{Sockets: 2, Cores: 1, Threads: 1}}}
		captureAppliedCPUAndMemory(boot, vmi)
		Expect(boot.Template.Spec.Domain.Resources.Requests.Cpu().Equal(resource.MustParse("2"))).To(BeTrue())
		Expect(boot.Template.Spec.Domain.Resources.Limits.Cpu().Equal(resource.MustParse("2"))).To(BeTrue())
	})

	It("leaves implicit resource allocations implicit", func() {
		boot := &v1.VirtualMachineSpec{Template: &v1.VirtualMachineInstanceTemplateSpec{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
			CPU:    &v1.CPU{Sockets: 1},
			Memory: &v1.Memory{Guest: new(resource.MustParse("2Gi"))},
		}}}}
		vmi := &v1.VirtualMachineInstance{
			Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{Resources: v1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("300m"), corev1.ResourceMemory: resource.MustParse("4Gi")},
			}}},
			Status: v1.VirtualMachineInstanceStatus{
				CurrentCPUTopology: &v1.CPUTopology{Sockets: 2},
				Memory:             &v1.MemoryStatus{GuestRequested: new(resource.MustParse("4Gi"))},
			},
		}
		captureAppliedCPUAndMemory(boot, vmi)
		Expect(boot.Template.Spec.Domain.CPU.Sockets).To(Equal(uint32(2)))
		Expect(boot.Template.Spec.Domain.Memory.Guest.Equal(resource.MustParse("4Gi"))).To(BeTrue())
		Expect(boot.Template.Spec.Domain.Resources.Requests).To(BeNil())
	})

	It("preserves omitted CPU when the applied values match boot", func() {
		guest := resource.MustParse("128Mi")
		boot := &v1.VirtualMachineSpec{Template: &v1.VirtualMachineInstanceTemplateSpec{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
			Resources: v1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: guest}},
		}}}}
		vmi := &v1.VirtualMachineInstance{Status: v1.VirtualMachineInstanceStatus{
			CurrentCPUTopology: &v1.CPUTopology{Sockets: 1},
			Memory: &v1.MemoryStatus{
				GuestAtBoot:    &guest,
				GuestRequested: &guest,
			},
		}}

		captureAppliedCPUAndMemory(boot, vmi)

		Expect(boot.Template.Spec.Domain.CPU).To(BeNil())
		Expect(boot.Template.Spec.Domain.Memory.Guest.Equal(guest)).To(BeTrue())
		Expect(boot.Template.Spec.Domain.Resources.Requests.Memory().Equal(guest)).To(BeTrue())
	})

	It("preserves implicit CPU and memory until their applied values change", func() {
		bootMemory := resource.MustParse("1Gi")
		maxMemory := resource.MustParse("2Gi")
		boot := &v1.VirtualMachineSpec{Template: &v1.VirtualMachineInstanceTemplateSpec{Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
			Resources: v1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: bootMemory,
			}},
		}}}}
		vmi := &v1.VirtualMachineInstance{
			Spec: v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
				CPU:    &v1.CPU{Sockets: 2, MaxSockets: 4},
				Memory: &v1.Memory{Guest: &bootMemory, MaxGuest: &maxMemory},
				Resources: v1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: bootMemory,
				}},
			}},
			Status: v1.VirtualMachineInstanceStatus{
				CurrentCPUTopology: &v1.CPUTopology{Sockets: 2},
				Memory: &v1.MemoryStatus{
					GuestAtBoot:    &bootMemory,
					GuestRequested: &bootMemory,
				},
			},
		}
		captureAppliedCPUAndMemory(boot, vmi)
		Expect(boot.Template.Spec.Domain.CPU).To(BeNil())
		Expect(boot.Template.Spec.Domain.Memory.Guest.Equal(bootMemory)).To(BeTrue())
		Expect(boot.Template.Spec.Domain.Resources.Requests.Cpu().Equal(resource.MustParse("2"))).To(BeTrue())
		Expect(boot.Template.Spec.Domain.Resources.Requests.Memory().Equal(bootMemory)).To(BeTrue())

		targetMemory := resource.MustParse("1152Mi")
		vmi.Status.CurrentCPUTopology.Sockets = 3
		vmi.Status.Memory.GuestRequested = &targetMemory
		vmi.Spec.Domain.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("3")
		vmi.Spec.Domain.Resources.Requests[corev1.ResourceMemory] = targetMemory
		captureAppliedCPUAndMemory(boot, vmi)
		Expect(boot.Template.Spec.Domain.CPU.Sockets).To(Equal(uint32(3)))
		Expect(boot.Template.Spec.Domain.Memory.Guest.Equal(targetMemory)).To(BeTrue())
		Expect(boot.Template.Spec.Domain.Resources.Requests.Cpu().Equal(resource.MustParse("3"))).To(BeTrue())
		Expect(boot.Template.Spec.Domain.Resources.Requests.Memory().Equal(targetMemory)).To(BeTrue())
	})
})
