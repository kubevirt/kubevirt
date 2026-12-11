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

package vmi

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	gomegaTypes "github.com/onsi/gomega/types"
	"go.uber.org/mock/gomock"

	"kubevirt.io/kubevirt/tests/framework/matcher"

	k8sv1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfield "k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	virtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/api"
	"kubevirt.io/client-go/kubecli"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	backendstorage "kubevirt.io/kubevirt/pkg/storage/backend-storage"
	"kubevirt.io/kubevirt/pkg/storage/velero"

	"kubevirt.io/kubevirt/pkg/libvmi"

	kvcontroller "kubevirt.io/kubevirt/pkg/controller"
	controllertesting "kubevirt.io/kubevirt/pkg/controller/testing"
	"kubevirt.io/kubevirt/pkg/dra"
	"kubevirt.io/kubevirt/pkg/storage/cbt"
	storageannotations "kubevirt.io/kubevirt/pkg/storage/pod/annotations"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/testutils"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	"kubevirt.io/kubevirt/pkg/virt-controller/services"
	"kubevirt.io/kubevirt/pkg/virt-controller/watch/common"
	watchtesting "kubevirt.io/kubevirt/pkg/virt-controller/watch/testing"

	"kubevirt.io/kubevirt/pkg/virt-controller/watch/descheduler"
	"kubevirt.io/kubevirt/pkg/virt-controller/watch/topology"
)

