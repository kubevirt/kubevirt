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
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"
	"github.com/openshift/library-go/pkg/build/naming"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/validation"

	backupapi "kubevirt.io/api/backup"
	backupv1 "kubevirt.io/api/backup/v1beta1"
	"kubevirt.io/api/core"
	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/apimachinery"
	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/libdv"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"
	backendstorage "kubevirt.io/kubevirt/pkg/storage/backend-storage"
	backup "kubevirt.io/kubevirt/pkg/storage/cbt"
	cbt "kubevirt.io/kubevirt/pkg/storage/cbt"
	exportapi "kubevirt.io/kubevirt/pkg/storage/export/export"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/storage/velero"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"

	"kubevirt.io/kubevirt/tests/console"
	cd "kubevirt.io/kubevirt/tests/containerdisk"
	"kubevirt.io/kubevirt/tests/decorators"
	"kubevirt.io/kubevirt/tests/events"
	"kubevirt.io/kubevirt/tests/exec"
	"kubevirt.io/kubevirt/tests/framework/checks"
	"kubevirt.io/kubevirt/tests/framework/kubevirt"
	"kubevirt.io/kubevirt/tests/framework/matcher"
	"kubevirt.io/kubevirt/tests/libkubevirt"
	kvconfig "kubevirt.io/kubevirt/tests/libkubevirt/config"
	"kubevirt.io/kubevirt/tests/libmigration"
	"kubevirt.io/kubevirt/tests/libpod"
	"kubevirt.io/kubevirt/tests/libstorage"
	"kubevirt.io/kubevirt/tests/libvmifact"
	"kubevirt.io/kubevirt/tests/libvmops"
	"kubevirt.io/kubevirt/tests/testsuite"
)

