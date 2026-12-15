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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"

	"kubevirt.io/kubevirt/pkg/util/heartbeatlease"
	vap "kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components/validatingadmissionpolicies"
)

const handlerUser = "system:serviceaccount:kubevirt:kubevirt-handler"

func leaseObject(name string, labels, annotations map[string]string) map[string]interface{} {
	metadata := map[string]interface{}{
		"name": name,
	}
	if labels != nil {
		metadata["labels"] = labels
	}
	if annotations != nil {
		metadata["annotations"] = annotations
	}
	return map[string]interface{}{
		"apiVersion": "coordination.k8s.io/v1",
		"kind":       "Lease",
		"metadata":   metadata,
	}
}

func nodeAnnotation(nodeName string) map[string]string {
	if nodeName == "" {
		return nil
	}
	return map[string]string{heartbeatlease.NodeAnnotation: nodeName}
}

func admitHeartbeatLease(name, username, nodeName string, labels map[string]string) error {
	return admitHeartbeatLeaseUpdate(name, username, nodeName, nodeName, labels, nil)
}

func admitHeartbeatLeaseUpdate(name, username, objectNode, userNode string, labels map[string]string, old map[string]interface{}) error {
	policy := vap.NewHeartbeatLeaseValidatingAdmissionPolicy(handlerUser)
	userInfo := map[string]interface{}{
		"username": username,
	}
	if userNode != "" {
		userInfo["extra"] = map[string]interface{}{
			"authentication.kubernetes.io/node-name": []string{userNode},
		}
	}
	operation := "CREATE"
	var oldObject interface{}
	if old != nil {
		operation = "UPDATE"
		oldObject = old
	}
	in := admissionInput{
		object:    leaseObject(name, labels, nodeAnnotation(objectNode)),
		oldObject: oldObject,
		request: map[string]interface{}{
			"operation": operation,
			"userInfo":  userInfo,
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
		Expect(admitHeartbeatLease(heartbeatlease.Name("worker-1"), handlerUser, "worker-1", heartbeatLabels)).To(Succeed())
	})

	It("allows an overflow lease when the node name does not fit", func() {
		nodeName := strings.Repeat("n", 240)
		Expect(heartbeatlease.Fits(nodeName)).To(BeFalse())
		name := heartbeatlease.LongNamePrefix + "abc"
		Expect(admitHeartbeatLease(name, handlerUser, nodeName, heartbeatLabels)).To(Succeed())
	})

	It("denies a short node writing an overflow lease name", func() {
		err := admitHeartbeatLease(heartbeatlease.LongNamePrefix+"abc", handlerUser, "worker-1", heartbeatLabels)
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseNodeErr)))
	})

	It("denies a long node writing another node's canonical lease", func() {
		nodeName := strings.Repeat("n", 240)
		err := admitHeartbeatLease(heartbeatlease.Name("worker-1"), handlerUser, nodeName, heartbeatLabels)
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseNodeErr)))

		// A 64 character node name is 83 characters with the prefix. The old
		// hashed form was the same length, so a long node could create it.
		victim := strings.Repeat("a", 64)
		err = admitHeartbeatLease(heartbeatlease.Name(victim), handlerUser, nodeName, heartbeatLabels)
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseNodeErr)))
	})

	It("denies a heartbeat lease for a different node", func() {
		err := admitHeartbeatLease(heartbeatlease.Name("worker-2"), handlerUser, "worker-1", heartbeatLabels)
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseNodeErr)))
	})

	It("denies a heartbeat lease when the node identity is missing", func() {
		err := admitHeartbeatLease(heartbeatlease.Name("worker-1"), handlerUser, "", heartbeatLabels)
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseNodeErr)))
	})

	It("allows an update that keeps the node annotation", func() {
		name := heartbeatlease.Name("worker-1")
		old := leaseObject(name, heartbeatLabels, nodeAnnotation("worker-1"))
		Expect(admitHeartbeatLeaseUpdate(name, handlerUser, "worker-1", "worker-1", heartbeatLabels, old)).To(Succeed())
	})

	It("denies an update that changes the node annotation", func() {
		name := heartbeatlease.Name("worker-1")
		old := leaseObject(name, heartbeatLabels, nodeAnnotation("worker-1"))
		err := admitHeartbeatLeaseUpdate(name, handlerUser, "worker-2", "worker-1", heartbeatLabels, old)
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseNodeErr)))
	})

	It("denies a heartbeat name without the component label", func() {
		err := admitHeartbeatLease(heartbeatlease.Name("worker-1"), handlerUser, "worker-1", nil)
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseErr)))
	})

	It("denies the synchronization controller lease", func() {
		err := admitHeartbeatLease("virt-synchronization-controller", handlerUser, "worker-1", heartbeatLabels)
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseErr)))
	})

	It("denies the unresponsive suppression lease", func() {
		err := admitHeartbeatLease(heartbeatlease.SuppressionLeaseName, handlerUser, "worker-1", map[string]string{
			heartbeatlease.ComponentLabel: heartbeatlease.ComponentValue,
		})
		Expect(err).To(MatchError(ContainSubstring(vap.HeartbeatLeaseErr)))
	})

	It("does not apply to other service accounts", func() {
		const controllerUserName = "system:serviceaccount:kubevirt:kubevirt-controller"
		Expect(admitHeartbeatLease("virt-controller", controllerUserName, "", nil)).To(Succeed())
		Expect(admitHeartbeatLease(heartbeatlease.SuppressionLeaseName, controllerUserName, "", nil)).To(Succeed())
	})
})
