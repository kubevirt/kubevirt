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

package hugepages

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
)

// TransparentNUMAAlignment is the unit in bytes used to split guest RAM across NUMA cells.
const TransparentNUMAAlignment = 1024 * 1024

// ValidateMode checks both per-VMI modes and the cluster default.
func ValidateMode(field string, mode *v1.HugepagesMode, thpEnabled bool) []metav1.StatusCause {
	if mode == nil {
		return nil
	}
	var message string
	switch *mode {
	case "", v1.HugepagesModeStatic:
		return nil
	case v1.HugepagesModeTransparent:
		if thpEnabled {
			return nil
		}
		message = fmt.Sprintf("%s feature gate is not enabled", featuregate.THPMemoryBacking)
	default:
		message = fmt.Sprintf("%s is not a valid hugepages mode", *mode)
	}
	return []metav1.StatusCause{{Type: metav1.CauseTypeFieldValueInvalid, Field: field, Message: message}}
}

// EffectiveMode returns the hugepages mode for the VMI.
// When unset, the mode is static (default k8s behavior).
func EffectiveMode(hugepages *v1.Hugepages) v1.HugepagesMode {
	if hugepages == nil || hugepages.Mode == nil || *hugepages.Mode == "" {
		return v1.HugepagesModeStatic
	}
	return *hugepages.Mode
}

// IsTransparent reports whether hugepages are backed by transparent huge pages.
func IsTransparent(hugepages *v1.Hugepages) bool {
	return EffectiveMode(hugepages) == v1.HugepagesModeTransparent
}
