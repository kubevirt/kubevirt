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
	"fmt"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/util/heartbeatlease"
)

const (
	// HeartbeatLeasePolicyName limits which Leases virt-handler may write.
	HeartbeatLeasePolicyName = "kubevirt-handler-heartbeat-lease-policy"
	// HeartbeatLeaseBindingName binds that policy. It is not the node-restriction
	// binding: that binding matches Nodes.
	HeartbeatLeaseBindingName = "kubevirt-handler-heartbeat-lease-binding"
	heartbeatLeaseAppLabel    = "kubevirt-handler-heartbeat-lease"

	// HeartbeatLeaseErr is returned when virt-handler writes a Lease that is not
	// its own heartbeat object.
	HeartbeatLeaseErr = "virt-handler may only write a heartbeat Lease"
	// HeartbeatLeaseNodeErr is returned when the Lease is not bound to the
	// authenticated node. The node name lives in an annotation because a label
	// cannot hold a name longer than 63 characters.
	HeartbeatLeaseNodeErr = "virt-handler may only write the heartbeat Lease for its own node"

	nodeNameExtraKey = "authentication.kubernetes.io/node-name"
)

// heartbeatLeaseAllowedExpr accepts a Lease whose name starts with either
// heartbeat prefix and that carries the heartbeat component label. The node
// expression then decides which prefix this caller may use. JSON merge patch
// is admitted as UPDATE, so both CREATE and UPDATE use this expression.
func heartbeatLeaseAllowedExpr() string {
	return fmt.Sprintf(
		`has(object.metadata.name) && (object.metadata.name.startsWith(%q) || object.metadata.name.startsWith(%q)) && `+
			`has(object.metadata.labels) && %q in object.metadata.labels && `+
			`object.metadata.labels[%q] == %q`,
		heartbeatlease.NamePrefix,
		heartbeatlease.LongNamePrefix,
		heartbeatlease.ComponentLabel,
		heartbeatlease.ComponentLabel,
		heartbeatlease.ComponentValue,
	)
}

// heartbeatLeaseNodeExpr binds the Lease to the authenticated node.
// kubevirt.io/node must match authentication.kubernetes.io/node-name.
// A name that fits must be kubevirt-heartbeat- plus that node name.
// A name that does not fit must start with kubevirt-hb-. That prefix is not
// a prefix of kubevirt-heartbeat-, so it cannot be another node's Lease.
// A request with no node identity is denied.
func heartbeatLeaseNodeExpr() string {
	ann := heartbeatlease.NodeAnnotation
	prefix := heartbeatlease.NamePrefix
	longPrefix := heartbeatlease.LongNamePrefix
	return fmt.Sprintf(
		`has(request.userInfo.extra) && %q in request.userInfo.extra && `+
			`request.userInfo.extra[%q].size() > 0 && `+
			`has(object.metadata.annotations) && %q in object.metadata.annotations && `+
			`object.metadata.annotations[%q] == request.userInfo.extra[%q][0] && `+
			`has(object.metadata.name) && size(object.metadata.name) <= %d && (`+
			`object.metadata.name == %q + request.userInfo.extra[%q][0] || `+
			`(size(%q + request.userInfo.extra[%q][0]) > %d && `+
			`object.metadata.name.startsWith(%q)))`,
		nodeNameExtraKey,
		nodeNameExtraKey,
		ann,
		ann,
		nodeNameExtraKey,
		heartbeatlease.MaxNameLength,
		prefix,
		nodeNameExtraKey,
		prefix,
		nodeNameExtraKey,
		heartbeatlease.MaxNameLength,
		longPrefix,
	)
}

// heartbeatLeaseNodeStableExpr rejects an update that changes kubevirt.io/node.
// oldObject is null on create.
func heartbeatLeaseNodeStableExpr() string {
	ann := heartbeatlease.NodeAnnotation
	return fmt.Sprintf(
		`oldObject == null || (has(oldObject.metadata.annotations) && `+
			`%q in oldObject.metadata.annotations && `+
			`oldObject.metadata.annotations[%q] == object.metadata.annotations[%q])`,
		ann,
		ann,
		ann,
	)
}

func heartbeatLeaseRules() []admissionregistrationv1.NamedRuleWithOperations {
	return []admissionregistrationv1.NamedRuleWithOperations{
		{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{
					admissionregistrationv1.Create,
					admissionregistrationv1.Update,
				},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{"coordination.k8s.io"},
					APIVersions: []string{"v1"},
					Resources:   []string{"leases"},
				},
			},
		},
	}
}

// NewHeartbeatLeaseValidatingAdmissionPolicy allows the virt-handler ServiceAccount
// to create and update only its heartbeat Leases. virtHandlerServiceAccount is the
// full username, for example system:serviceaccount:kubevirt:kubevirt-handler.
// Other users are skipped by the match condition. failurePolicy is Fail.
func NewHeartbeatLeaseValidatingAdmissionPolicy(virtHandlerServiceAccount string) *admissionregistrationv1.ValidatingAdmissionPolicy {
	return &admissionregistrationv1.ValidatingAdmissionPolicy{
		TypeMeta: metav1.TypeMeta{
			APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
			Kind:       "ValidatingAdmissionPolicy",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: HeartbeatLeasePolicyName,
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: pointer.P(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: heartbeatLeaseRules(),
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{
					Name:       "virt-handler-user-only",
					Expression: fmt.Sprintf("request.userInfo.username == %q", virtHandlerServiceAccount),
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{
					Expression: heartbeatLeaseAllowedExpr(),
					Message:    HeartbeatLeaseErr,
					Reason:     pointer.P(metav1.StatusReasonForbidden),
				},
				{
					Expression: heartbeatLeaseNodeExpr(),
					Message:    HeartbeatLeaseNodeErr,
					Reason:     pointer.P(metav1.StatusReasonForbidden),
				},
				{
					Expression: heartbeatLeaseNodeStableExpr(),
					Message:    HeartbeatLeaseNodeErr,
					Reason:     pointer.P(metav1.StatusReasonForbidden),
				},
			},
		},
	}
}

// NewHeartbeatLeaseValidatingAdmissionPolicyBinding binds the heartbeat Lease
// policy to Lease creates and updates.
func NewHeartbeatLeaseValidatingAdmissionPolicyBinding() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	return &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		TypeMeta: metav1.TypeMeta{
			APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
			Kind:       "ValidatingAdmissionPolicyBinding",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: HeartbeatLeaseBindingName,
			Labels: map[string]string{
				v1.AppLabel:       heartbeatLeaseAppLabel,
				v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
			},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: HeartbeatLeasePolicyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{
				admissionregistrationv1.Deny,
			},
			MatchResources: &admissionregistrationv1.MatchResources{
				ResourceRules: heartbeatLeaseRules(),
			},
		},
	}
}
