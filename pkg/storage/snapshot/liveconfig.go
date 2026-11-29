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
	"fmt"
	"slices"

	networkv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/defaults"
	"kubevirt.io/kubevirt/pkg/network/multus"
	"kubevirt.io/kubevirt/pkg/network/vmispec"
	"kubevirt.io/kubevirt/pkg/util/migrations"
)

var errLiveConfigurationPending = errors.New("waiting for the running VM configuration")

func (s *vmSnapshotSource) captureLiveConfiguration(boot *v1.VirtualMachineSpec, vmi *v1.VirtualMachineInstance) error {
	var pod *corev1.Pod
	if slices.ContainsFunc(vmi.Spec.Networks, vmispec.IsSecondaryMultusNetwork) {
		var err error
		pod, err = controller.CurrentVMIPod(vmi, s.controller.PodInformer.GetIndexer())
		if err != nil {
			return err
		}
	}
	spec := &boot.Template.Spec
	if s.vm.Spec.Instancetype == nil && boot.Instancetype == nil {
		s.captureCPUSockets(spec, vmi)
		captureGuestMemory(spec, vmi)
	}
	return captureSecondaryInterfaces(spec, vmi, pod)
}

func (s *vmSnapshotSource) captureCPUSockets(spec *v1.VirtualMachineInstanceSpec, vmi *v1.VirtualMachineInstance) {
	current, desired := vmi.Status.CurrentCPUTopology, vmi.Spec.Domain.CPU
	if current == nil || current.Sockets == 0 || desired == nil {
		return
	}
	// The boot template may express its topology only through a resource request.
	base := v1.VirtualMachineInstanceSpec{Domain: v1.DomainSpec{CPU: spec.Domain.CPU.DeepCopy(), Resources: spec.Domain.Resources}}
	defaults.SetDefaultGuestCPUTopology(&base)
	socketDelta := int64(current.Sockets) - int64(max(base.Domain.CPU.Sockets, 1))
	if socketDelta == 0 {
		return
	}
	if spec.Domain.CPU == nil {
		spec.Domain.CPU = &v1.CPU{}
	}
	spec.Domain.CPU.Sockets = current.Sockets
	useLive := current.Sockets == desired.Sockets && !spec.Domain.CPU.DedicatedCPUPlacement
	var delta resource.Quantity
	if !useLive && (!spec.Domain.Resources.Requests.Cpu().IsZero() || !spec.Domain.Resources.Limits.Cpu().IsZero()) {
		vcpuDelta := socketDelta * int64(max(current.Cores, 1)) * int64(max(current.Threads, 1))
		delta = *resource.NewQuantity(vcpuDelta, resource.DecimalSI)
		if !spec.Domain.CPU.DedicatedCPUPlacement {
			delta.SetMilli(vcpuDelta * int64(1000/s.controller.ClusterConfig.GetCPUAllocationRatio()))
		}
	}
	captureResource(spec.Domain.Resources.Requests, vmi.Spec.Domain.Resources.Requests, corev1.ResourceCPU, useLive, delta)
	captureResource(spec.Domain.Resources.Limits, vmi.Spec.Domain.Resources.Limits, corev1.ResourceCPU, useLive, delta)
}

func captureGuestMemory(spec *v1.VirtualMachineInstanceSpec, vmi *v1.VirtualMachineInstance) {
	memory, desired := vmi.Status.Memory, vmi.Spec.Domain.Memory
	if memory == nil || memory.GuestCurrent == nil || memory.GuestCurrent.Sign() <= 0 || desired == nil || desired.Guest == nil {
		return
	}
	atBoot := memory.GuestAtBoot
	if atBoot == nil && spec.Domain.Memory != nil {
		atBoot = spec.Domain.Memory.Guest
	}
	if atBoot == nil || memory.GuestCurrent.Equal(*atBoot) {
		return
	}
	if spec.Domain.Memory == nil {
		spec.Domain.Memory = &v1.Memory{}
	}
	guest := memory.GuestCurrent.DeepCopy()
	spec.Domain.Memory.Guest = &guest
	observedVsDesired := guest.Cmp(*desired.Guest)
	useLive := observedVsDesired == 0 || (observedVsDesired > 0 &&
		memory.GuestRequested != nil && desired.Guest.Equal(*memory.GuestRequested) &&
		!controller.NewVirtualMachineInstanceConditionManager().HasCondition(vmi, v1.VirtualMachineInstanceMemoryChange))
	delta, allocationGuest := guest.DeepCopy(), atBoot
	if useLive {
		allocationGuest = desired.Guest
	}
	delta.Sub(*allocationGuest)
	captureResource(spec.Domain.Resources.Requests, vmi.Spec.Domain.Resources.Requests, corev1.ResourceMemory, useLive, delta)
	if request, exists := spec.Domain.Resources.Requests[corev1.ResourceMemory]; !useLive && exists && request.Cmp(guest) < 0 {
		// handleMemoryHotplugRequest floors explicit requests at the new guest size.
		spec.Domain.Resources.Requests[corev1.ResourceMemory] = guest.DeepCopy()
	}
	captureResource(spec.Domain.Resources.Limits, vmi.Spec.Domain.Resources.Limits, corev1.ResourceMemory, useLive, delta)
}

