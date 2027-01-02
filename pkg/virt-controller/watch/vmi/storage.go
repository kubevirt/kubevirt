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
	"errors"
	"fmt"
	"sort"
	"strings"

	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	virtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/controller"
	backendstorage "kubevirt.io/kubevirt/pkg/storage/backend-storage"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/virt-controller/watch/common"
)

// addPVC handles the addition of a PVC, enqueuing affected VMIs.
func (c *Controller) addPVC(obj any) {
	pvc := obj.(*k8sv1.PersistentVolumeClaim)
	if pvc.DeletionTimestamp != nil {
		return
	}
	persistentStateFor, exists := pvc.Labels[backendstorage.PVCPrefix]
	if exists {
		vmiKey := controller.NamespacedKey(pvc.Namespace, persistentStateFor)
		c.pvcExpectations.CreationObserved(vmiKey)
		c.Queue.Add(vmiKey)
		return // The PVC is a backend-storage PVC, won't be listed by `c.listVMIsMatchingDV()`
	}
	// Declarative VMState PVCs carry an OwnerReference to the VM (or standalone VMI) instead.
	if _, exists := pvc.Labels[backendstorage.VMStateOwnerLabel]; exists {
		if controllerRef := v1.GetControllerOf(pvc); controllerRef != nil {
			vmiKey := controller.NamespacedKey(pvc.Namespace, controllerRef.Name)
			c.pvcExpectations.CreationObserved(vmiKey)
			c.Queue.Add(vmiKey)
			return
		}
	}
	vmis, err := c.listVMIsMatchingDV(pvc.Namespace, pvc.Name)
	if err != nil {
		return
	}
	for _, vmi := range vmis {
		log.Log.V(4).Object(pvc).Infof("PVC created for vmi %s", vmi.Name)
		c.enqueueVirtualMachine(vmi)
	}
}

// updatePVC handles updates to a PVC, enqueuing affected VMIs if capacity or requested size changes.
func (c *Controller) updatePVC(old, cur any) {
	curPVC := cur.(*k8sv1.PersistentVolumeClaim)
	oldPVC := old.(*k8sv1.PersistentVolumeClaim)
	if curPVC.ResourceVersion == oldPVC.ResourceVersion {
		// Periodic resync will send update events for all known PVCs.
		// Two different versions of the same PVC will always
		// have different RVs.
		return
	}
	if curPVC.DeletionTimestamp != nil {
		return
	}
	if equality.Semantic.DeepEqual(curPVC.Status.Capacity, oldPVC.Status.Capacity) &&
		equality.Semantic.DeepEqual(curPVC.Spec.Resources.Requests, oldPVC.Spec.Resources.Requests) {
		// We only do something when the capacity or the requested size changes.
		return
	}
	vmis, err := c.listVMIsMatchingDV(curPVC.Namespace, curPVC.Name)
	if err != nil {
		log.Log.Object(curPVC).Errorf("Error encountered getting VMIs for DataVolume: %v", err)
		return
	}
	for _, vmi := range vmis {
		log.Log.V(4).Object(curPVC).Infof("PVC updated for vmi %s", vmi.Name)
		c.enqueueVirtualMachine(vmi)
	}
}

// listVMIsMatchingDV finds all VMIs referencing a given DataVolume or PVC name.
func (c *Controller) listVMIsMatchingDV(namespace, dvName string) ([]*virtv1.VirtualMachineInstance, error) {
	// TODO - refactor if/when dv/pvc do not have the same name
	vmis := []*virtv1.VirtualMachineInstance{}
	for _, indexName := range []string{"dv", "pvc"} {
		objs, err := c.vmiIndexer.ByIndex(indexName, namespace+"/"+dvName)
		if err != nil {
			return nil, err
		}
		for _, obj := range objs {
			vmi := obj.(*virtv1.VirtualMachineInstance)
			vmis = append(vmis, vmi.DeepCopy())
		}
	}
	return vmis, nil
}

