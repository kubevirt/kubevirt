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

package cpuhook

import (
	"encoding/xml"
	"fmt"

	"libvirt.org/go/libvirtxml"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	cmdv1 "kubevirt.io/kubevirt/pkg/handler-launcher-com/cmd/v1"
	"kubevirt.io/kubevirt/pkg/util/hardware"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/iothreads"
	convertertypes "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/types"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/vcpu"
	convxml "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/libvirtxml"
)

// CPUDedicatedHook handles CPU pinning adjustments for dedicated CPU migrations.
// It uses the ConverterContext's CPUSet and Topology, which are computed locally
// on the target pod, instead of relying on VMI status fields that may not be
// available yet during the hook execution.
func CPUDedicatedHook(c *convertertypes.ConverterContext, vmi *v1.VirtualMachineInstance, domain *libvirtxml.Domain) error {
	if !vmi.IsCPUDedicated() {
		return nil
	}
	// If the VMI has dedicated CPUs, we need to replace the old CPUs that were
	// assigned in the source node with the new CPUs assigned in the target node
	setCPUTopology(vmi, domain)

	cpuTune, err := cpuTuneForTarget(vmi, domain, c.Topology, c.CPUSet)
	if err != nil {
		return fmt.Errorf("failed to pin the domain to the target CPUs: %w", err)
	}
	domain.CPUTune = cpuTune

	if isNUMAPassthrough(vmi) {
		if err := setNUMATune(vmi, domain, c.Topology, c.CPUSet); err != nil {
			return err
		}
	}

	log.Log.Object(vmi).Info("cpuDedicatedHook: CPU dedicated processing completed")
	return nil
}

// setCPUTopology sets the guest CPU topology and the vCPU count, including
// vCPUs available for hotplug, from the VMI spec.
func setCPUTopology(vmi *v1.VirtualMachineInstance, domain *libvirtxml.Domain) {
	cpuTopology := vcpu.GetCPUTopology(vmi)
	vmiCPU := vmi.Spec.Domain.CPU
	if vmiCPU != nil && vmiCPU.MaxSockets != 0 {
		cpuTopology.Sockets = vmiCPU.MaxSockets
	}

	if domain.CPU == nil {
		domain.CPU = &libvirtxml.DomainCPU{}
	}
	domain.CPU.Topology = &libvirtxml.DomainCPUTopology{
		Sockets: int(cpuTopology.Sockets),
		Cores:   int(cpuTopology.Cores),
		Threads: int(cpuTopology.Threads),
	}
	domain.VCPU = &libvirtxml.DomainVCPU{
		Placement: "static",
		Value:     uint(vcpu.CalculateRequestedVCPUs(cpuTopology)),
	}
}

// cpuTuneForTarget pins the vCPUs, the emulator thread and the IOThreads to
// the target CPUs, the same way vcpu.AdjustDomainForTopologyAndCPUSet does.
func cpuTuneForTarget(
	vmi *v1.VirtualMachineInstance,
	domain *libvirtxml.Domain,
	topology *cmdv1.Topology,
	cpuSet []int,
) (*libvirtxml.DomainCPUTune, error) {
	if iothreads.HasIOThreads(vmi) && domain.IOThreads == 0 {
		return nil, fmt.Errorf("domain is missing IOThreads")
	}

	cpuPool := newCPUPool(vmi, domain, topology, cpuSet)
	vcpuPins, err := cpuPool.FitCores()
	if err != nil {
		return nil, fmt.Errorf("failed to pin vCPUs: %w", err)
	}
	cpuTune := &libvirtxml.DomainCPUTune{}
	for _, pin := range vcpuPins.VCPUPin {
		cpuTune.VCPUPin = append(cpuTune.VCPUPin, libvirtxml.DomainCPUTuneVCPUPin{
			VCPU:   uint(pin.VCPU),
			CPUSet: pin.CPUSet,
		})
	}

	// Supplemental pool IOThreads are pinned before the emulator thread
	// because they increase the pinned CPU count, which affects emulator parity
	supplementalThreads := iothreads.SupplementalPoolThreadCount(vmi)
	if supplementalThreads > 0 {
		cpuSets, err := vcpu.SupplementalIOThreadCPUSets(cpuPool, vmi)
		if err != nil {
			return nil, fmt.Errorf("failed to pin supplemental pool IOThreads: %w", err)
		}
		appendIOThreadPins(cpuTune, cpuSets)
	}

	var emulatorCPUSet string
	if vmi.Spec.Domain.CPU.IsolateEmulatorThread {
		pinnedCPUs := hardware.GetNumberOfVCPUs(vmi.Spec.Domain.CPU) + int64(supplementalThreads)
		emulatorCPUSet, err = vcpu.FormatEmulatorThreadPin(cpuPool, vmi.Annotations, pinnedCPUs)
		if err != nil {
			return nil, fmt.Errorf("failed to pin the emulator thread: %w", err)
		}
		cpuTune.EmulatorPin = &libvirtxml.DomainCPUTuneEmulatorPin{CPUSet: emulatorCPUSet}
	}

	// Auto and shared IOThreads may share the emulator thread's CPU, so they
	// are pinned after it
	if iothreads.HasIOThreads(vmi) && supplementalThreads == 0 {
		cpuSets, err := vcpu.IOThreadCPUSets(vmi, int(domain.IOThreads), emulatorCPUSet, cpuSet)
		if err != nil {
			return nil, fmt.Errorf("failed to pin IOThreads: %w", err)
		}
		appendIOThreadPins(cpuTune, cpuSets)
	}

	return cpuTune, nil
}

