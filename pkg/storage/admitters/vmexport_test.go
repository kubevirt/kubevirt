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

package admitters_test

import (
	"context"
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	exportv1 "kubevirt.io/api/export/v1"
	templateapi "kubevirt.io/virt-template-api/core"

	"kubevirt.io/kubevirt/pkg/storage/admitters"
	"kubevirt.io/kubevirt/pkg/virt-api/webhooks"
)

var _ = Describe("Validating VirtualMachineExport Admitter", func() {
	apiGroup := "v1"
	snapshotApiGroup := "snapshot.kubevirt.io"
	kubevirtApiGroup := "kubevirt.io"
	backupApiGroup := "backup.kubevirt.io"
	templateApiGroup := templateapi.GroupName

	Context("VMExport", func() {
		It("should reject invalid request resource", func() {
			ar := &admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					Resource: webhooks.VirtualMachineGroupVersionResource,
				},
			}

			resp := admitters.NewVMExportAdmitter(stubVMExportConfigChecker{}).Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Message).Should(ContainSubstring("unexpected resource"))
		})

		createBlankPVCObjectRef := func() corev1.TypedLocalObjectReference {
			return corev1.TypedLocalObjectReference{
				APIGroup: &apiGroup,
				Kind:     "PersistentVolumeClaim",
				Name:     "",
			}
		}

		createBlankVMSnapshotObjectRef := func() corev1.TypedLocalObjectReference {
			return corev1.TypedLocalObjectReference{
				APIGroup: &kubevirtApiGroup,
				Kind:     "VirtualMachineSnapshot",
				Name:     "",
			}
		}

		createBlankVMObjectRef := func() corev1.TypedLocalObjectReference {
			return corev1.TypedLocalObjectReference{
				APIGroup: &kubevirtApiGroup,
				Kind:     "VirtualMachine",
				Name:     "",
			}
		}

		createBlankVMBackupObjectRef := func() corev1.TypedLocalObjectReference {
			return corev1.TypedLocalObjectReference{
				APIGroup: &backupApiGroup,
				Kind:     "VirtualMachineBackup",
				Name:     "",
			}
		}

		createBlankVMTemplateObjectRef := func() corev1.TypedLocalObjectReference {
			return corev1.TypedLocalObjectReference{
				APIGroup: &templateApiGroup,
				Kind:     "VirtualMachineTemplate",
				Name:     "",
			}
		}

		DescribeTable("it should reject blank names", func(objectRefFunc func() corev1.TypedLocalObjectReference, errorString string) {
			export := &exportv1.VirtualMachineExport{
				Spec: exportv1.VirtualMachineExportSpec{
					Source: objectRefFunc(),
				},
			}
			ar := createExportAdmissionReview(export)
			resp := admitters.NewVMExportAdmitter(stubVMExportConfigChecker{}).Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Message).Should(ContainSubstring(errorString))
		},
			Entry("persistent volume claim", createBlankPVCObjectRef, "PVC name must not be empty"),
			Entry("virtual machine snapshot", createBlankVMSnapshotObjectRef, "VMSnapshot name must not be empty"),
			Entry("virtual machine", createBlankVMObjectRef, "Virtual Machine name must not be empty"),
			Entry("virtual machine backup", createBlankVMBackupObjectRef, "VirtualMachineBackup name must not be empty"),
		)

		It("should reject blank VMTemplate name when Template gate enabled", func() {
			clusterConfig := stubVMExportConfigChecker{
				ociExportEnabled:              true,
				virtTemplateDeploymentEnabled: true,
			}
			export := &exportv1.VirtualMachineExport{
				Spec: exportv1.VirtualMachineExportSpec{
					Source: createBlankVMTemplateObjectRef(),
				},
			}
			ar := createExportAdmissionReview(export)
			resp := admitters.NewVMExportAdmitter(clusterConfig).Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Message).Should(ContainSubstring("VirtualMachineTemplate name must not be empty"))
		})

		DescribeTable("should reject VMTemplate source when required feature gates are missing", func(clusterConfig stubVMExportConfigChecker) {
			export := &exportv1.VirtualMachineExport{
				Spec: exportv1.VirtualMachineExportSpec{
					Source: createBlankVMTemplateObjectRef(),
				},
			}
			ar := createExportAdmissionReview(export)
			resp := admitters.NewVMExportAdmitter(clusterConfig).Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Message).Should(ContainSubstring("OCIExport feature gate and virt-template deployment"))
		},
			Entry("no feature gates", stubVMExportConfigChecker{}),
			Entry("only OCIExport", stubVMExportConfigChecker{ociExportEnabled: true}),
			Entry("only Template", stubVMExportConfigChecker{virtTemplateDeploymentEnabled: true}),
		)

		It("should accept valid VMTemplate source when both gates enabled", func() {
			clusterConfig := stubVMExportConfigChecker{
				ociExportEnabled:              true,
				virtTemplateDeploymentEnabled: true,
			}
			export := &exportv1.VirtualMachineExport{
				Spec: exportv1.VirtualMachineExportSpec{
					Source: corev1.TypedLocalObjectReference{
						APIGroup: &templateApiGroup,
						Kind:     "VirtualMachineTemplate",
						Name:     "test-template",
					},
				},
			}
			ar := createExportAdmissionReview(export)
			resp := admitters.NewVMExportAdmitter(clusterConfig).Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeTrue())
		})

		It("should reject unknown kind", func() {
			export := &exportv1.VirtualMachineExport{
				Spec: exportv1.VirtualMachineExportSpec{
					Source: corev1.TypedLocalObjectReference{
						APIGroup: &apiGroup,
						Kind:     "unknown",
						Name:     "test",
					},
				},
			}

			ar := createExportAdmissionReview(export)
			resp := admitters.NewVMExportAdmitter(stubVMExportConfigChecker{}).Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Details.Causes).To(HaveLen(1))
			Expect(resp.Result.Details.Causes[0].Field).To(Equal("spec.source.kind"))
		})

		It("should reject spec update", func() {
			export := &exportv1.VirtualMachineExport{
				Spec: exportv1.VirtualMachineExportSpec{
					Source: corev1.TypedLocalObjectReference{
						APIGroup: &apiGroup,
						Kind:     "PersistentVolumeClaim",
						Name:     "test",
					},
				},
			}

			oldExport := &exportv1.VirtualMachineExport{
				Spec: exportv1.VirtualMachineExportSpec{
					Source: corev1.TypedLocalObjectReference{
						APIGroup: &apiGroup,
						Kind:     "PersistentVolumeClaim",
						Name:     "baz",
					},
				},
			}

			ar := createExportUpdateAdmissionReview(oldExport, export)
			resp := admitters.NewVMExportAdmitter(stubVMExportConfigChecker{}).Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Details.Causes).To(HaveLen(1))
			Expect(resp.Result.Details.Causes[0].Field).To(Equal("spec"))
		})

		It("should allow metadata update", func() {
			oldExport := &exportv1.VirtualMachineExport{
				Spec: exportv1.VirtualMachineExportSpec{
					Source: corev1.TypedLocalObjectReference{
						APIGroup: &apiGroup,
						Kind:     "PersistentVolumeClaim",
						Name:     "test",
					},
				},
			}

			export := &exportv1.VirtualMachineExport{
				ObjectMeta: metav1.ObjectMeta{
					Finalizers: []string{"finalizer"},
				},
				Spec: exportv1.VirtualMachineExportSpec{
					Source: corev1.TypedLocalObjectReference{
						APIGroup: &apiGroup,
						Kind:     "PersistentVolumeClaim",
						Name:     "test",
					},
				},
			}

			ar := createExportUpdateAdmissionReview(oldExport, export)
			resp := admitters.NewVMExportAdmitter(stubVMExportConfigChecker{}).Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeTrue())
		})

		DescribeTable("it should allow", func(apiGroup, kind string) {
			export := &exportv1.VirtualMachineExport{
				Spec: exportv1.VirtualMachineExportSpec{
					Source: corev1.TypedLocalObjectReference{
						APIGroup: &apiGroup,
						Kind:     kind,
						Name:     "test",
					},
				},
			}

			ar := createExportAdmissionReview(export)
			resp := admitters.NewVMExportAdmitter(stubVMExportConfigChecker{}).Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeTrue(), "should allow APIGroup: %s, Kind: %s", apiGroup, kind)
		},
			Entry("persistent volume claim blank", "", "PersistentVolumeClaim"),
			Entry("virtual machine snapshot", snapshotApiGroup, "VirtualMachineSnapshot"),
			Entry("virtual machine", kubevirtApiGroup, "VirtualMachine"),
		)

		DescribeTable("it should reject invalid apigroups", func(apiGroup, kind string) {
			export := &exportv1.VirtualMachineExport{
				Spec: exportv1.VirtualMachineExportSpec{
					Source: corev1.TypedLocalObjectReference{
						APIGroup: &apiGroup,
						Kind:     kind,
						Name:     "test",
					},
				},
			}

			ar := createExportAdmissionReview(export)
			resp := admitters.NewVMExportAdmitter(stubVMExportConfigChecker{}).Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeFalse(), "should reject APIGroup: %s, Kind: %s", apiGroup, kind)
		},
			Entry("persistent volume claim", "invalid", "PersistentVolumeClaim"),
			Entry("virtual machine snapshot", "invalid", "VirtualMachineSnapshot"),
			Entry("virtual machine", "invalid", "VirtualMachine"),
			Entry("virtual machine backup", "invalid", "VirtualMachineBackup"),
		)

		It("should reject invalid VMTemplate apigroup", func() {
			clusterConfig := stubVMExportConfigChecker{
				ociExportEnabled:              true,
				virtTemplateDeploymentEnabled: true,
			}
			invalidGroup := "invalid"
			export := &exportv1.VirtualMachineExport{
				Spec: exportv1.VirtualMachineExportSpec{
					Source: corev1.TypedLocalObjectReference{
						APIGroup: &invalidGroup,
						Kind:     "VirtualMachineTemplate",
						Name:     "test",
					},
				},
			}
			ar := createExportAdmissionReview(export)
			resp := admitters.NewVMExportAdmitter(clusterConfig).Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeFalse())
		})
	})
})

