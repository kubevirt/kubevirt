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

package storage

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clonev1 "kubevirt.io/api/clone/v1beta1"
	v1 "kubevirt.io/api/core/v1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
	"kubevirt.io/client-go/kubecli"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"kubevirt.io/kubevirt/pkg/libdv"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	"kubevirt.io/kubevirt/tests/decorators"
	"kubevirt.io/kubevirt/tests/framework/kubevirt"
	"kubevirt.io/kubevirt/tests/framework/matcher"
	kvconfig "kubevirt.io/kubevirt/tests/libkubevirt/config"
	"kubevirt.io/kubevirt/tests/libstorage"
	"kubevirt.io/kubevirt/tests/libvmops"
	"kubevirt.io/kubevirt/tests/testsuite"
)

var _ = Describe(SIG("DataVolume Ownership Protection", Serial, func() {
	const volumeName = "blank"

	var (
		virtClient kubecli.KubevirtClient
		namespace  string
	)

	BeforeEach(func() {
		virtClient = kubevirt.Client()
		namespace = testsuite.GetTestNamespace(nil)

		kvconfig.EnableFeatureGate(featuregate.DataVolumeOwnershipProtection)
		DeferCleanup(kvconfig.DisableFeatureGate, featuregate.DataVolumeOwnershipProtection)
	})

	newBlankDataVolume := func(name, storageClass string) *cdiv1.DataVolume {
		storage := libdv.WithStorage(libdv.StorageWithVolumeSize("1Gi"))
		if storageClass != "" {
			storage = libdv.WithStorage(libdv.StorageWithStorageClass(storageClass), libdv.StorageWithVolumeSize("1Gi"))
		}
		return libdv.NewDataVolume(
			libdv.WithNamespace(namespace),
			libdv.WithName(name),
			libdv.WithBlankImageSource(),
			storage,
		)
	}

	newVMWithDataVolumeTemplate := func(dv *cdiv1.DataVolume, runStrategy v1.VirtualMachineRunStrategy) *v1.VirtualMachine {
		vmi := libvmi.New(
			libvmi.WithNamespace(namespace),
			libvmi.WithDataVolume(volumeName, dv.Name),
			libvmi.WithMemoryRequest("128Mi"),
		)
		return libvmi.NewVirtualMachine(
			vmi,
			libvmi.WithDataVolumeTemplate(dv),
			libvmi.WithRunStrategy(runStrategy),
		)
	}

	getDataVolume := func(name string) *cdiv1.DataVolume {
		dv, err := virtClient.CdiClient().CdiV1beta1().DataVolumes(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		return dv
	}

	expectDataVolumeControlledBy := func(dvName string, vm *v1.VirtualMachine) {
		Eventually(func(g Gomega) {
			dv, err := virtClient.CdiClient().CdiV1beta1().DataVolumes(namespace).Get(context.Background(), dvName, metav1.GetOptions{})
			g.Expect(err).ToNot(HaveOccurred())
			controllerRef := metav1.GetControllerOf(dv)
			g.Expect(controllerRef).ToNot(BeNil())
			g.Expect(controllerRef.UID).To(Equal(vm.UID))
		}, 1*time.Minute, time.Second).Should(Succeed())
	}

	expectDataVolumeCollision := func(vmName, message string) {
		Eventually(func(g Gomega) {
			vm, err := virtClient.VirtualMachine(namespace).Get(context.Background(), vmName, metav1.GetOptions{})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(vm.Status.Ready).To(BeFalse())
			g.Expect(vm).To(matcher.HaveConditionTrueWithMessage(v1.VirtualMachineFailure, message))
		}, 1*time.Minute, 2*time.Second).Should(Succeed())
	}

	expectStartupBlockedByStandaloneDataVolume := func(vmName string) {
		expectDataVolumeCollision(vmName, "already exists as standalone one")
	}

	deleteVMAndWait := func(vm *v1.VirtualMachine) {
		Expect(virtClient.VirtualMachine(namespace).Delete(context.Background(), vm.Name, metav1.DeleteOptions{})).To(Succeed())
		Eventually(matcher.ThisVM(vm), 2*time.Minute, time.Second).Should(matcher.BeGone())
	}

	It("should not adopt a standalone DataVolume referenced by dataVolumeTemplates", func() {
		standaloneDV := newBlankDataVolume("standalone-dv", "")
		_, err := virtClient.CdiClient().CdiV1beta1().DataVolumes(namespace).Create(context.Background(), standaloneDV, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		vm := newVMWithDataVolumeTemplate(standaloneDV, v1.RunStrategyAlways)
		vm, err = virtClient.VirtualMachine(namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		expectStartupBlockedByStandaloneDataVolume(vm.Name)
		Consistently(func(g Gomega) {
			dv, err := virtClient.CdiClient().CdiV1beta1().DataVolumes(namespace).Get(context.Background(), standaloneDV.Name, metav1.GetOptions{})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(metav1.GetControllerOf(dv)).To(BeNil())
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("Deleting the VM and verifying the standalone DataVolume is not garbage collected")
		deleteVMAndWait(vm)
		Consistently(func(g Gomega) {
			_, err := virtClient.CdiClient().CdiV1beta1().DataVolumes(namespace).Get(context.Background(), standaloneDV.Name, metav1.GetOptions{})
			g.Expect(err).ToNot(HaveOccurred())
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	})

	It("should not take over a DataVolume owned by another VM", func() {
		dv := newBlankDataVolume("shared-dv", "")

		ownerVM := newVMWithDataVolumeTemplate(dv, v1.RunStrategyHalted)
		ownerVM, err := virtClient.VirtualMachine(namespace).Create(context.Background(), ownerVM, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		expectDataVolumeControlledBy(dv.Name, ownerVM)

		otherVM := newVMWithDataVolumeTemplate(dv, v1.RunStrategyHalted)
		otherVM.Name = "other-" + ownerVM.Name
		otherVM, err = virtClient.VirtualMachine(namespace).Create(context.Background(), otherVM, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		expectDataVolumeCollision(otherVM.Name, fmt.Sprintf("is owned by another VM %s", ownerVM.Name))

		By("Deleting the second VM and verifying the DataVolume stays with its owner")
		deleteVMAndWait(otherVM)
		Consistently(func(g Gomega) {
			dv, err := virtClient.CdiClient().CdiV1beta1().DataVolumes(namespace).Get(context.Background(), dv.Name, metav1.GetOptions{})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(metav1.GetControllerOf(dv)).ToNot(BeNil())
			g.Expect(metav1.GetControllerOf(dv).UID).To(Equal(ownerVM.UID))
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	})

	Context("with snapshot storage class", decorators.RequiresSnapshotStorageClass, func() {
		var snapshotStorageClass string

		BeforeEach(func() {
			var err error
			snapshotStorageClass, err = libstorage.GetSnapshotStorageClass(virtClient)
			Expect(err).ToNot(HaveOccurred())
			if snapshotStorageClass == "" {
				Fail("Failing test, no VolumeSnapshot support")
			}
		})

		createStoppedSourceVM := func() *v1.VirtualMachine {
			dv := newBlankDataVolume("src-dv", snapshotStorageClass)
			vm := newVMWithDataVolumeTemplate(dv, v1.RunStrategyAlways)
			vm, err := virtClient.VirtualMachine(namespace).Create(context.Background(), vm, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(matcher.ThisVM(vm), 360*time.Second, time.Second).Should(matcher.BeReady())
			return libvmops.StopVirtualMachine(vm)
		}

		createSnapshot := func(vm *v1.VirtualMachine) *snapshotv1.VirtualMachineSnapshot {
			snapshot, err := virtClient.VirtualMachineSnapshot(namespace).Create(context.Background(), libstorage.NewSnapshot(vm.Name, namespace), metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			return libstorage.WaitSnapshotSucceeded(virtClient, namespace, snapshot.Name)
		}

		restoreAndWait := func(targetVMName, snapshotName string) *snapshotv1.VirtualMachineRestore {
			restore := &snapshotv1.VirtualMachineRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "restore-" + targetVMName,
					Namespace: namespace,
				},
				Spec: snapshotv1.VirtualMachineRestoreSpec{
					Target: corev1.TypedLocalObjectReference{
						APIGroup: pointer.P(v1.GroupVersion.Group),
						Kind:     "VirtualMachine",
						Name:     targetVMName,
					},
					VirtualMachineSnapshotName: snapshotName,
				},
			}
			restore, err := virtClient.VirtualMachineRestore(namespace).Create(context.Background(), restore, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(func(g Gomega) {
				restore, err = virtClient.VirtualMachineRestore(namespace).Get(context.Background(), restore.Name, metav1.GetOptions{})
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(restore.Status).ToNot(BeNil())
				g.Expect(restore.Status.Complete).To(HaveValue(BeTrue()))
			}, 180*time.Second, time.Second).Should(Succeed())
			return restore
		}

		newVMClone := func(srcVMName, targetVMName string) *clonev1.VirtualMachineClone {
			return &clonev1.VirtualMachineClone{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "clone-",
					Namespace:    namespace,
				},
				Spec: clonev1.VirtualMachineCloneSpec{
					Source: &corev1.TypedLocalObjectReference{
						APIGroup: pointer.P(v1.GroupVersion.Group),
						Kind:     "VirtualMachine",
						Name:     srcVMName,
					},
					Target: &corev1.TypedLocalObjectReference{
						APIGroup: pointer.P(v1.GroupVersion.Group),
						Kind:     "VirtualMachine",
						Name:     targetVMName,
					},
				},
			}
		}

		expectVMStartsWithOwnedDataVolume := func(vmName string) {
			vm, err := virtClient.VirtualMachine(namespace).Get(context.Background(), vmName, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(vm.Spec.DataVolumeTemplates).To(HaveLen(1))
			dvName := vm.Spec.DataVolumeTemplates[0].Name

			vm = libvmops.StartVirtualMachine(vm)
			expectDataVolumeControlledBy(dvName, vm)
			Expect(getDataVolume(dvName).Labels).To(HaveKeyWithValue(v1.CreatedByLabel, string(vm.UID)))
		}

		DescribeTable("should start a VM restored from a snapshot", func(restoreToNewVM bool) {
			srcVM := createStoppedSourceVM()
			snapshot := createSnapshot(srcVM)

			targetVMName := srcVM.Name
			if restoreToNewVM {
				targetVMName = "restored-" + srcVM.Name
			}
			restoreAndWait(targetVMName, snapshot.Name)

			expectVMStartsWithOwnedDataVolume(targetVMName)
		},
			Entry("to the same VM", false),
			Entry("to a new VM", true),
		)

		It("should start a VM cloned from another VM", func() {
			const targetVMName = "vm-cloned"

			srcVM := createStoppedSourceVM()

			vmClone, err := virtClient.VirtualMachineClone(namespace).Create(context.Background(), newVMClone(srcVM.Name, targetVMName), metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(func(g Gomega) {
				vmClone, err = virtClient.VirtualMachineClone(namespace).Get(context.Background(), vmClone.Name, metav1.GetOptions{})
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(vmClone.Status.Phase).To(Equal(clonev1.Succeeded))
			}, 3*time.Minute, 2*time.Second).Should(Succeed())

			expectVMStartsWithOwnedDataVolume(targetVMName)
		})

		It("should not adopt a standalone DataVolume that conflicts with a restore DataVolume during VM clone", func() {
			const targetVMName = "vm-cloned"

			srcVM := createStoppedSourceVM()

			By("Creating a VM clone")
			vmClone, err := virtClient.VirtualMachineClone(namespace).Create(context.Background(), newVMClone(srcVM.Name, targetVMName), metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			By("Waiting for the internal VirtualMachineRestore created by the clone controller")
			var internalRestore *snapshotv1.VirtualMachineRestore
			Eventually(func() error {
				internalRestore, err = virtClient.VirtualMachineRestore(namespace).Get(context.Background(), fmt.Sprintf("tmp-restore-%s", vmClone.UID), metav1.GetOptions{})
				return err
			}, 2*time.Minute, 100*time.Millisecond).Should(Succeed())

			By("Replacing the restore DataVolume with a standalone one")
			conflictingDVName := fmt.Sprintf("restore-%s-%s", internalRestore.UID, volumeName)
			err = virtClient.CdiClient().CdiV1beta1().DataVolumes(namespace).Delete(context.Background(), conflictingDVName, metav1.DeleteOptions{})
			Expect(err).To(Or(Not(HaveOccurred()), MatchError(ContainSubstring("not found"))))
			Eventually(matcher.ThisDVWith(namespace, conflictingDVName), 30*time.Second, 500*time.Millisecond).Should(matcher.BeGone())

			standaloneDV := newBlankDataVolume(conflictingDVName, snapshotStorageClass)
			_, err = virtClient.CdiClient().CdiV1beta1().DataVolumes(namespace).Create(context.Background(), standaloneDV, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			libstorage.EventuallyDV(standaloneDV, 180, matcher.HaveSucceeded())

			By("Verifying the standalone DataVolume is neither labeled nor adopted")
			Consistently(func(g Gomega) {
				dv, err := virtClient.CdiClient().CdiV1beta1().DataVolumes(namespace).Get(context.Background(), conflictingDVName, metav1.GetOptions{})
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(dv.Labels).ToNot(HaveKey(v1.CreatedByLabel))
				g.Expect(metav1.GetControllerOf(dv)).To(BeNil())
			}, 30*time.Second, 2*time.Second).Should(Succeed())

			By("Verifying the cloned VM, if created, cannot start with the standalone DataVolume")
			clonedVM, err := virtClient.VirtualMachine(namespace).Get(context.Background(), targetVMName, metav1.GetOptions{})
			if err == nil {
				clonedVM.Spec.RunStrategy = pointer.P(v1.RunStrategyAlways)
				_, err = virtClient.VirtualMachine(namespace).Update(context.Background(), clonedVM, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())
				expectStartupBlockedByStandaloneDataVolume(targetVMName)
			}
		})
	})
}))