// handleBackendStorage manages backend storage PVC creation for the VMI.
func (c *Controller) handleBackendStorage(vmi *virtv1.VirtualMachineInstance) (string, common.SyncError) {
	key, err := controller.KeyFunc(vmi)
	if err != nil {
		return "", common.NewSyncError(err, controller.FailedBackendStorageCreateReason)
	}
	if !backendstorage.IsBackendStorageNeeded(vmi) {
		pvc := backendstorage.PVCForVMI(c.pvcIndexer, vmi)
		if pvc != nil {
			if err = c.backendStorage.DeletePVCForVMI(vmi, pvc.Name); err != nil {
				return "", common.NewSyncError(err, "Failed deleting backend storage")
			}
		}
		return "", nil
	}
	pvc := backendstorage.PVCForVMI(c.pvcIndexer, vmi)

	if backendstorage.HasDeclarativeVMState(&vmi.Spec) {
		return c.handleDeclarativeBackendStorage(vmi, key, pvc)
	}

	if pvc == nil {
		c.pvcExpectations.ExpectCreations(key, 1)
		if pvc, err = c.backendStorage.CreatePVCForVMI(vmi); err != nil {
			c.pvcExpectations.CreationObserved(key)
			return "", common.NewSyncError(err, controller.FailedBackendStorageCreateReason)
		}
	}
	return pvc.Name, nil
}

// handleDeclarativeBackendStorage resolves, creates, or adopts the VMState PVC for a declarative VMI.
func (c *Controller) handleDeclarativeBackendStorage(vmi *virtv1.VirtualMachineInstance, key string, pvc *k8sv1.PersistentVolumeClaim) (string, common.SyncError) {
	creating := pvc == nil && vmi.Spec.VirtualMachineState.Source == nil
	if creating {
		c.pvcExpectations.ExpectCreations(key, 1)
	}
	pvc, err := c.backendStorage.CreatePVCForVMI(vmi)
	if err != nil {
		if creating {
			c.pvcExpectations.CreationObserved(key)
		}
		if errors.Is(err, backendstorage.ErrVMStatePVCNotFound) {
			return "", common.NewSyncError(err, controller.VirtualMachineStatePVCNotFoundReason)
		}
		return "", common.NewSyncError(err, controller.FailedBackendStorageCreateReason)
	}
	if syncErr := c.acquireVMStateLock(vmi, pvc); syncErr != nil {
		return "", syncErr
	}
	return pvc.Name, nil
}

// acquireVMStateLock is an advisory lock blocking a second VM from starting against state a running one still holds.
func (c *Controller) acquireVMStateLock(vmi *virtv1.VirtualMachineInstance, pvc *k8sv1.PersistentVolumeClaim) common.SyncError {
	holder := pvc.Labels[backendstorage.VMStateInUseByLabel]
	if holder == string(vmi.UID) {
		return nil
	}
	if holder != "" && c.isVMStateHolderRunning(vmi.Namespace, holder) {
		return common.NewSyncError(
			fmt.Errorf("VirtualMachineState PVC %s is already in use by another running VirtualMachine", pvc.Name),
			controller.VirtualMachineStateInUseReason,
		)
	}
	if err := c.backendStorage.AcquireVMStateLock(pvc, string(vmi.UID)); err != nil {
		return common.NewSyncError(err, controller.FailedBackendStorageCreateReason)
	}
	return nil
}

// isVMStateHolderRunning reports whether a VMI with the given UID is still running in the namespace.
func (c *Controller) isVMStateHolderRunning(namespace, holderUID string) bool {
	for _, obj := range c.vmiIndexer.List() {
		other := obj.(*virtv1.VirtualMachineInstance)
		if other.Namespace != namespace || string(other.UID) != holderUID {
			continue
		}
		return !other.IsFinal() && other.DeletionTimestamp == nil
	}
	return false
}