var _ = Describe("VirtualMachineInstance watcher", func() {
	var config *virtconfig.ClusterConfig

	var controller *Controller
	var recorder *record.FakeRecorder
	var mockQueue *testutils.MockWorkQueue[string]
	var virtClientset *kubevirtfake.Clientset
	var kubeClient *fake.Clientset
	// We pass the store to backend storage and we don't have direct access
	var storageClassStore, storageProfileStore cache.Store
	var kvStore cache.Store

	expectMatchingPodCreation := func(vmi *virtv1.VirtualMachineInstance, matchers ...gomegaTypes.GomegaMatcher) {
		pods, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{LabelSelector: fmt.Sprintf("%s=%s", virtv1.CreatedByLabel, string(vmi.UID))})
		Expect(err).ToNot(HaveOccurred())
		Expect(pods.Items).To(HaveLen(1))
		Expect(pods.Items[0].Labels[virtv1.CreatedByLabel]).To(Equal(string(vmi.UID)))
		if len(matchers) > 0 {
			Expect(&pods.Items[0]).To(SatisfyAny(matchers...))
		}
	}

	expectPodDoesNotExist := func(namespace, name string) {
		_, err := kubeClient.CoreV1().Pods(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))
	}

	expectPodExists := func(namespace, name string) {
		pod, err := kubeClient.CoreV1().Pods(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(pod).ToNot(BeNil())
	}

	expectPodAnnotations := func(pod *k8sv1.Pod, matchers ...gomegaTypes.GomegaMatcher) {
		retrievedPod, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(retrievedPod.Annotations).To(SatisfyAll(matchers...))
	}

	ignorePodUpdates := func() {
		kubeClient.Fake.PrependReactor("update", "pods", func(action testing.Action) (handled bool, obj k8sruntime.Object, err error) {
			update, _ := action.(testing.UpdateAction)
			return true, update.GetObject(), nil
		})
	}

	expectVMIBeInPhase := func(namespace, name string, phase virtv1.VirtualMachineInstancePhase) {
		updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVmi.Status.Phase).To(BeEquivalentTo(phase))
	}

	expectVMIWithMatcherConditions := func(namespace, name string, matchers ...gomegaTypes.GomegaMatcher) {
		updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVmi.Status.Conditions).To(SatisfyAll(matchers...))
	}

	expectVMIDataVolumeReadyCondition := func(namespace, name string, expectedStatus k8sv1.ConditionStatus) {
		expectVMIWithMatcherConditions(namespace, name,
			ContainElement(
				MatchFields(IgnoreExtras, Fields{
					"Type":   BeEquivalentTo(virtv1.VirtualMachineInstanceDataVolumesReady),
					"Status": BeEquivalentTo(expectedStatus)},
				),
			),
		)
	}

	expectVMITimestamp := func(namespace, name string, matchers ...gomegaTypes.GomegaMatcher) {
		updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVmi.Status.PhaseTransitionTimestamps).To(SatisfyAll(matchers...))
	}

	expectVirtualMachinePendingState := func(namespace, name string) {
		expectVMIBeInPhase(namespace, name, virtv1.Pending)
		expectVMIWithMatcherConditions(namespace, name, ContainElement(MatchFields(IgnoreExtras,
			Fields{"Type": Equal(virtv1.VirtualMachineInstanceReady)})))
	}

	expectVMISchedulingState := func(vmi *virtv1.VirtualMachineInstance) {
		expectVMIBeInPhase(vmi.Namespace, vmi.Name, virtv1.Scheduling)
		expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
			Fields{"Type": Equal(virtv1.VirtualMachineInstanceReady)})))
		expectVMITimestamp(vmi.Namespace, vmi.Name, Not(BeEmpty()), Not(HaveLen(len(vmi.Status.PhaseTransitionTimestamps))))
	}

	expectVMIScheduledState := func(vmi *virtv1.VirtualMachineInstance) {
		expectVMIBeInPhase(vmi.Namespace, vmi.Name, virtv1.Scheduled)
		expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
			Fields{"Type": Equal(virtv1.VirtualMachineInstanceReady)})))
		expectVMITimestamp(vmi.Namespace, vmi.Name, Not(BeEmpty()), Not(HaveLen(len(vmi.Status.PhaseTransitionTimestamps))))
	}

	expectVMIFailedState := func(vmi *virtv1.VirtualMachineInstance) {
		expectVMIBeInPhase(vmi.Namespace, vmi.Name, virtv1.Failed)
		expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
			Fields{"Type": Equal(virtv1.VirtualMachineInstanceReady)})))
		expectVMITimestamp(vmi.Namespace, vmi.Name, Not(BeEmpty()), Not(HaveLen(len(vmi.Status.PhaseTransitionTimestamps))))
	}

	expectHotplugPod := func() {
		pods, err := kubeClient.CoreV1().Pods(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(pods.Items).To(
			ContainElement(
				WithTransform(func(pod k8sv1.Pod) string {
					return pod.GenerateName
				}, Equal("hp-volume-")),
			),
		)
	}

	// Needs to be set in BeforeEach in order to not expose storageClass/Profile informer/store
	sanityExecute := func() {}

	BeforeEach(func() {
		virtClient := kubecli.NewMockKubevirtClient(gomock.NewController(GinkgoT()))
		virtClientset = kubevirtfake.NewSimpleClientset()

		vmiInformer, _ := testutils.NewFakeInformerWithIndexersFor(&virtv1.VirtualMachineInstance{}, kvcontroller.GetVMIInformerIndexers())

		vmInformer, _ := testutils.NewFakeInformerWithIndexersFor(&virtv1.VirtualMachine{}, kvcontroller.GetVirtualMachineInformerIndexers())
		podInformer, _ := testutils.NewFakeInformerFor(&k8sv1.Pod{})
		dataVolumeInformer, _ := testutils.NewFakeInformerFor(&cdiv1.DataVolume{})
		storageProfileInformer, _ := testutils.NewFakeInformerFor(&cdiv1.StorageProfile{})
		storageProfileStore = storageProfileInformer.GetStore()
		recorder = record.NewFakeRecorder(100)
		recorder.IncludeObject = true

		kubevirtFakeConfig := &virtv1.KubeVirtConfiguration{
			DeveloperConfiguration: &virtv1.DeveloperConfiguration{
				MinimumClusterTSCFrequency: new(int64(12345)),
			},
		}

		config, _, kvStore = testutils.NewFakeClusterConfigUsingKVConfig(kubevirtFakeConfig)
		pvcInformer, _ := testutils.NewFakeInformerFor(&k8sv1.PersistentVolumeClaim{})
		migrationInformer, _ := testutils.NewFakeInformerWithIndexersFor(&virtv1.VirtualMachineInstanceMigration{}, kvcontroller.GetVirtualMachineInstanceMigrationInformerIndexers())
		storageClassInformer, _ := testutils.NewFakeInformerFor(&storagev1.StorageClass{})
		storageClassStore = storageClassInformer.GetStore()
		cdiInformer, _ := testutils.NewFakeInformerFor(&cdiv1.CDIConfig{})
		cdiConfigInformer, _ := testutils.NewFakeInformerFor(&cdiv1.CDIConfig{})
		kubeVirtInformer, _ := testutils.NewFakeInformerFor(&virtv1.KubeVirt{})
		rqInformer, _ := testutils.NewFakeInformerFor(&k8sv1.ResourceQuota{})
		nsInformer, _ := testutils.NewFakeInformerFor(&k8sv1.Namespace{})
		var qemuGid int64 = 107

		mockQueue = testutils.NewMockWorkQueue(testutils.NewFrozenClockRateLimitingQueue("virt-controller-vmi"))
		controller, _ = NewController(ControllerConfig{
			Queue:         mockQueue,
			Client:        virtClient,
			Recorder:      recorder,
			ClusterConfig: config,
			TemplateService: services.NewTemplateService(
				"a", 240, "b", "c", "d", "e", "f", pvcInformer.GetStore(), virtClient, config, qemuGid, "g",
				rqInformer.GetStore(), nsInformer.GetStore(),
			),
			Informers: Informers{
				VMI:            vmiInformer,
				VM:             vmInformer,
				Pod:            podInformer,
				PVC:            pvcInformer,
				Migration:      migrationInformer,
				StorageClass:   storageClassInformer,
				DataVolume:     dataVolumeInformer,
				StorageProfile: storageProfileInformer,
				CDI:            cdiInformer,
				CDIConfig:      cdiConfigInformer,
				KubeVirt:       kubeVirtInformer,
			},
			Network: NetworkDependencies{
				AnnotationsGenerator: stubNetworkAnnotationsGenerator{},
				StatusUpdater:        stubNetStatusUpdater{},
				SpecValidator:        validateNetVMISpecStub(),
				MigrationEvaluator:   stubMigrationEvaluator{result: k8sv1.ConditionUnknown},
			},
			StorageAnnotationsGenerator:       stubStorageAnnotationsGenerator{},
			TopologyHinter:                    topology.NewTopologyHinter(&cache.FakeCustomStore{}, &cache.FakeCustomStore{}, config),
			VsockAllocator:                    &fakeAllocator{},
			AdditionalLauncherAnnotationsSync: []string{},
			AdditionalLauncherLabelsSync:      []string{},
		})

		sanityExecute = func() {
			controllertesting.SanityExecute(controller, []cache.Store{
				controller.vmiIndexer, controller.vmStore, controller.podIndexer, controller.pvcIndexer,
				controller.dataVolumeIndexer, controller.cdiStore, controller.cdiConfigStore,
				storageProfileInformer.GetStore(),
				storageClassStore,
			}, Default)
		}

		// Set up mock client
		virtClient.EXPECT().VirtualMachineInstance(k8sv1.NamespaceDefault).Return(
			virtClientset.KubevirtV1().VirtualMachineInstances(k8sv1.NamespaceDefault),
		).AnyTimes()
		kubeClient = fake.NewSimpleClientset()
		virtClient.EXPECT().CoreV1().Return(kubeClient.CoreV1()).AnyTimes()
		virtClient.EXPECT().ResourceV1().Return(kubeClient.ResourceV1()).AnyTimes()
	})

	AfterEach(func() {
		// Ensure that we add checks for expected events to every test
		Expect(recorder.Events).To(BeEmpty())
	})

	addVirtualMachine := func(vmi *virtv1.VirtualMachineInstance) {
		controller.vmiIndexer.Add(vmi)
		key, err := kvcontroller.KeyFunc(vmi)
		Expect(err).To(Not(HaveOccurred()))
		mockQueue.Add(key)
		_, err = virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
	}

	addPod := func(pod *k8sv1.Pod) {
		Expect(controller.podIndexer.Add(pod)).To(Succeed())
		_, err := kubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
	}

	addDataVolumePVC := func(dvPVC *k8sv1.PersistentVolumeClaim) {
		Expect(controller.pvcIndexer.Add(dvPVC)).To(Succeed())
		_, err := kubeClient.CoreV1().PersistentVolumeClaims(dvPVC.Namespace).Create(context.Background(), dvPVC, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
	}

	addDataVolume := func(dv *cdiv1.DataVolume) {
		Expect(controller.dataVolumeIndexer.Add(dv)).To(Succeed())
	}

	Describe("recovering a VMI from pod owner annotations", func() {
		It("should recover the VMI when the annotated owner identity matches", func() {
			vmi := newPendingVirtualMachine("testvmi")
			Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

			pod := &k8sv1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "attachment-pod",
					Namespace: vmi.Namespace,
					Annotations: map[string]string{
						virtv1.OwnerVMINameAnnotation: vmi.Name,
						virtv1.OwnerVMIUIDAnnotation:  string(vmi.UID),
					},
				},
			}

			Expect(controller.recoverVMIFromPodAnnotations(pod)).To(Equal(vmi))
		})

		It("should not recover the VMI when the annotated owner UID does not match", func() {
			vmi := newPendingVirtualMachine("testvmi")
			Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

			pod := &k8sv1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "attachment-pod",
					Namespace: vmi.Namespace,
					Annotations: map[string]string{
						virtv1.OwnerVMINameAnnotation: vmi.Name,
						virtv1.OwnerVMIUIDAnnotation:  "other-uid",
					},
				},
			}

			Expect(controller.recoverVMIFromPodAnnotations(pod)).To(BeNil())
		})

		It("should observe an attachment pod deletion when the virt-launcher pod is gone from the cache", func() {
			vmi := newPendingVirtualMachine("testvmi")
			Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())
			vmiKey := kvcontroller.VirtualMachineInstanceKey(vmi)

			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			attachmentPod := newPodForVirtlauncher(virtlauncherPod, "attachment-pod", "attachment-uid", k8sv1.PodRunning)
			attachmentPod.Annotations = map[string]string{
				virtv1.OwnerVMINameAnnotation: vmi.Name,
				virtv1.OwnerVMIUIDAnnotation:  string(vmi.UID),
			}

			controller.podExpectations.ExpectDeletions(vmiKey, []string{kvcontroller.PodKey(attachmentPod)})
			Expect(controller.podExpectations.SatisfiedExpectations(vmiKey)).To(BeFalse())

			controller.onPodDelete(attachmentPod)

			Expect(controller.podExpectations.SatisfiedExpectations(vmiKey)).To(BeTrue())
			Expect(mockQueue.Len()).To(Equal(1))
			key, shutdown := mockQueue.Get()
			Expect(shutdown).To(BeFalse())
			Expect(key).To(Equal(vmiKey))
			mockQueue.Done(key)
		})
	})

	Context("CPU DRA", func() {
		dvVolumeSource := virtv1.VolumeSource{
			DataVolume: &virtv1.DataVolumeSource{
				Name: "test1",
			},
		}

		enableCPUDRAGate := func() {
			kvCR := testutils.GetFakeKubeVirtClusterConfig(kvStore)
			kvCR.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{featuregate.CPUsWithDRAGate}
			testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvCR)
		}

		newDedicatedCPUVMI := func() *virtv1.VirtualMachineInstance {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Spec.Domain.CPU = &virtv1.CPU{Cores: 2, DedicatedCPUPlacement: true}
			return vmi
		}

		getCPUResourceClaim := func(vmi *virtv1.VirtualMachineInstance) error {
			_, err := kubeClient.ResourceV1().ResourceClaims(vmi.Namespace).Get(
				context.Background(), dra.CPUResourceClaimName(vmi.Name), metav1.GetOptions{})
			return err
		}

		It("should create the CPU ResourceClaim for the pod that runs the VM", func() {
			enableCPUDRAGate()

			vmi := newDedicatedCPUVMI()
			addVirtualMachine(vmi)

			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			Expect(getCPUResourceClaim(vmi)).To(Succeed())
			expectMatchingPodCreation(vmi, WithTransform(
				func(pod *k8sv1.Pod) []k8sv1.PodResourceClaim { return pod.Spec.ResourceClaims },
				ContainElement(k8sv1.PodResourceClaim{
					Name:              dra.CPUClaimRefName,
					ResourceClaimName: new(dra.CPUResourceClaimName(vmi.Name)),
				})))
		})

		It("should create the CPU ResourceClaim for a WaitForFirstConsumer temporary pod", func() {
			enableCPUDRAGate()

			vmi := newDedicatedCPUVMI()
			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: dvVolumeSource,
			})

			dataVolume := newDv(vmi.Namespace, "test1", cdiv1.WaitForFirstConsumer)
			dvPVC := newPvcWithOwner(vmi.Namespace, "test1", dataVolume.Name, new(true))
			dvPVC.Status.Phase = k8sv1.ClaimPending

			addDataVolumePVC(dvPVC)
			addVirtualMachine(vmi)
			addDataVolume(dataVolume)

			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			Expect(getCPUResourceClaim(vmi)).To(Succeed())
			expectMatchingPodCreation(vmi, SatisfyAll(
				WithTransform(
					func(pod *k8sv1.Pod) []k8sv1.PodResourceClaim { return pod.Spec.ResourceClaims },
					ContainElement(k8sv1.PodResourceClaim{
						Name:              dra.CPUClaimRefName,
						ResourceClaimName: new(dra.CPUResourceClaimName(vmi.Name)),
					})),
				WithTransform(
					func(pod *k8sv1.Pod) map[string]string { return pod.Spec.NodeSelector },
					Not(HaveKey(virtv1.CPUManager)),
				),
			))
		})

		It("should not create the CPU ResourceClaim while the CPU DRA gate is off", func() {
			vmi := newDedicatedCPUVMI()
			addVirtualMachine(vmi)

			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			Expect(getCPUResourceClaim(vmi)).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))
		})
	})

	Context("On valid VirtualMachineInstance given with DataVolume source", func() {

		dvVolumeSource := virtv1.VolumeSource{
			DataVolume: &virtv1.DataVolumeSource{
				Name: "test1",
			},
		}
		It("should create a corresponding Pod on VMI creation when DataVolume is ready", func() {
			vmi := newPendingVirtualMachine("testvmi")

			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: dvVolumeSource,
			})

			dvPVC := newPvc(vmi.Namespace, "test1")
			dataVolume := newDv(vmi.Namespace, "test1", cdiv1.Succeeded)

			addVirtualMachine(vmi)
			addDataVolumePVC(dvPVC)
			addDataVolume(dataVolume)

			sanityExecute()
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			expectMatchingPodCreation(vmi)
			expectVMIDataVolumeReadyCondition(vmi.Namespace, vmi.Name, k8sv1.ConditionTrue)
		})

		It("should create a doppleganger Pod on VMI creation when DataVolume is in WaitForFirstConsumer state", func() {
			vmi := newPendingVirtualMachine("testvmi")

			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: dvVolumeSource,
			})

			dataVolume := newDv(vmi.Namespace, "test1", cdiv1.WaitForFirstConsumer)

			dvPVC := newPvcWithOwner(vmi.Namespace, "test1", dataVolume.Name, new(true))
			dvPVC.Status.Phase = k8sv1.ClaimPending
			addDataVolumePVC(dvPVC)
			addVirtualMachine(vmi)
			addDataVolume(dataVolume)

			IsPodWithoutVmPayload := WithTransform(
				func(pod *k8sv1.Pod) string {
					for _, c := range pod.Spec.Containers {
						if c.Name == "compute" {
							return strings.Join(append(c.Command, c.Args...), " ")
						}
					}

					return ""
				},
				Equal("/bin/bash -c echo bound PVCs"),
			)

			sanityExecute()
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)

			expectMatchingPodCreation(vmi, IsPodWithoutVmPayload)
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name,
				ContainElements(
					MatchFields(IgnoreExtras, Fields{"Type": BeEquivalentTo(virtv1.VirtualMachineInstanceProvisioning)}),
					MatchFields(IgnoreExtras, Fields{"Type": BeEquivalentTo(virtv1.VirtualMachineInstanceDataVolumesReady), "Status": BeEquivalentTo(k8sv1.ConditionFalse)}),
				),
			)
		})

		It("should not delete a doppleganger Pod on VMI creation when DataVolume is in WaitForFirstConsumer state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Annotations[virtv1.EphemeralProvisioningObject] = "true"

			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: dvVolumeSource,
			})

			pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
				Name: "test1",
			})

			dataVolume := newDv(vmi.Namespace, "test1", cdiv1.WaitForFirstConsumer)

			dvPVC := newPvcWithOwner(vmi.Namespace, "test1", dataVolume.Name, new(true))
			dvPVC.Status.Phase = k8sv1.ClaimPending

			addDataVolumePVC(dvPVC)
			addActivePods(vmi, pod.UID, "")
			addVirtualMachine(vmi)
			addPod(pod)
			addDataVolume(dataVolume)
			sanityExecute()
			expectVMIBeInPhase(vmi.Namespace, vmi.Name, virtv1.Pending)
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(virtv1.VirtualMachineInstanceCondition{
				Type:   virtv1.VirtualMachineInstanceProvisioning,
				Status: k8sv1.ConditionTrue,
			}))
		})

		It("should delete a doppleganger Pod on VMI creation when DataVolume is no longer in WaitForFirstConsumer state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Annotations[virtv1.EphemeralProvisioningObject] = "true"

			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: dvVolumeSource,
			})
			pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
				Name: "test1",
			})

			dataVolume := newDv(vmi.Namespace, "test1", cdiv1.Succeeded)
			dvPVC := newPvcWithOwner(vmi.Namespace, "test1", dataVolume.Name, new(true))
			addDataVolumePVC(dvPVC)
			addVirtualMachine(vmi)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")
			addDataVolume(dataVolume)

			sanityExecute()
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
			expectVMIDataVolumeReadyCondition(vmi.Namespace, vmi.Name, k8sv1.ConditionTrue)
			expectPodDoesNotExist(pod.Namespace, pod.Name)
		})

		It("should only get WFFC pods that are associated with current VMI", func() {
			vmi := newPendingVirtualMachine("testvmi")
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Annotations[virtv1.EphemeralProvisioningObject] = "true"
			Expect(controller.podIndexer.Add(pod)).To(Succeed())

			// Non owned pod that shouldn't be found by waitForFirstConsumerTemporaryPods
			nonOwnedPod := &k8sv1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "unowned-test-pod",
					Namespace: vmi.Namespace,
					Annotations: map[string]string{
						virtv1.EphemeralProvisioningObject: "true",
					},
				},
				Status: k8sv1.PodStatus{
					Phase: k8sv1.PodRunning,
				},
			}
			Expect(controller.podIndexer.Add(nonOwnedPod)).To(Succeed())

			res, err := controller.waitForFirstConsumerTemporaryPods(vmi, pod)
			Expect(err).ToNot(HaveOccurred())
			Expect(res).To(HaveLen(1))
		})

		DescribeTable("VMI should handle doppleganger Pod status while DV is in WaitForFirstConsumer phase",
			func(phase k8sv1.PodPhase, conditions []k8sv1.PodCondition, expectedPhase virtv1.VirtualMachineInstancePhase) {
				vmi := newPendingVirtualMachine("testvmi")
				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				pod.Annotations[virtv1.EphemeralProvisioningObject] = "true"
				pod.Status.Phase = phase
				pod.Status.Conditions = conditions

				vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
					Name:         "test1",
					VolumeSource: dvVolumeSource,
				})

				pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
					Name: "test1",
				})

				dataVolume := newDv(vmi.Namespace, "test1", cdiv1.WaitForFirstConsumer)
				dvPVC := newPvcWithOwner(vmi.Namespace, "test1", dataVolume.Name, new(true))
				dvPVC.Status.Phase = k8sv1.ClaimBound
				Expect(controller.pvcIndexer.Add(dvPVC)).To(Succeed())

				addVirtualMachine(vmi)
				addPod(pod)
				addDataVolumePVC(dvPVC)
				addActivePods(vmi, pod.UID, "")
				addDataVolume(dataVolume)

				sanityExecute()
				expectVMIBeInPhase(vmi.Namespace, vmi.Name, expectedPhase)
			},
			Entry("fail if pod in failed state", k8sv1.PodFailed, nil, virtv1.Failed),
			Entry("do nothing if pod succeed", k8sv1.PodSucceeded, nil, virtv1.Pending),
			//The PodReasonUnschedulable is a transient condition. It can clear up if more resources are added to the cluster
			Entry("do nothing if pod Pending Unschedulable",
				k8sv1.PodPending,
				[]k8sv1.PodCondition{{
					Type:   k8sv1.PodScheduled,
					Status: k8sv1.ConditionFalse,
					Reason: k8sv1.PodReasonUnschedulable}}, virtv1.Pending),
		)

		It("should not create a corresponding Pod on VMI creation when DataVolume is pending", func() {
			vmi := newPendingVirtualMachine("testvmi")

			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: dvVolumeSource,
			})

			dataVolume := newDv(vmi.Namespace, "test1", cdiv1.Pending)
			dvPVC := newPvcWithOwner(vmi.Namespace, "test1", dataVolume.Name, new(true))
			dvPVC.Status.Phase = k8sv1.ClaimPending

			addVirtualMachine(vmi)
			addDataVolumePVC(dvPVC)
			addDataVolume(dataVolume)
			sanityExecute()
			expectVMIDataVolumeReadyCondition(vmi.Namespace, vmi.Name, k8sv1.ConditionFalse)
		})

		When("backend storage is pending", func() {
			var vmi *virtv1.VirtualMachineInstance

			BeforeEach(func() {
				vmi = newPendingVirtualMachine("testvmi")
				vmi.Spec.Domain.Firmware = &virtv1.Firmware{
					Bootloader: &virtv1.Bootloader{
						EFI: &virtv1.EFI{
							Persistent: new(true),
						},
					},
				}
				addVirtualMachine(vmi)
			})

			DescribeTable("should not create a corresponding Pod on VMI creation with a storage class in Immediate mode", func(mode *storagev1.VolumeBindingMode) {
				sc := &storagev1.StorageClass{
					ObjectMeta: metav1.ObjectMeta{
						Name: "testsc123",
					},
					VolumeBindingMode: mode,
				}
				Expect(storageClassStore.Add(sc)).To(Succeed())

				pvc := newPvc(vmi.Namespace, "persistent-state-for-"+vmi.Name+"-12345")
				pvc.ObjectMeta.Labels = map[string]string{"persistent-state-for": vmi.Name}
				pvc.Status.Phase = k8sv1.ClaimPending
				pvc.Spec.StorageClassName = new("testsc123")
				pvc.Spec.AccessModes = []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteMany}
				addDataVolumePVC(pvc)

				sanityExecute()
				expectVirtualMachinePendingState(vmi.Namespace, vmi.Name)
			},
				Entry("using explicit Immediate mode", new(storagev1.VolumeBindingImmediate)),
				Entry("using nil mode", nil))

			It("should create a corresponding Pod on VMI creation with a storage class in WaitForFirstConsumer mode", func() {
				sc := &storagev1.StorageClass{
					ObjectMeta: metav1.ObjectMeta{
						Name: "testsc456",
					},
					VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				}
				Expect(storageClassStore.Add(sc)).To(Succeed())

				pvc := newPvc(vmi.Namespace, "persistent-state-for-"+vmi.Name+"-67890")
				pvc.ObjectMeta.Labels = map[string]string{"persistent-state-for": vmi.Name}
				pvc.Status.Phase = k8sv1.ClaimPending
				pvc.Spec.StorageClassName = new("testsc456")
				pvc.Spec.AccessModes = []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteMany}
				addDataVolumePVC(pvc)

				sanityExecute()
				testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
				expectMatchingPodCreation(vmi)
			})

		})

		When("backend storage no RWX support", func() {
			var vmi *virtv1.VirtualMachineInstance

			DescribeTable("should create a corresponding RWO PVC on VMI creation", func(alterVMI func(*virtv1.VirtualMachineInstance)) {
				vmi = newPendingVirtualMachine("testvmi")
				alterVMI(vmi)
				addVirtualMachine(vmi)

				sc := &storagev1.StorageClass{
					ObjectMeta: metav1.ObjectMeta{
						Name: "testsc123",
					},
					VolumeBindingMode: new(storagev1.VolumeBindingImmediate),
				}
				sp := &cdiv1.StorageProfile{
					ObjectMeta: metav1.ObjectMeta{
						Name: sc.Name,
					},
					Spec: cdiv1.StorageProfileSpec{
						ClaimPropertySets: []cdiv1.ClaimPropertySet{
							{AccessModes: []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteOnce}, VolumeMode: new(k8sv1.PersistentVolumeFilesystem)},
						},
					},
					Status: cdiv1.StorageProfileStatus{
						StorageClass: new(sc.Name),
						ClaimPropertySets: []cdiv1.ClaimPropertySet{
							{AccessModes: []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteOnce}, VolumeMode: new(k8sv1.PersistentVolumeFilesystem)},
						},
					},
				}
				Expect(storageClassStore.Add(sc)).To(Succeed())
				Expect(storageProfileStore.Add(sp)).To(Succeed())
				kvCR := testutils.GetFakeKubeVirtClusterConfig(kvStore)
				kvCR.Spec.Configuration.VMStateStorageClass = "testsc123"
				testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvCR)

				sanityExecute()
				expectVirtualMachinePendingState(vmi.Namespace, vmi.Name)
				pvcs, err := kubeClient.CoreV1().PersistentVolumeClaims(vmi.Namespace).List(context.Background(), metav1.ListOptions{
					LabelSelector: "persistent-state-for=" + vmi.Name,
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(pvcs.Items).To(HaveLen(1))
				pvc := pvcs.Items[0]
				Expect(pvc.Spec.StorageClassName).To(HaveValue(Equal(sc.Name)))
				Expect(pvc.Spec.AccessModes).To(HaveLen(1))
				Expect(pvc.Spec.AccessModes[0]).To(Equal(k8sv1.ReadWriteOnce))
			},
				Entry("with EFI", func(vmi *virtv1.VirtualMachineInstance) {
					vmi.Spec.Domain.Firmware = &virtv1.Firmware{
						Bootloader: &virtv1.Bootloader{
							EFI: &virtv1.EFI{
								Persistent: new(true),
							},
						},
					}
				}),
				Entry("with CBT", func(vmi *virtv1.VirtualMachineInstance) {
					cbt.SetCBTState(&vmi.Status.ChangedBlockTracking, virtv1.ChangedBlockTrackingInitializing)
				}),
			)
			It("should delete backend PVC if cbt is no longer enabled on VMI creation", func() {
				vmi = newPendingVirtualMachine("testvmi")
				cbt.SetCBTState(&vmi.Status.ChangedBlockTracking, virtv1.ChangedBlockTrackingDisabled)
				addVirtualMachine(vmi)
				pvc := newPvc(vmi.Namespace, "vm-state-pvc")
				pvc.Labels = map[string]string{"persistent-state-for": vmi.Name}
				addDataVolumePVC(pvc)
				pvcs, err := kubeClient.CoreV1().PersistentVolumeClaims(vmi.Namespace).List(context.Background(), metav1.ListOptions{
					LabelSelector: "persistent-state-for=" + vmi.Name,
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(pvcs.Items).To(HaveLen(1))

				sanityExecute()
				testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
				pvcs, err = kubeClient.CoreV1().PersistentVolumeClaims(vmi.Namespace).List(context.Background(), metav1.ListOptions{
					LabelSelector: "persistent-state-for=" + vmi.Name,
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(pvcs.Items).To(BeEmpty())
			})
		})
	})

	Context("On valid VirtualMachineInstance given with PVC source, ownedRef of DataVolume", func() {

		pvcVolumeSource := virtv1.VolumeSource{
			PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
				ClaimName: "test1",
			}},
		}
		It("should create a corresponding Pod on VMI creation when DataVolume is ready", func() {
			vmi := newPendingVirtualMachine("testvmi")

			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: pvcVolumeSource,
			})

			dvPVC := newPvcWithOwner(vmi.Namespace, "test1", "test1", new(true))
			dataVolume := newDv(vmi.Namespace, "test1", cdiv1.Succeeded)

			addVirtualMachine(vmi)
			addDataVolumePVC(dvPVC)
			addDataVolume(dataVolume)

			sanityExecute()
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			expectMatchingPodCreation(vmi)
			expectVMIDataVolumeReadyCondition(vmi.Namespace, vmi.Name, k8sv1.ConditionTrue)
		})

		It("should create a doppleganger Pod on VMI creation when DataVolume is in WaitForFirstConsumer state", func() {
			vmi := newPendingVirtualMachine("testvmi")

			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: pvcVolumeSource,
			})

			dvPVC := newPvcWithOwner(vmi.Namespace, "test1", "test1", new(true))
			dvPVC.Status.Phase = k8sv1.ClaimPending
			dataVolume := newDv(vmi.Namespace, "test1", cdiv1.WaitForFirstConsumer)

			addVirtualMachine(vmi)
			addDataVolumePVC(dvPVC)
			addDataVolume(dataVolume)

			sanityExecute()
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			IsPodWithoutVmPayload := WithTransform(
				func(pod *k8sv1.Pod) string {
					for _, c := range pod.Spec.Containers {
						if c.Name == "compute" {
							return strings.Join(append(c.Command, c.Args...), " ")
						}
					}

					return ""
				},
				Equal("/bin/bash -c echo bound PVCs"))
			expectMatchingPodCreation(vmi, IsPodWithoutVmPayload)
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
				Fields{"Type": Equal(virtv1.VirtualMachineInstanceProvisioning)})),
			)
		})

		It("should not delete a doppleganger Pod on VMI creation when DataVolume is in WaitForFirstConsumer state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Annotations[virtv1.EphemeralProvisioningObject] = "true"

			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: pvcVolumeSource,
			})

			pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
				Name: "test1",
			})

			dvPVC := newPvcWithOwner(vmi.Namespace, "test1", "test1", new(true))
			dvPVC.Status.Phase = k8sv1.ClaimPending
			dataVolume := newDv(vmi.Namespace, "test1", cdiv1.WaitForFirstConsumer)

			addVirtualMachine(vmi)
			addDataVolumePVC(dvPVC)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")
			addDataVolume(dataVolume)

			sanityExecute()
			expectVMIBeInPhase(vmi.Namespace, vmi.Name, virtv1.Pending)
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(virtv1.VirtualMachineInstanceCondition{
				Type:   virtv1.VirtualMachineInstanceProvisioning,
				Status: k8sv1.ConditionTrue,
			}))
		})

		It("should delete a doppleganger Pod on VMI creation when DataVolume is no longer in WaitForFirstConsumer state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Annotations[virtv1.EphemeralProvisioningObject] = "true"

			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: pvcVolumeSource,
			})

			pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
				Name: "test1",
			})

			dataVolume := newDv(vmi.Namespace, "test1", cdiv1.Succeeded)
			dvPVC := newPvcWithOwner(vmi.Namespace, "test1", dataVolume.Name, new(true))
			dvPVC.Status.Phase = k8sv1.ClaimBound
			addVirtualMachine(vmi)
			addDataVolumePVC(dvPVC)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")
			addDataVolume(dataVolume)

			sanityExecute()
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
			expectPodDoesNotExist(pod.Namespace, pod.Name)
			expectVMIDataVolumeReadyCondition(vmi.Namespace, vmi.Name, k8sv1.ConditionTrue)

		})

		It("should not create a corresponding Pod on VMI creation when DataVolume is pending", func() {
			vmi := newPendingVirtualMachine("testvmi")

			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: pvcVolumeSource,
			})

			dvPVC := newPvcWithOwner(vmi.Namespace, "test1", "test1", new(true))
			dvPVC.Status.Phase = k8sv1.ClaimPending
			dataVolume := newDv(vmi.Namespace, "test1", cdiv1.Pending)

			addVirtualMachine(vmi)
			addDataVolumePVC(dvPVC)
			addDataVolume(dataVolume)

			sanityExecute()
			expectVMIDataVolumeReadyCondition(vmi.Namespace, vmi.Name, k8sv1.ConditionFalse)
		})

		It("should create a corresponding Pod on VMI creation when PVC is not controlled by a DataVolume", func() {
			vmi := newPendingVirtualMachine("testvmi")

			vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
				Name:         "test1",
				VolumeSource: pvcVolumeSource,
			})

			pvc := newPvc(vmi.Namespace, "test1")

			addVirtualMachine(vmi)
			addDataVolumePVC(pvc)

			sanityExecute()
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			expectMatchingPodCreation(vmi)
		})

	})

	Context("network annotations generation", func() {
		const (
			key1   = "key1"
			value1 = "value1"
			key2   = "key2"
			value2 = "value2"
		)

		It("should patch the pod's annotations when network annotations generator returns custom annotations", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Running

			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			addVirtualMachine(vmi)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")

			controller.netAnnotationsGenerator = stubNetworkAnnotationsGenerator{
				annotations: map[string]string{key1: value1, key2: value2},
			}
			sanityExecute()
			expectPodAnnotations(pod, HaveKeyWithValue(key1, value1), HaveKeyWithValue(key2, value2))
		})

		It("should not patch the pod's annotations when network annotations generator returns an empty map", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Running

			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			addVirtualMachine(vmi)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")

			controller.netAnnotationsGenerator = stubNetworkAnnotationsGenerator{annotations: map[string]string{}}
			sanityExecute()

			expectPodAnnotations(pod, Not(HaveKeyWithValue(key1, value1)), Not(HaveKeyWithValue(key2, value2)))
		})
	})

	Context("VMI patch", func() {
		var (
			oldVMI *virtv1.VirtualMachineInstance
			newVMI *virtv1.VirtualMachineInstance
		)
		BeforeEach(func() {
			oldVMI = newPendingVirtualMachine("oldvmi")
			newVMI = newPendingVirtualMachine("newvmi")

			oldVMI.Status.Interfaces = []virtv1.VirtualMachineInstanceNetworkInterface{
				{Name: "stubNetStatusUpdate1"},
				{Name: "stubNetStatusUpdate2"},
			}
		})
		It("should create empty status network interfaces patch, regardless of interfaces order", func() {

			// Reverse the order of interfaces in the new VMI
			newVMI.Status.Interfaces = slices.Clone(oldVMI.Status.Interfaces)
			slices.Reverse(newVMI.Status.Interfaces)

			patch := prepareVMIPatch(oldVMI, newVMI)

			Expect(patch).ToNot(BeNil(), "Patch should not be nil")
			Expect(patch.IsEmpty()).To(BeTrue(), "Patch should be empty")
		})
		It("should create non empty status network interfaces patch", func() {

			// Add a new interface to the new VMI
			newVMI.Status.Interfaces = append(oldVMI.Status.Interfaces,
				virtv1.VirtualMachineInstanceNetworkInterface{Name: "stubNetStatusUpdate3"},
			)

			patch := prepareVMIPatch(oldVMI, newVMI)

			Expect(patch).ToNot(BeNil(), "Patch should not be nil")
			Expect(patch.IsEmpty()).To(BeFalse(), "Patch should not be empty")
		})
	})

	It("should fail which when network VMI spec validator fail", func() {
		controller.validateNetworkSpec = validateNetVMISpecStub(metav1.StatusCause{Type: "test", Message: "test", Field: "test"})

		vmi := newPendingVirtualMachine("testvmi")
		addVirtualMachine(vmi)

		sanityExecute()

		vmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(vmi.Status.Conditions).To(SatisfyAll(ContainElement(MatchFields(IgnoreExtras, Fields{
			"Type":    Equal(virtv1.VirtualMachineInstanceSynchronized),
			"Status":  Equal(k8sv1.ConditionFalse),
			"Reason":  Equal("FailedCreateValidation"),
			"Message": Equal("failed create validation: &StatusCause{Type:test,Message:test,Field:test,}"),
		}))))
	})

	It("should fail when VMI has ContainerPath volumes but feature gate is disabled", func() {
		vmi := newPendingVirtualMachine("testvmi")

		// Add ContainerPath volume with matching filesystem
		vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
			Name: "token-volume",
			VolumeSource: virtv1.VolumeSource{
				ContainerPath: &virtv1.ContainerPathVolumeSource{
					Path: "/var/run/secrets/token",
				},
			},
		})
		vmi.Spec.Domain.Devices.Filesystems = append(vmi.Spec.Domain.Devices.Filesystems, virtv1.Filesystem{
			Name:     "token-volume",
			Virtiofs: &virtv1.FilesystemVirtiofs{},
		})

		addVirtualMachine(vmi)

		kvCR := testutils.GetFakeKubeVirtClusterConfig(kvStore)
		if kvCR.Spec.Configuration.DeveloperConfiguration == nil {
			kvCR.Spec.Configuration.DeveloperConfiguration = &virtv1.DeveloperConfiguration{}
		}
		kvCR.Spec.Configuration.DeveloperConfiguration.DisabledFeatureGates = append(
			kvCR.Spec.Configuration.DeveloperConfiguration.DisabledFeatureGates, "ContainerPathVolumes")
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvCR)
		sanityExecute()

		testutils.ExpectEvent(recorder, virtv1.ContainerPathVolumesDisabledReason)
		vmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(vmi.Status.Conditions).To(ContainElement(MatchFields(IgnoreExtras, Fields{
			"Type":   Equal(virtv1.VirtualMachineInstanceSynchronized),
			"Status": Equal(k8sv1.ConditionFalse),
			"Reason": Equal(virtv1.ContainerPathVolumesDisabledReason),
		})))
	})

	It("should fail when pod is missing virtiofs containers for ContainerPath volumes", func() {
		vmi := newPendingVirtualMachine("testvmi")
		vmi.Status.Phase = virtv1.Scheduling

		// Add ContainerPath volume with matching filesystem
		vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
			Name: "token-volume",
			VolumeSource: virtv1.VolumeSource{
				ContainerPath: &virtv1.ContainerPathVolumeSource{
					Path: "/var/run/secrets/token",
				},
			},
		})
		vmi.Spec.Domain.Devices.Filesystems = append(vmi.Spec.Domain.Devices.Filesystems, virtv1.Filesystem{
			Name:     "token-volume",
			Virtiofs: &virtv1.FilesystemVirtiofs{},
		})

		// Create pod WITHOUT the expected virtiofs container
		pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
		addActivePods(vmi, pod.UID, "")
		addVirtualMachine(vmi)
		addPod(pod)

		sanityExecute()

		testutils.ExpectEvent(recorder, virtv1.MissingVirtiofsContainersReason)
		vmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(vmi.Status.Conditions).To(ContainElement(MatchFields(IgnoreExtras, Fields{
			"Type":   Equal(virtv1.VirtualMachineInstanceSynchronized),
			"Status": Equal(k8sv1.ConditionFalse),
			"Reason": Equal(virtv1.MissingVirtiofsContainersReason),
		})))
	})

	Context("On valid VirtualMachineInstance given", func() {
		It("should create a corresponding Pod on VirtualMachineInstance creation with proper annotation", func() {
			vmi := newPendingVirtualMachine("testvmi")

			addVirtualMachine(vmi)

			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			expectMatchingPodCreation(vmi, WithTransform(
				func(pod *k8sv1.Pod) map[string]string {
					return pod.Annotations
				},
				HaveKey(descheduler.EvictOnlyAnnotation),
			))
		})

		It("should add request-evict-only annotation to the virt-launcher pod if annotation does not exist", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionTrue, "")
			vmi.Status.Phase = virtv1.Running
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			delete(pod.Annotations, descheduler.EvictOnlyAnnotation)

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()

			expectPodAnnotations(pod, HaveKey(descheduler.EvictOnlyAnnotation))
		})

		DescribeTable("should delete the corresponding Pods on VirtualMachineInstance deletion with vmi", func(phase virtv1.VirtualMachineInstancePhase) {
			vmi := newPendingVirtualMachine("testvmi")

			vmi.Status.Phase = phase
			vmi.DeletionTimestamp = new(metav1.Now())

			if vmi.IsRunning() {
				setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.PodConditionMissingReason)
			} else {
				setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			}

			// 2 pods are owned by VMI
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.UID = "456-456-456"
			pod2 := pod.DeepCopy()
			pod2.UID = "123-123-123"
			pod2.Name = "test2"

			// The 3rd one is not.
			pod3 := pod.DeepCopy()
			pod3.UID = "789-789-789"
			pod3.Name = "test3"
			pod3.Annotations = map[string]string{
				virtv1.DomainAnnotation: "another-vmi",
			}
			pod3.Labels = map[string]string{
				virtv1.AppLabel:       "virt-launcher",
				virtv1.CreatedByLabel: "another-vmi-uid",
			}

			addActivePods(vmi, pod.UID, "")
			addActivePods(vmi, pod2.UID, "")

			addVirtualMachine(vmi)
			addPod(pod)
			addPod(pod2)

			_, err := kubeClient.CoreV1().Pods(pod3.Namespace).Create(context.Background(), pod3, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
			// Verify only the 2 pods are deleted
			expectPodDoesNotExist(pod.Namespace, pod.Name)
			expectPodDoesNotExist(pod2.Namespace, pod2.Name)
			expectPodExists(pod3.Namespace, pod3.Name)

			if vmi.IsUnprocessed() {
				expectVMISchedulingState(vmi)
			}
		},
			Entry("in running state", virtv1.Running),
			Entry("in unset state", virtv1.VmPhaseUnset),
			Entry("in pending state", virtv1.Pending),
			Entry("in succeeded state", virtv1.Succeeded),
			Entry("in failed state", virtv1.Failed),
			Entry("in scheduled state", virtv1.Scheduled),
			Entry("in scheduling state", virtv1.Scheduling),
		)

		It("should delete finalized pods on VMI deletion", func() {
			vmi := newPendingVirtualMachine("testvmi")

			vmi.Status.Phase = virtv1.Failed
			vmi.DeletionTimestamp = new(metav1.Now())

			finalizedPod := newPodForVirtualMachine(vmi, k8sv1.PodSucceeded)
			finalizedPod.UID = "finalized-123"
			finalizedPod.Name = "finalized-pod"

			addVirtualMachine(vmi)
			addPod(finalizedPod)
			addActivePods(vmi, finalizedPod.UID, "")

			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)

			expectPodDoesNotExist(finalizedPod.Namespace, finalizedPod.Name)
		})

		It("should not try to delete a pod again, which is already marked for deletion and go to failed state, when in scheduling state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)

			vmi.Status.Phase = virtv1.Scheduling
			vmi.DeletionTimestamp = new(metav1.Now())
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			addVirtualMachine(vmi)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")

			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
			expectPodDoesNotExist(pod.Namespace, pod.Name)

			modifiedPod := pod.DeepCopy()
			modifiedPod.DeletionTimestamp = new(metav1.Now())

			key, err := kvcontroller.KeyFunc(vmi)
			Expect(err).To(Not(HaveOccurred()))
			mockQueue.Add(key)
			controller.podIndexer.Update(modifiedPod)
			controller.podExpectations.SetExpectations(key, 0, 0)

			sanityExecute()
			expectVMIFailedState(vmi)
		})
		DescribeTable("should not delete the corresponding Pod if the vmi is in", func(phase virtv1.VirtualMachineInstancePhase) {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)

			vmi.Status.Phase = phase
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			addVirtualMachine(vmi)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")

			sanityExecute()
			expectPodExists(pod.Namespace, pod.Name)
		},
			Entry("succeeded state", virtv1.Failed),
			Entry("failed state", virtv1.Succeeded),
		)
		It("should do nothing if the vmi is in final state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Failed
			vmi.Finalizers = []string{}

			addVirtualMachine(vmi)

			sanityExecute()
			Expect(virtClientset.Actions()).To(HaveLen(1))
			Expect(virtClientset.Actions()[0].GetVerb()).To(Equal("create"))
			Expect(virtClientset.Actions()[0].GetResource().Resource).To(Equal("virtualmachineinstances"))
			Expect(kubeClient.Actions()).To(BeEmpty())
		})

		It("should set an error condition if creating the pod fails", func() {
			vmi := newPendingVirtualMachine("testvmi")

			addVirtualMachine(vmi)

			kubeClient.Fake.PrependReactor("create", "pods", func(action testing.Action) (handled bool, obj k8sruntime.Object, err error) {
				return true, nil, fmt.Errorf("random error")
			})

			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.FailedCreatePodReason)
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
				Fields{
					"Type":   Equal(virtv1.VirtualMachineInstanceSynchronized),
					"Status": Equal(k8sv1.ConditionFalse),
					"Reason": Equal("FailedCreate"),
				})),
			)
		})
		It("should back-off if a sync error occurs", func() {
			vmi := newPendingVirtualMachine("testvmi")

			addVirtualMachine(vmi)

			kubeClient.Fake.PrependReactor("create", "pods", func(action testing.Action) (handled bool, obj k8sruntime.Object, err error) {
				return true, nil, fmt.Errorf("random error")
			})

			sanityExecute()
			Expect(controller.Queue.Len()).To(Equal(0))
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))

			testutils.ExpectEvent(recorder, kvcontroller.FailedCreatePodReason)
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
				Fields{
					"Type":   Equal(virtv1.VirtualMachineInstanceSynchronized),
					"Status": Equal(k8sv1.ConditionFalse),
					"Reason": Equal("FailedCreate"),
				})),
			)
		})
		It("should requeue after the expectations timeout when expectations are not met", func() {
			vmi := newPendingVirtualMachine("testvmi")
			addVirtualMachine(vmi)
			key, err := kvcontroller.KeyFunc(vmi)
			Expect(err).ToNot(HaveOccurred())
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(BeZero())

			// A pending creation expectation that no event will satisfy.
			controller.podExpectations.SetExpectations(key, 1, 0)

			sanityExecute()
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(1))
		})

		It("should remove the error condition if the sync finally succeeds", func() {
			vmi := newPendingVirtualMachine("testvmi")

			vmi.Status.Conditions = append(vmi.Status.Conditions, virtv1.VirtualMachineInstanceCondition{Type: virtv1.VirtualMachineInstanceSynchronized})

			addVirtualMachine(vmi)

			sanityExecute()
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			expectMatchingPodCreation(vmi)
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name,
				Not(ContainElement(
					MatchFields(IgnoreExtras,
						Fields{
							"Type": Equal(virtv1.VirtualMachineInstanceSynchronized),
						},
					),
				)),
			)
		})
		DescribeTable("should never proceed to creating the launcher pod if not all PVCs are there to determine if they are WFFC and/or an import is done",
			func(syncReason string, volumeSource virtv1.VolumeSource) {

				expectConditions := func(vmi *virtv1.VirtualMachineInstance) {
					// PodScheduled and Synchronized (as well as Ready)
					Expect(vmi.Status.Conditions).To(HaveLen(3), "there should be exactly 3 conditions")

					getType := func(c virtv1.VirtualMachineInstanceCondition) string { return string(c.Type) }
					getReason := func(c virtv1.VirtualMachineInstanceCondition) string { return c.Reason }
					Expect(vmi.Status.Conditions).To(
						And(
							ContainElement(
								And(
									WithTransform(getType, Equal(string(virtv1.VirtualMachineInstanceSynchronized))),
									WithTransform(getReason, Equal(syncReason)),
								),
							),
							ContainElement(
								And(
									WithTransform(getType, Equal(string(k8sv1.PodScheduled))),
									WithTransform(getReason, Equal(k8sv1.PodReasonUnschedulable)),
								),
							),
						),
					)

					testutils.ExpectEvent(recorder, syncReason)
				}

				vmi := newPendingVirtualMachine("testvmi")
				setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.PodNotExistsReason)

				vmi.Spec.Volumes = []virtv1.Volume{
					{
						Name:         "test",
						VolumeSource: volumeSource,
					},
				}
				addVirtualMachine(vmi)

				sanityExecute()
				updatedVMI, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				expectConditions(updatedVMI)
				Expect(controller.Queue.Len()).To(Equal(0))
				// When the PVC appears, we will automatically be retriggered, it is not an error condition
				Expect(mockQueue.GetRateLimitedEnqueueCount()).To(BeZero())

				controller.vmiIndexer.Add(vmi)
				key, err := kvcontroller.KeyFunc(vmi)
				Expect(err).To(Not(HaveOccurred()))
				mockQueue.Add(key)
				// in previous loop we have updated the status
				controller.vmiExpectations.SetExpectations(key, 0, 0)

				sanityExecute()
				Expect(controller.Queue.Len()).To(Equal(0))
				Expect(mockQueue.GetRateLimitedEnqueueCount()).To(BeZero())
				// make sure that during next iteration we do not add the same condition again
				updatedVMI, err = virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				expectConditions(updatedVMI)
			},
			Entry("when PVC does not exist", kvcontroller.FailedPvcNotFoundReason,
				virtv1.VolumeSource{
					PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "something",
						},
					},
				}),
			Entry("when DataVolume does not exist", kvcontroller.FailedPvcNotFoundReason,
				virtv1.VolumeSource{
					DataVolume: &virtv1.DataVolumeSource{
						Name: "something",
					},
				}),
		)

		DescribeTable("should move the vmi to scheduling state if a pod exists", func(phase k8sv1.PodPhase, isReady bool) {
			vmi := newPendingVirtualMachine("testvmi")
			pod := newPodForVirtualMachine(vmi, phase)
			pod.Status.ContainerStatuses[0].Ready = isReady

			unreadyReason := virtv1.GuestNotRunningReason
			if phase == k8sv1.PodSucceeded || phase == k8sv1.PodFailed {
				unreadyReason = virtv1.PodTerminatingReason
			}
			setReadyCondition(vmi, k8sv1.ConditionFalse, unreadyReason)

			addVirtualMachine(vmi)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")

			sanityExecute()
			expectVMISchedulingState(vmi)
		},
			Entry(", not ready and in running state", k8sv1.PodRunning, false),
			Entry(", not ready and in unknown state", k8sv1.PodUnknown, false),
			Entry(", not ready and in succeeded state", k8sv1.PodSucceeded, false),
			Entry(", not ready and in failed state", k8sv1.PodFailed, false),
			Entry(", not ready and in pending state", k8sv1.PodPending, false),
			Entry(", ready and in running state", k8sv1.PodRunning, true),
			Entry(", ready and in unknown state", k8sv1.PodUnknown, true),
			Entry(", ready and in succeeded state", k8sv1.PodSucceeded, true),
			Entry(", ready and in failed state", k8sv1.PodFailed, true),
			Entry(", ready and in pending state", k8sv1.PodPending, true),
		)

		Context("when pod failed to schedule", func() {
			It("should set scheduling pod condition on the VirtualMachineInstance", func() {
				vmi := newPendingVirtualMachine("testvmi")
				setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
				vmi.Status.Phase = virtv1.Scheduling

				pod := newPodForVirtualMachine(vmi, k8sv1.PodPending)

				pod.Status.Conditions = append(pod.Status.Conditions, k8sv1.PodCondition{
					Message: "Insufficient memory",
					Reason:  "Unschedulable",
					Status:  k8sv1.ConditionFalse,
					Type:    k8sv1.PodScheduled,
				})

				addVirtualMachine(vmi)
				addPod(pod)

				sanityExecute()
				expectVMIBeInPhase(vmi.Namespace, vmi.Name, virtv1.Scheduling)
				expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
					Fields{
						"Type":    Equal(virtv1.VirtualMachineInstanceConditionType(k8sv1.PodScheduled)),
						"Status":  Equal(k8sv1.ConditionFalse),
						"Reason":  Equal("Unschedulable"),
						"Message": Equal("Insufficient memory"),
					})))
			})
		})

		Context("when Pod recovers from scheduling issues", func() {
			DescribeTable("it should remove scheduling pod condition from the VirtualMachineInstance if the pod", func(owner string, podPhase k8sv1.PodPhase) {
				vmi := newPendingVirtualMachine("testvmi")
				setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.PodConditionMissingReason)
				vmi.Status.Phase = virtv1.Scheduling

				pod := newPodForVirtualMachine(vmi, podPhase)

				vmi.Status.Conditions = append(vmi.Status.Conditions, virtv1.VirtualMachineInstanceCondition{
					Message: "Insufficient memory",
					Reason:  "Unschedulable",
					Status:  k8sv1.ConditionFalse,
					Type:    virtv1.VirtualMachineInstanceConditionType(k8sv1.PodScheduled),
				})

				addVirtualMachine(vmi)
				addPod(pod)

				ignorePodUpdates()

				sanityExecute()
				testutils.IgnoreEvents(recorder)
				expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, Not(ContainElement(MatchFields(IgnoreExtras,
					Fields{
						"Type": Equal(virtv1.VirtualMachineInstanceConditionType(k8sv1.PodScheduled)),
					}))),
				)
			},
				Entry("is owned by virt-handler and is running", "virt-handler", k8sv1.PodRunning),
				Entry("is owned by virt-controller and is running", "virt-controller", k8sv1.PodRunning),
				Entry("is owned by virt-controller and is pending", "virt-controller", k8sv1.PodPending),
			)
		})

		It("should move the vmi to failed state if the pod disappears and the vmi is in scheduling state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Scheduling

			addVirtualMachine(vmi)

			sanityExecute()
			expectVMIFailedState(vmi)
		})
		It("should move the vmi to failed state if the vmi is pending, no pod exists yet and gets deleted", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.DeletionTimestamp = new(metav1.Now())

			addVirtualMachine(vmi)

			sanityExecute()
			expectVMIFailedState(vmi)
		})

		DescribeTable("should hand over pod to virt-handler if pod is ready and running", func(containerStatus []k8sv1.ContainerStatus) {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			vmi.Status.Phase = virtv1.Scheduling
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Status.ContainerStatuses = containerStatus

			addVirtualMachine(vmi)
			addPod(pod)
			if containerStatus[0].Ready {
				addActivePods(vmi, pod.UID, "")
			}

			sanityExecute()
			expectVMIScheduledState(vmi)

			updatedVMI, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Interfaces).To(Equal([]virtv1.VirtualMachineInstanceNetworkInterface{{Name: "stubNetStatusUpdate"}}), "Network status update wasn't called")
		},
			Entry("with running compute container and no infra container",
				[]k8sv1.ContainerStatus{{
					Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}},
				}},
			),
			Entry("with running compute container and no ready istio-proxy container",
				[]k8sv1.ContainerStatus{{
					Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}},
				}, {Name: "istio-proxy", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}}, Ready: false}},
			),
		)
		DescribeTable("should not hand over pod to virt-handler if pod is ready and running", func(containerStatus []k8sv1.ContainerStatus) {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			vmi.Status.Phase = virtv1.Scheduling
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Status.ContainerStatuses = containerStatus

			addVirtualMachine(vmi)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")

			sanityExecute()
			expectVMIBeInPhase(vmi.Namespace, vmi.Name, virtv1.Scheduling)
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
				Fields{"Type": Equal(virtv1.VirtualMachineInstanceReady), "Status": Equal(k8sv1.ConditionFalse), "Reason": Equal(virtv1.GuestNotRunningReason)})))
			expectVMITimestamp(vmi.Namespace, vmi.Name, BeEmpty())
		},
			Entry("with not ready infra container and not ready compute container",
				[]k8sv1.ContainerStatus{{Name: "compute", Ready: false}, {Name: "kubevirt-infra", Ready: false}},
			),
			Entry("with not ready compute container and no infra container",
				[]k8sv1.ContainerStatus{{Name: "compute", Ready: false}},
			),
		)

		DescribeTable("With a virt-launcher pod and an attachment pod, it", func(attachmentPodPhase k8sv1.PodPhase, expectedPhase virtv1.VirtualMachineInstancePhase) {
			vmi := newPendingVirtualMachine("testvmi")
			pvc := newHotplugPVC("test-dv", vmi.Namespace, k8sv1.ClaimBound)
			Expect(controller.pvcIndexer.Add(pvc)).To(Succeed())
			dv := &cdiv1.DataVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dv",
					Namespace: vmi.Namespace,
				},
				Status: cdiv1.DataVolumeStatus{
					Phase: cdiv1.Succeeded,
				},
			}
			Expect(controller.dataVolumeIndexer.Add(dv)).To(Succeed())
			Expect(controller.pvcIndexer.Add(pvc)).To(Succeed())
			volume := virtv1.Volume{
				Name: "test-dv",
				VolumeSource: virtv1.VolumeSource{
					DataVolume: &virtv1.DataVolumeSource{
						Name:         "test-dv",
						Hotpluggable: true,
					},
				},
			}
			vmi.Spec.Volumes = []virtv1.Volume{volume}
			vmi.Status.Phase = virtv1.Scheduling
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{
				Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}},
			}}
			attachmentPod := newPodForVirtlauncher(pod, "hp-test", "abcd", attachmentPodPhase)
			attachmentPod.Spec.Volumes = append(attachmentPod.Spec.Volumes, k8sv1.Volume{
				Name: "test-dv",
				VolumeSource: k8sv1.VolumeSource{
					PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "test-dv",
						ReadOnly:  false,
					},
				},
			})
			addVirtualMachine(vmi)
			addPod(pod)
			addPod(attachmentPod)

			sanityExecute()

			switch expectedPhase {
			case virtv1.Scheduled:
				testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
				expectVMIScheduledState(vmi)
			case virtv1.Scheduling:
				expectVMIBeInPhase(vmi.Namespace, vmi.Name, virtv1.Scheduling)
				expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
					Fields{"Type": Equal(virtv1.VirtualMachineInstanceReady)})))
				expectVMITimestamp(vmi.Namespace, vmi.Name, BeEmpty())
			}
		},
			Entry("should hand over pods if both are ready and running", k8sv1.PodRunning, virtv1.Scheduled),
			Entry("should hand over pods even if the attachment pod is not ready and running", k8sv1.PodPending, virtv1.Scheduled),
		)

		It("should ignore migration target pods", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.PodConditionMissingReason)
			vmi.Status.Phase = virtv1.Running
			vmi.Status.NodeName = "curnode"

			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Spec.NodeName = "curnode"

			failedTargetPod := pod.DeepCopy()
			failedTargetPod.Name = "targetfailure"
			failedTargetPod.UID = "123-123-123-123"
			failedTargetPod.Spec.NodeName = "someothernode"

			failedTargetPod2 := pod.DeepCopy()
			failedTargetPod2.Name = "targetfailure2"
			failedTargetPod2.UID = "111-111-111-111"
			failedTargetPod2.Spec.NodeName = "someothernode"

			addVirtualMachine(vmi)
			addPod(failedTargetPod)
			addPod(pod)
			addPod(failedTargetPod2)

			selectedPod, err := kvcontroller.CurrentVMIPod(vmi, controller.podIndexer)
			Expect(err).ToNot(HaveOccurred())

			Expect(selectedPod.UID).To(Equal(pod.UID))
		})

		It("should set an error condition if deleting the virtual machine pod fails", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			vmi.DeletionTimestamp = new(metav1.Now())
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			// Expect pod delete
			kubeClient.Fake.PrependReactor("delete", "pods", func(action testing.Action) (handled bool, obj k8sruntime.Object, err error) {
				return true, nil, fmt.Errorf("random error")
			})

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.FailedDeletePodReason)
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
				Fields{
					"Type":   Equal(virtv1.VirtualMachineInstanceSynchronized),
					"Status": Equal(k8sv1.ConditionFalse),
					"Reason": Equal(kvcontroller.FailedDeletePodReason),
				})),
			)
		})
		It("should set an error condition if when pod cannot guarantee resources when cpu pinning has been requested", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			vmi.Status.Phase = virtv1.Scheduling
			vmi.Spec.Domain.CPU = &virtv1.CPU{DedicatedCPUPlacement: true}
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Spec = k8sv1.PodSpec{
				Containers: []k8sv1.Container{
					{
						Name: "test",
						Resources: k8sv1.ResourceRequirements{
							Requests: k8sv1.ResourceList{
								k8sv1.ResourceCPU: resource.MustParse("800m"),
							},
						},
					},
				},
			}

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.FailedGuaranteePodResourcesReason)
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
				Fields{
					"Type":   Equal(virtv1.VirtualMachineInstanceSynchronized),
					"Status": Equal(k8sv1.ConditionFalse),
					"Reason": Equal(kvcontroller.FailedGuaranteePodResourcesReason),
				})),
			)
		})
		It("should set an error condition if creating the virtual machine pod fails", func() {
			vmi := newPendingVirtualMachine("testvmi")

			// Expect pod creation
			kubeClient.Fake.PrependReactor("create", "pods", func(action testing.Action) (handled bool, obj k8sruntime.Object, err error) {
				return true, nil, fmt.Errorf("random error")
			})

			addVirtualMachine(vmi)

			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.FailedCreatePodReason)
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
				Fields{
					"Type":   Equal(virtv1.VirtualMachineInstanceSynchronized),
					"Status": Equal(k8sv1.ConditionFalse),
					"Reason": Equal(kvcontroller.FailedCreatePodReason),
				})),
			)
		})
		It("should update the virtual machine to scheduled if pod is ready, runnning and handed over to virt-handler", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			vmi.Status.Phase = virtv1.Scheduling
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()
			expectVMIScheduledState(vmi)
		})
		It("should update the virtual machine QOS class if the pod finally has a QOS class assigned", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			vmi.Status.Phase = virtv1.Scheduling
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Status.QOSClass = k8sv1.PodQOSGuaranteed

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()

			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(*updatedVmi.Status.QOSClass).To(Equal(k8sv1.PodQOSGuaranteed))
		})
		It("should update the virtual machine to scheduled if pod is ready, triggered by pod change", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			vmi.Status.Phase = virtv1.Scheduling
			pod := newPodForVirtualMachine(vmi, k8sv1.PodPending)

			addVirtualMachine(vmi)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")

			sanityExecute()

			pod = newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			key, err := kvcontroller.KeyFunc(vmi)
			Expect(err).To(Not(HaveOccurred()))
			mockQueue.Add(key)

			controller.podIndexer.Update(pod)
			controller.podExpectations.SetExpectations(key, 0, 0)

			sanityExecute()
			expectVMIScheduledState(vmi)
		})
		It("should update the virtual machine to failed if pod was not ready, triggered by pod delete", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			pod := newPodForVirtualMachine(vmi, k8sv1.PodPending)
			vmi.Status.Phase = virtv1.Scheduling

			addVirtualMachine(vmi)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")

			sanityExecute()

			key, err := kvcontroller.KeyFunc(vmi)
			Expect(err).To(Not(HaveOccurred()))
			mockQueue.Add(key)

			controller.podIndexer.Delete(pod)

			sanityExecute()
			expectVMIFailedState(vmi)
		})
		It("should update the virtual machine to failed if compute container is terminated while still scheduling", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.PodTerminatingReason)
			pod := newPodForVirtualMachine(vmi, k8sv1.PodPending)
			pod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{Name: "compute", State: k8sv1.ContainerState{Terminated: &k8sv1.ContainerStateTerminated{}}}}
			vmi.Status.Phase = virtv1.Scheduling

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()
			expectVMIFailedState(vmi)
		})
		It("should replace the deprecated finalizer with the domain-qualified one during reconciliation", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Running
			vmi.Finalizers = []string{virtv1.DeprecatedVirtualMachineInstanceFinalizer}

			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			addActivePods(vmi, pod.UID, "")

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()

			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVmi.Finalizers).ToNot(ContainElement(virtv1.DeprecatedVirtualMachineInstanceFinalizer))
			Expect(updatedVmi.Finalizers).To(ContainElement(virtv1.VirtualMachineInstanceFinalizer))
		})
		DescribeTable("should remove the fore ground finalizer if no pod is present and the vmi is in ", func(phase virtv1.VirtualMachineInstancePhase, finalizer string) {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = phase
			vmi.Status.LauncherContainerImageVersion = "madeup"
			vmi.Labels = map[string]string{}
			vmi.Labels[virtv1.OutdatedLauncherImageLabel] = ""
			vmi.Finalizers = append(vmi.Finalizers, finalizer)
			Expect(vmi.Finalizers).To(ContainElement(finalizer))

			addVirtualMachine(vmi)

			sanityExecute()

			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVmi.Labels).To(Not(HaveKey(virtv1.OutdatedLauncherImageLabel)))
			Expect(updatedVmi.Status.LauncherContainerImageVersion).To(BeEmpty())
			Expect(updatedVmi.Status.Phase).To(Equal(phase))
			Expect(updatedVmi.Finalizers).ToNot(ContainElement(finalizer))
		},
			Entry("succeeded state with deprecated finalizer", virtv1.Succeeded, virtv1.DeprecatedVirtualMachineInstanceFinalizer),
			Entry("failed state with deprecated finalizer", virtv1.Failed, virtv1.DeprecatedVirtualMachineInstanceFinalizer),
			Entry("succeeded state with domain-qualified finalizer", virtv1.Succeeded, virtv1.VirtualMachineInstanceFinalizer),
			Entry("failed state with domain-qualified finalizer", virtv1.Failed, virtv1.VirtualMachineInstanceFinalizer),
		)

		DescribeTable("VM controller finalizer", func(hasOwner, vmExists, expectFinalizer bool) {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Finalizers = append(
				vmi.Finalizers,
				virtv1.VirtualMachineControllerFinalizer,
				virtv1.DeprecatedVirtualMachineInstanceFinalizer,
				virtv1.VirtualMachineInstanceFinalizer,
			)
			vmi.Status.Phase = virtv1.Succeeded
			Expect(vmi.Finalizers).To(ContainElement(virtv1.VirtualMachineControllerFinalizer))

			vm := watchtesting.VirtualMachineFromVMI(vmi.Name, vmi, true)
			vm.UID = "123"
			if hasOwner {
				t := true
				vmi.OwnerReferences = []metav1.OwnerReference{{
					APIVersion:         virtv1.VirtualMachineGroupVersionKind.GroupVersion().String(),
					Kind:               virtv1.VirtualMachineGroupVersionKind.Kind,
					Name:               vm.ObjectMeta.Name,
					UID:                vm.ObjectMeta.UID,
					Controller:         &t,
					BlockOwnerDeletion: &t,
				}}
			}

			if vmExists {
				controller.vmStore.Add(vm)
			}

			addVirtualMachine(vmi)

			sanityExecute()

			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVmi.Finalizers).ToNot(ContainElement(virtv1.DeprecatedVirtualMachineInstanceFinalizer))
			Expect(updatedVmi.Finalizers).ToNot(ContainElement(virtv1.VirtualMachineInstanceFinalizer))
			if !expectFinalizer {
				Expect(updatedVmi.Finalizers).ToNot(ContainElement(virtv1.VirtualMachineControllerFinalizer))
			} else {
				Expect(updatedVmi.Finalizers).To(ContainElement(virtv1.VirtualMachineControllerFinalizer))
			}
		},
			Entry("should be removed if no owner exists", false, false, false),
			Entry("should be removed if VM owner is set but VM is deleted", false, true, false),
			Entry("should be left if VM owner is present", true, true, true),
		)

		DescribeTable("should do nothing if pod is handed to virt-handler", func(phase k8sv1.PodPhase, expectedVirtActions []expectedAction) {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Scheduled
			pod := newPodForVirtualMachine(vmi, phase)

			unreadyReason := virtv1.GuestNotRunningReason
			if phase == k8sv1.PodSucceeded || phase == k8sv1.PodFailed {
				unreadyReason = virtv1.PodTerminatingReason
			}
			setReadyCondition(vmi, k8sv1.ConditionFalse, unreadyReason)

			addActivePods(vmi, pod.UID, "")
			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()
			Expect(virtClientset.Actions()).To(WithTransform(actionsSummary, ConsistOf(expectedVirtActions)))
			Expect(kubeClient.Actions()).To(HaveLen(1))
			Expect(kubeClient.Actions()[0].GetVerb()).To(Equal("create"))
			Expect(kubeClient.Actions()[0].GetResource().Resource).To(Equal("pods"))
		},
			Entry("and in running state", k8sv1.PodRunning, []expectedAction{
				{Verb: "create", Resource: "virtualmachineinstances"},
			}),
			Entry("and in unknown state", k8sv1.PodUnknown, []expectedAction{
				{Verb: "create", Resource: "virtualmachineinstances"},
			}),
			Entry("and in succeeded state", k8sv1.PodSucceeded, []expectedAction{
				{Verb: "create", Resource: "virtualmachineinstances"},
				{Verb: "patch", Resource: "virtualmachineinstances"},
			}),
			Entry("and in failed state", k8sv1.PodFailed, []expectedAction{
				{Verb: "create", Resource: "virtualmachineinstances"},
				{Verb: "patch", Resource: "virtualmachineinstances"},
			}),
			Entry("and in pending state", k8sv1.PodPending, []expectedAction{
				{Verb: "create", Resource: "virtualmachineinstances"},
			}),
		)

		It("should add outdated label if pod's image is outdated and VMI is in running state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionTrue, "")
			vmi.Status.Phase = virtv1.Running
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Status.Conditions = append(pod.Status.Conditions, k8sv1.PodCondition{Type: k8sv1.PodReady, Status: k8sv1.ConditionTrue})

			pod.Spec.Containers = append(pod.Spec.Containers, k8sv1.Container{
				Image: "madeup",
				Name:  "compute",
			})

			addVirtualMachine(vmi)
			addActivePods(vmi, pod.UID, "")
			addPod(pod)

			sanityExecute()

			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVmi.Status.LauncherContainerImageVersion).To(BeEquivalentTo("madeup"))
			Expect(updatedVmi.Labels).To(HaveKeyWithValue(virtv1.OutdatedLauncherImageLabel, ""))

			updatedPod, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedPod.Labels).To(HaveKeyWithValue("kubevirt.io", "virt-launcher"))
			Expect(updatedPod.Labels).To(HaveKeyWithValue("kubevirt.io/created-by", "1234"))
			Expect(updatedPod.Labels).To(HaveKeyWithValue(virtv1.OutdatedLauncherImageLabel, ""))
		})
		It("should remove outdated label if pod's image up-to-date and VMI is in running state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionTrue, "")
			vmi.Status.Phase = virtv1.Running
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Status.Conditions = append(pod.Status.Conditions, k8sv1.PodCondition{Type: k8sv1.PodReady, Status: k8sv1.ConditionTrue})

			if vmi.Labels == nil {
				vmi.Labels = make(map[string]string)
			}

			vmi.Labels[virtv1.OutdatedLauncherImageLabel] = ""

			pod.Spec.Containers = append(pod.Spec.Containers, k8sv1.Container{
				Image: controller.templateService.GetLauncherImage(),
				Name:  "compute",
			})

			addVirtualMachine(vmi)
			addActivePods(vmi, pod.UID, "")
			addPod(pod)

			sanityExecute()

			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVmi.Status.LauncherContainerImageVersion).To(BeEquivalentTo("a"))
			Expect(updatedVmi.Labels).To(BeEmpty())
		})

		It("should add a ready condition if it is present on the pod and the VMI is in running state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Conditions = nil
			vmi.Status.Phase = virtv1.Running
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Status.Conditions = append(pod.Status.Conditions, k8sv1.PodCondition{Type: k8sv1.PodReady, Status: k8sv1.ConditionTrue})

			addVirtualMachine(vmi)
			addActivePods(vmi, pod.UID, "")
			addPod(pod)

			sanityExecute()
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name,
				ContainElement(
					MatchFields(IgnoreExtras, Fields{
						"Type":   BeEquivalentTo(virtv1.VirtualMachineInstanceReady),
						"Status": BeEquivalentTo(k8sv1.ConditionTrue),
					}),
				))
		})

		It("should indicate on the ready condition if the pod is terminating", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Conditions = nil
			vmi.Status.Phase = virtv1.Running
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.DeletionTimestamp = new(metav1.Now())
			pod.Status.Conditions = append(pod.Status.Conditions, k8sv1.PodCondition{Type: k8sv1.PodReady, Status: k8sv1.ConditionTrue})

			addVirtualMachine(vmi)
			addActivePods(vmi, pod.UID, "")
			addPod(pod)

			sanityExecute()
			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVmi.Status.Conditions).To(HaveLen(1))
			cond := updatedVmi.Status.Conditions[0]
			Expect(cond.Reason).To(Equal(virtv1.PodTerminatingReason))
			Expect(cond.Type).To(Equal(virtv1.VirtualMachineInstanceReady))
			Expect(cond.Status).To(Equal(k8sv1.ConditionFalse))
		})

		It("should add active pods to status if VMI is in running state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.PodConditionMissingReason)
			vmi.Status.Phase = virtv1.Running
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.UID = "someUID"
			pod.Spec.NodeName = "someHost"

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()
			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVmi.Status.ActivePods).To(HaveLen(1))
			Expect(updatedVmi.Status.ActivePods).To(HaveKeyWithValue(types.UID("someUID"), "someHost"))
		})

		It("should not remove sync conditions from virt-handler if it is in scheduled state", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			vmi.Status.Phase = virtv1.Scheduled
			vmi.Status.Conditions = append(vmi.Status.Conditions,
				virtv1.VirtualMachineInstanceCondition{Type: virtv1.VirtualMachineInstanceSynchronized, Status: k8sv1.ConditionFalse})
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pod.Status.Conditions = append(pod.Status.Conditions, k8sv1.PodCondition{Type: k8sv1.PodReady, Status: k8sv1.ConditionTrue})
			addActivePods(vmi, pod.UID, "")

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
				Fields{"Type": Equal(virtv1.VirtualMachineInstanceSynchronized), "Status": Equal(k8sv1.ConditionFalse)})))
		})

		DescribeTable("should mark the vmi as Failed if launcher-pod does not exist", func(phase virtv1.VirtualMachineInstancePhase) {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = phase

			addVirtualMachine(vmi)

			sanityExecute()
			expectVMIBeInPhase(vmi.Namespace, vmi.Name, virtv1.Failed)
		},
			Entry("and the vmi is in running state", virtv1.Running),
			Entry("and the vmi is in scheduled state", virtv1.Scheduled),
		)

		DescribeTable("should move the vmi to failed if pod is not handed over", func(phase k8sv1.PodPhase) {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.PodTerminatingReason)
			vmi.Status.Phase = virtv1.Scheduling
			pod := newPodForVirtualMachine(vmi, phase)

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()
			expectVMIFailedState(vmi)
		},
			Entry("and in succeeded state", k8sv1.PodSucceeded),
			Entry("and in failed state", k8sv1.PodFailed),
		)

		DescribeTable("should set a Synchronized=False condition when pod runs into image pull errors", func(initContainer bool, containerWaitingReason string) {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Scheduling
			pod := newPodForVirtualMachine(vmi, k8sv1.PodPending)

			containerStatus := &pod.Status.ContainerStatuses[0]
			if initContainer {
				pod.Status.InitContainerStatuses = []k8sv1.ContainerStatus{{}}
				containerStatus = &pod.Status.InitContainerStatuses[0]
			}
			containerStatus.State.Waiting = &k8sv1.ContainerStateWaiting{
				Reason: containerWaitingReason,
			}

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()
			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
				Fields{
					"Type":   Equal(virtv1.VirtualMachineInstanceSynchronized),
					"Status": Equal(k8sv1.ConditionFalse),
					"Reason": Equal(containerWaitingReason),
				})),
			)
		},
			Entry("ErrImagePull in init container", true, kvcontroller.ErrImagePullReason),
			Entry("ImagePullBackOff in init container", true, kvcontroller.ImagePullBackOffReason),
			Entry("InvalidImageName in init container", true, kvcontroller.InvalidImageNameReason),
			Entry("ErrImagePull in compute container", false, kvcontroller.ErrImagePullReason),
			Entry("ImagePullBackOff in compute container", false, kvcontroller.ImagePullBackOffReason),
			Entry("InvalidImageName in compute container", false, kvcontroller.InvalidImageNameReason),
		)

		DescribeTable("should override Synchronized=False condition reason when it's already set", func(prevReason, newReason string) {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Scheduling
			pod := newPodForVirtualMachine(vmi, k8sv1.PodPending)

			vmi.Status.Conditions = []virtv1.VirtualMachineInstanceCondition{
				{
					Type:   virtv1.VirtualMachineInstanceSynchronized,
					Status: k8sv1.ConditionFalse,
					Reason: prevReason,
				},
			}

			pod.Status.InitContainerStatuses = []k8sv1.ContainerStatus{{
				State: k8sv1.ContainerState{
					Waiting: &k8sv1.ContainerStateWaiting{
						Reason: newReason,
					},
				},
			}}

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()

			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
				Fields{
					"Type":   Equal(virtv1.VirtualMachineInstanceSynchronized),
					"Status": Equal(k8sv1.ConditionFalse),
					"Reason": Equal(newReason),
				})),
			)
		},
			Entry("ErrImagePull --> ImagePullBackOff", kvcontroller.ErrImagePullReason, kvcontroller.ImagePullBackOffReason),
			Entry("ImagePullBackOff --> ErrImagePull", kvcontroller.ImagePullBackOffReason, kvcontroller.ErrImagePullReason),
		)

		DescribeTable("should report a pod that is not ready to start containers on the Ready condition",
			func(notReadySince time.Duration, readyToStartContainers *k8sv1.ConditionStatus, expectReported, expectReEnqueue bool) {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Scheduling
				pod := newPodForVirtualMachine(vmi, k8sv1.PodPending)
				pod.Status.Conditions = append(pod.Status.Conditions, k8sv1.PodCondition{
					Type:   k8sv1.PodScheduled,
					Status: k8sv1.ConditionTrue,
				})
				const podMessage = "no pod sandbox exists"
				if readyToStartContainers != nil {
					pod.Status.Conditions = append(pod.Status.Conditions, k8sv1.PodCondition{
						Type:   k8sv1.PodReadyToStartContainers,
						Status: *readyToStartContainers,
						// A stable KubeVirt reason is reported regardless of the pod's own
						// reason, so consumers watch one signal; only the message is forwarded.
						Reason:             "PodSandboxNotReady",
						Message:            podMessage,
						LastTransitionTime: metav1.NewTime(time.Now().Add(-notReadySince)),
					})
				}

				addVirtualMachine(vmi)
				addPod(pod)

				sanityExecute()

				notReadyCondition := MatchFields(IgnoreExtras, Fields{
					"Type":    Equal(virtv1.VirtualMachineInstanceReady),
					"Status":  Equal(k8sv1.ConditionFalse),
					"Reason":  Equal(kvcontroller.PodNotReadyToStartContainersReason),
					"Message": Equal(podMessage),
				})
				if expectReported {
					expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(notReadyCondition))
				} else {
					expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, Not(ContainElement(notReadyCondition)))
				}

				// Within the grace period the pod will not change again on its own, so the
				// VMI must schedule a single re-check; otherwise it must not.
				if expectReEnqueue {
					Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(1))
				} else {
					Expect(mockQueue.GetAddAfterEnqueueCount()).To(BeZero())
				}
			},
			Entry("reports once not ready past the grace period", time.Hour, new(k8sv1.ConditionFalse), true, false),
			Entry("does not report but re-checks while within the grace period", time.Duration(0), new(k8sv1.ConditionFalse), false, true),
			Entry("does not report when the kubelet omits the condition", time.Hour, nil, false, false),
			Entry("does not report once the pod is ready to start containers", time.Hour, new(k8sv1.ConditionTrue), false, false),
		)

		It("should report a generic message when the pod condition carries none", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Scheduling
			pod := newPodForVirtualMachine(vmi, k8sv1.PodPending)
			pod.Status.Conditions = append(pod.Status.Conditions,
				k8sv1.PodCondition{Type: k8sv1.PodScheduled, Status: k8sv1.ConditionTrue},
				k8sv1.PodCondition{
					Type:               k8sv1.PodReadyToStartContainers,
					Status:             k8sv1.ConditionFalse,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
					// No Message: exercise the fallback for kubelets that omit it.
				},
			)

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()

			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras, Fields{
				"Type":    Equal(virtv1.VirtualMachineInstanceReady),
				"Status":  Equal(k8sv1.ConditionFalse),
				"Reason":  Equal(kvcontroller.PodNotReadyToStartContainersReason),
				"Message": Equal("virt-launcher pod is not yet ready to start containers"),
			})))
		})

		It("should revert the Ready condition reason once the pod is ready to start containers", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Scheduling
			vmi.Status.Conditions = []virtv1.VirtualMachineInstanceCondition{{
				Type:   virtv1.VirtualMachineInstanceReady,
				Status: k8sv1.ConditionFalse,
				Reason: kvcontroller.PodNotReadyToStartContainersReason,
			}}
			pod := newPodForVirtualMachine(vmi, k8sv1.PodPending)
			pod.Status.Conditions = append(pod.Status.Conditions,
				k8sv1.PodCondition{Type: k8sv1.PodScheduled, Status: k8sv1.ConditionTrue},
				k8sv1.PodCondition{
					Type:               k8sv1.PodReadyToStartContainers,
					Status:             k8sv1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
				},
			)

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()

			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras, Fields{
				"Type":   Equal(virtv1.VirtualMachineInstanceReady),
				"Status": Equal(k8sv1.ConditionFalse),
				"Reason": Equal(virtv1.GuestNotRunningReason),
			})))
		})

		It("should measure the grace period from the pod creation time when the condition has no transition time", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Scheduling
			pod := newPodForVirtualMachine(vmi, k8sv1.PodPending)
			pod.CreationTimestamp = metav1.NewTime(time.Now())
			// False with no LastTransitionTime: grace falls back to the recent creation time
			// rather than reporting immediately.
			pod.Status.Conditions = append(pod.Status.Conditions,
				k8sv1.PodCondition{Type: k8sv1.PodScheduled, Status: k8sv1.ConditionTrue},
				k8sv1.PodCondition{Type: k8sv1.PodReadyToStartContainers, Status: k8sv1.ConditionFalse},
			)

			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()

			expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, Not(ContainElement(MatchFields(IgnoreExtras, Fields{
				"Type":   Equal(virtv1.VirtualMachineInstanceReady),
				"Reason": Equal(kvcontroller.PodNotReadyToStartContainersReason),
			}))))
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(1))
		})

		It("should add MigrationTransport to VMI status", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Scheduling
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			addVirtualMachine(vmi)
			addPod(pod)
			addActivePods(vmi, pod.UID, "")

			sanityExecute()
			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVmi.Status.MigrationTransport).To(Equal(virtv1.MigrationTransportUnix))
		})

		Context("should update pod annotations and labels", func() {
			var (
				initialAdditionalLauncherAnnotationsSync []string
				initialAdditionalLauncherLabelsSync      []string
			)

			BeforeEach(func() {
				initialAdditionalLauncherAnnotationsSync = controller.additionalLauncherAnnotationsSync
				initialAdditionalLauncherLabelsSync = controller.additionalLauncherLabelsSync
			})

			AfterEach(func() {
				controller.additionalLauncherAnnotationsSync = initialAdditionalLauncherAnnotationsSync
				controller.additionalLauncherLabelsSync = initialAdditionalLauncherLabelsSync
			})

			type testData struct {
				vmiAnnotations                    map[string]string
				podAnnotations                    map[string]string
				vmiLabels                         map[string]string
				podLabels                         map[string]string
				expectedPatch                     bool
				expectedAnnotations               map[string]string
				expectedLabels                    map[string]string
				additionalLauncherAnnotationsSync []string
				additionalLauncherLabelsSync      []string
			}
			const (
				wildcardAnnotationPrefix = "custom/wildcard-annotation/"
				wildcardLabelPrefix      = "custom/wildcard-label/"
			)
			DescribeTable("when VMI dynamic annotations and label sets changes", func(td *testData) {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running

				controller.additionalLauncherAnnotationsSync = td.additionalLauncherAnnotationsSync
				controller.additionalLauncherLabelsSync = td.additionalLauncherLabelsSync

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

				vmi.Labels = td.vmiLabels
				maps.Copy(vmi.Annotations, td.vmiAnnotations)
				maps.Copy(pod.Annotations, td.podAnnotations)
				maps.Copy(pod.Labels, td.podLabels)

				addVirtualMachine(vmi)
				addActivePods(vmi, pod.UID, "")
				addPod(pod)

				sanityExecute()

				updatedPod, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedPod.Annotations).To(BeEquivalentTo(td.expectedAnnotations))
				Expect(updatedPod.Labels).To(BeEquivalentTo(td.expectedLabels))
				if td.expectedPatch {
					Expect(kubeClient.Actions()).To(HaveLen(3)) // 0: create, 1: patch, 2: get
					Expect(kubeClient.Actions()[1].GetVerb()).To(Equal("patch"))
				} else {
					Expect(kubeClient.Actions()).To(HaveLen(2)) // 0: create, 1: get
				}
			},
				Entry("when VMI and pod labels differ",
					&testData{
						vmiLabels: map[string]string{
							virtv1.NodeNameLabel: "node2",
						},
						podLabels: map[string]string{
							virtv1.NodeNameLabel: "node1",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
							virtv1.NodeNameLabel:     "node2",
						},
						expectedPatch: true,
					},
				),
				Entry("when VMI and pod label are the same",
					&testData{
						vmiLabels: map[string]string{
							virtv1.NodeNameLabel: "node1",
						},
						podLabels: map[string]string{
							virtv1.NodeNameLabel: "node1",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
							virtv1.NodeNameLabel:     "node1",
						},
						expectedPatch: false,
					},
				),
				Entry("when POD label doesn't exist",
					&testData{
						vmiLabels: map[string]string{
							virtv1.NodeNameLabel: "node1",
						},
						podLabels: map[string]string{},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
							virtv1.NodeNameLabel:     "node1",
						},
						expectedPatch: true,
					},
				),
				Entry("when neither POD or VMI annotations and label exists",
					&testData{
						vmiLabels: map[string]string{},
						podLabels: map[string]string{},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
						},
						expectedPatch: false,
					},
				),
				Entry("when POD label exists and VMI does not",
					&testData{
						vmiLabels: map[string]string{},
						podLabels: map[string]string{
							virtv1.OutdatedLauncherImageLabel: "",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
						},
						expectedPatch: true,
					},
				),
				Entry("when VMI and pod annotations differ",
					&testData{
						vmiAnnotations: map[string]string{
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "false",
						},
						podAnnotations: map[string]string{
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "true",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":                                   "testvmi",
							descheduler.EvictOnlyAnnotation:                        "",
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "false",
						},
						expectedPatch: true,
					},
				),
				Entry("when VMI and pod annotations are the same",
					&testData{
						vmiAnnotations: map[string]string{
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "false",
						},
						podAnnotations: map[string]string{
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "false",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":                                   "testvmi",
							descheduler.EvictOnlyAnnotation:                        "",
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "false",
						},
						expectedPatch: false,
					},
				),
				Entry("when POD annotation doesn't exist",
					&testData{
						vmiAnnotations: map[string]string{
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "false",
						},
						podAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":                                   "testvmi",
							descheduler.EvictOnlyAnnotation:                        "",
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "false",
						},
						expectedPatch: true,
					},
				),
				Entry("when POD annotation exists and VMI does not",
					&testData{
						vmiAnnotations: map[string]string{},
						podAnnotations: map[string]string{
							"kubevirt.io/domain":                                   "testvmi",
							descheduler.EvictOnlyAnnotation:                        "",
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "false",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedPatch: true,
					},
				),
				Entry("when both annotations and labels differ between VMI and pod",
					&testData{
						vmiAnnotations: map[string]string{
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "false",
						},
						podAnnotations: map[string]string{
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "true",
						},
						vmiLabels: map[string]string{
							virtv1.NodeNameLabel: "node2",
						},
						podLabels: map[string]string{
							virtv1.NodeNameLabel: "node1",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
							virtv1.NodeNameLabel:     "node2",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":                                   "testvmi",
							descheduler.EvictOnlyAnnotation:                        "",
							descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction: "false",
						},
						expectedPatch: true,
					},
				),
				Entry("when VMI and pod custom annotations differ",
					&testData{
						vmiAnnotations: map[string]string{
							"custom/annotation": "false",
						},
						podAnnotations: map[string]string{
							"custom/annotation": "true",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
							"custom/annotation":             "false",
						},
						expectedPatch:                     true,
						additionalLauncherAnnotationsSync: []string{"custom/annotation"},
					},
				),
				Entry("when VMI and pod custom labels differ",
					&testData{
						vmiLabels: map[string]string{
							"custom/label": "node2",
						},
						podLabels: map[string]string{
							"custom/label": "node1",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
							"custom/label":           "node2",
						},
						expectedPatch:                true,
						additionalLauncherLabelsSync: []string{"custom/label"},
					},
				),
				Entry("when VMI and pod wildcard annotations differ",
					&testData{
						vmiAnnotations: map[string]string{
							wildcardAnnotationPrefix + "one": "value-one",
							wildcardAnnotationPrefix + "two": "value-two",
						},
						podAnnotations: map[string]string{
							wildcardAnnotationPrefix + "one": "stale",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":             "testvmi",
							descheduler.EvictOnlyAnnotation:  "",
							wildcardAnnotationPrefix + "one": "value-one",
							wildcardAnnotationPrefix + "two": "value-two",
						},
						expectedPatch:                     true,
						additionalLauncherAnnotationsSync: []string{wildcardAnnotationPrefix + "*"},
					},
				),
				Entry("when pod has wildcard annotations missing on VMI",
					&testData{
						vmiAnnotations: map[string]string{
							"kubevirt.io/domain": "testvmi",
						},
						podAnnotations: map[string]string{
							"kubevirt.io/domain":             "testvmi",
							descheduler.EvictOnlyAnnotation:  "",
							wildcardAnnotationPrefix + "one": "stale",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedPatch:                     true,
						additionalLauncherAnnotationsSync: []string{wildcardAnnotationPrefix + "*"},
					},
				),
				Entry("when VMI and pod wildcard labels differ",
					&testData{
						vmiLabels: map[string]string{
							wildcardLabelPrefix + "one": "nodeA",
							wildcardLabelPrefix + "two": "nodeB",
						},
						podLabels: map[string]string{
							wildcardLabelPrefix + "one": "nodeOld",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":               "virt-launcher",
							"kubevirt.io/created-by":    "1234",
							wildcardLabelPrefix + "one": "nodeA",
							wildcardLabelPrefix + "two": "nodeB",
						},
						expectedPatch:                true,
						additionalLauncherLabelsSync: []string{wildcardLabelPrefix + "*"},
					},
				),
				Entry("when pod has wildcard labels missing on VMI",
					&testData{
						vmiLabels: map[string]string{
							"kubevirt.io":        "virt-launcher",
							virtv1.NodeNameLabel: "node1",
						},
						podLabels: map[string]string{
							"kubevirt.io":               "virt-launcher",
							wildcardLabelPrefix + "one": "nodeOld",
							virtv1.NodeNameLabel:        "node1",
							"kubevirt.io/created-by":    "1234",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
							virtv1.NodeNameLabel:     "node1",
						},
						expectedPatch:                true,
						additionalLauncherLabelsSync: []string{wildcardLabelPrefix + "*"},
					},
				),
				Entry("when bare '*' annotation pattern is used it should be ignored",
					&testData{
						vmiAnnotations: map[string]string{
							"custom/something": "value",
						},
						podAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
						},
						expectedPatch:                     false,
						additionalLauncherAnnotationsSync: []string{"*"},
					},
				),
				Entry("when bare '*' label pattern is used it should be ignored",
					&testData{
						vmiLabels: map[string]string{
							"kubevirt.io":        "virt-launcher",
							"custom/some-label":  "value",
							virtv1.NodeNameLabel: "node1",
						},
						podLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							virtv1.NodeNameLabel:     "node1",
							"kubevirt.io/created-by": "1234",
						},
						expectedAnnotations: map[string]string{
							"kubevirt.io/domain":            "testvmi",
							descheduler.EvictOnlyAnnotation: "",
						},
						expectedLabels: map[string]string{
							"kubevirt.io":            "virt-launcher",
							"kubevirt.io/created-by": "1234",
							virtv1.NodeNameLabel:     "node1",
						},
						expectedPatch:                false,
						additionalLauncherLabelsSync: []string{"*"},
					},
				),
			)
		})

		Context("Velero backup hook annotations", func() {
			It("should remove Velero annotations when skip annotation is added to VMI", func() {
				controller.storageAnnotationsGenerator = storageannotations.NewGenerator(config)

				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				// Start without skip annotation so Velero annotations are generated
				delete(vmi.Annotations, velero.SkipHooksAnnotation)

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				// Start with Velero annotations on pod
				pod.Annotations[velero.PreBackupHookContainerAnnotation] = "compute"
				pod.Annotations[velero.PreBackupHookCommandAnnotation] = `["/usr/bin/virt-freezer", "--freeze", "--name", "testvmi", "--namespace", "default"]`
				pod.Annotations[velero.PreBackupHookTimeoutAnnotation] = "60s"
				pod.Annotations[velero.PostBackupHookContainerAnnotation] = "compute"
				pod.Annotations[velero.PostBackupHookCommandAnnotation] = `["/usr/bin/virt-freezer", "--unfreeze", "--name", "testvmi", "--namespace", "default"]`
				addVirtualMachine(vmi)
				addActivePods(vmi, pod.UID, "")
				addPod(pod)

				// Add skip annotation to VMI
				vmi.Annotations[velero.SkipHooksAnnotation] = "true"
				controller.vmiIndexer.Update(vmi)

				sanityExecute()

				updatedPod, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedPod.Annotations).ToNot(HaveKey(velero.PreBackupHookContainerAnnotation))
				Expect(updatedPod.Annotations).ToNot(HaveKey(velero.PreBackupHookCommandAnnotation))
				Expect(updatedPod.Annotations).ToNot(HaveKey(velero.PreBackupHookTimeoutAnnotation))
				Expect(updatedPod.Annotations).ToNot(HaveKey(velero.PostBackupHookContainerAnnotation))
				Expect(updatedPod.Annotations).ToNot(HaveKey(velero.PostBackupHookCommandAnnotation))
				// Other annotations should remain
				Expect(updatedPod.Annotations).To(HaveKeyWithValue("kubevirt.io/domain", "testvmi"))
			})

			It("should add Velero annotations when skip annotation is removed from VMI", func() {
				controller.storageAnnotationsGenerator = storageannotations.NewGenerator(config)

				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				vmi.Annotations[velero.SkipHooksAnnotation] = "true"

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

				addVirtualMachine(vmi)
				addActivePods(vmi, pod.UID, "")
				addPod(pod)

				// Remove skip annotation from VMI
				delete(vmi.Annotations, velero.SkipHooksAnnotation)
				controller.vmiIndexer.Update(vmi)

				sanityExecute()

				updatedPod, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedPod.Annotations).To(HaveKeyWithValue(velero.PreBackupHookContainerAnnotation, "compute"))
				Expect(updatedPod.Annotations).To(HaveKey(velero.PreBackupHookCommandAnnotation))
				Expect(updatedPod.Annotations).To(HaveKeyWithValue(velero.PreBackupHookTimeoutAnnotation, "60s"))
				Expect(updatedPod.Annotations).To(HaveKeyWithValue(velero.PostBackupHookContainerAnnotation, "compute"))
				Expect(updatedPod.Annotations).To(HaveKey(velero.PostBackupHookCommandAnnotation))
				Expect(updatedPod.Annotations).To(HaveKeyWithValue(velero.PostBackupHookTimeoutAnnotation, "60s"))
			})

			It("should not patch pod when Velero annotations are already in sync", func() {
				controller.storageAnnotationsGenerator = storageannotations.NewGenerator(config)

				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				// Remove skip annotation so Velero annotations are generated
				delete(vmi.Annotations, velero.SkipHooksAnnotation)

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				// Pod already has the expected Velero annotations
				pod.Annotations[velero.PreBackupHookContainerAnnotation] = "compute"
				pod.Annotations[velero.PreBackupHookCommandAnnotation] = `["/usr/bin/virt-freezer", "--freeze", "--name", "testvmi", "--namespace", "default"]`
				pod.Annotations[velero.PreBackupHookTimeoutAnnotation] = "60s"
				pod.Annotations[velero.PostBackupHookContainerAnnotation] = "compute"
				pod.Annotations[velero.PostBackupHookCommandAnnotation] = `["/usr/bin/virt-freezer", "--unfreeze", "--name", "testvmi", "--namespace", "default"]`
				pod.Annotations[velero.PostBackupHookTimeoutAnnotation] = "60s"

				addVirtualMachine(vmi)
				addActivePods(vmi, pod.UID, "")
				addPod(pod)

				sanityExecute()

				// Verify no patch action occurred
				patchActions := 0
				for _, action := range kubeClient.Actions() {
					if action.GetVerb() == "patch" {
						patchActions++
					}
				}
				Expect(patchActions).To(Equal(0), "Expected no patch actions but found %d", patchActions)
			})
		})

		Context("Descheduler annotations", func() {
			It("should add eviction-in-progress annotation in case of VMI marked for eviction", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				vmi.Status.EvacuationNodeName = "test"
				vmi.Status.NodeName = "test"

				sourcePod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				sourcePod.Spec.NodeName = "test"
				addActivePods(vmi, sourcePod.UID, "")

				targetPod := sourcePod.DeepCopy()
				targetPod.Name = "targetfailure"
				targetPod.UID = "123-123-123-123"
				targetPod.Spec.NodeName = "someothernode"

				Expect(sourcePod.Annotations).ToNot(HaveKey(descheduler.EvictionInProgressAnnotation))
				Expect(targetPod.Annotations).ToNot(HaveKey(descheduler.EvictionInProgressAnnotation))

				addVirtualMachine(vmi)
				addPod(sourcePod)
				addPod(targetPod)

				sanityExecute()

				By("Checking that the source/active pod is correctly annotated")
				updatedSourcePod, err := kubeClient.CoreV1().Pods(sourcePod.Namespace).Get(context.Background(), sourcePod.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedSourcePod.Annotations).To(HaveKey(descheduler.EvictionInProgressAnnotation))

				By("Checking that a migration target pod is not annotated to prevent double counting")
				updatedTargetPod, err := kubeClient.CoreV1().Pods(targetPod.Namespace).Get(context.Background(), targetPod.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedTargetPod.Annotations).ToNot(HaveKey(descheduler.EvictionInProgressAnnotation))
			})

			It("should remove eviction-in-progress annotation in case of VMI not marked for eviction", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				vmi.Status.EvacuationNodeName = ""

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				pod.ObjectMeta.Annotations[descheduler.EvictionInProgressAnnotation] = "kubevirt"
				addActivePods(vmi, pod.UID, "")
				addVirtualMachine(vmi)
				addPod(pod)

				sanityExecute()

				updatedPod, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedPod.Annotations).ToNot(HaveKey(descheduler.EvictionInProgressAnnotation))
			})
		})

		Context("Eviction condition", func() {
			It("should set VirtualMachineInstanceEvictionRequested condition when VMI is marked for eviction", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				vmi.Status.EvacuationNodeName = "test"
				vmi.Status.NodeName = "test"

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				addActivePods(vmi, pod.UID, "")
				addVirtualMachine(vmi)
				addPod(pod)

				sanityExecute()

				updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedVmi).To(matcher.HaveConditionTrueWithReason(virtv1.VirtualMachineInstanceEvictionRequested, virtv1.VirtualMachineInstanceReasonEvictionRequested))
			})

			It("should remove VirtualMachineInstanceEvictionRequested condition when VMI is not marked for eviction", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				vmi.Status.EvacuationNodeName = ""

				// Add the condition first
				kvcontroller.NewVirtualMachineInstanceConditionManager().UpdateCondition(vmi, &virtv1.VirtualMachineInstanceCondition{
					Type:    virtv1.VirtualMachineInstanceEvictionRequested,
					Status:  k8sv1.ConditionTrue,
					Reason:  virtv1.VirtualMachineInstanceReasonEvictionRequested,
					Message: "VMI is marked for eviction",
				})

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				addActivePods(vmi, pod.UID, "")
				addVirtualMachine(vmi)
				addPod(pod)

				sanityExecute()

				updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedVmi).To(matcher.HaveConditionMissingOrFalse(virtv1.VirtualMachineInstanceEvictionRequested))
			})

			It("should not set VirtualMachineInstanceEvictionRequested condition when VMI is not marked for eviction", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				vmi.Status.EvacuationNodeName = ""

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				addActivePods(vmi, pod.UID, "")
				addVirtualMachine(vmi)
				addPod(pod)

				sanityExecute()

				updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedVmi).To(matcher.HaveConditionMissingOrFalse(virtv1.VirtualMachineInstanceEvictionRequested))
			})
		})

		DescribeTable("should set VirtualMachineUnpaused=False pod condition when VMI is paused", func(currUnpausedStatus k8sv1.ConditionStatus) {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Running
			kvcontroller.NewVirtualMachineInstanceConditionManager().UpdateCondition(vmi, &virtv1.VirtualMachineInstanceCondition{
				Type:   virtv1.VirtualMachineInstancePaused,
				Status: k8sv1.ConditionTrue,
			})

			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			addActivePods(vmi, pod.UID, "")
			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()

			updatedPod, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedPod.Status.Conditions).To(ContainElement(MatchFields(IgnoreExtras,
				Fields{
					"Type":   Equal(virtv1.VirtualMachineUnpaused),
					"Status": Equal(k8sv1.ConditionFalse),
				})),
			)
		},
			Entry("when VirtualMachineUnpaused=True", k8sv1.ConditionTrue),
			Entry("when VirtualMachineUnpaused condition is unset", k8sv1.ConditionUnknown),
		)

		DescribeTable("should set VirtualMachineUnpaused=True pod condition when VMI is not paused", func(currUnpausedStatus k8sv1.ConditionStatus) {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Running
			kvcontroller.NewVirtualMachineInstanceConditionManager().RemoveCondition(vmi, virtv1.VirtualMachineInstancePaused)

			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			addActivePods(vmi, pod.UID, "")
			addVirtualMachine(vmi)
			addPod(pod)

			sanityExecute()

			updatedPod, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedPod.Status.Conditions).To(ContainElement(MatchFields(IgnoreExtras,
				Fields{
					"Type":   Equal(virtv1.VirtualMachineUnpaused),
					"Status": Equal(k8sv1.ConditionTrue),
				})),
			)
		},
			Entry("when VirtualMachineUnpaused=True", k8sv1.ConditionTrue),
			Entry("when VirtualMachineUnpaused condition is unset", k8sv1.ConditionUnknown),
		)

		Context("with memory hotplug enabled", func() {
			It("should add MemoryChange condition when guest memory changes", func() {
				currentGuestMemory := resource.MustParse("128Mi")
				requestedGuestMemory := resource.MustParse("512Mi")

				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				vmi.Status.Memory = &virtv1.MemoryStatus{
					GuestAtBoot:    &currentGuestMemory,
					GuestCurrent:   &currentGuestMemory,
					GuestRequested: &currentGuestMemory,
				}
				vmi.Spec.Domain.Memory = &virtv1.Memory{
					Guest:    &requestedGuestMemory,
					MaxGuest: &requestedGuestMemory,
				}

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				addActivePods(vmi, pod.UID, "")

				addVirtualMachine(vmi)
				addPod(pod)

				sanityExecute()
				expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, ContainElement(MatchFields(IgnoreExtras,
					Fields{
						"Type":   BeEquivalentTo(virtv1.VirtualMachineInstanceMemoryChange),
						"Status": Equal(k8sv1.ConditionTrue),
					})),
				)
			})

			It("should store guestMemoryOverheadRatio if used during memory hotplug", func() {
				currentGuestMemory := resource.MustParse("128Mi")
				requestedGuestMemory := resource.MustParse("512Mi")

				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				vmi.Status.Memory = &virtv1.MemoryStatus{
					GuestCurrent: &currentGuestMemory,
				}
				vmi.Spec.Domain.Memory = &virtv1.Memory{
					Guest:    &requestedGuestMemory,
					MaxGuest: &requestedGuestMemory,
				}
				kvCR := testutils.GetFakeKubeVirtClusterConfig(kvStore)
				overheadRatio := "2"
				kvCR.Spec.Configuration.AdditionalGuestMemoryOverheadRatio = &overheadRatio
				testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvCR)

				controller.syncMemoryHotplug(vmi)

				Expect(vmi.Labels).To(HaveKeyWithValue(virtv1.MemoryHotplugOverheadRatioLabel, overheadRatio))
			})

			It("should update memory overhead in VMI status from pod annotation", func() {
				memoryQuantity := resource.NewQuantity(256*1024*1024, resource.BinarySI) // 256Mi
				memory := strconv.FormatInt(memoryQuantity.Value(), 10)

				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				pod.Annotations[virtv1.MemoryOverheadAnnotationBytes] = memory

				controller.updateMemoryOverheadStatusFromPod(vmi, pod)

				Expect(vmi.Status.Memory).ToNot(BeNil(), "Memory status should be populated")
				Expect(vmi.Status.Memory.MemoryOverhead).ToNot(BeNil(), "MemoryOverhead should be set")
				Expect(vmi.Status.Memory.MemoryOverhead.Value()).To(Equal(memoryQuantity.Value()), "MemoryOverhead should match annotation value")
			})

			It("should not update memory overhead if pod annotation is missing", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				delete(pod.Annotations, virtv1.MemoryOverheadAnnotationBytes)

				controller.updateMemoryOverheadStatusFromPod(vmi, pod)

				Expect(vmi.Status.Memory).To(BeNil(), "Memory status should remain nil")
			})
		})
	})

	Context("hotplug volume", func() {
		It("Should find vmi, from virt-launcher pod", func() {
			vmi := newPendingVirtualMachine("testvmi")
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			controllerRef := metav1.GetControllerOf(pod)
			addVirtualMachine(vmi)

			result := controller.resolveControllerRef(k8sv1.NamespaceDefault, controllerRef)
			Expect(equality.Semantic.DeepEqual(result, vmi)).To(BeTrue(), "result: %v, should equal %v", result, vmi)
		})

		It("Should find vmi, from attachment pod", func() {
			vmi := newPendingVirtualMachine("testvmi")
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			attachmentPod := newPodForVirtlauncher(pod, "hp-test", "abcd", k8sv1.PodRunning)
			controllerRef := metav1.GetControllerOf(attachmentPod)
			addVirtualMachine(vmi)
			addPod(pod)

			result := controller.resolveControllerRef(k8sv1.NamespaceDefault, controllerRef)
			Expect(equality.Semantic.DeepEqual(result, vmi)).To(BeTrue(), "result: %v, should equal %v", result, vmi)
		})

		It("DeleteAllAttachmentPods should return success if no virt launcher pod exists", func() {
			vmi := newPendingVirtualMachine("testvmi")
			addVirtualMachine(vmi)
			err := controller.deleteAllAttachmentPods(vmi)
			Expect(err).ToNot(HaveOccurred())
		})

		It("DeleteAllAttachmentPods should return success if there are no attachment pods", func() {
			vmi := newPendingVirtualMachine("testvmi")
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)
			err := controller.deleteAllAttachmentPods(vmi)
			Expect(err).ToNot(HaveOccurred())
		})

		It("DeleteAllAttachmentPods should return success if there are attachment pods", func() {
			vmi := newPendingVirtualMachine("testvmi")
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			attachmentPod1 := newPodForVirtlauncher(virtlauncherPod, "pod1", "abcd", k8sv1.PodRunning)
			attachmentPod2 := newPodForVirtlauncher(virtlauncherPod, "pod2", "efgh", k8sv1.PodRunning)
			attachmentPod3 := newPodForVirtlauncher(virtlauncherPod, "pod3", "ilmn", k8sv1.PodRunning)
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)
			addPod(attachmentPod1)
			addPod(attachmentPod2)
			addPod(attachmentPod3)
			err := controller.deleteAllAttachmentPods(vmi)
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
			Expect(err).ToNot(HaveOccurred())
			expectPodDoesNotExist(attachmentPod3.Namespace, attachmentPod3.Name)
			expectPodDoesNotExist(attachmentPod1.Namespace, attachmentPod1.Name)
			expectPodDoesNotExist(attachmentPod2.Namespace, attachmentPod2.Name)
		})

		It("CreateAttachmentPodTemplate should return error if volume is not DV or PVC", func() {
			vmi := newPendingVirtualMachine("testvmi")
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)
			invalidVolume := &virtv1.Volume{
				Name: "fake",
				VolumeSource: virtv1.VolumeSource{
					ConfigMap: &virtv1.ConfigMapVolumeSource{},
				},
			}
			pod, err := controller.createAttachmentPodTemplate(vmi, virtlauncherPod, []*virtv1.Volume{invalidVolume})
			Expect(pod).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("CreateAttachmentPodTemplate should return error if volume has PVC that doesn't exist", func() {
			vmi := newPendingVirtualMachine("testvmi")
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)
			nopvcVolume := &virtv1.Volume{
				Name: "nopvc",
				VolumeSource: virtv1.VolumeSource{
					PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "noclaim",
						},
					},
				},
			}
			pod, err := controller.createAttachmentPodTemplate(vmi, virtlauncherPod, []*virtv1.Volume{nopvcVolume})
			Expect(pod).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("CreateAttachmentPodTemplate should create a pod template if DV of owning PVC is ready", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.SelinuxContext = "system_u:system_r:container_file_t:s0:c1,c2"
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pvc := newHotplugPVC("test-dv", vmi.Namespace, k8sv1.ClaimBound)
			addDataVolumePVC(pvc)
			dv := &cdiv1.DataVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dv",
					Namespace: vmi.Namespace,
				},
				Status: cdiv1.DataVolumeStatus{
					Phase: cdiv1.Succeeded,
				},
			}
			addDataVolume(dv)
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)
			volume := &virtv1.Volume{
				Name: "test-pvc-volume",
				VolumeSource: virtv1.VolumeSource{
					DataVolume: &virtv1.DataVolumeSource{
						Name: "test-dv",
					},
					PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "test-dv",
						},
					},
				},
			}
			pod, err := controller.createAttachmentPodTemplate(vmi, virtlauncherPod, []*virtv1.Volume{volume})
			Expect(err).ToNot(HaveOccurred())
			Expect(pod.GenerateName).To(Equal("hp-volume-"))
			found := false
			for _, podVolume := range pod.Spec.Volumes {
				if volume.Name == podVolume.Name {
					found = true
				}
			}
			Expect(found).To(BeTrue())
		})

		makePodWithVirtlauncher := func(virtlauncherPod *k8sv1.Pod, indexes ...int) []*k8sv1.Pod {
			res := make([]*k8sv1.Pod, 0)
			pod := newPodForVirtlauncher(virtlauncherPod, "test-pod", "abcd", k8sv1.PodRunning)
			pod.Spec.Volumes = make([]k8sv1.Volume, 0)
			pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
				Name: "emptydir",
				VolumeSource: k8sv1.VolumeSource{
					EmptyDir: &k8sv1.EmptyDirVolumeSource{},
				},
			})
			pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
				Name: "token",
				VolumeSource: k8sv1.VolumeSource{
					Secret: &k8sv1.SecretVolumeSource{},
				},
			})
			for _, index := range indexes {
				pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
					Name: fmt.Sprintf("volume%d", index),
					VolumeSource: k8sv1.VolumeSource{
						PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: fmt.Sprintf("claim%d", index),
						},
					},
				})
				pod.Status.ContainerStatuses = []k8sv1.ContainerStatus{
					{
						Ready: true,
					},
				}
				res = append(res, pod)
			}
			return res
		}

		makePods := func(indexes ...int) []*k8sv1.Pod {
			vmi := newPendingVirtualMachine("testvmi")
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			return makePodWithVirtlauncher(virtlauncherPod, indexes...)
		}

		// Mutating admission webhooks (e.g. Dynatrace) can inject extra
		// non-PVC volumes into attachment pods.
		injectedVolumes := []k8sv1.Volume{
			{
				Name:         "injected-emptydir",
				VolumeSource: k8sv1.VolumeSource{EmptyDir: &k8sv1.EmptyDirVolumeSource{}},
			},
			{
				Name: "injected-configmap",
				VolumeSource: k8sv1.VolumeSource{ConfigMap: &k8sv1.ConfigMapVolumeSource{
					LocalObjectReference: k8sv1.LocalObjectReference{Name: "injected-config"},
				}},
			},
		}

		makePodWithInjectedVolumes := func(index int) *k8sv1.Pod {
			pod := makePods(index)[0]
			pod.Spec.Volumes = append(pod.Spec.Volumes, injectedVolumes...)
			return pod
		}

		makePodsWithDeletion := func(indexes ...int) []*k8sv1.Pod {
			attachmentPods := makePods(indexes...)
			for _, pod := range attachmentPods {
				pod.DeletionTimestamp = new(metav1.Now())
			}
			return attachmentPods
		}

		makeVolumes := func(indexes ...int) []*virtv1.Volume {
			res := make([]*virtv1.Volume, 0)
			for _, index := range indexes {
				res = append(res, &virtv1.Volume{
					Name: fmt.Sprintf("volume%d", index),
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
								ClaimName: fmt.Sprintf("claim%d", index),
							},
						},
					},
				})
			}
			return res
		}

		makeVolumesWithMemoryDump := func(total int, indexes ...int) []*virtv1.Volume {
			res := make([]*virtv1.Volume, 0)
			for i := range total {
				memoryDump := false
				for _, index := range indexes {
					if i == index {
						memoryDump = true
						res = append(res, &virtv1.Volume{
							Name: fmt.Sprintf("volume%d", index),
							VolumeSource: virtv1.VolumeSource{
								MemoryDump: testutils.NewFakeMemoryDumpSource(fmt.Sprintf("claim%d", i)),
							},
						})
					}
				}
				if !memoryDump {
					res = append(res, &virtv1.Volume{
						Name: fmt.Sprintf("volume%d", i),
						VolumeSource: virtv1.VolumeSource{
							PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
								PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
									ClaimName: fmt.Sprintf("claim%d", i),
								},
							},
						},
					})
				}
			}
			return res
		}

		makeK8sVolumes := func(indexes ...int) []k8sv1.Volume {
			res := make([]k8sv1.Volume, 0)
			for _, index := range indexes {
				res = append(res, k8sv1.Volume{
					Name: fmt.Sprintf("volume%d", index),
					VolumeSource: k8sv1.VolumeSource{
						PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: fmt.Sprintf("claim%d", index),
						},
					},
				})
			}
			return res
		}

		makeVolumeStatuses := func() []virtv1.VolumeStatus {
			volumeStatuses := make([]virtv1.VolumeStatus, 0)
			volumeStatuses = append(volumeStatuses, virtv1.VolumeStatus{
				Name: "test-volume",
				HotplugVolume: &virtv1.HotplugVolumeStatus{
					AttachPodName: "attach-pod",
					AttachPodUID:  "abcd",
				},
			})
			volumeStatuses = append(volumeStatuses, virtv1.VolumeStatus{
				Name:          "test-volume2",
				HotplugVolume: &virtv1.HotplugVolumeStatus{},
			})
			return volumeStatuses
		}

		DescribeTable("should determine if status contains the volume including a pod", func(volumeStatuses []virtv1.VolumeStatus, volume *virtv1.Volume, expected bool) {
			res := controller.volumeStatusContainsVolumeAndPod(volumeStatuses, volume)
			Expect(res).To(Equal(expected))
		},
			Entry("should return true if the volume with pod is in the status", makeVolumeStatuses(), &virtv1.Volume{
				Name: "test-volume",
			}, true),
			Entry("should return false if the volume with pod is in the status", makeVolumeStatuses(), &virtv1.Volume{
				Name: "test-volume2",
			}, false),
		)

		preparePVC := func(indexes ...int) {
			for _, index := range indexes {
				pvc := newHotplugPVC(fmt.Sprintf("claim%d", index), k8sv1.NamespaceDefault, k8sv1.ClaimBound)
				dv := &cdiv1.DataVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("claim%d", index),
						Namespace: k8sv1.NamespaceDefault,
					},
					Status: cdiv1.DataVolumeStatus{
						Phase: cdiv1.Succeeded,
					},
				}

				addDataVolume(dv)
				addDataVolumePVC(pvc)
			}
		}

		DescribeTable("handleHotplugVolumes should properly react to input", func(hotplugVolumes []*virtv1.Volume, hotplugAttachmentPods []*k8sv1.Pod, createPodReaction func(*k8sv1.Pod, ...int), pvcFunc func(...int), pvcIndexes []int, orgStatus []virtv1.VolumeStatus, expectedEvent string, expectedErr common.SyncError) {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.VolumeStatus = orgStatus
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			pvcFunc(pvcIndexes...)
			datavolumes := []*cdiv1.DataVolume{}
			for _, volume := range hotplugVolumes {
				datavolumes = append(datavolumes, &cdiv1.DataVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: volume.Name,
					},
					Status: cdiv1.DataVolumeStatus{
						Phase: cdiv1.Succeeded,
					},
				})
			}
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)
			if createPodReaction != nil {
				createPodReaction(virtlauncherPod, pvcIndexes...)
			}
			syncError := controller.handleHotplugVolumes(hotplugVolumes, hotplugAttachmentPods, vmi, virtlauncherPod, datavolumes)
			if expectedErr != nil {
				Expect(syncError).To(BeEquivalentTo(expectedErr))
			} else {
				Expect(syncError).ToNot(HaveOccurred())
			}
			if expectedEvent != "" {
				testutils.ExpectEvent(recorder, expectedEvent)
			}
		},
			Entry("when volumes and pods match, the status should remain the same",
				makeVolumes(1),
				makePods(1),
				nil,
				preparePVC,
				[]int{1},
				makeVolumeStatuses(),
				"",
				nil),
		)

		DescribeTable("needsHandleHotplug", func(hotplugVolumes []*virtv1.Volume, hotplugAttachmentPods []*k8sv1.Pod, expected bool) {
			res := needsHandleHotplug(hotplugVolumes, hotplugAttachmentPods)
			Expect(res).To(Equal(expected))
		},
			Entry("should return false if volumes and attachmentpods are empty", makeVolumes(), makePods(), false),
			Entry("should return false if volumes and attachmentpods match", makeVolumes(1), makePods(1), false),
			Entry("should return true if volumes > attachmentpods", makeVolumes(1, 2), makePods(1), true),
			Entry("should return true if volumes < attachmentpods", makeVolumes(1), makePods(1, 2), true),
			Entry("should return true if len(volumes) == len(attachmentpods), but contents differ", makeVolumes(1, 3), makePods(1, 2), true),
		)

		DescribeTable("virtlauncherAttachmentPods", func(podCount int) {
			vmi := newPendingVirtualMachine("testvmi")
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			for i := range podCount {
				attachmentPod := newPodForVirtlauncher(virtlauncherPod, fmt.Sprintf("test-pod%d", i), fmt.Sprintf("abcd%d", i), k8sv1.PodRunning)
				Expect(controller.podIndexer.Add(attachmentPod)).To(Succeed())
			}
			// Add some non owned pods.
			for i := range 5 {
				pod := &k8sv1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("unowned-test-pod%d", i),
						Namespace: vmi.Namespace,
					},
					Status: k8sv1.PodStatus{
						Phase: k8sv1.PodRunning,
					},
				}
				Expect(controller.podIndexer.Add(pod)).To(Succeed())
			}
			otherPod := &k8sv1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "owning-test-pod",
					Namespace: vmi.Namespace,
					UID:       "something",
				},
				Status: k8sv1.PodStatus{
					Phase: k8sv1.PodRunning,
				},
			}
			Expect(controller.podIndexer.Add(otherPod)).To(Succeed())
			for i := 10; i < 10+podCount; i++ {
				attachmentPod := newPodForVirtlauncher(otherPod, fmt.Sprintf("test-pod%d", i), fmt.Sprintf("abcde%d", i), k8sv1.PodRunning)
				Expect(controller.podIndexer.Add(attachmentPod)).To(Succeed())
			}

			res, err := kvcontroller.AttachmentPods(virtlauncherPod, controller.podIndexer)
			Expect(err).ToNot(HaveOccurred())
			Expect(res).To(HaveLen(podCount))
		},
			Entry("should return number (0) of pods passed in", 0),
			Entry("should return number (1) of pods passed in", 1),
			Entry("should return number (2) of pods passed in", 2),
		)

		DescribeTable("getHotplugVolumes", func(virtlauncherVolumes []k8sv1.Volume, vmiVolumes []*virtv1.Volume, expectedIndexes ...int) {
			vmi := newPendingVirtualMachine("testvmi")
			for _, volume := range vmiVolumes {
				vmi.Spec.Volumes = append(vmi.Spec.Volumes, *volume)
			}
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			virtlauncherPod.Spec.Volumes = virtlauncherVolumes
			res := storagetypes.GetHotplugVolumes(vmi, virtlauncherPod)
			Expect(res).To(HaveLen(len(expectedIndexes)))
			for _, index := range expectedIndexes {
				found := false
				for _, volume := range res {
					if volume.Name == fmt.Sprintf("volume%d", index) {
						found = true
					}
				}
				Expect(found).To(BeTrue())
			}
		},
			Entry("should return no volumes if vmi and virtlauncher have no volumes", makeK8sVolumes(), makeVolumes()),
			Entry("should return a volume if vmi has one more than virtlauncher", makeK8sVolumes(), makeVolumes(1), 1),
			Entry("should return a volume if vmi has one more than virtlauncher, with matching volumes", makeK8sVolumes(1, 3), makeVolumes(1, 2, 3), 2),
			Entry("should return multiple volumes if vmi has multiple more than virtlauncher, with matching volumes", makeK8sVolumes(1, 3), makeVolumes(1, 2, 3, 4, 5), 2, 4, 5),
			Entry("should return a memory dump volume if vmi has memory dump volume not on virtlauncher", makeK8sVolumes(0, 2), makeVolumesWithMemoryDump(3, 1), 1),
		)

		truncateSprintf := func(str string, args ...any) string {
			n := strings.Count(str, "%d")
			return fmt.Sprintf(str, args[:n]...)
		}

		makeVolumeStatusesForUpdateWithMessage := func(podName, podUID string, phase virtv1.VolumePhase, message, reason string, indexes ...int) []virtv1.VolumeStatus {
			res := make([]virtv1.VolumeStatus, 0)
			for _, index := range indexes {
				res = append(res, virtv1.VolumeStatus{
					Name: fmt.Sprintf("volume%d", index),
					HotplugVolume: &virtv1.HotplugVolumeStatus{
						AttachPodName: truncateSprintf(podName, index),
						AttachPodUID:  types.UID(truncateSprintf(podUID, index)),
					},
					Phase:   phase,
					Message: truncateSprintf(message, index, index),
					Reason:  reason,
					PersistentVolumeClaimInfo: &virtv1.PersistentVolumeClaimInfo{
						ClaimName: fmt.Sprintf("claim%d", index),
						AccessModes: []k8sv1.PersistentVolumeAccessMode{
							k8sv1.ReadOnlyMany,
						},
						FilesystemOverhead: new(storagetypes.DefaultFSOverhead),
					},
				})
			}
			return res
		}

		makeVolumeStatusesForUpdateWithMemoryDump := func(dumpIndex int, indexes ...int) []virtv1.VolumeStatus {
			res := makeVolumeStatusesForUpdateWithMessage("", "", virtv1.VolumeBound, "PVC is in phase Bound", kvcontroller.PVCNotReadyReason, indexes...)
			res[dumpIndex].MemoryDumpVolume = &virtv1.DomainMemoryDumpInfo{
				ClaimName: fmt.Sprintf("volume%d", dumpIndex),
			}
			return res
		}

		makeVolumeStatusesForUpdate := func(indexes ...int) []virtv1.VolumeStatus {
			return makeVolumeStatusesForUpdateWithMessage("test-pod", "abcd", virtv1.HotplugVolumeAttachedToNode, "Created hotplug attachment pod test-pod, for volume volume%d", kvcontroller.SuccessfulCreatePodReason, indexes...)
		}

		makeDetachVolumeStatus := func(indexes ...int) []virtv1.VolumeStatus {
			return makeVolumeStatusesForUpdateWithMessage("test-pod", "abcd", virtv1.HotplugVolumeDetaching, "Deleted hotplug attachment pod test-pod, for volume%d", kvcontroller.SuccessfulDeletePodReason, indexes...)
		}

		DescribeTable("updateVolumeStatus", func(oldStatus []virtv1.VolumeStatus, specVolumes []*virtv1.Volume, podIndexes []int, pvcIndexes []int, expectedStatus []virtv1.VolumeStatus, expectedEvents []string) {
			vmi := newPendingVirtualMachine("testvmi")
			volumes := make([]virtv1.Volume, 0)
			for _, volume := range specVolumes {
				volumes = append(volumes, *volume)
			}
			vmi.Spec.Volumes = volumes
			vmi.Status.VolumeStatus = oldStatus
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			attachmentPods := makePodWithVirtlauncher(virtlauncherPod, podIndexes...)

			for _, pod := range attachmentPods {
				pod.DeletionTimestamp = new(metav1.Now())
				Expect(controller.podIndexer.Add(pod)).To(Succeed())
			}
			for _, pvcIndex := range pvcIndexes {
				pvc := newHotplugPVC(fmt.Sprintf("claim%d", pvcIndex), k8sv1.NamespaceDefault, k8sv1.ClaimBound)
				Expect(controller.pvcIndexer.Add(pvc)).To(Succeed())
			}

			err := controller.updateVolumeStatus(vmi, virtlauncherPod, nil)
			testutils.ExpectEvents(recorder, expectedEvents...)
			Expect(err).ToNot(HaveOccurred())
			Expect(equality.Semantic.DeepEqual(expectedStatus, vmi.Status.VolumeStatus)).To(BeTrue(), "status: %v, expected: %v", vmi.Status.VolumeStatus, expectedStatus)
		},
			Entry("should not update volume status, if no volumes changed",
				makeVolumeStatusesForUpdate(),
				makeVolumes(),
				[]int{},
				[]int{},
				makeVolumeStatusesForUpdate(),
				[]string{}),
			Entry("should update volume status, if a new volume is added, and pod exists",
				makeVolumeStatusesForUpdate(),
				makeVolumes(0),
				[]int{0},
				[]int{0},
				makeVolumeStatusesForUpdateWithMessage("", "", virtv1.VolumeBound, "PVC is in phase Bound", kvcontroller.PVCNotReadyReason, 0),
				[]string{}),
			Entry("should update volume status, if a new volume is added, and pod does not exist",
				makeVolumeStatusesForUpdate(),
				makeVolumes(0),
				[]int{},
				[]int{0},
				makeVolumeStatusesForUpdateWithMessage("", "", virtv1.VolumeBound, "PVC is in phase Bound", kvcontroller.PVCNotReadyReason, 0),
				[]string{}),
			Entry("should update volume status, if a existing volume is changed, and pod does not exist",
				makeVolumeStatusesForUpdateWithMessage("", "", virtv1.VolumePending, "PVC is in phase Pending", kvcontroller.PVCNotReadyReason, 0),
				makeVolumes(0),
				[]int{},
				[]int{0},
				makeVolumeStatusesForUpdateWithMessage("", "", virtv1.VolumeBound, "PVC is in phase Bound", kvcontroller.PVCNotReadyReason, 0),
				[]string{}),
			Entry("should keep status, if volume removed and if pod still exists",
				makeVolumeStatusesForUpdate(0),
				makeVolumes(),
				[]int{0},
				[]int{0},
				makeVolumeStatusesForUpdateWithMessage("test-pod", "abcd", virtv1.HotplugVolumeDetaching, "Deleted hotplug attachment pod test-pod, for volume volume0", kvcontroller.SuccessfulDeletePodReason, 0),
				[]string{kvcontroller.SuccessfulDeletePodReason}),
			Entry("should update volume status, if volume gets stuck in Detaching state due to it being removed and re-added",
				makeDetachVolumeStatus(),
				makeVolumes(0),
				[]int{0},
				[]int{0},
				makeVolumeStatusesForUpdateWithMessage("", "", virtv1.VolumeBound, "PVC is in phase Bound", kvcontroller.PVCNotReadyReason, 0),
				[]string{}),
			Entry("should keep status and not update phase if volume is still Ready",
				makeVolumeStatusesForUpdateWithMessage("", "", virtv1.VolumeReady, "", "", 0),
				makeVolumes(),
				[]int{0},
				[]int{0},
				makeVolumeStatusesForUpdateWithMessage("test-pod", "abcd", virtv1.VolumeReady, "", "", 0),
				[]string{}),
			Entry("should keep status and not update phase if volume is still mounted",
				makeVolumeStatusesForUpdateWithMessage("", "", virtv1.HotplugVolumeMounted, "", "", 0),
				makeVolumes(),
				[]int{0},
				[]int{0},
				makeVolumeStatusesForUpdateWithMessage("test-pod", "abcd", virtv1.HotplugVolumeMounted, "", "", 0),
				[]string{}),
			Entry("should remove volume status, if volume is removed and pod is gone",
				makeVolumeStatusesForUpdate(0),
				makeVolumes(),
				[]int{},
				[]int{},
				makeVolumeStatusesForUpdate(),
				[]string{}),
			Entry("should update volume status with memory dump, if a new memory dump volume is added",
				makeVolumeStatusesForUpdate(),
				makeVolumesWithMemoryDump(1, 0),
				[]int{0},
				[]int{0},
				makeVolumeStatusesForUpdateWithMemoryDump(0, 0),
				[]string{}),
		)

		DescribeTable("Should properly calculate if it needs to handle hotplug volumes", func(hotplugVolumes []*virtv1.Volume, attachmentPods []*k8sv1.Pod, match gomegaTypes.GomegaMatcher) {
			Expect(needsHandleHotplug(hotplugVolumes, attachmentPods)).To(match)
		},
			Entry("nil volumes, nil attachmentPods", nil, nil, BeFalse()),
			Entry("empty volumes, empty attachmentPods", []*virtv1.Volume{}, []*k8sv1.Pod{}, BeFalse()),
			Entry("single volume, empty attachmentPods", []*virtv1.Volume{
				{
					Name: "test",
				},
			}, []*k8sv1.Pod{}, BeTrue()),
			Entry("no volume, single attachmentPod", []*virtv1.Volume{}, makePods(0), BeTrue()),
			Entry("matching volume, single attachmentPod", makeVolumes(0), makePods(0), BeFalse()),
			Entry("mismatched volume, single attachmentPod", []*virtv1.Volume{
				{
					Name: "invalid",
				},
			}, makePods(0), BeTrue()),
			Entry("matching volume, multiple attachmentPods", makeVolumes(0), []*k8sv1.Pod{makePods(0)[0], makePods(1)[0]}, BeTrue()),
			Entry("matching volume, single attachmentPod with injected non-PVC volumes", makeVolumes(0), []*k8sv1.Pod{makePodWithInjectedVolumes(0)}, BeFalse()),
			Entry("mismatched volume, single attachmentPod with injected non-PVC volumes", makeVolumes(1), []*k8sv1.Pod{makePodWithInjectedVolumes(0)}, BeTrue()),
		)

		DescribeTable("Should find active and old pods", func(hotplugVolumes []*virtv1.Volume, attachmentPods []*k8sv1.Pod, expectedActive *k8sv1.Pod, expectedOld []*k8sv1.Pod) {
			active, old := getActiveAndOldAttachmentPods(hotplugVolumes, attachmentPods)
			Expect(active).To(Equal(expectedActive))
			Expect(old).To(ContainElements(expectedOld))
		},
			Entry("nil volumes, nil attachmentPods", nil, nil, nil, nil),
			Entry("empty volumes, empty attachmentPods", []*virtv1.Volume{}, []*k8sv1.Pod{}, nil, []*k8sv1.Pod{}),
			Entry("matching volume, single attachmentPod", makeVolumes(0), makePods(0), makePods(0)[0], []*k8sv1.Pod{}),
			Entry("matching volume, nil attachmentPods since marked for deletion", makeVolumes(0), makePodsWithDeletion(0), nil, []*k8sv1.Pod{}),
			Entry("matching volume, multiple attachmentPods, first pod matches", makeVolumes(0), []*k8sv1.Pod{makePods(0)[0], makePods(1)[0]}, makePods(0)[0], makePods(1)),
			Entry("matching volume, multiple attachmentPods, second pod matches", makeVolumes(1), []*k8sv1.Pod{makePods(0)[0], makePods(1)[0]}, makePods(1)[0], makePods(0)),
			Entry("matching volume, single attachmentPod with injected non-PVC volumes", makeVolumes(0), []*k8sv1.Pod{makePodWithInjectedVolumes(0)}, makePodWithInjectedVolumes(0), []*k8sv1.Pod{}),
		)

		It("Should get default filesystem overhead if there are multiple CDI instances", func() {
			cdi := cdiv1.CDI{
				ObjectMeta: metav1.ObjectMeta{
					Name: "testCDI1",
				},
			}
			cdi2 := cdiv1.CDI{
				ObjectMeta: metav1.ObjectMeta{
					Name: "testCDI2",
				},
			}
			// We add multiple CDI instances to trigger the error
			Expect(controller.cdiStore.Add(&cdi)).To(Succeed())
			Expect(controller.cdiStore.Add(&cdi2)).To(Succeed())

			fsOverhead, err := controller.getFilesystemOverhead(&k8sv1.PersistentVolumeClaim{})
			Expect(err).ToNot(HaveOccurred())
			Expect(fsOverhead).To(Equal(storagetypes.DefaultFSOverhead))
		})

		It("Should get default filesystem overhead if there is no CDI available", func() {
			fsOverhead, err := controller.getFilesystemOverhead(&k8sv1.PersistentVolumeClaim{})
			Expect(err).ToNot(HaveOccurred())
			Expect(fsOverhead).To(Equal(storagetypes.DefaultFSOverhead))
		})

		It("Should fail to get filesystem overhead if there's no valid CDI config available", func() {
			cdi := cdiv1.CDI{
				ObjectMeta: metav1.ObjectMeta{
					Name: "testCDI",
				},
			}

			Expect(controller.cdiStore.Add(&cdi)).To(Succeed())

			fsOverhead, err := controller.getFilesystemOverhead(nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("Failed to find CDIConfig but CDI exists"))
			Expect(fsOverhead).To(Equal(virtv1.Percent("0")))
		})

		DescribeTable("getFilesystemOverhead", func(volumeMode k8sv1.PersistentVolumeMode, scName string, expectedOverhead virtv1.Percent) {
			cdi := cdiv1.CDI{
				ObjectMeta: metav1.ObjectMeta{
					Name: "testCDI",
				},
			}
			cfg := cdiv1.CDIConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: "config",
				},
				Status: cdiv1.CDIConfigStatus{
					FilesystemOverhead: &cdiv1.FilesystemOverhead{
						Global:       cdiv1.Percent("0.5"),
						StorageClass: map[string]cdiv1.Percent{"default": cdiv1.Percent("0.8")},
					},
				},
			}
			pvc := &k8sv1.PersistentVolumeClaim{
				TypeMeta: metav1.TypeMeta{
					Kind:       "PersistentVolumeClaim",
					APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test",
					Name:      "test"},
				Spec: k8sv1.PersistentVolumeClaimSpec{},
			}

			pvc.Spec.VolumeMode = &volumeMode
			if scName != "" {
				pvc.Spec.StorageClassName = &scName
			}

			Expect(controller.cdiStore.Add(&cdi)).To(Succeed())
			Expect(controller.cdiConfigStore.Add(&cfg)).To(Succeed())

			fsOverhead, err := controller.getFilesystemOverhead(pvc)
			Expect(err).ToNot(HaveOccurred())
			Expect(fsOverhead).To(Equal(expectedOverhead))
		},
			Entry("should not get any fs overhead if the PVC has volumeMode block", k8sv1.PersistentVolumeBlock, "default", virtv1.Percent("0")),
			Entry("should return global fs overhead if there's no storageClassName", k8sv1.PersistentVolumeFilesystem, "", virtv1.Percent("0.5")),
			Entry("should return global fs overhead if the storageClassName is invalid", k8sv1.PersistentVolumeFilesystem, "nonValid", virtv1.Percent("0.5")),
			Entry("should return the appropiate overhead when using a valid storageClassName", k8sv1.PersistentVolumeFilesystem, "default", virtv1.Percent("0.8")),
		)

		It("Should keep the attachment pod of a ready volume while another volume is still populating", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Spec.Volumes = []virtv1.Volume{
				{
					Name: "importing",
					VolumeSource: virtv1.VolumeSource{
						DataVolume: &virtv1.DataVolumeSource{Name: "importing-dv", Hotpluggable: true},
					},
				},
				{
					Name: "ready",
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "ready-pvc"},
							Hotpluggable:                      true,
						},
					},
				},
			}
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			attachmentPod := newPodForVirtlauncher(virtlauncherPod, "hp-volume-ready", "attachment-pod-uid", k8sv1.PodRunning)
			attachmentPod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{Ready: true}}
			attachmentPod.Spec.Volumes = append(attachmentPod.Spec.Volumes, k8sv1.Volume{
				Name: "ready",
				VolumeSource: k8sv1.VolumeSource{
					PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "ready-pvc"},
				},
			})
			Expect(controller.podIndexer.Add(attachmentPod)).To(Succeed())

			Expect(controller.pvcIndexer.Add(newHotplugPVC("importing-dv", k8sv1.NamespaceDefault, k8sv1.ClaimBound))).To(Succeed())
			Expect(controller.dataVolumeIndexer.Add(newDv(k8sv1.NamespaceDefault, "importing-dv", cdiv1.ImportInProgress))).To(Succeed())
			readyPVC := newPvc(k8sv1.NamespaceDefault, "ready-pvc")
			readyPVC.Status.Phase = k8sv1.ClaimBound
			Expect(controller.pvcIndexer.Add(readyPVC)).To(Succeed())

			Expect(controller.updateVolumeStatus(vmi, virtlauncherPod, nil)).To(Succeed())

			Expect(vmi.Status.VolumeStatus).To(ContainElement(And(
				HaveField("Name", "ready"),
				HaveField("Phase", virtv1.HotplugVolumeAttachedToNode),
				HaveField("HotplugVolume.AttachPodName", "hp-volume-ready"),
				HaveField("HotplugVolume.AttachPodUID", types.UID("attachment-pod-uid")),
			)))
			Expect(vmi.Status.VolumeStatus).To(ContainElement(And(
				HaveField("Name", "importing"),
				HaveField("HotplugVolume.AttachPodUID", BeEmpty()),
			)))
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
		})

		Context("with a volume already in an attachment pod", func() {
			hotplugDataVolume := func(name string) virtv1.Volume {
				return virtv1.Volume{
					Name: name,
					VolumeSource: virtv1.VolumeSource{
						DataVolume: &virtv1.DataVolumeSource{Name: name, Hotpluggable: true},
					},
				}
			}
			hotplugPVC := func(name string) virtv1.Volume {
				return virtv1.Volume{
					Name: name,
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: name},
							Hotpluggable:                      true,
						},
					},
				}
			}
			readyPodServing := func(virtlauncherPod *k8sv1.Pod, name, uid string, volumeNames ...string) *k8sv1.Pod {
				pod := newPodForVirtlauncher(virtlauncherPod, name, uid, k8sv1.PodRunning)
				pod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{Ready: true}}
				for _, volumeName := range volumeNames {
					pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
						Name: volumeName,
						VolumeSource: k8sv1.VolumeSource{
							PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: volumeName},
						},
					})
				}
				return pod
			}
			addBoundPVC := func(name string) {
				pvc := newPvc(k8sv1.NamespaceDefault, name)
				pvc.Status.Phase = k8sv1.ClaimBound
				Expect(controller.pvcIndexer.Add(pvc)).To(Succeed())
			}

			Context("during a staged attachment pod handoff", func() {
				var createdPods []*k8sv1.Pod

				BeforeEach(func() {
					createdPods = nil
					kubeClient.Fake.PrependReactor("create", "pods", func(action testing.Action) (bool, k8sruntime.Object, error) {
						pod := action.(testing.CreateAction).GetObject().(*k8sv1.Pod)
						if pod.GenerateName == "hp-volume-" {
							pod.Namespace = action.GetNamespace()
							pod.Name = fmt.Sprintf("hp-volume-%d", len(createdPods))
							pod.UID = types.UID(pod.Name)
							pod.Status.Phase = k8sv1.PodPending
							createdPods = append(createdPods, pod.DeepCopy())
						}
						return false, nil, nil
					})
				})

				newHandoff := func(name, outgoing, incoming string) (*virtv1.VirtualMachineInstance, *k8sv1.Pod, *k8sv1.Pod) {
					vmi := newPendingVirtualMachine(name)
					vmi.UID = types.UID(name)
					vmi.Status.SelinuxContext = "none"
					retained := name + "-retained"
					vmi.Spec.Volumes = []virtv1.Volume{hotplugPVC(retained), hotplugPVC(incoming)}
					launcher := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
					launcher.Name = name + "-launcher"
					launcher.UID = types.UID(launcher.Name)
					launcher.Spec.NodeName = name + "-node"
					oldPod := readyPodServing(launcher, name+"-old", name+"-old-uid", retained, outgoing)
					oldPod.Spec.NodeName = launcher.Spec.NodeName
					for _, volumeName := range []string{retained, outgoing} {
						vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, virtv1.VolumeStatus{
							Name:  volumeName,
							Phase: virtv1.VolumeReady,
							HotplugVolume: &virtv1.HotplugVolumeStatus{
								AttachPodName: oldPod.Name,
								AttachPodUID:  oldPod.UID,
							},
						})
					}
					addVirtualMachine(vmi)
					addPod(launcher)
					addPod(oldPod)
					addBoundPVC(retained)
					addBoundPVC(incoming)
					return vmi, launcher, oldPod
				}

				reconcile := func(vmi *virtv1.VirtualMachineInstance, launcher *k8sv1.Pod) {
					pods, err := kvcontroller.AttachmentPods(launcher, controller.podIndexer)
					Expect(err).ToNot(HaveOccurred())
					Expect(controller.handleHotplugVolumes(storagetypes.GetHotplugVolumes(vmi, launcher), pods, vmi, launcher, nil)).To(Succeed())
				}

				observeRunning := func(pod *k8sv1.Pod) {
					pod.Status.Phase = k8sv1.PodRunning
					pod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{Ready: true}}
					Expect(controller.podIndexer.Update(pod)).To(Succeed())
				}

				unmountOutgoing := func(vmi *virtv1.VirtualMachineInstance, name string) {
					index := slices.IndexFunc(vmi.Status.VolumeStatus, func(status virtv1.VolumeStatus) bool { return status.Name == name })
					Expect(index).To(BeNumerically(">=", 0))
					vmi.Status.VolumeStatus[index].Phase = virtv1.HotplugVolumeDetaching
				}

				It("Should converge reciprocal volume moves without dropping retained volumes", func() {
					vmiA, launcherA, oldA := newHandoff("vm-a", "disk-a", "disk-b")
					vmiB, launcherB, oldB := newHandoff("vm-b", "disk-b", "disk-a")
					blockedA := readyPodServing(launcherA, "blocked-a", "blocked-a-uid", "vm-a-retained", "disk-b")
					blockedB := readyPodServing(launcherB, "blocked-b", "blocked-b-uid", "vm-b-retained", "disk-a")
					for _, pod := range []*k8sv1.Pod{blockedA, blockedB} {
						pod.Status.Phase = k8sv1.PodPending
						pod.Status.ContainerStatuses = nil
						addPod(pod)
					}

					By("discarding replacements that are waiting for each other's outgoing claim")
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulDeletePodReason, kvcontroller.SuccessfulDeletePodReason)
					Expect(createdPods).To(BeEmpty())
					for _, pod := range []*k8sv1.Pod{blockedA, blockedB} {
						expectPodDoesNotExist(pod.Namespace, pod.Name)
						Expect(controller.podIndexer.Delete(pod)).To(Succeed())
					}

					By("creating replacements with only claims already held on each node")
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulCreatePodReason, kvcontroller.SuccessfulCreatePodReason)
					Expect(createdPods).To(HaveLen(2))
					stagedA, stagedB := createdPods[0], createdPods[1]
					Expect(podVolumesMatchesReadyVolumes(stagedA, []*virtv1.Volume{&vmiA.Spec.Volumes[0]})).To(BeTrue())
					Expect(podVolumesMatchesReadyVolumes(stagedB, []*virtv1.Volume{&vmiB.Spec.Volumes[0]})).To(BeTrue())
					for _, pod := range []*k8sv1.Pod{stagedA, stagedB} {
						Expect(controller.podIndexer.Add(pod)).To(Succeed())
					}
					for range 2 {
						reconcile(vmiA, launcherA)
						reconcile(vmiB, launcherB)
						Expect(createdPods).To(HaveLen(2))
						expectPodExists(oldA.Namespace, oldA.Name)
						expectPodExists(oldB.Namespace, oldB.Name)
					}

					By("keeping retained volume status on the staged replacement, not on incoming claims")
					observeRunning(stagedA)
					observeRunning(stagedB)
					Expect(controller.updateVolumeStatus(vmiA, launcherA, nil)).To(Succeed())
					Expect(controller.updateVolumeStatus(vmiB, launcherB, nil)).To(Succeed())
					Expect(vmiA.Status.VolumeStatus).To(ContainElements(
						And(HaveField("Name", "vm-a-retained"), HaveField("Phase", virtv1.VolumeReady), HaveField("HotplugVolume.AttachPodUID", stagedA.UID)),
						And(HaveField("Name", "disk-b"), HaveField("Phase", virtv1.VolumeBound), HaveField("HotplugVolume.AttachPodUID", BeEmpty())),
					))
					Expect(vmiB.Status.VolumeStatus).To(ContainElements(
						And(HaveField("Name", "vm-b-retained"), HaveField("Phase", virtv1.VolumeReady), HaveField("HotplugVolume.AttachPodUID", stagedB.UID)),
						And(HaveField("Name", "disk-a"), HaveField("Phase", virtv1.VolumeBound), HaveField("HotplugVolume.AttachPodUID", BeEmpty())),
					))
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					expectPodExists(oldA.Namespace, oldA.Name)
					expectPodExists(oldB.Namespace, oldB.Name)

					By("waiting for outgoing guest volumes to unmount before releasing the old helpers")
					unmountOutgoing(vmiA, "disk-a")
					unmountOutgoing(vmiB, "disk-b")
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulDeletePodReason, kvcontroller.SuccessfulDeletePodReason)
					for _, pod := range []*k8sv1.Pod{oldA, oldB} {
						expectPodDoesNotExist(pod.Namespace, pod.Name)
						pod.DeletionTimestamp = new(metav1.Now())
						Expect(controller.podIndexer.Update(pod)).To(Succeed())
					}
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					Expect(createdPods).To(HaveLen(2))
					for _, pod := range []*k8sv1.Pod{oldA, oldB} {
						Expect(controller.podIndexer.Delete(pod)).To(Succeed())
					}

					By("adding incoming claims only after both outgoing holders have disappeared")
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulCreatePodReason, kvcontroller.SuccessfulCreatePodReason)
					Expect(createdPods).To(HaveLen(4))
					fullA, fullB := createdPods[2], createdPods[3]
					Expect(podVolumesMatchesReadyVolumes(fullA, storagetypes.GetHotplugVolumes(vmiA, launcherA))).To(BeTrue())
					Expect(podVolumesMatchesReadyVolumes(fullB, storagetypes.GetHotplugVolumes(vmiB, launcherB))).To(BeTrue())
					for _, pod := range []*k8sv1.Pod{fullA, fullB} {
						Expect(controller.podIndexer.Add(pod)).To(Succeed())
					}
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					Expect(createdPods).To(HaveLen(4))
					expectPodExists(stagedA.Namespace, stagedA.Name)
					expectPodExists(stagedB.Namespace, stagedB.Name)

					observeRunning(fullA)
					observeRunning(fullB)
					Expect(controller.updateVolumeStatus(vmiA, launcherA, nil)).To(Succeed())
					Expect(controller.updateVolumeStatus(vmiB, launcherB, nil)).To(Succeed())
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulCreatePodReason, kvcontroller.SuccessfulCreatePodReason)
					Expect(vmiA.Status.VolumeStatus).To(ContainElement(And(
						HaveField("Name", "disk-b"), HaveField("Phase", virtv1.HotplugVolumeAttachedToNode), HaveField("HotplugVolume.AttachPodUID", fullA.UID),
					)))
					Expect(vmiB.Status.VolumeStatus).To(ContainElement(And(
						HaveField("Name", "disk-a"), HaveField("Phase", virtv1.HotplugVolumeAttachedToNode), HaveField("HotplugVolume.AttachPodUID", fullB.UID),
					)))
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulDeletePodReason, kvcontroller.SuccessfulDeletePodReason)
					expectPodDoesNotExist(stagedA.Namespace, stagedA.Name)
					expectPodDoesNotExist(stagedB.Namespace, stagedB.Name)
				})

				It("Should preserve every retained claim while the intermediate helper is pending", func() {
					vmi, launcher, oldPod := newHandoff("vm-a", "disk-a", "disk-b")
					oldPod.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * time.Hour))
					Expect(controller.podIndexer.Update(oldPod)).To(Succeed())
					vmi.Spec.Volumes = append(vmi.Spec.Volumes, hotplugPVC("second-retained"))
					addBoundPVC("second-retained")
					recentPod := readyPodServing(launcher, "recent-old", "recent-old-uid", "second-retained", "disk-c")
					recentPod.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
					addPod(recentPod)
					for _, volumeName := range []string{"second-retained", "disk-c"} {
						addVolumeStatuses(vmi, virtv1.VolumeStatus{
							Name:  volumeName,
							Phase: virtv1.VolumeReady,
							HotplugVolume: &virtv1.HotplugVolumeStatus{
								AttachPodName: recentPod.Name,
								AttachPodUID:  recentPod.UID,
							},
						})
					}
					unmountOutgoing(vmi, "disk-a")
					unmountOutgoing(vmi, "disk-c")

					reconcile(vmi, launcher)
					testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
					Expect(createdPods).To(HaveLen(1))
					Expect(createdPods[0].Spec.Volumes).To(ContainElements(
						HaveField("Name", "vm-a-retained"), HaveField("Name", "second-retained"),
					))
					Expect(createdPods[0].Spec.Volumes).ToNot(ContainElement(HaveField("Name", "disk-b")))
					expectPodExists(oldPod.Namespace, oldPod.Name)
					expectPodExists(recentPod.Namespace, recentPod.Name)

					observeRunning(createdPods[0])
					Expect(controller.updateVolumeStatus(vmi, launcher, nil)).To(Succeed())
					reconcile(vmi, launcher)
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulDeletePodReason, kvcontroller.SuccessfulDeletePodReason)
					expectPodDoesNotExist(oldPod.Namespace, oldPod.Name)
					expectPodDoesNotExist(recentPod.Namespace, recentPod.Name)
				})

				DescribeTable("Should recover a reciprocal handoff after prolonged CSI unavailability", func(delay time.Duration) {
					vmiA, launcherA, oldA := newHandoff("vm-a", "disk-a", "disk-b")
					vmiB, launcherB, oldB := newHandoff("vm-b", "disk-b", "disk-a")
					incomingA, incomingB := vmiA.Spec.Volumes[1], vmiB.Spec.Volumes[1]
					vmiA.Spec.Volumes = vmiA.Spec.Volumes[:1]
					vmiB.Spec.Volumes = vmiB.Spec.Volumes[:1]
					unmountOutgoing(vmiA, "disk-a")
					unmountOutgoing(vmiB, "disk-b")

					By("creating retained-only replacements before incoming requests arrive")
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulCreatePodReason, kvcontroller.SuccessfulCreatePodReason)
					Expect(createdPods).To(HaveLen(2))
					stagedA, stagedB := createdPods[0], createdPods[1]
					for _, pod := range []*k8sv1.Pod{stagedA, stagedB} {
						Expect(controller.podIndexer.Add(pod)).To(Succeed())
					}
					vmiA.Spec.Volumes = append(vmiA.Spec.Volumes, incomingA)
					vmiB.Spec.Volumes = append(vmiB.Spec.Volumes, incomingB)

					By("keeping retained disks served while CSI cannot mount the replacements")
					// Model Pod age and repeated reconciles, not a real CSI driver or wall-clock wait.
					for elapsed := time.Minute; elapsed <= delay; elapsed += time.Minute {
						for _, pod := range []*k8sv1.Pod{stagedA, stagedB} {
							pod.CreationTimestamp = metav1.NewTime(time.Now().Add(-elapsed))
							Expect(controller.podIndexer.Update(pod)).To(Succeed())
						}
						vmiA, vmiB = vmiA.DeepCopy(), vmiB.DeepCopy()
						reconcile(vmiA, launcherA)
						reconcile(vmiB, launcherB)
						Expect(controller.updateVolumeStatus(vmiA, launcherA, nil)).To(Succeed())
						Expect(controller.updateVolumeStatus(vmiB, launcherB, nil)).To(Succeed())
						Expect(createdPods).To(HaveLen(2))
						for _, pod := range []*k8sv1.Pod{oldA, oldB, stagedA, stagedB} {
							expectPodExists(pod.Namespace, pod.Name)
						}
						Expect(vmiA.Status.VolumeStatus).To(ContainElements(
							And(HaveField("Name", "vm-a-retained"), HaveField("Phase", virtv1.VolumeReady)),
							And(HaveField("Name", "disk-b"), HaveField("Phase", virtv1.VolumeBound), HaveField("HotplugVolume.AttachPodUID", BeEmpty())),
						))
						Expect(vmiB.Status.VolumeStatus).To(ContainElements(
							And(HaveField("Name", "vm-b-retained"), HaveField("Phase", virtv1.VolumeReady)),
							And(HaveField("Name", "disk-a"), HaveField("Phase", virtv1.VolumeBound), HaveField("HotplugVolume.AttachPodUID", BeEmpty())),
						))
					}

					By("releasing outgoing claims only once CSI has mounted the retained-only helpers")
					observeRunning(stagedA)
					observeRunning(stagedB)
					Expect(controller.updateVolumeStatus(vmiA, launcherA, nil)).To(Succeed())
					Expect(controller.updateVolumeStatus(vmiB, launcherB, nil)).To(Succeed())
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulDeletePodReason, kvcontroller.SuccessfulDeletePodReason)
					for _, pod := range []*k8sv1.Pod{oldA, oldB} {
						expectPodDoesNotExist(pod.Namespace, pod.Name)
						Expect(controller.podIndexer.Delete(pod)).To(Succeed())
					}

					By("finishing the incoming attachments without operator intervention")
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulCreatePodReason, kvcontroller.SuccessfulCreatePodReason)
					Expect(createdPods).To(HaveLen(4))
					fullA, fullB := createdPods[2], createdPods[3]
					Expect(podVolumesMatchesReadyVolumes(fullA, storagetypes.GetHotplugVolumes(vmiA, launcherA))).To(BeTrue())
					Expect(podVolumesMatchesReadyVolumes(fullB, storagetypes.GetHotplugVolumes(vmiB, launcherB))).To(BeTrue())
					observeRunning(fullA)
					observeRunning(fullB)
					Expect(controller.updateVolumeStatus(vmiA, launcherA, nil)).To(Succeed())
					Expect(controller.updateVolumeStatus(vmiB, launcherB, nil)).To(Succeed())
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulCreatePodReason, kvcontroller.SuccessfulCreatePodReason)
					Expect(vmiA.Status.VolumeStatus).To(ContainElement(And(
						HaveField("Name", "disk-b"), HaveField("Phase", virtv1.HotplugVolumeAttachedToNode), HaveField("HotplugVolume.AttachPodUID", fullA.UID),
					)))
					Expect(vmiB.Status.VolumeStatus).To(ContainElement(And(
						HaveField("Name", "disk-a"), HaveField("Phase", virtv1.HotplugVolumeAttachedToNode), HaveField("HotplugVolume.AttachPodUID", fullB.UID),
					)))
					Expect(vmiA.Status.VolumeStatus).ToNot(ContainElement(HaveField("Name", "disk-a")))
					Expect(vmiB.Status.VolumeStatus).ToNot(ContainElement(HaveField("Name", "disk-b")))
					reconcile(vmiA, launcherA)
					reconcile(vmiB, launcherB)
					testutils.ExpectEvents(recorder, kvcontroller.SuccessfulDeletePodReason, kvcontroller.SuccessfulDeletePodReason)
					expectPodDoesNotExist(stagedA.Namespace, stagedA.Name)
					expectPodDoesNotExist(stagedB.Namespace, stagedB.Name)
				},
					Entry("after an eighteen-minute delay", 18*time.Minute),
					Entry("after a forty-five-minute delay", 45*time.Minute),
				)

				It("Should preserve the intermediate helper when another incoming claim is requested", func() {
					vmi, launcher, oldPod := newHandoff("vm-a", "disk-a", "disk-b")
					reconcile(vmi, launcher)
					testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
					Expect(createdPods).To(HaveLen(1))
					stagedPod := createdPods[0]
					Expect(controller.podIndexer.Add(stagedPod)).To(Succeed())
					vmi.Spec.Volumes = append(vmi.Spec.Volumes, hotplugPVC("another-incoming"))
					addBoundPVC("another-incoming")

					for range 3 {
						vmi = vmi.DeepCopy()
						reconcile(vmi, launcher)
						Expect(createdPods).To(HaveLen(1))
						expectPodExists(stagedPod.Namespace, stagedPod.Name)
						expectPodExists(oldPod.Namespace, oldPod.Name)
					}
					observeRunning(stagedPod)
					Expect(controller.updateVolumeStatus(vmi, launcher, nil)).To(Succeed())
					Expect(vmi.Status.VolumeStatus).To(ContainElement(And(
						HaveField("Name", "vm-a-retained"), HaveField("Phase", virtv1.VolumeReady), HaveField("HotplugVolume.AttachPodUID", stagedPod.UID),
					)))
				})

				It("Should preserve mounted utility volumes in the intermediate helper", func() {
					vmi, launcher, _ := newHandoff("vm-a", "disk-a", "disk-b")
					vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{{
						Name:                              "vm-a-retained",
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "vm-a-retained"},
					}}
					vmi.Spec.Volumes = vmi.Spec.Volumes[1:]
					vmi.Status.VolumeStatus[0].Phase = virtv1.HotplugVolumeMounted

					reconcile(vmi, launcher)
					testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
					Expect(createdPods).To(HaveLen(1))
					Expect(createdPods[0].Spec.Volumes).ToNot(ContainElement(HaveField("Name", "disk-b")))
					observeRunning(createdPods[0])
					Expect(controller.updateVolumeStatus(vmi, launcher, nil)).To(Succeed())
					Expect(vmi.Status.VolumeStatus).To(ContainElement(And(
						HaveField("Name", "vm-a-retained"), HaveField("Phase", virtv1.HotplugVolumeMounted), HaveField("HotplugVolume.AttachPodUID", createdPods[0].UID),
					)))
				})

				It("Should not stage a retained volume using a different claim with the same volume name", func() {
					vmi, launcher, oldPod := newHandoff("vm-a", "disk-a", "disk-b")
					vmi.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "replacement"
					addBoundPVC("replacement")

					reconcile(vmi, launcher)
					testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
					Expect(createdPods).To(HaveLen(1))
					Expect(createdPods[0].Spec.Volumes).To(ContainElement(And(
						HaveField("Name", "vm-a-retained"), HaveField("PersistentVolumeClaim.ClaimName", "replacement"),
					)))
					Expect(createdPods[0].Spec.Volumes).To(ContainElement(HaveField("Name", "disk-b")))
					expectPodExists(oldPod.Namespace, oldPod.Name)
				})
			})

			It("Should not count an old attachment pod serving another claim under the same name", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Spec.Volumes = []virtv1.Volume{hotplugDataVolume("data")}
				virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				oldAttachmentPod := readyPodServing(virtlauncherPod, "hp-volume-old", "old-attachment-pod-uid", "data")
				oldAttachmentPod.Spec.Volumes[len(oldAttachmentPod.Spec.Volumes)-1].PersistentVolumeClaim.ClaimName = "old-pvc"
				Expect(controller.podIndexer.Add(oldAttachmentPod)).To(Succeed())

				Expect(controller.pvcIndexer.Add(newHotplugPVC("data", k8sv1.NamespaceDefault, k8sv1.ClaimBound))).To(Succeed())
				Expect(controller.dataVolumeIndexer.Add(newDv(k8sv1.NamespaceDefault, "data", cdiv1.ImportInProgress))).To(Succeed())

				Expect(controller.updateVolumeStatus(vmi, virtlauncherPod, nil)).To(Succeed())
				Expect(vmi.Status.VolumeStatus).To(ContainElement(And(
					HaveField("Name", "data"),
					HaveField("HotplugVolume.AttachPodName", BeEmpty()),
					HaveField("HotplugVolume.AttachPodUID", BeEmpty()),
				)))
			})

			It("Should keep the source attachment pod of a volume being migrated to another claim", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.SelinuxContext = "none"
				vmi.Spec.Volumes = []virtv1.Volume{hotplugPVC("data")}
				vmi.Status.MigratedVolumes = []virtv1.StorageMigratedVolumeInfo{{
					VolumeName:         "data",
					SourcePVCInfo:      &virtv1.PersistentVolumeClaimInfo{ClaimName: "src-pvc"},
					DestinationPVCInfo: &virtv1.PersistentVolumeClaimInfo{ClaimName: "data"},
				}}
				vmi.Status.VolumeStatus = []virtv1.VolumeStatus{{
					Name:          "data",
					Phase:         virtv1.VolumeReady,
					HotplugVolume: &virtv1.HotplugVolumeStatus{AttachPodName: "hp-volume-source", AttachPodUID: "source-attachment-pod-uid"},
				}}
				virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				sourceAttachmentPod := readyPodServing(virtlauncherPod, "hp-volume-source", "source-attachment-pod-uid", "data")
				sourceAttachmentPod.Spec.Volumes[len(sourceAttachmentPod.Spec.Volumes)-1].PersistentVolumeClaim.ClaimName = "src-pvc"
				addVirtualMachine(vmi)
				addPod(virtlauncherPod)
				addPod(sourceAttachmentPod)
				addBoundPVC("data")

				hotplugVolumes := storagetypes.GetHotplugVolumes(vmi, virtlauncherPod)
				Expect(controller.handleHotplugVolumes(hotplugVolumes, []*k8sv1.Pod{sourceAttachmentPod}, vmi, virtlauncherPod, nil)).To(Succeed())
				pods, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(pods.Items).ToNot(ContainElement(HaveField("GenerateName", "hp-volume-")))

				Expect(controller.updateVolumeStatus(vmi, virtlauncherPod, nil)).To(Succeed())
				Expect(vmi.Status.VolumeStatus).To(ContainElement(And(
					HaveField("Name", "data"),
					HaveField("Phase", virtv1.VolumeReady),
					HaveField("HotplugVolume.AttachPodUID", types.UID("source-attachment-pod-uid")),
				)))
			})

			It("Should keep it attached after its DataVolume is deleted", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Spec.Volumes = []virtv1.Volume{hotplugDataVolume("served"), hotplugPVC("ready")}
				vmi.Status.VolumeStatus = []virtv1.VolumeStatus{{
					Name:          "served",
					Phase:         virtv1.VolumeReady,
					HotplugVolume: &virtv1.HotplugVolumeStatus{AttachPodName: "hp-volume", AttachPodUID: "attachment-pod-uid"},
				}}
				virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				attachmentPod := readyPodServing(virtlauncherPod, "hp-volume", "attachment-pod-uid", "served", "ready")
				Expect(controller.podIndexer.Add(attachmentPod)).To(Succeed())

				Expect(controller.pvcIndexer.Add(newHotplugPVC("served", k8sv1.NamespaceDefault, k8sv1.ClaimBound))).To(Succeed())
				addBoundPVC("ready")

				hotplugVolumes := storagetypes.GetHotplugVolumes(vmi, virtlauncherPod)
				Expect(controller.handleHotplugVolumes(hotplugVolumes, []*k8sv1.Pod{attachmentPod}, vmi, virtlauncherPod, nil)).To(Succeed())

				Expect(controller.updateVolumeStatus(vmi, virtlauncherPod, nil)).To(Succeed())
				Expect(vmi.Status.VolumeStatus).To(ContainElement(And(
					HaveField("Name", "served"),
					HaveField("Phase", virtv1.VolumeReady),
					HaveField("HotplugVolume.AttachPodUID", types.UID("attachment-pod-uid")),
				)))
				Expect(vmi.Status.VolumeStatus).To(ContainElement(And(
					HaveField("Name", "ready"),
					HaveField("Phase", virtv1.HotplugVolumeAttachedToNode),
					HaveField("HotplugVolume.AttachPodUID", types.UID("attachment-pod-uid")),
				)))
				testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			})

			It("Should replace its attachment pod for a new hotplug after its DataVolume is deleted", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.SelinuxContext = "none"
				vmi.Spec.Volumes = []virtv1.Volume{hotplugDataVolume("served"), hotplugPVC("ready")}
				vmi.Status.VolumeStatus = []virtv1.VolumeStatus{{
					Name:          "served",
					Phase:         virtv1.VolumeReady,
					HotplugVolume: &virtv1.HotplugVolumeStatus{AttachPodName: "hp-volume", AttachPodUID: "attachment-pod-uid"},
				}}
				virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				attachmentPod := readyPodServing(virtlauncherPod, "hp-volume", "attachment-pod-uid", "served")
				addVirtualMachine(vmi)
				addPod(virtlauncherPod)
				addPod(attachmentPod)

				Expect(controller.pvcIndexer.Add(newHotplugPVC("served", k8sv1.NamespaceDefault, k8sv1.ClaimBound))).To(Succeed())
				addBoundPVC("ready")

				hotplugVolumes := storagetypes.GetHotplugVolumes(vmi, virtlauncherPod)
				Expect(controller.handleHotplugVolumes(hotplugVolumes, []*k8sv1.Pod{attachmentPod}, vmi, virtlauncherPod, nil)).To(Succeed())
				testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)

				pods, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{})
				Expect(err).ToNot(HaveOccurred())
				newAttachmentPods := slices.DeleteFunc(pods.Items, func(pod k8sv1.Pod) bool { return pod.GenerateName != "hp-volume-" })
				Expect(newAttachmentPods).To(HaveLen(1))
				Expect(newAttachmentPods[0].Spec.Volumes).To(ContainElements(HaveField("Name", "served"), HaveField("Name", "ready")))
			})

			It("Should not count a failed attachment pod as serving it", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.SelinuxContext = "none"
				vmi.Spec.Volumes = []virtv1.Volume{hotplugDataVolume("served"), hotplugPVC("ready")}
				virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				failedPod := readyPodServing(virtlauncherPod, "hp-volume", "attachment-pod-uid", "served")
				failedPod.Status.Phase = k8sv1.PodFailed
				addVirtualMachine(vmi)
				addPod(virtlauncherPod)
				addPod(failedPod)

				Expect(controller.pvcIndexer.Add(newHotplugPVC("served", k8sv1.NamespaceDefault, k8sv1.ClaimBound))).To(Succeed())
				addBoundPVC("ready")

				hotplugVolumes := storagetypes.GetHotplugVolumes(vmi, virtlauncherPod)
				syncErr := controller.handleHotplugVolumes(hotplugVolumes, []*k8sv1.Pod{failedPod}, vmi, virtlauncherPod, nil)
				Expect(syncErr).To(HaveOccurred())
				Expect(syncErr.Reason()).To(Equal(kvcontroller.PVCNotReadyReason))
				Expect(syncErr.Error()).To(ContainSubstring("served"))
				testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
				testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
				expectPodDoesNotExist(failedPod.Namespace, failedPod.Name)

				pods, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{})
				Expect(err).ToNot(HaveOccurred())
				newAttachmentPods := slices.DeleteFunc(pods.Items, func(pod k8sv1.Pod) bool { return pod.GenerateName != "hp-volume-" })
				Expect(newAttachmentPods).To(HaveLen(1))
				Expect(newAttachmentPods[0].Spec.Volumes).To(ContainElement(HaveField("Name", "ready")))
				Expect(newAttachmentPods[0].Spec.Volumes).ToNot(ContainElement(HaveField("Name", "served")))
			})

			It("Should not count a WaitForFirstConsumer trigger pod as serving it", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Spec.Volumes = []virtv1.Volume{hotplugDataVolume("wffc"), hotplugPVC("ready")}
				virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				triggerPod := readyPodServing(virtlauncherPod, "hp-volume-trigger", "trigger-pod-uid", "wffc")
				triggerPod.Annotations = map[string]string{virtv1.EphemeralProvisioningObject: "true"}
				attachmentPod := readyPodServing(virtlauncherPod, "hp-volume", "attachment-pod-uid", "ready")
				Expect(controller.podIndexer.Add(triggerPod)).To(Succeed())
				Expect(controller.podIndexer.Add(attachmentPod)).To(Succeed())

				Expect(controller.pvcIndexer.Add(newHotplugPVC("wffc", k8sv1.NamespaceDefault, k8sv1.ClaimPending))).To(Succeed())
				Expect(controller.dataVolumeIndexer.Add(newDv(k8sv1.NamespaceDefault, "wffc", cdiv1.WaitForFirstConsumer))).To(Succeed())
				addBoundPVC("ready")

				Expect(controller.updateVolumeStatus(vmi, virtlauncherPod, nil)).To(Succeed())
				Expect(vmi.Status.VolumeStatus).To(ContainElement(And(
					HaveField("Name", "wffc"),
					HaveField("HotplugVolume.AttachPodUID", BeEmpty()),
				)))
				Expect(vmi.Status.VolumeStatus).To(ContainElement(And(
					HaveField("Name", "ready"),
					HaveField("Phase", virtv1.HotplugVolumeAttachedToNode),
					HaveField("HotplugVolume.AttachPodUID", types.UID("attachment-pod-uid")),
				)))
				testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			})
		})

		It("Should attach the other hotplug volumes when a claim cannot be found", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.SelinuxContext = "none"
			for _, name := range []string{"missing", "ready"} {
				vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
					Name: name,
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: name + "-pvc"},
							Hotpluggable:                      true,
						},
					},
				})
			}
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)
			readyPVC := newPvc(k8sv1.NamespaceDefault, "ready-pvc")
			readyPVC.Status.Phase = k8sv1.ClaimBound
			Expect(controller.pvcIndexer.Add(readyPVC)).To(Succeed())

			hotplugVolumes := storagetypes.GetHotplugVolumes(vmi, virtlauncherPod)
			syncErr := controller.handleHotplugVolumes(hotplugVolumes, nil, vmi, virtlauncherPod, nil)
			Expect(syncErr).To(HaveOccurred())
			Expect(syncErr.Reason()).To(Equal(kvcontroller.PVCNotReadyReason))
			Expect(syncErr.Error()).To(ContainSubstring("missing-pvc"))
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)

			pods, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			attachmentPods := slices.DeleteFunc(pods.Items, func(pod k8sv1.Pod) bool { return pod.GenerateName != "hp-volume-" })
			Expect(attachmentPods).To(HaveLen(1))
			Expect(attachmentPods[0].Spec.Volumes).To(ContainElement(HaveField("Name", "ready")))
			Expect(attachmentPods[0].Spec.Volumes).ToNot(ContainElement(HaveField("Name", "missing")))
		})

		It("Should attach the other hotplug volumes when a population trigger pod cannot be created", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.SelinuxContext = "none"
			vmi.Spec.Volumes = []virtv1.Volume{
				{
					Name: "wffc",
					VolumeSource: virtv1.VolumeSource{
						DataVolume: &virtv1.DataVolumeSource{Name: "wffc", Hotpluggable: true},
					},
				},
				{
					Name: "ready",
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "ready-pvc"},
							Hotpluggable:                      true,
						},
					},
				},
			}
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)
			Expect(controller.pvcIndexer.Add(newHotplugPVC("wffc", k8sv1.NamespaceDefault, k8sv1.ClaimPending))).To(Succeed())
			Expect(controller.dataVolumeIndexer.Add(newDv(k8sv1.NamespaceDefault, "wffc", cdiv1.WaitForFirstConsumer))).To(Succeed())
			readyPVC := newPvc(k8sv1.NamespaceDefault, "ready-pvc")
			readyPVC.Status.Phase = k8sv1.ClaimBound
			Expect(controller.pvcIndexer.Add(readyPVC)).To(Succeed())

			kubeClient.Fake.PrependReactor("create", "pods", func(action testing.Action) (handled bool, obj k8sruntime.Object, err error) {
				pod, ok := action.(testing.CreateAction).GetObject().(*k8sv1.Pod)
				Expect(ok).To(BeTrue())
				if _, isTrigger := pod.Annotations[virtv1.EphemeralProvisioningObject]; !isTrigger {
					return false, nil, nil
				}
				return true, nil, fmt.Errorf("random error")
			})

			hotplugVolumes := storagetypes.GetHotplugVolumes(vmi, virtlauncherPod)
			syncErr := controller.handleHotplugVolumes(hotplugVolumes, nil, vmi, virtlauncherPod, nil)
			Expect(syncErr).To(HaveOccurred())
			Expect(syncErr.Reason()).To(Equal(kvcontroller.FailedCreatePodReason))
			testutils.ExpectEvents(recorder, kvcontroller.FailedCreatePodReason, kvcontroller.SuccessfulCreatePodReason)

			pods, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			attachmentPods := slices.DeleteFunc(pods.Items, func(pod k8sv1.Pod) bool { return pod.GenerateName != "hp-volume-" })
			Expect(attachmentPods).To(HaveLen(1))
			Expect(attachmentPods[0].Spec.Volumes).To(ContainElement(HaveField("Name", "ready")))
			Expect(attachmentPods[0].Spec.Volumes).ToNot(ContainElement(HaveField("Name", "wffc")))
		})

		It("Should fail the sync and still clean up old attachment pods when the attachment pod template cannot be rendered", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Spec.Volumes = []virtv1.Volume{
				{
					Name: "served",
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "served-pvc"},
							Hotpluggable:                      true,
						},
					},
				},
				{
					Name: "ready",
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "ready-pvc"},
							Hotpluggable:                      true,
						},
					},
				},
			}
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			servingPod := newPodForVirtlauncher(virtlauncherPod, "hp-volume-served", "abcd", k8sv1.PodRunning)
			servingPod.Spec.Volumes = append(servingPod.Spec.Volumes, k8sv1.Volume{
				Name: "served",
				VolumeSource: k8sv1.VolumeSource{
					PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "served-pvc"},
				},
			})
			oldPod := newPodForVirtlauncher(virtlauncherPod, "hp-volume-old", "efgh", k8sv1.PodRunning)
			oldPod.Spec.Volumes = append(oldPod.Spec.Volumes, k8sv1.Volume{
				Name: "unplugged",
				VolumeSource: k8sv1.VolumeSource{
					PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "unplugged"},
				},
			})
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)
			addPod(servingPod)
			addPod(oldPod)
			readyPVC := newPvc(k8sv1.NamespaceDefault, "ready-pvc")
			readyPVC.Status.Phase = k8sv1.ClaimBound
			Expect(controller.pvcIndexer.Add(readyPVC)).To(Succeed())

			hotplugVolumes := storagetypes.GetHotplugVolumes(vmi, virtlauncherPod)
			syncErr := controller.handleHotplugVolumes(hotplugVolumes, []*k8sv1.Pod{servingPod, oldPod}, vmi, virtlauncherPod, nil)
			Expect(syncErr).To(HaveOccurred())
			Expect(syncErr.Reason()).To(Equal(kvcontroller.FailedCreatePodReason))
			Expect(syncErr.Error()).To(ContainSubstring("served-pvc"))
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
			expectPodDoesNotExist(oldPod.Namespace, oldPod.Name)
			expectPodExists(servingPod.Namespace, servingPod.Name)
		})

		DescribeTable("Should track the memory dump of a memory dump utility volume", func(existing *virtv1.DomainMemoryDumpInfo, expected virtv1.DomainMemoryDumpInfo) {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{{
				Name:                              "dump-vol",
				PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "dump-pvc"},
				Type:                              new(virtv1.MemoryDump),
			}}
			if existing != nil {
				addVolumeStatuses(vmi, virtv1.VolumeStatus{Name: "dump-vol", MemoryDumpVolume: existing})
			}
			Expect(controller.pvcIndexer.Add(&k8sv1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "dump-pvc", Namespace: k8sv1.NamespaceDefault},
				Status:     k8sv1.PersistentVolumeClaimStatus{Phase: k8sv1.ClaimBound},
			})).To(Succeed())

			Expect(controller.updateVolumeStatus(vmi, newPodForVirtualMachine(vmi, k8sv1.PodRunning), nil)).To(Succeed())

			Expect(vmi.Status.VolumeStatus).To(ConsistOf(And(
				HaveField("Name", "dump-vol"),
				HaveField("MemoryDumpVolume", HaveValue(Equal(expected))),
			)))
		},
			Entry("once the volume is added", nil, virtv1.DomainMemoryDumpInfo{ClaimName: "dump-pvc"}),
			Entry("without resetting a dump in progress",
				&virtv1.DomainMemoryDumpInfo{ClaimName: "dump-pvc", TargetFileName: "dump.memory.dump"},
				virtv1.DomainMemoryDumpInfo{ClaimName: "dump-pvc", TargetFileName: "dump.memory.dump"},
			),
		)

		DescribeTable("Should keep a mounted directory volume until the attachment pod serves a newly added hotplug volume",
			func(addDirectoryVolume func(vmi *virtv1.VirtualMachineInstance), directoryStatus virtv1.VolumeStatus) {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Spec.Volumes = []virtv1.Volume{{
					Name: "new-vol",
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "new-pvc"},
							Hotpluggable:                      true,
						},
					},
				}}
				addDirectoryVolume(vmi)
				for _, claimName := range []string{"directory-pvc", "new-pvc"} {
					Expect(controller.pvcIndexer.Add(&k8sv1.PersistentVolumeClaim{
						ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: k8sv1.NamespaceDefault},
						Status:     k8sv1.PersistentVolumeClaimStatus{Phase: k8sv1.ClaimBound},
					})).To(Succeed())
				}

				virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				attachmentPod := newPodForVirtlauncher(virtlauncherPod, "hp-volume-directory", "abcd", k8sv1.PodRunning)
				attachmentPod.Spec.Volumes = append(attachmentPod.Spec.Volumes, k8sv1.Volume{
					Name: directoryStatus.Name,
					VolumeSource: k8sv1.VolumeSource{
						PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "directory-pvc"},
					},
				})
				attachmentPod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{Ready: true}}
				Expect(controller.podIndexer.Add(attachmentPod)).To(Succeed())
				directoryStatus.HotplugVolume = &virtv1.HotplugVolumeStatus{
					AttachPodName: attachmentPod.Name,
					AttachPodUID:  attachmentPod.UID,
				}
				addVolumeStatuses(vmi, directoryStatus)

				Expect(controller.updateVolumeStatus(vmi, virtlauncherPod, nil)).To(Succeed())

				Expect(vmi.Status.VolumeStatus).To(ContainElement(And(
					HaveField("Name", directoryStatus.Name),
					HaveField("Phase", directoryStatus.Phase),
					HaveField("HotplugVolume.AttachPodUID", attachmentPod.UID),
				)))
			},
			Entry("utility volume",
				func(vmi *virtv1.VirtualMachineInstance) {
					vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{{
						Name:                              "directory-vol",
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "directory-pvc"},
					}}
				},
				virtv1.VolumeStatus{Name: "directory-vol", Phase: virtv1.HotplugVolumeMounted},
			),
			Entry("memory dump volume that completed its dump",
				func(vmi *virtv1.VirtualMachineInstance) {
					vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
						Name: "directory-vol",
						VolumeSource: virtv1.VolumeSource{
							MemoryDump: &virtv1.MemoryDumpVolumeSource{
								PersistentVolumeClaimVolumeSource: virtv1.PersistentVolumeClaimVolumeSource{
									PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "directory-pvc"},
									Hotpluggable:                      true,
								},
							},
						},
					})
				},
				virtv1.VolumeStatus{
					Name:             "directory-vol",
					Phase:            virtv1.MemoryDumpVolumeCompleted,
					MemoryDumpVolume: &virtv1.DomainMemoryDumpInfo{ClaimName: "directory-pvc"},
				},
			),
		)

		It("Should set error for utility volume with block mode PVC", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{
				{
					Name: "utility-vol",
					PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "block-pvc",
					},
				},
			}

			blockMode := k8sv1.PersistentVolumeBlock
			blockPVC := &k8sv1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "block-pvc",
					Namespace: k8sv1.NamespaceDefault,
				},
				Spec: k8sv1.PersistentVolumeClaimSpec{
					VolumeMode: &blockMode,
					AccessModes: []k8sv1.PersistentVolumeAccessMode{
						k8sv1.ReadWriteOnce,
					},
				},
				Status: k8sv1.PersistentVolumeClaimStatus{
					Phase: k8sv1.ClaimBound,
				},
			}

			Expect(controller.pvcIndexer.Add(blockPVC)).To(Succeed())

			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			err := controller.updateVolumeStatus(vmi, virtlauncherPod, nil)
			Expect(err).ToNot(HaveOccurred())

			Expect(vmi.Status.VolumeStatus).To(HaveLen(1))
			volumeStatus := vmi.Status.VolumeStatus[0]
			Expect(volumeStatus.Name).To(Equal("utility-vol"))
			Expect(volumeStatus.Phase).To(Equal(virtv1.VolumePending))
			Expect(volumeStatus.Reason).To(Equal(kvcontroller.PVCNotReadyReason))
			Expect(volumeStatus.Message).To(ContainSubstring("must be filesystem mode, not block mode"))
		})

		It("Should accept utility volume with filesystem mode PVC", func() {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{
				{
					Name: "utility-vol",
					PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "filesystem-pvc",
					},
				},
			}

			filesystemPVC := &k8sv1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "filesystem-pvc",
					Namespace: k8sv1.NamespaceDefault,
				},
				Spec: k8sv1.PersistentVolumeClaimSpec{
					AccessModes: []k8sv1.PersistentVolumeAccessMode{
						k8sv1.ReadWriteOnce,
					},
				},
				Status: k8sv1.PersistentVolumeClaimStatus{
					Phase: k8sv1.ClaimBound,
				},
			}

			Expect(controller.pvcIndexer.Add(filesystemPVC)).To(Succeed())

			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			err := controller.updateVolumeStatus(vmi, virtlauncherPod, nil)
			Expect(err).ToNot(HaveOccurred())

			Expect(vmi.Status.VolumeStatus).To(HaveLen(1))
			volumeStatus := vmi.Status.VolumeStatus[0]
			Expect(volumeStatus.Name).To(Equal("utility-vol"))
			Expect(volumeStatus.Phase).To(Equal(virtv1.VolumeBound))
			Expect(volumeStatus.Reason).To(Equal(kvcontroller.PVCNotReadyReason))
			Expect(volumeStatus.Message).To(Equal("PVC is in phase Bound"))
			Expect(volumeStatus.HotplugVolume).ToNot(BeNil())
			Expect(volumeStatus.PersistentVolumeClaimInfo).ToNot(BeNil())
			Expect(volumeStatus.PersistentVolumeClaimInfo.ClaimName).To(Equal("filesystem-pvc"))
		})

		// TODO drop test with legacy code https://github.com/kubevirt/kubevirt/issues/17369
		It("Should normalize legacy backend storage volume name on upgrade", func() {
			vmi := newPendingVirtualMachine("testvmi")
			legacyPVCName := "persistent-state-for-testvmi"
			// Simulate a VMI whose status was written by an older controller:
			// the volume status entry uses the PVC name as the Name field.
			vmi.Status.VolumeStatus = []virtv1.VolumeStatus{
				{
					Name: legacyPVCName,
					PersistentVolumeClaimInfo: &virtv1.PersistentVolumeClaimInfo{
						ClaimName: legacyPVCName,
					},
				},
			}

			pvc := &k8sv1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      legacyPVCName,
					Namespace: k8sv1.NamespaceDefault,
					Labels:    map[string]string{backendstorage.PVCPrefix: "testvmi"},
				},
			}
			Expect(controller.pvcIndexer.Add(pvc)).To(Succeed())

			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
			Expect(controller.updateVolumeStatus(vmi, virtlauncherPod, nil)).To(Succeed())

			// The legacy entry must be carried forward under the new static name,
			// so that UpdateVolumeStatus can update it in-place on the same reconcile.
			Expect(vmi.Status.VolumeStatus).To(HaveLen(1))
			Expect(vmi.Status.VolumeStatus[0].Name).To(Equal(backendstorage.VolumeName))
			Expect(vmi.Status.VolumeStatus[0].PersistentVolumeClaimInfo.ClaimName).To(Equal(legacyPVCName))
		})

		Context("isUtilityVolumeWithBlockPVC", func() {
			It("should return true for a utility volume with block mode PVC", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{
					{
						Name: "utility-vol",
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "block-pvc",
						},
					},
				}

				blockMode := k8sv1.PersistentVolumeBlock
				blockPVC := &k8sv1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "block-pvc",
						Namespace: k8sv1.NamespaceDefault,
					},
					Spec: k8sv1.PersistentVolumeClaimSpec{
						VolumeMode: &blockMode,
						AccessModes: []k8sv1.PersistentVolumeAccessMode{
							k8sv1.ReadWriteOnce,
						},
					},
					Status: k8sv1.PersistentVolumeClaimStatus{
						Phase: k8sv1.ClaimBound,
					},
				}

				Expect(controller.pvcIndexer.Add(blockPVC)).To(Succeed())

				utilityVolume := &virtv1.Volume{
					Name: "utility-vol",
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
								ClaimName: "block-pvc",
							},
							Hotpluggable: true,
						},
					},
				}

				isBlock, err := controller.isUtilityVolumeWithBlockPVC(vmi, utilityVolume)
				Expect(err).ToNot(HaveOccurred())
				Expect(isBlock).To(BeTrue())
			})

			It("should return false for a non-utility volume with block mode PVC", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{
					{
						Name: "utility-vol",
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "block-pvc",
						},
					},
				}

				blockMode := k8sv1.PersistentVolumeBlock
				blockPVC := &k8sv1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "block-pvc",
						Namespace: k8sv1.NamespaceDefault,
					},
					Spec: k8sv1.PersistentVolumeClaimSpec{
						VolumeMode: &blockMode,
						AccessModes: []k8sv1.PersistentVolumeAccessMode{
							k8sv1.ReadWriteOnce,
						},
					},
					Status: k8sv1.PersistentVolumeClaimStatus{
						Phase: k8sv1.ClaimBound,
					},
				}

				Expect(controller.pvcIndexer.Add(blockPVC)).To(Succeed())

				nonUtilityVolume := &virtv1.Volume{
					Name: "non-utility-vol",
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
								ClaimName: "block-pvc",
							},
							Hotpluggable: true,
						},
					},
				}

				isBlock, err := controller.isUtilityVolumeWithBlockPVC(vmi, nonUtilityVolume)
				Expect(err).ToNot(HaveOccurred())
				Expect(isBlock).To(BeFalse())
			})

			It("should return an error when PVC does not exist", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{
					{
						Name: "utility-vol",
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "missing-pvc",
						},
					},
				}

				missingPVCVolume := &virtv1.Volume{
					Name: "utility-vol",
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
								ClaimName: "missing-pvc",
							},
							Hotpluggable: true,
						},
					},
				}

				_, err := controller.isUtilityVolumeWithBlockPVC(vmi, missingPVCVolume)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("does not exist"))
			})

			It("should return false for a utility volume with filesystem PVC", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{
					{
						Name: "utility-vol",
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "filesystem-pvc",
						},
					},
				}

				filesystemPVC := &k8sv1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "filesystem-pvc",
						Namespace: k8sv1.NamespaceDefault,
					},
					Spec: k8sv1.PersistentVolumeClaimSpec{
						AccessModes: []k8sv1.PersistentVolumeAccessMode{
							k8sv1.ReadWriteOnce,
						},
					},
					Status: k8sv1.PersistentVolumeClaimStatus{
						Phase: k8sv1.ClaimBound,
					},
				}

				Expect(controller.pvcIndexer.Add(filesystemPVC)).To(Succeed())

				filesystemVolume := &virtv1.Volume{
					Name: "utility-vol",
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
								ClaimName: "filesystem-pvc",
							},
							Hotpluggable: true,
						},
					},
				}

				isBlock, err := controller.isUtilityVolumeWithBlockPVC(vmi, filesystemVolume)
				Expect(err).ToNot(HaveOccurred())
				Expect(isBlock).To(BeFalse())
			})
		})

		It("Should not create attachment pod for utility volume with block mode PVC", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.PodConditionMissingReason)
			vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{
				{
					Name: "utility-vol",
					PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "block-pvc",
					},
				},
			}
			vmi.Status.Phase = virtv1.Running
			addActivePods(vmi, "virt-launch-uid", "")

			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			blockMode := k8sv1.PersistentVolumeBlock
			blockPVC := &k8sv1.PersistentVolumeClaim{
				TypeMeta: metav1.TypeMeta{
					Kind:       "PersistentVolumeClaim",
					APIVersion: "v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: vmi.Namespace,
					Name:      "block-pvc",
				},
				Spec: k8sv1.PersistentVolumeClaimSpec{
					VolumeMode: &blockMode,
					AccessModes: []k8sv1.PersistentVolumeAccessMode{
						k8sv1.ReadWriteOnce,
					},
				},
				Status: k8sv1.PersistentVolumeClaimStatus{
					Phase: k8sv1.ClaimBound,
				},
			}
			addDataVolumePVC(blockPVC)
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)

			sanityExecute()

			podList, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			attachmentPodCount := 0
			for _, pod := range podList.Items {
				if strings.HasPrefix(pod.Name, "hp-volume-") {
					attachmentPodCount++
				}
			}
			Expect(attachmentPodCount).To(Equal(0))
		})

		It("Should properly create attachmentpod, if correct volume and disk are added", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.PodConditionMissingReason)
			volumes := make([]virtv1.Volume, 0)
			volumes = append(volumes, virtv1.Volume{
				Name: "existing",
				VolumeSource: virtv1.VolumeSource{
					PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "existing",
						},
					},
				},
			})
			volumes = append(volumes, virtv1.Volume{
				Name: "hotplug",
				VolumeSource: virtv1.VolumeSource{
					PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "hotplug",
						},
					},
				},
			})
			vmi.Spec.Volumes = volumes
			disks := make([]virtv1.Disk, 0)
			disks = append(disks, virtv1.Disk{
				Name: "existing",
				DiskDevice: virtv1.DiskDevice{
					Disk: &virtv1.DiskTarget{
						Bus: virtv1.DiskBusVirtio,
					},
				},
			})
			disks = append(disks, virtv1.Disk{
				Name: "hotplug",
				DiskDevice: virtv1.DiskDevice{
					Disk: &virtv1.DiskTarget{
						Bus: virtv1.DiskBusSATA,
					},
				},
			})
			vmi.Spec.Domain.Devices.Disks = disks
			vmi.Status.Phase = virtv1.Running
			addVolumeStatuses(vmi, virtv1.VolumeStatus{
				Name:   "existing",
				Target: "",
			})
			addActivePods(vmi, "virt-launch-uid", "")
			vmi.Status.SelinuxContext = "system_u:system_r:container_file_t:s0:c1,c2"
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			existingPVC := &k8sv1.PersistentVolumeClaim{
				TypeMeta: metav1.TypeMeta{
					Kind:       "PersistentVolumeClaim",
					APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: vmi.Namespace,
					Name:      "existing"},
			}
			hpPVC := &k8sv1.PersistentVolumeClaim{
				TypeMeta: metav1.TypeMeta{
					Kind:       "PersistentVolumeClaim",
					APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: vmi.Namespace,
					Name:      "hotplug"},
				Status: k8sv1.PersistentVolumeClaimStatus{
					Phase: k8sv1.ClaimBound,
				},
			}
			virtlauncherPod.Spec.Volumes = append(virtlauncherPod.Spec.Volumes, k8sv1.Volume{
				Name: "existing",
				VolumeSource: k8sv1.VolumeSource{
					PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "existing",
					},
				},
			})
			addDataVolumePVC(existingPVC)
			addDataVolumePVC(hpPVC)
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)

			sanityExecute()
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			expectHotplugPod()
			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVmi.Status.Phase).To(Equal(virtv1.Running))
			Expect(updatedVmi.Status.VolumeStatus).To(BeEquivalentTo([]virtv1.VolumeStatus{
				{
					Name:   "existing",
					Target: "",
					PersistentVolumeClaimInfo: &virtv1.PersistentVolumeClaimInfo{
						ClaimName:          "existing",
						FilesystemOverhead: new(virtv1.Percent("0.055")),
					},
				},
				{
					Name:    "hotplug",
					Target:  "",
					Phase:   virtv1.VolumeBound,
					Reason:  "PVCNotReady",
					Message: "PVC is in phase Bound",
					PersistentVolumeClaimInfo: &virtv1.PersistentVolumeClaimInfo{
						ClaimName:          "hotplug",
						FilesystemOverhead: new(virtv1.Percent("0.055")),
					},
					HotplugVolume: &virtv1.HotplugVolumeStatus{},
				},
			}))
		})

		It("Should properly delete attachment, if volume and disk are removed", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.PodConditionMissingReason)
			volumes := make([]virtv1.Volume, 0)
			volumes = append(volumes, virtv1.Volume{
				Name: "existing",
				VolumeSource: virtv1.VolumeSource{
					PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "existing",
					}},
				},
			})
			vmi.Spec.Volumes = volumes
			disks := make([]virtv1.Disk, 0)
			disks = append(disks, virtv1.Disk{
				Name: "existing",
				DiskDevice: virtv1.DiskDevice{
					Disk: &virtv1.DiskTarget{
						Bus: virtv1.DiskBusVirtio,
					},
				},
			})
			vmi.Spec.Domain.Devices.Disks = disks
			vmi.Status.Phase = virtv1.Running
			addVolumeStatuses(vmi,
				virtv1.VolumeStatus{
					Name:   "existing",
					Target: "",
				}, virtv1.VolumeStatus{
					Name:   "hotplug",
					Target: "",
					HotplugVolume: &virtv1.HotplugVolumeStatus{
						AttachPodName: "hp-volume-hotplug",
						AttachPodUID:  "abcd",
					},
				},
			)
			addActivePods(vmi, "virt-launch-uid", "")
			virtlauncherPod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			existingPVC := &k8sv1.PersistentVolumeClaim{
				TypeMeta: metav1.TypeMeta{
					Kind:       "PersistentVolumeClaim",
					APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: vmi.Namespace,
					Name:      "existing"},
			}
			hpPVC := &k8sv1.PersistentVolumeClaim{
				TypeMeta: metav1.TypeMeta{
					Kind:       "PersistentVolumeClaim",
					APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: vmi.Namespace,
					Name:      "hotplug"},
				Status: k8sv1.PersistentVolumeClaimStatus{
					Phase: k8sv1.ClaimBound,
				},
			}
			virtlauncherPod.Spec.Volumes = append(virtlauncherPod.Spec.Volumes, k8sv1.Volume{
				Name: "existing",
				VolumeSource: k8sv1.VolumeSource{
					PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "existing",
					},
				},
			})
			hpPod := newPodForVirtlauncher(virtlauncherPod, "hp-volume-hotplug", "abcd", k8sv1.PodRunning)
			hpPod.Spec.Volumes = append(hpPod.Spec.Volumes, k8sv1.Volume{
				Name: "hotplug",
				VolumeSource: k8sv1.VolumeSource{
					PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{},
				},
			})
			addDataVolumePVC(existingPVC)
			addDataVolumePVC(hpPVC)
			addVirtualMachine(vmi)
			addPod(virtlauncherPod)
			addPod(hpPod)
			sanityExecute()

			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVmi.Status.Phase).To(Equal(virtv1.Running))
			Expect(updatedVmi.Status.VolumeStatus).To(BeEquivalentTo([]virtv1.VolumeStatus{
				{
					Name:   "existing",
					Target: "",
					PersistentVolumeClaimInfo: &virtv1.PersistentVolumeClaimInfo{
						ClaimName:          "existing",
						FilesystemOverhead: new(virtv1.Percent("0.055"))},
				},
				{
					Name:   "hotplug",
					Target: "",
					Phase:  virtv1.HotplugVolumeDetaching,
					HotplugVolume: &virtv1.HotplugVolumeStatus{
						AttachPodName: "hp-volume-hotplug",
						AttachPodUID:  "abcd",
					},
				},
			}))
			expectPodDoesNotExist(hpPod.Namespace, hpPod.Name)
		})

		DescribeTable("Should requeue if pod is not created before", func(pod *k8sv1.Pod, creationTimeAdd, requeueTime time.Duration, expected bool) {
			var pods []*k8sv1.Pod
			if pod != nil {
				pod.CreationTimestamp.Time = time.Now().Add(creationTimeAdd)
				pods = append(pods, pod)
			}
			requeue, threshold := controller.requeueAfter(pods, requeueTime)
			Expect(requeue).To(Equal(expected))
			if expected {
				Expect(threshold).To(BeNumerically(">", 0))
			}
		},
			Entry("nil pod, should not requeue", nil, time.Duration(0), time.Second, false),
			Entry("created 5 seconds ago, with 1 second requeu time, should not requeue", &k8sv1.Pod{}, -5*time.Second, time.Second, false),
			Entry("created now, with second requeue time, should requeue in second", &k8sv1.Pod{}, time.Duration(0), time.Second, true),
			Entry("created in 2 seconds, with second requeue time, should requeue now", &k8sv1.Pod{}, 2*time.Second, time.Second, true),
		)

		DescribeTable("should clean up attachment pods, based on the number of volumes", func(readyVolumes []*virtv1.Volume, currentPod *k8sv1.Pod, oldPods []*k8sv1.Pod, expectDelete bool) {
			// TODO should disappear
			shouldExpectPodDeletion := func(pod *k8sv1.Pod) {
				// Expect pod deletion
				kubeClient.Fake.PrependReactor("delete", "pods", func(action testing.Action) (handled bool, obj k8sruntime.Object, err error) {
					update, ok := action.(testing.DeleteAction)
					Expect(ok).To(BeTrue())
					Expect(pod.Namespace).To(Equal(update.GetNamespace()))
					return true, nil, nil
				})
			}

			vmi := watchtesting.NewRunningVirtualMachine("testvmi", &k8sv1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "testnode",
				},
			})
			if currentPod == nil && len(oldPods) > 0 {
				currentPod = oldPods[0]
			}
			if expectDelete {
				if currentPod != nil {
					shouldExpectPodDeletion(currentPod)
				}
				if len(oldPods) > 0 {
					for i := range oldPods {
						if i > 0 {
							shouldExpectPodDeletion(oldPods[i])
						}
					}
				}
			}
			err := controller.cleanupAttachmentPods(currentPod, oldPods, vmi, len(readyVolumes))
			Expect(err).ToNot(HaveOccurred())
			if expectDelete {
				eventReasons := []string{}
				if len(oldPods) > 0 {
					for range oldPods {
						eventReasons = append(eventReasons, kvcontroller.SuccessfulDeletePodReason)
					}
				}
				By(fmt.Sprintf("expected events %v", eventReasons))
				testutils.ExpectEvents(recorder, eventReasons...)
			}
		},
			Entry("no volumes, no pods", nil, nil, nil, false),
			Entry("no volumes, pending current pod", nil, &k8sv1.Pod{
				Status: k8sv1.PodStatus{
					Phase: k8sv1.PodPending,
				},
			}, nil, true),
			Entry("no volumes, running current pod", nil, &k8sv1.Pod{
				Status: k8sv1.PodStatus{
					Phase: k8sv1.PodRunning,
				},
			}, nil, true),
			Entry("a volume, running current pod", []*virtv1.Volume{{}}, &k8sv1.Pod{
				Status: k8sv1.PodStatus{
					Phase: k8sv1.PodRunning,
				},
			}, nil, false),
			Entry("no volumes, no current pod, pending oldpod", nil, nil, []*k8sv1.Pod{
				{
					Status: k8sv1.PodStatus{
						Phase: k8sv1.PodPending,
					},
				},
			}, true),
			Entry("no volumes, no current pod, multiple oldpods", nil, nil, []*k8sv1.Pod{
				{
					Status: k8sv1.PodStatus{
						Phase: k8sv1.PodRunning,
					},
				},
				{
					Status: k8sv1.PodStatus{
						Phase: k8sv1.PodRunning,
					},
				},
			}, true),
		)

		DescribeTable("should handle old running pod kept as fallback based on volume status", func(volName string, volPhase virtv1.VolumePhase, inSpec bool, expectDelete bool) {
			vmi := watchtesting.NewRunningVirtualMachine("testvmi", &k8sv1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "testnode",
				},
			})
			vmi.Status.VolumeStatus = []virtv1.VolumeStatus{
				{
					Name:  volName,
					Phase: volPhase,
					HotplugVolume: &virtv1.HotplugVolumeStatus{
						AttachPodName: "old-pod",
						AttachPodUID:  "old-uid",
					},
				},
			}
			if inSpec {
				vmi.Spec.Volumes = []virtv1.Volume{
					{
						Name: volName,
						VolumeSource: virtv1.VolumeSource{
							PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
								PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
									ClaimName: volName + "-pvc",
								},
								Hotpluggable: true,
							},
						},
					},
				}
			} else {
				vmi.Spec.Volumes = []virtv1.Volume{}
			}

			readyVolumes := []*virtv1.Volume{{}}
			oldPod := &k8sv1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "old-pod",
					Namespace: vmi.Namespace,
				},
				Spec: k8sv1.PodSpec{
					Volumes: []k8sv1.Volume{
						{Name: volName},
					},
				},
				Status: k8sv1.PodStatus{
					Phase: k8sv1.PodRunning,
				},
			}
			addPod(oldPod)

			err := controller.cleanupAttachmentPods(nil, []*k8sv1.Pod{oldPod}, vmi, len(readyVolumes))
			Expect(err).ToNot(HaveOccurred())
			if expectDelete {
				testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
				expectPodDoesNotExist(oldPod.Namespace, oldPod.Name)
			} else {
				expectPodExists(oldPod.Namespace, oldPod.Name)
			}
		},
			Entry("should delete when all volumes are Detaching",
				"detaching-vol", virtv1.HotplugVolumeDetaching, false, true),
			Entry("should keep when volume is still in spec",
				"active-vol", virtv1.VolumeReady, true, false),
			Entry("should keep when removed volume is in deletion-blocking phase",
				"blocking-vol", virtv1.VolumeReady, false, false),
		)

		It("should keep old running pod as fallback when it has both a Detaching and an in-spec volume", func() {
			vmi := watchtesting.NewRunningVirtualMachine("testvmi", &k8sv1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "testnode",
				},
			})
			vmi.Spec.Volumes = []virtv1.Volume{
				{
					Name: "active-vol",
					VolumeSource: virtv1.VolumeSource{
						PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
							PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
								ClaimName: "active-pvc",
							},
							Hotpluggable: true,
						},
					},
				},
			}
			vmi.Status.VolumeStatus = []virtv1.VolumeStatus{
				{
					Name:  "detaching-vol",
					Phase: virtv1.HotplugVolumeDetaching,
					HotplugVolume: &virtv1.HotplugVolumeStatus{
						AttachPodName: "old-pod",
						AttachPodUID:  "old-uid",
					},
				},
				{
					Name:  "active-vol",
					Phase: virtv1.VolumeReady,
					HotplugVolume: &virtv1.HotplugVolumeStatus{
						AttachPodName: "old-pod",
						AttachPodUID:  "old-uid",
					},
				},
			}

			readyVolumes := []*virtv1.Volume{{}}
			oldPod := &k8sv1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "old-pod",
					Namespace: vmi.Namespace,
				},
				Spec: k8sv1.PodSpec{
					Volumes: []k8sv1.Volume{
						{Name: "detaching-vol"},
						{Name: "active-vol"},
					},
				},
				Status: k8sv1.PodStatus{
					Phase: k8sv1.PodRunning,
				},
			}
			addPod(oldPod)

			err := controller.cleanupAttachmentPods(nil, []*k8sv1.Pod{oldPod}, vmi, len(readyVolumes))
			Expect(err).ToNot(HaveOccurred())
			expectPodExists(oldPod.Namespace, oldPod.Name)
		})

		DescribeTable("should clean up utility volume attachment pods when replacement pod is running",
			func(includeUtilityPVC bool, includeUtilityMount bool, expectDelete bool) {
				vmi := watchtesting.NewRunningVirtualMachine("testvmi", &k8sv1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "testnode",
					},
				})
				vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{
					{
						Name: "utility-vol",
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "utility-pvc",
						},
					},
				}
				vmi.Status.VolumeStatus = []virtv1.VolumeStatus{
					{
						Name:  "utility-vol",
						Phase: virtv1.HotplugVolumeMounted,
						HotplugVolume: &virtv1.HotplugVolumeStatus{
							AttachPodName: "new-pod",
							AttachPodUID:  "new-uid",
						},
					},
				}

				oldPod := &k8sv1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "old-pod",
						Namespace: vmi.Namespace,
					},
					Spec: k8sv1.PodSpec{
						Volumes: []k8sv1.Volume{
							{
								Name: "utility-vol",
								VolumeSource: k8sv1.VolumeSource{
									PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
										ClaimName: "utility-pvc",
									},
								},
							},
						},
					},
					Status: k8sv1.PodStatus{
						Phase: k8sv1.PodRunning,
					},
				}

				currentPodSpec := k8sv1.PodSpec{
					Volumes: []k8sv1.Volume{
						{
							Name: "hotplug-vol",
							VolumeSource: k8sv1.VolumeSource{
								PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
									ClaimName: "hotplug-pvc",
								},
							},
						},
					},
				}
				if includeUtilityPVC {
					currentPodSpec.Volumes = append([]k8sv1.Volume{
						{
							Name: "utility-vol",
							VolumeSource: k8sv1.VolumeSource{
								PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
									ClaimName: "utility-pvc",
								},
							},
						},
					}, currentPodSpec.Volumes...)
				}
				if includeUtilityMount {
					currentPodSpec.Containers = []k8sv1.Container{
						{
							Name: "hotplug-disk",
							VolumeMounts: []k8sv1.VolumeMount{
								{
									Name:      "utility-vol",
									MountPath: "/utility-vol",
								},
							},
						},
					}
				}
				currentPod := &k8sv1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "new-pod",
						Namespace: vmi.Namespace,
					},
					Spec: currentPodSpec,
					Status: k8sv1.PodStatus{
						Phase: k8sv1.PodRunning,
					},
				}

				addPod(oldPod)

				err := controller.cleanupAttachmentPods(currentPod, []*k8sv1.Pod{oldPod}, vmi, 2)
				Expect(err).ToNot(HaveOccurred())
				if expectDelete {
					testutils.ExpectEvent(recorder, kvcontroller.SuccessfulDeletePodReason)
					expectPodDoesNotExist(oldPod.Namespace, oldPod.Name)
				} else {
					expectPodExists(oldPod.Namespace, oldPod.Name)
				}
			},
			Entry("delete when replacement exposes utility volume", true, true, true),
			Entry("keep when replacement is missing utility volume", false, false, false),
			Entry("keep when replacement has utility PVC without container mount", true, false, false),
		)

		DescribeTable("volumeHandledByCurrentPod",
			func(currentPod *k8sv1.Pod, volumeName string, specVolumes map[string]struct{}, expected bool) {
				Expect(volumeHandledByCurrentPod(volumeName, currentPod, specVolumes)).To(Equal(expected))
			},
			Entry("nil pod", nil, "vol", map[string]struct{}{"vol": {}}, false),
			Entry("pending pod", &k8sv1.Pod{Status: k8sv1.PodStatus{Phase: k8sv1.PodPending}}, "vol", map[string]struct{}{"vol": {}}, false),
			Entry("volume not in spec map", &k8sv1.Pod{Status: k8sv1.PodStatus{Phase: k8sv1.PodRunning}}, "vol", map[string]struct{}{}, false),
			Entry("pvc without container mount", &k8sv1.Pod{
				Status: k8sv1.PodStatus{Phase: k8sv1.PodRunning},
				Spec: k8sv1.PodSpec{
					Volumes: []k8sv1.Volume{
						{
							Name: "vol",
							VolumeSource: k8sv1.VolumeSource{
								PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "pvc"},
							},
						},
					},
				},
			}, "vol", map[string]struct{}{"vol": {}}, false),
			Entry("pvc with volume mount", &k8sv1.Pod{
				Status: k8sv1.PodStatus{Phase: k8sv1.PodRunning},
				Spec: k8sv1.PodSpec{
					Containers: []k8sv1.Container{
						{
							Name: "hotplug-disk",
							VolumeMounts: []k8sv1.VolumeMount{
								{Name: "vol", MountPath: "/vol"},
							},
						},
					},
					Volumes: []k8sv1.Volume{
						{
							Name: "vol",
							VolumeSource: k8sv1.VolumeSource{
								PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "pvc"},
							},
						},
					},
				},
			}, "vol", map[string]struct{}{"vol": {}}, true),
			Entry("pvc with volume device", &k8sv1.Pod{
				Status: k8sv1.PodStatus{Phase: k8sv1.PodRunning},
				Spec: k8sv1.PodSpec{
					Containers: []k8sv1.Container{
						{
							Name: "hotplug-disk",
							VolumeDevices: []k8sv1.VolumeDevice{
								{Name: "vol", DevicePath: "/path/vol/uid"},
							},
						},
					},
					Volumes: []k8sv1.Volume{
						{
							Name: "vol",
							VolumeSource: k8sv1.VolumeSource{
								PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "pvc"},
							},
						},
					},
				},
			}, "vol", map[string]struct{}{"vol": {}}, true),
		)
	})

	Context("topology hints", func() {

		getVmiWithInvTsc := func() *virtv1.VirtualMachineInstance {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Spec.Architecture = "amd64"
			vmi.Spec.Domain.CPU = &virtv1.CPU{
				Features: []virtv1.CPUFeature{
					{
						Name:   "invtsc",
						Policy: "require",
					},
				},
			}

			return vmi
		}

		getVmiWithReenlightenment := func() *virtv1.VirtualMachineInstance {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Spec.Architecture = "amd64"
			vmi.Spec.Domain.Features = &virtv1.Features{
				Hyperv: &virtv1.FeatureHyperv{
					Reenlightenment: &virtv1.FeatureState{Enabled: new(true)},
				},
			}

			return vmi
		}

		expectTopologyHintsDefined := func(vmi *virtv1.VirtualMachineInstance, value gomegaTypes.GomegaMatcher) {
			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(topology.AreTSCFrequencyTopologyHintsDefined(updatedVmi)).To(value)
		}

		Context("needs to be set when", func() {
			It("invtsc feature exists", func() {
				vmi := getVmiWithInvTsc()
				addVirtualMachine(vmi)
				sanityExecute()
				expectTopologyHintsDefined(vmi, BeTrue())
			})

			Context("HyperV reenlightenment is enabled", func() {
				var vmi *virtv1.VirtualMachineInstance

				BeforeEach(func() {
					vmi = getVmiWithReenlightenment()
				})

				When("TSC frequency is exposed", func() {
					It("topology hints need to be set", func() {
						addVirtualMachine(vmi)
						sanityExecute()
						expectTopologyHintsDefined(vmi, BeTrue())
					})
				})

				When("TSC frequency is not exposed", func() {
					unexposeTscFrequency := func(requirement topology.TscFrequencyRequirementType) {
						mockHinter := topology.NewMockHinter(gomock.NewController(GinkgoT()))
						mockHinter.EXPECT().TopologyHintsForVMI(gomock.Any()).Return(nil, requirement, fmt.Errorf("tsc frequency is not exposed on the cluster")).AnyTimes()
						mockHinter.EXPECT().IsTscFrequencyRequired(gomock.Any()).Return(requirement == topology.RequiredForBoot)
						controller.topologyHinter = mockHinter
					}

					It("topology hints don't need to be set and VMI needs to be non-migratable", func() {
						unexposeTscFrequency(topology.RequiredForMigration)
						// Make sure no update occurs
						addVirtualMachine(vmi)
						sanityExecute()
						expectTopologyHintsDefined(vmi, BeFalse())
						expectMatchingPodCreation(vmi)
						testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
					})
				})

			})

		})

		Context("pod creation", func() {

			It("does not need to happen if tsc requirement is of type RequiredForBoot", func() {
				vmi := getVmiWithInvTsc()
				Expect(topology.GetTscFrequencyRequirement(vmi).Type).To(Equal(topology.RequiredForBoot))

				addVirtualMachine(vmi)
				sanityExecute()
				expectTopologyHintsDefined(vmi, BeTrue())
			})

			It("does not need to happen if tsc requirement is of type RequiredForMigration", func() {
				vmi := getVmiWithReenlightenment()
				Expect(topology.GetTscFrequencyRequirement(vmi).Type).To(Equal(topology.RequiredForMigration))
				addVirtualMachine(vmi)

				sanityExecute()
				expectTopologyHintsDefined(vmi, BeTrue())
			})

			It("does not need to happen if tsc requirement is of type NotRequired", func() {
				vmi := newPendingVirtualMachine("testvmi")
				Expect(topology.GetTscFrequencyRequirement(vmi).Type).To(Equal(topology.NotRequired))
				addVirtualMachine(vmi)

				sanityExecute()

				testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
				expectMatchingPodCreation(vmi)
			})
		})

		Context("decentralized live migration", func() {
			It("should set the topology hints when the VMI is created", func() {
				vmi := getVmiWithReenlightenment()
				vmi.Annotations[virtv1.CreateMigrationTarget] = "true"
				addVirtualMachine(vmi)
				sanityExecute()
				expectTopologyHintsDefined(vmi, BeTrue())
				updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedVmi.Status.Phase).To(Equal(virtv1.WaitingForSync))
			})

			DescribeTable("should transition migration target to WaitingForSync when pod is down", func(vmiPhase virtv1.VirtualMachineInstancePhase, podPhase k8sv1.PodPhase) {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = vmiPhase
				vmi.Status.NodeName = "targetnode"
				if vmi.Annotations == nil {
					vmi.Annotations = make(map[string]string)
				}
				vmi.Annotations[virtv1.CreateMigrationTarget] = "true"
				vmi.Status.MigrationState = &virtv1.VirtualMachineInstanceMigrationState{
					TargetNode: "targetnode",
					SourceNode: "sourcenode",
				}

				pod := newPodForVirtualMachine(vmi, podPhase)
				pod.Spec.NodeName = "targetnode"

				addActivePods(vmi, pod.UID, "targetnode")
				addVirtualMachine(vmi)
				addPod(pod)

				sanityExecute()

				updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedVmi.Status.Phase).To(Equal(virtv1.WaitingForSync))
			},
				Entry("Scheduled VMI with Failed pod", virtv1.Scheduled, k8sv1.PodFailed),
				Entry("Scheduled VMI with Succeeded pod", virtv1.Scheduled, k8sv1.PodSucceeded),
			)

			It("should transition scheduled migration target to WaitingForSync when migration failed even if pod is running", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Scheduled
				vmi.Status.NodeName = "targetnode"
				if vmi.Annotations == nil {
					vmi.Annotations = make(map[string]string)
				}
				vmi.Annotations[virtv1.CreateMigrationTarget] = "true"
				vmi.Status.MigrationState = &virtv1.VirtualMachineInstanceMigrationState{
					TargetNode: "targetnode",
					SourceNode: "sourcenode",
					Failed:     true,
					Completed:  true,
				}

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				pod.Spec.NodeName = "targetnode"

				addVirtualMachine(vmi)
				addActivePods(vmi, pod.UID, "targetnode")
				addPod(pod)

				sanityExecute()

				updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedVmi.Status.Phase).To(Equal(virtv1.WaitingForSync))
			})

			DescribeTable("should keep migration target in WaitingForSync when pod is down", func(podPhase k8sv1.PodPhase) {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.WaitingForSync
				vmi.Status.NodeName = "targetnode"
				if vmi.Annotations == nil {
					vmi.Annotations = make(map[string]string)
				}
				vmi.Annotations[virtv1.CreateMigrationTarget] = "true"

				pod := newPodForVirtualMachine(vmi, podPhase)
				pod.Spec.NodeName = "targetnode"

				addVirtualMachine(vmi)
				addActivePods(vmi, pod.UID, "targetnode")
				addPod(pod)

				sanityExecute()

				updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedVmi.Status.Phase).To(Equal(virtv1.WaitingForSync))
			},
				Entry("Failed pod", k8sv1.PodFailed),
				Entry("Succeeded pod", k8sv1.PodSucceeded),
			)

			It("should keep migration target in WaitingForSync when migration failed and pod is running", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.WaitingForSync
				vmi.Status.NodeName = "targetnode"
				if vmi.Annotations == nil {
					vmi.Annotations = make(map[string]string)
				}
				vmi.Annotations[virtv1.CreateMigrationTarget] = "true"
				vmi.Status.MigrationState = &virtv1.VirtualMachineInstanceMigrationState{
					TargetNode: "targetnode",
					SourceNode: "sourcenode",
					Failed:     true,
					Completed:  true,
				}

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)
				pod.Spec.NodeName = "targetnode"

				addVirtualMachine(vmi)
				addActivePods(vmi, pod.UID, "targetnode")
				addPod(pod)

				sanityExecute()

				updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedVmi.Status.Phase).To(Equal(virtv1.WaitingForSync))
			})

			It("should transition running non-target VMI to Failed when pod disappears", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running
				vmi.Status.NodeName = "somenode"

				addVirtualMachine(vmi)

				sanityExecute()
				expectVMIBeInPhase(vmi.Namespace, vmi.Name, virtv1.Failed)
			})

			DescribeTable("should not let migration target escape WaitingForSync via Scheduling", func(podPhase k8sv1.PodPhase) {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.WaitingForSync
				vmi.Status.NodeName = "targetnode"
				if vmi.Annotations == nil {
					vmi.Annotations = make(map[string]string)
				}
				vmi.Annotations[virtv1.CreateMigrationTarget] = "true"

				pod := newPodForVirtualMachine(vmi, podPhase)
				pod.Spec.NodeName = "targetnode"

				addVirtualMachine(vmi)
				addActivePods(vmi, pod.UID, "targetnode")
				addPod(pod)

				sanityExecute()

				updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedVmi.Status.Phase).To(Equal(virtv1.WaitingForSync))
			},
				Entry("pod in Failed phase", k8sv1.PodFailed),
				Entry("pod in Succeeded phase", k8sv1.PodSucceeded),
			)

			DescribeTable("should transition scheduling migration target to WaitingForSync when pod is down", func(podPhase k8sv1.PodPhase) {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Scheduling
				vmi.Status.NodeName = "targetnode"
				if vmi.Annotations == nil {
					vmi.Annotations = make(map[string]string)
				}
				vmi.Annotations[virtv1.CreateMigrationTarget] = "true"

				pod := newPodForVirtualMachine(vmi, podPhase)
				pod.Spec.NodeName = "targetnode"

				addVirtualMachine(vmi)
				addPod(pod)

				sanityExecute()

				updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedVmi.Status.Phase).To(Equal(virtv1.WaitingForSync))
			},
				Entry("pod in Failed phase", k8sv1.PodFailed),
				Entry("pod in Succeeded phase", k8sv1.PodSucceeded),
			)

			It("should transition scheduling migration target to WaitingForSync when pod disappears", func() {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Scheduling
				if vmi.Annotations == nil {
					vmi.Annotations = make(map[string]string)
				}
				vmi.Annotations[virtv1.CreateMigrationTarget] = "true"

				addVirtualMachine(vmi)

				sanityExecute()

				updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(updatedVmi.Status.Phase).To(Equal(virtv1.WaitingForSync))
			})
		})
	})

	Context("auto attach VSOCK", func() {
		It("should allocate CID when VirtualMachineInstance is scheduled", func() {
			vmi := newPendingVirtualMachine("testvmi")
			setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.GuestNotRunningReason)
			vmi.Status.Phase = virtv1.Scheduling
			vmi.Spec.Domain.Devices.AutoattachVSOCK = new(true)
			pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

			addVirtualMachine(vmi)
			addPod(pod)
			sanityExecute()

			expectVMIScheduledState(vmi)
			updatedVmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVmi.Status.VSOCKCID).NotTo(BeNil())
		})

		It("should recycle the CID when the pods are deleted", func() {
			alc := &fakeAllocator{}
			controller.cidsMap = alc

			vmi := newPendingVirtualMachine("testvmi")
			vmi.Spec.Domain.Devices.AutoattachVSOCK = new(true)
			Expect(controller.cidsMap.Allocate(vmi)).To(Succeed())
			vmi.Status.Phase = virtv1.Succeeded
			addVirtualMachine(vmi)

			Expect(controller.vmiIndexer.Delete(vmi)).To(Succeed())
			sanityExecute()

			Expect(alc.calls).To(ConsistOf([]string{"Allocate", "Remove"}))
		})

	})

	Context("Aggregating DataVolume conditions", func() {

		dvVolumeSource1 := virtv1.VolumeSource{
			DataVolume: &virtv1.DataVolumeSource{
				Name: "test1",
			},
		}
		dvVolumeSource2 := virtv1.VolumeSource{
			DataVolume: &virtv1.DataVolumeSource{
				Name: "test2",
			},
		}
		dvVolumeSource3 := virtv1.VolumeSource{
			DataVolume: &virtv1.DataVolumeSource{
				Name: "test3",
			},
		}
		DescribeTable("Should aggregate conditions from 3 DataVolumes on VMI status",
			func(dvConds1, dvConds2, dvConds3 []cdiv1.DataVolumeCondition, expectedStatus k8sv1.ConditionStatus, expectedMessage string) {
				vmi := newPendingVirtualMachine("testvmi")

				vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
					Name:         "test1",
					VolumeSource: dvVolumeSource1,
				})
				vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
					Name:         "test2",
					VolumeSource: dvVolumeSource2,
				})
				vmi.Spec.Volumes = append(vmi.Spec.Volumes, virtv1.Volume{
					Name:         "test3",
					VolumeSource: dvVolumeSource3,
				})

				dvPVC1 := newPvc(vmi.Namespace, "test1")
				dvPVC2 := newPvc(vmi.Namespace, "test2")
				dvPVC3 := newPvc(vmi.Namespace, "test3")
				// we are mocking a successful DataVolume. we expect the PVC to
				// be available in the store if DV is successful.
				addDataVolumePVC(dvPVC1)
				addDataVolumePVC(dvPVC2)
				addDataVolumePVC(dvPVC3)

				dataVolume1 := newDv(vmi.Namespace, "test1", cdiv1.Unknown)
				dataVolume2 := newDv(vmi.Namespace, "test2", cdiv1.Unknown)
				dataVolume3 := newDv(vmi.Namespace, "test3", cdiv1.Unknown)
				for _, c := range dvConds1 {
					setDataVolumeCondition(dataVolume1, c)
				}
				for _, c := range dvConds2 {
					setDataVolumeCondition(dataVolume2, c)
				}
				for _, c := range dvConds3 {
					setDataVolumeCondition(dataVolume3, c)
				}

				addVirtualMachine(vmi)
				addDataVolume(dataVolume1)
				addDataVolume(dataVolume2)
				addDataVolume(dataVolume3)

				sanityExecute()
				testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
				expectMatchingPodCreation(vmi)
				expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name,
					ContainElement(
						MatchFields(IgnoreExtras,
							Fields{
								"Type":    BeEquivalentTo(virtv1.VirtualMachineInstanceDataVolumesReady),
								"Status":  BeEquivalentTo(expectedStatus),
								"Message": BeEquivalentTo(expectedMessage),
							},
						),
					),
				)
			},
			Entry("3 ready DataVolumes",
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionTrue},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionTrue},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionTrue},
				},
				k8sv1.ConditionTrue,
				"All of the VMI's DVs are bound and ready",
			),
			Entry("2 ready DataVolumes, 1 not ready",
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionTrue},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionFalse},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionTrue},
				},
				k8sv1.ConditionFalse,
				"Not all of the VMI's DVs are ready",
			),
			Entry("3 Unknown DataVolumes",
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionUnknown},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionUnknown},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionUnknown},
				},
				k8sv1.ConditionUnknown,
				"Not all of the VMI's DVs are ready",
			),
			Entry("2 ready, 1 unknown",
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionTrue},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionTrue},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionUnknown},
				},
				k8sv1.ConditionUnknown,
				"Not all of the VMI's DVs are ready",
			),
			Entry("1 ready, 1 not ready, 1 unknown",
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionTrue},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionFalse},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionUnknown},
				},
				k8sv1.ConditionFalse,
				"Not all of the VMI's DVs are ready",
			),
			Entry("1 ready, 1 unknown, 1 not ready",
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionTrue},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionUnknown},
				},
				[]cdiv1.DataVolumeCondition{
					{Type: cdiv1.DataVolumeReady, Status: k8sv1.ConditionFalse},
				},
				k8sv1.ConditionFalse,
				"Not all of the VMI's DVs are ready",
			),
		)
	})

	Context("When a migration exists", func() {
		It("should delay pod creation if the migration is running", func() {
			vmi := newPendingVirtualMachine("testvmi")

			addVirtualMachine(vmi)

			migration := &virtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: vmi.Name + "-",
					Namespace:    vmi.Namespace,
				},
				Spec: virtv1.VirtualMachineInstanceMigrationSpec{
					VMIName: vmi.Name,
				},
				Status: virtv1.VirtualMachineInstanceMigrationStatus{
					Phase: virtv1.MigrationRunning,
				},
			}
			Expect(controller.migrationIndexer.Add(migration)).To(Succeed())

			sanityExecute()
			// Not expecting pod creation event, test will fail if one gets created
			pods, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{LabelSelector: fmt.Sprintf("%s=%s", virtv1.CreatedByLabel, string(vmi.UID))})
			Expect(err).ToNot(HaveOccurred())
			Expect(pods.Items).To(BeEmpty())
		})

		It("should ignore the migration if it's not running", func() {
			vmi := newPendingVirtualMachine("testvmi")

			addVirtualMachine(vmi)

			migration := &virtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: vmi.Name + "-",
					Namespace:    vmi.Namespace,
				},
				Spec: virtv1.VirtualMachineInstanceMigrationSpec{
					VMIName: vmi.Name,
				},
				Status: virtv1.VirtualMachineInstanceMigrationStatus{
					Phase: virtv1.MigrationSucceeded,
				},
			}
			Expect(controller.migrationIndexer.Add(migration)).To(Succeed())

			sanityExecute()
			testutils.ExpectEvent(recorder, kvcontroller.SuccessfulCreatePodReason)
			expectMatchingPodCreation(vmi)
		})
	})

	Context("Event handling", func() {
		indexVMI := func(vmi *virtv1.VirtualMachineInstance) {
			Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())
			_, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
		}

		pvcWith := func(requestSize, capacity, rv string) *k8sv1.PersistentVolumeClaim {
			pvc := newPvc("default", "testpvc")
			pvc.Spec.Resources.Requests = k8sv1.ResourceList{
				k8sv1.ResourceStorage: resource.MustParse(requestSize),
			}
			pvc.Status.Capacity = k8sv1.ResourceList{
				k8sv1.ResourceStorage: resource.MustParse(capacity),
			}
			pvc.ObjectMeta.ResourceVersion = rv
			return pvc
		}

		DescribeTable("updatePVC", func(newReq, newCap, newRV string, expectEnqueue bool) {
			vmi := libvmi.New(
				libvmi.WithName("testvmi"),
				libvmi.WithNamespace("default"),
				libvmi.WithDataVolume("myvolume", "testpvc"),
			)
			indexVMI(vmi)

			oldPVC := pvcWith("50Gi", "50Gi", "1")
			newPVC := pvcWith(newReq, newCap, newRV)

			addDataVolumePVC(oldPVC)
			controller.updatePVC(oldPVC, newPVC)

			if expectEnqueue {
				Eventually(func() int {
					return mockQueue.Len()
				}, time.Second, 100*time.Millisecond).Should(Equal(1))

				item, _ := mockQueue.Get()
				Expect(item).To(Equal("default/testvmi"))
			} else {
				Consistently(func() int {
					return mockQueue.Len()
				}, time.Second, 100*time.Millisecond).Should(Equal(0))
			}
		},
			Entry("should enqueue when requested size changes", "100Gi", "50Gi", "2", true),
			Entry("should enqueue when capacity changes", "50Gi", "100Gi", "2", true),
			Entry("should not enqueue when nothing changed", "50Gi", "50Gi", "2", false),
			Entry("should not enqueue when resource version is the same", "10Gi", "50Gi", "1", false),
		)

		It("should enqueue the VMI of a utility volume when its PVC is added", func() {
			vmi := libvmi.New(
				libvmi.WithName("testvmi"),
				libvmi.WithNamespace("default"),
			)
			vmi.Spec.UtilityVolumes = []virtv1.UtilityVolume{{
				Name:                              "utility-vol",
				PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "utility-pvc"},
			}}
			indexVMI(vmi)

			controller.addPVC(newPvc("default", "utility-pvc"))

			Expect(mockQueue.Len()).To(Equal(1))
			item, _ := mockQueue.Get()
			Expect(item).To(Equal("default/testvmi"))
		})
	})

	Context("Automatic Migration Requirement", func() {
		noConditionMatcher := Not(ContainElement(MatchFields(IgnoreExtras,
			Fields{
				"Type": Equal(virtv1.VirtualMachineInstanceMigrationRequired),
			})))

		falseConditionMatcher := ContainElement(MatchFields(IgnoreExtras,
			Fields{
				"Type":   Equal(virtv1.VirtualMachineInstanceMigrationRequired),
				"Status": Equal(k8sv1.ConditionFalse),
				"Reason": Equal(virtv1.VirtualMachineInstanceReasonAutoMigrationPending),
			}))

		trueConditionMatcher := ContainElement(MatchFields(IgnoreExtras,
			Fields{
				"Type":   Equal(virtv1.VirtualMachineInstanceMigrationRequired),
				"Status": Equal(k8sv1.ConditionTrue),
				"Reason": Equal(virtv1.VirtualMachineInstanceReasonAutoMigrationDueToLiveUpdate),
			}))

		DescribeTable("Auto migration logic",
			func(existingCondition *virtv1.VirtualMachineInstanceCondition, evaluator migrationEvaluator, matcher gomegaTypes.GomegaMatcher) {
				vmi := newPendingVirtualMachine("testvmi")
				vmi.Status.Phase = virtv1.Running

				if existingCondition != nil {
					vmi.Status.Conditions = append(vmi.Status.Conditions, *existingCondition)
				}

				pod := newPodForVirtualMachine(vmi, k8sv1.PodRunning)

				addVirtualMachine(vmi)
				addPod(pod)
				addActivePods(vmi, pod.UID, "")

				controller.netMigrationEvaluator = evaluator
				sanityExecute()

				expectVMIWithMatcherConditions(vmi.Namespace, vmi.Name, matcher)
			},
			Entry("should not set the condition when there is no condition and evaluator returns Unknown",
				nil,
				stubMigrationEvaluator{result: k8sv1.ConditionUnknown},
				noConditionMatcher,
			),
			Entry("should set the condition to false when there is no condition and evaluator returns False",
				nil,
				stubMigrationEvaluator{result: k8sv1.ConditionFalse},
				falseConditionMatcher,
			),
			Entry("should set the condition to false when there is no condition and evaluator returns True",
				nil,
				stubMigrationEvaluator{result: k8sv1.ConditionTrue},
				trueConditionMatcher,
			),
			Entry("should keep the False condition when there is a False condition and evaluator returns False",
				&virtv1.VirtualMachineInstanceCondition{
					Type:   virtv1.VirtualMachineInstanceMigrationRequired,
					Status: k8sv1.ConditionFalse,
					Reason: virtv1.VirtualMachineInstanceReasonAutoMigrationPending,
				},
				stubMigrationEvaluator{result: k8sv1.ConditionFalse},
				falseConditionMatcher,
			),
			Entry("should keep the True condition when there is a True condition and evaluator returns False",
				&virtv1.VirtualMachineInstanceCondition{
					Type:   virtv1.VirtualMachineInstanceMigrationRequired,
					Status: k8sv1.ConditionTrue,
					Reason: virtv1.VirtualMachineInstanceReasonAutoMigrationDueToLiveUpdate,
				},
				stubMigrationEvaluator{result: k8sv1.ConditionFalse},
				trueConditionMatcher,
			),
			Entry("should set the condition to True when there is a False condition and evaluator returns True",
				&virtv1.VirtualMachineInstanceCondition{
					Type:   virtv1.VirtualMachineInstanceMigrationRequired,
					Status: k8sv1.ConditionFalse,
					Reason: virtv1.VirtualMachineInstanceReasonAutoMigrationPending,
				},
				stubMigrationEvaluator{result: k8sv1.ConditionTrue},
				trueConditionMatcher,
			),
			Entry("should remove the condition when there is a False condition and evaluator returns Unknown",
				&virtv1.VirtualMachineInstanceCondition{
					Type:   virtv1.VirtualMachineInstanceMigrationRequired,
					Status: k8sv1.ConditionFalse,
					Reason: virtv1.VirtualMachineInstanceReasonAutoMigrationPending,
				},
				stubMigrationEvaluator{result: k8sv1.ConditionUnknown},
				noConditionMatcher,
			),
			Entry("should remove the condition when there is a True condition and evaluator returns Unknown",
				&virtv1.VirtualMachineInstanceCondition{
					Type:   virtv1.VirtualMachineInstanceMigrationRequired,
					Status: k8sv1.ConditionTrue,
					Reason: virtv1.VirtualMachineInstanceReasonAutoMigrationDueToLiveUpdate,
				},
				stubMigrationEvaluator{result: k8sv1.ConditionUnknown},
				noConditionMatcher,
			),
		)
	})

	Context("setActivePods", func() {
		type podSpec struct {
			phase    k8sv1.PodPhase
			uid      string
			name     string
			nodeName string
		}

		DescribeTable("should only include non-terminated pods", func(pods []podSpec, expectedLen int, expectedEntries map[types.UID]string) {
			vmi := newPendingVirtualMachine("testvmi")
			vmi.Status.Phase = virtv1.Running

			for _, ps := range pods {
				pod := newPodForVirtualMachine(vmi, ps.phase)
				pod.UID = types.UID(ps.uid)
				pod.Name = ps.name
				pod.Spec.NodeName = ps.nodeName
				Expect(controller.podIndexer.Add(pod)).To(Succeed())
			}

			updatedVMI, err := controller.setActivePods(vmi)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVMI.Status.ActivePods).To(HaveLen(expectedLen))
			for uid, node := range expectedEntries {
				Expect(updatedVMI.Status.ActivePods).To(HaveKeyWithValue(uid, node))
			}
		},
			Entry("excludes succeeded pods",
				[]podSpec{
					{k8sv1.PodRunning, "running-uid", "running-pod", "node1"},
					{k8sv1.PodSucceeded, "succeeded-uid", "succeeded-pod", "node2"},
				},
				1, map[types.UID]string{"running-uid": "node1"},
			),
			Entry("excludes failed pods",
				[]podSpec{
					{k8sv1.PodRunning, "running-uid", "running-pod", "node1"},
					{k8sv1.PodFailed, "failed-uid", "failed-pod", "node2"},
				},
				1, map[types.UID]string{"running-uid": "node1"},
			),
			Entry("keeps only target pod after migration",
				[]podSpec{
					{k8sv1.PodSucceeded, "source-uid", "source-pod", "source-node"},
					{k8sv1.PodRunning, "target-uid", "target-pod", "target-node"},
				},
				1, map[types.UID]string{"target-uid": "target-node"},
			),
			Entry("includes pending pods",
				[]podSpec{
					{k8sv1.PodPending, "pending-uid", "pending-pod", "node1"},
				},
				1, map[types.UID]string{"pending-uid": "node1"},
			),
			Entry("includes unknown pods",
				[]podSpec{
					{k8sv1.PodUnknown, "unknown-uid", "unknown-pod", "node1"},
				},
				1, map[types.UID]string{"unknown-uid": "node1"},
			),
			Entry("produces empty map when all pods are terminated",
				[]podSpec{
					{k8sv1.PodSucceeded, "succeeded-uid", "succeeded-pod", "node1"},
				},
				0, map[types.UID]string{},
			),
		)
	})

	Context("VMState in-use lock holder liveness", func() {
		const holderUID = "holder-uid"

		newHolderVMI := func() *virtv1.VirtualMachineInstance {
			vmi := newPendingVirtualMachine("vmstate-holder")
			vmi.UID = holderUID
			vmi.Status.Phase = virtv1.Running
			return vmi
		}

		It("should report the holder as running for a matching non-final VMI without a deletion timestamp", func() {
			vmi := newHolderVMI()
			Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

			Expect(controller.isVMStateHolderRunning(vmi.Namespace, holderUID)).To(BeTrue())
		})

		It("should not report the holder as running for a matching final VMI", func() {
			vmi := newHolderVMI()
			vmi.Status.Phase = virtv1.Succeeded
			Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

			Expect(controller.isVMStateHolderRunning(vmi.Namespace, holderUID)).To(BeFalse())
		})

		It("should not report the holder as running for a matching VMI with a deletion timestamp", func() {
			vmi := newHolderVMI()
			now := metav1.Now()
			vmi.DeletionTimestamp = &now
			Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

			Expect(controller.isVMStateHolderRunning(vmi.Namespace, holderUID)).To(BeFalse())
		})

		It("should not report the holder as running when no VMI has the holder UID", func() {
			vmi := newHolderVMI()
			vmi.UID = "some-other-uid"
			Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

			Expect(controller.isVMStateHolderRunning(vmi.Namespace, holderUID)).To(BeFalse())
		})

		It("should not report the holder as running when the matching VMI is in a different namespace", func() {
			vmi := newHolderVMI()
			vmi.Namespace = "other-namespace"
			Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

			Expect(controller.isVMStateHolderRunning(k8sv1.NamespaceDefault, holderUID)).To(BeFalse())
		})
	})
})

