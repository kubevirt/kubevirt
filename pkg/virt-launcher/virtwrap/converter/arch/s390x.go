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
	v1 "kubevirt.io/api/core/v1"
)

// Ensure that there is a compile error should the struct not implement the archConverter interface anymore.
var _ = Converter(&converterS390X{})

type converterS390X struct{}

func (converterS390X) GetArchitecture() string {
	return s390x
}

func (converterS390X) SCSIControllerModel(_ string) string {
	return "virtio-scsi"
}

func (converterS390X) DefaultVideoModel() string {
	return v1.VirtIO
}

func (converterS390X) IsUSBNeeded(_ *v1.VirtualMachineInstance) bool {
	return false
}

func (converterS390X) SupportCPUHotplug() bool {
	return true
}

func (converterS390X) IsSMBiosNeeded() bool {
	return false
}

func (converterS390X) TransitionalModelType(_ bool) string {
	// "virtio-non-transitional" and "virtio-transitional" are both PCI devices, so they don't work on s390x.
	// "virtio" is a generic model that can be either PCI or CCW depending on the machine type
	return "virtio"
}

func (converterS390X) IsROMTuningSupported() bool {
	// s390x does not support setting ROM tuning, as it is for PCI Devices only
	return false
}

func (converterS390X) RequiresMPXCPUValidation() bool {
	// skip the mpx CPU feature validation for anything that is not x86 as it is not supported.
	return false
}

func (converterS390X) ShouldVerboseLogsBeEnabled() bool {
	return false
}

func (converterS390X) HasVMPort() bool {
	return false
}

func (converterS390X) SupportPCIHole64Disabling() bool {
	return false
}

func (converterS390X) SupportPCIePlacement() bool {
	// s390x does not support PCIe topology features used in other architectures.
	// Specifically:
	// - No PCIe root ports
	// - No expander buses
	// - No PCI-based NUMA alignment
	// All devices are attached via zPCI in a flat topology.
	return false
}

func (converterS390X) UseLaunchSecurity() bool {
	// We would want to set launchsecurity with type "s390-pv" here, but this does not work in privileged pod.
	// Instead, virt-launcher will set iommu=on for all devices manually, which is the same action as what libvirt
	// would do when the launchsecurity type is set.
	return false
}

func (converterS390X) IsMemfdSupported() bool {
	// s390x does not support NUMA, and memfd requires a NUMA topology definition.
	return false
}