func (c *Controller) processHotplugVolumeStatus(
	vmi *virtv1.VirtualMachineInstance,
	volumeName string,
	pvcName string,
	status *virtv1.VolumeStatus,
	attachmentPod *k8sv1.Pod,
) {
	statusCopy := status.DeepCopy()

	if statusCopy.HotplugVolume == nil {
		statusCopy.HotplugVolume = &virtv1.HotplugVolumeStatus{}
	}

	usePVCStatus := false

	if attachmentPod == nil {
		if statusCopy.Phase != virtv1.VolumeReady && !storagetypes.IsMountedDirectoryVolume(vmi, statusCopy) {
			statusCopy.HotplugVolume.AttachPodUID = ""
			// Volume is not hotplugged in VM and Pod is gone, or hasn't been created yet, check for the PVC associated with the volume to set phase and message
			usePVCStatus = true
		}
	} else {
		statusCopy.HotplugVolume.AttachPodName = attachmentPod.Name
		if len(attachmentPod.Status.ContainerStatuses) == 1 && attachmentPod.Status.ContainerStatuses[0].Ready {
			statusCopy.HotplugVolume.AttachPodUID = attachmentPod.UID
		} else {
			// Remove UID of old pod if a new one is available, but not yet ready
			statusCopy.HotplugVolume.AttachPodUID = ""
		}
		if canMoveToAttachedPhase(statusCopy.Phase) {
			statusCopy.Phase = virtv1.HotplugVolumeAttachedToNode
			log.Log.V(3).Infof("Setting phase %s for volume %s", statusCopy.Phase, volumeName)
			statusCopy.Message = fmt.Sprintf("Created hotplug attachment pod %s, for volume %s", attachmentPod.Name, volumeName)
			statusCopy.Reason = controller.SuccessfulCreatePodReason
			c.recorder.Event(vmi, k8sv1.EventTypeNormal, statusCopy.Reason, statusCopy.Message)
		}
		// Handle race condition where an unplugged volume was quickly re-attached.
		// The old attachment pod may still be cleaning up while the new one is created,
		// causing the new volume to inherit HotplugVolumeDetaching status from the previous
		// hotplug instead of being reset. We reset the phase based on PVC status so it can
		// properly transition through the normal attach flow on the next reconcile.
		if statusCopy.Phase == virtv1.HotplugVolumeDetaching {
			usePVCStatus = true
		}
	}

	if usePVCStatus {
		phase, reason, message := c.getVolumePhaseMessageReason(pvcName, vmi.Namespace)
		statusCopy.Phase = phase
		log.Log.V(3).Infof("Setting phase %s for volume %s", phase, volumeName)
		statusCopy.Message = message
		statusCopy.Reason = reason
	}

	*status = *statusCopy
}

func (c *Controller) processPVCInfo(status *virtv1.VolumeStatus, pvcName string, namespace string, isUtilityVolume bool) error {
	statusCopy := status.DeepCopy()

	pvcInterface, pvcExists, _ := c.pvcIndexer.GetByKey(fmt.Sprintf("%s/%s", namespace, pvcName))
	if pvcExists {
		pvc := pvcInterface.(*k8sv1.PersistentVolumeClaim)
		if isUtilityVolume && storagetypes.IsPVCBlock(pvc.Spec.VolumeMode) {
			statusCopy.Phase = virtv1.VolumePending
			statusCopy.Reason = controller.PVCNotReadyReason
			statusCopy.Message = fmt.Sprintf("Utility volume PVC %s must be filesystem mode, not block mode", pvcName)
			log.Log.Errorf("Utility volume %s references block mode PVC %s, but utility volumes require filesystem mode", statusCopy.Name, pvcName)
			*status = *statusCopy
			return nil
		}

		filesystemOverhead, err := c.getFilesystemOverhead(pvc)
		if err != nil {
			log.Log.Reason(err).Errorf("Failed to get filesystem overhead for PVC %s/%s", namespace, pvcName)
			return err
		}

		statusCopy.PersistentVolumeClaimInfo = &virtv1.PersistentVolumeClaimInfo{
			ClaimName:          pvc.Name,
			AccessModes:        pvc.Spec.AccessModes,
			VolumeMode:         pvc.Spec.VolumeMode,
			Capacity:           pvc.Status.Capacity,
			Requests:           pvc.Spec.Resources.Requests,
			Preallocated:       storagetypes.IsPreallocated(pvc.ObjectMeta.Annotations),
			FilesystemOverhead: &filesystemOverhead,
		}
	}

	*status = *statusCopy
	return nil
}

