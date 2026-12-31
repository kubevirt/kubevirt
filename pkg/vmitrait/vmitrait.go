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

package vmitrait

import (
	v1 "kubevirt.io/api/core/v1"
)

func IsVMIVirtiofsEnabled(vmi *v1.VirtualMachineInstance) bool {
	if vmi.Spec.Domain.Devices.Filesystems != nil {
		for _, fs := range vmi.Spec.Domain.Devices.Filesystems {
			if fs.Virtiofs != nil {
				return true
			}
		}
	}
	return false
}

func RequiresMemoryOverheadReservation(v *v1.VirtualMachineInstance) bool {
	return v.Spec.Domain.Memory != nil &&
		v.Spec.Domain.Memory.ReservedOverhead != nil &&
		v.Spec.Domain.Memory.ReservedOverhead.AddedOverhead != nil
}

func RequiresLockingMemory(v *v1.VirtualMachineInstance) bool {
	return v.Spec.Domain.Memory != nil &&
		v.Spec.Domain.Memory.ReservedOverhead != nil &&
		v.Spec.Domain.Memory.ReservedOverhead.MemLock != nil &&
		*v.Spec.Domain.Memory.ReservedOverhead.MemLock == v1.MemLockRequired
}

func IsAutoAttachVSOCK(vmi *v1.VirtualMachineInstance) bool {
	return vmi.Spec.Domain.Devices.AutoattachVSOCK != nil && *vmi.Spec.Domain.Devices.AutoattachVSOCK
}

func HasKernelBootContainerImage(vmi *v1.VirtualMachineInstance) bool {
	if vmi == nil {
		return false
	}
	vmiFirmware := vmi.Spec.Domain.Firmware
	if (vmiFirmware == nil) || (vmiFirmware.KernelBoot == nil) || (vmiFirmware.KernelBoot.Container == nil) {
		return false
	}
	return true
}

func HasDirectKernelBoot(vmi *v1.VirtualMachineInstance) bool {
	return HasKernelBootContainerImage(vmi) &&
		vmi.Spec.Domain.Firmware.KernelBoot.Container.KernelPath != ""
}

func IsNonRoot(vmi *v1.VirtualMachineInstance) bool {
	_, ok := vmi.Annotations[v1.DeprecatedNonRootVMIAnnotation]
	nonRoot := vmi.Status.RuntimeUser != 0
	return ok || nonRoot
}

// HasVFIO reports whether the VMI requests any VFIO device.
func HasVFIO(vmi *v1.VirtualMachineInstance) bool {
	return hasHostDev(vmi) || hasGPU(vmi) || hasSRIOV(vmi)
}

func hasHostDev(vmi *v1.VirtualMachineInstance) bool {
	return len(vmi.Spec.Domain.Devices.HostDevices) > 0
}

func hasGPU(vmi *v1.VirtualMachineInstance) bool {
	return len(vmi.Spec.Domain.Devices.GPUs) > 0
}

func hasSRIOV(vmi *v1.VirtualMachineInstance) bool {
	for _, iface := range vmi.Spec.Domain.Devices.Interfaces {
		if iface.SRIOV != nil {
			return true
		}
	}
	return false
}

// HasDeclarativeVMStateSpec reports whether the VMI spec defines declarative VM state.
func HasDeclarativeVMStateSpec(spec *v1.VirtualMachineInstanceSpec) bool {
	state := spec.VirtualMachineState
	return state != nil && (state.VolumeClaimTemplate != nil || state.Source != nil)
}

// HasTPMDevice reports whether the VMI spec has a TPM device enabled.
func HasTPMDevice(vmiSpec *v1.VirtualMachineInstanceSpec) bool {
	return vmiSpec.Domain.Devices.TPM != nil &&
		(vmiSpec.Domain.Devices.TPM.Enabled == nil || *vmiSpec.Domain.Devices.TPM.Enabled)
}

// HasPersistentTPMDevice reports whether the VMI spec has a persistent TPM device enabled.
func HasPersistentTPMDevice(vmiSpec *v1.VirtualMachineInstanceSpec) bool {
	if !HasTPMDevice(vmiSpec) {
		return false
	}
	persistent := vmiSpec.Domain.Devices.TPM.Persistent
	// A declarative state PVC implies TPM state is kept unless explicitly opted out.
	if HasDeclarativeVMStateSpec(vmiSpec) {
		return persistent == nil || *persistent
	}
	return persistent != nil && *persistent
}
