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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8sv1 "k8s.io/api/core/v1"

	v1 "kubevirt.io/api/core/v1"
)

var _ = Describe("MigrationEvaluator", func() {
	claimWithResourceClaimTemplateName := func(name, templateName string) v1.VirtualMachineInstanceResourceClaim {
		return v1.VirtualMachineInstanceResourceClaim{
			Name:                      name,
			ResourceClaimTemplateName: new(templateName),
		}
	}
	podClaimWithResourceClaimTemplateName := func(name, templateName string) k8sv1.PodResourceClaim {
		return k8sv1.PodResourceClaim{
			Name:                      name,
			ResourceClaimTemplateName: new(templateName),
		}
	}

	DescribeTable("Evaluate",
		func(vmiClaims []v1.VirtualMachineInstanceResourceClaim, podClaims []k8sv1.PodResourceClaim, expected k8sv1.ConditionStatus) {
			vmi := &v1.VirtualMachineInstance{Spec: v1.VirtualMachineInstanceSpec{ResourceClaims: vmiClaims}}
			pod := &k8sv1.Pod{Spec: k8sv1.PodSpec{ResourceClaims: podClaims}}
			Expect(MigrationEvaluator{}.Evaluate(vmi, pod)).To(Equal(expected))
		},
		Entry("should require migration when the pod's claim template differs from the VMI's",
			[]v1.VirtualMachineInstanceResourceClaim{claimWithResourceClaimTemplateName("claim1", "template2")},
			[]k8sv1.PodResourceClaim{podClaimWithResourceClaimTemplateName("claim1", "template1")},
			k8sv1.ConditionTrue),
		Entry("should not require migration when the pod's claim template matches the VMI's",
			[]v1.VirtualMachineInstanceResourceClaim{claimWithResourceClaimTemplateName("claim1", "template1")},
			[]k8sv1.PodResourceClaim{podClaimWithResourceClaimTemplateName("claim1", "template1")},
			k8sv1.ConditionUnknown),
		Entry("should not require migration when the VMI has no resource claims",
			nil,
			[]k8sv1.PodResourceClaim{podClaimWithResourceClaimTemplateName("claim1", "template1")},
			k8sv1.ConditionUnknown),
		Entry("should not require migration when the VMI's claim is missing from the pod",
			[]v1.VirtualMachineInstanceResourceClaim{claimWithResourceClaimTemplateName("claim1", "template1")},
			[]k8sv1.PodResourceClaim{podClaimWithResourceClaimTemplateName("claim2", "template1")},
			k8sv1.ConditionUnknown),
		Entry("should not require migration when the claims reference a resource claim name",
			[]v1.VirtualMachineInstanceResourceClaim{{Name: "claim1", ResourceClaimName: new("claim1")}},
			[]k8sv1.PodResourceClaim{{Name: "claim1", ResourceClaimName: new("claim1")}},
			k8sv1.ConditionUnknown),
		Entry("should not require migration when the VMI claim has no template name",
			[]v1.VirtualMachineInstanceResourceClaim{{Name: "claim1", ResourceClaimName: new("claim1")}},
			[]k8sv1.PodResourceClaim{podClaimWithResourceClaimTemplateName("claim1", "template1")},
			k8sv1.ConditionUnknown),
	)
})