// updateVolumeStatus updates the VMI's VolumeStatus based on pod and volume state.
func (c *Controller) updateVolumeStatus(vmi *virtv1.VirtualMachineInstance, virtlauncherPod *k8sv1.Pod, dataVolumes []*cdiv1.DataVolume) error {
	oldStatus := vmi.Status.DeepCopy().VolumeStatus
	oldStatusMap := make(map[string]virtv1.VolumeStatus)
	for _, status := range oldStatus {
		oldStatusMap[status.Name] = status
	}

	hotplugVolumes := storagetypes.GetHotplugVolumes(vmi, virtlauncherPod)
	hotplugVolumesMap := make(map[string]*virtv1.Volume)
	for _, volume := range hotplugVolumes {
		hotplugVolumesMap[volume.Name] = volume
	}

	attachmentPods, err := controller.AttachmentPods(virtlauncherPod, c.podIndexer)
	if err != nil {
		return err
	}

	// Attachment pods only hold ready volumes, so a volume that is not ready yet must not keep the
	// others from matching theirs.
	readyHotplugVolumes := c.readyHotplugVolumes(vmi, hotplugVolumes, attachmentPods, dataVolumes)
	attachmentPod, _ := getActiveAndOldAttachmentPods(readyHotplugVolumes, attachmentPods)
	readyHotplugVolumeNames := sets.New[string]()
	for _, volume := range readyHotplugVolumes {
		readyHotplugVolumeNames.Insert(volume.Name)
	}
	attachmentPodFor := func(volumeName string) *k8sv1.Pod {
		if readyHotplugVolumeNames.Has(volumeName) {
			return attachmentPod
		}
		return nil
	}

	newStatus := make([]virtv1.VolumeStatus, 0)

	backendStoragePVC := backendstorage.PVCForVMI(c.pvcIndexer, vmi)
	if backendStoragePVC != nil {
		backendStorage, ok := oldStatusMap[backendstorage.VolumeName]
		if !ok {
			// TODO https://github.com/kubevirt/kubevirt/issues/17369
			// Fall back to the legacy volume name (the PVC name itself) used by older VMIs
			backendStorage, ok = oldStatusMap[backendStoragePVC.Name]
			if ok {
				backendStorage.Name = backendstorage.VolumeName
			}
		}
		if ok {
			newStatus = append(newStatus, backendStorage)
		}
	}

	for _, volume := range vmi.Spec.Volumes {
		status := virtv1.VolumeStatus{}
		if existingStatus, ok := oldStatusMap[volume.Name]; ok {
			status = existingStatus
		} else {
			status.Name = volume.Name
		}
		// Remove from map so I can detect existing volumes that have been removed from spec.
		delete(oldStatusMap, volume.Name)

		if volume.MemoryDump != nil && status.MemoryDumpVolume == nil {
			status.MemoryDumpVolume = &virtv1.DomainMemoryDumpInfo{
				ClaimName: volume.Name,
			}
		}
		pvcName := storagetypes.PVCNameFromVirtVolume(&volume)

		if _, ok := hotplugVolumesMap[volume.Name]; ok {
			c.processHotplugVolumeStatus(vmi, volume.Name, pvcName, &status, attachmentPodFor(volume.Name))
		}
		if volume.VolumeSource.PersistentVolumeClaim != nil || volume.VolumeSource.DataVolume != nil || volume.VolumeSource.MemoryDump != nil {
			err = c.processPVCInfo(&status, pvcName, vmi.Namespace, false)
			if err != nil {
				return err
			}
		}

		newStatus = append(newStatus, status)
	}

	for _, utilityVolume := range vmi.Spec.UtilityVolumes {
		status := virtv1.VolumeStatus{}
		if existingStatus, ok := oldStatusMap[utilityVolume.Name]; ok {
			status = existingStatus
		} else {
			status.Name = utilityVolume.Name
		}
		// Remove from map so we can detect volumes removed from spec
		delete(oldStatusMap, utilityVolume.Name)
		if utilityVolume.Type != nil && *utilityVolume.Type == virtv1.MemoryDump && status.MemoryDumpVolume == nil {
			status.MemoryDumpVolume = &virtv1.DomainMemoryDumpInfo{
				ClaimName: utilityVolume.ClaimName,
			}
		}
		c.processHotplugVolumeStatus(vmi, utilityVolume.Name, utilityVolume.ClaimName, &status, attachmentPodFor(utilityVolume.Name))
		err = c.processPVCInfo(&status, utilityVolume.ClaimName, vmi.Namespace, true)
		if err != nil {
			return err
		}
		newStatus = append(newStatus, status)
	}

	// We have updated the status of current volumes, but if a volume was removed, we want to keep that status, until there is no
	// associated pod, then remove it. Any statuses left in the map are statuses without a matching volume in the spec.
	for volumeName, status := range oldStatusMap {
		attachmentPod := findAttachmentPodByVolumeName(volumeName, attachmentPods)
		if attachmentPod != nil {
			status.HotplugVolume.AttachPodName = attachmentPod.Name
			status.HotplugVolume.AttachPodUID = attachmentPod.UID
			status.Phase = phaseForUnpluggedVolume(status.Phase)
			log.Log.V(3).Infof("Setting phase %s for volume %s", status.Phase, volumeName)
			if status.Phase == virtv1.HotplugVolumeDetaching && attachmentPod.DeletionTimestamp != nil {
				status.Message = fmt.Sprintf("Deleted hotplug attachment pod %s, for volume %s", attachmentPod.Name, volumeName)
				status.Reason = controller.SuccessfulDeletePodReason
				c.recorder.Event(vmi, k8sv1.EventTypeNormal, status.Reason, status.Message)
			}
			// If the pod exists, we keep the status.
			newStatus = append(newStatus, status)
		} else {
			log.Log.Object(vmi).V(3).Infof("Deleted status for volume %s", volumeName)
		}
	}

	sort.SliceStable(newStatus, func(i, j int) bool {
		return strings.Compare(newStatus[i].Name, newStatus[j].Name) == -1
	})
	vmi.Status.VolumeStatus = newStatus

	// Surface the backend-storage volume in its own status field, for both paths.
	vmi.Status.VirtualMachineStateVolume = nil
	for i := range newStatus {
		if backendstorage.IsBackendStorageVolume(newStatus[i]) {
			vmi.Status.VirtualMachineStateVolume = newStatus[i].DeepCopy()
			break
		}
	}
	return nil
}