// newCPUPool returns the pool the target CPUs are taken from. With
// hotpluggable sockets, only the enabled sockets need CPUs.
func newCPUPool(vmi *v1.VirtualMachineInstance, domain *libvirtxml.Domain, topology *cmdv1.Topology, cpuSet []int) vcpu.VCPUPool {
	requestedTopology := &api.CPUTopology{
		Sockets: uint32(domain.CPU.Topology.Sockets),
		Cores:   uint32(domain.CPU.Topology.Cores),
		Threads: uint32(domain.CPU.Topology.Threads),
	}
	if vmi.Spec.Domain.CPU.MaxSockets != 0 && domain.VCPUs != nil {
		disabledVCPUs := 0
		for _, domainVCPU := range domain.VCPUs.VCPU {
			if domainVCPU.Enabled != "yes" {
				disabledVCPUs++
			}
		}
		requestedTopology.Sockets -= uint32(disabledVCPUs) / (requestedTopology.Cores * requestedTopology.Threads)
	}

	if isNUMAPassthrough(vmi) {
		return vcpu.NewStrictCPUPool(requestedTopology, topology, cpuSet)
	}
	return vcpu.NewRelaxedCPUPool(requestedTopology, topology, cpuSet)
}

func appendIOThreadPins(cpuTune *libvirtxml.DomainCPUTune, cpuSets []string) {
	for i, cpuSet := range cpuSets {
		cpuTune.IOThreadPin = append(cpuTune.IOThreadPin, libvirtxml.DomainCPUTuneIOThreadPin{
			IOThread: uint(i + 1),
			CPUSet:   cpuSet,
		})
	}
}

func isNUMAPassthrough(vmi *v1.VirtualMachineInstance) bool {
	return vmi.Spec.Domain.CPU.NUMA != nil && vmi.Spec.Domain.CPU.NUMA.GuestMappingPassthrough != nil
}

// setNUMATune pins the memory of the guest NUMA cells to the host NUMA cells
// of their vCPUs, for NUMA passthrough.
func setNUMATune(vmi *v1.VirtualMachineInstance, domain *libvirtxml.Domain, topology *cmdv1.Topology, cpuSet []int) error {
	xmlstr, err := domain.Marshal()
	if err != nil {
		return fmt.Errorf("failed to marshal domain to XML: %w", err)
	}

	var apiDomainSpec api.DomainSpec
	err = xml.Unmarshal([]byte(xmlstr), &apiDomainSpec)
	if err != nil {
		return fmt.Errorf("failed to unmarshal XML to api.DomainSpec: %w", err)
	}

	processedDomain, err := generateDomainForTargetCPU(vmi, &apiDomainSpec, topology, cpuSet)
	if err != nil {
		return fmt.Errorf("failed to generate domain for target CPU set and topology: %w", err)
	}

	domain.NUMATune = convxml.ConvertKubeVirtNUMATuneToDomainNUMATune(processedDomain.Spec.NUMATune)
	return nil
}

func generateDomainForTargetCPU(
	vmi *v1.VirtualMachineInstance,
	domSpec *api.DomainSpec,
	topology *cmdv1.Topology,
	cpuSet []int,
) (*api.Domain, error) {
	domain := api.NewMinimalDomain(vmi.Name)
	domain.Spec = *domSpec
	if err := vcpu.AdjustDomainForTopologyAndCPUSet(domain, vmi, topology, cpuSet); err != nil {
		return nil, err
	}

	return domain, nil
}
