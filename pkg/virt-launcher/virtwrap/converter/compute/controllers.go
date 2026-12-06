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
	"slices"
	"strings"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/iothreads"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/vcpu"
)

type ControllersDomainConfigurator struct {
	isUSBNeeded               bool
	scsiModel                 string
	useLaunchSecuritySEV      bool
	useLaunchSecurityPV       bool
	supportPCIHole64Disabling bool
	virtioSerialModel         string
	scsiMultiIOThreadEnabled  bool
}

type controllersOption func(*ControllersDomainConfigurator)

func NewControllersDomainConfigurator(options ...controllersOption) ControllersDomainConfigurator {
	var configurator ControllersDomainConfigurator

	for _, f := range options {
		f(&configurator)
	}

	return configurator
}

func (c ControllersDomainConfigurator) Configure(vmi *v1.VirtualMachineInstance, domain *api.Domain) error {
	domain.Spec.Devices.Controllers = append(domain.Spec.Devices.Controllers, newUSBController(c.isUSBNeeded))

	var controllerDriver *api.ControllerDriver
	if c.useLaunchSecuritySEV || c.useLaunchSecurityPV {
		controllerDriver = &api.ControllerDriver{
			IOMMU: "on",
		}
	}

	if requiresSCSIController(vmi) {
		scsiControllerDriver := c.configureSCSIControllerDriver(vmi, controllerDriver.DeepCopy())
		domain.Spec.Devices.Controllers = append(domain.Spec.Devices.Controllers, newSCSIController(c.scsiModel, scsiControllerDriver))
	}

	if c.supportPCIHole64Disabling && shouldDisablePCIHole64(vmi) {
		domain.Spec.Devices.Controllers = append(domain.Spec.Devices.Controllers, newPCIControllerWithHole64Disabled())
		domain.Spec.SysInfo = append(domain.Spec.SysInfo, newSeaBIOSFWCfgWithPCI64Disabled())
	}

	if requiresVirtioSerialController(vmi) {
		domain.Spec.Devices.Controllers = append(
			domain.Spec.Devices.Controllers,
			newVirtioSerialController(c.virtioSerialModel, controllerDriver),
		)
	}

	return nil
}

func ControllersWithUSBNeeded(isUSBNeeded bool) controllersOption {
	return func(c *ControllersDomainConfigurator) {
		c.isUSBNeeded = isUSBNeeded
	}
}

func ControllersWithSCSIModel(scsiModel string) controllersOption {
	return func(c *ControllersDomainConfigurator) {
		c.scsiModel = scsiModel
	}
}

func ControllerWithSCSIMultiIOThreadEnabled(enabled bool) controllersOption {
	return func(c *ControllersDomainConfigurator) {
		c.scsiMultiIOThreadEnabled = enabled
	}
}

func ControllersWithUseLaunchSecuritySEV(useLaunchSecuritySEV bool) controllersOption {
	return func(c *ControllersDomainConfigurator) {
		c.useLaunchSecuritySEV = useLaunchSecuritySEV
	}
}

func ControllersWithUseLaunchSecurityPV(useLaunchSecurityPV bool) controllersOption {
	return func(c *ControllersDomainConfigurator) {
		c.useLaunchSecurityPV = useLaunchSecurityPV
	}
}

func ControllersWithSupportPCIHole64Disabling(support bool) controllersOption {
	return func(c *ControllersDomainConfigurator) {
		c.supportPCIHole64Disabling = support
	}
}

func ControllersWithVirtioSerialModel(model string) controllersOption {
	return func(c *ControllersDomainConfigurator) {
		c.virtioSerialModel = model
	}
}

func newUSBController(usbNeeded bool) api.Controller {
	usbControllerModel := "none"

	if usbNeeded {
		usbControllerModel = "qemu-xhci"
	}

	return api.Controller{
		Type:  "usb",
		Index: "0",
		Model: usbControllerModel,
	}
}

func newSCSIController(controllerModel string, controllerDriver *api.ControllerDriver) api.Controller {
	return api.Controller{
		Type:   "scsi",
		Index:  "0",
		Model:  controllerModel,
		Driver: controllerDriver,
	}
}

func newPCIControllerWithHole64Disabled() api.Controller {
	return api.Controller{
		Type:  "pci",
		Index: "0",
		Model: "pcie-root",
		PCIHole64: &api.PCIHole64{
			Value: 0,
			Unit:  "KiB",
		},
	}
}

func newSeaBIOSFWCfgWithPCI64Disabled() api.SysInfo {
	return api.SysInfo{
		Type: "fwcfg",
		Entries: []api.Entry{
			{Name: "opt/org.seabios/pci64", Value: "no"},
		},
	}
}

