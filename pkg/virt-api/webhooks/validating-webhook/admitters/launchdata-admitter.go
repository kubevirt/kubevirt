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

package admitters

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/util"
	webhookutils "kubevirt.io/kubevirt/pkg/util/webhooks"
	validating_webhooks "kubevirt.io/kubevirt/pkg/util/webhooks/validating-webhooks"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
)

const (
	// mrConfigIdLen is the size in bytes of the TDX MR_CONFIG_ID register,
	// which holds a SHA-384 digest of the init-data.
	mrConfigIdLen = 48
	// hostDataLen is the size in bytes of the SEV-SNP HOST_DATA field, which
	// holds a SHA-256 digest of the init-data.
	hostDataLen = 32
	// maxOEMStringsJSONSize bounds the JSON encoding of initData.oemStrings,
	// which is the exact value virt-controller places in the
	// LAUNCHDATA_OEMSTRINGS env var of the virt-launcher pod. Three limits apply
	// downstream; the first two come from the kernel's MAX_ARG_STRLEN (128 KiB
	// per string):
	//
	//   - The env var itself. Exceeding it makes the exec of virt-launcher fail
	//     with E2BIG, an error that does not point back at the LaunchData.
	//   - The QEMU command line. libvirt passes all OEM strings as a single
	//     "-smbios type=11,value=A,value=B,..." argument and doubles every comma
	//     in the values, so that one argument can grow past the JSON size: up
	//     to 2x for values made of commas, and up to ~7/3x for many empty
	//     values, where each 3-byte `"",` in JSON becomes a 7-byte ",value=".
	//   - The SMBIOS tables. QEMU places the OEM strings in a type 11
	//     structure, and with the 32-bit SMBIOS entry point all tables together
	//     are limited to 65535 bytes. A type 11 structure takes roughly as many
	//     bytes as the JSON encoding, so 32 KiB leaves room for the other tables.
	//
	// 32 KiB keeps the worst case (~75 KiB on the QEMU command line) well under
	// 128 KiB, while init-data documents are typically a few KiB.
	maxOEMStringsJSONSize = 32 * 1024
)

type LaunchDataAdmitter struct {
	Config *virtconfig.ClusterConfig
}

func NewLaunchDataAdmitter(config *virtconfig.ClusterConfig) *LaunchDataAdmitter {
	return &LaunchDataAdmitter{Config: config}
}

func (admitter *LaunchDataAdmitter) Admit(_ context.Context, ar *admissionv1.AdmissionReview) *admissionv1.AdmissionResponse {
	if resource := ar.Request.Resource.Resource; resource != v1.ResourceLaunchDataPlural {
		return webhookutils.ToAdmissionResponseError(
			fmt.Errorf("unexpected resource: %s, expected: %s", resource, v1.ResourceLaunchDataPlural))
	}

	launchData := &v1.LaunchData{}
	if err := json.Unmarshal(ar.Request.Object.Raw, launchData); err != nil {
		return webhookutils.ToAdmissionResponseError(err)
	}

	var causes []metav1.StatusCause
	switch ar.Request.Operation {
	case admissionv1.Create:
		if !admitter.Config.InjectLaunchDataEnabled() {
			return webhookutils.ToAdmissionResponseError(
				fmt.Errorf("InjectLaunchData feature gate is not enabled"))
		}
		causes = append(validateLaunchDataOwner(launchData), validateLaunchDataSpec(launchData)...)
	case admissionv1.Update:
		oldLaunchData := &v1.LaunchData{}
		if err := json.Unmarshal(ar.Request.OldObject.Raw, oldLaunchData); err != nil {
			return webhookutils.ToAdmissionResponseError(err)
		}
		causes = append(validateLaunchDataUpdate(oldLaunchData, launchData),
			validateLaunchDataOwnerUpdate(oldLaunchData, launchData)...)
	}

	resp := validating_webhooks.NewPassingAdmissionResponse()
	if len(causes) > 0 {
		resp.Allowed = false
		resp.Result = &metav1.Status{
			Message: causes[0].Message,
			Reason:  metav1.StatusReasonInvalid,
			Details: &metav1.StatusDetails{
				Causes: causes,
			},
		}
	}
	return resp
}

// validateLaunchDataUpdate rejects any change to the spec. The LaunchData spec
// is complete-on-create: a VMI may already have been launched with these
// values committed to a hardware measurement register, so changing them would
// silently desynchronize the CR from what the guest actually attests to.
// Metadata updates (labels, annotations, finalizers) stay allowed.
func validateLaunchDataUpdate(oldLaunchData, newLaunchData *v1.LaunchData) []metav1.StatusCause {
	if equality.Semantic.DeepEqual(oldLaunchData.Spec, newLaunchData.Spec) {
		return nil
	}

	return []metav1.StatusCause{{
		Type:    metav1.CauseTypeFieldValueInvalid,
		Message: "LaunchData spec is immutable",
		Field:   field.NewPath("spec").String(),
	}}
}

// validateLaunchDataOwner requires a new LaunchData to be bound to the
// VirtualMachine it belongs to through its controller ownerReference.
// virt-controller only launches a VMI whose owning VM has the UID in that
// reference, and garbage collection deletes the LaunchData with the VM. The API
// server has already checked that at most one ownerReference is the controller
// and that its UID is set.
func validateLaunchDataOwner(launchData *v1.LaunchData) []metav1.StatusCause {
	if _, ok := util.OwningVirtualMachine(launchData); ok {
		return nil
	}

	return []metav1.StatusCause{{
		Type:    metav1.CauseTypeFieldValueRequired,
		Message: "LaunchData must have a controller ownerReference to the VirtualMachine it belongs to",
		Field:   field.NewPath("metadata", "ownerReferences").String(),
	}}
}