var _ = Describe(SIG("Backup", func() {
	var (
		err        error
		virtClient kubecli.KubevirtClient
		vm         *v1.VirtualMachine
	)

	BeforeEach(func() {
		virtClient = kubevirt.Client()
	})

	DescribeTable("Full Backup with source VirtualMachine", func(pvcSize string, expectedBackupCount int) {
		dv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
			),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(dv,
			libvmi.WithLabels(cbt.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
		)

		By(fmt.Sprintf("Creating VM %s", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		targetPVC := libstorage.CreateFSPVC("target-pvc", testsuite.GetTestNamespace(vm), pvcSize, libstorage.WithStorageProfile())

		By("Creating the backup")
		backupName := backupName(vm.Name)
		createAndVerifyFullVMBackup(virtClient, backupName, vm.Name, vm.Namespace, targetPVC.Name, waitBackupSucceeded)
		if expectedBackupCount > 1 {
			By("Deleting the backup")
			deleteVMBackup(virtClient, vm.Namespace, backupName)
			By("Creating another backup")
			createAndVerifyFullVMBackup(virtClient, backupName, vm.Name, vm.Namespace, targetPVC.Name, waitBackupSucceeded)
		}
		expectedDiskSize := resource.MustParse(cd.AlpineVolumeSize)
		expectedDiskSizes := []int64{expectedDiskSize.Value()}
		verifyBackupTargetPVCOutput(virtClient, targetPVC, vm.Name, expectedBackupCount, expectedDiskSizes)
	},
		Entry("should succeed", getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), 1),
		Entry("2 backups to the same PVC should succeed", getDoubleTargetPVCSize(cd.AlpineVolumeSize), 2),
	)

	It("Should expose FS Freeze status early in backup", func() {
		dv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
			),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(dv,
			libvmi.WithLabels(cbt.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
		)

		By(fmt.Sprintf("Creating VM %s", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		targetPVC := libstorage.CreateFSPVC("target-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		tokenValue := "backup-token-" + rand.String(5)
		tokenSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "backup-secret-" + rand.String(5),
				Namespace: vm.Namespace,
			},
			StringData: map[string]string{
				"token": tokenValue,
			},
		}
		_, err = virtClient.CoreV1().Secrets(vm.Namespace).Create(context.Background(), tokenSecret, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Creating backup")
		backupName := backupName(vm.Name)
		backup := NewBackup(backupName, vm.Namespace, targetPVC.Name)
		backup.Spec.Source = corev1.TypedLocalObjectReference{
			APIGroup: pointer.P(backupapi.GroupName),
			Kind:     backupv1.VirtualMachineBackupTrackerGroupVersionKind.Kind,
			Name:     tracker.Name,
		}
		backup.Spec.Mode = pointer.P(backupv1.PullMode)
		backup.Spec.TokenSecretRef = tokenSecret.Name
		backup, err = virtClient.VirtualMachineBackup(backup.Namespace).Create(context.Background(), backup, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Waiting for Quiesced condition to be set early (before backup completion)")
		Eventually(func() *metav1.Condition {
			var err error
			backup, err = virtClient.VirtualMachineBackup(backup.Namespace).Get(context.Background(), backup.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			if backup.Status == nil {
				return nil
			}
			return meta.FindStatusCondition(backup.Status.Conditions, string(backupv1.ConditionQuiesced))
		}, 60*time.Second, 2*time.Second).ShouldNot(BeNil(), "Quiesced condition should be set early in backup process")

		By("Verifying Quiesced condition is True with Succeeded reason")
		condition := meta.FindStatusCondition(backup.Status.Conditions, string(backupv1.ConditionQuiesced))
		Expect(condition).ToNot(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionTrue), "Quiesced condition should be True when guest agent is available")
		Expect(condition.Reason).To(Equal(backupv1.ReasonQuiesceSucceeded))

		By("Waiting for export to be ready before cleanup")
		backup = waitBackupExportReady(virtClient, backup.Namespace, backup.Name)

		By("Deleting backup")
		deleteVMBackup(virtClient, backup.Namespace, backup.Name)
	})

	It("Full and Incremental Backup with BackupTracker", func() {
		const (
			testDataSizeMB    = 50
			testDataSizeBytes = testDataSizeMB * 1024 * 1024
		)

		dv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
			),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(dv,
			libvmi.WithLabels(cbt.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
			withCloudInitNoCloudDummy(),
		)

		By(fmt.Sprintf("Creating VM %s", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		fullBackupPVC := libstorage.CreateFSPVC("full-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())
		incrementalBackupPVC := libstorage.CreateFSPVC("incremental-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		expectedDiskSize := resource.MustParse(cd.AlpineVolumeSize)

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Creating first full backup with tracker reference")
		fullBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, fullBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(fullBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)), "First backup should be Full")
		Expect(fullBackup.Status.CheckpointName).ToNot(BeNil())
		Expect(fullBackup.Status.IncludedVolumes).To(HaveLen(1), "Should have one included volume")

		By("Verifying full backup size matches disk size")
		verifyBackupTargetPVCOutput(virtClient, fullBackupPVC, vm.Name, 1, []int64{expectedDiskSize.Value()})

		By("Verifying BackupTracker was updated with first checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		firstCheckpoint := tracker.Status.LatestCheckpoint
		Expect(firstCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after first backup")
		Expect(firstCheckpoint.Name).To(Equal(*fullBackup.Status.CheckpointName), "First checkpoint should match backup checkpoint")
		Expect(firstCheckpoint.CreationTime).ToNot(BeNil())

		By(fmt.Sprintf("Writing %dMB of data to VM disk before incremental backup", testDataSizeMB))
		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(console.LoginToAlpine(vmi)).To(Succeed(), "Should be able to login to Alpine VM")
		// Write random data to root home directory (on disk) not /tmp (which is tmpfs/RAM)
		// Use /dev/urandom instead of /dev/zero to ensure data is actually written to QCOW2 (not optimized as sparse zeros)
		err = console.RunCommand(vmi, fmt.Sprintf("dd if=/dev/urandom of=/root/testfile bs=1M count=%d && sync", testDataSizeMB), 2*time.Minute)
		Expect(err).ToNot(HaveOccurred())

		By("Creating second incremental backup with same tracker reference")
		incrementalBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, incrementalBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(incrementalBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Incremental)), "Second backup should be Incremental")
		Expect(incrementalBackup.Status.CheckpointName).ToNot(BeNil())
		Expect(incrementalBackup.Status.IncludedVolumes).To(HaveLen(1), "Should have one included volume")

		By("Verifying BackupTracker was updated with new checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after second backup")
		Expect(tracker.Status.LatestCheckpoint.Name).To(Equal(*incrementalBackup.Status.CheckpointName), "Second checkpoint should match backup checkpoint")
		Expect(tracker.Status.LatestCheckpoint.Name).ToNot(Equal(firstCheckpoint.Name), "Second checkpoint should have a different name")
		Expect(tracker.Status.LatestCheckpoint.CreationTime).ToNot(BeNil())
		Expect(tracker.Status.LatestCheckpoint.CreationTime).ToNot(Equal(firstCheckpoint.CreationTime))

		By("Verifying incremental backup size matches the amount of data written")
		// Expected size should be around the amount of data we wrote
		verifyBackupTargetPVCOutput(virtClient, incrementalBackupPVC, vm.Name, 1, []int64{testDataSizeBytes})
	})

	It("Full and Incremental Backup with 2 disks", func() {
		const (
			testDataSizeMB    = 50
			testDataSizeBytes = testDataSizeMB * 1024 * 1024
			blankDiskSize     = "256Mi"
		)

		bootDv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
			),
		)

		blankDv := libdv.NewDataVolume(
			libdv.WithBlankImageSource(),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(blankDiskSize),
			),
		)

		vm = libstorage.RenderVMWithDataVolumeTemplate(bootDv,
			libvmi.WithLabels(cbt.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
			withCloudInitNoCloudDummy(),
		)

		libstorage.AddDataVolumeTemplate(vm, blankDv)
		libstorage.AddDataVolume(vm, "disk1", blankDv)

		By(fmt.Sprintf("Creating VM %s with 2 disks", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		// Calculate PVC sizes for full and incremental backups
		totalSize := resource.MustParse(cd.AlpineVolumeSize)
		blankSize := resource.MustParse(blankDiskSize)
		totalSize.Add(blankSize)
		fullBackupPVCSize := getTargetPVCSizeWithOverhead(totalSize.String())

		fullBackupPVC := libstorage.CreateFSPVC("full-backup-pvc", testsuite.GetTestNamespace(vm), fullBackupPVCSize, libstorage.WithStorageProfile())
		incrementalBackupPVC := libstorage.CreateFSPVC("incremental-backup-pvc", testsuite.GetTestNamespace(vm), fullBackupPVCSize, libstorage.WithStorageProfile())

		expectedBootDiskSize := resource.MustParse(cd.AlpineVolumeSize)
		expectedBlankDiskSize := resource.MustParse(blankDiskSize)

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Creating first full backup with tracker reference")
		fullBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, fullBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(fullBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)), "First backup should be Full")
		Expect(fullBackup.Status.CheckpointName).ToNot(BeNil())
		Expect(fullBackup.Status.IncludedVolumes).To(HaveLen(2), "Should have two included volumes")

		By("Verifying full backup has 2 qcow2 files with correct sizes")
		expectedDiskSizes := []int64{expectedBootDiskSize.Value(), expectedBlankDiskSize.Value()}
		verifyBackupTargetPVCOutput(virtClient, fullBackupPVC, vm.Name, 1, expectedDiskSizes)

		By("Verifying BackupTracker was updated with first checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		firstCheckpoint := tracker.Status.LatestCheckpoint
		Expect(firstCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after first backup")
		Expect(firstCheckpoint.Name).To(Equal(*fullBackup.Status.CheckpointName), "First checkpoint should match backup checkpoint")

		By(fmt.Sprintf("Writing %dMB of data to boot disk before incremental backup", testDataSizeMB))
		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(console.LoginToAlpine(vmi)).To(Succeed(), "Should be able to login to Alpine VM")

		// Write random data to root home directory on boot disk
		err = console.RunCommand(vmi, fmt.Sprintf("dd if=/dev/urandom of=/root/testfile bs=1M count=%d && sync", testDataSizeMB), 2*time.Minute)
		Expect(err).ToNot(HaveOccurred())

		By("Writing data directly to second disk")
		// Write random data directly to the raw block device (no formatting needed)
		err = console.RunCommand(vmi, fmt.Sprintf("dd if=/dev/urandom of=/dev/vdc bs=1M count=%d && sync", testDataSizeMB), 2*time.Minute)
		Expect(err).ToNot(HaveOccurred())

		By("Creating second incremental backup with same tracker reference")
		incrementalBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, incrementalBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(incrementalBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Incremental)), "Second backup should be Incremental")
		Expect(incrementalBackup.Status.CheckpointName).ToNot(BeNil())
		Expect(incrementalBackup.Status.IncludedVolumes).To(HaveLen(2), "Should have two included volumes")

		By("Verifying BackupTracker was updated with new checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after second backup")
		Expect(tracker.Status.LatestCheckpoint.Name).To(Equal(*incrementalBackup.Status.CheckpointName), "Second checkpoint should match backup checkpoint")
		Expect(tracker.Status.LatestCheckpoint.Name).ToNot(Equal(firstCheckpoint.Name), "Second checkpoint should have a different name")

		By("Verifying incremental backup has 2 qcow2 files with sizes matching data written")
		// Both disks should have approximately testDataSizeBytes of changed data
		incrementalExpectedSizes := []int64{testDataSizeBytes, testDataSizeBytes}
		verifyBackupTargetPVCOutput(virtClient, incrementalBackupPVC, vm.Name, 1, incrementalExpectedSizes)
	})

	It("Incremental Backup after VM shutdown and restart", func() {
		const (
			testDataSizeMB    = 50
			testDataSizeBytes = testDataSizeMB * 1024 * 1024
		)

		dv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
			),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(dv,
			libvmi.WithLabels(cbt.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
			withCloudInitNoCloudDummy(),
		)

		By(fmt.Sprintf("Creating VM %s", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		fullBackupPVC := libstorage.CreateFSPVC("full-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())
		incrementalBackupPVC := libstorage.CreateFSPVC("incremental-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		expectedDiskSize := resource.MustParse(cd.AlpineVolumeSize)

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Creating first full backup with tracker reference")
		fullBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, fullBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(fullBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)), "First backup should be Full")
		Expect(fullBackup.Status.CheckpointName).ToNot(BeNil())

		By("Verifying full backup size matches disk size")
		verifyBackupTargetPVCOutput(virtClient, fullBackupPVC, vm.Name, 1, []int64{expectedDiskSize.Value()})

		By("Verifying BackupTracker was updated with first checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		firstCheckpoint := tracker.Status.LatestCheckpoint
		Expect(firstCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after first backup")
		Expect(firstCheckpoint.Name).To(Equal(*fullBackup.Status.CheckpointName), "First checkpoint should match backup checkpoint")

		By(fmt.Sprintf("Writing %dMB of data to VM disk before shutdown", testDataSizeMB))
		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(console.LoginToAlpine(vmi)).To(Succeed(), "Should be able to login to Alpine VM")
		err = console.RunCommand(vmi, fmt.Sprintf("dd if=/dev/urandom of=/root/testfile bs=1M count=%d && sync", testDataSizeMB), 2*time.Minute)
		Expect(err).ToNot(HaveOccurred())

		By("Listing checkpoints before VM stop")
		checkpointsBeforeStop := listDomainCheckpoints(vmi)
		Expect(checkpointsBeforeStop).To(HaveLen(1), "Should have exactly one checkpoint before stop")
		Expect(checkpointsBeforeStop[0]).To(Equal(firstCheckpoint.Name), "Checkpoint name should match tracker checkpoint")

		By("Stopping the VM gracefully")
		err = virtClient.VirtualMachine(vm.Namespace).Stop(context.Background(), vm.Name, &v1.StopOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Waiting for VMI to be deleted (VM stopped)")
		Eventually(func() error {
			_, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			return err
		}, 180*time.Second, 2*time.Second).Should(MatchError(errors.IsNotFound, "k8serrors.IsNotFound"),
			"VMI should be deleted after VM stop")

		By("Starting the VM again")
		err = virtClient.VirtualMachine(vm.Namespace).Start(context.Background(), vm.Name, &v1.StartOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Waiting for VM to be running and guest agent connected")
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		By("Verifying BackupTracker still has the checkpoint after VM restart")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil(), "Tracker should still have checkpoint after VM restart")
		Expect(tracker.Status.LatestCheckpoint.Name).To(Equal(firstCheckpoint.Name), "Checkpoint should be the same after restart")

		By("Creating second backup after VM restart - this should be incremental")
		incrementalBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, incrementalBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(incrementalBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Incremental)),
			"Backup after VM restart should be Incremental (checkpoint was redefined)")
		Expect(incrementalBackup.Status.CheckpointName).ToNot(BeNil())
		Expect(incrementalBackup.Status.IncludedVolumes).To(HaveLen(1), "Should have one included disk")

		By("Verifying BackupTracker was updated with new checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after second backup")
		Expect(tracker.Status.LatestCheckpoint.Name).To(Equal(*incrementalBackup.Status.CheckpointName), "Second checkpoint should match backup checkpoint")
		Expect(tracker.Status.LatestCheckpoint.Name).ToNot(Equal(firstCheckpoint.Name), "Second checkpoint should have a different name")

		By("Verifying incremental backup size matches the amount of data written")
		verifyBackupTargetPVCOutput(virtClient, incrementalBackupPVC, vm.Name, 1, []int64{testDataSizeBytes})
	})

	It("Backup falls back to Full for a volume repointed at another PVC", func() {
		const (
			bootDiskName  = "disk0"
			dataDiskName  = "disk1"
			blankDiskSize = "256Mi"
		)

		bootDv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(libdv.StorageWithVolumeSize(cd.AlpineVolumeSize)),
		)
		dataDv := libdv.NewDataVolume(
			libdv.WithBlankImageSource(),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(libdv.StorageWithVolumeSize(blankDiskSize)),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(bootDv,
			libvmi.WithLabels(cbt.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
			withCloudInitNoCloudDummy(),
		)
		dataDv, err = virtClient.CdiClient().CdiV1beta1().DataVolumes(dataDv.Namespace).Create(context.Background(), dataDv, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		libstorage.AddDataVolume(vm, dataDiskName, dataDv)

		By(fmt.Sprintf("Creating VM %s with 2 disks", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		totalSize := resource.MustParse(cd.AlpineVolumeSize)
		totalSize.Add(resource.MustParse(blankDiskSize))
		fullBackupPVC := libstorage.CreateFSPVC("full-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(totalSize.String()), libstorage.WithStorageProfile())
		secondBackupPVC := libstorage.CreateFSPVC("second-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(totalSize.String()), libstorage.WithStorageProfile())

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Creating first full backup")
		fullBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, fullBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(fullBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)), "First backup should be Full")

		By("Stopping the VM")
		err = virtClient.VirtualMachine(vm.Namespace).Stop(context.Background(), vm.Name, &v1.StopOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(func() error {
			_, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			return err
		}, 180*time.Second, 2*time.Second).Should(MatchError(errors.IsNotFound, "k8serrors.IsNotFound"))

		By(fmt.Sprintf("Repointing volume %s at a new DataVolume", dataDiskName))
		newDataDv := libdv.NewDataVolume(
			libdv.WithBlankImageSource(),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(libdv.StorageWithVolumeSize(blankDiskSize)),
		)
		newDataDv, err = virtClient.CdiClient().CdiV1beta1().DataVolumes(newDataDv.Namespace).Create(context.Background(), newDataDv, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		dataVolumeIndex := slices.IndexFunc(vm.Spec.Template.Spec.Volumes, func(v v1.Volume) bool { return v.Name == dataDiskName })
		Expect(dataVolumeIndex).ToNot(Equal(-1))
		dataVolumePath := fmt.Sprintf("/spec/template/spec/volumes/%d", dataVolumeIndex)
		repointPatch, err := patch.New(
			patch.WithTest(dataVolumePath+"/name", dataDiskName),
			patch.WithReplace(dataVolumePath+"/dataVolume/name", newDataDv.Name),
		).GeneratePayload()
		Expect(err).ToNot(HaveOccurred())
		vm, err = virtClient.VirtualMachine(vm.Namespace).Patch(context.Background(), vm.Name, types.JSONPatchType, repointPatch, metav1.PatchOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Starting the VM again")
		err = virtClient.VirtualMachine(vm.Namespace).Start(context.Background(), vm.Name, &v1.StartOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		By("Creating second backup - only the repointed volume should fall back to Full")
		secondBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, secondBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(secondBackup.Status.IncludedVolumes).To(ConsistOf(
			And(HaveField("VolumeName", bootDiskName), HaveField("Type", backupv1.Incremental)),
			And(HaveField("VolumeName", dataDiskName), HaveField("Type", backupv1.Full)),
		))
	})

	It("Backup skips read-only disks and backs up a disk made writable again in Full", func() {
		const (
			bootDiskName  = "disk0"
			dataDiskName  = "disk1"
			cdromName     = "cdrom0"
			blankDiskSize = "256Mi"
		)

		bootDv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(libdv.StorageWithVolumeSize(cd.AlpineVolumeSize)),
		)
		dataDv := libdv.NewDataVolume(
			libdv.WithBlankImageSource(),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(libdv.StorageWithVolumeSize(blankDiskSize)),
		)
		cdromDv := libdv.NewDataVolume(
			libdv.WithBlankImageSource(),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(libdv.StorageWithVolumeSize(blankDiskSize)),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(bootDv,
			libvmi.WithLabels(cbt.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
			withCloudInitNoCloudDummy(),
		)
		libstorage.AddDataVolumeTemplate(vm, dataDv)
		libstorage.AddDataVolume(vm, dataDiskName, dataDv)
		libstorage.AddDataVolumeTemplate(vm, cdromDv)
		vm.Spec.Template.Spec.Domain.Devices.Disks = append(vm.Spec.Template.Spec.Domain.Devices.Disks, v1.Disk{
			Name:       cdromName,
			DiskDevice: v1.DiskDevice{CDRom: &v1.CDRomTarget{Bus: v1.DiskBusSATA}},
		})
		vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
			Name:         cdromName,
			VolumeSource: v1.VolumeSource{DataVolume: &v1.DataVolumeSource{Name: cdromDv.Name}},
		})

		By(fmt.Sprintf("Creating VM %s with 2 disks and a CD-ROM", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		totalSize := resource.MustParse(cd.AlpineVolumeSize)
		totalSize.Add(resource.MustParse(blankDiskSize))
		backupPVCSize := getTargetPVCSizeWithOverhead(totalSize.String())

		restartWithDataDisk := func(diskPatch func(diskPath string) patch.PatchOption) {
			By("Stopping the VM")
			err := virtClient.VirtualMachine(vm.Namespace).Stop(context.Background(), vm.Name, &v1.StopOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(func() error {
				_, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
				return err
			}, 180*time.Second, 2*time.Second).Should(MatchError(errors.IsNotFound, "k8serrors.IsNotFound"))

			diskIndex := slices.IndexFunc(vm.Spec.Template.Spec.Domain.Devices.Disks, func(d v1.Disk) bool { return d.Name == dataDiskName })
			Expect(diskIndex).ToNot(Equal(-1))
			diskPath := fmt.Sprintf("/spec/template/spec/domain/devices/disks/%d", diskIndex)
			payload, err := patch.New(patch.WithTest(diskPath+"/name", dataDiskName), diskPatch(diskPath)).GeneratePayload()
			Expect(err).ToNot(HaveOccurred())
			vm, err = virtClient.VirtualMachine(vm.Namespace).Patch(context.Background(), vm.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
			Expect(err).ToNot(HaveOccurred())

			By("Starting the VM again")
			err = virtClient.VirtualMachine(vm.Namespace).Start(context.Background(), vm.Name, &v1.StartOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
			libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)
		}

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Creating first full backup - the CD-ROM should be skipped")
		fullBackupPVC := libstorage.CreateFSPVC("full-backup-pvc", testsuite.GetTestNamespace(vm), backupPVCSize, libstorage.WithStorageProfile())
		fullBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, fullBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(fullBackup.Status.IncludedVolumes).To(ConsistOf(
			And(HaveField("VolumeName", bootDiskName), HaveField("Type", backupv1.Full)),
			And(HaveField("VolumeName", dataDiskName), HaveField("Type", backupv1.Full)),
		))

		By(fmt.Sprintf("Making disk %s read-only", dataDiskName))
		restartWithDataDisk(func(diskPath string) patch.PatchOption {
			return patch.WithAdd(diskPath+"/disk/readonly", true)
		})

		By("Creating a backup while the disk is read-only - only the boot disk should be included")
		readOnlyBackupPVC := libstorage.CreateFSPVC("read-only-backup-pvc", testsuite.GetTestNamespace(vm), backupPVCSize, libstorage.WithStorageProfile())
		readOnlyBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, readOnlyBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(readOnlyBackup.Status.IncludedVolumes).To(ConsistOf(
			And(HaveField("VolumeName", bootDiskName), HaveField("Type", backupv1.Incremental)),
		))

		By(fmt.Sprintf("Making disk %s writable again", dataDiskName))
		restartWithDataDisk(func(diskPath string) patch.PatchOption {
			return patch.WithRemove(diskPath + "/disk/readonly")
		})

		By("Creating a backup after the disk is writable again - it should fall back to Full")
		writableBackupPVC := libstorage.CreateFSPVC("writable-backup-pvc", testsuite.GetTestNamespace(vm), backupPVCSize, libstorage.WithStorageProfile())
		writableBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, writableBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(writableBackup.Status.IncludedVolumes).To(ConsistOf(
			And(HaveField("VolumeName", bootDiskName), HaveField("Type", backupv1.Incremental)),
			And(HaveField("VolumeName", dataDiskName), HaveField("Type", backupv1.Full)),
		))
	})

	It("Backup falls back to Full when checkpoint is corrupted", func() {
		dv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
			),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(dv,
			libvmi.WithLabels(cbt.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
		)

		By(fmt.Sprintf("Creating VM %s", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		fullBackupPVC := libstorage.CreateFSPVC("full-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())
		secondBackupPVC := libstorage.CreateFSPVC("second-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		expectedDiskSize := resource.MustParse(cd.AlpineVolumeSize)

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Creating first full backup")
		fullBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, fullBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(fullBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)), "First backup should be Full")
		Expect(fullBackup.Status.CheckpointName).ToNot(BeNil())
		checkpointName := *fullBackup.Status.CheckpointName

		By("Verifying BackupTracker has checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil())
		Expect(tracker.Status.LatestCheckpoint.Name).To(Equal(checkpointName))

		By("Stopping the VM to access the disk")
		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())

		pvcName := backendstorage.CurrentPVCName(vmi)
		Expect(pvcName).ToNot(BeEmpty(), "Backend storage PVC name should not be empty")
		cbtOverlayPath := cbt.GetQCOW2OverlayBackendPath(vm.Spec.Template.Spec.Volumes[0].Name, storagetypes.PVCNameFromVirtVolume(&vm.Spec.Template.Spec.Volumes[0]))

		err = virtClient.VirtualMachine(vm.Namespace).Stop(context.Background(), vm.Name, &v1.StopOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(func() error {
			_, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			return err
		}, 180*time.Second, 2*time.Second).Should(MatchError(errors.IsNotFound, "k8serrors.IsNotFound"))

		By("Corrupting the checkpoint by deleting the QCOW2 overlay")
		corruptBitmap(virtClient, vm.Namespace, pvcName, cbtOverlayPath)

		By("Starting the VM again")
		err = virtClient.VirtualMachine(vm.Namespace).Start(context.Background(), vm.Name, &v1.StartOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		By("Creating second backup - should be Full since checkpoint was corrupted")
		secondBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, secondBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(secondBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)),
			"Backup should fall back to Full when checkpoint was corrupted")

		By("Verifying second backup is a full backup")
		verifyBackupTargetPVCOutput(virtClient, secondBackupPVC, vm.Name, 1, []int64{expectedDiskSize.Value()})
	})

	It("Backup stays incremental after hotplug volume removal and restart", func() {
		const (
			testDataSizeMB    = 50
			testDataSizeBytes = testDataSizeMB * 1024 * 1024
			bootDiskName      = "disk0"
			hotplugDiskSize   = "256Mi"
			hotplugDiskName   = "hotplug-disk"
		)

		By("Creating boot disk DataVolume")
		bootDv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
			),
		)

		By("Creating VM with boot disk and CBT enabled")
		vm = libstorage.RenderVMWithDataVolumeTemplate(bootDv,
			libvmi.WithLabels(cbt.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
			withCloudInitNoCloudDummy(),
		)

		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		By("Creating hotplug DataVolume")
		hotplugDv := libdv.NewDataVolume(
			libdv.WithBlankImageSource(),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(hotplugDiskSize),
			),
		)
		hotplugDv, err = virtClient.CdiClient().CdiV1beta1().DataVolumes(hotplugDv.Namespace).Create(context.Background(), hotplugDv, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Hotplugging volume to running VM")
		hotplugVolumeName := "hotplug-volume"
		vm = libstorage.AddHotplugDiskAndVolume(virtClient, vm, hotplugVolumeName, hotplugDv.Name)

		By("Waiting for hotplug volume to be ready")
		libstorage.WaitForHotplugToComplete(virtClient, vm, hotplugVolumeName, hotplugDv.Name, true)

		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())

		totalSize := resource.MustParse(cd.AlpineVolumeSize)
		hotplugSize := resource.MustParse(hotplugDiskSize)
		totalSize.Add(hotplugSize)
		fullBackupPVCSize := getTargetPVCSizeWithOverhead(totalSize.String())

		fullBackupPVC := libstorage.CreateFSPVC("full-backup-pvc", testsuite.GetTestNamespace(vm), fullBackupPVCSize, libstorage.WithStorageProfile())

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Creating full backup with both boot disk and hotplug volume")
		fullBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, fullBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(fullBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)), "First backup should be Full")
		Expect(fullBackup.Status.CheckpointName).ToNot(BeNil())
		Expect(fullBackup.Status.IncludedVolumes).To(ConsistOf(
			HaveField("VolumeName", bootDiskName),
			HaveField("VolumeName", hotplugVolumeName),
		), "Backup should include exactly the boot disk and the hotplug volume")

		By("Verifying BackupTracker has a checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		firstCheckpoint := tracker.Status.LatestCheckpoint
		Expect(firstCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after first backup")

		By("Writing data to boot disk")
		Expect(console.LoginToAlpine(vmi)).To(Succeed(), "Should be able to login to Alpine VM")
		err = console.RunCommand(vmi, fmt.Sprintf("dd if=/dev/urandom of=/root/testfile bs=1M count=%d && sync", testDataSizeMB), 2*time.Minute)
		Expect(err).ToNot(HaveOccurred())

		By("Removing the hotplug volume from VM")
		vm = libstorage.RemoveHotplugDiskAndVolume(virtClient, vm, hotplugVolumeName)
		libstorage.WaitForHotplugToComplete(virtClient, vm, hotplugVolumeName, hotplugDv.Name, false)

		By("Restarting the VM")
		oldVMIUID := vmi.UID
		err = virtClient.VirtualMachine(vm.Namespace).Restart(context.Background(), vm.Name, &v1.RestartOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMI(vmi), 240*time.Second, time.Second).Should(matcher.BeRestarted(oldVMIUID))
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		By("Verifying BackupTracker still has the checkpoint after VM restart")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil(),
			"Checkpoint should not change after VM restart")
		Expect(tracker.Status.LatestCheckpoint.Name).To(Equal(firstCheckpoint.Name),
			"Checkpoint name should be the same after restart")

		By("Creating incremental backup after VM restart")
		incrementalBackupPVC := libstorage.CreateFSPVC("incremental-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())
		incrementalBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, incrementalBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(incrementalBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Incremental)),
			"Backup after VM restart should be Incremental (checkpoint was redefined with remaining disk)")
		Expect(incrementalBackup.Status.CheckpointName).ToNot(BeNil())
		Expect(incrementalBackup.Status.IncludedVolumes).To(HaveLen(1),
			"Should have one included volume")

		By("Verifying BackupTracker was updated with new checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil())
		Expect(tracker.Status.LatestCheckpoint.Name).To(Equal(*incrementalBackup.Status.CheckpointName))
		Expect(tracker.Status.LatestCheckpoint.Name).ToNot(Equal(firstCheckpoint.Name),
			"Second checkpoint should have a different name")
	})

	It("Pull mode incremental backup serves a disk that lost its bitmap", func() {
		const (
			testDataSizeMB    = 50
			bootDiskName      = "disk0"
			hotplugVolumeName = "hotplug-volume"
			hotplugDiskSize   = "256Mi"
		)

		bootDv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(libdv.StorageWithVolumeSize(cd.AlpineVolumeSize)),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(bootDv,
			libvmi.WithLabels(backup.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
			withCloudInitNoCloudDummy(),
		)

		By(fmt.Sprintf("Creating VM %s", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		By("Hotplugging a second volume")
		hotplugDv := libdv.NewDataVolume(
			libdv.WithBlankImageSource(),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(libdv.StorageWithVolumeSize(hotplugDiskSize)),
		)
		hotplugDv, err = virtClient.CdiClient().CdiV1beta1().DataVolumes(hotplugDv.Namespace).Create(context.Background(), hotplugDv, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		vm = libstorage.AddHotplugDiskAndVolume(virtClient, vm, hotplugVolumeName, hotplugDv.Name)
		libstorage.WaitForHotplugToComplete(virtClient, vm, hotplugVolumeName, hotplugDv.Name, true)

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Creating Secret with custom token for pull mode backup")
		tokenValue := "backup-token-" + rand.String(5)
		tokenSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "backup-secret-" + rand.String(5),
				Namespace: vm.Namespace,
			},
			StringData: map[string]string{
				"token": tokenValue,
			},
		}
		_, err = virtClient.CoreV1().Secrets(vm.Namespace).Create(context.Background(), tokenSecret, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		totalSize := resource.MustParse(cd.AlpineVolumeSize)
		hotplugSize := resource.MustParse(hotplugDiskSize)
		totalSize.Add(hotplugSize)
		scratchPVC := libstorage.CreateFSPVC("scratch-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(totalSize.String()), libstorage.WithStorageProfile())

		By("Creating Full Pull Mode Backup covering both disks")
		fullBackup := newBackupWithTracker(backupName(vm.Name), vm.Namespace, scratchPVC.Name, tracker.Name)
		fullBackup.Spec.Mode = pointer.P(backupv1.PullMode)
		fullBackup.Spec.TokenSecretRef = tokenSecret.Name
		fullBackup, err = virtClient.VirtualMachineBackup(fullBackup.Namespace).Create(context.Background(), fullBackup, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		fullBackup = waitBackupExportReady(virtClient, fullBackup.Namespace, fullBackup.Name)

		By("Deleting the Full Backup to finalize the libvirt job and persist the checkpoint")
		deleteVMBackup(virtClient, vm.Namespace, fullBackup.Name)
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil(), "Tracker should have a checkpoint after the full backup")

		By(fmt.Sprintf("Writing %dMB to the boot disk so it has a delta to report", testDataSizeMB))
		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(console.LoginToAlpine(vmi)).To(Succeed(), "Should be able to login to Alpine VM")
		err = console.RunCommand(vmi, fmt.Sprintf("dd if=/dev/urandom of=/root/testfile bs=1M count=%d && sync", testDataSizeMB), 2*time.Minute)
		Expect(err).ToNot(HaveOccurred())

		By("Replugging the second volume so its overlay, and the checkpoint bitmap on it, are recreated")
		vm = libstorage.RemoveHotplugDiskAndVolume(virtClient, vm, hotplugVolumeName)
		libstorage.WaitForHotplugToComplete(virtClient, vm, hotplugVolumeName, hotplugDv.Name, false)
		vm = libstorage.AddHotplugDiskAndVolume(virtClient, vm, hotplugVolumeName, hotplugDv.Name)
		libstorage.WaitForHotplugToComplete(virtClient, vm, hotplugVolumeName, hotplugDv.Name, true)

		By("Creating Incremental Pull Mode Backup")
		incBackup := newBackupWithTracker(backupName(vm.Name), vm.Namespace, scratchPVC.Name, tracker.Name)
		incBackup.Spec.Mode = pointer.P(backupv1.PullMode)
		incBackup.Spec.TokenSecretRef = tokenSecret.Name
		incBackup, err = virtClient.VirtualMachineBackup(incBackup.Namespace).Create(context.Background(), incBackup, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		incBackup = waitBackupExportReady(virtClient, incBackup.Namespace, incBackup.Name)

		By("Verifying only the replugged disk fell back to full")
		Expect(incBackup.Status.IncludedVolumes).To(ConsistOf(
			And(HaveField("VolumeName", bootDiskName), HaveField("Type", backupv1.Incremental)),
			And(HaveField("VolumeName", hotplugVolumeName), HaveField("Type", backupv1.Full)),
		))

		By("Verifying both disks serve their map endpoint")
		verifyPullEndpointsWithDataCheck(virtClient, incBackup, backupv1.Incremental, tokenValue, bootDiskName, 0, 512, "")
		verifyPullEndpointsWithDataCheck(virtClient, incBackup, backupv1.Full, tokenValue, hotplugVolumeName, 0, 512, "")
	})

	It("Should handle backup failure due to insufficient target PVC size", func() {
		dv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
			),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(dv,
			libvmi.WithLabels(cbt.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
		)

		By(fmt.Sprintf("Creating VM %s", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		smallFSDv := libdv.NewDataVolume(
			libdv.WithNamespace(vm.Namespace),
			libdv.WithForceBindAnnotation(),
			libdv.WithBlankImageSource(),
			libdv.WithStorage(
				libdv.StorageWithFilesystemVolumeMode(),
				libdv.StorageWithAccessMode(corev1.ReadWriteOnce),
				libdv.StorageWithVolumeSize(cd.BlankVolumeSize),
				libdv.StorageWithStorageClass(libstorage.Config.StorageClassCSI),
			),
		)
		smallFSDv, err := virtClient.CdiClient().CdiV1beta1().DataVolumes(smallFSDv.Namespace).Create(context.Background(), smallFSDv, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		libstorage.EventuallyDV(smallFSDv, 180, matcher.HaveSucceeded())
		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Creating full backup and wait for it to fail")
		backup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), tracker.Namespace, smallFSDv.Name, tracker.Name, waitBackupFailed)
		Expect(backup).ToNot(BeNil())
		Expect(backup.Status).To(Not(BeNil()))
		cond := meta.FindStatusCondition(backup.Status.Conditions, string(backupv1.ConditionFailed))
		Expect(cond.Message).To(ContainSubstring("No space left on device"))

		By("Verifying BackupTracker was not updated with a checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status).To(BeNil())
	})

	Context("Velero backup hooks injection", Serial, func() {
		It("should dynamically sync hooks annotations based on KubeVirt CR annotation", func() {
			vmi := libvmifact.NewAlpineWithTestTooling(
				libvmi.WithNamespace(testsuite.GetTestNamespace(nil)))

			By("Creating VMI without skip-backup-hooks annotation")
			vmi, err = virtClient.VirtualMachineInstance(vmi.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(matcher.ThisVMI(vmi), 300*time.Second, 1*time.Second).Should(matcher.BeInPhase(v1.Running))

			By("Verifying launcher pod has Velero backup hooks annotations")
			pod := getPodByVMI(vmi)
			Expect(pod.Annotations).To(HaveKey(velero.PreBackupHookContainerAnnotation))

			kv := libkubevirt.GetCurrentKv(virtClient)
			originalKvAnnotations := kv.Annotations
			if originalKvAnnotations == nil {
				originalKvAnnotations = make(map[string]string)
			}
			_, hadSkipAnnotation := originalKvAnnotations[velero.SkipHooksAnnotation]

			By("Adding skip-backup-hooks annotation to KubeVirt CR")
			patchData := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:"true"}}}`, velero.SkipHooksAnnotation)
			kv, err = virtClient.KubeVirt(kv.Namespace).Patch(context.Background(), kv.Name, types.MergePatchType, patchData, metav1.PatchOptions{})
			Expect(err).ToNot(HaveOccurred())

			By("Verifying launcher pod Velero annotations are removed")
			Eventually(func() bool {
				pod = getPodByVMI(vmi)
				_, hasPreHook := pod.Annotations[velero.PreBackupHookContainerAnnotation]
				_, hasPostHook := pod.Annotations[velero.PostBackupHookContainerAnnotation]
				return !hasPreHook && !hasPostHook
			}, 60*time.Second, 1*time.Second).Should(BeTrue(), "Velero hook annotations should be removed from launcher pod when KubeVirt CR annotation is set")

			By("Restoring KubeVirt CR annotations to original state")
			if hadSkipAnnotation {
				patchData = fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, velero.SkipHooksAnnotation, originalKvAnnotations[velero.SkipHooksAnnotation])
			} else {
				patchData = fmt.Appendf(nil, `{"metadata":{"annotations":{%q:null}}}`, velero.SkipHooksAnnotation)
			}
			kv, err = virtClient.KubeVirt(kv.Namespace).Patch(context.Background(), kv.Name, types.MergePatchType, patchData, metav1.PatchOptions{})
			Expect(err).ToNot(HaveOccurred())

			By("Verifying launcher pod Velero annotations are added back")
			Eventually(func() bool {
				pod = getPodByVMI(vmi)
				return pod.Annotations[velero.PreBackupHookContainerAnnotation] == "compute" &&
					pod.Annotations[velero.PostBackupHookContainerAnnotation] == "compute"
			}, 60*time.Second, 1*time.Second).Should(BeTrue())
		})

		It("VMI annotation should take precedence over KubeVirt CR annotation", func() {
			By("Getting KubeVirt CR and setting skip annotation to true")
			kv := libkubevirt.GetCurrentKv(virtClient)
			originalKvAnnotations := kv.Annotations
			if originalKvAnnotations == nil {
				originalKvAnnotations = make(map[string]string)
			}
			_, hadSkipAnnotation := originalKvAnnotations[velero.SkipHooksAnnotation]

			patchData := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:"true"}}}`, velero.SkipHooksAnnotation)
			kv, err = virtClient.KubeVirt(kv.Namespace).Patch(context.Background(), kv.Name, types.MergePatchType, patchData, metav1.PatchOptions{})
			Expect(err).ToNot(HaveOccurred())

			By("Creating VMI with skip-backup-hooks=false annotation (opposite of KubeVirt CR)")
			vmi := libvmifact.NewAlpineWithTestTooling(
				libvmi.WithNamespace(testsuite.GetTestNamespace(nil)),
				libvmi.WithAnnotation(velero.SkipHooksAnnotation, "false"))

			vmi, err = virtClient.VirtualMachineInstance(vmi.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(matcher.ThisVMI(vmi), 300*time.Second, 1*time.Second).Should(matcher.BeInPhase(v1.Running))

			By("Verifying launcher pod has Velero annotations (VMI annotation takes precedence)")
			pod := getPodByVMI(vmi)
			Expect(pod.Annotations).To(HaveKey(velero.PreBackupHookContainerAnnotation), "VMI annotation should override KubeVirt CR annotation")
			Expect(pod.Annotations).To(HaveKey(velero.PostBackupHookContainerAnnotation))
			Expect(pod.Annotations[velero.PreBackupHookContainerAnnotation]).To(Equal("compute"))

			By("Restoring KubeVirt CR annotations to original state")
			if hadSkipAnnotation {
				patchData = fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, velero.SkipHooksAnnotation, originalKvAnnotations[velero.SkipHooksAnnotation])
			} else {
				patchData = fmt.Appendf(nil, `{"metadata":{"annotations":{%q:null}}}`, velero.SkipHooksAnnotation)
			}
			_, err = virtClient.KubeVirt(kv.Namespace).Patch(context.Background(), kv.Name, types.MergePatchType, patchData, metav1.PatchOptions{})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	It("Full and Incremental pull mode Backup with endpoint verification", func() {
		const testDataSizeMB = 50

		dv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
			),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(dv,
			libvmi.WithLabels(backup.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
			withCloudInitNoCloudDummy(),
		)

		By(fmt.Sprintf("Creating VM %s", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Creating Secret with custom token for pull mode backup")
		tokenValue := "backup-token-" + rand.String(5)
		tokenSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "backup-secret-" + rand.String(5),
				Namespace: vm.Namespace,
			},
			StringData: map[string]string{
				"token": tokenValue,
			},
		}
		_, err = virtClient.CoreV1().Secrets(vm.Namespace).Create(context.Background(), tokenSecret, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Creating scratch PVC for the Full Pull Mode Backup")
		scratchPVC := libstorage.CreateFSPVC("scratch-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Creating Full Pull Mode Backup")
		fullBackup := newBackupWithTracker(backupName(vm.Name), vm.Namespace, scratchPVC.Name, tracker.Name)
		fullBackup.Spec.Mode = pointer.P(backupv1.PullMode)
		fullBackup.Spec.TokenSecretRef = tokenSecret.Name

		fullBackup, err = virtClient.VirtualMachineBackup(fullBackup.Namespace).Create(context.Background(), fullBackup, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		fullBackup = waitBackupExportReady(virtClient, fullBackup.Namespace, fullBackup.Name)
		verifyPullEndpoints(virtClient, fullBackup, backupv1.Full, tokenValue)
		verifyExportPodAffinity(virtClient, fullBackup, vm)

		By("Deleting the Full Backup to finalize the libvirt job and persist the checkpoint")
		deleteVMBackup(virtClient, vm.Namespace, fullBackup.Name)

		By("Verifying BackupTracker was updated with first checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after first backup deletion")

		By(fmt.Sprintf("Writing %dMB of data to VM disk before incremental backup", testDataSizeMB))
		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(console.LoginToAlpine(vmi)).To(Succeed(), "Should be able to login to Alpine VM")
		err = console.RunCommand(vmi, fmt.Sprintf("dd if=/dev/urandom of=/root/testfile bs=1M count=%d && sync", testDataSizeMB), 2*time.Minute)
		Expect(err).ToNot(HaveOccurred())

		By("Creating Incremental Pull Mode Backup")
		incBackup := newBackupWithTracker(backupName(vm.Name), vm.Namespace, scratchPVC.Name, tracker.Name)
		incBackup.Spec.Mode = pointer.P(backupv1.PullMode)
		incBackup.Spec.TokenSecretRef = tokenSecret.Name

		incBackup, err = virtClient.VirtualMachineBackup(incBackup.Namespace).Create(context.Background(), incBackup, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		incBackup = waitBackupExportReady(virtClient, incBackup.Namespace, incBackup.Name)
		verifyPullEndpoints(virtClient, incBackup, backupv1.Incremental, tokenValue)
		verifyExportPodAffinity(virtClient, incBackup, vm)
	})

	It("Pull mode backup data integrity and export immutability", decorators.RequiresBlockStorage, func() {
		const (
			secondaryDiskSize = "256Mi"
			testOffset        = 1048576
			testLength        = 512
			patternA          = "PATTERN_A_DATA_INTEGRITY_TEST"
			patternB          = "PATTERN_B_OVERWRITE_TEST_DATA"
		)

		By("Creating boot disk and secondary blank block DataVolume")
		bootDv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(libdv.StorageWithVolumeSize(cd.AlpineVolumeSize)),
		)

		blankDv := libdv.NewDataVolume(
			libdv.WithBlankImageSource(),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(secondaryDiskSize),
				libdv.StorageWithBlockVolumeMode(),
			),
		)

		vm = libstorage.RenderVMWithDataVolumeTemplate(bootDv,
			libvmi.WithLabels(backup.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
			withCloudInitNoCloudDummy(),
		)
		libstorage.AddDataVolumeTemplate(vm, blankDv)
		libstorage.AddDataVolume(vm, "disk1", blankDv)

		By(fmt.Sprintf("Creating VM %s", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		By("Writing Pattern A to the secondary block device")
		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(console.LoginToAlpine(vmi)).To(Succeed(), "Should be able to login to Alpine VM")

		writeCmdA := fmt.Sprintf("printf '%%0512s' '%s' | dd of=/dev/vdc bs=1 count=%d seek=%d && sync", patternA, testLength, testOffset)
		err = console.RunCommand(vmi, writeCmdA, 2*time.Minute)
		Expect(err).ToNot(HaveOccurred())

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Creating Secret with custom token for pull mode backup")
		tokenValue := "backup-token-" + rand.String(5)
		tokenSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "backup-secret-" + rand.String(5),
				Namespace: vm.Namespace,
			},
			StringData: map[string]string{
				"token": tokenValue,
			},
		}
		_, err = virtClient.CoreV1().Secrets(vm.Namespace).Create(context.Background(), tokenSecret, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Calculating combined disk size for Scratch PVC")
		totalSize := resource.MustParse(cd.AlpineVolumeSize)
		blankSize := resource.MustParse(secondaryDiskSize)
		totalSize.Add(blankSize)
		scratchPVCSize := getTargetPVCSizeWithOverhead(totalSize.String())

		By("Creating a Full Pull Mode Backup")
		scratchPVC := libstorage.CreateFSPVC("scratch-pvc", testsuite.GetTestNamespace(vm), scratchPVCSize, libstorage.WithStorageProfile())
		fullBackup := newBackupWithTracker(backupName(vm.Name), vm.Namespace, scratchPVC.Name, tracker.Name)
		fullBackup.Spec.Mode = pointer.P(backupv1.PullMode)
		fullBackup.Spec.TokenSecretRef = tokenSecret.Name

		fullBackup, err = virtClient.VirtualMachineBackup(fullBackup.Namespace).Create(context.Background(), fullBackup, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		fullBackup = waitBackupExportReady(virtClient, fullBackup.Namespace, fullBackup.Name)
		Expect(fullBackup.Status.IncludedVolumes).To(HaveLen(2), "Should include both boot and secondary disks")

		By("Reading from data endpoint and verifying Pattern A")
		verifyPullEndpointsWithDataCheck(virtClient, fullBackup, backupv1.Full, tokenValue, "disk1", testOffset, testLength, patternA)

		By("Writing Pattern B to the exact same offset in the live VM")
		writeCmdB := fmt.Sprintf("printf '%%0512s' '%s' | dd of=/dev/vdc bs=1 count=%d seek=%d && sync", patternB, testLength, testOffset)
		err = console.RunCommand(vmi, writeCmdB, 2*time.Minute)
		Expect(err).ToNot(HaveOccurred())

		By("Reading from data endpoint again to ensure export immutability")
		verifyPullEndpointsWithDataCheck(virtClient, fullBackup, backupv1.Full, tokenValue, "disk1", testOffset, testLength, patternA)

		By("Deleting the Full Backup to finalize the libvirt job and persist the checkpoint")
		deleteVMBackup(virtClient, vm.Namespace, fullBackup.Name)

		By("Verifying BackupTracker was updated with first checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after first backup deletion")

		By("Creating Incremental Pull Mode Backup")
		incBackup := newBackupWithTracker(backupName(vm.Name), vm.Namespace, scratchPVC.Name, tracker.Name)
		incBackup.Spec.Mode = pointer.P(backupv1.PullMode)
		incBackup.Spec.TokenSecretRef = tokenSecret.Name

		incBackup, err = virtClient.VirtualMachineBackup(incBackup.Namespace).Create(context.Background(), incBackup, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		incBackup = waitBackupExportReady(virtClient, incBackup.Namespace, incBackup.Name)

		By("Verify Pattern B is present in the new export")
		verifyPullEndpointsWithDataCheck(virtClient, incBackup, backupv1.Incremental, tokenValue, "disk1", testOffset, testLength, patternB)
	})

	It("Pull mode should honor TTL duration and finalize backup upon expiration", func() {
		dv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
			),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(dv,
			libvmi.WithLabels(backup.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
		)

		By(fmt.Sprintf("Creating VM %s", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		By("Creating Secret with custom token for pull mode backup")
		tokenValue := "backup-token-" + rand.String(5)
		tokenSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "backup-secret-" + rand.String(5),
				Namespace: vm.Namespace,
			},
			StringData: map[string]string{
				"token": tokenValue,
			},
		}
		_, err = virtClient.CoreV1().Secrets(vm.Namespace).Create(context.Background(), tokenSecret, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Creating scratch PVC for the Pull Mode Backup")
		scratchPVC := libstorage.CreateFSPVC("scratch-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Creating Pull Mode Backup with a short TTL")
		backup := newBackupWithSource(backupName(vm.Name), vm.Name, vm.Namespace, scratchPVC.Name)
		backup.Spec.Mode = pointer.P(backupv1.PullMode)
		backup.Spec.TokenSecretRef = tokenSecret.Name

		ttlDuration := 15 * time.Second
		backup.Spec.TTLDuration = &metav1.Duration{Duration: ttlDuration}

		backup, err = virtClient.VirtualMachineBackup(backup.Namespace).Create(context.Background(), backup, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		By(fmt.Sprintf("Waiting %s for the TTL to expire and VMExport to be cleaned up", ttlDuration))
		Eventually(func() error {
			_, err := virtClient.VirtualMachineExport(backup.Namespace).Get(context.Background(), backup.Name, metav1.GetOptions{})
			return err
		}, ttlDuration+(2*time.Minute), 2*time.Second).Should(MatchError(errors.IsNotFound, "k8serrors.IsNotFound"),
			"The VM export should have been cleaned up according to TTL by now")

		events.ExpectEvent(backup, corev1.EventTypeNormal, "VirtualMachineBackupAborting")

		By("Verifying the backup is cancelled and marked as failed")
		waitBackupFailed(virtClient, backup.Namespace, backup.Name)
	})

	It("Pull Mode Backup should recreate VMExport and maintain endpoint access if VMExport was deleted during backup", func() {
		dv := libdv.NewDataVolume(
			libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
			libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
			libdv.WithStorage(
				libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
			),
		)
		vm = libstorage.RenderVMWithDataVolumeTemplate(dv,
			libvmi.WithLabels(backup.CBTLabel),
			libvmi.WithRunStrategy(v1.RunStrategyAlways),
		)

		By(fmt.Sprintf("Creating VM %s", vm.Name))
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		By("Creating Secret with custom token for pull mode backup")
		tokenValue := "backup-token-" + rand.String(5)
		tokenSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "backup-secret-" + rand.String(5),
				Namespace: vm.Namespace,
			},
			StringData: map[string]string{
				"token": tokenValue,
			},
		}
		_, err = virtClient.CoreV1().Secrets(vm.Namespace).Create(context.Background(), tokenSecret, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Creating scratch PVC for the Pull Mode Backup")
		scratchPVC := libstorage.CreateFSPVC("scratch-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Creating Pull Mode Backup")
		backup := newBackupWithSource(backupName(vm.Name), vm.Name, vm.Namespace, scratchPVC.Name)
		backup.Spec.Mode = pointer.P(backupv1.PullMode)
		backup.Spec.TokenSecretRef = tokenSecret.Name

		backup, err = virtClient.VirtualMachineBackup(backup.Namespace).Create(context.Background(), backup, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Waiting for the export to become ready initially")
		backup = waitBackupExportReady(virtClient, backup.Namespace, backup.Name)
		Expect(backup).ToNot(BeNil())

		By("Verifying endpoints are accessible before disruption")
		verifyPullEndpoints(virtClient, backup, backupv1.Full, tokenValue)

		By("Getting the UID of the current VMExport")
		oldExport, err := virtClient.VirtualMachineExport(backup.Namespace).Get(context.Background(), backup.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		oldUID := oldExport.UID

		By("Manually deleting the underlying VMExport to simulate a mid-backup disruption")
		err = virtClient.VirtualMachineExport(backup.Namespace).Delete(context.Background(), backup.Name, metav1.DeleteOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Waiting for the controller to detect the deletion and recreate the VMExport with a new UID")
		Eventually(func() types.UID {
			export, err := virtClient.VirtualMachineExport(backup.Namespace).Get(context.Background(), backup.Name, metav1.GetOptions{})
			if err != nil {
				return ""
			}
			return export.UID
		}, 30*time.Second, 1*time.Second).Should(And(
			Not(BeEmpty()),
			Not(Equal(oldUID)),
		), "The controller should have created a new VMExport instance")

		By("Waiting for the new VMExport to become ready")
		waitBackupExportReady(virtClient, backup.Namespace, backup.Name)

		By("Verifying endpoints are accessible again after recreation")
		verifyPullEndpoints(virtClient, backup, backupv1.Full, tokenValue)
	})

	Context("with a root virt-launcher", Serial, func() {
		var clusterIsRoot bool

		BeforeEach(func() {
			clusterIsRoot = checks.HasFeature(featuregate.Root)
			if !clusterIsRoot {
				kvconfig.EnableFeatureGate(featuregate.Root)
			}
		})

		AfterEach(func() {
			if !clusterIsRoot {
				kvconfig.DisableFeatureGate(featuregate.Root)
			}
		})

		It("should serve a pull mode backup", func() {
			dv := libdv.NewDataVolume(
				libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
				libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
				libdv.WithStorage(
					libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
				),
			)
			vm = libstorage.RenderVMWithDataVolumeTemplate(dv,
				libvmi.WithLabels(backup.CBTLabel),
				libvmi.WithRunStrategy(v1.RunStrategyAlways),
			)

			By(fmt.Sprintf("Creating VM %s", vm.Name))
			vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
			libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

			vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(vmi.Status.RuntimeUser).To(BeZero(), "The VM should run in a root virt-launcher")

			By("Creating Secret with custom token for pull mode backup")
			tokenValue := "backup-token-" + rand.String(5)
			tokenSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "backup-secret-" + rand.String(5),
					Namespace: vm.Namespace,
				},
				StringData: map[string]string{
					"token": tokenValue,
				},
			}
			_, err = virtClient.CoreV1().Secrets(vm.Namespace).Create(context.Background(), tokenSecret, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			By("Creating scratch PVC for the Pull Mode Backup")
			scratchPVC := libstorage.CreateFSPVC("scratch-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

			By("Creating Pull Mode Backup")
			pullBackup := newBackupWithSource(backupName(vm.Name), vm.Name, vm.Namespace, scratchPVC.Name)
			pullBackup.Spec.Mode = pointer.P(backupv1.PullMode)
			pullBackup.Spec.TokenSecretRef = tokenSecret.Name

			pullBackup, err = virtClient.VirtualMachineBackup(pullBackup.Namespace).Create(context.Background(), pullBackup, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			pullBackup = waitBackupExportReady(virtClient, pullBackup.Namespace, pullBackup.Name)
			verifyPullEndpoints(virtClient, pullBackup, backupv1.Full, tokenValue)
		})
	})
}))

func getPodByVMI(vmi *v1.VirtualMachineInstance) *corev1.Pod {
	pod, err := libpod.GetPodByVirtualMachineInstance(vmi, vmi.Namespace)
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	ExpectWithOffset(1, pod).ToNot(BeNil())
	return pod
}

var _ = Describe("Backup with migration", func() {
	var (
		err        error
		virtClient kubecli.KubevirtClient
		vm         *v1.VirtualMachine
	)

	BeforeEach(func() {
		virtClient = kubevirt.Client()
	})

	DescribeTable("should preserve checkpoints and perform incremental backup after live migration",
		func(backendStorageAccessMode corev1.PersistentVolumeAccessMode) {
			const (
				testDataSizeMB    = 50
				testDataSizeBytes = testDataSizeMB * 1024 * 1024
			)

			var sc string
			var foundSC bool
			var volumeMode corev1.PersistentVolumeMode

			// Select storage class based on desired backend storage access mode
			if backendStorageAccessMode == corev1.ReadWriteMany {
				sc, foundSC = libstorage.GetRWXFileSystemStorageClass()
				if !foundSC {
					Fail("RWXFilesystem storage class not found")
				}
				volumeMode = corev1.PersistentVolumeFilesystem
			} else {
				sc, foundSC = libstorage.GetRWXBlockStorageClass()
				if !foundSC {
					Fail("RWXBlock storage class not found")
				}
				volumeMode = corev1.PersistentVolumeBlock
			}

			By("Creating VM with CBT label")
			dv := libdv.NewDataVolume(
				libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskFedoraTestTooling)),
				libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
				libdv.WithStorage(
					libdv.StorageWithStorageClass(sc),
					libdv.StorageWithVolumeMode(volumeMode),
					libdv.StorageWithReadWriteManyAccessMode(),
					libdv.StorageWithVolumeSize(cd.FedoraVolumeSize),
				),
			)

			vm = libvmi.NewVirtualMachine(
				libstorage.RenderVMIWithDataVolume(dv.Name, dv.Namespace, libvmi.WithMemoryRequest(libvmifact.FedoraMemory)),
				libvmi.WithDataVolumeTemplate(dv),
				libvmi.WithLabels(cbt.CBTLabel),
				libvmi.WithRunStrategy(v1.RunStrategyAlways),
			)

			vm, err = virtClient.VirtualMachine(testsuite.GetTestNamespace(vm)).Create(context.Background(), vm, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
			vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(console.LoginToFedora(vmi)).To(Succeed(), "Should be able to login to Fedora VM")

			By("Ensuring backend storage has expected access mode")
			pvcs, err := virtClient.CoreV1().PersistentVolumeClaims(vm.Namespace).List(context.Background(), metav1.ListOptions{
				LabelSelector: backendstorage.PVCPrefix + "=" + vm.Name,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(pvcs.Items).To(HaveLen(1))
			Expect(pvcs.Items[0].Status.AccessModes).To(HaveLen(1))
			Expect(pvcs.Items[0].Status.AccessModes[0]).To(Equal(backendStorageAccessMode),
				"Expected backend storage access mode to be %s", backendStorageAccessMode)

			By("Verifying CBT is enabled")
			libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

			fullBackupPVC := libstorage.CreateFSPVC("full-backup-pvc-"+rand.String(5), testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.FedoraVolumeSize), libstorage.WithStorageProfile())
			incrementalBackupPVC := libstorage.CreateFSPVC("incr-backup-pvc-"+rand.String(5), testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.FedoraVolumeSize), libstorage.WithStorageProfile())

			By("Creating BackupTracker")
			tracker := createBackupTracker(virtClient, vm)

			By("Creating first full backup with tracker reference")
			fullBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, fullBackupPVC.Name, tracker.Name, waitBackupSucceeded)
			Expect(fullBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)), "First backup should be Full")
			Expect(fullBackup.Status.CheckpointName).ToNot(BeNil())

			By("Verifying BackupTracker was updated with first checkpoint")
			tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			firstCheckpoint := tracker.Status.LatestCheckpoint
			Expect(firstCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after first backup")
			Expect(firstCheckpoint.Name).To(Equal(*fullBackup.Status.CheckpointName), "First checkpoint should match backup checkpoint")

			By(fmt.Sprintf("Writing %dMB of data to VM disk before migration", testDataSizeMB))
			err = console.RunCommand(vmi, fmt.Sprintf("dd if=/dev/urandom of=/root/testfile bs=1M count=%d && sync", testDataSizeMB), 2*time.Minute)
			Expect(err).ToNot(HaveOccurred())

			By("Performing live migration")
			migration := libmigration.New(vmi.Name, vmi.Namespace)
			migration = libmigration.RunMigrationAndExpectToCompleteWithDefaultTimeout(virtClient, migration)
			vmi = libmigration.ConfirmVMIPostMigration(virtClient, vmi, migration)

			By("Waiting for CBT to return to Enabled state")
			libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

			By("Verifying BackupTracker still has the checkpoint after migration")
			tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil(), "Tracker should still have checkpoint after migration")
			Expect(tracker.Status.LatestCheckpoint.Name).To(Equal(firstCheckpoint.Name), "Checkpoint should be the same after migration")

			By("Creating second backup after migration - this should be incremental")
			incrementalBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, incrementalBackupPVC.Name, tracker.Name, waitBackupSucceeded)
			Expect(incrementalBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Incremental)),
				"Backup after migration should be Incremental (checkpoint was redefined)")
			Expect(incrementalBackup.Status.CheckpointName).ToNot(BeNil())
			Expect(incrementalBackup.Status.IncludedVolumes).To(HaveLen(1), "Should have one included disk")

			By("Verifying BackupTracker was updated with new checkpoint")
			tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after second backup")
			Expect(tracker.Status.LatestCheckpoint.Name).To(Equal(*incrementalBackup.Status.CheckpointName), "Second checkpoint should match backup checkpoint")
			Expect(tracker.Status.LatestCheckpoint.Name).ToNot(Equal(firstCheckpoint.Name), "Second checkpoint should have a different name")

			By("Verifying incremental backup size matches the amount of data written (not full disk size)")
			verifyBackupTargetPVCOutput(virtClient, incrementalBackupPVC, vm.Name, 1, []int64{testDataSizeBytes})
		},
		Entry("[sig-compute-migrations] RWX backend storage", decorators.SigComputeMigrations, decorators.RequiresTwoSchedulableNodes, decorators.RequiresRWXFsVMStateStorageClass, decorators.NoFlakeCheck,
			corev1.ReadWriteMany),
		Entry("[sig-storage] RWO backend storage", decorators.SigStorage, decorators.RequiresTwoSchedulableNodes, decorators.RequiresRWOFsVMStateStorageClass, decorators.RequiresRWXBlock,
			corev1.ReadWriteOnce),
	)

	It("[sig-storage] should live migrate after an unclean shutdown left a checkpoint bitmap inconsistent",
		decorators.SigStorage, decorators.RequiresTwoSchedulableNodes, decorators.RequiresRWOFsVMStateStorageClass, decorators.RequiresRWXBlock, func() {
			sc, foundSC := libstorage.GetRWXBlockStorageClass()
			if !foundSC {
				Fail("RWXBlock storage class not found")
			}

			dv := libdv.NewDataVolume(
				libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
				libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
				libdv.WithStorage(
					libdv.StorageWithStorageClass(sc),
					libdv.StorageWithVolumeMode(corev1.PersistentVolumeBlock),
					libdv.StorageWithReadWriteManyAccessMode(),
					libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
				),
			)
			vm = libstorage.RenderVMWithDataVolumeTemplate(dv,
				libvmi.WithLabels(cbt.CBTLabel),
				libvmi.WithRunStrategy(v1.RunStrategyAlways),
				withCloudInitNoCloudDummy(),
			)

			By("Creating VM with CBT label")
			vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
			libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)
			vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())

			firstBackupPVC := libstorage.CreateFSPVC("first-backup-pvc-"+rand.String(5), testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())
			secondBackupPVC := libstorage.CreateFSPVC("second-backup-pvc-"+rand.String(5), testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

			By("Creating a backup, which adds a checkpoint bitmap")
			tracker := createBackupTracker(virtClient, vm)
			firstBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, firstBackupPVC.Name, tracker.Name, waitBackupSucceeded)
			Expect(firstBackup.Status.CheckpointName).ToNot(BeNil())

			By("Restarting the VM, which stores the bitmap in the overlay")
			err = virtClient.VirtualMachine(vm.Namespace).Restart(context.Background(), vm.Name, &v1.RestartOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(matcher.ThisVMI(vmi), 5*time.Minute, time.Second).Should(matcher.BeRestarted(vmi.UID))
			Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
			libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)
			vmi, err = virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())

			pod, err := libpod.GetPodByVirtualMachineInstance(vmi, vmi.Namespace)
			Expect(err).ToNot(HaveOccurred())
			overlayPath := cbt.GetQCOW2OverlayPath(vmi, &vmi.Spec.Volumes[0])
			overlayInfo, err := exec.ExecuteCommandOnPod(pod, "compute", []string{"qemu-img", "info", "-U", overlayPath})
			Expect(err).ToNot(HaveOccurred())
			Expect(overlayInfo).To(ContainSubstring(*firstBackup.Status.CheckpointName))

			By("Killing QEMU, which leaves the stored bitmap in use")
			_, err = exec.ExecuteCommandOnPod(pod, "compute", []string{"pkill", "-9", "qemu-kvm"})
			Expect(err).ToNot(HaveOccurred())
			Eventually(matcher.ThisVMI(vmi), 5*time.Minute, time.Second).Should(matcher.BeRestarted(vmi.UID))
			Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
			libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)
			vmi, err = virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())

			By("Creating a backup, which adds a usable bitmap")
			secondBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, secondBackupPVC.Name, tracker.Name, waitBackupSucceeded)
			Expect(secondBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)),
				"Backup should fall back to Full when the checkpoint bitmap was lost")

			By("Performing live migration")
			migration := libmigration.New(vmi.Name, vmi.Namespace)
			libmigration.RunMigrationAndExpectToCompleteWithDefaultTimeout(virtClient, migration)
		})
})

func backupName(vmName string) string {
	return "vmbackup-" + vmName + rand.String(5)
}

func trackerName(vmName string) string {
	return "vmbackuptracker-" + vmName + rand.String(5)
}

func createBackupTracker(virtClient kubecli.KubevirtClient, vm *v1.VirtualMachine) *backupv1.VirtualMachineBackupTracker {
	tracker := &backupv1.VirtualMachineBackupTracker{
		ObjectMeta: metav1.ObjectMeta{
			Name:      trackerName(vm.Name),
			Namespace: vm.Namespace,
		},
		Spec: backupv1.VirtualMachineBackupTrackerSpec{
			Source: corev1.TypedLocalObjectReference{
				APIGroup: pointer.P(core.GroupName),
				Kind:     "VirtualMachine",
				Name:     vm.Name,
			},
		},
	}

	tracker, err := virtClient.VirtualMachineBackupTracker(tracker.Namespace).Create(context.Background(), tracker, metav1.CreateOptions{})
	Expect(err).ToNot(HaveOccurred())
	return tracker
}

func NewBackup(backupName, namespace, pvcName string) *backupv1.VirtualMachineBackup {
	return &backupv1.VirtualMachineBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      backupName,
			Namespace: namespace,
		},
		Spec: backupv1.VirtualMachineBackupSpec{
			PvcName: &pvcName,
		},
	}
}

func newBackupWithSource(backupName, vmName, namespace, pvcName string) *backupv1.VirtualMachineBackup {
	vmBackup := NewBackup(backupName, namespace, pvcName)
	vmBackup.Spec.Source = corev1.TypedLocalObjectReference{
		APIGroup: pointer.P(core.GroupName),
		Kind:     "VirtualMachine",
		Name:     vmName,
	}
	return vmBackup
}

func newBackupWithTracker(backupName, namespace, pvcName, trackerName string) *backupv1.VirtualMachineBackup {
	vmBackup := NewBackup(backupName, namespace, pvcName)
	vmBackup.Spec.Source = corev1.TypedLocalObjectReference{
		APIGroup: pointer.P(backupapi.GroupName),
		Kind:     backupv1.VirtualMachineBackupTrackerGroupVersionKind.Kind,
		Name:     trackerName,
	}
	return vmBackup
}

type verifyBackupFunc func(virtClient kubecli.KubevirtClient, namespace string, backupName string) *backupv1.VirtualMachineBackup

func createAndVerifyFullVMBackup(virtClient kubecli.KubevirtClient, backupName, vmName, namespace, pvcName string, verifyBackup verifyBackupFunc) *backupv1.VirtualMachineBackup {
	vmbackup := newBackupWithSource(backupName, vmName, namespace, pvcName)

	_, err := virtClient.VirtualMachineBackup(vmbackup.Namespace).Create(context.Background(), vmbackup, metav1.CreateOptions{})
	Expect(err).ToNot(HaveOccurred())

	vmbackup = verifyBackup(virtClient, namespace, vmbackup.Name)
	Expect(vmbackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)))

	return vmbackup
}

func createAndVerifyBackupWithTracker(virtClient kubecli.KubevirtClient, backupName, namespace, pvcName, trackerName string, verifyBackup verifyBackupFunc) *backupv1.VirtualMachineBackup {
	vmbackup := newBackupWithTracker(backupName, namespace, pvcName, trackerName)

	vmbackup, err := virtClient.VirtualMachineBackup(vmbackup.Namespace).Create(context.Background(), vmbackup, metav1.CreateOptions{})
	Expect(err).ToNot(HaveOccurred())

	return verifyBackup(virtClient, namespace, vmbackup.Name)
}

func deleteVMBackup(virtClient kubecli.KubevirtClient, namespace string, backupName string) {
	err := virtClient.VirtualMachineBackup(namespace).Delete(context.Background(), backupName, metav1.DeleteOptions{})
	Expect(err).ToNot(HaveOccurred())
	Eventually(func() error {
		_, err := virtClient.VirtualMachineBackup(namespace).Get(context.Background(), backupName, metav1.GetOptions{})
		return err
	}, 180*time.Second, 2*time.Second).Should(MatchError(errors.IsNotFound, "k8serrors.IsNotFound"))
}

func waitBackupSucceeded(virtClient kubecli.KubevirtClient, namespace string, backupName string) *backupv1.VirtualMachineBackup {
	var vmbackup *backupv1.VirtualMachineBackup

	By(fmt.Sprintf("Waiting for VirtualMachineBackup %s/%s to succeed", namespace, backupName))
	Eventually(func() *backupv1.VirtualMachineBackupStatus {
		var err error
		vmbackup, err = virtClient.VirtualMachineBackup(namespace).Get(context.Background(), backupName, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())

		return vmbackup.Status
	}, 180*time.Second, 2*time.Second).Should(And(
		Not(BeNil()),
		gstruct.PointTo(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
			"Conditions": ContainElements(
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Type":    Equal(string(backupv1.ConditionComplete)),
					"Status":  Equal(metav1.ConditionTrue),
					"Message": ContainSubstring("Successfully completed VirtualMachineBackup")}),
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Type":   Equal(string(backupv1.ConditionProgressing)),
					"Status": Equal(metav1.ConditionFalse)}),
			),
		})),
	))

	events.ExpectEvent(vmbackup, corev1.EventTypeNormal, "VirtualMachineBackupCompletedSuccessfully")

	condition := meta.FindStatusCondition(vmbackup.Status.Conditions, string(backupv1.ConditionQuiesced))
	Expect(condition).ToNot(BeNil(), "Quiesced condition should be set in successful backups")

	return vmbackup
}

func waitBackupFailed(virtClient kubecli.KubevirtClient, namespace string, backupName string) *backupv1.VirtualMachineBackup {
	var vmbackup *backupv1.VirtualMachineBackup

	By(fmt.Sprintf("Waiting for VirtualMachineBackup %s/%s to fail", namespace, backupName))
	Eventually(func() *backupv1.VirtualMachineBackupStatus {
		var err error
		vmbackup, err = virtClient.VirtualMachineBackup(namespace).Get(context.Background(), backupName, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())

		return vmbackup.Status
	}, 180*time.Second, 2*time.Second).Should(And(
		Not(BeNil()),
		gstruct.PointTo(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
			"Conditions": ContainElements(
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Type":    Equal(string(backupv1.ConditionFailed)),
					"Status":  Equal(metav1.ConditionTrue),
					"Message": ContainSubstring("Backup has failed")}),
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Type":   Equal(string(backupv1.ConditionProgressing)),
					"Status": Equal(metav1.ConditionFalse)}),
			),
		})),
	))

	events.ExpectEvent(vmbackup, corev1.EventTypeWarning, "VirtualMachineBackupFailed")
	return vmbackup
}

func waitBackupExportReady(virtClient kubecli.KubevirtClient, namespace string, backupName string) *backupv1.VirtualMachineBackup {
	var vmbackup *backupv1.VirtualMachineBackup

	By(fmt.Sprintf("Waiting for VirtualMachineBackup %s/%s to have its VMExport ready", namespace, backupName))
	Eventually(func() *backupv1.VirtualMachineBackupStatus {
		var err error
		vmbackup, err = virtClient.VirtualMachineBackup(namespace).Get(context.Background(), backupName, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())

		return vmbackup.Status
	}, 180*time.Second, 2*time.Second).Should(And(
		Not(BeNil()),
		gstruct.PointTo(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
			"Conditions": ContainElements(
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Type":   Equal(string(backupv1.ConditionProgressing)),
					"Status": Equal(metav1.ConditionTrue),
					"Reason": Equal(backupv1.ReasonExportReady),
				}),
			),
		})),
	))
	return vmbackup
}