func phaseForUnpluggedVolume(phase virtv1.VolumePhase) virtv1.VolumePhase {
	switch phase {
	case virtv1.VolumeReady:
		return virtv1.VolumeReady
	case virtv1.HotplugVolumeMounted:
		return virtv1.HotplugVolumeMounted
	}
	return virtv1.HotplugVolumeDetaching
}

// getVolumePhaseMessageReason determines the phase, reason, and message for a volume.
func (c *Controller) getVolumePhaseMessageReason(claimName string, namespace string) (virtv1.VolumePhase, string, string) {
	pvcInterface, pvcExists, _ := c.pvcIndexer.GetByKey(fmt.Sprintf("%s/%s", namespace, claimName))
	if !pvcExists {
		return virtv1.VolumePending, controller.FailedPvcNotFoundReason, fmt.Sprintf("PVC %s not found", claimName)
	}
	pvc := pvcInterface.(*k8sv1.PersistentVolumeClaim)
	if pvc.Status.Phase == k8sv1.ClaimPending {
		return virtv1.VolumePending, controller.PVCNotReadyReason, "PVC is in phase ClaimPending"
	} else if pvc.Status.Phase == k8sv1.ClaimBound {
		return virtv1.VolumeBound, controller.PVCNotReadyReason, "PVC is in phase Bound"
	}
	return virtv1.VolumePending, controller.PVCNotReadyReason, "PVC is in phase Lost"
}

// getFilesystemOverhead retrieves the filesystem overhead for a PVC.
func (c *Controller) getFilesystemOverhead(pvc *k8sv1.PersistentVolumeClaim) (virtv1.Percent, error) {
	cdiInstances := len(c.cdiStore.List())
	if cdiInstances != 1 {
		if cdiInstances > 1 {
			log.Log.V(3).Object(pvc).Reason(storagetypes.ErrMultipleCdiInstances).Infof(storagetypes.FSOverheadMsg)
		} else {
			log.Log.V(3).Object(pvc).Reason(storagetypes.ErrFailedToFindCdi).Infof(storagetypes.FSOverheadMsg)
		}
		return storagetypes.DefaultFSOverhead, nil
	}
	cdiConfigInterface, cdiConfigExists, err := c.cdiConfigStore.GetByKey(storagetypes.ConfigName)
	if !cdiConfigExists || err != nil {
		return "0", fmt.Errorf("Failed to find CDIConfig but CDI exists: %w", err)
	}
	cdiConfig, ok := cdiConfigInterface.(*cdiv1.CDIConfig)
	if !ok {
		return "0", fmt.Errorf("Failed to convert CDIConfig object %v to type CDIConfig", cdiConfigInterface)
	}
	return storagetypes.GetFilesystemOverhead(pvc.Spec.VolumeMode, pvc.Spec.StorageClassName, cdiConfig)
}