func newVirtioSerialController(model string, controllerDriver *api.ControllerDriver) api.Controller {
	return api.Controller{
		Type:   "virtio-serial",
		Index:  "0",
		Model:  model,
		Driver: controllerDriver,
	}
}

func shouldDisablePCIHole64(vmi *v1.VirtualMachineInstance) bool {
	if val, ok := vmi.Annotations[v1.DisablePCIHole64]; ok {
		return strings.EqualFold(val, "true")
	}
	return false
}

func requiresVirtioSerialController(vmi *v1.VirtualMachineInstance) bool {
	return vmi.Spec.Domain.Devices.AutoattachSerialConsole == nil || *vmi.Spec.Domain.Devices.AutoattachSerialConsole
}

func requiresSCSIController(vmi *v1.VirtualMachineInstance) bool {
	if !vmi.Spec.Domain.Devices.DisableHotplug {
		return true
	}

	for _, disk := range vmi.Spec.Domain.Devices.Disks {
		if getBusFromDisk(disk) == v1.DiskBusSCSI {
			return true
		}
	}

	return false
}

func getBusFromDisk(disk v1.Disk) v1.DiskBus {
	if disk.LUN != nil {
		return disk.LUN.Bus
	}
	if disk.Disk != nil {
		return disk.Disk.Bus
	}
	if disk.CDRom != nil {
		return disk.CDRom.Bus
	}
	return ""
}

// configure dedicated thread(s) to scsi controller if vmi set ioThreadsPolicy and contains a scsi disk
func (c ControllersDomainConfigurator) shouldConfigSCSIThread(vmi *v1.VirtualMachineInstance) bool {
	if vmi.Spec.Domain.IOThreadsPolicy == nil {
		return false
	}

	// if feature gate is enabled, allocate thread pool to the controller even if VMI contains no scsi disks
	// this is to enable the multi iothread performance gain for scsi disks that may be hotplugged after initialization
	if c.scsiMultiIOThreadEnabled {
		return true
	} else {
		return slices.ContainsFunc(vmi.Spec.Domain.Devices.Disks, func(disk v1.Disk) bool {
			return getBusFromDisk(disk) == v1.DiskBusSCSI
		})
	}
}

func (c ControllersDomainConfigurator) scsiControllerThreads(vmi *v1.VirtualMachineInstance) uint {
	// only want to assign threads if the feature gate is enabled and an iothreads policy is set
	if !c.scsiMultiIOThreadEnabled || !iothreads.HasIOThreads(vmi) || vmi.Spec.Domain.IOThreadsPolicy == nil {
		return 0
	}

	ioThreadCount, autoThreads := iothreads.GetIOThreadsCountType(vmi)
	if *vmi.Spec.Domain.IOThreadsPolicy == v1.IOThreadsPolicySupplementalPool {
		return uint(ioThreadCount)
	}

	// when supplemental pool is not set, limit the number of threads to the number of vCPUs
	// this is to avoid over-allocating threads and causing performance degradation
	vcpus := uint(vcpu.CalculateRequestedVCPUs(vcpu.GetCPUTopology(vmi)))
	return uint(iothreads.AutoPoolSize(autoThreads, vcpus))
}

func (c ControllersDomainConfigurator) configureSCSIControllerDriver(
	vmi *v1.VirtualMachineInstance,
	scsiControllerDriver *api.ControllerDriver,
) *api.ControllerDriver {
	totalThreads := c.scsiControllerThreads(vmi)
	configureIOThreads := totalThreads != 0 && c.shouldConfigSCSIThread(vmi)
	multiQueueDisabled := vmi.Spec.Domain.Devices.BlockMultiQueue != nil && !*vmi.Spec.Domain.Devices.BlockMultiQueue
	if !configureIOThreads && !multiQueueDisabled {
		return scsiControllerDriver
	}

	numQueues := uint(vcpu.CalculateRequestedVCPUs(vcpu.GetCPUTopology(vmi)))
	if numQueues == 0 {
		numQueues = 1
	}
	if multiQueueDisabled {
		numQueues = 1
	}
	if scsiControllerDriver == nil {
		scsiControllerDriver = &api.ControllerDriver{}
	}
	// virtio-scsi queues belong to the controller, not each SCSI disk.
	scsiControllerDriver.Queues = new(numQueues)

	if !configureIOThreads {
		return scsiControllerDriver
	}

	// we don't want to allocate more threads than the controller needs
	// totalThreads should never exceed the number of created virtqueues.
	totalThreads = min(totalThreads, numQueues)

	// if we just have single thread, we don't need to populate thread list
	if totalThreads == 1 {
		scsiControllerDriver.IOThread = new(totalThreads)
		return scsiControllerDriver
	}

	scsiControllerDriver.IOThreads = iothreads.BuildIOThreadPool(int(totalThreads))
	return scsiControllerDriver
}
