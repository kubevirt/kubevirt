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

package libnet

import (
	"fmt"

	k8sv1 "k8s.io/api/core/v1"

	v1 "kubevirt.io/api/core/v1"
)

// AssertAllPodIPsReportedOnVMI checks that each Pod IP is present in the VMI reported IPs
func AssertAllPodIPsReportedOnVMI(vmi *v1.VirtualMachineInstance, vmiPod *k8sv1.Pod) error {
	iface := lookupDefaultInterfaceStatus(vmi)
	if iface == nil {
		return fmt.Errorf("VMI has no reported primary network interface")
	}
	if iface.IP != vmiPod.Status.PodIP {
		return fmt.Errorf("VMI primary interface IP %s does not equal pod's Status.PodIP %s",
			iface.IP, vmiPod.Status.PodIP)
	}

	// Ensure each Pod IP is present in the VMI reported IP set.
	vmiIPSet := ipSliceToSet(iface.IPs)
	for _, podIP := range vmiPod.Status.PodIPs {
		if _, exists := vmiIPSet[podIP.IP]; !exists {
			return fmt.Errorf("pod IP %q to be present in VMI IPs %v",
				podIP.IP, iface.IPs)
		}
	}

	return nil
}

// Convert the VMI reported IPs list into a set for efficient lookups.
func ipSliceToSet(ips []string) map[string]struct{} {
	set := make(map[string]struct{}, len(ips))
	for _, ip := range ips {
		set[ip] = struct{}{}
	}
	return set
}
