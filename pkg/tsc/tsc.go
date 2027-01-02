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

package tsc

import v1 "kubevirt.io/api/core/v1"

type RequirementType int

const (
	RequiredForBoot RequirementType = iota
	RequiredForMigration
	NotRequired
)

type Requirement struct {
	Type   RequirementType
	Reason string
}

func AreFrequencyTopologyHintsDefined(vmi *v1.VirtualMachineInstance) bool {
	if vmi == nil {
		return false
	}
	hints := vmi.Status.TopologyHints
	return hints != nil && hints.TSCFrequency != nil && *hints.TSCFrequency > 0
}

func IsManualFrequencyRequired(vmi *v1.VirtualMachineInstance) bool {
	return vmi != nil &&
		FrequencyRequirement(vmi).Type != NotRequired &&
		AreFrequencyTopologyHintsDefined(vmi)
}

func FrequencyRequirement(vmi *v1.VirtualMachineInstance) Requirement {
	if hasInvTSCFeature(vmi) {
		return Requirement{Type: RequiredForBoot, Reason: "VMI with invtsc CPU feature must have tsc frequency defined in order to boot"}
	}
	if usesHyperVReenlightenment(vmi) {
		return Requirement{Type: RequiredForMigration, Reason: "HyperV Reenlightenment VMIs cannot migrate when TSC Frequency is not exposed on the cluster: guest timers might be inconsistent"}
	}
	return Requirement{Type: NotRequired}
}

func hasInvTSCFeature(vmi *v1.VirtualMachineInstance) bool {
	if vmi == nil {
		return false
	}
	if cpu := vmi.Spec.Domain.CPU; cpu != nil {
		for _, feature := range cpu.Features {
			if feature.Name != "invtsc" {
				continue
			}
			switch feature.Policy {
			case "require", "force":
				return true
			}
		}
	}
	return false
}

func usesHyperVReenlightenment(vmi *v1.VirtualMachineInstance) bool {
	if vmi == nil {
		return false
	}
	features := vmi.Spec.Domain.Features
	return features != nil && features.Hyperv != nil && features.Hyperv.Reenlightenment != nil &&
		features.Hyperv.Reenlightenment.Enabled != nil && *features.Hyperv.Reenlightenment.Enabled
}
