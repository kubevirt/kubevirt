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
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admission/v1"
	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/rand"
	clonebase "kubevirt.io/api/clone"
	clone "kubevirt.io/api/clone/v1beta1"
	"kubevirt.io/api/core"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/pointer"
)

var _ = Describe("Validating VirtualMachineClone Admitter", func() {
	var admitter *VirtualMachineCloneAdmitter
	var vmClone *clone.VirtualMachineClone

	BeforeEach(func() {
		admitter = NewVMCloneAdmitter(stubClusterConfigurer{snapshotEnabled: true})
		vmClone = newValidClone()
	})

	It("should allow legal clone", func() {
		admitter.admitAndExpect(vmClone, true)
	})

	DescribeTable("should reject clone with source that lacks information", func(getSource func() *k8sv1.TypedLocalObjectReference) {
		vmClone.Spec.Source = getSource()
		admitter.admitAndExpect(vmClone, false)
	},
		Entry("Source without Name", func() *k8sv1.TypedLocalObjectReference {
			source := newValidObjReference()
			source.Name = ""
			return source
		}),
		Entry("Source without Kind", func() *k8sv1.TypedLocalObjectReference {
			source := newValidObjReference()
			source.Kind = ""
			return source
		}),
		Entry("Source with nil APIGroup", func() *k8sv1.TypedLocalObjectReference {
			source := newValidObjReference()
			source.APIGroup = nil
			return source
		}),
		Entry("Source with empty APIGroup", func() *k8sv1.TypedLocalObjectReference {
			source := newValidObjReference()
			source.APIGroup = pointer.P("")
			return source
		}),
		Entry("Source with bad kind", func() *k8sv1.TypedLocalObjectReference {
			source := newValidObjReference()
			source.Kind = "Foobar"
			return source
		}),
	)

	Context("source types", func() {

		DescribeTable("should allow legal types", func(kind string) {
			vmClone.Spec.Source.Kind = kind
			admitter.admitAndExpect(vmClone, true)
		},
			Entry("VM", virtualMachineKind),
			Entry("Snapshot", virtualMachineSnapshotKind),
		)

		It("Should reject unknown source type", func() {
			vmClone.Spec.Source.Kind = rand.String(5)
			admitter.admitAndExpect(vmClone, false)
		})
	})

	It("Should reject unknown target type", func() {
		vmClone.Spec.Target.Kind = rand.String(5)
		admitter.admitAndExpect(vmClone, false)
	})

	It("Should allow source VM that does not exist", func() {
		vmClone.Spec.Source.Name = "vm-that-doesnt-exist"
		admitter.admitAndExpect(vmClone, true)
	})

	When("Both source and target kinds are VirtualMachine", func() {
		It("Should reject a target with the same name as the source", func() {
			vmClone.Spec.Source.Kind = virtualMachineKind
			vmClone.Spec.Target.Kind = virtualMachineKind

			vmClone.Spec.Target.Name = vmClone.Spec.Source.Name
			admitter.admitAndExpect(vmClone, false)
		})
	})

	When("Source kind is a VirtualMachineSnapshot and target kind is VirtualMachine", func() {
		It("Should allow the target to have the same name as the source", func() {
			vmClone.Spec.Source.Kind = virtualMachineSnapshotKind
			vmClone.Spec.Target.Kind = virtualMachineKind

			vmClone.Spec.Target.Name = vmClone.Spec.Source.Name
			admitter.admitAndExpect(vmClone, true)
		})
	})

	It("Should reject if snapshot feature gate is not enabled", func() {
		admitter := NewVMCloneAdmitter(stubClusterConfigurer{snapshotEnabled: false})
		admitter.admitAndExpect(vmClone, false)
	})

	It("should allow if vmsnapshot contents don't include a volume's backup", func() {
		vmClone.Spec.Source.Kind = virtualMachineSnapshotKind

		admitter.admitAndExpect(vmClone, true)
	})

	Context("Annotations and labels filters", func() {
		testFilter := func(filter string, expectAllowed bool) {
			vmClone.Spec.LabelFilters = []string{filter}
			vmClone.Spec.AnnotationFilters = []string{filter}
			admitter.admitAndExpect(vmClone, expectAllowed)
		}

		DescribeTable("Should reject", func(filter string) {
			testFilter(filter, false)

		},
			Entry("negation character alone", "!"),
			Entry("negation in the middle", "mykey/!something"),
			Entry("negation in the end", "mykey/something!"),
			Entry("wildcard in the beginning", "*mykey/something"),
			Entry("wildcard in the middle", "mykey/*something"),
		)

		DescribeTable("Should allow", func(filter string) {
			testFilter(filter, true)
		},
			Entry("regular filter", "mykey/something"),
			Entry("wildcard only", "*"),
			Entry("wildcard in the end", "mykey/something*"),
			Entry("negation in the beginning", "!mykey/something"),
		)
	})

	Context("Template Annotations and labels filters", func() {
		testFilter := func(filter string, expectAllowed bool) {
			vmClone.Spec.Template.LabelFilters = []string{filter}
			vmClone.Spec.Template.AnnotationFilters = []string{filter}
			admitter.admitAndExpect(vmClone, expectAllowed)
		}

		DescribeTable("Should reject", func(filter string) {
			testFilter(filter, false)
		},
			Entry("templateFilter negation character alone", "!"),
			Entry("templateFilter negation in the middle", "mykey/!something"),
			Entry("templateFilter negation in the end", "mykey/something!"),
			Entry("templateFilter wildcard in the beginning", "*mykey/something"),
			Entry("templateFilter wildcard in the middle", "mykey/*something"),
		)

		DescribeTable("Should allow", func(filter string) {
			testFilter(filter, true)
		},
			Entry("templateFilter regular filter", "mykey/something"),
			Entry("templateFilter wildcard only", "*"),
			Entry("templateFilter wildcard in the end", "mykey/something*"),
			Entry("templateFilter negation in the beginning", "!mykey/something"),
		)
	})

	DescribeTable("newMacAddresses", func(mac string, expectAllowed bool) {
		vmClone.Spec.NewMacAddresses = map[string]string{
			"default": mac,
		}
		admitter.admitAndExpect(vmClone, expectAllowed)
	},
		Entry("valid mac address", "00:00:00:00:00:00", true),
		Entry("invalid mac address", "00:00:00:00:00", false),
	)

	Context("Custom patches", func() {
		It("Should accept valid JSON patches", func() {
			validPatch := patch.New(patch.WithReplace("/spec/template/spec/domain/devices/interfaces/0/macAddress", "DE-AD-00-FF-FF-FF"))

			var err error
			vmClone.Spec.Patches, err = validPatch.ToSlice()
			Expect(err).NotTo(HaveOccurred())

			admitter.admitAndExpect(vmClone, true)
		})

		It("Should reject invalid JSON patches", func() {
			vmClone.Spec.Patches = []string{ // Missing comma after "replace"
				`{"op": "replace" "path": "/spec/template/spec/domain/devices/interfaces/0/macAddress", "value": "DE-AD-00-FF-FF-FF"}`,
			}

			admitter.admitAndExpect(vmClone, false)
		})

		DescribeTable("Should reject patches a VirtualMachineRestore rejects", func(rawPatch, expectedMessage string) {
			vmClone.Spec.Patches = []string{
				`{"op": "add", "path": "/spec/runStrategy", "value": "Always"}`,
				rawPatch,
			}

			resp := admitter.Admit(context.Background(), createCloneAdmissionReview(vmClone))
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Details.Causes).To(ConsistOf(metav1.StatusCause{
				Type:    metav1.CauseTypeFieldValueInvalid,
				Message: expectedMessage,
				Field:   "spec.patches[1]",
			}))
		},
			Entry("whole labels map",
				`{"op": "add", "path": "/metadata/labels", "value": {"app": "cloned"}}`,
				`patching is valid only for elements under /spec/ only: {"op": "add", "path": "/metadata/labels", "value": {"app": "cloned"}}`),
			Entry("metadata name",
				`{"op": "replace", "path": "/metadata/name", "value": "other"}`,
				`patching is valid only for elements under /spec/ only: {"op": "replace", "path": "/metadata/name", "value": "other"}`),
			Entry("status",
				`{"op": "replace", "path": "/status", "value": {}}`,
				`patching is valid only for elements under /spec/ only: {"op": "replace", "path": "/status", "value": {}}`),
			Entry("missing path",
				`{"op": "replace", "value": "other"}`,
				`patch does not contain a "path": {"op": "replace", "value": "other"}`),
			Entry("list of operations",
				`[{"op": "add", "path": "/spec/runStrategy", "value": "Always"}]`,
				`patch is not a valid JSON patch operation: [{"op": "add", "path": "/spec/runStrategy", "value": "Always"}]`),
		)

		DescribeTable("Should accept patches a VirtualMachineRestore accepts", func(rawPatch string) {
			vmClone.Spec.Patches = []string{rawPatch}
			admitter.admitAndExpect(vmClone, true)
		},
			Entry("label key", `{"op": "add", "path": "/metadata/labels/app", "value": "cloned"}`),
			Entry("annotation key", `{"op": "add", "path": "/metadata/annotations/note", "value": "cloned"}`),
			Entry("spec element", `{"op": "add", "path": "/spec/runStrategy", "value": "Always"}`),
		)
	})
})

