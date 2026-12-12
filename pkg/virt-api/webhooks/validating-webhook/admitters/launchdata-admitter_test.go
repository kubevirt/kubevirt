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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/testutils"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
)

var _ = Describe("Validating LaunchData Admitter", func() {
	var config *virtconfig.ClusterConfig
	var kvStore cache.Store

	// validMRConfigId is a base64-encoded SHA-384 digest (48 bytes), as TDX requires.
	validMRConfigId := base64.StdEncoding.EncodeToString(make([]byte, mrConfigIdLen))
	// validHostData is a base64-encoded SHA-256 digest (32 bytes), as SEV-SNP requires.
	validHostData := base64.StdEncoding.EncodeToString(make([]byte, hostDataLen))

	setFeatureGate := func(enabled bool) {
		kv := &v1.KubeVirt{
			Spec: v1.KubeVirtSpec{
				Configuration: v1.KubeVirtConfiguration{
					DeveloperConfiguration: &v1.DeveloperConfiguration{},
				},
			},
		}
		if enabled {
			kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{featuregate.InjectLaunchData}
		} else {
			kv.Spec.Configuration.DeveloperConfiguration.DisabledFeatureGates = []string{featuregate.InjectLaunchData}
		}
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)
	}

	admitCreate := func(launchData *v1.LaunchData) *admissionv1.AdmissionResponse {
		return NewLaunchDataAdmitter(config).Admit(
			context.Background(), createLaunchDataAdmissionReview(launchData, nil, admissionv1.Create))
	}

	admitUpdate := func(oldLaunchData, newLaunchData *v1.LaunchData) *admissionv1.AdmissionResponse {
		return NewLaunchDataAdmitter(config).Admit(
			context.Background(), createLaunchDataAdmissionReview(newLaunchData, oldLaunchData, admissionv1.Update))
	}

	ownerRefToVM := func(uid types.UID) metav1.OwnerReference {
		return metav1.OwnerReference{
			APIVersion: v1.VirtualMachineGroupVersionKind.GroupVersion().String(),
			Kind:       v1.VirtualMachineGroupVersionKind.Kind,
			Name:       "my-tdx-vm",
			UID:        uid,
			Controller: pointer.P(true),
		}
	}

	const (
		vmUID      types.UID = "6f1c2a3e-8b4d-4e5f-9a0b-1c2d3e4f5a6b"
		otherVMUID types.UID = "2b7e9d41-0c3f-4a6e-b8d2-5f1a7c9e3d0b"
	)

	newTDXLaunchData := func() *v1.LaunchData {
		return &v1.LaunchData{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "my-tdx-vm-launchdata",
				Namespace:       "default",
				OwnerReferences: []metav1.OwnerReference{ownerRefToVM(vmUID)},
			},
			Spec: v1.LaunchDataSpec{
				InitData: v1.InitDataSpec{
					MRConfigId: validMRConfigId,
					OEMStrings: []string{"kbs:///default/uuid/root"},
				},
			},
		}
	}

	BeforeEach(func() {
		config, _, kvStore = testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
		setFeatureGate(true)
	})

	Context("on create", func() {
		It("should accept a TDX LaunchData carrying mrConfigId", func() {
			Expect(admitCreate(newTDXLaunchData()).Allowed).To(BeTrue())
		})

		It("should accept a SEV-SNP LaunchData carrying hostData", func() {
			launchData := newTDXLaunchData()
			launchData.Spec.InitData.MRConfigId = ""
			launchData.Spec.InitData.HostData = validHostData

			Expect(admitCreate(launchData).Allowed).To(BeTrue())
		})

		It("should reject when the feature gate is disabled", func() {
			setFeatureGate(false)

			resp := admitCreate(newTDXLaunchData())
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Message).To(ContainSubstring("InjectLaunchData feature gate is not enabled"))
		})

		It("should reject when initData carries no digest", func() {
			launchData := newTDXLaunchData()
			launchData.Spec.InitData.MRConfigId = ""

			resp := admitCreate(launchData)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Message).To(ContainSubstring("must set either mrConfigId (TDX) or hostData (SEV-SNP)"))
		})

		It("should reject when initData carries both digests", func() {
			launchData := newTDXLaunchData()
			launchData.Spec.InitData.HostData = validHostData

			resp := admitCreate(launchData)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Message).To(ContainSubstring("only one of mrConfigId and hostData"))
		})

		It("should reject a digest that is not valid base64", func() {
			launchData := newTDXLaunchData()
			launchData.Spec.InitData.MRConfigId = "not!valid!base64"

			resp := admitCreate(launchData)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Message).To(ContainSubstring("must be base64-encoded"))
		})

		DescribeTable("should reject a digest of the wrong length",
			func(mutate func(*v1.LaunchData), expectedMessage string) {
				launchData := newTDXLaunchData()
				mutate(launchData)

				resp := admitCreate(launchData)
				Expect(resp.Allowed).To(BeFalse())
				Expect(resp.Result.Message).To(ContainSubstring(expectedMessage))
			},
			Entry("mrConfigId holding a SHA-256 digest instead of SHA-384",
				func(ld *v1.LaunchData) { ld.Spec.InitData.MRConfigId = validHostData },
				"must decode to 48 bytes, got 32"),
			Entry("hostData holding a SHA-384 digest instead of SHA-256",
				func(ld *v1.LaunchData) {
					ld.Spec.InitData.MRConfigId = ""
					ld.Spec.InitData.HostData = validMRConfigId
				},
				"must decode to 32 bytes, got 48"),
		)

		DescribeTable("should reject when the LaunchData is not owned by a VirtualMachine",
			func(mutate func(*v1.LaunchData)) {
				launchData := newTDXLaunchData()
				mutate(launchData)

				resp := admitCreate(launchData)
				Expect(resp.Allowed).To(BeFalse())
				Expect(causeMessages(resp)).To(ContainElement(
					ContainSubstring("must have a controller ownerReference to the VirtualMachine")))
			},
			Entry("without ownerReferences", func(ld *v1.LaunchData) {
				ld.OwnerReferences = nil
			}),
			Entry("when the reference to the VM is not the controller one", func(ld *v1.LaunchData) {
				ld.OwnerReferences[0].Controller = nil
			}),
			Entry("when the controller reference is not a VirtualMachine", func(ld *v1.LaunchData) {
				ld.OwnerReferences[0].Kind = v1.VirtualMachineInstanceGroupVersionKind.Kind
			}),
			Entry("when the controller reference is a VirtualMachine of another API group", func(ld *v1.LaunchData) {
				ld.OwnerReferences[0].APIVersion = "example.com/v1"
			}),
		)

		It("should reject when oemStrings is empty", func() {
			launchData := newTDXLaunchData()
			launchData.Spec.InitData.OEMStrings = nil

			resp := admitCreate(launchData)
			Expect(resp.Allowed).To(BeFalse())
			Expect(causeMessages(resp)).To(ContainElement(ContainSubstring("oemStrings is required")))
		})

		// A single entry encodes to `["<entry>"]`, i.e. 4 bytes of JSON on top
		// of the entry itself when it needs no escaping.
		const singleEntryJSONOverhead = 4

		It("should accept oemStrings whose JSON encoding is exactly at the size limit", func() {
			launchData := newTDXLaunchData()
			launchData.Spec.InitData.OEMStrings = []string{
				strings.Repeat("a", maxOEMStringsJSONSize-singleEntryJSONOverhead),
			}

			Expect(admitCreate(launchData).Allowed).To(BeTrue())
		})

		DescribeTable("should reject oemStrings whose JSON encoding exceeds the size limit",
			func(oemStrings []string) {
				launchData := newTDXLaunchData()
				launchData.Spec.InitData.OEMStrings = oemStrings

				resp := admitCreate(launchData)
				Expect(resp.Allowed).To(BeFalse())
				Expect(causeMessages(resp)).To(ContainElement(ContainSubstring("exceeds the limit")))
			},
			Entry("when a single entry is one byte over",
				[]string{strings.Repeat("a", maxOEMStringsJSONSize-singleEntryJSONOverhead+1)}),
			Entry("when the size is spread across many entries",
				[]string{
					strings.Repeat("a", maxOEMStringsJSONSize/2),
					strings.Repeat("b", maxOEMStringsJSONSize/2),
				}),
			// '<' is escaped as the 6-byte <, so the raw value is far
			// under the limit while its encoding is over it.
			Entry("when escaping pushes a raw value under the limit over it",
				[]string{strings.Repeat("<", maxOEMStringsJSONSize/6)}),
		)
	})

	Context("on update", func() {
		It("should reject a change to the spec", func() {
			oldLaunchData := newTDXLaunchData()
			newLaunchData := newTDXLaunchData()
			newLaunchData.Spec.InitData.OEMStrings = []string{"kbs:///default/uuid/other"}

			resp := admitUpdate(oldLaunchData, newLaunchData)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Message).To(ContainSubstring("LaunchData spec is immutable"))
		})

		It("should reject a change to the digest even when it stays valid", func() {
			oldLaunchData := newTDXLaunchData()
			newLaunchData := newTDXLaunchData()
			newLaunchData.Spec.InitData.MRConfigId = base64.StdEncoding.EncodeToString(
				[]byte(strings.Repeat("x", mrConfigIdLen)))

			resp := admitUpdate(oldLaunchData, newLaunchData)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Message).To(ContainSubstring("LaunchData spec is immutable"))
		})

		It("should allow a metadata-only change", func() {
			oldLaunchData := newTDXLaunchData()
			newLaunchData := newTDXLaunchData()
			newLaunchData.Labels = map[string]string{"team": "confidential"}

			Expect(admitUpdate(oldLaunchData, newLaunchData).Allowed).To(BeTrue())
		})

		DescribeTable("should reject redirecting the binding to another VirtualMachine",
			func(oldOwners, newOwners []metav1.OwnerReference) {
				oldLaunchData := newTDXLaunchData()
				oldLaunchData.OwnerReferences = oldOwners
				newLaunchData := newTDXLaunchData()
				newLaunchData.OwnerReferences = newOwners

				resp := admitUpdate(oldLaunchData, newLaunchData)
				Expect(resp.Allowed).To(BeFalse())
				Expect(causeMessages(resp)).To(ContainElement(
					ContainSubstring("cannot be added or changed after creation")))
			},
			Entry("when the controller ownerReference points to another VM",
				[]metav1.OwnerReference{ownerRefToVM(vmUID)},
				[]metav1.OwnerReference{ownerRefToVM(otherVMUID)}),
			// Removing and re-adding it would otherwise rebind it in two steps.
			Entry("when a controller ownerReference is added to a LaunchData without one",
				nil,
				[]metav1.OwnerReference{ownerRefToVM(otherVMUID)}),
		)

		It("should allow removing the controller ownerReference", func() {
			// Garbage collection does this when the VM is deleted with orphan
			// propagation; without an owner the LaunchData launches no VMI.
			oldLaunchData := newTDXLaunchData()
			newLaunchData := newTDXLaunchData()
			newLaunchData.OwnerReferences = nil

			Expect(admitUpdate(oldLaunchData, newLaunchData).Allowed).To(BeTrue())
		})
	})

	It("should reject an unexpected resource", func() {
		ar := createLaunchDataAdmissionReview(newTDXLaunchData(), nil, admissionv1.Create)
		ar.Request.Resource.Resource = "virtualmachines"

		resp := NewLaunchDataAdmitter(config).Admit(context.Background(), ar)
		Expect(resp.Allowed).To(BeFalse())
		Expect(resp.Result.Message).To(ContainSubstring("unexpected resource"))
	})
})

