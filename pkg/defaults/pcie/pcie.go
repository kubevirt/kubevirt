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

package pcie

import (
	"strings"

	v1 "kubevirt.io/api/core/v1"
)

// SupportsPCIeHotplug reports whether the VMI spec uses PCIe bus topology
// and requires pcie-root-port controllers for hotplug capacity.
// Returns false for architectures that use flat bus topologies (s390x, ppc64le)
// and for non-PCIe machine types (i440fx).
func SupportsPCIeHotplug(spec *v1.VirtualMachineInstanceSpec) bool {
	switch spec.Architecture {
	case "amd64", "arm64", "":
	default:
		return false
	}
	if spec.Domain.Machine != nil &&
		!strings.Contains(spec.Domain.Machine.Type, "q35") &&
		!strings.HasPrefix(spec.Domain.Machine.Type, "virt") {
		return false
	}
	return true
}
