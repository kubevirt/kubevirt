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
	"errors"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/defaults"
	"kubevirt.io/kubevirt/pkg/util/hardware"
)

var errCPUAndMemoryNotReadyForSnapshot = errors.New("waiting for the running VM configuration")

func cpuAndMemoryReadyForSnapshot(vmi *v1.VirtualMachineInstance) bool {
	if !vmi.IsRunning() {
		return true
	}
	return cpuReadyForSnapshot(vmi) && memoryReadyForSnapshot(vmi)
}

func cpuReadyForSnapshot(vmi *v1.VirtualMachineInstance) bool {
	conditions := controller.NewVirtualMachineInstanceConditionManager()
	if conditions.HasConditionWithStatus(vmi, v1.VirtualMachineInstanceVCPUChange, corev1.ConditionTrue) {
		return false
	}

	if cpu := vmi.Spec.Domain.CPU; cpu != nil && cpu.MaxSockets > 0 {
		current := vmi.Status.CurrentCPUTopology
		if current == nil || current.Sockets != cpu.Sockets {
			return false
		}
	}

	return true
}

func memoryReadyForSnapshot(vmi *v1.VirtualMachineInstance) bool {
	conditions := controller.NewVirtualMachineInstanceConditionManager()
	if conditions.HasConditionWithStatus(vmi, v1.VirtualMachineInstanceMemoryChange, corev1.ConditionTrue) {
		return false
	}

	if specMemory := vmi.Spec.Domain.Memory; specMemory != nil && specMemory.MaxGuest != nil && specMemory.Guest != nil {
		if vmi.Status.Memory == nil || vmi.Status.Memory.GuestRequested == nil || vmi.Status.Memory.GuestRequested.Sign() <= 0 ||
			(!conditions.HasConditionWithStatus(vmi, v1.VirtualMachineInstanceMemoryChange, corev1.ConditionFalse) &&
				!vmi.Status.Memory.GuestRequested.Equal(*specMemory.Guest)) {
			return false
		}
	}

	return true
}

func captureAppliedCPUAndMemory(boot *v1.VirtualMachineSpec, vmi *v1.VirtualMachineInstance) {
	spec := &boot.Template.Spec
	captureAppliedCPU(spec, vmi)
	captureAppliedMemory(spec, vmi)
}

func captureAppliedCPU(spec *v1.VirtualMachineInstanceSpec, vmi *v1.VirtualMachineInstance) {
	if current := vmi.Status.CurrentCPUTopology; current != nil && current.Sockets > 0 {
		base := v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{
			CPU:       spec.Domain.CPU.DeepCopy(),
			Resources: spec.Domain.Resources,
		}}
		defaults.SetDefaultGuestCPUTopology(&base)
		socketsChanged := current.Sockets != max(base.Domain.CPU.Sockets, 1)
		if socketsChanged {
			if spec.Domain.CPU == nil {
				spec.Domain.CPU = &v1.CPU{}
			}
			spec.Domain.CPU.Sockets = current.Sockets
		}
		if spec.Domain.CPU != nil && spec.Domain.CPU.DedicatedCPUPlacement {
			if socketsChanged {
				vcpuCount := *resource.NewQuantity(hardware.GetNumberOfVCPUs(spec.Domain.CPU), resource.DecimalSI)
				if !spec.Domain.Resources.Requests.Cpu().IsZero() {
					spec.Domain.Resources.Requests[corev1.ResourceCPU] = vcpuCount.DeepCopy()
				}
				if !spec.Domain.Resources.Limits.Cpu().IsZero() {
					spec.Domain.Resources.Limits[corev1.ResourceCPU] = vcpuCount.DeepCopy()
				}
			}
		} else {
			copyResourceIfExplicit(spec.Domain.Resources.Requests, vmi.Spec.Domain.Resources.Requests, corev1.ResourceCPU)
			copyResourceIfExplicit(spec.Domain.Resources.Limits, vmi.Spec.Domain.Resources.Limits, corev1.ResourceCPU)
		}
	}
}

func captureAppliedMemory(spec *v1.VirtualMachineInstanceSpec, vmi *v1.VirtualMachineInstance) {
	if memory := vmi.Status.Memory; memory != nil && memory.GuestRequested != nil && memory.GuestRequested.Sign() > 0 {
		if spec.Domain.Memory == nil {
			spec.Domain.Memory = &v1.Memory{}
		}
		guest := memory.GuestRequested.DeepCopy()
		spec.Domain.Memory.Guest = &guest
		copyResourceIfExplicit(spec.Domain.Resources.Requests, vmi.Spec.Domain.Resources.Requests, corev1.ResourceMemory)
		copyResourceIfExplicit(spec.Domain.Resources.Limits, vmi.Spec.Domain.Resources.Limits, corev1.ResourceMemory)
	}
}

func copyResourceIfExplicit(boot, live corev1.ResourceList, name corev1.ResourceName) {
	if value, exists := boot[name]; exists && !value.IsZero() {
		if current, exists := live[name]; exists {
			boot[name] = current.DeepCopy()
		}
	}
}
