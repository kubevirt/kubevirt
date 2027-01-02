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

package cbt

import (
	"path/filepath"
	"slices"

	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/util"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/vmitrait"
)

var (
	CBTKey   = "changedBlockTracking"
	CBTLabel = map[string]string{"changedBlockTracking": "true"}

	// The backend state PVC overhead is sized for a high-end scenario:
	// 5 disks x 500GiB, 256KiB clusters, 10 bitmaps each, 64KiB bitmap granularity.
	//
	// Per qcow2 overlay (data-file-raw forces PREALLOC_MODE_METADATA):
	//   V = virtual disk size (500 GiB)
	//   S = qcow2 cluster size (256 KiB)
	//   G = bitmap granularity (64 KiB)
	//   N = number of bitmaps per disk (10)
	//
	//   L2 tables: V x 8 / S = 500GiB x 8 / 256KiB ~= 15.75 MiB
	//   Bitmap data: N x [V/G/8 / S] x S = 10 x 4 x 256KiB = 10 MiB
	//   Bitmap tables: N x S = 10 x 256KiB = 2.5 MiB
	//   Fixed (header, L1, refcount): ~= 1.25 MiB
	//   Total ~= 29.5  MiB
	//
	//   5 overlays (1 per disk) ~= 148 MiB.
	CBTBackendStateOverhead = "512Mi"
)

const (
	NBDSocketName = "backup-nbd-sock"
	// CBTDirName is the backend-storage subpath (and volume mount SubPath)
	// that holds QCOW2 CBT metadata overlays.
	CBTDirName       = util.VMStateDirCBT
	BackupNBDSubPath = "cbt-nbd"
	NBDSocketDir     = "sock"

	overlayVolumesDir = "volumes"
	overlayFile       = "overlay.qcow2"
)

func CBTState(status *v1.ChangedBlockTrackingStatus) v1.ChangedBlockTrackingState {
	if status == nil {
		return v1.ChangedBlockTrackingUndefined
	}
	return status.State
}

func SetCBTState(status **v1.ChangedBlockTrackingStatus, state v1.ChangedBlockTrackingState) {
	if status == nil {
		return
	}
	if *status == nil {
		*status = &v1.ChangedBlockTrackingStatus{}
	}
	(*status).State = state
}

func CompareCBTState(status *v1.ChangedBlockTrackingStatus, state v1.ChangedBlockTrackingState) bool {
	return CBTState(status) == state
}

func cbtStateUndefined(status *v1.ChangedBlockTrackingStatus) bool {
	return status == nil || CompareCBTState(status, v1.ChangedBlockTrackingUndefined)
}

func cbtStateDisabled(status *v1.ChangedBlockTrackingStatus) bool {
	return CompareCBTState(status, v1.ChangedBlockTrackingUndefined) ||
		CompareCBTState(status, v1.ChangedBlockTrackingDisabled)
}

func CBTStateInitializing(status *v1.ChangedBlockTrackingStatus) bool {
	return CompareCBTState(status, v1.ChangedBlockTrackingInitializing)
}

func HasCBTStateEnabled(status *v1.ChangedBlockTrackingStatus) bool {
	return CBTStateInitializing(status) ||
		CompareCBTState(status, v1.ChangedBlockTrackingEnabled)
}

// vmMatchesChangedBlockTrackingSelectors checks if a VM should have CBT enabled based on cluster config
func vmMatchesChangedBlockTrackingSelectors(vm *v1.VirtualMachine, clusterConfig *virtconfig.ClusterConfig, nsStore cache.Store) bool {
	labelSelectors := clusterConfig.GetConfig().ChangedBlockTrackingLabelSelectors
	if labelSelectors == nil {
		return false
	}

	logger := log.Log.Object(vm)
	vmSelector := labelSelectors.VirtualMachineLabelSelector
	namespaceSelector := labelSelectors.NamespaceLabelSelector

	return vmMatchesVMSelector(vmSelector, vm.Labels, logger) ||
		vmMatchesNamespaceSelector(namespaceSelector, vm.Namespace, nsStore, logger)
}

func vmMatchesVMSelector(labelSelector *metav1.LabelSelector, vmLabels map[string]string, logger *log.FilteredLogger) bool {
	if labelSelector == nil {
		return false
	}
	vmSelector, err := metav1.LabelSelectorAsSelector(labelSelector)
	if err != nil {
		logger.Reason(err).Warning("invalid changedBlockTracking virtualMachineSelector set, assuming none")
		return false
	}

	return vmSelector.Matches(labels.Set(vmLabels))
}

