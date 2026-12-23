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

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
)

// Ensure that there is a compile error should the struct not implement the archConverter interface anymore.
var _ = Converter(&converterPPC64{})

type converterPPC64 struct{}

func (converterPPC64) GetArchitecture() string {
	return ppc64le
}

func (converterPPC64) SCSIControllerModel(model string) string {
	return model
}

func (converterPPC64) DefaultVideoModel() string {
	// libvirt would otherwise add its implicit ppc64le default (vga), which is not admitted on ppc64le.
	return v1.VirtIO
}

func (converterPPC64) IsUSBNeeded(_ *v1.VirtualMachineInstance) bool {
	// In ppc64le usb devices like mouse / keyboard are set by default,
	// so we can't disable the controller otherwise we run into the following error:
	// "unsupported configuration: USB is disabled for this domain, but USB devices are present in the domain XML"
	return true
}

func (converterPPC64) SupportCPUHotplug() bool {
	return true
}

func (converterPPC64) IsSMBiosNeeded() bool {
	// SMBios option does not work in Power, attempting to set it will result in the following error message:
	// "Option not supported for this target" issued by qemu-system-ppc64, so don't set it in case GOARCH is ppc64le
	return false
}

func (converterPPC64) TransitionalModelType(useVirtioTransitional bool) string {
	return defaultTransitionalModelType(useVirtioTransitional)
}

func (converterPPC64) IsROMTuningSupported() bool {
	return true
}

func (converterPPC64) RequiresMPXCPUValidation() bool {
	// skip the mpx CPU feature validation for anything that is not x86 as it is not supported.
	return false
}

func (converterPPC64) ShouldVerboseLogsBeEnabled() bool {
	return false
}

func (converterPPC64) ShouldDisableLargeDecrementer() bool {
	// QEMU probes /proc/device-tree/cpus/ for large decrementer support, which is masked
	// for unprivileged containers. Disable the capability instead of requiring privileges.
	return true
}

func (converterPPC64) HasVMPort() bool {
	return false
}

func (converterPPC64) SupportPCIHole64Disabling() bool {
	return false
}

func (converterPPC64) SupportPCIePlacement() bool {
	return false
}

func (converterPPC64) IsMemfdSupported() bool {
	return true
}

func (converterPPC64) LaunchSecurity(_ *v1.VirtualMachineInstance) *api.LaunchSecurity {
	return nil
}