func newDv(namespace string, name string, phase cdiv1.DataVolumePhase) *cdiv1.DataVolume {
	dv := &cdiv1.DataVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Status: cdiv1.DataVolumeStatus{
			Phase: phase,
		},
	}

	// mock phase coherent conditions
	switch phase {
	case cdiv1.Pending,
		cdiv1.WaitForFirstConsumer,
		cdiv1.PendingPopulation:
		dv.Status.Conditions = []cdiv1.DataVolumeCondition{
			{
				Type:   cdiv1.DataVolumeBound,
				Status: k8sv1.ConditionFalse,
			},
			{
				Type:   cdiv1.DataVolumeRunning,
				Status: k8sv1.ConditionFalse,
			},
			{
				Type:   cdiv1.DataVolumeReady,
				Status: k8sv1.ConditionFalse,
			},
		}
	case cdiv1.PVCBound:
		dv.Status.Conditions = []cdiv1.DataVolumeCondition{
			{
				Type:   cdiv1.DataVolumeBound,
				Status: k8sv1.ConditionTrue,
			},
			{
				Type:   cdiv1.DataVolumeRunning,
				Status: k8sv1.ConditionFalse,
			},
			{
				Type:   cdiv1.DataVolumeReady,
				Status: k8sv1.ConditionFalse,
			},
		}
	case cdiv1.ImportScheduled,
		cdiv1.ImportInProgress,
		cdiv1.CloneScheduled,
		cdiv1.CloneInProgress,
		cdiv1.SnapshotForSmartCloneInProgress,
		cdiv1.CloneFromSnapshotSourceInProgress,
		cdiv1.SmartClonePVCInProgress,
		cdiv1.CSICloneInProgress,
		cdiv1.ExpansionInProgress,
		cdiv1.NamespaceTransferInProgress,
		cdiv1.UploadScheduled,
		cdiv1.UploadReady:
		dv.Status.Conditions = []cdiv1.DataVolumeCondition{
			{
				Type:   cdiv1.DataVolumeBound,
				Status: k8sv1.ConditionTrue,
			},
			{
				Type:   cdiv1.DataVolumeRunning,
				Status: k8sv1.ConditionTrue,
			},
			{
				Type:   cdiv1.DataVolumeReady,
				Status: k8sv1.ConditionFalse,
			},
		}
	case cdiv1.Succeeded:
		dv.Status.Conditions = []cdiv1.DataVolumeCondition{
			{
				Type:   cdiv1.DataVolumeBound,
				Status: k8sv1.ConditionTrue,
			},
			{
				Type:   cdiv1.DataVolumeRunning,
				Status: k8sv1.ConditionFalse,
			},
			{
				Type:   cdiv1.DataVolumeReady,
				Status: k8sv1.ConditionTrue,
			},
		}
	case cdiv1.Failed, cdiv1.Paused:
		dv.Status.Conditions = []cdiv1.DataVolumeCondition{
			{
				Type:   cdiv1.DataVolumeBound,
				Status: k8sv1.ConditionTrue,
			},
			{
				Type:   cdiv1.DataVolumeRunning,
				Status: k8sv1.ConditionFalse,
			},
			{
				Type:   cdiv1.DataVolumeReady,
				Status: k8sv1.ConditionFalse,
			},
		}
	case cdiv1.Unknown:
	default:
		dv.Status.Conditions = []cdiv1.DataVolumeCondition{
			{
				Type:   cdiv1.DataVolumeBound,
				Status: k8sv1.ConditionUnknown,
			},
			{
				Type:   cdiv1.DataVolumeRunning,
				Status: k8sv1.ConditionUnknown,
			},
			{
				Type:   cdiv1.DataVolumeReady,
				Status: k8sv1.ConditionUnknown,
			},
		}
	}

	return dv
}