// validateLaunchDataOwnerUpdate keeps the binding to the VirtualMachine from
// being redirected after creation. The spec is immutable, but ownerReferences
// live in metadata, which updates may otherwise change freely: without this,
// anyone allowed to update a LaunchData could point it at another VM.
//
// Removing the controller ownerReference is allowed. Garbage collection does
// it when the VM is deleted with orphan propagation, and a LaunchData without
// an owner can no longer launch any VMI. Adding one is rejected, since removing
// and then re-adding it would otherwise rebind the LaunchData in two steps.
func validateLaunchDataOwnerUpdate(oldLaunchData, newLaunchData *v1.LaunchData) []metav1.StatusCause {
	newOwner := metav1.GetControllerOfNoCopy(newLaunchData)
	if newOwner == nil {
		return nil
	}

	oldOwner := metav1.GetControllerOfNoCopy(oldLaunchData)
	if oldOwner != nil && oldOwner.APIVersion == newOwner.APIVersion && oldOwner.Kind == newOwner.Kind &&
		oldOwner.Name == newOwner.Name && oldOwner.UID == newOwner.UID {
		return nil
	}

	return []metav1.StatusCause{{
		Type:    metav1.CauseTypeFieldValueInvalid,
		Message: "the controller ownerReference of a LaunchData cannot be added or changed after creation",
		Field:   field.NewPath("metadata", "ownerReferences").String(),
	}}
}

func validateLaunchDataSpec(launchData *v1.LaunchData) []metav1.StatusCause {
	var causes []metav1.StatusCause
	specPath := field.NewPath("spec")

	initData := launchData.Spec.InitData
	initDataPath := specPath.Child("initData")

	// Exactly one digest must be set. The webhook does not look at the VMI
	// platform: TDX and SEV-SNP each use one of these fields, and which one is
	// used is decided by the producer of the CR.
	switch {
	case initData.MRConfigId == "" && initData.HostData == "":
		causes = append(causes, metav1.StatusCause{
			Type:    metav1.CauseTypeFieldValueRequired,
			Message: "initData must set either mrConfigId (TDX) or hostData (SEV-SNP)",
			Field:   initDataPath.String(),
		})
	case initData.MRConfigId != "" && initData.HostData != "":
		causes = append(causes, metav1.StatusCause{
			Type:    metav1.CauseTypeFieldValueInvalid,
			Message: "initData must set only one of mrConfigId and hostData, not both",
			Field:   initDataPath.String(),
		})
	case initData.MRConfigId != "":
		causes = append(causes, validateDigest(
			initData.MRConfigId, mrConfigIdLen, initDataPath.Child("mrConfigId"))...)
	default:
		causes = append(causes, validateDigest(
			initData.HostData, hostDataLen, initDataPath.Child("hostData"))...)
	}

	if len(initData.OEMStrings) == 0 {
		causes = append(causes, metav1.StatusCause{
			Type:    metav1.CauseTypeFieldValueRequired,
			Message: "initData oemStrings is required",
			Field:   initDataPath.Child("oemStrings").String(),
		})
	} else {
		causes = append(causes, validateOEMStringsSize(initData.OEMStrings, initDataPath.Child("oemStrings"))...)
	}

	return causes
}

// validateOEMStringsSize rejects oemStrings whose JSON encoding exceeds
// maxOEMStringsJSONSize. It measures the encoding rather than the raw strings
// because that is what reaches the env var: json.Marshal adds quotes and
// separators and escapes characters such as '<', '>' and '&' as 6-byte \uXXXX
// sequences. It must encode the same way as virt-controller's
// injectLaunchDataEnvVars.
func validateOEMStringsSize(oemStrings []string, path *field.Path) []metav1.StatusCause {
	// Marshalling a []string cannot fail.
	oemJSON, _ := json.Marshal(oemStrings)
	if len(oemJSON) <= maxOEMStringsJSONSize {
		return nil
	}

	return []metav1.StatusCause{{
		Type: metav1.CauseTypeFieldValueInvalid,
		Message: fmt.Sprintf("%s encodes to %d bytes of JSON, which exceeds the limit of %d bytes",
			path.String(), len(oemJSON), maxOEMStringsJSONSize),
		Field: path.String(),
	}}
}

// validateDigest checks that value is valid base64 and decodes to exactly
// expectedLen bytes. It does not verify that the digest actually corresponds to
// the init-data carried in oemStrings: that relationship is established by the
// producer and checked by the guest at attestation time.
func validateDigest(value string, expectedLen int, path *field.Path) []metav1.StatusCause {
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return []metav1.StatusCause{{
			Type:    metav1.CauseTypeFieldValueInvalid,
			Message: fmt.Sprintf("%s must be base64-encoded: %v", path.String(), err),
			Field:   path.String(),
		}}
	}

	if len(decoded) != expectedLen {
		return []metav1.StatusCause{{
			Type: metav1.CauseTypeFieldValueInvalid,
			Message: fmt.Sprintf("%s must decode to %d bytes, got %d",
				path.String(), expectedLen, len(decoded)),
			Field: path.String(),
		}}
	}

	return nil
}
