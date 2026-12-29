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
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.  * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 *
 */

package clone

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	jsonpatch "gopkg.in/evanphx/json-patch.v4"

	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	framework "k8s.io/client-go/tools/cache/testing"
	"k8s.io/client-go/tools/record"

	clone "kubevirt.io/api/clone/v1beta1"
	virtv1 "kubevirt.io/api/core/v1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
	"kubevirt.io/client-go/kubecli"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	kvcontroller "kubevirt.io/kubevirt/pkg/controller"
	controllertesting "kubevirt.io/kubevirt/pkg/controller/testing"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/testutils"
)

const (
	restoreResource         = "virtualmachinerestores"
	vmAPIGroup              = "kubevirt.io"
	snapshotAPIGroup        = "snapshot.kubevirt.io"
	testCloneUID            = "clone-uid"
	testSnapshotName        = "tmp-snapshot-clone-uid"
	testSnapshotContentName = "vmsnapshot-content-snapshot-UID"
	testRestoreName         = "tmp-restore-clone-uid"
)

var _ = Describe("Clone", func() {
	var (
		controller *VMCloneController
		recorder   *record.FakeRecorder
		mockQueue  *testutils.MockWorkQueue[string]

		client    *kubevirtfake.Clientset
		k8sClient *k8sfake.Clientset
		sourceVM  *virtv1.VirtualMachine
		vmClone   *clone.VirtualMachineClone

		snapshotInformer cache.SharedIndexInformer
		snapshotSource   *framework.FakeControllerSource
		restoreInformer  cache.SharedIndexInformer
		restoreSource    *framework.FakeControllerSource
	)

	addVM := func(vm *virtv1.VirtualMachine) {
		err := controller.vmStore.Add(vm)
		Expect(err).ShouldNot(HaveOccurred())
	}

	addClone := func(vmClone *clone.VirtualMachineClone) {
		var err error
		vmClone, err = client.CloneV1beta1().VirtualMachineClones(metav1.NamespaceDefault).Create(context.TODO(), vmClone, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		controller.vmCloneIndexer.Add(vmClone)
		key, err := kvcontroller.KeyFunc(vmClone)
		Expect(err).To(Not(HaveOccurred()))
		mockQueue.Add(key)
	}

	addSnapshot := func(snapshot *snapshotv1.VirtualMachineSnapshot) {
		var err error
		snapshot, err = client.SnapshotV1beta1().VirtualMachineSnapshots(metav1.NamespaceDefault).Create(context.TODO(), snapshot, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		err = controller.snapshotStore.Add(snapshot)
		Expect(err).ToNot(HaveOccurred())
	}

	addSnapshotContent := func(snapshotContent *snapshotv1.VirtualMachineSnapshotContent) {
		err := controller.snapshotContentStore.Add(snapshotContent)
		Expect(err).ShouldNot(HaveOccurred())
	}

	addRestore := func(restore *snapshotv1.VirtualMachineRestore) {
		var err error
		restore, err = client.SnapshotV1beta1().VirtualMachineRestores(metav1.NamespaceDefault).Create(context.TODO(), restore, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		err = controller.restoreStore.Add(restore)
		Expect(err).ToNot(HaveOccurred())
	}

	addPVC := func(pvc *k8sv1.PersistentVolumeClaim) {
		err := controller.pvcStore.Add(pvc)
		Expect(err).ShouldNot(HaveOccurred())
	}

	expectSnapshotExists := func() {
		vmSnapshot, err := client.SnapshotV1beta1().VirtualMachineSnapshots(metav1.NamespaceDefault).Get(context.TODO(), testSnapshotName, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(vmSnapshot).ToNot(BeNil())
		Expect(vmSnapshot.Spec.Source.Kind).To(Equal("VirtualMachine"))
		Expect(vmSnapshot.OwnerReferences).To(HaveLen(1))
		validateOwnerReference(vmSnapshot.OwnerReferences[0], vmClone)
	}

	expectSnapshotDoesNotExist := func() {
		_, err := client.SnapshotV1beta1().VirtualMachineSnapshots(metav1.NamespaceDefault).Get(context.TODO(), testSnapshotName, metav1.GetOptions{})
		Expect(err).To(MatchError(errors.IsNotFound, "k8serrors.IsNotFound"), "Snapshot should not exists")
	}

	expectRestoreExists := func() {
		vmRestore, err := client.SnapshotV1beta1().VirtualMachineRestores(metav1.NamespaceDefault).Get(context.TODO(), testRestoreName, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(vmRestore).ToNot(BeNil())
		Expect(vmRestore.Spec.VirtualMachineSnapshotName).To(Equal(testSnapshotName))
		Expect(vmRestore.OwnerReferences).To(HaveLen(1))
		validateOwnerReference(vmRestore.OwnerReferences[0], vmClone)
	}

	expectRestoreCreationFailure := func(snapshotName string, vmClone *clone.VirtualMachineClone, restoreName string) {
		client.Fake.PrependReactor("create", restoreResource, func(action testing.Action) (handled bool, ret runtime.Object, err error) {
			create, ok := action.(testing.CreateAction)
			Expect(ok).To(BeTrue())

			restorecreated := create.GetObject().(*snapshotv1.VirtualMachineRestore)
			Expect(restorecreated.Spec.VirtualMachineSnapshotName).To(Equal(snapshotName))
			Expect(restorecreated.OwnerReferences).To(HaveLen(1))
			validateOwnerReference(restorecreated.OwnerReferences[0], vmClone)

			return true, nil, fmt.Errorf("when snapshot source and restore target VMs are different - target VM must not exist")
		})
	}

	expectRestoreDoesNotExist := func() {
		_, err := client.SnapshotV1beta1().VirtualMachineRestores(metav1.NamespaceDefault).Get(context.TODO(), testRestoreName, metav1.GetOptions{})
		Expect(err).To(MatchError(errors.IsNotFound, "k8serrors.IsNotFound"), "Restore should not exists")
	}

	expectCloneBeInPhase := func(phase clone.VirtualMachineClonePhase) {
		clone, err := client.CloneV1beta1().VirtualMachineClones(metav1.NamespaceDefault).Get(context.TODO(), vmClone.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(clone).ToNot(BeNil())
		Expect(clone.Status.Phase).To(Equal(phase))
	}

	expectCloneDeletion := func() {
		_, err := client.CloneV1beta1().VirtualMachineClones(metav1.NamespaceDefault).Get(context.TODO(), vmClone.Name, metav1.GetOptions{})
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	}

	expectEvent := func(event Event) {
		testutils.ExpectEvent(recorder, string(event))
	}

	setSnapshotSource := func(vmClone *clone.VirtualMachineClone, snapshotName string) {
		source := vmClone.Spec.Source
		source.APIGroup = new(snapshotAPIGroup)
		source.Kind = "VirtualMachineSnapshot"
		source.Name = snapshotName
	}

	setupResources := func() {
		sourceVMI := libvmi.New(
			libvmi.WithInterface(libvmi.NewInterface(virtv1.DefaultPodNetwork().Name, libvmi.WithMasqueradeBinding())),
			libvmi.WithNetwork(virtv1.DefaultPodNetwork()),
		)
		sourceVMI.Namespace = metav1.NamespaceDefault
		sourceVM = libvmi.NewVirtualMachine(sourceVMI)

		vmClone = kubecli.NewMinimalCloneWithNS("testclone", metav1.NamespaceDefault)
		cloneSourceRef := &k8sv1.TypedLocalObjectReference{
			APIGroup: new(vmAPIGroup),
			Kind:     "VirtualMachine",
			Name:     sourceVM.Name,
		}
		cloneTargetRef := cloneSourceRef.DeepCopy()
		cloneTargetRef.Name = "test-target-vm"

		vmClone.Spec.Source = cloneSourceRef
		vmClone.Spec.Target = cloneTargetRef
		vmClone.UID = testCloneUID
		updateCloneConditions(vmClone,
			newProgressingCondition(k8sv1.ConditionTrue, "Still processing"),
			newReadyCondition(k8sv1.ConditionFalse, "Still processing"),
		)
	}

	BeforeEach(func() {
		ctrl := gomock.NewController(GinkgoT())
		vmInformer, _ := testutils.NewFakeInformerFor(&virtv1.VirtualMachine{})
		snapshotInformer, snapshotSource = testutils.NewFakeInformerFor(&snapshotv1.VirtualMachineSnapshot{})
		restoreInformer, restoreSource = testutils.NewFakeInformerFor(&snapshotv1.VirtualMachineRestore{})
		cloneInformer, _ := testutils.NewFakeInformerWithIndexersFor(&clone.VirtualMachineClone{}, kvcontroller.GetVirtualMachineCloneInformerIndexers())
		snapshotContentInformer, _ := testutils.NewFakeInformerFor(&snapshotv1.VirtualMachineSnapshotContent{})
		pvcInformer, _ := testutils.NewFakeInformerFor(&k8sv1.PersistentVolumeClaim{})

		recorder = record.NewFakeRecorder(100)
		recorder.IncludeObject = true
		virtClient := kubecli.NewMockKubevirtClient(ctrl)
		controller, _ = NewVmCloneController(
			virtClient,
			cloneInformer,
			snapshotInformer,
			restoreInformer,
			vmInformer,
			snapshotContentInformer,
			pvcInformer,
			recorder)
		mockQueue = testutils.NewMockWorkQueue(controller.vmCloneQueue)
		controller.vmCloneQueue = mockQueue

		setupResources()

		client = kubevirtfake.NewSimpleClientset()

		virtClient.EXPECT().VirtualMachineClone(metav1.NamespaceDefault).Return(client.CloneV1beta1().VirtualMachineClones(metav1.NamespaceDefault)).AnyTimes()
		virtClient.EXPECT().VirtualMachineSnapshot(metav1.NamespaceDefault).Return(client.SnapshotV1beta1().VirtualMachineSnapshots(metav1.NamespaceDefault)).AnyTimes()
		virtClient.EXPECT().VirtualMachineRestore(metav1.NamespaceDefault).Return(client.SnapshotV1beta1().VirtualMachineRestores(metav1.NamespaceDefault)).AnyTimes()
		virtClient.EXPECT().VirtualMachineSnapshotContent(metav1.NamespaceDefault).Return(client.SnapshotV1beta1().VirtualMachineSnapshotContents(metav1.NamespaceDefault)).AnyTimes()

		k8sClient = k8sfake.NewSimpleClientset()
		k8sClient.Fake.PrependReactor("*", "*", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			Expect(action).To(BeNil())
			return true, nil, nil
		})
		virtClient.EXPECT().AppsV1().Return(k8sClient.AppsV1()).AnyTimes()
	})

	sanityExecute := func() {
		controllertesting.SanityExecute(controller, []cache.Store{
			controller.vmCloneIndexer, controller.snapshotContentStore, controller.restoreStore, controller.vmStore,
			controller.snapshotContentStore, controller.pvcStore,
		}, Default)
	}

	Context("basic controller operations", func() {
		Context("with source VM", func() {
			It("should report event if source VM doesn't exist, phase shouldn't change", func() {
				vmClone.Status.Phase = clone.PhaseUnset
				addClone(vmClone)

				controller.Execute()
				expectEvent(SourceDoesNotExist)
				expectCloneBeInPhase(clone.PhaseUnset)
			})

			It("clone should proceed if source VM has legacy backend storage (persistent TPM)", func() {
				sourceVM.Spec.Template.Spec.Domain.Devices.TPM = &virtv1.TPMDevice{
					Persistent: new(true),
				}
				addVM(sourceVM)
				vmClone.Status.Phase = clone.PhaseUnset
				addClone(vmClone)

				sanityExecute()
				expectEvent(SnapshotCreated)
				expectSnapshotExists()
				expectCloneBeInPhase(clone.SnapshotInProgress)
			})

			It("clone should proceed if source VM uses the declarative virtualMachineState API", func() {
				sourceVM.Spec.Template.Spec.VirtualMachineState = &virtv1.VirtualMachineStateSpec{
					Source: &virtv1.VirtualMachineStateSource{Name: "vmstate-pvc"},
				}
				addVM(sourceVM)
				vmClone.Status.Phase = clone.PhaseUnset
				addClone(vmClone)

				sanityExecute()
				expectEvent(SnapshotCreated)
				expectSnapshotExists()
				expectCloneBeInPhase(clone.SnapshotInProgress)
			})

			It("should report event if VM volumeSnapshots are invalid", func() {
				sourceVM.Spec.Template.Spec.Volumes = append(sourceVM.Spec.Template.Spec.Volumes, virtv1.Volume{
					Name: "disk0",
					DataVolume: &virtv1.DataVolumeSource{
						Name: "testdv",
					},
				})
				addVM(sourceVM)
				vmClone.Status.Phase = clone.PhaseUnset
				addClone(vmClone)

				controller.Execute()
				expectEvent(VMVolumeSnapshotsInvalid)
				expectCloneBeInPhase(clone.PhaseUnset)
			})

			It("should report event if VM volumeSnapshots are not snapshotable", func() {
				sourceVM.Spec.Template.Spec.Volumes = append(sourceVM.Spec.Template.Spec.Volumes, virtv1.Volume{
					Name: "disk0",
					DataVolume: &virtv1.DataVolumeSource{
						Name: "testdv",
					},
				})
				sourceVM.Status.VolumeSnapshotStatuses = []virtv1.VolumeSnapshotStatus{
					{
						Name:    "disk0",
						Enabled: false,
					},
				}
				addVM(sourceVM)
				vmClone.Status.Phase = clone.PhaseUnset
				addClone(vmClone)

				controller.Execute()
				expectEvent(VMVolumeSnapshotsInvalid)
				expectCloneBeInPhase(clone.PhaseUnset)
			})

			DescribeTable("should create snapshot if not exists yet", func(phase clone.VirtualMachineClonePhase) {
				vmClone.Status.Phase = phase

				addVM(sourceVM)
				addClone(vmClone)

				sanityExecute()
				expectEvent(SnapshotCreated)
				expectSnapshotExists()
				expectCloneBeInPhase(clone.SnapshotInProgress)
			},
				Entry("with phase unset", clone.PhaseUnset),
				Entry("with phase snapshot in progress", clone.SnapshotInProgress),
			)

			When("snapshot is created", func() {
				var snapshot *snapshotv1.VirtualMachineSnapshot

				BeforeEach(func() {
					snapshot = createVirtualMachineSnapshot(sourceVM)
				})

				It("and is not ready yet - should not do anything", func() {
					snapshot.Status.ReadyToUse = new(false)

					vmClone.Status.SnapshotName = new(snapshot.Name)
					vmClone.Status.Phase = clone.SnapshotInProgress

					addVM(sourceVM)
					addClone(vmClone)
					addSnapshot(snapshot)

					sanityExecute()
					Expect(recorder.Events).To(BeEmpty())
					expectCloneBeInPhase(clone.SnapshotInProgress)
					expectRestoreDoesNotExist()
				})

				It("and is ready - should update status and create restore", func() {
					snapshotContent := createVirtualMachineSnapshotContent(sourceVM)

					snapshot.Status.ReadyToUse = new(true)

					vmClone.Status.SnapshotName = new(snapshot.Name)
					vmClone.Status.Phase = clone.SnapshotInProgress

					addVM(sourceVM)
					addClone(vmClone)
					addSnapshot(snapshot)
					addSnapshotContent(snapshotContent)

					sanityExecute()
					expectEvent(SnapshotReady)
					expectEvent(RestoreCreated)
					expectCloneBeInPhase(clone.RestoreInProgress)
					expectRestoreExists()
				})
			})

			When("restore is created", func() {
				var (
					snapshot *snapshotv1.VirtualMachineSnapshot
					restore  *snapshotv1.VirtualMachineRestore
				)

				BeforeEach(func() {
					snapshot = createVirtualMachineSnapshot(sourceVM)
					snapshot.Status.ReadyToUse = new(true)
					restore = createVirtualMachineRestore(sourceVM, snapshot.Name)
				})

				It("and is not ready yet - should do nothing", func() {
					restore.Status.Complete = new(false)

					vmClone.Status.SnapshotName = new(snapshot.Name)
					vmClone.Status.RestoreName = new(restore.Name)
					vmClone.Status.Phase = clone.RestoreInProgress

					addVM(sourceVM)
					addClone(vmClone)
					addSnapshot(snapshot)
					addRestore(restore)

					sanityExecute()
					Expect(recorder.Events).To(BeEmpty())
					expectCloneBeInPhase(clone.RestoreInProgress)
				})

				It("and is ready - should update status", func() {
					restore.Status.Complete = new(true)

					vmClone.Status.SnapshotName = new(snapshot.Name)
					vmClone.Status.RestoreName = new(restore.Name)
					vmClone.Status.Phase = clone.RestoreInProgress

					addVM(sourceVM)
					addClone(vmClone)
					addSnapshot(snapshot)
					addRestore(restore)

					sanityExecute()
					expectEvent(RestoreReady)
					expectCloneBeInPhase(clone.CreatingTargetVM)
				})
			})

			When("VolumeNamePolicy is specified", func() {
				var snapshot *snapshotv1.VirtualMachineSnapshot

				BeforeEach(func() {
					snapshot = createVirtualMachineSnapshot(sourceVM)
					snapshot.Status.ReadyToUse = new(true)
				})

				It("should propagate VolumeNamePolicy to VirtualMachineRestore", func() {
					policy := clone.VolumeNamePolicyRandomizeNames
					vmClone.Spec.VolumeNamePolicy = &policy

					snapshotContent := createVirtualMachineSnapshotContent(sourceVM)

					vmClone.Status.SnapshotName = new(snapshot.Name)
					vmClone.Status.Phase = clone.SnapshotInProgress

					addVM(sourceVM)
					addClone(vmClone)
					addSnapshot(snapshot)
					addSnapshotContent(snapshotContent)

					sanityExecute()

					// Find the created restore
					var createdRestore *snapshotv1.VirtualMachineRestore
					for _, action := range client.Fake.Actions() {
						if action.GetVerb() == "create" && action.GetResource().Resource == "virtualmachinerestores" {
							createAction := action.(testing.CreateAction)
							createdRestore = createAction.GetObject().(*snapshotv1.VirtualMachineRestore)
							break
						}
					}

					Expect(createdRestore).ToNot(BeNil())
					Expect(createdRestore.Spec.VolumeRestorePolicy).ToNot(BeNil())
					Expect(*createdRestore.Spec.VolumeRestorePolicy).To(Equal(snapshotv1.VolumeRestorePolicyRandomizeNames))
				})

				It("should not set VolumeRestorePolicy when VolumeNamePolicy not specified", func() {
					vmClone.Spec.VolumeNamePolicy = nil

					snapshotContent := createVirtualMachineSnapshotContent(sourceVM)

					vmClone.Status.SnapshotName = new(snapshot.Name)
					vmClone.Status.Phase = clone.SnapshotInProgress

					addVM(sourceVM)
					addClone(vmClone)
					addSnapshot(snapshot)
					addSnapshotContent(snapshotContent)

					sanityExecute()

					// Find the created restore
					var createdRestore *snapshotv1.VirtualMachineRestore
					for _, action := range client.Fake.Actions() {
						if action.GetVerb() == "create" && action.GetResource().Resource == "virtualmachinerestores" {
							createAction := action.(testing.CreateAction)
							createdRestore = createAction.GetObject().(*snapshotv1.VirtualMachineRestore)
							break
						}
					}

					Expect(createdRestore).ToNot(BeNil())
					Expect(createdRestore.Spec.VolumeRestorePolicy).To(BeNil())
				})
			})

			When("snapshot and restore are finished", func() {
				var (
					snapshot *snapshotv1.VirtualMachineSnapshot
					restore  *snapshotv1.VirtualMachineRestore
				)

				BeforeEach(func() {
					snapshot = createVirtualMachineSnapshot(sourceVM)
					snapshot.Status.ReadyToUse = new(true)
					restore = createVirtualMachineRestore(sourceVM, snapshot.Name)
					restore.Status.Complete = new(true)
					vmClone.Status.SnapshotName = new(snapshot.Name)
					vmClone.Status.RestoreName = new(restore.Name)
					vmClone.Status.Phase = clone.CreatingTargetVM
				})

				It("and the target VM is not ready - should do nothing", func() {
					addVM(sourceVM)
					addClone(vmClone)
					addSnapshot(snapshot)
					addRestore(restore)

					sanityExecute()
					Expect(recorder.Events).To(BeEmpty())
					expectCloneBeInPhase(clone.CreatingTargetVM)
				})

				It("and the target VM ready should move to Succeeded phase", func() {
					targetVM := sourceVM.DeepCopy()
					targetVM.Name = vmClone.Spec.Target.Name

					addVM(sourceVM)
					addVM(targetVM)
					addClone(vmClone)
					addSnapshot(snapshot)
					addRestore(restore)

					sanityExecute()
					expectEvent(TargetVMCreated)
					expectCloneBeInPhase(clone.Succeeded)
					expectSnapshotDoesNotExist()
					expectRestoreDoesNotExist()
				})
			})

			When("the clone process is finished and involves one or more PVCs", func() {
				var (
					pvc      *k8sv1.PersistentVolumeClaim
					snapshot *snapshotv1.VirtualMachineSnapshot
					restore  *snapshotv1.VirtualMachineRestore
				)

				BeforeEach(func() {
					snapshot = createVirtualMachineSnapshot(sourceVM, createOwnerReference(vmClone))
					snapshot.Status.ReadyToUse = new(true)

					pvc = createPVC(sourceVM.Namespace, k8sv1.ClaimPending)

					restore = createVirtualMachineRestore(sourceVM, snapshot.Name, createOwnerReference(vmClone))
					restore.Status.Complete = new(true)
					restore.Status.Restores = []snapshotv1.VolumeRestore{
						{PersistentVolumeClaimName: pvc.Name},
					}

					vmClone.Status.SnapshotName = new(snapshot.Name)
					vmClone.Status.RestoreName = new(restore.Name)
					vmClone.Status.Phase = clone.Succeeded
					vmClone.Status.TargetName = new(vmClone.Spec.Target.Name)

					targetVM := sourceVM.DeepCopy()
					targetVM.Name = vmClone.Spec.Target.Name

					addVM(sourceVM)
					addVM(targetVM)
					addClone(vmClone)
					addSnapshot(snapshot)
					addRestore(restore)
					addPVC(pvc)
				})

				It("if not all the PVCs are bound, nothing should happen", func() {
					sanityExecute()
					Expect(recorder.Events).To(BeEmpty())
					expectCloneBeInPhase(clone.Succeeded)
					expectSnapshotExists()
					expectRestoreExists()
				})

				It("if all the pvc are bound, snapshot and restore should be deleted", func() {
					pvc = createPVC(sourceVM.Namespace, k8sv1.ClaimBound)
					addPVC(pvc)
					sanityExecute()
					expectEvent(PVCBound)
					expectSnapshotDoesNotExist()
					expectRestoreDoesNotExist()
				})
			})

			It("when snapshot is deleted before restore is ready - should fail", func() {
				restore := createVirtualMachineRestore(sourceVM, testSnapshotName)
				restore.Status.Complete = new(false)

				vmClone.Status.SnapshotName = new(testSnapshotName)
				vmClone.Status.RestoreName = new(restore.Name)
				vmClone.Status.Phase = clone.RestoreInProgress

				addVM(sourceVM)
				addClone(vmClone)
				addRestore(restore)

				sanityExecute()
				expectEvent(SnapshotDeleted)
				expectCloneBeInPhase(clone.Failed)
				expectSnapshotDoesNotExist()
			})

			It("when snapshot already exists and vmclone is not update yet- should update the clone phase", func() {
				vmClone.Status.Phase = clone.PhaseUnset

				addVM(sourceVM)
				addClone(vmClone)

				snapshot := createVirtualMachineSnapshot(sourceVM)
				addSnapshot(snapshot)

				sanityExecute()
				expectCloneBeInPhase(clone.SnapshotInProgress)
			})

			When("restore already exists and vmclone is not updated yet", func() {
				It("should update the clone phase", func() {
					snapshot := createVirtualMachineSnapshot(sourceVM)
					snapshot.Status.ReadyToUse = new(true)
					snapshotContent := createVirtualMachineSnapshotContent(sourceVM)

					restore := createVirtualMachineRestore(sourceVM, snapshot.Name)

					vmClone.Status.SnapshotName = new(snapshot.Name)

					vmClone.Status.Phase = clone.SnapshotInProgress

					addVM(sourceVM)
					addClone(vmClone)
					addSnapshot(snapshot)
					addSnapshotContent(snapshotContent)
					addRestore(restore)

					sanityExecute()
					expectCloneBeInPhase(clone.RestoreInProgress)
					expectEvent(SnapshotReady)
				})
			})

			When("target VM already exists", func() {
				It("should fire the related event", func() {
					snapshot := createVirtualMachineSnapshot(sourceVM)
					snapshotContent := createVirtualMachineSnapshotContent(sourceVM)
					snapshot.Status.ReadyToUse = new(true)
					restore := createVirtualMachineRestore(sourceVM, snapshot.Name)

					vmClone.Status.SnapshotName = new(snapshot.Name)

					vmClone.Status.Phase = clone.SnapshotInProgress

					expectRestoreCreationFailure(snapshot.Name, vmClone, restore.Name)
					addVM(sourceVM)
					addClone(vmClone)
					addSnapshot(snapshot)
					addSnapshotContent(snapshotContent)

					sanityExecute()
					expectCloneBeInPhase(clone.RestoreInProgress)
					expectEvent(SnapshotReady)
					expectEvent(RestoreCreationFailed)
				})
			})

			When("target VM is deleted", func() {
				It("should delete the vm clone resource", func() {
					vmClone.Status.TargetName = new("target-vm-name")
					vmClone.Status.Phase = clone.Succeeded

					addVM(sourceVM)
					addClone(vmClone)
					//no target vm added => target vm deleted

					sanityExecute()
					expectCloneDeletion()
				})
			})

		})

		Context("with source snapshot", func() {
			It("should report event if source Snapshot doesn't exist, phase shouldn't change", func() {
				snapshot := createVirtualMachineSnapshot(sourceVM)
				setSnapshotSource(vmClone, snapshot.Name)

				addClone(vmClone)

				sanityExecute()
				expectEvent(SourceDoesNotExist)
				expectCloneBeInPhase(clone.PhaseUnset)
			})

			It("when snapshot is not ready yet - should not do anything", func() {
				snapshot := createVirtualMachineSnapshot(sourceVM)
				snapshot.Status.ReadyToUse = new(false)

				setSnapshotSource(vmClone, snapshot.Name)

				vmClone.Status.SnapshotName = new(snapshot.Name)
				vmClone.Status.Phase = clone.SnapshotInProgress

				addClone(vmClone)
				addSnapshot(snapshot)

				sanityExecute()
				Expect(recorder.Events).To(BeEmpty())
				expectCloneBeInPhase(clone.SnapshotInProgress)
				expectRestoreDoesNotExist()
			})

			It("should fail clone if snaphshot ready - but snapshotcontent is invalid", func() {
				snapshot := createVirtualMachineSnapshot(sourceVM)
				snapshot.Status.ReadyToUse = new(true)
				snapshotContent := createVirtualMachineSnapshotContent(sourceVM)
				snapshotContent.Spec.VirtualMachineSnapshotName = nil
				setSnapshotSource(vmClone, snapshot.Name)

				addClone(vmClone)
				addSnapshot(snapshot)
				addSnapshotContent(snapshotContent)

				sanityExecute()
				expectEvent(SnapshotContentInvalid)
				expectCloneBeInPhase(clone.Failed)
			})

			It("clone should proceed if source VMSnapshot has legacy backend storage (persistent TPM)", func() {
				snapshot := createVirtualMachineSnapshot(sourceVM)
				snapshot.Status.ReadyToUse = new(true)
				snapshotContent := createVirtualMachineSnapshotContent(sourceVM)
				snapshotContent.Spec.Source.VirtualMachine.Spec.Template.Spec.Domain.Devices.TPM = &virtv1.TPMDevice{
					Persistent: new(true),
				}

				setSnapshotSource(vmClone, snapshot.Name)

				addClone(vmClone)
				addSnapshot(snapshot)
				addSnapshotContent(snapshotContent)

				sanityExecute()
				expectEvent(SnapshotReady)
				expectEvent(RestoreCreated)
				expectCloneBeInPhase(clone.RestoreInProgress)
				expectRestoreExists()
			})

			It("should fail clone if snaphshot ready - but not all volumes were snapshoted", func() {
				snapshot := createVirtualMachineSnapshot(sourceVM)
				snapshot.Status.ReadyToUse = new(true)
				snapshotContent := createVirtualMachineSnapshotContent(sourceVM)
				snapshotContent.Spec.Source.VirtualMachine.Spec.Template.Spec.Volumes = append(snapshotContent.Spec.Source.VirtualMachine.Spec.Template.Spec.Volumes, virtv1.Volume{
					Name: "vol1",
					DataVolume: &virtv1.DataVolumeSource{
						Name: "dv1",
					},
				})
				setSnapshotSource(vmClone, snapshot.Name)

				addClone(vmClone)
				addSnapshot(snapshot)
				addSnapshotContent(snapshotContent)

				sanityExecute()
				expectEvent(SnapshotContentInvalid)
				expectCloneBeInPhase(clone.Failed)
			})

			It("when snapshot is ready - should update status and create restore", func() {
				snapshot := createVirtualMachineSnapshot(sourceVM)
				snapshot.Status.ReadyToUse = new(true)
				setSnapshotSource(vmClone, snapshot.Name)
				snapshotContent := createVirtualMachineSnapshotContent(sourceVM)

				addClone(vmClone)
				addSnapshot(snapshot)
				addSnapshotContent(snapshotContent)

				sanityExecute()
				expectEvent(SnapshotReady)
				expectEvent(RestoreCreated)
				expectCloneBeInPhase(clone.RestoreInProgress)
				expectRestoreExists()
			})

			It("when restore already exists and vmclone is not update yet - should update the clone phase", func() {
				snapshot := createVirtualMachineSnapshot(sourceVM)
				snapshot.Status.ReadyToUse = new(true)
				snapshotContent := createVirtualMachineSnapshotContent(sourceVM)

				setSnapshotSource(vmClone, snapshot.Name)

				restore := createVirtualMachineRestore(sourceVM, snapshot.Name)

				vmClone.Status.SnapshotName = new(snapshot.Name)
				vmClone.Status.Phase = clone.PhaseUnset

				addClone(vmClone)
				addSnapshot(snapshot)
				addSnapshotContent(snapshotContent)
				addRestore(restore)

				sanityExecute()
				expectCloneBeInPhase(clone.RestoreInProgress)
			})
		})
	})

	Context("snapshot and restore events", func() {
		expectCloneEnqueued := func() {
			Eventually(mockQueue.Len).Should(Equal(1))
			key, _ := mockQueue.Get()
			Expect(key).To(Equal("default/testclone"))
		}

		BeforeEach(func() {
			stop := make(chan struct{})
			DeferCleanup(func() { close(stop) })

			go snapshotInformer.Run(stop)
			go restoreInformer.Run(stop)
			Expect(cache.WaitForCacheSync(stop, snapshotInformer.HasSynced, restoreInformer.HasSynced)).To(BeTrue())
		})

		It("should enqueue the clone that owns the snapshot", func() {
			snapshotSource.Add(createVirtualMachineSnapshot(sourceVM, createOwnerReference(vmClone)))
			expectCloneEnqueued()
		})

		It("should enqueue the clone that owns the restore", func() {
			restoreSource.Add(createVirtualMachineRestore(sourceVM, testSnapshotName, createOwnerReference(vmClone)))
			expectCloneEnqueued()
		})

		It("should enqueue the owning clone when it is not the first owner", func() {
			otherOwner := metav1.OwnerReference{APIVersion: "kubevirt.io/v1", Kind: "VirtualMachine", Name: "some-vm"}
			snapshotSource.Add(createVirtualMachineSnapshot(sourceVM, otherOwner, createOwnerReference(vmClone)))
			expectCloneEnqueued()
		})

		DescribeTable("should not enqueue a clone when the snapshot", func(owners ...metav1.OwnerReference) {
			snapshotSource.Add(createVirtualMachineSnapshot(sourceVM, owners...))

			// Make sure the event arrived before checking that nothing was enqueued
			Eventually(snapshotInformer.GetStore().ListKeys).Should(HaveLen(1))
			Consistently(mockQueue.Len).Should(BeZero())
		},
			Entry("has no owner"),
			Entry("is owned by a different kind",
				metav1.OwnerReference{APIVersion: "clone.kubevirt.io/v1beta1", Kind: "VirtualMachine", Name: "testclone"},
			),
			Entry("is owned by a clone from a different API group",
				metav1.OwnerReference{APIVersion: "example.com/v1beta1", Kind: "VirtualMachineClone", Name: "testclone"},
			),
		)
	})
	Context("generation of target VM", func() {
		BeforeEach(func() {
			snapshot := createVirtualMachineSnapshot(sourceVM)
			snapshot.Status.ReadyToUse = new(true)

			vmClone.Status.SnapshotName = new(snapshot.Name)
			vmClone.Status.Phase = clone.RestoreInProgress

			addVM(sourceVM)
			addSnapshot(snapshot)
			content := createVirtualMachineSnapshotContent(sourceVM)
			addSnapshotContent(content)
		})

		AfterEach(func() {
			expectEvent(RestoreCreated)
			expectCloneBeInPhase(clone.RestoreInProgress)
		})

		offlinePatchVM := func(vm *virtv1.VirtualMachine, patches []string) (virtv1.VirtualMachine, error) {
			patchedVM := virtv1.VirtualMachine{}

			marshalledVM, err := json.Marshal(vm)
			if err != nil {
				return patchedVM, fmt.Errorf("cannot marshall VM %s: %w", vm.Name, err)
			}

			jsonPatch := "[\n" + strings.Join(patches, ",\n") + "\n]"

			patch, err := jsonpatch.DecodePatch([]byte(jsonPatch))
			if err != nil {
				return patchedVM, fmt.Errorf("cannot decode vm patches %s: %w", jsonPatch, err)
			}

			modifiedMarshalledVM, err := patch.Apply(marshalledVM)
			if err != nil {
				return patchedVM, fmt.Errorf("failed to apply patch for VM %s: %w", jsonPatch, err)
			}

			err = json.Unmarshal(modifiedMarshalledVM, &patchedVM)
			if err != nil {
				return patchedVM, fmt.Errorf("cannot unmarshal modified marshalled vm %s: %w", string(modifiedMarshalledVM), err)
			}

			return patchedVM, nil
		}

		expectVMCreationFromPatches := func(expectedVM *virtv1.VirtualMachine) {
			restore, err := client.SnapshotV1beta1().VirtualMachineRestores(metav1.NamespaceDefault).Get(context.TODO(), testRestoreName, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(restore.Spec.VirtualMachineSnapshotName).To(Equal(testSnapshotName))
			patchedVM, err := offlinePatchVM(sourceVM, restore.Spec.Patches)
			Expect(err).ToNot(HaveOccurred())
			Expect(patchedVM.Spec).To(Equal(expectedVM.Spec))
		}

		Context("MAC address", func() {
			var macAddressesCreatedCount int

			generateNewMacAddress := func() string {
				const macAddressPattern = "DE-AD-00-00-BE-0%d"
				address := fmt.Sprintf(macAddressPattern, macAddressesCreatedCount)
				macAddressesCreatedCount++
				Expect(macAddressesCreatedCount).To(BeNumerically("<", 10), "test assumes less then 10 new macs created")

				return address
			}

			BeforeEach(func() {
				macAddressesCreatedCount = 0
			})

			It("should delete mac address if manual mac address is not provided", func() {
				interfaces := sourceVM.Spec.Template.Spec.Domain.Devices.Interfaces
				Expect(interfaces).To(HaveLen(1))
				interfaces[0].Name = "test-interface"
				interfaces[0].MacAddress = generateNewMacAddress()

				vmClone.Spec.NewMacAddresses = map[string]string{}
				addClone(vmClone)

				expectedVM := sourceVM.DeepCopy()
				expectedInterfaces := expectedVM.Spec.Template.Spec.Domain.Devices.Interfaces
				expectedInterfaces[0].MacAddress = ""

				sanityExecute()
				expectVMCreationFromPatches(expectedVM)
			})

			It("if mac is defined in clone spec - should use the one in clone spec", func() {
				interfaces := sourceVM.Spec.Template.Spec.Domain.Devices.Interfaces
				Expect(interfaces).To(HaveLen(1))
				interfaces[0].Name = "test-interface"
				interfaces[0].MacAddress = generateNewMacAddress()

				newMacAddress := generateNewMacAddress()

				vmClone.Spec.NewMacAddresses = map[string]string{interfaces[0].Name: newMacAddress}
				addClone(vmClone)

				expectedVM := sourceVM.DeepCopy()
				expectedInterfaces := expectedVM.Spec.Template.Spec.Domain.Devices.Interfaces
				expectedInterfaces[0].MacAddress = newMacAddress

				sanityExecute()
				expectVMCreationFromPatches(expectedVM)
			})

			It("should handle multiple patches", func() {
				const numberOfDevicesToAdd = 6
				const interfaceNamePattern = "test-interface-%d"

				newMacAddresses := make(map[string]string, numberOfDevicesToAdd/2)
				originalInterfaces := make([]virtv1.Interface, numberOfDevicesToAdd)
				expectedInterfaces := make([]virtv1.Interface, numberOfDevicesToAdd)

				// Changing only even addresses
				for i := range numberOfDevicesToAdd {
					iface := virtv1.Interface{}
					iface.Name = fmt.Sprintf(interfaceNamePattern, i)
					iface.MacAddress = generateNewMacAddress()

					originalInterfaces[i] = iface

					if i%2 == 0 {
						iface.MacAddress = generateNewMacAddress()
						newMacAddresses[iface.Name] = iface.MacAddress
					} else {
						// empty MAC for others
						iface.MacAddress = ""
					}
					expectedInterfaces[i] = iface
				}

				sourceVM.Spec.Template.Spec.Domain.Devices.Interfaces = originalInterfaces

				vmClone.Spec.NewMacAddresses = newMacAddresses
				addClone(vmClone)

				expectedVM := sourceVM.DeepCopy()
				expectedVM.Spec.Template.Spec.Domain.Devices.Interfaces = expectedInterfaces

				sanityExecute()
				expectVMCreationFromPatches(expectedVM)
			})
		})

		Context("SMBios Serial", func() {
			const manuallySetSerial = "manually-set-serial"
			const originalSerial = "original-serial"
			const emptySerial = ""

			BeforeEach(func() {
				sourceVM.Spec.Template.Spec.Domain.Firmware = &virtv1.Firmware{Serial: originalSerial}
			})

			expectSMbiosSerial := func(serial string) {
				expectedVM := sourceVM.DeepCopy()
				expectedFirmware := expectedVM.Spec.Template.Spec.Domain.Firmware
				Expect(expectedFirmware).ShouldNot(BeNil())
				expectedFirmware.Serial = serial

				expectVMCreationFromPatches(expectedVM)
			}

			It("should delete smbios serial if serial is not provided", func() {
				addClone(vmClone)

				sanityExecute()
				expectSMbiosSerial(emptySerial)
			})

			It("if serial is defined in clone spec - should use the one in clone spec", func() {
				vmClone.Spec.NewSMBiosSerial = new(manuallySetSerial)
				addClone(vmClone)
				sanityExecute()
				expectSMbiosSerial(manuallySetSerial)
			})
		})

		Context("Labels and annotations", func() {
			type mapType string
			const labels mapType = "labels"
			const annotations mapType = "annotations"

			expectLabelsOrAnnotations := func(m map[string]string, labelOrAnnotation mapType) {
				expectedVM := sourceVM.DeepCopy()

				if labelOrAnnotation == labels {
					expectedVM.Labels = m
				} else {
					expectedVM.Annotations = m
				}

				expectVMCreationFromPatches(expectedVM)
			}

			DescribeTable("filters", func(labelOrAnnotation mapType) {
				const trueStr = "true"
				m := map[string]string{
					"prefix1/something1":    trueStr,
					"prefix1/something2":    trueStr,
					"prefix2/something1":    trueStr,
					"prefix2/something2":    trueStr,
					"somePrefix/something":  trueStr,
					"somePrefix2/something": trueStr,
				}

				filters := []string{
					"prefix*",
					"!prefix1/something2",
					"!prefix2/*",
					"somePrefix2/something",
				}

				if labelOrAnnotation == labels {
					sourceVM.Labels = m
					vmClone.Spec.LabelFilters = filters
				} else {
					sourceVM.Annotations = m
					vmClone.Spec.AnnotationFilters = filters
				}
				addClone(vmClone)
				sanityExecute()
				expectLabelsOrAnnotations(map[string]string{
					"prefix1/something1":    trueStr,
					"somePrefix2/something": trueStr,
				}, labelOrAnnotation)
			},
				Entry("with labels", labels),
				Entry("with annotations", annotations),
			)

			It("should not strip lastRestoreUID annotation from newly created VM", func() {
				if sourceVM.Annotations == nil {
					sourceVM.Annotations = make(map[string]string)
				}
				sourceVM.Annotations["restore.kubevirt.io/lastRestoreUID"] = "bar"
				// controller mutates original ptrs annotations
				sourceVMCpy := sourceVM.DeepCopy()
				vmClone.Spec.AnnotationFilters = []string{"somekey/*"}
				addVM(sourceVM)
				addClone(vmClone)

				sanityExecute()
				restore, err := client.SnapshotV1beta1().VirtualMachineRestores(metav1.NamespaceDefault).Get(context.TODO(), testRestoreName, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(restore.Spec.VirtualMachineSnapshotName).To(Equal(testSnapshotName))
				expectedPatches, err := generateStringPatchOperations(patch.New(patch.WithReplace("/spec/template/spec/domain/devices/interfaces/0/macAddress", "")))
				Expect(err).ToNot(HaveOccurred())
				Expect(restore.Spec.Patches).To(Equal(expectedPatches))
				patchedVM, err := offlinePatchVM(sourceVMCpy, restore.Spec.Patches)
				Expect(err).ToNot(HaveOccurred())
				Expect(patchedVM.Annotations).To(HaveKey("restore.kubevirt.io/lastRestoreUID"))
			})

			It("should generate patches from the vmsnapshotcontent, instead of the current VM", func() {
				if sourceVM.Annotations == nil {
					sourceVM.Annotations = make(map[string]string)
				}
				// add annotation to create dis-alignment between vm and vmsnapshotcontent
				sourceVM.Annotations["new_annotation_matching_filter"] = "ok"
				vmClone.Spec.AnnotationFilters = []string{"somekey/*"}
				addVM(sourceVM)
				addClone(vmClone)

				sanityExecute()
				restore, err := client.SnapshotV1beta1().VirtualMachineRestores(metav1.NamespaceDefault).Get(context.TODO(), testRestoreName, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(restore.Spec.VirtualMachineSnapshotName).To(Equal(testSnapshotName))
				partialExpectedPatches, err := generateStringPatchOperations(patch.New(patch.WithRemove("/metadata/annotations/new_annotation_matching_filter")))
				Expect(err).ToNot(HaveOccurred())
				Expect(restore.Spec.Patches).ToNot(ContainElement(partialExpectedPatches[0]))
			})
		})

		It("Custom patches should be applied to the VM", func() {
			patchSet := patch.New(
				patch.WithAdd("/spec/template/metadata/labels/example", "extra-label"),
				patch.WithReplace("/spec/template/spec/architecture", "new-architecture"),
				patch.WithRemove("/spec/template/metadata/labels/label-to-remove"),
			)

			var err error
			vmClone.Spec.Patches, err = patchSet.ToSlice()
			Expect(err).NotTo(HaveOccurred())

			// Extra label we want to remove from the spec labels
			sourceVM.Spec.Template.ObjectMeta.Labels = make(map[string]string)
			sourceVM.Spec.Template.ObjectMeta.Labels["label-to-remove"] = "some-value"

			addVM(sourceVM)
			addClone(vmClone)

			sanityExecute()
			restore, err := client.SnapshotV1beta1().VirtualMachineRestores(metav1.NamespaceDefault).Get(context.TODO(), testRestoreName, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(restore.Spec.VirtualMachineSnapshotName).To(Equal(testSnapshotName))

			expectedVM := sourceVM.DeepCopy()

			// The new label must be present
			expectedVM.Spec.Template.ObjectMeta.Labels = make(map[string]string)
			expectedVM.Spec.Template.ObjectMeta.Labels["example"] = "extra-label"

			// The deleted label must be absent
			delete(expectedVM.Spec.Template.ObjectMeta.Labels, "label-to-remove")

			// Architecture has been changed
			expectedVM.Spec.Template.Spec.Architecture = "new-architecture"

			expectVMCreationFromPatches(expectedVM)
		})

		It("Custom patches should override other patches", func() {
			const interfaceName = "test-interface"
			const newMacAddress = "AA-BB-CC-DD-EE-FF"
			var newSMBiosSerial = "new-serial"

			// Set a firmware UUID and a MAC address on the first interface of the VM
			sourceVM.Spec.Template.Spec.Domain.Firmware = &virtv1.Firmware{Serial: "initial-serial"}
			interfaces := sourceVM.Spec.Template.Spec.Domain.Devices.Interfaces
			Expect(interfaces).To(HaveLen(1))
			interfaces[0].Name = interfaceName
			interfaces[0].MacAddress = "DE-AD-00-00-BE-EF"

			// Use the Clone API to override SMBios/MAC address, but we expect this to do nothing
			// as custom patches should have precedence over API defined patches.
			vmClone.Spec.NewSMBiosSerial = &newSMBiosSerial
			vmClone.Spec.NewMacAddresses = map[string]string{interfaceName: newMacAddress}

			// Patches with higher precedence than any other in the VirtualMachineClone specs
			patchSet := patch.New(
				patch.WithReplace("/spec/template/spec/domain/firmware/serial", "replaced-serial"),
				patch.WithReplace("/spec/template/spec/domain/devices/interfaces/0/macAddress", "DE-AD-00-FF-FF-FF"),
			)

			var err error
			vmClone.Spec.Patches, err = patchSet.ToSlice()
			Expect(err).NotTo(HaveOccurred())

			addVM(sourceVM)
			addClone(vmClone)

			sanityExecute()
			restore, err := client.SnapshotV1beta1().VirtualMachineRestores(metav1.NamespaceDefault).Get(context.TODO(), testRestoreName, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(restore.Spec.VirtualMachineSnapshotName).To(Equal(testSnapshotName))

			expectedVM := sourceVM.DeepCopy()
			expectedVM.Spec.Template.Spec.Domain.Firmware = &virtv1.Firmware{Serial: "replaced-serial"}
			expectedVM.Spec.Template.Spec.Domain.Devices.Interfaces[0].MacAddress = "DE-AD-00-FF-FF-FF"
			expectVMCreationFromPatches(expectedVM)
		})

		Context("Firmware UUID", func() {
			const sourceFakeUUID = "source-fake-uuid"

			BeforeEach(func() {
				sourceVM.Spec.Template.Spec.Domain.Firmware = &virtv1.Firmware{UUID: sourceFakeUUID}
			})

			It("should strip firmware UUID from VM", func() {
				addClone(vmClone)

				expectedVM := sourceVM.DeepCopy()

				expectedFirmware := expectedVM.Spec.Template.Spec.Domain.Firmware
				Expect(expectedFirmware).ShouldNot(BeNil())

				expectedFirmware.UUID = ""
				sanityExecute()
				expectVMCreationFromPatches(expectedVM)
			})
		})

		Context("Target VM name", func() {
			expectTargetVMNameExist := func() {
				restore, err := client.SnapshotV1beta1().VirtualMachineRestores(metav1.NamespaceDefault).Get(context.TODO(), testRestoreName, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(restore.Spec.VirtualMachineSnapshotName).To(Equal(testSnapshotName))
				patchedVM, err := offlinePatchVM(sourceVM, restore.Spec.Patches)
				Expect(err).ToNot(HaveOccurred())
				Expect(patchedVM.Name).ToNot(BeNil())
			}

			It("should generate target vm name if it is not provided", func() {
				vmClone.Spec.Target = &k8sv1.TypedLocalObjectReference{
					APIGroup: new(vmAPIGroup),
					Kind:     "VirtualMachine",
				}
				addClone(vmClone)
				controller.Execute()
				expectTargetVMNameExist()
			})

		})

	})
})

func createVirtualMachineSnapshot(vm *virtv1.VirtualMachine, owner ...metav1.OwnerReference) *snapshotv1.VirtualMachineSnapshot {
	return &snapshotv1.VirtualMachineSnapshot{
		Name:            testSnapshotName,
		Namespace:       vm.Namespace,
		UID:             "snapshot-UID",
		OwnerReferences: owner,
		Spec: snapshotv1.VirtualMachineSnapshotSpec{
			Source: k8sv1.TypedLocalObjectReference{
				APIGroup: new(vmAPIGroup),
				Kind:     "VirtualMachine",
				Name:     vm.Name,
			},
		},
		Status: &snapshotv1.VirtualMachineSnapshotStatus{},
	}
}

func createVirtualMachineSnapshotContent(vm *virtv1.VirtualMachine) *snapshotv1.VirtualMachineSnapshotContent {
	return &snapshotv1.VirtualMachineSnapshotContent{
		Name:      testSnapshotContentName,
		Namespace: vm.Namespace,
		UID:       "snapshotcontent-UID",
		Spec: snapshotv1.VirtualMachineSnapshotContentSpec{
			Source: snapshotv1.SourceSpec{
				VirtualMachine: &snapshotv1.VirtualMachine{
					ObjectMeta: vm.ObjectMeta,
					Spec:       vm.Spec,
					Status:     vm.Status,
				},
			},
			VirtualMachineSnapshotName: new(testSnapshotName),
		},
	}
}

func createVirtualMachineRestore(vm *virtv1.VirtualMachine, snapshotName string, owner ...metav1.OwnerReference) *snapshotv1.VirtualMachineRestore {
	return &snapshotv1.VirtualMachineRestore{
		Name:            testRestoreName,
		Namespace:       vm.Namespace,
		UID:             "restore-UID",
		OwnerReferences: owner,
		Spec: snapshotv1.VirtualMachineRestoreSpec{
			Target: k8sv1.TypedLocalObjectReference{
				APIGroup: new(vmAPIGroup),
				Kind:     "VirtualMachine",
				Name:     vm.Name,
			},
			VirtualMachineSnapshotName: snapshotName,
		},
		Status: &snapshotv1.VirtualMachineRestoreStatus{},
	}
}

func createPVC(namespace string, phase k8sv1.PersistentVolumeClaimPhase) *k8sv1.PersistentVolumeClaim {
	return &k8sv1.PersistentVolumeClaim{
		Name:      "restore-pvc",
		Namespace: namespace,
		UID:       "pvc-UID",
		Status: k8sv1.PersistentVolumeClaimStatus{
			Phase: phase,
		},
	}
}

func validateOwnerReference(ownerRef metav1.OwnerReference, expectedOwner metav1.Object) {
	const err = "owner reference verification failed"

	Expect(ownerRef.UID).To(Equal(expectedOwner.GetUID()), err)
	Expect(ownerRef.Name).To(Equal(expectedOwner.GetName()), err)
	Expect(ownerRef.Kind).To(Equal(clone.VirtualMachineCloneKind.Kind), err)
	Expect(ownerRef.APIVersion).To(Equal(clone.VirtualMachineCloneKind.GroupVersion().String()), err)
	Expect(ownerRef.BlockOwnerDeletion).ToNot(BeNil(), err)
	Expect(*ownerRef.BlockOwnerDeletion).To(BeTrue(), err)
	Expect(ownerRef.Controller).ToNot(BeNil(), err)
	Expect(*ownerRef.Controller).To(BeTrue(), err)
}

func createOwnerReference(owner metav1.Object) metav1.OwnerReference {
	return metav1.OwnerReference{
		UID:                owner.GetUID(),
		Name:               owner.GetName(),
		Kind:               clone.VirtualMachineCloneKind.Kind,
		APIVersion:         clone.VirtualMachineCloneKind.GroupVersion().String(),
		BlockOwnerDeletion: new(true),
		Controller:         new(true),
	}
}