func newPvc(namespace string, name string) *k8sv1.PersistentVolumeClaim {
	return &k8sv1.PersistentVolumeClaim{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PersistentVolumeClaim",
			APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
	}
}

func newPvcWithOwner(namespace string, name string, ownerName string, isController *bool) *k8sv1.PersistentVolumeClaim {
	return &k8sv1.PersistentVolumeClaim{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PersistentVolumeClaim",
			APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind:       "DataVolume",
					Name:       ownerName,
					Controller: isController,
				},
			},
		},
	}
}

func newPendingVirtualMachine(name string) *virtv1.VirtualMachineInstance {
	vmi := api.NewMinimalVMI(name)
	vmi.UID = "1234"
	vmi.Status.Phase = virtv1.Pending
	setReadyCondition(vmi, k8sv1.ConditionFalse, virtv1.PodNotExistsReason)
	kvcontroller.SetLatestApiVersionAnnotation(vmi)
	return vmi
}

func setReadyCondition(vmi *virtv1.VirtualMachineInstance, status k8sv1.ConditionStatus, reason string) {
	kvcontroller.NewVirtualMachineInstanceConditionManager().RemoveCondition(vmi, virtv1.VirtualMachineInstanceReady)
	vmi.Status.Conditions = append(vmi.Status.Conditions, virtv1.VirtualMachineInstanceCondition{
		Type:   virtv1.VirtualMachineInstanceReady,
		Status: status,
		Reason: reason,
	})
}