// Keep implicit allocations implicit so admission can default them on restore.
func captureResource(boot, live corev1.ResourceList, name corev1.ResourceName, useLive bool, delta resource.Quantity) {
	value := boot[name]
	if value.IsZero() {
		return
	}
	if quantity, exists := live[name]; useLive && exists {
		value = quantity
	}
	value = value.DeepCopy()
	value.Add(delta)
	boot[name] = value
}

func captureSecondaryInterfaces(spec *v1.VirtualMachineInstanceSpec, vmi *v1.VirtualMachineInstance, pod *corev1.Pod) error {
	devices := &spec.Domain.Devices
	bootNetworks := len(spec.Networks)
	for _, network := range vmispec.FilterMultusNonDefaultNetworks(spec.Networks) {
		iface := vmispec.LookupInterfaceByName(vmi.Spec.Domain.Devices.Interfaces, network.Name)
		status := vmispec.LookupInterfaceStatusByName(vmi.Status.Interfaces, network.Name)
		if (iface == nil || iface.State == v1.InterfaceStateAbsent) && !attachedToDomain(status) {
			if iface != nil && status == nil {
				// Wait for the VMI controller to remove a detached interface when
				// there is no domain or Multus observation for it.
				return fmt.Errorf("%w: detachment of interface %q", errLiveConfigurationPending, iface.Name)
			}
			devices.Interfaces = slices.DeleteFunc(devices.Interfaces, func(i v1.Interface) bool { return i.Name == network.Name })
			spec.Networks = slices.DeleteFunc(spec.Networks, func(n v1.Network) bool { return n.Name == network.Name })
		}
	}

	primary := vmispec.LookUpDefaultNetwork(vmi.Spec.Networks)
	var activeNetworks map[string]networkv1.NetworkStatus
	if pod != nil {
		activeNetworks = multus.NetworkStatusesByPodIfaceName(multus.NetworkStatusesFromPod(pod))
		delete(activeNetworks, "")
	}
	for _, iface := range vmi.Spec.Domain.Devices.Interfaces {
		network := vmispec.LookupNetworkByName(vmi.Spec.Networks, iface.Name)
		status := vmispec.LookupInterfaceStatusByName(vmi.Status.Interfaces, iface.Name)
		if network == nil || !vmispec.IsSecondaryMultusNetwork(*network) || !attachedToDomain(status) {
			continue
		}
		original := vmispec.LookupNetworkByName(spec.Networks, iface.Name)
		originalIsSecondary := original != nil && vmispec.IsSecondaryMultusNetwork(*original)
		active := activeNetworks[status.PodInterfaceName].Name
		if active == "" {
			if !originalIsSecondary || original.Multus.NetworkName != network.Multus.NetworkName || migrations.IsMigrating(vmi) {
				return fmt.Errorf("%w: launcher network for interface %q", errLiveConfigurationPending, iface.Name)
			}
			active = network.Multus.NetworkName
		}
		activeNAD := multus.NetAttachDefNamespacedName(vmi.Namespace, active)
		if activeNAD == multus.NetAttachDefNamespacedName(vmi.Namespace, network.Multus.NetworkName) {
			active = network.Multus.NetworkName
		}
		ifaceCopy := iface.DeepCopy()
		if status.LinkState != "" || ifaceCopy.State == v1.InterfaceStateAbsent {
			ifaceCopy.State = v1.InterfaceState(status.LinkState)
		}
		if original != nil {
			if !originalIsSecondary {
				return fmt.Errorf("%w: interface %q changed network source", errLiveConfigurationPending, iface.Name)
			}
			if activeNAD != multus.NetAttachDefNamespacedName(vmi.Namespace, original.Multus.NetworkName) {
				original.Multus.NetworkName = active
			}
			if originalIface := vmispec.LookupInterfaceByName(devices.Interfaces, iface.Name); originalIface != nil {
				*originalIface = *ifaceCopy
			}
			continue
		}
		if len(spec.Networks) == 0 && len(devices.Interfaces) == 0 && primary != nil {
			if primaryIface := vmispec.LookupInterfaceByName(vmi.Spec.Domain.Devices.Interfaces, primary.Name); primaryIface != nil {
				devices.Interfaces = append(devices.Interfaces, *primaryIface.DeepCopy())
				spec.Networks = append(spec.Networks, *primary.DeepCopy())
			}
		}
		netCopy := network.DeepCopy()
		netCopy.Multus.NetworkName = active
		devices.Interfaces = append(devices.Interfaces, *ifaceCopy)
		spec.Networks = append(spec.Networks, *netCopy)
	}
	if bootNetworks > 0 && len(spec.Networks) == 0 && primary == nil {
		devices.AutoattachPodInterface = new(false)
	}
	return nil
}

func attachedToDomain(status *v1.VirtualMachineInstanceNetworkInterface) bool {
	return status != nil && vmispec.ContainsInfoSource(status.InfoSource, vmispec.InfoSourceDomain)
}
