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

package vmi

import (
	k8sv1 "k8s.io/api/core/v1"

	virtv1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/util/migrations"
	"kubevirt.io/kubevirt/pkg/virt-controller/services"
	"kubevirt.io/kubevirt/pkg/vmitrait"
)

func vsockRequiresMigration(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) bool {
	return vmitrait.IsAutoAttachVSOCK(vmi) && pod != nil && !podHasVSOCKDevice(pod)
}

func podHasVSOCKDevice(pod *k8sv1.Pod) bool {
	for i := range pod.Spec.Containers {
		if container := &pod.Spec.Containers[i]; container.Name == "compute" {
			limit := container.Resources.Limits[services.VhostVsockDevice]
			return limit.Sign() > 0
		}
	}
	return false
}

func canAllocateRunningVSOCKCID(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) bool {
	if !vmi.IsRunning() || vmi.DeletionTimestamp != nil || vmi.Status.VSOCKCID != nil || !vmitrait.IsAutoAttachVSOCK(vmi) {
		return false
	}
	if pod == nil || pod.Status.Phase != k8sv1.PodRunning || controller.IsPodDownOrGoingDown(pod) {
		return false
	}
	if vmi.Status.NodeName == "" || pod.Spec.NodeName != vmi.Status.NodeName || migrations.IsMigrating(vmi) {
		return false
	}
	return podHasVSOCKDevice(pod)
}

func (c *Controller) syncRunningVSOCKCID(vmiCopy *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) error {
	if !canAllocateRunningVSOCKCID(vmiCopy, pod) {
		return nil
	}

	// The allocator reserves the CID for the VMI key; a retried allocation
	// reuses the reservation instead of recycling it.
	return c.cidsMap.Allocate(vmiCopy)
}