func createCloneAdmissionReview(vmClone *clone.VirtualMachineClone) *admissionv1.AdmissionReview {
	policyBytes, _ := json.Marshal(vmClone)

	ar := &admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Resource: metav1.GroupVersionResource{
				Group:    clone.VirtualMachineCloneKind.Group,
				Resource: clonebase.ResourceVMClonePlural,
			},
			Object: runtime.RawExtension{
				Raw: policyBytes,
			},
		},
	}

	return ar
}

func (admitter *VirtualMachineCloneAdmitter) admitAndExpect(clone *clone.VirtualMachineClone, expectAllowed bool) {
	ar := createCloneAdmissionReview(clone)
	resp := admitter.Admit(context.Background(), ar)
	Expect(resp.Allowed).To(Equal(expectAllowed))
}

func newValidClone() *clone.VirtualMachineClone {
	vmClone := kubecli.NewMinimalCloneWithNS("testclone", metav1.NamespaceDefault)
	vmClone.Spec.Source = newValidObjReference()
	vmClone.Spec.Target = newValidObjReference()
	vmClone.Spec.Target.Name = "clone-target-vm"

	return vmClone
}

func newValidObjReference() *k8sv1.TypedLocalObjectReference {
	return &k8sv1.TypedLocalObjectReference{
		APIGroup: pointer.P(core.GroupName),
		Kind:     virtualMachineKind,
		Name:     "clone-source-vm",
	}
}

type stubClusterConfigurer struct {
	snapshotEnabled bool
}

func (s stubClusterConfigurer) SnapshotEnabled() bool {
	return s.snapshotEnabled
}