func createExportAdmissionReview(export *exportv1.VirtualMachineExport) *admissionv1.AdmissionReview {
    export.APIVersion = "export.kubevirt.io/v1"
    export.Kind = "VirtualMachineExport"

    bytes, _ := json.Marshal(export)

    ar := &admissionv1.AdmissionReview{
        Request: &admissionv1.AdmissionRequest{
            Operation: admissionv1.Create,
            Namespace: "foo",
            Resource: metav1.GroupVersionResource{
                Group:    "export.kubevirt.io",
                Resource: "virtualmachineexports",
            },
            Object: runtime.RawExtension{
                Raw: bytes,
            },
        },
    }

    return ar
}

func createExportUpdateAdmissionReview(old, current *exportv1.VirtualMachineExport) *admissionv1.AdmissionReview {
	old.APIVersion = "export.kubevirt.io/v1"
	old.Kind = "VirtualMachineExport"

	current.APIVersion = "export.kubevirt.io/v1"
	current.Kind = "VirtualMachineExport"
	oldBytes, _ := json.Marshal(old)
	currentBytes, _ := json.Marshal(current)

	ar := &admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			Namespace: "foo",
			Resource: metav1.GroupVersionResource{
				Group:    "export.kubevirt.io",
				Resource: "virtualmachineexports",
			},
			Object: runtime.RawExtension{
				Raw: currentBytes,
			},
			OldObject: runtime.RawExtension{
				Raw: oldBytes,
			},
		},
	}

	return ar
}

type stubVMExportConfigChecker struct {
	ociExportEnabled              bool
	virtTemplateDeploymentEnabled bool
}

func (s stubVMExportConfigChecker) OCIExportEnabled() bool { return s.ociExportEnabled }
func (s stubVMExportConfigChecker) VirtTemplateDeploymentEnabled() bool {
	return s.virtTemplateDeploymentEnabled
}
