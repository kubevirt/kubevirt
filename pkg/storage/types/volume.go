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

package types

import (
	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "kubevirt.io/api/core/v1"
)

func IsStorageVolume(volume *v1.Volume) bool {
	return volume.PersistentVolumeClaim != nil || volume.DataVolume != nil
}

func IsDeclarativeHotplugVolume(vol *v1.Volume) bool {
	if vol == nil {
		return false
	}
	volSrc := vol.VolumeSource
	if volSrc.PersistentVolumeClaim != nil && volSrc.PersistentVolumeClaim.Hotpluggable {
		return true
	}
	if volSrc.DataVolume != nil && volSrc.DataVolume.Hotpluggable {
		return true
	}

	return false
}

func IsHotpluggableVolumeSource(vol *v1.Volume) bool {
	return IsStorageVolume(vol) ||
		vol.MemoryDump != nil
}

func IsHotplugVolume(vol *v1.Volume) bool {
	if vol == nil {
		return false
	}
	if IsDeclarativeHotplugVolume(vol) {
		return true
	}
	volSrc := vol.VolumeSource
	if volSrc.MemoryDump != nil && volSrc.MemoryDump.PersistentVolumeClaimVolumeSource.Hotpluggable {
		return true
	}

	return false
}

func IsUtilityVolume(vmi *v1.VirtualMachineInstance, volumeName string) bool {
	for _, utilityVolume := range vmi.Spec.UtilityVolumes {
		if utilityVolume.Name == volumeName {
			return true
		}
	}
	return false
}

// IsMountedDirectoryVolume checks if a utility or memory dump volume is bind-mounted into
// virt-launcher. Directory volumes never become domain disks, so they stop at HotplugVolumeMounted
// or the memory dump phases that follow it.
func IsMountedDirectoryVolume(vmi *v1.VirtualMachineInstance, status *v1.VolumeStatus) bool {
	if !IsUtilityVolume(vmi, status.Name) && status.MemoryDumpVolume == nil {
		return false
	}
	switch status.Phase {
	case v1.HotplugVolumeMounted, v1.MemoryDumpVolumeInProgress, v1.MemoryDumpVolumeCompleted, v1.MemoryDumpVolumeFailed:
		return true
	}
	return false
}

func GetHotplugVolumes(vmi *v1.VirtualMachineInstance, virtlauncherPod *k8sv1.Pod) []*v1.Volume {
	hotplugVolumes := make([]*v1.Volume, 0)
	podVolumes := virtlauncherPod.Spec.Volumes
	vmiVolumes := vmi.Spec.Volumes

	podVolumeMap := make(map[string]k8sv1.Volume)
	for _, podVolume := range podVolumes {
		podVolumeMap[podVolume.Name] = podVolume
	}
	for _, vmiVolume := range vmiVolumes {
		if _, ok := podVolumeMap[vmiVolume.Name]; !ok && IsHotpluggableVolumeSource(&vmiVolume) {
			hotplugVolumes = append(hotplugVolumes, vmiVolume.DeepCopy())
		}
	}

	// Also include utility volumes, converting them to regular volumes
	for _, utilityVolume := range vmi.Spec.UtilityVolumes {
		if _, ok := podVolumeMap[utilityVolume.Name]; !ok {
			volume := &v1.Volume{
				Name: utilityVolume.Name,
				VolumeSource: v1.VolumeSource{
					PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: utilityVolume.PersistentVolumeClaimVolumeSource,
						Hotpluggable:                      true,
					},
				},
			}
			hotplugVolumes = append(hotplugVolumes, volume)
		}
	}

	return hotplugVolumes
}

func GetVolumesByName(vmiSpec *v1.VirtualMachineInstanceSpec) map[string]*v1.Volume {
	volumes := map[string]*v1.Volume{}
	for _, vol := range vmiSpec.Volumes {
		volumes[vol.Name] = vol.DeepCopy()
	}
	return volumes
}

func GetFilesystemsFromVolumes(vmi *v1.VirtualMachineInstance) map[string]*v1.Filesystem {
	fs := map[string]*v1.Filesystem{}

	for _, f := range vmi.Spec.Domain.Devices.Filesystems {
		fs[f.Name] = f.DeepCopy()
	}

	return fs
}

func IsMigratedVolume(name string, vmi *v1.VirtualMachineInstance) bool {
	for _, v := range vmi.Status.MigratedVolumes {
		if v.VolumeName == name {
			return true
		}
	}
	return false
}

// VolumesMigratedFromAnotherClaim returns the names of the migrated volumes
// for which the VMI no longer names the claim they are migrated from.
func VolumesMigratedFromAnotherClaim(vmi *v1.VirtualMachineInstance) sets.Set[string] {
	volumes := GetVolumesByName(&vmi.Spec)
	names := sets.New[string]()
	for _, v := range vmi.Status.MigratedVolumes {
		volume, exists := volumes[v.VolumeName]
		if exists && v.SourcePVCInfo != nil && PVCNameFromVirtVolume(volume) != v.SourcePVCInfo.ClaimName {
			names.Insert(v.VolumeName)
		}
	}
	return names
}

func GetTotalSizeMigratedVolumes(vmi *v1.VirtualMachineInstance) *resource.Quantity {
	size := int64(0)
	for _, v := range vmi.Status.MigratedVolumes {
		if v.SourcePVCInfo == nil {
			continue
		}
		if s := GetDiskCapacity(v.SourcePVCInfo); s != nil {
			size += *s
		}
	}

	return resource.NewQuantity(size, resource.BinarySI)
}
