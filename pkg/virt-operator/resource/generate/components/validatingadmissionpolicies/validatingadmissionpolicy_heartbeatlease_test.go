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

package validatingadmissionpolicies_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"

	"kubevirt.io/kubevirt/pkg/util/heartbeatlease"
	vap "kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components/validatingadmissionpolicies"
)

const handlerUser = "system:serviceaccount:kubevirt:kubevirt-handler"

func leaseObject(name string, labels map[string]string) map[string]interface{} {
	metadata := map[string]interface{}{
		"name": name,
	}
	if labels != nil {
		metadata["labels"] = labels
	}
	return map[string]interface{}{
		"apiVersion": "coordination.k8s.io/v1",
		"kind":       "Lease",
		"metadata":   metadata,
	}
}

func admitHeartbeatLease(name, username string, labels map[string]string) error {
	policy := vap.NewHeartbeatLeaseValidatingAdmissionPolicy(handlerUser)
	in := admissionInput{
		object: leaseObject(name, labels),
		request: map[string]interface{}{
			"operation": "CREATE",
			"userInfo": map[string]interface{}{
				"username": username,
			},
		},
	}
	if !policyApplies(policy, in) {
		return nil
	}
	return evaluatePolicyInput(policy, in)
}

var _ = Describe("Heartbeat lease ValidatingAdmissionPolicy", func() {
	heartbeatLabels := map[string]string{
		heartbeatlease.ComponentLabel: heartbeatlease.ComponentValue,
	}

	It("matches lease creates and updates for the virt-handler user", func() {
		policy := vap.NewHeartbeatLeaseValidatingAdmissionPolicy(handlerUser)
		binding := vap.NewHeartbeatLeaseValidatingAdmissionPolicyBinding()

		Expect(policy.Name).To(Equal(vap.HeartbeatLeasePolicyName))
		Expect(policy.Spec.FailurePolicy).ToNot(BeNil())
		Expect(*policy.Spec.FailurePolicy).To(Equal(admissionregistrationv1.Fail))
		Expect(policy.Spec.MatchConstraints.ResourceRules[0].Operations).To(ConsistOf(
			admissionregistrationv1.Create,
			admissionregistrationv1.Update,
		))
		Expect(policy.Spec.MatchConstraints.ResourceRules[0].APIGroups).To(Equal([]string{"coordination.k8s.io"}))
		Expect(policy.Spec.MatchConstraints.ResourceRules[0].Resources).To(Equal([]string{"leases"}))
		Expect(policy.Spec.MatchConditions[0].Expression).To(ContainSubstring(handlerUser))

		Expect(binding.Name).To(Equal(vap.HeartbeatLeaseBindingName))
		Expect(binding.Spec.PolicyName).To(Equal(policy.Name))
		Expect(binding.Spec.ValidationActions).To(Equal([]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}))
		Expect(binding.Spec.MatchResources.ResourceRules[0].Resources).To(Equal([]string{"leases"}))
		Expect(binding.Spec.MatchResources.ResourceRules[0].APIGroups).To(Equal([]string{"coordination.k8s.io"}))
	})

	It("allows virt-handler to write its own heartbeat lease", func() {
		Expect(admitHeartbeatLease(heartbeatlease.Name("worker-1"), handlerUser, heartbeatLabels)).To(Succeed())
	})

	It("denies a heartbeat name without the component label", func() {
		err := admitHeartbeatLease(heartbeatlease.Name("worker-1"), handlerUser, nil)
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseErr)))
	})

	It("denies the synchronization controller lease", func() {
		err := admitHeartbeatLease("virt-synchronization-controller", handlerUser, heartbeatLabels)
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseErr)))
	})

	It("denies the unresponsive suppression lease", func() {
		err := admitHeartbeatLease(heartbeatlease.SuppressionLeaseName, handlerUser, map[string]string{
			heartbeatlease.ComponentLabel: heartbeatlease.ComponentValue,
		})
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseErr)))
	})

	It("does not apply to other service accounts", func() {
		const controllerUserName = "system:serviceaccount:kubevirt:kubevirt-controller"
		Expect(admitHeartbeatLease("virt-controller", controllerUserName, nil)).To(Succeed())
		Expect(admitHeartbeatLease(heartbeatlease.SuppressionLeaseName, controllerUserName, nil)).To(Succeed())
	})
})