func vmMatchesNamespaceSelector(labelSelector *metav1.LabelSelector, namespace string, nsStore cache.Store, logger *log.FilteredLogger) bool {
	if labelSelector == nil {
		return false
	}
	nsSelector, err := metav1.LabelSelectorAsSelector(labelSelector)
	if err != nil {
		logger.Reason(err).Warning("invalid changedBlockTracking namespaceSelector set, assuming none")
		return false
	}

	ns := getNamespaceFromStore(namespace, nsStore, logger)
	if ns == nil {
		return false
	}

	return nsSelector.Matches(labels.Set(ns.Labels))
}

func getNamespaceFromStore(namespace string, nsStore cache.Store, logger *log.FilteredLogger) *k8sv1.Namespace {
	if nsStore == nil {
		logger.Warning("namespace informer not available")
		return nil
	}

	obj, exists, err := nsStore.GetByKey(namespace)
	if err != nil {
		logger.Reason(err).Warning("failed to retrieve namespace from informer")
		return nil
	}

	if !exists {
		logger.Warningf("namespace %s not found in informer", namespace)
		return nil
	}

	ns, ok := obj.(*k8sv1.Namespace)
	if !ok {
		logger.Errorf("failed to cast object to Namespace: %+v", obj)
		return nil
	}

	return ns
}

func SyncVMChangedBlockTrackingState(vm *v1.VirtualMachine, vmi *v1.VirtualMachineInstance, clusterConfig *virtconfig.ClusterConfig, nsStore cache.Store) {
	// If the status is already updated to ChangedBlockTrackingFGDisabled and the FG is still
	// disabled, skip.
	if CompareCBTState(vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingFGDisabled) &&
		!clusterConfig.IncrementalBackupEnabled() {
		return
	}
	vmMatchesSelector := vmMatchesChangedBlockTrackingSelectors(vm, clusterConfig, nsStore)
	if !clusterConfig.IncrementalBackupEnabled() {
		handleChangedBlockTrackingFGDisabled(vm, vmi, vmMatchesSelector)
		return
	}

	if vmMatchesSelector {
		enableChangedBlockTracking(vm, vmi)
	} else {
		disableChangedBlockTracking(vm, vmi)
	}
}

func enableChangedBlockTracking(vm *v1.VirtualMachine, vmi *v1.VirtualMachineInstance) {
	if vmi != nil {
		enableChangedBlockTrackingVMIExists(vm, vmi)
	} else {
		enableChangedBlockTrackingNoVMI(vm)
	}
}

// enableChangedBlockTrackingVMIExists manages CBT state when both VM and VMI exist
func enableChangedBlockTrackingVMIExists(vm *v1.VirtualMachine, vmi *v1.VirtualMachineInstance) {
	vmState := CBTState(vm.Status.ChangedBlockTracking)
	vmiState := CBTState(vmi.Status.ChangedBlockTracking)

	switch vmState {
	case v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingFGDisabled:
		// New CBT request - need restart to enable
		SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingPendingRestart)

	case v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingDisabled:
		// VM waiting for restart or disabled - check VMI state
		switch vmiState {
		case v1.ChangedBlockTrackingInitializing:
			SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingInitializing)
		case v1.ChangedBlockTrackingEnabled:
			SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingEnabled)
		default:
			SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingPendingRestart)
		}

	case v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingEnabled:
		// VM actively using CBT - sync with VMI state
		switch vmiState {
		case v1.ChangedBlockTrackingEnabled:
			SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingEnabled)
		default:
			SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingInitializing)
		}

	default:
		resetInvalidState(vm)
	}
}

// enableChangedBlockTrackingNoVMI manages CBT state when only VM exists (no VMI)
func enableChangedBlockTrackingNoVMI(vm *v1.VirtualMachine) {
	vmState := CBTState(vm.Status.ChangedBlockTracking)

	switch vmState {
	case v1.ChangedBlockTrackingUndefined,
		v1.ChangedBlockTrackingPendingRestart,
		v1.ChangedBlockTrackingInitializing,
		v1.ChangedBlockTrackingDisabled,
		v1.ChangedBlockTrackingFGDisabled:
		// VM without VMI - set to initializing
		SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingInitializing)

	case v1.ChangedBlockTrackingEnabled:
		// Keep enabled state when no VMI exists
		SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingEnabled)

	default:
		resetInvalidState(vm)
	}
}

// disableChangedBlockTracking handles disabling CBT for VMs that no longer match selectors
func disableChangedBlockTracking(vm *v1.VirtualMachine, vmi *v1.VirtualMachineInstance) {
	// No action needed if VM cbtState is already undefined or disabled
	if cbtStateDisabled(vm.Status.ChangedBlockTracking) {
		return
	}

	// Disable immediately if no VMI or VMI cbtState is undefined or disabled
	if vmi == nil || cbtStateDisabled(vmi.Status.ChangedBlockTracking) {
		SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingDisabled)
		return
	}

	// Handle active states that need to transition through restart
	switch CBTState(vm.Status.ChangedBlockTracking) {
	case v1.ChangedBlockTrackingPendingRestart,
		v1.ChangedBlockTrackingInitializing,
		v1.ChangedBlockTrackingEnabled,
		v1.ChangedBlockTrackingFGDisabled:

		SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingPendingRestart)
	default:
		resetInvalidState(vm)
	}
}

