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

package compute

import (
	"strings"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
)

const (
	// maxVCpusWithoutIommu is the highest vCPU count (including hotpluggable
	// vCPUs) for which libvirt does not implicitly add an Intel IOMMU to an
	// x86 guest. Beyond it, x2APIC requires interrupt remapping and libvirt
	// adds the IOMMU on its own.
	maxVCpusWithoutIommu = 255

	intelIOMMUModel = "intel"
	amd64Arch       = "amd64"

	iommuFeatureOn        = "on"
	q35MachineTypePrefix  = "q35"
	iommuMachineTypeCheck = "pc-q35"
)

// IOMMUDomainConfigurator adds an emulated Intel IOMMU when the guest needs
// one for PCI passthrough.
//
// Libvirt automatically creates an Intel IOMMU for x86 guests whose maximum
// vCPU count (including hotpluggable vCPUs) exceeds 255, because x2APIC
// requires interrupt remapping. QEMU, however, refuses to attach VFIO devices
// to such an IOMMU unless caching mode is enabled, which libvirt does not set
// on the device it creates implicitly. Explicitly requesting the IOMMU with
// caching mode enabled avoids that failure:
//
//	qemu-kvm: We need to set caching-mode=on for intel-iommu to enable
//	device assignment with IOMMU protection.
type IOMMUDomainConfigurator struct {
	hotplugSupported bool
}

type iommuOption func(*IOMMUDomainConfigurator)

func NewIOMMUDomainConfigurator(options ...iommuOption) IOMMUDomainConfigurator {
	var configurator IOMMUDomainConfigurator
	for _, option := range options {
		option(&configurator)
	}
	return configurator
}

func IOMMUWithHotplugSupported(isHotplugSupported bool) iommuOption {
	return func(c *IOMMUDomainConfigurator) {
		c.hotplugSupported = isHotplugSupported
	}
}

func (c IOMMUDomainConfigurator) Configure(vmi *v1.VirtualMachineInstance, domain *api.Domain) error {
	if !c.hotplugSupported || !supportsIntelIOMMU(vmi) || !isQ35MachineType(vmi) || !needsIOMMUForPassthrough(vmi) {
		return nil
	}

	domain.Spec.Devices.IOMMU = []api.IOMMUDevice{{
		Model: intelIOMMUModel,
		Driver: &api.IOMMUDriver{
			IntRemap:    iommuFeatureOn,
			CachingMode: iommuFeatureOn,
			EIM:         iommuFeatureOn,
		},
	}}

	return nil
}

// supportsIntelIOMMU reports whether the guest architecture can use an
// emulated Intel IOMMU. Only x86 provides one; other architectures either have
// no IOMMU to expose or use a different implementation (e.g. ARM SMMUv3).
func supportsIntelIOMMU(vmi *v1.VirtualMachineInstance) bool {
	return vmi.Spec.Architecture == "" || vmi.Spec.Architecture == amd64Arch
}

// isQ35MachineType reports whether the VMI uses a q35 based machine type. An
// empty machine type is not considered: the IOMMU is only requested when the
// chipset is already known to be q35.
func isQ35MachineType(vmi *v1.VirtualMachineInstance) bool {
	if vmi.Spec.Domain.Machine == nil {
		return false
	}
	machineType := vmi.Spec.Domain.Machine.Type
	return machineType == q35MachineTypePrefix || strings.HasPrefix(machineType, iommuMachineTypeCheck)
}

// needsIOMMUForPassthrough reports whether the guest both has devices that
// can be attached behind an emulated IOMMU and a maximum vCPU count that makes
// libvirt add the IOMMU implicitly.
func needsIOMMUForPassthrough(vmi *v1.VirtualMachineInstance) bool {
	if !hasAssignableDevices(vmi) {
		return false
	}
	return maxVCpus(vmi) > maxVCpusWithoutIommu
}

func hasAssignableDevices(vmi *v1.VirtualMachineInstance) bool {
	devices := vmi.Spec.Domain.Devices
	if len(devices.HostDevices) > 0 || len(devices.GPUs) > 0 {
		return true
	}
	for _, iface := range devices.Interfaces {
		if iface.SRIOV != nil {
			return true
		}
	}
	return false
}

// maxVCpus returns the total number of vCPUs the domain can ever reach: the
// boot topology when CPU hotplug is not in use, or the hotplug limit otherwise.
func maxVCpus(vmi *v1.VirtualMachineInstance) uint64 {
	cpu := vmi.Spec.Domain.CPU
	if cpu == nil {
		return 0
	}

	cores := cpu.Cores
	if cores == 0 {
		cores = 1
	}
	threads := cpu.Threads
	if threads == 0 {
		threads = 1
	}

	sockets := cpu.Sockets
	if cpu.MaxSockets > sockets {
		sockets = cpu.MaxSockets
	}
	if sockets == 0 {
		sockets = 1
	}

	return uint64(sockets) * uint64(cores) * uint64(threads)
}
