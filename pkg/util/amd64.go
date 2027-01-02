/* Licensed under the Apache License, Version 2.0 (the "License");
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
 * Copyright the KubeVirt Authors.
 *
 */

package util

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	v1 "kubevirt.io/api/core/v1"
)

// Check if a VMI spec requests AMD SEV
func IsSEVVMI(vmi *v1.VirtualMachineInstance) bool {
	if vmi.Spec.Domain.LaunchSecurity == nil {
		return false
	}
	return vmi.Spec.Domain.LaunchSecurity.SEV != nil || vmi.Spec.Domain.LaunchSecurity.SNP != nil
}

// Check if VMI spec requests AMD SEV-ES
func IsSEVESVMI(vmi *v1.VirtualMachineInstance) bool {
	if vmi.Spec.Domain.LaunchSecurity == nil ||
		vmi.Spec.Domain.LaunchSecurity.SEV == nil ||
		vmi.Spec.Domain.LaunchSecurity.SEV.Policy == nil ||
		vmi.Spec.Domain.LaunchSecurity.SEV.Policy.EncryptedState == nil {
		return false
	}
	return *vmi.Spec.Domain.LaunchSecurity.SEV.Policy.EncryptedState
}

// Check if a VMI spec requests AMD SEV-SNP
func IsSEVSNPVMI(vmi *v1.VirtualMachineInstance) bool {
	return vmi.Spec.Domain.LaunchSecurity != nil && vmi.Spec.Domain.LaunchSecurity.SNP != nil
}

// Check if a VMI spec requests SEV with attestation
func IsSEVAttestationRequested(vmi *v1.VirtualMachineInstance) bool {
	if !IsSEVVMI(vmi) {
		return false
	}
	// If SEV-SNP is requested, attestation is not applicable
	if IsSEVSNPVMI(vmi) {
		return false
	}
	// Check if SEV is configured before accessing Attestation
	if vmi.Spec.Domain.LaunchSecurity.SEV == nil {
		return false
	}
	return vmi.Spec.Domain.LaunchSecurity.SEV.Attestation != nil
}

// Check if a VMI spec requests Intel TDX
func IsTDXVMI(vmi *v1.VirtualMachineInstance) bool {
	return vmi.Spec.Domain.LaunchSecurity != nil && vmi.Spec.Domain.LaunchSecurity.TDX != nil
}

func LaunchSecurityTypes(launchSec *v1.LaunchSecurity) []string {
	if launchSec == nil {
		return nil
	}

	var types []string
	if launchSec.SEV != nil {
		types = append(types, "SEV")
	}
	if launchSec.SNP != nil {
		types = append(types, "SNP")
	}
	if launchSec.TDX != nil {
		types = append(types, "TDX")
	}

	return types
}

// LaunchDataRef returns the name of the LaunchData CR referenced by the VMI
// and true when the reference is set. Returns ("", false) otherwise.
func LaunchDataRef(vmi *v1.VirtualMachineInstance) (string, bool) {
	launchSecurity := vmi.Spec.Domain.LaunchSecurity
	if launchSecurity == nil || launchSecurity.LaunchDataRef == "" {
		return "", false
	}
	return launchSecurity.LaunchDataRef, true
}

// OwningVirtualMachine returns the controller ownerReference of obj when it
// references a KubeVirt VirtualMachine, and false otherwise.
//
// Only the controller reference counts: an object may carry several
// ownerReferences, but at most one with Controller set, and that is the one
// that binds a VMI or a LaunchData to its VirtualMachine.
func OwningVirtualMachine(obj metav1.Object) (*metav1.OwnerReference, bool) {
	ref := metav1.GetControllerOfNoCopy(obj)
	if ref == nil || ref.Kind != v1.VirtualMachineGroupVersionKind.Kind {
		return nil, false
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil || gv.Group != v1.VirtualMachineGroupVersionKind.Group {
		return nil, false
	}
	return ref, true
}