func getTargetPVCSizeWithOverhead(originalSize string) string {
	originalQuantity := resource.MustParse(originalSize)
	smallerQuantity := originalQuantity.DeepCopy()
	smallerQuantity.Set(int64(float64(originalQuantity.Value()) * 1.2))
	return smallerQuantity.String()
}

func getDoubleTargetPVCSize(originalSize string) string {
	originalQuantity := resource.MustParse(originalSize)
	smallerQuantity := originalQuantity.DeepCopy()
	smallerQuantity.Set(int64(float64(originalQuantity.Value()) * 2.2))
	return smallerQuantity.String()
}

func createExecutorPod(targetPVC *corev1.PersistentVolumeClaim) *corev1.Pod {
	pod := libstorage.RenderPodWithPVC("verifier", []string{"/bin/bash", "-c", "touch /tmp/startup; while true; do echo hello; sleep 2; done"}, nil, targetPVC)
	pod.Spec.Containers[0].ReadinessProbe = &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"/bin/cat", "/tmp/startup"},
			},
		},
	}
	return runPodAndExpectPhase(pod, corev1.PodRunning)
}

func corruptBitmap(virtClient kubecli.KubevirtClient, namespace, pvcName, cbtOverlayPath string) {
	pvc, err := virtClient.CoreV1().PersistentVolumeClaims(namespace).Get(context.Background(), pvcName, metav1.GetOptions{})
	Expect(err).ToNot(HaveOccurred())

	executorPod := createExecutorPod(pvc)

	fullPath := filepath.Join(libstorage.DefaultPvcMountPath, cbtOverlayPath)

	By("Listing backend storage PVC contents before deletion")
	lsOutput, err := exec.ExecuteCommandOnPod(
		executorPod,
		executorPod.Spec.Containers[0].Name,
		[]string{"/bin/sh", "-c", fmt.Sprintf("find %s -type f -name '*.qcow2' 2>/dev/null || ls -laR %s", libstorage.DefaultPvcMountPath, libstorage.DefaultPvcMountPath)},
	)
	Expect(err).ToNot(HaveOccurred())
	fmt.Printf("Backend storage PVC contents before deletion:\n%s\n", lsOutput)

	By(fmt.Sprintf("Deleting the QCOW2 overlay file at %s to corrupt the checkpoint", fullPath))
	_, err = exec.ExecuteCommandOnPod(
		executorPod,
		executorPod.Spec.Containers[0].Name,
		[]string{"/bin/sh", "-c", fmt.Sprintf("rm -f %s", fullPath)},
	)
	Expect(err).ToNot(HaveOccurred(), "Should be able to delete the QCOW2 overlay file")

	By("Verifying overlay was deleted")
	lsOutput, err = exec.ExecuteCommandOnPod(
		executorPod,
		executorPod.Spec.Containers[0].Name,
		[]string{"/bin/sh", "-c", fmt.Sprintf("find %s -type f -name '*.qcow2' 2>/dev/null || echo 'No qcow2 files found'", libstorage.DefaultPvcMountPath)},
	)
	Expect(err).ToNot(HaveOccurred())
	fmt.Printf("Backend storage PVC contents after deletion:\n%s\n", lsOutput)
	Expect(lsOutput).ToNot(ContainSubstring(cbtOverlayPath), "QCOW2 overlay should have been deleted")

	By("Cleaning up executor pod")
	err = virtClient.CoreV1().Pods(executorPod.Namespace).Delete(context.Background(), executorPod.Name, metav1.DeleteOptions{})
	Expect(err).ToNot(HaveOccurred())
}

