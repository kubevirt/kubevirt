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

package heartbeatlease

import (
	"crypto/sha256"
	"encoding/hex"
)

const (
	// ComponentLabel marks a virt-handler heartbeat Lease.
	ComponentLabel = "app.kubernetes.io/component"
	// ComponentValue is the value of ComponentLabel on a heartbeat Lease.
	ComponentValue = "virt-handler-heartbeat"

	// NamePrefix starts every per-node heartbeat Lease name.
	NamePrefix = "kubevirt-heartbeat-"

	// SuppressionLeaseName stores the deadline that covers turning HeartbeatLease
	// off. virt-handler must not be able to write this object.
	SuppressionLeaseName = "kubevirt-unresponsive-suppression"

	// NodeAnnotation records the node name. A label cannot hold a name longer
	// than 63 characters.
	NodeAnnotation = "kubevirt.io/node"

	// SuppressUntilAnnotation is the RFC3339 time until which the node
	// controller must not treat a stale heartbeat as unresponsive. It is set
	// on SuppressionLeaseName when HeartbeatLease turns off.
	SuppressUntilAnnotation = "kubevirt.io/suppress-unresponsive-until"

	// DurationSeconds matches the node controller's five minute timeout.
	// The controller uses its own constant. A writer cannot extend liveness
	// by changing this field.
	DurationSeconds int32 = 300

	maxNameLength = 253
)

// Name returns the Lease name for nodeName. A name longer than 253 characters
// is replaced with a stable hash so it stays a valid metadata name.
func Name(nodeName string) string {
	name := NamePrefix + nodeName
	if len(name) <= maxNameLength {
		return name
	}
	sum := sha256.Sum256([]byte(nodeName))
	return NamePrefix + hex.EncodeToString(sum[:])
}
