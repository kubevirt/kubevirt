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

package dra

import (
	k8sv1 "k8s.io/api/core/v1"

	v1 "kubevirt.io/api/core/v1"
)

type MigrationEvaluator struct{}

func (MigrationEvaluator) Evaluate(vmi *v1.VirtualMachineInstance, pod *k8sv1.Pod) k8sv1.ConditionStatus {
	if podClaimTemplateDiffersFromVMI(vmi, pod) {
		return k8sv1.ConditionTrue
	}
	return k8sv1.ConditionUnknown
}

func podClaimTemplateDiffersFromVMI(vmi *v1.VirtualMachineInstance, pod *k8sv1.Pod) bool {
	podResourceClaims := make(map[string]k8sv1.PodResourceClaim)
	for _, podClaim := range pod.Spec.ResourceClaims {
		podResourceClaims[podClaim.Name] = podClaim
	}
	for _, vmiClaim := range vmi.Spec.ResourceClaims {
		podClaim, ok := podResourceClaims[vmiClaim.Name]
		if !ok {
			continue
		}
		if podClaim.ResourceClaimTemplateName != nil &&
			vmiClaim.ResourceClaimTemplateName != nil &&
			*podClaim.ResourceClaimTemplateName != *vmiClaim.ResourceClaimTemplateName {
			return true
		}
	}
	return false
}