func handleChangedBlockTrackingFGDisabled(vm *v1.VirtualMachine, vmi *v1.VirtualMachineInstance, vmMatchesSelector bool) {
	if vmi == nil || cbtStateDisabled(vmi.Status.ChangedBlockTracking) {
		if vmMatchesSelector {
			SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingFGDisabled)
		} else {
			vm.Status.ChangedBlockTracking = nil
		}
		return
	}

	// VMI exists with CBT enabled - need to go through restart first
	if HasCBTStateEnabled(vm.Status.ChangedBlockTracking) {
		SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingPendingRestart)
	}
}

func resetInvalidState(vm *v1.VirtualMachine) {
	log.Log.Object(vm).Warningf("invalid changedBlockTracking state %s, resetting to undefined", vm.Status.ChangedBlockTracking.State)
	SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingUndefined)
}

func SetChangedBlockTrackingOnVMI(vm *v1.VirtualMachine, vmi *v1.VirtualMachineInstance, clusterConfig *virtconfig.ClusterConfig, nsStore cache.Store) {
	if !clusterConfig.IncrementalBackupEnabled() {
		return
	}

	vmMatchesSelector := vmMatchesChangedBlockTrackingSelectors(vm, clusterConfig, nsStore)
	if vmMatchesSelector {
		SetCBTState(&vmi.Status.ChangedBlockTracking, v1.ChangedBlockTrackingInitializing)
	} else if !cbtStateUndefined(vm.Status.ChangedBlockTracking) {
		SetCBTState(&vmi.Status.ChangedBlockTracking, v1.ChangedBlockTrackingDisabled)
	}
}

// Only a writable, non-shareable disk can take the qcow2 overlay holding CBT's bitmaps, so
// read-only disks, CD-ROMs, LUNs and PVCs backing no disk at all (virtiofs) are excluded.
// Disks must be defaulted, as a VMI's are, or they have no target yet.
func IsCBTEligibleVolume(volume *v1.Volume, disks []v1.Disk) bool {
	if volume.VolumeSource.PersistentVolumeClaim == nil && volume.VolumeSource.DataVolume == nil {
		return false
	}
	i := slices.IndexFunc(disks, func(disk v1.Disk) bool { return disk.Name == volume.Name })
	if i == -1 {
		return false
	}
	disk := &disks[i]
	return disk.Disk != nil && !disk.Disk.ReadOnly && (disk.Shareable == nil || !*disk.Shareable)
}

func PathForCBT(vmi *v1.VirtualMachineInstance) string {
	// Declarative VMState mounts the whole PVC, so cbt/ is referenced directly, no symlink needed.
	if vmitrait.HasDeclarativeVMState(vmi) {
		return filepath.Join(util.VMStatePVCMountPath, util.VMStateDirCBT)
	}
	return filepath.Join(qemuStatePath(vmi), CBTDirName)
}

func PathForBackupNBD(vmi *v1.VirtualMachineInstance) string {
	return filepath.Join(qemuStatePath(vmi), BackupNBDSubPath)
}

func PathForBackupNBDSocketDir(vmi *v1.VirtualMachineInstance) string {
	return filepath.Join(PathForBackupNBD(vmi), NBDSocketDir)
}

const rootQEMUStateDir = "/var/lib/libvirt/qemu"

func qemuStatePath(vmi *v1.VirtualMachineInstance) string {
	if vmitrait.IsNonRoot(vmi) {
		return filepath.Join(util.VirtPrivateDir, "libvirt", "qemu")
	}

	return rootQEMUStateDir
}

func qcow2OverlaySubPath(volumeName, claimName string) string {
	return filepath.Join(overlayVolumesDir, volumeName, claimName, overlayFile)
}

func GetQCOW2OverlayPath(vmi *v1.VirtualMachineInstance, volume *v1.Volume) string {
	return filepath.Join(PathForCBT(vmi), qcow2OverlaySubPath(volume.Name, storagetypes.PVCNameFromVirtVolume(volume)))
}

// GetQCOW2OverlayBackendPath returns the overlay path relative to the backend storage PVC root.
func GetQCOW2OverlayBackendPath(volumeName, claimName string) string {
	return filepath.Join(CBTDirName, qcow2OverlaySubPath(volumeName, claimName))
}