func verifyBackupTargetPVCOutput(virtClient kubecli.KubevirtClient, targetPVC *corev1.PersistentVolumeClaim, vmName string, numBackups int, expectedDiskSizes []int64) {
	By(fmt.Sprintf("Verifying backup target PVC output: expecting %d backup(s) with %d disk(s) each", numBackups, len(expectedDiskSizes)))
	executorPod := createExecutorPod(targetPVC)

	backupOutputPath := fmt.Sprintf("%s/%s", libstorage.DefaultPvcMountPath, vmName)

	lsOutput, err := exec.ExecuteCommandOnPod(
		executorPod,
		executorPod.Spec.Containers[0].Name,
		[]string{"/bin/sh", "-c", fmt.Sprintf("ls -1 %s", backupOutputPath)},
	)
	Expect(err).ToNot(HaveOccurred())

	lsOutput = strings.TrimSpace(lsOutput)
	lsOutputList := []string{}
	if lsOutput != "" {
		lsOutputList = strings.Split(lsOutput, "\n")
	}

	Expect(lsOutputList).To(HaveLen(numBackups), fmt.Sprintf("Should have exactly %d backup directory(ies)", numBackups))

	for backupIdx, backupDir := range lsOutputList {
		Expect(backupDir).To(ContainSubstring("vmbackup"))

		fullBackupPath := fmt.Sprintf("%s/%s", backupOutputPath, backupDir)
		By(fmt.Sprintf("Verifying backup %d/%d: %s", backupIdx+1, numBackups, backupDir))

		lsQcow2Output, err := exec.ExecuteCommandOnPod(
			executorPod,
			executorPod.Spec.Containers[0].Name,
			[]string{"/bin/sh", "-c", fmt.Sprintf("ls -1 %s/*.qcow2 2>/dev/null | sort || echo", fullBackupPath)},
		)
		Expect(err).ToNot(HaveOccurred())

		qcow2Files := []string{}
		if strings.TrimSpace(lsQcow2Output) != "" {
			qcow2Files = strings.Split(strings.TrimSpace(lsQcow2Output), "\n")
		}
		Expect(qcow2Files).To(HaveLen(len(expectedDiskSizes)),
			fmt.Sprintf("Backup %s should have exactly %d qcow2 backup file(s)", backupDir, len(expectedDiskSizes)))

		// Verify size of each disk
		for diskIdx, qcow2File := range qcow2Files {
			By(fmt.Sprintf("Verifying disk %d/%d in backup %s", diskIdx+1, len(qcow2Files), backupDir))

			sizeOutput, err := exec.ExecuteCommandOnPod(
				executorPod,
				executorPod.Spec.Containers[0].Name,
				[]string{"/bin/sh", "-c", fmt.Sprintf("stat -c %%s %s", qcow2File)},
			)
			Expect(err).ToNot(HaveOccurred())
			actualSize, err := strconv.ParseInt(strings.TrimSpace(sizeOutput), 10, 64)
			Expect(err).ToNot(HaveOccurred())

			expectedSizeBytes := expectedDiskSizes[diskIdx]
			// Allow for 20% variance (80% minimum) to account for compression and sparse files
			minExpectedSize := int64(float64(expectedSizeBytes) * 0.8)
			Expect(actualSize).To(BeNumerically(">=", minExpectedSize),
				fmt.Sprintf("Disk %d backup file %s size (%d bytes / %.2f GB) should be at least %.2f GB (80%% of expected %.2f GB)",
					diskIdx+1, qcow2File, actualSize,
					float64(actualSize)/(1024*1024*1024),
					float64(minExpectedSize)/(1024*1024*1024),
					float64(expectedSizeBytes)/(1024*1024*1024)))
		}
	}

	Eventually(func() error {
		return virtClient.CoreV1().Pods(executorPod.Namespace).Delete(context.Background(), executorPod.Name, metav1.DeleteOptions{})
	}, 180*time.Second, time.Second).Should(MatchError(errors.IsNotFound, "k8serrors.IsNotFound"))
}

