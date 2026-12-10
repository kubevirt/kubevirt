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

	vap "kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components/validatingadmissionpolicies"
)

var _ = Describe("libvirt extracted CRD CEL", func() {
	DescribeTable("preserves the existing readOnly restriction", func(volume map[string]any, operation string, oldVolume map[string]any, accepted bool) {
		policy := vap.NewLibvirtValidatingAdmissionPolicies()[0]
		object := func(v map[string]any) map[string]any {
			return map[string]any{"spec": map[string]any{"volumes": []any{v}}}
		}
		var oldObject any
		if oldVolume != nil {
			oldObject = object(oldVolume)
		}
		err := evaluatePolicyInput(policy, admissionInput{object: object(volume), oldObject: oldObject, request: map[string]any{"operation": operation, "resource": map[string]any{"resource": "virtualmachineinstances"}}})
		if accepted {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(err).To(MatchError(ContainSubstring(vap.LibvirtReadOnlyMessage)))
		}
	},
		Entry("true", map[string]any{"containerPath": map[string]any{"readOnly": true}}, "CREATE", nil, true),
		Entry("false", map[string]any{"containerPath": map[string]any{"readOnly": false}}, "CREATE", nil, false),
		Entry("absent readOnly", map[string]any{"containerPath": map[string]any{}}, "CREATE", nil, true),
		Entry("another volume source", map[string]any{"emptyDisk": map[string]any{}}, "CREATE", nil, true),
		Entry("invalid unchanged atomic list is ratcheted", map[string]any{"containerPath": map[string]any{"readOnly": false}}, "UPDATE", map[string]any{"containerPath": map[string]any{"readOnly": false}}, true),
		Entry("new invalid value", map[string]any{"containerPath": map[string]any{"readOnly": false}}, "UPDATE", map[string]any{"containerPath": map[string]any{"readOnly": true}}, false),
	)
	It("does not add validation when optional templates are absent", func() {
		for _, policy := range vap.NewLibvirtValidatingAdmissionPolicies() {
			Expect(evaluatePolicyInput(policy, admissionInput{object: map[string]any{"spec": map[string]any{}}, request: map[string]any{"operation": "CREATE", "resource": map[string]any{"resource": "virtualmachineinstances"}}})).To(Succeed())
		}
	})
})