func causeMessages(resp *admissionv1.AdmissionResponse) []string {
	ExpectWithOffset(1, resp.Result).ToNot(BeNil())
	ExpectWithOffset(1, resp.Result.Details).ToNot(BeNil())

	messages := make([]string, 0, len(resp.Result.Details.Causes))
	for _, cause := range resp.Result.Details.Causes {
		messages = append(messages, cause.Message)
	}
	return messages
}

func createLaunchDataAdmissionReview(
	launchData, oldLaunchData *v1.LaunchData,
	operation admissionv1.Operation,
) *admissionv1.AdmissionReview {
	raw, err := json.Marshal(launchData)
	ExpectWithOffset(1, err).ToNot(HaveOccurred())

	ar := &admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			Resource: metav1.GroupVersionResource{
				Group:    v1.SchemeGroupVersion.Group,
				Version:  v1.SchemeGroupVersion.Version,
				Resource: v1.ResourceLaunchDataPlural,
			},
			Object:    runtime.RawExtension{Raw: raw},
			Operation: operation,
		},
	}

	if oldLaunchData != nil {
		oldRaw, err := json.Marshal(oldLaunchData)
		ExpectWithOffset(1, err).ToNot(HaveOccurred())
		ar.Request.OldObject = runtime.RawExtension{Raw: oldRaw}
	}

	return ar
}