func listDomainCheckpoints(vmi *v1.VirtualMachineInstance) []string {
	domainName := fmt.Sprintf("%s_%s", vmi.Namespace, vmi.Name)

	output := libpod.RunCommandOnVmiPod(vmi, []string{
		"virsh",
		"checkpoint-list",
		domainName,
		"--name",
	})

	output = strings.TrimSpace(output)
	if output == "" {
		return []string{}
	}

	var checkpoints []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			checkpoints = append(checkpoints, line)
		}
	}
	return checkpoints
}

func verifyPullEndpoints(virtClient kubecli.KubevirtClient, vmbackup *backupv1.VirtualMachineBackup, expectedBackupType backupv1.BackupType, token string) {
	verifyPullEndpointsWithDataCheck(virtClient, vmbackup, expectedBackupType, token, "", 0, 512, "")
}

func verifyPullEndpointsWithDataCheck(virtClient kubecli.KubevirtClient, vmbackup *backupv1.VirtualMachineBackup, expectedBackupType backupv1.BackupType, token string, targetVolumeName string, offset int, length int, expectedPattern string) {
	const (
		caCertPath  = "/cacerts"
		caBundleKey = "ca-bundle"
	)

	Expect(vmbackup.Status.IncludedVolumes).ToNot(BeEmpty(), "Should have at least one included volume")

	if targetVolumeName != "" {
		Expect(vmbackup.Status.IncludedVolumes).To(
			ContainElement(HaveField("VolumeName", Equal(targetVolumeName))),
			fmt.Sprintf("Target volume %s not found in backup", targetVolumeName))
	}

	By("Verifying structured Links field is populated and consistent with IncludedVolumes")
	verifyPullBackupLinks(vmbackup.Status.Links, vmbackup.Status.IncludedVolumes)

	curlVolumeName := targetVolumeName
	if curlVolumeName == "" {
		curlVolumeName = vmbackup.Status.Links.Internal.Volumes[0].VolumeName
	}
	var curlVolume *backupv1.BackupVolumeLink
	for i, v := range vmbackup.Status.Links.Internal.Volumes {
		if v.VolumeName == curlVolumeName {
			curlVolume = &vmbackup.Status.Links.Internal.Volumes[i]
			break
		}
	}
	Expect(curlVolume).ToNot(BeNil(), fmt.Sprintf("Volume %s not found in Links.Internal.Volumes", curlVolumeName))

	Expect(vmbackup.Status.IncludedVolumes).To(ContainElement(And(
		HaveField("VolumeName", Equal(curlVolumeName)),
		HaveField("Type", Equal(expectedBackupType)),
	)), "Volume %s should have been backed up as %s", curlVolumeName, expectedBackupType)

	By("Creating CA configmap and downloader pod")
	Expect(vmbackup.Status.Links.Internal.Cert).ToNot(BeEmpty(), "Internal link cert should be populated")
	caConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("export-ca-%s-%s", vmbackup.Name, rand.String(5)),
			Namespace: vmbackup.Namespace,
		},
		Data: map[string]string{
			caBundleKey: vmbackup.Status.Links.Internal.Cert,
		},
	}
	_, err := virtClient.CoreV1().ConfigMaps(caConfigMap.Namespace).Create(context.Background(), caConfigMap, metav1.CreateOptions{})
	Expect(err).ToNot(HaveOccurred())

	podName := fmt.Sprintf("downloader-%s-%s", vmbackup.Name, rand.String(5))
	pod := libpod.RenderPod(podName, []string{"/bin/sh", "-c", "sleep 360"}, []string{})
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name: "cacerts",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: caConfigMap.Name},
			},
		},
	})
	pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      "cacerts",
		ReadOnly:  true,
		MountPath: caCertPath,
	})
	pod.Namespace = vmbackup.Namespace
	pod, err = libpod.Run(pod, pod.Namespace)
	Expect(err).ToNot(HaveOccurred())
	Eventually(matcher.ThisPod(pod), 30*time.Second, 1*time.Second).Should(matcher.HaveConditionTrue(corev1.PodReady))

	By("Curling and parsing the Map endpoint using our injected token")
	mapUrl := fmt.Sprintf("%s?x-kubevirt-export-token=%s", curlVolume.MapEndpoint, token)
	curlMapCmd := []string{
		"curl", "-s", "-L", "--fail", "--cacert", filepath.Join(caCertPath, caBundleKey), mapUrl,
	}

	var out string
	Eventually(func() error {
		var stderr string
		var err error
		out, stderr, err = exec.ExecuteCommandOnPodWithResults(pod, pod.Spec.Containers[0].Name, curlMapCmd)
		if err != nil {
			return fmt.Errorf("curl failed: %v, stderr: %s", err, stderr)
		}
		return nil
	}, 3*time.Minute, 2*time.Second).Should(Succeed(), "Failed to curl map endpoint after retries")

	var mapResp exportapi.ExportMapResponse
	err = json.Unmarshal([]byte(out), &mapResp)
	Expect(err).ToNot(HaveOccurred(), "Failed to unmarshal Map endpoint JSON response: %s", out)

	Expect(mapResp.Extents).ToNot(BeEmpty(), "Map endpoint should return at least one extent")
	Expect(mapResp.Extents[0].Length).To(BeNumerically(">", 0), "First extent should have a valid length greater than 0")

	if expectedBackupType == backupv1.Incremental {
		Expect(mapResp.Extents).To(ContainElement(HaveField("Description", Equal("dirty"))),
			"Incremental backup map should contain at least one 'dirty' extent")
	} else {
		Expect(mapResp.Extents).ToNot(ContainElement(HaveField("Description", Equal("dirty"))),
			"Full backup map should report no dirty extents, since no bitmap is requested for it")
	}

	By("Curling the Data endpoint using the length and offset query parameters")
	dataUrl := fmt.Sprintf("%s?x-kubevirt-export-token=%s&length=%d", curlVolume.DataEndpoint, token, length)
	if offset > 0 {
		dataUrl += fmt.Sprintf("&offset=%d", offset)
	}

	curlDataCmd := []string{
		"curl", "-s", "-L", "--fail", "--cacert", filepath.Join(caCertPath, caBundleKey), dataUrl, "--output", "/tmp/chunk",
	}

	Eventually(func() error {
		_, stderr, err := exec.ExecuteCommandOnPodWithResults(pod, pod.Spec.Containers[0].Name, curlDataCmd)
		if err != nil {
			return fmt.Errorf("curl failed: %v, stderr: %s", err, stderr)
		}
		return nil
	}, 3*time.Minute, 2*time.Second).Should(Succeed(), "Failed to curl data endpoint after retries")

	verifySizeCmd := []string{"stat", "-c", "%s", "/tmp/chunk"}
	sizeOut, _, err := exec.ExecuteCommandOnPodWithResults(pod, pod.Spec.Containers[0].Name, verifySizeCmd)
	Expect(err).ToNot(HaveOccurred())
	Expect(strings.TrimSpace(sizeOut)).To(Equal(strconv.Itoa(length)), "Should have downloaded exactly the requested bytes")

	if expectedPattern != "" {
		By("Verifying downloaded data matches the expected pattern")
		catCmd := []string{"cat", "/tmp/chunk"}
		dataOut, _, err := exec.ExecuteCommandOnPodWithResults(pod, pod.Spec.Containers[0].Name, catCmd)
		Expect(err).ToNot(HaveOccurred())
		Expect(dataOut).To(ContainSubstring(expectedPattern), "Exported data pattern mismatch")
	}

	By("Cleaning up downloader pod and configmap")
	err = virtClient.CoreV1().Pods(pod.Namespace).Delete(context.Background(), pod.Name, metav1.DeleteOptions{})
	Expect(err).ToNot(HaveOccurred())

	err = virtClient.CoreV1().ConfigMaps(caConfigMap.Namespace).Delete(context.Background(), caConfigMap.Name, metav1.DeleteOptions{})
	Expect(err).ToNot(HaveOccurred())
}

