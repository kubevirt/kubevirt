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
	"github.com/onsi/gomega/gstruct"
	"github.com/onsi/gomega/types"
	admissionv1 "k8s.io/api/admission/v1"
	authv1 "k8s.io/api/authentication/v1"
	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"kubevirt.io/client-go/api"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/virt-api/webhooks"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components"
)

var _ = Describe("Validating VMIUpdate Admitter", func() {
	const kubeVirtNamespace = "kubevirt"

	kv := &v1.KubeVirt{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kubevirt",
			Namespace: "kubevirt",
		},
		Spec: v1.KubeVirtSpec{
			Configuration: v1.KubeVirtConfiguration{
				DeveloperConfiguration: &v1.DeveloperConfiguration{},
			},
		},
		Status: v1.KubeVirtStatus{
			Phase: v1.KubeVirtPhaseDeploying,
		},
	}
	config, _, kvStore := testutils.NewFakeClusterConfigUsingKV(kv)
	vmiUpdateAdmitter := NewVMIUpdateAdmitter(config, webhooks.KubeVirtServiceAccounts(kubeVirtNamespace))

	enableFeatureGate := func(featureGate string) {
		kvConfig := kv.DeepCopy()
		kvConfig.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{featureGate}
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvConfig)
	}
	disableFeatureGates := func() {
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)
	}

	AfterEach(func() {
		disableFeatureGates()
	})

	DescribeTable("ContainerPath feature gate on VMI update", func(previouslyUsed, allowed bool) {
		kvConfig := kv.DeepCopy()
		kvConfig.Spec.Configuration.DeveloperConfiguration.DisabledFeatureGates = []string{featuregate.ContainerPathVolumesGate}
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvConfig)
		oldVMI := newBaseVmi()
		volume := v1.Volume{Name: "containerpath", VolumeSource: v1.VolumeSource{
			ContainerPath: &v1.ContainerPathVolumeSource{Path: "/run/secrets/test"},
		}}
		if previouslyUsed {
			oldVMI.Spec.Volumes = append(oldVMI.Spec.Volumes, volume)
		}
		newVMI := oldVMI.DeepCopy()
		if !previouslyUsed {
			newVMI.Spec.Volumes = append(newVMI.Spec.Volumes, volume)
		}
		newBytes, err := json.Marshal(newVMI)
		Expect(err).ToNot(HaveOccurred())
		oldBytes, err := json.Marshal(oldVMI)
		Expect(err).ToNot(HaveOccurred())
		resp := vmiUpdateAdmitter.Admit(context.Background(), &admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{
			Resource:  webhooks.VirtualMachineInstanceGroupVersionResource,
			Operation: admissionv1.Update,
			Object:    runtime.RawExtension{Raw: newBytes},
			OldObject: runtime.RawExtension{Raw: oldBytes},
		}})
		Expect(resp.Allowed).To(Equal(allowed))
		if !allowed {
			Expect(resp.Result.Details.Causes).To(HaveLen(1))
			Expect(resp.Result.Details.Causes[0].Message).To(ContainSubstring("ContainerPathVolumes feature gate"))
		}
	},
		Entry("allows metadata updates after disabling", true, true),
		Entry("rejects introducing usage when disabled", false, false),
	)

	DescribeTable("should protect actual disks during an external snapshot", func(state string, detach, changeStorage, allowed bool) {
		for _, externalEnabled := range []bool{false, true} {
			kvConfig := kv.DeepCopy()
			kvConfig.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{featuregate.UtilityVolumesGate}
			if externalEnabled {
				kvConfig.Spec.Configuration.DeveloperConfiguration.FeatureGates = append(kvConfig.Spec.Configuration.DeveloperConfiguration.FeatureGates, featuregate.ExternalVMSnapshotGate)
			}
			testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvConfig)
			vmi := libvmi.New(libvmi.WithPersistentVolumeClaim("data", "data-pvc"))
			vmi.Spec.Domain.CPU = &v1.CPU{}
			vmi.Spec.Volumes[0].PersistentVolumeClaim.Hotpluggable = true
			vmi.Status.VolumeStatus = []v1.VolumeStatus{{Name: "data", HotplugVolume: &v1.HotplugVolumeStatus{}}}
			overlayType := v1.SnapshotOverlay
			scratch := []v1.UtilityVolume{{Name: "scratch", Type: &overlayType, PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "scratch"}}}
			switch state {
			case "prepared":
				vmi.Spec.UtilityVolumes = scratch
			case "active":
				vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{{Type: v1.VirtualMachineInstanceOverlaySnapshotActive, Status: k8sv1.ConditionTrue}}
			case "annotation":
				vmi.Annotations = map[string]string{storagetypes.OverlaySnapshotReferenceAnnotation: "copied"}
			}
			updated := vmi.DeepCopy()
			if state == "starting" {
				updated.Spec.UtilityVolumes = scratch
			}
			if detach {
				updated.Spec.UtilityVolumes = nil
			}
			if changeStorage {
				updated.Spec.Volumes = nil
				updated.Spec.Domain.Devices.Disks = nil
			}
			oldJSON, err := json.Marshal(vmi)
			Expect(err).ToNot(HaveOccurred())
			newJSON, err := json.Marshal(updated)
			Expect(err).ToNot(HaveOccurred())
			response := vmiUpdateAdmitter.Admit(context.Background(), &admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{
				UserInfo: authv1.UserInfo{Username: "system:serviceaccount:kubevirt:kubevirt-controller"},
				Resource: webhooks.VirtualMachineInstanceGroupVersionResource, Operation: admissionv1.Update,
				Object: runtime.RawExtension{Raw: newJSON}, OldObject: runtime.RawExtension{Raw: oldJSON},
			}})
			Expect(response.Allowed).To(Equal(allowed), "ExternalVMSnapshot enabled: %t, response: %+v", externalEnabled, response.Result)
		}
	},
		Entry("ordinary hotplug", "ordinary", false, true, true),
		Entry("annotation alone", "annotation", false, true, true),
		Entry("prepared overlays", "prepared", false, true, false),
		Entry("active overlays", "active", false, true, false),
		Entry("preparation and disk removal in one update", "starting", false, true, false),
		Entry("detach and disk removal in one update", "prepared", true, true, false),
		Entry("scratch attachment", "starting", false, false, true),
		Entry("scratch detachment", "prepared", true, false, true),
	)

	DescribeTable("VSOCK hotplug on VMI update", func(vsockEnabled, hotplugEnabled, oldEnabled, newEnabled bool, oldCID, newCID *uint32, allowed bool) {
		kvConfig := kv.DeepCopy()
		if !vsockEnabled {
			kvConfig.Spec.Configuration.DeveloperConfiguration.DisabledFeatureGates = []string{featuregate.VSOCKGate}
		}
		if hotplugEnabled {
			kvConfig.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{featuregate.VSOCKHotplugGate}
		}
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvConfig)
		oldVMI := newBaseVmi()
		oldVMI.Spec.Domain.CPU = &v1.CPU{}
		oldVMI.Spec.Domain.Devices.AutoattachVSOCK = new(oldEnabled)
		oldVMI.Status.VSOCKCID = oldCID
		newVMI := oldVMI.DeepCopy()
		newVMI.Spec.Domain.Devices.AutoattachVSOCK = new(newEnabled)
		newVMI.Status.VSOCKCID = newCID
		if oldEnabled == newEnabled {
			// A socket bump within the same MaxSockets is permitted and keeps
			// the specs different, so Admit reaches the hotplug checks instead
			// of skipping them for an unchanged spec.
			newVMI.Spec.Domain.CPU.Sockets++
		}

		oldBytes, err := json.Marshal(oldVMI)
		Expect(err).ToNot(HaveOccurred())
		newBytes, err := json.Marshal(newVMI)
		Expect(err).ToNot(HaveOccurred())

		resp := vmiUpdateAdmitter.Admit(context.Background(), &admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{
			UserInfo:  authv1.UserInfo{Username: "system:serviceaccount:kubevirt:kubevirt-controller"},
			Resource:  webhooks.VirtualMachineInstanceGroupVersionResource,
			Operation: admissionv1.Update,
			Object:    runtime.RawExtension{Raw: newBytes},
			OldObject: runtime.RawExtension{Raw: oldBytes},
		}})
		Expect(resp.Allowed).To(Equal(allowed), "response: %+v", resp.Result)
	},
		Entry("enables VSOCK with both gates enabled", true, true, false, true, nil, nil, true),
		Entry("rejects enabling VSOCK without VSOCK", false, true, false, true, nil, nil, false),
		Entry("rejects enabling VSOCK without VSOCKHotplug", true, false, false, true, nil, nil, false),
		Entry("rejects enabling VSOCK without either gate", false, false, false, true, nil, nil, false),
		Entry("rejects withdrawing an applied request before CID assignment", true, true, true, false, nil, nil, false),
		Entry("rejects withdrawing an applied request with both gates disabled", false, false, true, false, nil, nil, false),
		Entry("rejects removal after the CID was allocated", true, true, true, false, pointer.P[uint32](42), pointer.P[uint32](42), false),
		Entry("rejects disabling while clearing the CID", true, true, true, false, pointer.P[uint32](42), nil, false),
		Entry("rejects disabling when only the new CID is set", true, true, true, false, nil, pointer.P[uint32](42), false),
		Entry("allows an unchanged pending request without VSOCKHotplug", true, false, true, true, nil, nil, true),
		Entry("allows an unchanged pending request without either gate", false, false, true, true, nil, nil, true),
		Entry("allows an unchanged device without either gate", false, false, true, true, pointer.P[uint32](42), pointer.P[uint32](42), true),
	)

	Context("Node restriction", func() {
		mustMarshal := func(vmi *v1.VirtualMachineInstance) []byte {
			b, err := json.Marshal(vmi)
			Expect(err).To(Not(HaveOccurred()))
			return b
		}

		admissionWithCustomUpdate := func(vmi, updatedVMI *v1.VirtualMachineInstance, handlernode string) *admissionv1.AdmissionReview {
			newVMIBytes := mustMarshal(updatedVMI)
			oldVMIBytes := mustMarshal(vmi)
			return &admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UserInfo: authv1.UserInfo{
						Username: "system:serviceaccount:kubevirt:kubevirt-handler",
						Extra: map[string]authv1.ExtraValue{
							"authentication.kubernetes.io/node-name": {handlernode},
						},
					},
					Resource: webhooks.VirtualMachineInstanceGroupVersionResource,
					Object: runtime.RawExtension{
						Raw: newVMIBytes,
					},
					OldObject: runtime.RawExtension{
						Raw: oldVMIBytes,
					},
					Operation: admissionv1.Update,
				},
			}
		}

		admission := func(vmi *v1.VirtualMachineInstance, handlernode string) *admissionv1.AdmissionReview {
			updatedVMI := vmi.DeepCopy()
			if updatedVMI.Labels == nil {
				updatedVMI.Labels = map[string]string{}
			}
			updatedVMI.Labels["allowed.io"] = "value"
			return admissionWithCustomUpdate(vmi, updatedVMI, handlernode)
		}

		Context("with Node Restriction feature gate enabled", func() {
			BeforeEach(func() { enableFeatureGate(featuregate.NodeRestrictionGate) })

			shouldNotAllowCrossNodeRequest := And(
				WithTransform(func(resp *admissionv1.AdmissionResponse) bool { return resp.Allowed },
					BeFalse(),
				),
				WithTransform(func(resp *admissionv1.AdmissionResponse) []metav1.StatusCause { return resp.Result.Details.Causes },
					ContainElement(
						gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
							"Message": Equal("Node restriction, virt-handler is only allowed to modify VMIs it owns"),
						}),
					),
				),
			)

			shouldBeAllowed := WithTransform(func(resp *admissionv1.AdmissionResponse) bool { return resp.Allowed },
				BeTrue(),
			)

			DescribeTable("and NodeName set", func(handlernode string, matcher types.GomegaMatcher) {
				vmi := api.NewMinimalVMI("testvmi")
				vmi.Status.NodeName = "got"

				resp := vmiUpdateAdmitter.Admit(context.Background(), admission(vmi, handlernode))
				Expect(resp).To(matcher)
			},
				Entry("should deny request if handler is on different node", "diff",
					shouldNotAllowCrossNodeRequest,
				),
				Entry("should allow request if handler is on same node", "got",
					shouldBeAllowed,
				),
			)

			DescribeTable("and TargetNode set", func(handlernode string, matcher types.GomegaMatcher) {
				vmi := api.NewMinimalVMI("testvmi")
				vmi.Status.NodeName = "got"
				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
					TargetNode: "git",
				}

				resp := vmiUpdateAdmitter.Admit(context.Background(), admission(vmi, handlernode))
				Expect(resp).To(matcher)
			},
				Entry("should deny request if handler is on different node", "diff",
					shouldNotAllowCrossNodeRequest,
				),
				Entry("should allow request if handler is on same node", "git",
					shouldBeAllowed,
				),
			)

			DescribeTable("and both NodeName and TargetNode set", func(handlernode string, matcher types.GomegaMatcher) {
				vmi := api.NewMinimalVMI("testvmi")
				vmi.Status.NodeName = "got"
				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
					TargetNode: "target",
				}

				resp := vmiUpdateAdmitter.Admit(context.Background(), admission(vmi, handlernode))
				Expect(resp).To(matcher)
			},
				Entry("should deny request if handler is on different node", "diff",
					shouldNotAllowCrossNodeRequest,
				),
				Entry("should allow request if handler is on source node", "got",
					shouldBeAllowed,
				),

				Entry("should allow request if handler is on target node", "target",
					shouldBeAllowed,
				),
			)

			It("should allow finalize migration", func() {
				vmi := api.NewMinimalVMI("testvmi")
				vmi.Status.NodeName = "got"
				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
					TargetNode: "target",
				}

				updatedVMI := vmi.DeepCopy()
				updatedVMI.Status.NodeName = "target"

				resp := vmiUpdateAdmitter.Admit(context.Background(), admissionWithCustomUpdate(vmi, updatedVMI, "got"))
				Expect(resp.Allowed).To(BeTrue())
			})

			It("should not allow to set targetNode to source handler", func() {
				vmi := api.NewMinimalVMI("testvmi")
				vmi.Status.NodeName = "got"

				updatedVMI := vmi.DeepCopy()
				updatedVMI.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
					TargetNode: "target",
				}
				resp := vmiUpdateAdmitter.Admit(context.Background(), admissionWithCustomUpdate(vmi, updatedVMI, "got"))
				Expect(resp.Allowed).To(BeFalse())
			})
		})

		DescribeTable("with Node Restriction feature gate disabled should allow different handler", func(migrationState *v1.VirtualMachineInstanceMigrationState) {
			kvConfig := kv.DeepCopy()
			kvConfig.Spec.Configuration.DeveloperConfiguration.DisabledFeatureGates = []string{featuregate.NodeRestrictionGate}
			testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvConfig)
			vmi := api.NewMinimalVMI("testvmi")
			vmi.Status.NodeName = "got"
			vmi.Status.MigrationState = migrationState

			resp := vmiUpdateAdmitter.Admit(context.Background(), admission(vmi, "diff"))
			Expect(resp.Allowed).To(BeTrue())
		},
			Entry("when TargetNode is not set", nil),
			Entry("when TargetNode is set", &v1.VirtualMachineInstanceMigrationState{TargetNode: "git"}),
		)

	})

	DescribeTable("should reject documents containing unknown or missing fields for", func(data string, validationResult string, gvr metav1.GroupVersionResource, review func(ctx context.Context, ar *admissionv1.AdmissionReview) *admissionv1.AdmissionResponse) {
		input := map[string]interface{}{}
		json.Unmarshal([]byte(data), &input)

		ar := &admissionv1.AdmissionReview{
			Request: &admissionv1.AdmissionRequest{
				Resource: gvr,
				Object: runtime.RawExtension{
					Raw: []byte(data),
				},
			},
		}
		resp := review(context.Background(), ar)
		Expect(resp.Allowed).To(BeFalse())
		Expect(resp.Result.Message).To(Equal(validationResult))
	},
		Entry("VirtualMachineInstance update",
			`{"very": "unknown", "spec": { "extremely": "unknown" }}`,
			`.very in body is a forbidden property, spec.extremely in body is a forbidden property, spec.domain in body is required`,
			webhooks.VirtualMachineInstanceGroupVersionResource,
			vmiUpdateAdmitter.Admit,
		),
	)

	It("should reject valid VirtualMachineInstance spec on update", func() {
		vmi := api.NewMinimalVMI("testvmi")

		updateVmi := vmi.DeepCopy()
		updateVmi.Spec.Domain.Devices.Disks = append(vmi.Spec.Domain.Devices.Disks, v1.Disk{
			Name: "testdisk",
		})
		updateVmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
			Name: "testdisk",
			VolumeSource: v1.VolumeSource{
				ContainerDisk: testutils.NewFakeContainerDiskSource(),
			},
		})
		newVMIBytes, _ := json.Marshal(&updateVmi)
		oldVMIBytes, _ := json.Marshal(&vmi)

		ar := &admissionv1.AdmissionReview{
			Request: &admissionv1.AdmissionRequest{
				Resource: webhooks.VirtualMachineInstanceGroupVersionResource,
				Object: runtime.RawExtension{
					Raw: newVMIBytes,
				},
				OldObject: runtime.RawExtension{
					Raw: oldVMIBytes,
				},
				Operation: admissionv1.Update,
			},
		}

		resp := vmiUpdateAdmitter.Admit(context.Background(), ar)
		Expect(resp.Allowed).To(BeFalse())
		Expect(resp.Result.Details.Causes).To(HaveLen(1))
		Expect(resp.Result.Details.Causes[0].Message).To(Equal("update of VMI object is restricted"))
	})

	DescribeTable(
		"Should allow VMI upon modification of non kubevirt.io/ labels by non kubevirt user or service account",
		func(originalVmiLabels map[string]string, updateVmiLabels map[string]string) {
			vmi := api.NewMinimalVMI("testvmi")
			updateVmi := vmi.DeepCopy() // Don't need to copy the labels
			vmi.Labels = originalVmiLabels
			updateVmi.Labels = updateVmiLabels
			newVMIBytes, _ := json.Marshal(&updateVmi)
			oldVMIBytes, _ := json.Marshal(&vmi)
			ar := &admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UserInfo: authv1.UserInfo{Username: "system:serviceaccount:someNamespace:someUser"},
					Resource: webhooks.VirtualMachineInstanceGroupVersionResource,
					Object: runtime.RawExtension{
						Raw: newVMIBytes,
					},
					OldObject: runtime.RawExtension{
						Raw: oldVMIBytes,
					},
					Operation: admissionv1.Update,
				},
			}
			resp := vmiUpdateAdmitter.Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeTrue())
		},
		Entry("Update of an existing label",
			map[string]string{"kubevirt.io/l": "someValue", "other-label/l": "value"},
			map[string]string{"kubevirt.io/l": "someValue", "other-label/l": "newValue"},
		),
		Entry("Add a new label when no labels we defined at all",
			nil,
			map[string]string{"l": "someValue"},
		),
		Entry("Delete a label",
			map[string]string{"kubevirt.io/l": "someValue", "l": "anotherValue"},
			map[string]string{"kubevirt.io/l": "someValue"},
		),
		Entry("Delete all labels",
			map[string]string{"l": "someValue", "l2": "anotherValue"},
			nil,
		),
	)

	DescribeTable(
		"Should allow VMI upon modification of kubevirt.io/ labels by kubevirt internal service account",
		func(originalVmiLabels map[string]string, updateVmiLabels map[string]string, serviceAccount string) {
			kvConfig := kv.DeepCopy()
			kvConfig.Spec.Configuration.DeveloperConfiguration.DisabledFeatureGates = []string{featuregate.NodeRestrictionGate}
			testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvConfig)
			vmi := api.NewMinimalVMI("testvmi")
			updateVmi := vmi.DeepCopy() // Don't need to copy the labels
			vmi.Labels = originalVmiLabels
			updateVmi.Labels = updateVmiLabels
			newVMIBytes, _ := json.Marshal(&updateVmi)
			oldVMIBytes, _ := json.Marshal(&vmi)
			ar := &admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UserInfo: authv1.UserInfo{Username: "system:serviceaccount:kubevirt:" + serviceAccount},
					Resource: webhooks.VirtualMachineInstanceGroupVersionResource,
					Object: runtime.RawExtension{
						Raw: newVMIBytes,
					},
					OldObject: runtime.RawExtension{
						Raw: oldVMIBytes,
					},
					Operation: admissionv1.Update,
				},
			}

			resp := vmiUpdateAdmitter.Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeTrue())
		},
		Entry("Update by API",
			map[string]string{v1.NodeNameLabel: "someValue"},
			map[string]string{v1.NodeNameLabel: "someNewValue"},
			components.ApiServiceAccountName,
		),
		Entry("Update by Handler",
			map[string]string{v1.NodeNameLabel: "someValue"},
			map[string]string{v1.NodeNameLabel: "someNewValue"},
			components.HandlerServiceAccountName,
		),
		Entry("Update by Controller",
			map[string]string{v1.NodeNameLabel: "someValue"},
			map[string]string{v1.NodeNameLabel: "someNewValue"},
			components.ControllerServiceAccountName,
		),
	)

	DescribeTable("should let only KubeVirt change the snapshot overlay annotations", func(annotation, oldValue, newValue, username string, allowed bool) {
		vmi := api.NewMinimalVMI("testvmi")
		updateVmi := vmi.DeepCopy()
		if oldValue != "" {
			vmi.Annotations = map[string]string{annotation: oldValue}
		}
		if newValue != "" {
			updateVmi.Annotations = map[string]string{annotation: newValue}
		}
		newVMIBytes, _ := json.Marshal(&updateVmi)
		oldVMIBytes, _ := json.Marshal(&vmi)
		ar := &admissionv1.AdmissionReview{
			Request: &admissionv1.AdmissionRequest{
				UserInfo:  authv1.UserInfo{Username: username},
				Resource:  webhooks.VirtualMachineInstanceGroupVersionResource,
				Object:    runtime.RawExtension{Raw: newVMIBytes},
				OldObject: runtime.RawExtension{Raw: oldVMIBytes},
				Operation: admissionv1.Update,
			},
		}
		resp := vmiUpdateAdmitter.Admit(context.Background(), ar)
		Expect(resp.Allowed).To(Equal(allowed))
	},
		Entry("reference removed by a user", storagetypes.OverlaySnapshotReferenceAnnotation, `{"contentUID":"c","scratchPVCUID":"s"}`, "", "system:serviceaccount:someNamespace:someUser", false),
		Entry("reference changed by a user", storagetypes.OverlaySnapshotReferenceAnnotation, `{"contentUID":"c","scratchPVCUID":"s"}`, `{"contentUID":"c","scratchPVCUID":"t"}`, "system:serviceaccount:someNamespace:someUser", false),
		Entry("reference added by a user", storagetypes.OverlaySnapshotReferenceAnnotation, "", `{"contentUID":"c","scratchPVCUID":"s"}`, "system:serviceaccount:someNamespace:someUser", false),
		Entry("reference removed by the controller", storagetypes.OverlaySnapshotReferenceAnnotation, `{"contentUID":"c","scratchPVCUID":"s"}`, "", "system:serviceaccount:kubevirt:"+components.ControllerServiceAccountName, true),
		Entry("reference kept by a user", storagetypes.OverlaySnapshotReferenceAnnotation, `{"contentUID":"c","scratchPVCUID":"s"}`, `{"contentUID":"c","scratchPVCUID":"s"}`, "system:serviceaccount:someNamespace:someUser", true),
		Entry("pending recovery removed by a user", storagetypes.PendingOverlayRecoveryAnnotation, "snap-scratch-c", "", "system:serviceaccount:someNamespace:someUser", false),
		Entry("pending recovery added by a user", storagetypes.PendingOverlayRecoveryAnnotation, "", "snap-scratch-c", "system:serviceaccount:someNamespace:someUser", false),
		Entry("pending recovery removed by the controller", storagetypes.PendingOverlayRecoveryAnnotation, "snap-scratch-c", "", "system:serviceaccount:kubevirt:"+components.ControllerServiceAccountName, true),
	)

	DescribeTable(
		"Should reject VMI upon modification of kubevirt.io/ reserved labels by non kubevirt user or service account",
		func(originalVmiLabels map[string]string, updateVmiLabels map[string]string) {
			vmi := api.NewMinimalVMI("testvmi")
			updateVmi := vmi.DeepCopy() // Don't need to copy the labels
			vmi.Labels = originalVmiLabels
			updateVmi.Labels = updateVmiLabels
			newVMIBytes, _ := json.Marshal(&updateVmi)
			oldVMIBytes, _ := json.Marshal(&vmi)
			ar := &admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UserInfo: authv1.UserInfo{Username: "system:serviceaccount:someNamespace:someUser"},
					Resource: webhooks.VirtualMachineInstanceGroupVersionResource,
					Object: runtime.RawExtension{
						Raw: newVMIBytes,
					},
					OldObject: runtime.RawExtension{
						Raw: oldVMIBytes,
					},
					Operation: admissionv1.Update,
				},
			}
			resp := vmiUpdateAdmitter.Admit(context.Background(), ar)
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Details.Causes).To(HaveLen(1))
			Expect(resp.Result.Details.Causes[0].Message).To(Equal("modification of the following reserved kubevirt.io/ labels on a VMI object is prohibited"))
		},
		Entry("Update of an existing label",
			map[string]string{v1.CreatedByLabel: "someValue"},
			map[string]string{v1.CreatedByLabel: "someNewValue"},
		),
		Entry("Add kubevirt.io/ label when no labels we defined at all",
			nil,
			map[string]string{v1.CreatedByLabel: "someValue"},
		),
		Entry("Delete kubevirt.io/ label",
			map[string]string{"kubevirt.io/l": "someValue", v1.CreatedByLabel: "anotherValue"},
			map[string]string{"kubevirt.io/l": "someValue"},
		),
		Entry("Delete all kubevirt.io/ labels",
			map[string]string{v1.CreatedByLabel: "someValue", "kubevirt.io/l2": "anotherValue"},
			nil,
		),
	)

	DescribeTable("Admit or deny based on user", func(user string, expected types.GomegaMatcher) {
		vmi := api.NewMinimalVMI("testvmi")
		vmi.Spec.Domain.CPU = &v1.CPU{}
		updateVmi := vmi.DeepCopy()

		// Make a spec change that is allowed only by internal service account
		updateVmi.Spec.Domain.Resources.Requests = make(k8sv1.ResourceList)
		updateVmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = resource.MustParse("128Mi")

		newVMIBytes, _ := json.Marshal(&updateVmi)
		oldVMIBytes, _ := json.Marshal(&vmi)
		ar := &admissionv1.AdmissionReview{
			Request: &admissionv1.AdmissionRequest{
				UserInfo: authv1.UserInfo{Username: user},
				Resource: webhooks.VirtualMachineInstanceGroupVersionResource,
				Object: runtime.RawExtension{
					Raw: newVMIBytes,
				},
				OldObject: runtime.RawExtension{
					Raw: oldVMIBytes,
				},
				Operation: admissionv1.Update,
			},
		}
		resp := vmiUpdateAdmitter.Admit(context.Background(), ar)
		Expect(resp.Allowed).To(expected)
	},
		Entry("Should admit internal sa", "system:serviceaccount:kubevirt:"+components.ApiServiceAccountName, BeTrue()),
		Entry("Should reject regular user", "system:serviceaccount:someNamespace:someUser", BeFalse()),
	)

	DescribeTable("Updates in CPU topology", func(oldCPUTopology, newCPUTopology *v1.CPU, expected types.GomegaMatcher) {
		vmi := api.NewMinimalVMI("testvmi")
		updateVmi := vmi.DeepCopy()
		vmi.Spec.Domain.CPU = oldCPUTopology
		updateVmi.Spec.Domain.CPU = newCPUTopology

		newVMIBytes, _ := json.Marshal(&updateVmi)
		oldVMIBytes, _ := json.Marshal(&vmi)
		ar := &admissionv1.AdmissionReview{
			Request: &admissionv1.AdmissionRequest{
				UserInfo: authv1.UserInfo{Username: "system:serviceaccount:kubevirt:" + components.ControllerServiceAccountName},
				Resource: webhooks.VirtualMachineInstanceGroupVersionResource,
				Object: runtime.RawExtension{
					Raw: newVMIBytes,
				},
				OldObject: runtime.RawExtension{
					Raw: oldVMIBytes,
				},
				Operation: admissionv1.Update,
			},
		}
		resp := vmiUpdateAdmitter.Admit(context.Background(), ar)
		Expect(resp.Allowed).To(expected)
	},
		Entry("deny update of maxSockets",
			&v1.CPU{
				MaxSockets: 16,
			},
			&v1.CPU{
				MaxSockets: 8,
			},
			BeFalse()))

	It("should reject updates to maxGuest", func() {
		vmi := api.NewMinimalVMI("testvmi")
		vmi.Spec.Domain.CPU = &v1.CPU{}
		updateVmi := vmi.DeepCopy()

		maxGuest := resource.MustParse("64Mi")
		vmi.Spec.Domain.Memory = &v1.Memory{
			MaxGuest: &maxGuest,
		}
		updatedMaxGuest := resource.MustParse("128Mi")
		updateVmi.Spec.Domain.Memory = &v1.Memory{
			MaxGuest: &updatedMaxGuest,
		}

		newVMIBytes, _ := json.Marshal(&updateVmi)
		oldVMIBytes, _ := json.Marshal(&vmi)
		ar := &admissionv1.AdmissionReview{
			Request: &admissionv1.AdmissionRequest{
				UserInfo: authv1.UserInfo{Username: "system:serviceaccount:kubevirt:" + components.ControllerServiceAccountName},
				Resource: webhooks.VirtualMachineInstanceGroupVersionResource,
				Object: runtime.RawExtension{
					Raw: newVMIBytes,
				},
				OldObject: runtime.RawExtension{
					Raw: oldVMIBytes,
				},
				Operation: admissionv1.Update,
			},
		}
		resp := vmiUpdateAdmitter.Admit(context.Background(), ar)
		Expect(resp.Allowed).To(BeFalse())
	})

})