func setDataVolumeCondition(dv *cdiv1.DataVolume, cond cdiv1.DataVolumeCondition) {
	for i := range dv.Status.Conditions {
		c := &dv.Status.Conditions[i]
		if c.Type == cond.Type {
			c.Status = cond.Status
			c.Message = cond.Message
			c.Reason = cond.Reason
			return
		}
	}
	dv.Status.Conditions = append(dv.Status.Conditions, cond)
}

func newPodForVirtualMachine(vmi *virtv1.VirtualMachineInstance, phase k8sv1.PodPhase) *k8sv1.Pod {
	podAnnotations := map[string]string{
		virtv1.DomainAnnotation:         vmi.Name,
		descheduler.EvictOnlyAnnotation: "",
	}
	return &k8sv1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: vmi.Namespace,
			UID:       "virt-launch-uid",
			Labels: map[string]string{
				virtv1.AppLabel:       "virt-launcher",
				virtv1.CreatedByLabel: string(vmi.UID),
			},
			Annotations: podAnnotations,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(vmi, virtv1.VirtualMachineInstanceGroupVersionKind),
			},
		},
		Status: k8sv1.PodStatus{
			Phase: phase,
			ContainerStatuses: []k8sv1.ContainerStatus{
				{Ready: false, Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}}},
			},
			Conditions: []k8sv1.PodCondition{
				{
					Type:   virtv1.VirtualMachineUnpaused,
					Status: k8sv1.ConditionTrue,
				},
			},
		},
	}
}