func verifyPullBackupLinks(links *backupv1.BackupLinks, includedVolumes []backupv1.BackupVolumeInfo) {
	Expect(links).ToNot(BeNil(), "Links should be populated for pull mode backups")
	Expect(links.External != nil || links.Internal != nil).To(BeTrue(), "Links should have at least one of internal or external")

	if links.Internal != nil {
		Expect(links.Internal.Cert).ToNot(
			BeEmpty(),
			"internal link cert should be populated",
		)
		verifyPullBackupLink("internal", links.Internal, includedVolumes)
	}
	if links.External != nil {
		verifyPullBackupLink("external", links.External, includedVolumes)
	}
}

func verifyPullBackupLink(linkType string, link *backupv1.BackupLink, expectedVolumes []backupv1.BackupVolumeInfo) {
	Expect(link.Volumes).To(HaveLen(len(expectedVolumes)), fmt.Sprintf("%s link should have the same number of volumes as IncludedVolumes", linkType))
	for _, vol := range link.Volumes {
		Expect(expectedVolumes).To(ContainElement(HaveField("VolumeName", Equal(vol.VolumeName))), fmt.Sprintf("%s link volume %q should be in IncludedVolumes", linkType, vol.VolumeName))
		Expect(vol.DataEndpoint).ToNot(BeEmpty(), fmt.Sprintf("%s data endpoint for %s should be populated", linkType, vol.VolumeName))
		Expect(vol.MapEndpoint).ToNot(BeEmpty(), fmt.Sprintf("%s map endpoint for %s should be populated", linkType, vol.VolumeName))
	}
}