func (c *Controller) syncVolumesUpdate(vmi *virtv1.VirtualMachineInstance) {
	vmiConditions := controller.NewVirtualMachineInstanceConditionManager()
	condition := virtv1.VirtualMachineInstanceCondition{
		Type:               virtv1.VirtualMachineInstanceVolumesChange,
		LastTransitionTime: v1.Now(),
		Status:             k8sv1.ConditionTrue,
		Message:            "migrate volumes",
	}
	vmiConditions.UpdateCondition(vmi, &condition)
}

func (c *Controller) requireVolumesUpdate(vmi *virtv1.VirtualMachineInstance) bool {
	migrated := vmi.Status.MigratedVolumes
	if len(migrated) == 0 {
		return false
	}
	if controller.NewVirtualMachineInstanceConditionManager().HasCondition(vmi, virtv1.VirtualMachineInstanceVolumesChange) {
		return false
	}

	// Wait until every migrating volume references its destination.
	claims := storagetypes.GetPVCsFromVolumes(vmi.Spec.Volumes)
	for _, mv := range migrated {
		src, dst := mv.SourcePVCInfo, mv.DestinationPVCInfo
		if mv.VolumeName == "" || src == nil || dst == nil {
			return false
		}
		if src.ClaimName == "" || dst.ClaimName == "" {
			return false
		}
		// Decentralized migration initially records the same claim as both source
		// and destination on the source VMI. This must not trigger a volume update.
		if src.ClaimName == dst.ClaimName {
			return false
		}
		if claim, ok := claims[mv.VolumeName]; !ok || claim != dst.ClaimName {
			return false
		}
	}

	return true
}

// addVolumeStatusPatch appends patch operations for the storage-owned status fields:
// VolumeStatus and VirtualMachineStateVolume. Both are patched atomically so that
// an RWO backend-storage PVC handoff after migration keeps them consistent.
func addVolumeStatusPatch(patchSet *patch.PatchSet, oldVMI, newVMI *virtv1.VirtualMachineInstance) {
	if !equality.Semantic.DeepEqual(newVMI.Status.VolumeStatus, oldVMI.Status.VolumeStatus) {
		if oldVMI.Status.VolumeStatus == nil {
			patchSet.AddOption(patch.WithAdd("/status/volumeStatus", newVMI.Status.VolumeStatus))
		} else {
			patchSet.AddOption(
				patch.WithTest("/status/volumeStatus", oldVMI.Status.VolumeStatus),
				patch.WithReplace("/status/volumeStatus", newVMI.Status.VolumeStatus),
			)
		}
		log.Log.V(3).Object(oldVMI).Infof("Patching Volume Status")
	}

	if !equality.Semantic.DeepEqual(newVMI.Status.VirtualMachineStateVolume, oldVMI.Status.VirtualMachineStateVolume) {
		const stateVolumePath = "/status/virtualMachineStateVolume"
		switch {
		case oldVMI.Status.VirtualMachineStateVolume == nil:
			patchSet.AddOption(patch.WithAdd(stateVolumePath, newVMI.Status.VirtualMachineStateVolume))
		case newVMI.Status.VirtualMachineStateVolume == nil:
			patchSet.AddOption(
				patch.WithTest(stateVolumePath, oldVMI.Status.VirtualMachineStateVolume),
				patch.WithRemove(stateVolumePath),
			)
		default:
			patchSet.AddOption(
				patch.WithTest(stateVolumePath, oldVMI.Status.VirtualMachineStateVolume),
				patch.WithReplace(stateVolumePath, newVMI.Status.VirtualMachineStateVolume),
			)
		}
		log.Log.V(3).Object(oldVMI).Infof("Patching VirtualMachineStateVolume")
	}
}