func newHotplugPVC(name, namespace string, phase k8sv1.PersistentVolumeClaimPhase) *k8sv1.PersistentVolumeClaim {
	return &k8sv1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "v1alpha1",
					Kind:       "DataVolume",
					Name:       name,
					Controller: new(true),
				},
			},
		},
		Spec: k8sv1.PersistentVolumeClaimSpec{
			AccessModes: []k8sv1.PersistentVolumeAccessMode{
				k8sv1.ReadOnlyMany,
			},
		},
		Status: k8sv1.PersistentVolumeClaimStatus{
			Phase: phase,
		},
	}
}

func newPodForVirtlauncher(virtlauncher *k8sv1.Pod, name, uid string, phase k8sv1.PodPhase) *k8sv1.Pod {
	return &k8sv1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: virtlauncher.Namespace,
			UID:       types.UID(uid),
			OwnerReferences: []metav1.OwnerReference{
				{
					Name:       virtlauncher.Name,
					Kind:       "Pod",
					APIVersion: "v1",
					Controller: new(true),
					UID:        virtlauncher.UID,
				},
			},
		},
		Status: k8sv1.PodStatus{
			Phase: phase,
		},
		Spec: k8sv1.PodSpec{
			// +2 for empty dir and token
			Volumes: []k8sv1.Volume{
				{
					Name: "hotplug-disks",
					VolumeSource: k8sv1.VolumeSource{
						EmptyDir: &k8sv1.EmptyDirVolumeSource{},
					},
				},
				{
					Name: "default-token",
					VolumeSource: k8sv1.VolumeSource{
						Secret: &k8sv1.SecretVolumeSource{},
					},
				},
			},
		},
	}
}