// verifyExportPodAffinity verifies that the VMExport pod has proper affinity
// to co-locate with the virt-launcher pod when CBT is enabled
func verifyExportPodAffinity(virtClient kubecli.KubevirtClient, vmbackup *backupv1.VirtualMachineBackup, vm *v1.VirtualMachine) {
	By("Verifying VMExport pod has affinity to co-locate with virt-launcher")

	// Get the VMExport (same name as backup)
	vmExport, err := virtClient.VirtualMachineExport(vmbackup.Namespace).Get(
		context.Background(),
		vmbackup.Name,
		metav1.GetOptions{},
	)
	Expect(err).ToNot(HaveOccurred())
	Expect(vmExport).ToNot(BeNil())

	// Construct the export pod name using the same naming logic as the controller
	exportPodName := naming.GetName("virt-export", vmExport.Name, validation.DNS1035LabelMaxLength)

	// Get the export exportPod
	exportPod, err := virtClient.CoreV1().Pods(vmbackup.Namespace).Get(
		context.Background(),
		exportPodName,
		metav1.GetOptions{},
	)
	Expect(err).ToNot(HaveOccurred())
	Expect(exportPod).ToNot(BeNil())

	// Verify affinity is set
	Expect(exportPod.Spec.Affinity).ToNot(BeNil(), "Pod affinity should be set when CBT is enabled")
	Expect(exportPod.Spec.Affinity.PodAffinity).ToNot(BeNil(), "Pod affinity should include PodAffinity")
	Expect(exportPod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution).To(
		HaveLen(1),
		"Should have exactly one required pod affinity term",
	)

	affinityTerm := exportPod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0]

	// Verify topology key
	Expect(affinityTerm.TopologyKey).To(
		Equal("kubernetes.io/hostname"),
		"Affinity should use hostname topology key for node co-location",
	)

	// Verify label selector
	Expect(affinityTerm.LabelSelector).ToNot(BeNil())
	Expect(affinityTerm.LabelSelector.MatchLabels).To(
		HaveKeyWithValue(v1.AppLabel, "virt-launcher"),
		"Should match virt-launcher pods",
	)

	Expect(affinityTerm.LabelSelector.MatchLabels).To(
		HaveKeyWithValue(v1.VirtualMachineInstanceIDLabel, apimachinery.CalculateVirtualMachineInstanceID(vm.Name)),
	)

	By("Verifying export pod is scheduled on the same node as virt-launcher")
	vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(
		context.Background(),
		vm.Name,
		metav1.GetOptions{},
	)
	Expect(err).ToNot(HaveOccurred())

	// Find the virt-launcher pod using label selector
	vmiPods, err := virtClient.CoreV1().Pods(vmi.Namespace).List(
		context.Background(),
		metav1.ListOptions{
			LabelSelector: fmt.Sprintf("%s=virt-launcher,%s=%s",
				v1.AppLabel,
				v1.CreatedByLabel,
				string(vmi.UID),
			),
		},
	)
	Expect(err).ToNot(HaveOccurred())
	Expect(vmiPods.Items).To(HaveLen(1), "Should find exactly one virt-launcher pod for the VMI")

	vmiPod := &vmiPods.Items[0]
	Expect(exportPod.Spec.NodeName).To(
		Equal(vmiPod.Spec.NodeName),
		"Export pod should be on the same node as virt-launcher pod",
	)
}

func withCloudInitNoCloudDummy() libvmi.VMOption {
	return func(vm *v1.VirtualMachine) {
		source := &v1.CloudInitNoCloudSource{}
		libvmifact.WithDummyCloudForFastBoot()(source)

		vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
			Name:         libvmi.CloudInitDiskName,
			VolumeSource: v1.VolumeSource{CloudInitNoCloud: source},
		})

		vm.Spec.Template.Spec.Domain.Devices.Disks = append(vm.Spec.Template.Spec.Domain.Devices.Disks, v1.Disk{
			Name: libvmi.CloudInitDiskName,
			DiskDevice: v1.DiskDevice{
				Disk: &v1.DiskTarget{Bus: v1.DiskBusVirtio},
			},
		})
	}
}

