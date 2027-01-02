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

package cbtpaths

import (
	"path/filepath"
	"slices"

	v1 "kubevirt.io/api/core/v1"

	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/util"
	"kubevirt.io/kubevirt/pkg/vmitrait"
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

func CBTStateInitializing(status *v1.ChangedBlockTrackingStatus) bool {
	return CompareCBTState(status, v1.ChangedBlockTrackingInitializing)
}

func HasCBTStateEnabled(status *v1.ChangedBlockTrackingStatus) bool {
	return CBTStateInitializing(status) ||
		CompareCBTState(status, v1.ChangedBlockTrackingEnabled)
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
	if util.HasDeclarativeVMState(vmi) {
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
