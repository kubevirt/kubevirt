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

package validatingadmissionpolicies

import (
	"strings"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubevirt.io/kubevirt/pkg/pointer"
)

// LibvirtReadOnlyMessage is the existing ContainerPathVolumeSource CRD CEL
// error. This bundle relocates that restriction; it adds no webhook-derived rules.
const LibvirtReadOnlyMessage = "readOnly must be true, write access is not supported"

// NewLibvirtContainerPathReadOnlyPolicy relocates one existing validation,
// covering every resource where the CRD embeds ContainerPathVolumeSource.
func NewLibvirtContainerPathReadOnlyPolicy() *admissionregistrationv1.ValidatingAdmissionPolicy {
	return &admissionregistrationv1.ValidatingAdmissionPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "admissionregistration.k8s.io/v1", Kind: "ValidatingAdmissionPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: "libvirt-containerpath-readonly.kubevirt.io"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: pointer.P(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
				containerPathRule("kubevirt.io", []string{"v1", "v1alpha3"}, "virtualmachineinstances", "virtualmachines", "virtualmachineinstancereplicasets"),
				containerPathRule("pool.kubevirt.io", []string{"v1beta1", "v1alpha1"}, "virtualmachinepools"),
				containerPathRule("snapshot.kubevirt.io", []string{"v1beta1", "v1alpha1"}, "virtualmachinesnapshotcontents"),
			}},
			Variables: []admissionregistrationv1.Variable{
				{Name: "volumes", Expression: containerPathVolumes("object")},
				{Name: "oldVolumes", Expression: "oldObject == null ? [] : (" + containerPathVolumes("oldObject") + ")"},
			},
			Validations: []admissionregistrationv1.Validation{{
				// Volumes is atomic: preserve CRD ratcheting for an unchanged list.
				Expression: `(request.operation == 'UPDATE' && variables.volumes == variables.oldVolumes) || variables.volumes.all(v, !has(v.containerPath) || !has(v.containerPath.readOnly) || v.containerPath.readOnly == true)`,
				Message:    LibvirtReadOnlyMessage,
				Reason:     pointer.P(metav1.StatusReasonInvalid),
			}},
		},
	}
}

func containerPathRule(group string, versions []string, resources ...string) admissionregistrationv1.NamedRuleWithOperations {
	return admissionregistrationv1.NamedRuleWithOperations{RuleWithOperations: admissionregistrationv1.RuleWithOperations{
		Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
		Rule:       admissionregistrationv1.Rule{APIGroups: []string{group}, APIVersions: versions, Resources: resources},
	}}
}

func containerPathVolumes(root string) string {
	// The matched resources have different schemas. Select their embedding path
	// explicitly; dyn permits the paths belonging to the other resource types.
	root = "dyn(" + root + ")"
	return "request.resource.resource == 'virtualmachineinstances' ? (" + optionalVolumes(root, "spec.volumes") +
		") : request.resource.resource == 'virtualmachinepools' ? (" + optionalVolumes(root, "spec.virtualMachineTemplate.spec.template.spec.volumes") +
		") : request.resource.resource == 'virtualmachinesnapshotcontents' ? (" + optionalVolumes(root, "spec.source.virtualMachine.spec.template.spec.volumes") +
		") : (" + optionalVolumes(root, "spec.template.spec.volumes") + ")"
}

// NewLibvirtValidatingAdmissionPolicies collects the default stack's policies,
// with one independently deployable VAP per extracted validation.
func NewLibvirtValidatingAdmissionPolicies() []*admissionregistrationv1.ValidatingAdmissionPolicy {
	return []*admissionregistrationv1.ValidatingAdmissionPolicy{NewLibvirtContainerPathReadOnlyPolicy()}
}

// optionalVolumes preserves the CRD's behavior for missing templates and optional
// fields instead of adding required-field validation to the backend bundle.
func optionalVolumes(root, path string) string {
	var guards []string
	current := root
	for _, field := range strings.Split(path, ".") {
		current += "." + field
		guards = append(guards, "has("+current+")")
	}
	return strings.Join(guards, " && ") + " ? " + current + " : []"
}

func NewLibvirtValidatingAdmissionPolicyBindings() []*admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	var bindings []*admissionregistrationv1.ValidatingAdmissionPolicyBinding
	for _, policy := range NewLibvirtValidatingAdmissionPolicies() {
		bindings = append(bindings, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: "admissionregistration.k8s.io/v1", Kind: "ValidatingAdmissionPolicyBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: policy.Name},
			Spec:       admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: policy.Name, ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}},
		})
	}
	return bindings
}