var _ = Describe(SIG("Offline Backup", func() {
	var (
		err        error
		virtClient kubecli.KubevirtClient
		vm         *v1.VirtualMachine
	)

	BeforeEach(func() {
		virtClient = kubevirt.Client()
	})

	It("Offline push mode Full Backup with source VirtualMachine", func() {
		const (
			testDataSizeMB    = 50
			testDataSizeBytes = testDataSizeMB * 1024 * 1024
		)

		vm = createRunningCBTVMForOfflineBackup(virtClient)

		targetPVC := libstorage.CreateFSPVC("target-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Stopping the VM")
		vm = libvmops.StopVirtualMachine(vm)

		By("Writing known data, then stopping the VM again so the backup runs offline")
		vm = writeDataWhileRunning(virtClient, vm, testDataSizeMB)

		By("Creating the offline full push backup")
		vmbackup := newBackupWithSource(backupName(vm.Name), vm.Name, vm.Namespace, targetPVC.Name)
		vmbackup.Spec.Mode = pointer.P(backupv1.PushMode)
		vmbackup, err = virtClient.VirtualMachineBackup(vmbackup.Namespace).Create(context.Background(), vmbackup, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		vmbackup = waitBackupSucceeded(virtClient, vm.Namespace, vmbackup.Name)
		Expect(vmbackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)))

		By("Verifying full backup size covers at least the known data written")
		verifyBackupTargetPVCOutput(virtClient, targetPVC, vm.Name, 1, []int64{testDataSizeBytes})
	})

	It("Offline push mode Full and Incremental Backup with BackupTracker", func() {
		const (
			testDataSizeMB    = 50
			testDataSizeBytes = testDataSizeMB * 1024 * 1024
		)

		vm = createRunningCBTVMForOfflineBackup(virtClient, withCloudInitNoCloudDummy())

		fullBackupPVC := libstorage.CreateFSPVC("full-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())
		incrementalBackupPVC := libstorage.CreateFSPVC("incremental-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Stopping the VM")
		vm = libvmops.StopVirtualMachine(vm)

		By("Writing known data, then stopping the VM again so the backup runs offline")
		vm = writeDataWhileRunning(virtClient, vm, testDataSizeMB)

		By("Creating first offline full push backup with tracker reference")
		fullBackup := createOfflineBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, fullBackupPVC.Name, tracker.Name, backupv1.PushMode, "")
		fullBackup = waitBackupSucceeded(virtClient, vm.Namespace, fullBackup.Name)
		Expect(fullBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)), "First backup should be Full")
		Expect(fullBackup.Status.CheckpointName).ToNot(BeNil())
		Expect(fullBackup.Status.IncludedVolumes).To(HaveLen(1), "Should have one included volume")

		By("Verifying full backup size covers at least the known data written")
		verifyBackupTargetPVCOutput(virtClient, fullBackupPVC, vm.Name, 1, []int64{testDataSizeBytes})

		By("Verifying BackupTracker advanced with the first checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		firstCheckpoint := tracker.Status.LatestCheckpoint
		Expect(firstCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after first backup")
		Expect(firstCheckpoint.Name).To(Equal(*fullBackup.Status.CheckpointName))

		By("Starting the VM to write new data, then stopping it again")
		vm = writeDataWhileRunning(virtClient, vm, testDataSizeMB)

		By("Creating second offline incremental push backup with same tracker reference")
		incrementalBackup := createOfflineBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, incrementalBackupPVC.Name, tracker.Name, backupv1.PushMode, "")
		incrementalBackup = waitBackupSucceeded(virtClient, vm.Namespace, incrementalBackup.Name)
		Expect(incrementalBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Incremental)), "Second backup should be Incremental")
		Expect(incrementalBackup.Status.IncludedVolumes).To(HaveLen(1), "Should have one included volume")

		By("Verifying BackupTracker advanced with the new checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil())
		Expect(tracker.Status.LatestCheckpoint.Name).To(Equal(*incrementalBackup.Status.CheckpointName))
		Expect(tracker.Status.LatestCheckpoint.Name).ToNot(Equal(firstCheckpoint.Name), "Second checkpoint should have a different name")

		By("Verifying incremental backup size matches the amount of data written")
		verifyBackupTargetPVCOutput(virtClient, incrementalBackupPVC, vm.Name, 1, []int64{testDataSizeBytes})
	})

	It("Checkpoint from an offline backup redefines correctly and backs an online incremental after restart", func() {
		const (
			testDataSizeMB    = 50
			testDataSizeBytes = testDataSizeMB * 1024 * 1024
		)

		vm = createRunningCBTVMForOfflineBackup(virtClient, withCloudInitNoCloudDummy())

		fullBackupPVC := libstorage.CreateFSPVC("full-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Stopping the VM so the backup runs offline")
		vm = libvmops.StopVirtualMachine(vm)

		By("Creating an offline full push backup with tracker reference")
		fullBackup := createOfflineBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, fullBackupPVC.Name, tracker.Name, backupv1.PushMode, "")
		fullBackup = waitBackupSucceeded(virtClient, vm.Namespace, fullBackup.Name)
		Expect(fullBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)))

		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		offlineCheckpoint := tracker.Status.LatestCheckpoint
		Expect(offlineCheckpoint).ToNot(BeNil())

		By("Starting the VM again")
		vm = libvmops.StartVirtualMachine(vm)
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())

		By(fmt.Sprintf("Writing %dMB of data after restart", testDataSizeMB))
		Expect(console.LoginToAlpine(vmi)).To(Succeed(), "Should be able to login to Alpine VM")
		Expect(console.RunCommand(vmi, fmt.Sprintf("dd if=/dev/urandom of=/root/testfile bs=1M count=%d && sync", testDataSizeMB), 2*time.Minute)).ToNot(HaveOccurred())

		By("Creating an online incremental backup against the redefined checkpoint")
		incrementalPVC := libstorage.CreateFSPVC("online-incremental-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())
		incrementalBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, incrementalPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(incrementalBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Incremental)),
			"a correctly redefined checkpoint should let this backup be incremental rather than falling back to Full")

		By("Verifying the online incremental only captured the new data, not the whole disk")
		verifyBackupTargetPVCOutput(virtClient, incrementalPVC, vm.Name, 1, []int64{testDataSizeBytes})
	})

	It("Checkpoint from an offline backup taken after an unclean shutdown backs an online incremental", func() {
		vm = createRunningCBTVMForOfflineBackup(virtClient, withCloudInitNoCloudDummy())

		firstBackupPVC := libstorage.CreateFSPVC("first-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())
		secondBackupPVC := libstorage.CreateFSPVC("second-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())
		onlineBackupPVC := libstorage.CreateFSPVC("online-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Stopping the VM so the backup runs offline")
		vm = libvmops.StopVirtualMachine(vm)

		By("Creating an offline backup, which stores a checkpoint bitmap in the overlay")
		firstBackup := createOfflineBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, firstBackupPVC.Name, tracker.Name, backupv1.PushMode, "")
		waitBackupSucceeded(virtClient, vm.Namespace, firstBackup.Name)

		By("Starting the VM with a run strategy that leaves it down after a crash")
		payload, err := patch.New(patch.WithReplace("/spec/runStrategy", v1.RunStrategyOnce)).GeneratePayload()
		Expect(err).ToNot(HaveOccurred())
		vm, err = virtClient.VirtualMachine(vm.Namespace).Patch(context.Background(), vm.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 5*time.Minute, 2*time.Second).Should(matcher.BeInPhase(v1.Running))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		By("Killing QEMU, which leaves the stored bitmap in use")
		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		pod, err := libpod.GetPodByVirtualMachineInstance(vmi, vmi.Namespace)
		Expect(err).ToNot(HaveOccurred())
		_, err = exec.ExecuteCommandOnPod(pod, "compute", []string{"pkill", "-9", "qemu-kvm"})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMI(vmi), 5*time.Minute, time.Second).Should(matcher.BeInPhase(v1.Failed))

		By("Stopping the VM so the next backup runs offline")
		vm = libvmops.StopVirtualMachine(vm)

		By("Creating an offline backup, which cannot use the bitmap of the first one")
		secondBackup := createOfflineBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, secondBackupPVC.Name, tracker.Name, backupv1.PushMode, "")
		secondBackup = waitBackupSucceeded(virtClient, vm.Namespace, secondBackup.Name)
		Expect(secondBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)),
			"Backup should fall back to Full when the VM crashed with the checkpoint bitmap in use")

		By("Starting the VM, which must keep the checkpoint of the second backup")
		vm = libvmops.StartVirtualMachine(vm)
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
		libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

		onlineBackup := createAndVerifyBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, onlineBackupPVC.Name, tracker.Name, waitBackupSucceeded)
		Expect(onlineBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Incremental)),
			"Backup should build on the checkpoint of the offline backup taken after the crash")
	})

	It("Offline push mode succeeds a second incremental with no changes since the base checkpoint", func() {
		vm = createRunningCBTVMForOfflineBackup(virtClient)

		fullBackupPVC := libstorage.CreateFSPVC("full-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())
		emptyBackupPVC := libstorage.CreateFSPVC("empty-backup-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Stopping the VM so the backup runs offline")
		vm = libvmops.StopVirtualMachine(vm)

		By("Creating the offline full push backup")
		fullBackup := createOfflineBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, fullBackupPVC.Name, tracker.Name, backupv1.PushMode, "")
		fullBackup = waitBackupSucceeded(virtClient, vm.Namespace, fullBackup.Name)
		Expect(fullBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)))

		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		checkpointAfterFull := tracker.Status.LatestCheckpoint
		Expect(checkpointAfterFull).ToNot(BeNil())

		By("Creating a second offline incremental without starting the VM in between")
		emptyBackup := createOfflineBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, emptyBackupPVC.Name, tracker.Name, backupv1.PushMode, "")
		emptyBackup = waitBackupSucceeded(virtClient, vm.Namespace, emptyBackup.Name)

		By("Verifying the empty incremental succeeded like an online incremental with no delta")
		Expect(emptyBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Incremental)))

		By("Verifying the BackupTracker advanced to the new checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint.Name).ToNot(Equal(checkpointAfterFull.Name))
	})

	It("Offline pull mode succeeds a second incremental with no changes since the base checkpoint", func() {
		vm = createRunningCBTVMForOfflineBackup(virtClient)

		_, tokenSecret := createBackupTokenSecret(virtClient, vm.Namespace)
		scratchPVC := libstorage.CreateFSPVC("scratch-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		By("Stopping the VM so the backup runs offline")
		vm = libvmops.StopVirtualMachine(vm)

		By("Creating the offline full pull backup")
		fullBackup := createOfflineBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, scratchPVC.Name, tracker.Name, backupv1.PullMode, tokenSecret.Name)
		fullBackup = waitBackupExportReady(virtClient, fullBackup.Namespace, fullBackup.Name)
		Expect(fullBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Full)))

		By("Deleting the full backup to finalize and advance the checkpoint")
		deleteVMBackup(virtClient, vm.Namespace, fullBackup.Name)

		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		checkpointAfterFull := tracker.Status.LatestCheckpoint
		Expect(checkpointAfterFull).ToNot(BeNil())

		By("Creating a second offline incremental pull backup without starting the VM in between")
		emptyBackup := createOfflineBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, scratchPVC.Name, tracker.Name, backupv1.PullMode, tokenSecret.Name)
		emptyBackup = waitBackupExportReady(virtClient, vm.Namespace, emptyBackup.Name)

		By("Verifying the empty incremental is served like an online incremental with no delta")
		Expect(emptyBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Incremental)))

		By("Deleting the empty incremental to finalize and advance the checkpoint")
		deleteVMBackup(virtClient, vm.Namespace, emptyBackup.Name)

		By("Verifying the BackupTracker advanced to the new checkpoint")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint.Name).ToNot(Equal(checkpointAfterFull.Name))
	})

	It("Offline pull mode Full and Incremental Backup with endpoint verification", func() {
		const testDataSizeMB = 50

		vm = createRunningCBTVMForOfflineBackup(virtClient, withCloudInitNoCloudDummy())

		By("Creating BackupTracker")
		tracker := createBackupTracker(virtClient, vm)

		tokenValue, tokenSecret := createBackupTokenSecret(virtClient, vm.Namespace)

		By("Creating scratch PVC for the offline pull backup")
		scratchPVC := libstorage.CreateFSPVC("scratch-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Stopping the VM so the backup runs offline")
		vm = libvmops.StopVirtualMachine(vm)

		By("Creating offline full pull backup")
		fullBackup := createOfflineBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, scratchPVC.Name, tracker.Name, backupv1.PullMode, tokenSecret.Name)
		fullBackup = waitBackupExportReady(virtClient, fullBackup.Namespace, fullBackup.Name)
		verifyPullEndpoints(virtClient, fullBackup, backupv1.Full, tokenValue)

		By("Deleting the full backup to finalize and advance the checkpoint")
		deleteVMBackup(virtClient, vm.Namespace, fullBackup.Name)

		By("Verifying BackupTracker advanced after the pull backup was deleted")
		tracker, err = virtClient.VirtualMachineBackupTracker(tracker.Namespace).Get(context.Background(), tracker.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(tracker.Status.LatestCheckpoint).ToNot(BeNil(), "Tracker should have checkpoint after first backup deletion")

		By("Starting the VM to write new data, then stopping it again")
		vm = writeDataWhileRunning(virtClient, vm, testDataSizeMB)

		By("Creating offline incremental pull backup")
		incBackup := createOfflineBackupWithTracker(virtClient, backupName(vm.Name), vm.Namespace, scratchPVC.Name, tracker.Name, backupv1.PullMode, tokenSecret.Name)
		incBackup = waitBackupExportReady(virtClient, incBackup.Namespace, incBackup.Name)
		Expect(incBackup.Status.IncludedVolumes).To(HaveEach(HaveField("Type", backupv1.Incremental)))
		verifyPullEndpoints(virtClient, incBackup, backupv1.Incremental, tokenValue)

		By("Deleting the incremental backup to finalize")
		deleteVMBackup(virtClient, vm.Namespace, incBackup.Name)
	})

	It("holds VM start while an offline backup is in progress", func() {
		vm = createRunningCBTVMForOfflineBackup(virtClient)

		tokenValue, tokenSecret := createBackupTokenSecret(virtClient, vm.Namespace)

		By("Creating scratch PVC for the offline pull backup")
		scratchPVC := libstorage.CreateFSPVC("scratch-pvc", testsuite.GetTestNamespace(vm), getTargetPVCSizeWithOverhead(cd.AlpineVolumeSize), libstorage.WithStorageProfile())

		By("Stopping the VM so the backup runs offline")
		vm = libvmops.StopVirtualMachine(vm)

		By("Creating an offline pull backup that stays ready until deleted")
		vmbackup := newBackupWithSource(backupName(vm.Name), vm.Name, vm.Namespace, scratchPVC.Name)
		vmbackup.Spec.Mode = pointer.P(backupv1.PullMode)
		vmbackup.Spec.TokenSecretRef = tokenSecret.Name
		vmbackup, err = virtClient.VirtualMachineBackup(vmbackup.Namespace).Create(context.Background(), vmbackup, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		vmbackup = waitBackupExportReady(virtClient, vmbackup.Namespace, vmbackup.Name)
		verifyPullEndpoints(virtClient, vmbackup, backupv1.Full, tokenValue)

		By("Verifying the VM is held for the offline backup")
		vm, err = virtClient.VirtualMachine(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(vm.Status.BackupInProgress).To(HaveValue(Equal(vmbackup.Name)))

		By("Starting the VM while the offline backup is in progress")
		err = virtClient.VirtualMachine(vm.Namespace).Start(context.Background(), vm.Name, &v1.StartOptions{})
		Expect(err).ToNot(HaveOccurred())

		By("Verifying virt-launcher creation stays held: no VMI is created while the VM is held")
		Consistently(matcher.ThisVMIWith(vm.Namespace, vm.Name), 30*time.Second, 5*time.Second).Should(
			matcher.BeGone(), "no VMI should be created while an offline backup holds the VM")

		By("Deleting the offline backup to release the hold")
		deleteVMBackup(virtClient, vm.Namespace, vmbackup.Name)

		By("Verifying the VM now starts and becomes ready")
		Eventually(matcher.ThisVMIWith(vm.Namespace, vm.Name), 5*time.Minute, 2*time.Second).Should(matcher.BeInPhase(v1.Running))
	})
}))

func createRunningCBTVMForOfflineBackup(virtClient kubecli.KubevirtClient, extraOpts ...libvmi.VMOption) *v1.VirtualMachine {
	dv := libdv.NewDataVolume(
		libdv.WithRegistryURLSource(cd.DataVolumeImportUrlForContainerDisk(cd.ContainerDiskAlpineTestTooling)),
		libdv.WithNamespace(testsuite.GetTestNamespace(nil)),
		libdv.WithStorage(
			libdv.StorageWithVolumeSize(cd.AlpineVolumeSize),
		),
	)
	opts := append([]libvmi.VMOption{
		libvmi.WithLabels(cbt.CBTLabel),
		libvmi.WithRunStrategy(v1.RunStrategyAlways),
	}, extraOpts...)
	vm := libstorage.RenderVMWithDataVolumeTemplate(dv, opts...)

	By(fmt.Sprintf("Creating VM %s", vm.Name))
	vm, err := virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	EventuallyWithOffset(1, matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(
		matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
	libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)
	return vm
}

func writeDataWhileRunning(virtClient kubecli.KubevirtClient, vm *v1.VirtualMachine, sizeMB int) *v1.VirtualMachine {
	vm = libvmops.StartVirtualMachine(vm)
	EventuallyWithOffset(1, matcher.ThisVMIWith(vm.Namespace, vm.Name), 12*time.Minute, 2*time.Second).Should(
		matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
	libstorage.WaitForCBTEnabled(virtClient, vm.Namespace, vm.Name)

	vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	ExpectWithOffset(1, console.LoginToAlpine(vmi)).To(Succeed(), "Should be able to login to Alpine VM")
	ExpectWithOffset(1, console.RunCommand(vmi, fmt.Sprintf("dd if=/dev/urandom of=/root/testfile bs=1M count=%d && sync", sizeMB), 2*time.Minute)).ToNot(HaveOccurred())

	return libvmops.StopVirtualMachine(vm)
}

func createOfflineBackupWithTracker(virtClient kubecli.KubevirtClient, name, namespace, pvcName, trackerName string, mode backupv1.BackupMode, tokenSecretRef string) *backupv1.VirtualMachineBackup {
	vmbackup := newBackupWithTracker(name, namespace, pvcName, trackerName)
	vmbackup.Spec.Mode = pointer.P(mode)
	if tokenSecretRef != "" {
		vmbackup.Spec.TokenSecretRef = tokenSecretRef
	}
	vmbackup, err := virtClient.VirtualMachineBackup(namespace).Create(context.Background(), vmbackup, metav1.CreateOptions{})
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	return vmbackup
}

func createBackupTokenSecret(virtClient kubecli.KubevirtClient, namespace string) (string, *corev1.Secret) {
	tokenValue := "backup-token-" + rand.String(5)
	tokenSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "backup-secret-" + rand.String(5),
			Namespace: namespace,
		},
		StringData: map[string]string{
			"token": tokenValue,
		},
	}
	tokenSecret, err := virtClient.CoreV1().Secrets(namespace).Create(context.Background(), tokenSecret, metav1.CreateOptions{})
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	return tokenValue, tokenSecret
}