func addVolumeStatuses(vmi *virtv1.VirtualMachineInstance, volumeStatuses ...virtv1.VolumeStatus) *virtv1.VirtualMachineInstance {
	vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, volumeStatuses...)
	return vmi
}

func addActivePods(vmi *virtv1.VirtualMachineInstance, podUID types.UID, hostName string) *virtv1.VirtualMachineInstance {

	if vmi.Status.ActivePods != nil {
		vmi.Status.ActivePods[podUID] = hostName
	} else {
		vmi.Status.ActivePods = map[types.UID]string{
			podUID: hostName,
		}
	}
	return vmi
}

type fakeAllocator struct {
	calls []string
}

func (alc *fakeAllocator) Sync(_ []*virtv1.VirtualMachineInstance) {
	alc.calls = append(alc.calls, "Sync")
}

func (alc *fakeAllocator) Allocate(vmi *virtv1.VirtualMachineInstance) error {
	alc.calls = append(alc.calls, "Allocate")
	cid := uint32(3)
	vmi.Status.VSOCKCID = &cid
	return nil
}

func (alc *fakeAllocator) Remove(key string) {
	alc.calls = append(alc.calls, "Remove")
}

type stubNetworkAnnotationsGenerator struct {
	annotations map[string]string
}

func (s stubNetworkAnnotationsGenerator) GenerateFromActivePod(_ *virtv1.VirtualMachineInstance, _ *k8sv1.Pod) map[string]string {
	return s.annotations
}

type stubStorageAnnotationsGenerator struct {
	annotations map[string]string
	keys        []string
}

func (s stubStorageAnnotationsGenerator) Generate(_ *virtv1.VirtualMachineInstance) (map[string]string, error) {
	return s.annotations, nil
}

func (s stubStorageAnnotationsGenerator) ManagedAnnotationKeys() []string {
	return s.keys
}

func validateNetVMISpecStub(causes ...metav1.StatusCause) func(*k8sfield.Path, *virtv1.VirtualMachineInstanceSpec, *virtconfig.ClusterConfig) []metav1.StatusCause {
	return func(*k8sfield.Path, *virtv1.VirtualMachineInstanceSpec, *virtconfig.ClusterConfig) []metav1.StatusCause {
		return causes
	}
}

type stubNetStatusUpdater struct{}

func (s stubNetStatusUpdater) Update(vmi *virtv1.VirtualMachineInstance, _ *k8sv1.Pod) error {
	vmi.Status.Interfaces = append(vmi.Status.Interfaces, virtv1.VirtualMachineInstanceNetworkInterface{Name: "stubNetStatusUpdate"})
	return nil
}

type stubMigrationEvaluator struct {
	result k8sv1.ConditionStatus
}

func (e stubMigrationEvaluator) Evaluate(_ *virtv1.VirtualMachineInstance, _ *k8sv1.Pod) k8sv1.ConditionStatus {
	return e.result
}

type expectedAction struct {
	Verb     string
	Resource string
}

func actionsSummary(actions []testing.Action) []expectedAction {
	result := make([]expectedAction, 0, len(actions))
	for _, a := range actions {
		result = append(result, expectedAction{Verb: a.GetVerb(), Resource: a.GetResource().Resource})
	}
	return result
}

var _ = Describe("VMI controller cache synchronization", func() {
	It("waits for the migration cache even after the other caches have synced", func() {
		informer, _ := testutils.NewFakeInformerFor(&virtv1.VirtualMachineInstance{})
		shared := &syncStatusInformer{SharedIndexInformer: informer, synced: true}
		migration := &syncStatusInformer{SharedIndexInformer: informer}

		controller, err := NewController(ControllerConfig{
			Informers: Informers{
				VMI: shared, VM: shared, Pod: shared, PVC: shared,
				Migration: migration, StorageClass: shared, DataVolume: shared,
				StorageProfile: shared, CDI: shared, CDIConfig: shared, KubeVirt: shared,
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(controller.hasSynced()).To(BeFalse())

		migration.synced = true
		Expect(controller.hasSynced()).To(BeTrue())
	})
})

type syncStatusInformer struct {
	cache.SharedIndexInformer
	synced bool
}

func (i *syncStatusInformer) HasSynced() bool {
	return i.synced
}
