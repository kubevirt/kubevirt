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

package snapshot

import (
	"context"
	"fmt"
	"strings"
	"time"

	vsv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	kubevirtv1 "kubevirt.io/api/core/v1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
	"kubevirt.io/client-go/log"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/controller"
	metrics "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-controller"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/storage/snapshotoverlay"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	storageutils "kubevirt.io/kubevirt/pkg/storage/utils"
)

const (
	vmSnapshotFinalizer = "snapshot.kubevirt.io/vmsnapshot-protection"

	vmSnapshotContentFinalizer = "snapshot.kubevirt.io/vmsnapshotcontent-protection"

	snapshotSourceNameLabel = "snapshot.kubevirt.io/source-vm-name"

	snapshotSourceNamespaceLabel = "snapshot.kubevirt.io/source-vm-namespace"

	defaultVolumeSnapshotClassAnnotation = "snapshot.storage.kubernetes.io/is-default-class"

	vmSnapshotContentCreateEvent = "SuccessfulVirtualMachineSnapshotContentCreate"

	volumeSnapshotCreateEvent = "SuccessfulVolumeSnapshotCreate"

	volumeSnapshotMissingEvent = "VolumeSnapshotMissing"

	vmSnapshotDeadlineExceededError = "snapshot deadline exceeded"

	vmSnapshotOverlaysGoneEarlyError = "the overlays were gone before the snapshot completed"

	vmSnapshotUnsupportedModeError = "unsupported snapshotMode"

	overlayScratchFinalizer = storagetypes.OverlayProtectionFinalizer

	scratchPVCCreateEvent = "SuccessfulOverlayScratchVolumeCreate"

	overlayCommitFailedEvent = "OverlayCommitFailed"

	overlaysMissingEvent = "SnapshotOverlaysMissing"

	snapshotRetryInterval = 5 * time.Second

	contentDeletionInterval = 5 * time.Second
)

// Indication messages
var snapshotIndicationMessages = map[snapshotv1.Indication]string{
	snapshotv1.VMSnapshotOnlineSnapshotIndication:  "Snapshot taken while the VM was running. Consistency depends on guest-agent quiescing.",
	snapshotv1.VMSnapshotGuestAgentIndication:      "Guest agent was active and attempted to quiesce the filesystem for application consistency.",
	snapshotv1.VMSnapshotNoGuestAgentIndication:    "Guest agent was not available. Snapshot is crash-consistent and may not be application-consistent.",
	snapshotv1.VMSnapshotQuiesceTimeoutIndication:  "Guest agent quiesced the filesystem, but the freeze window timed out before completion. Snapshot is crash-consistent and may not be application-consistent.",
	snapshotv1.VMSnapshotPausedIndication:          "Snapshot taken while the VM was paused. Snapshot is crash-consistent and may not be application-consistent.",
	snapshotv1.VMSnapshotPartialSnapshotIndication: "Not all snapshotable volumes were included in the snapshot. Check status.snapshotVolumes for excluded volumes and VM VolumeSnapshotStatus for details.",
}

func VmSnapshotReady(vmSnapshot *snapshotv1.VirtualMachineSnapshot) bool {
	return vmSnapshot.Status != nil && vmSnapshot.Status.ReadyToUse != nil && *vmSnapshot.Status.ReadyToUse
}

func vmSnapshotContentCreated(vmSnapshotContent *snapshotv1.VirtualMachineSnapshotContent) bool {
	return vmSnapshotContent.Status != nil && vmSnapshotContent.Status.CreationTime != nil
}

func vmSnapshotContentReady(vmSnapshotContent *snapshotv1.VirtualMachineSnapshotContent) bool {
	return vmSnapshotContent.Status != nil && vmSnapshotContent.Status.ReadyToUse != nil && *vmSnapshotContent.Status.ReadyToUse
}

func vmSnapshotError(vmSnapshot *snapshotv1.VirtualMachineSnapshot) *snapshotv1.Error {
	if vmSnapshot != nil && vmSnapshot.Status != nil && vmSnapshot.Status.Error != nil {
		return vmSnapshot.Status.Error
	}
	return nil
}

func vmSnapshotFailed(vmSnapshot *snapshotv1.VirtualMachineSnapshot) bool {
	return vmSnapshot != nil && vmSnapshot.Status != nil && vmSnapshot.Status.Phase == snapshotv1.Failed
}

func vmSnapshotSucceeded(vmSnapshot *snapshotv1.VirtualMachineSnapshot) bool {
	return vmSnapshot.Status != nil && vmSnapshot.Status.Phase == snapshotv1.Succeeded
}

func vmSnapshotProgressing(vmSnapshot *snapshotv1.VirtualMachineSnapshot) bool {
	return !vmSnapshotFailed(vmSnapshot) && !vmSnapshotSucceeded(vmSnapshot)
}

func deleteContentPolicy(vmSnapshot *snapshotv1.VirtualMachineSnapshot) bool {
	return vmSnapshot.Spec.DeletionPolicy == nil ||
		*vmSnapshot.Spec.DeletionPolicy == snapshotv1.VirtualMachineSnapshotContentDelete
}

func shouldDeleteContent(vmSnapshot *snapshotv1.VirtualMachineSnapshot, content *snapshotv1.VirtualMachineSnapshotContent) bool {
	return deleteContentPolicy(vmSnapshot) || !vmSnapshotContentReady(content)
}

func vmSnapshotContentDeleting(content *snapshotv1.VirtualMachineSnapshotContent) bool {
	return content != nil && content.DeletionTimestamp != nil
}

func vmSnapshotDeleting(vmSnapshot *snapshotv1.VirtualMachineSnapshot) bool {
	return vmSnapshot != nil && vmSnapshot.DeletionTimestamp != nil
}

func vmSnapshotTerminating(vmSnapshot *snapshotv1.VirtualMachineSnapshot) bool {
	return vmSnapshotDeleting(vmSnapshot) || vmSnapshotDeadlineExceeded(vmSnapshot)
}

func contentDeletedIfNeeded(vmSnapshot *snapshotv1.VirtualMachineSnapshot, content *snapshotv1.VirtualMachineSnapshotContent) bool {
	return content == nil || !shouldDeleteContent(vmSnapshot, content)
}

// can unlock source either if the snapshot was completed or if snapshot deleted/exceeded deadline and the content is deleted if it should be
func canUnlockSource(vmSnapshot *snapshotv1.VirtualMachineSnapshot, content *snapshotv1.VirtualMachineSnapshotContent) bool {
	return !vmSnapshotProgressing(vmSnapshot) ||
		(vmSnapshotTerminating(vmSnapshot) && contentDeletedIfNeeded(vmSnapshot, content))
}

func vmSnapshotDeadlineExceeded(vmSnapshot *snapshotv1.VirtualMachineSnapshot) bool {
	if vmSnapshotFailed(vmSnapshot) {
		return true
	}
	if !vmSnapshotProgressing(vmSnapshot) {
		return false
	}
	return timeUntilDeadline(vmSnapshot) < 0
}

func (ctrl *VMSnapshotController) vmSnapshotFailure(
	vmSnapshot *snapshotv1.VirtualMachineSnapshot,
	content *snapshotv1.VirtualMachineSnapshotContent,
) (reason string, failed bool, err error) {
	if vmSnapshotFailed(vmSnapshot) {
		// Failed is sticky: report what it failed with rather than deriving a new reason
		for _, condition := range vmSnapshot.Status.Conditions {
			if condition.Type == snapshotv1.ConditionFailure {
				return condition.Reason, true, nil
			}
		}
		return vmSnapshotDeadlineExceededError, true, nil
	}

	if vmSnapshotDeadlineExceeded(vmSnapshot) {
		return vmSnapshotDeadlineExceededError, true, nil
	}

	// A mode this version does not know about is not Direct, and must not
	// quietly become a crash-consistent snapshot
	if mode := snapshotMode(vmSnapshot); !supportedSnapshotMode(mode) {
		return fmt.Sprintf("%s %q", vmSnapshotUnsupportedModeError, mode), true, nil
	}

	if !vmSnapshotProgressing(vmSnapshot) {
		return "", false, nil
	}

	// External mode is over once the overlays are gone, whatever the deadline says
	goneEarly, err := ctrl.overlaysGoneEarly(content)
	if err != nil || !goneEarly {
		return "", false, err
	}

	return vmSnapshotOverlaysGoneEarlyError, true, nil
}

// vmSnapshotBlocker returns what last kept an unfinished snapshot from progressing.
// It is empty if status.error is set, since that outlives the failure on its own.
func vmSnapshotBlocker(vmSnapshot *snapshotv1.VirtualMachineSnapshot) string {
	if !vmSnapshotProgressing(vmSnapshot) || vmSnapshotError(vmSnapshot) != nil {
		return ""
	}
	for _, condition := range vmSnapshot.Status.Conditions {
		if condition.Type == snapshotv1.ConditionProgressing && condition.Status == corev1.ConditionFalse {
			return condition.Reason
		}
	}
	return ""
}

func GetVMSnapshotContentName(vmSnapshot *snapshotv1.VirtualMachineSnapshot) string {
	if vmSnapshot.Status != nil && vmSnapshot.Status.VirtualMachineSnapshotContentName != nil {
		return *vmSnapshot.Status.VirtualMachineSnapshotContentName
	}

	return fmt.Sprintf("%s-%s", "vmsnapshot-content", vmSnapshot.UID)
}

func translateError(e *vsv1.VolumeSnapshotError) *snapshotv1.Error {
	if e == nil {
		return nil
	}

	return &snapshotv1.Error{
		Message: e.Message,
		Time:    e.Time,
	}
}

func (ctrl *VMSnapshotController) updateVMSnapshot(vmSnapshot *snapshotv1.VirtualMachineSnapshot) (time.Duration, error) {
	log.Log.V(3).Infof("Updating VirtualMachineSnapshot %s/%s", vmSnapshot.Namespace, vmSnapshot.Name)
	var retry time.Duration

	source, err := ctrl.getSnapshotSource(vmSnapshot)
	if err != nil {
		return 0, err
	}

	content, err := ctrl.getContent(vmSnapshot)
	if err != nil {
		return 0, err
	}
	if snapshotMode(vmSnapshot) == snapshotv1.SnapshotModeExternal && source != nil && source.Deleting() {
		return ctrl.cleanupDeletingSource(vmSnapshot, content, source)
	}
	if source != nil && snapshotoverlay.HasUncommittedOverlays(source.VirtualMachine()) {
		return ctrl.settleInterruptedSource(vmSnapshot, content, source)
	}

	terminating := vmSnapshotTerminating(vmSnapshot)
	if !terminating {
		vmSnapshot, err = ctrl.addSnapshotFinalizer(vmSnapshot)
		if err != nil {
			return 0, err
		}
	}

	externalCleanupPending := false
	if content != nil && externalMode(content) {
		scratch, err := ctrl.getScratchPVC(content)
		if err != nil {
			return 0, err
		}
		vmi, err := ctrl.getSourceVMI(content)
		if err != nil {
			return 0, err
		}
		externalCleanupPending = scratch != nil || !scratchVolumeDetached(vmi, content)
		if externalCleanupPending {
			retry = snapshotRetryInterval
		}
	}

	canRemoveFinalizer := true
	// Make sure status is initialized before doing anything
	if vmSnapshot.Status != nil {
		if source != nil {
			// updateSnapshotStatus fails an unsupported mode, do no work for it here
			if vmSnapshotProgressing(vmSnapshot) && !terminating && supportedSnapshotMode(snapshotMode(vmSnapshot)) {
				// A snapshot of its own makes its own overlays. Anything else
				// on them belongs to a snapshot still running, and that window
				// always closes, so wait rather than fail.
				if content == nil && ctrl.sourceOnOverlays(vmSnapshot) {
					return snapshotRetryInterval, nil
				}

				// attempt to lock source
				// if fails will attempt again when source is updated
				if !source.Locked() {
					locked, err := source.Lock()
					if err != nil {
						return 0, err
					}

					log.Log.V(3).Infof("Attempt to lock source returned: %t", locked)

					retry = snapshotRetryInterval
				} else {
					// create content if does not exist
					if content == nil {
						if err := ctrl.createContent(vmSnapshot); err != nil {
							return 0, err
						}
					}
				}
				canRemoveFinalizer = false
			} else {
				if !externalCleanupPending && canUnlockSource(vmSnapshot, content) {
					if _, err := source.Unlock(); err != nil {
						return 0, err
					}
				}
				canRemoveFinalizer = !source.Locked()
			}
		}
	}

	if externalCleanupPending {
		canRemoveFinalizer = false
	}

	if terminating && content != nil {
		// Delete content if that's the policy or if the snapshot
		// is marked to be deleted and the content is not ready yet
		// - no point of keeping an unready content
		if shouldDeleteContent(vmSnapshot, content) {
			log.Log.V(2).Infof("Deleting vmsnapshotcontent %s/%s", content.Namespace, content.Name)

			err = ctrl.Client.VirtualMachineSnapshotContent(vmSnapshot.Namespace).Delete(context.Background(), content.Name, metav1.DeleteOptions{})
			if err != nil && !k8serrors.IsNotFound(err) {
				return 0, err
			}
		} else {
			log.Log.V(2).Infof("NOT deleting vmsnapshotcontent %s/%s", content.Namespace, content.Name)
		}
	}

	vmSnapshot, err = ctrl.updateSnapshotStatus(vmSnapshot, source)
	if err != nil {
		return 0, err
	}

	if vmSnapshotDeleting(vmSnapshot) && canRemoveFinalizer {
		vmSnapshot, err = ctrl.removeSnapshotFinalizer(vmSnapshot)
		if err != nil {
			return 0, err
		}
	}

	if retry == 0 {
		return timeUntilDeadline(vmSnapshot), nil
	}

	return retry, nil
}

func (ctrl *VMSnapshotController) unfreezeSource(vmSnapshot *snapshotv1.VirtualMachineSnapshot) error {
	if vmSnapshot == nil {
		return nil
	}
	source, err := ctrl.getSnapshotSource(vmSnapshot)
	if err != nil {
		return err
	}

	if source != nil {
		if err := source.Unfreeze(); err != nil {
			return err
		}
	}
	return nil
}

func generateFinalizerPatch(test, replace []string) ([]byte, error) {
	return patch.New(
		patch.WithTest("/metadata/finalizers", test),
		patch.WithReplace("/metadata/finalizers", replace),
	).GeneratePayload()
}

func (ctrl *VMSnapshotController) addSnapshotFinalizer(snapshot *snapshotv1.VirtualMachineSnapshot) (*snapshotv1.VirtualMachineSnapshot, error) {
	if controller.HasFinalizer(snapshot, vmSnapshotFinalizer) {
		return snapshot, nil
	}

	cpy := snapshot.DeepCopy()
	controller.AddFinalizer(cpy, vmSnapshotFinalizer)

	patch, err := generateFinalizerPatch(snapshot.Finalizers, cpy.Finalizers)
	if err != nil {
		return snapshot, err
	}

	return ctrl.Client.VirtualMachineSnapshot(cpy.Namespace).Patch(context.Background(), cpy.Name, types.JSONPatchType, patch, metav1.PatchOptions{})
}

func (ctrl *VMSnapshotController) removeSnapshotFinalizer(snapshot *snapshotv1.VirtualMachineSnapshot) (*snapshotv1.VirtualMachineSnapshot, error) {
	if !controller.HasFinalizer(snapshot, vmSnapshotFinalizer) {
		return snapshot, nil
	}

	cpy := snapshot.DeepCopy()
	controller.RemoveFinalizer(cpy, vmSnapshotFinalizer)

	patch, err := generateFinalizerPatch(snapshot.Finalizers, cpy.Finalizers)
	if err != nil {
		return snapshot, err
	}

	return ctrl.Client.VirtualMachineSnapshot(cpy.Namespace).Patch(context.Background(), cpy.Name, types.JSONPatchType, patch, metav1.PatchOptions{})
}

func (ctrl *VMSnapshotController) removeContentFinalizer(content *snapshotv1.VirtualMachineSnapshotContent) (*snapshotv1.VirtualMachineSnapshotContent, error) {
	if !controller.HasFinalizer(content, vmSnapshotContentFinalizer) {
		return content, nil
	}

	cpy := content.DeepCopy()
	controller.RemoveFinalizer(cpy, vmSnapshotContentFinalizer)

	patch, err := generateFinalizerPatch(content.Finalizers, cpy.Finalizers)
	if err != nil {
		return content, err
	}

	return ctrl.Client.VirtualMachineSnapshotContent(cpy.Namespace).Patch(context.Background(), cpy.Name, types.JSONPatchType, patch, metav1.PatchOptions{})
}

func (ctrl *VMSnapshotController) updateVMSnapshotContent(content *snapshotv1.VirtualMachineSnapshotContent) (time.Duration, error) {
	log.Log.V(3).Infof("Updating VirtualMachineSnapshotContent %s/%s", content.Namespace, content.Name)

	var volumeSnapshotStatus []snapshotv1.VolumeSnapshotStatus
	var deletedSnapshots, skippedSnapshots []string
	var sourcePrepared bool

	vmSnapshot, err := ctrl.getVMSnapshot(content)
	if err != nil {
		return 0, err
	}
	if vmSnapshot != nil && snapshotMode(vmSnapshot) == snapshotv1.SnapshotModeExternal {
		source, err := ctrl.getSnapshotSource(vmSnapshot)
		if err != nil {
			return 0, err
		}
		if source != nil && (source.Deleting() || snapshotoverlay.HasUncommittedOverlays(source.VirtualMachine())) {
			// The snapshot worker settles capture before unlocking the source.
			// Do not start another capture during deletion or manual recovery.
			return snapshotRetryInterval, nil
		}
	}

	externalContentDeleting := externalMode(content) && vmSnapshotContentDeleting(content)
	if vmSnapshot == nil || vmSnapshotTerminating(vmSnapshot) || externalContentDeleting {
		if externalMode(content) {
			// the content keeps its finalizer until the overlays are merged
			done, err := ctrl.cleanupOverlays(content)
			if err != nil {
				return 0, err
			}
			if !done {
				return snapshotRetryInterval, nil
			}
		}

		err = ctrl.unfreezeSource(vmSnapshot)
		if err != nil {
			log.Log.Warningf("Failed to unfreeze source for snapshot content %s/%s: %+v",
				content.Namespace, content.Name, err)
		}
		content, err = ctrl.removeContentFinalizer(content)
		if err != nil {
			return 0, err
		}

		if vmSnapshot != nil && shouldDeleteContent(vmSnapshot, content) {
			return 0, nil
		}
	}

	if vmSnapshotContentDeleting(content) {
		log.Log.V(3).Infof("Content deleting %s/%s", content.Namespace, content.Name)
		return contentDeletionInterval, nil

	}
	contentCpy := content.DeepCopy()
	if contentCpy.Status == nil {
		contentCpy.Status = &snapshotv1.VirtualMachineSnapshotContentStatus{}
	}

	// recorded before anything external exists, so the scratch volume stays
	// identifiable once the VMSnapshot is gone
	if contentCpy.Status.SnapshotMode == nil && snapshotMode(vmSnapshot) == snapshotv1.SnapshotModeExternal {
		contentCpy.Status.SnapshotMode = pointer.P(snapshotv1.SnapshotModeExternal)
		return 0, ctrl.updateVmSnapshotContentStatus(content, contentCpy)
	}

	contentCreated := vmSnapshotContentCreated(content)

	for _, volumeBackup := range content.Spec.VolumeBackups {
		if volumeBackup.VolumeSnapshotName == nil {
			continue
		}

		vsName := *volumeBackup.VolumeSnapshotName

		volumeSnapshot, err := ctrl.GetVolumeSnapshot(content.Namespace, vsName)
		if err != nil {
			return 0, err
		}

		if volumeSnapshot == nil {
			// check if content was created and snapshot was deleted
			if contentCreated {
				log.Log.Warningf("VolumeSnapshot %s no longer exists", vsName)
				ctrl.Recorder.Eventf(
					content,
					corev1.EventTypeWarning,
					volumeSnapshotMissingEvent,
					"VolumeSnapshot %s no longer exists",
					vsName,
				)
				deletedSnapshots = append(deletedSnapshots, vsName)
				continue
			}

			if vmSnapshot == nil || vmSnapshotDeleting(vmSnapshot) {
				log.Log.V(3).Infof("Not creating snapshot %s because vm snapshot is deleted", vsName)
				skippedSnapshots = append(skippedSnapshots, vsName)
				continue
			}

			if !sourcePrepared {
				if externalMode(content) {
					if requeue, err := ctrl.prepareOverlays(vmSnapshot, content, contentCpy); requeue > 0 || err != nil {
						return requeue, err
					}
				} else {
					source, err := ctrl.getSnapshotSource(vmSnapshot)
					if err != nil {
						return 0, err
					}

					if source == nil {
						return 0, fmt.Errorf("unable to get snapshot source")
					}

					if err := source.Freeze(); err != nil {
						contentCpy.Status.Error = &snapshotv1.Error{
							Time:    currentTime(),
							Message: pointer.P(err.Error()),
						}
						contentCpy.Status.ReadyToUse = pointer.P(false)
						// Retry again in 5 seconds
						return 5 * time.Second, ctrl.updateVmSnapshotContentStatus(content, contentCpy)
					}

					// assuming that VM is frozen once Freeze() returns
					// which should be the case
					// if Freeze() were async, we'd have to return
					// and only continue when source.Frozen() == true
				}

				sourcePrepared = true
			}

			volumeSnapshot, err = ctrl.createVolumeSnapshot(content, volumeBackup)
			if err != nil && externalMode(content) {
				// The guest runs on its overlays meanwhile, so retry as soon as the
				// cause may have cleared rather than backing off
				return snapshotRetryInterval, err
			}
			if err != nil {
				return 0, err
			}
		}

		vss := snapshotv1.VolumeSnapshotStatus{
			VolumeSnapshotName: volumeSnapshot.Name,
		}

		if volumeSnapshot.Status != nil {
			vss.ReadyToUse = volumeSnapshot.Status.ReadyToUse
			vss.CreationTime = volumeSnapshot.Status.CreationTime
			vss.Error = translateError(volumeSnapshot.Status.Error)
		}

		volumeSnapshotStatus = append(volumeSnapshotStatus, vss)
	}

	created, ready := true, true
	errorMessage := ""

	if len(deletedSnapshots) > 0 {
		created, ready = false, false
		errorMessage = fmt.Sprintf("VolumeSnapshots (%s) missing", strings.Join(deletedSnapshots, ","))
	} else if len(skippedSnapshots) > 0 {
		created, ready = false, false
		errorMessage = fmt.Sprintf("VolumeSnapshots (%s) skipped because vm snapshot is deleted", strings.Join(skippedSnapshots, ","))
	} else {
		for _, vss := range volumeSnapshotStatus {
			if vss.CreationTime == nil {
				created = false
			}
			if vss.ReadyToUse == nil || !*vss.ReadyToUse {
				ready = false
			}
			if vss.Error != nil && vss.Error.Message != nil {
				errorMessage = fmt.Sprintf("VolumeSnapshot %s error: %s", vss.VolumeSnapshotName, *vss.Error.Message)
				break
			}
		}
	}

	// External mode sets creationTime in commitOverlays instead: it has to mean
	// the base images were untouched when the last VolumeSnapshot read them
	if created && contentCpy.Status.CreationTime == nil && !externalMode(content) {
		contentCpy.Status.CreationTime = currentTime()

		err = ctrl.unfreezeSource(vmSnapshot)
		if err != nil {
			if strings.Contains(err.Error(), VSSFreezeLimitReached) {
				contentCpy.Status.CreationTime = nil
				contentCpy.Status.Error = &snapshotv1.Error{
					Time:    currentTime(),
					Message: pointer.P(err.Error()),
				}
				return 5 * time.Second, ctrl.updateVmSnapshotContentStatus(content, contentCpy)
			}
			return 0, err
		}
	}

	if errorMessage != "" && !ready {
		if shouldUpdateError(contentCpy, errorMessage) {
			contentCpy.Status.Error = &snapshotv1.Error{
				Time:    currentTime(),
				Message: &errorMessage,
			}
		}
	} else if errorMessage == "" {
		contentCpy.Status.Error = nil
	}

	contentCpy.Status.VolumeSnapshotStatus = volumeSnapshotStatus

	var requeue time.Duration
	if externalMode(content) {
		var captured bool
		requeue, captured, err = ctrl.commitOverlays(content, ready)
		if err != nil {
			return 0, err
		}

		if (captured || len(volumeSnapshotStatus) == 0) && contentCpy.Status.CreationTime == nil {
			contentCpy.Status.CreationTime = currentTime()
		}
		ready = ready && contentCpy.Status.CreationTime != nil
	}
	contentCpy.Status.ReadyToUse = &ready

	return requeue, ctrl.updateVmSnapshotContentStatus(content, contentCpy)
}

func shouldUpdateError(contentCpy *snapshotv1.VirtualMachineSnapshotContent, errorMessage string) bool {
	return contentCpy.Status.Error == nil || contentCpy.Status.Error.Message == nil || *contentCpy.Status.Error.Message != errorMessage
}

func (ctrl *VMSnapshotController) updateVmSnapshotContentStatus(oldContent, newContent *snapshotv1.VirtualMachineSnapshotContent) error {
	if !equality.Semantic.DeepEqual(oldContent.Status, newContent.Status) {
		if _, err := ctrl.Client.VirtualMachineSnapshotContent(newContent.Namespace).UpdateStatus(context.Background(), newContent, metav1.UpdateOptions{}); err != nil {
			return err
		}
	}

	return nil
}

func (ctrl *VMSnapshotController) createVolumeSnapshot(
	content *snapshotv1.VirtualMachineSnapshotContent,
	volumeBackup snapshotv1.VolumeBackup,
) (*vsv1.VolumeSnapshot, error) {
	log.Log.Infof("Attempting to create VolumeSnapshot %s", *volumeBackup.VolumeSnapshotName)

	sc := volumeBackup.PersistentVolumeClaim.Spec.StorageClassName
	if sc == nil {
		return nil, fmt.Errorf("%s/%s VolumeSnapshot requested but no storage class",
			content.Namespace, volumeBackup.PersistentVolumeClaim.Name)
	}

	volumeSnapshotClass, err := ctrl.getVolumeSnapshotClassName(*sc)
	if err != nil || volumeSnapshotClass == "" {
		log.Log.Warningf("Couldn't find VolumeSnapshotClass for %s", *sc)
		return nil, err
	}

	t := true
	snapshot := &vsv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name: *volumeBackup.VolumeSnapshotName,
			Labels: map[string]string{
				snapshotSourceNameLabel:      content.Spec.Source.VirtualMachine.Name,
				snapshotSourceNamespaceLabel: content.Spec.Source.VirtualMachine.Namespace,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         snapshotv1.SchemeGroupVersion.String(),
					Kind:               "VirtualMachineSnapshotContent",
					Name:               content.Name,
					UID:                content.UID,
					Controller:         &t,
					BlockOwnerDeletion: &t,
				},
			},
		},
		Spec: vsv1.VolumeSnapshotSpec{
			Source: vsv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: &volumeBackup.PersistentVolumeClaim.Name,
			},
			VolumeSnapshotClassName: &volumeSnapshotClass,
		},
	}

	volumeSnapshot, err := ctrl.Client.KubernetesSnapshotClient().SnapshotV1().
		VolumeSnapshots(content.Namespace).
		Create(context.Background(), snapshot, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}

	ctrl.Recorder.Eventf(
		content,
		corev1.EventTypeNormal,
		volumeSnapshotCreateEvent,
		"Successfully created VolumeSnapshot %s",
		snapshot.Name,
	)

	return volumeSnapshot, nil
}

func (ctrl *VMSnapshotController) getSnapshotSource(vmSnapshot *snapshotv1.VirtualMachineSnapshot) (snapshotSource, error) {
	switch vmSnapshot.Spec.Source.Kind {
	case "VirtualMachine":
		vm, err := ctrl.getVM(vmSnapshot)
		if err != nil {
			return nil, err
		}

		if vm == nil {
			return nil, nil
		}
		vmSource := &vmSnapshotSource{
			vm:         vm,
			snapshot:   vmSnapshot,
			controller: ctrl,
		}

		if err := vmSource.UpdateSourceState(); err != nil {
			return nil, err
		}
		return vmSource, nil
	}

	return nil, fmt.Errorf("unknown source %+v", vmSnapshot.Spec.Source)
}

func (ctrl *VMSnapshotController) createContent(vmSnapshot *snapshotv1.VirtualMachineSnapshot) error {
	source, err := ctrl.getSnapshotSource(vmSnapshot)
	if err != nil {
		return err
	}

	var volumeBackups []snapshotv1.VolumeBackup
	pvcs, err := source.PersistentVolumeClaims()
	if err != nil {
		return err
	}
	for volumeName, pvcName := range pvcs {
		pvc, err := ctrl.getSnapshotPVC(vmSnapshot.Namespace, pvcName)
		if err != nil {
			return err
		}

		if pvc == nil {
			log.Log.Warningf("No snapshot PVC for %s/%s", vmSnapshot.Namespace, pvcName)
			continue
		}

		volumeSnapshotName := fmt.Sprintf("vmsnapshot-%s-volume-%s", vmSnapshot.UID, volumeName)
		vb := snapshotv1.VolumeBackup{
			VolumeName: volumeName,
			PersistentVolumeClaim: snapshotv1.PersistentVolumeClaim{
				ObjectMeta: *getSimplifiedMetaObject(pvc.ObjectMeta),
				Spec:       *pvc.Spec.DeepCopy(),
			},
			VolumeSnapshotName: &volumeSnapshotName,
		}

		volumeBackups = append(volumeBackups, vb)
	}

	sourceSpec, err := source.Spec()
	if err != nil {
		return err
	}
	content := &snapshotv1.VirtualMachineSnapshotContent{
		ObjectMeta: metav1.ObjectMeta{
			Name:       GetVMSnapshotContentName(vmSnapshot),
			Namespace:  vmSnapshot.Namespace,
			Finalizers: []string{vmSnapshotContentFinalizer},
		},
		Spec: snapshotv1.VirtualMachineSnapshotContentSpec{
			VirtualMachineSnapshotName: &vmSnapshot.Name,
			Source:                     sourceSpec,
			VolumeBackups:              volumeBackups,
		},
	}

	_, err = ctrl.Client.VirtualMachineSnapshotContent(content.Namespace).Create(context.Background(), content, metav1.CreateOptions{})
	if err != nil && !k8serrors.IsAlreadyExists(err) {
		return err
	}

	ctrl.Recorder.Eventf(
		vmSnapshot,
		corev1.EventTypeNormal,
		vmSnapshotContentCreateEvent,
		"Successfully created VirtualMachineSnapshotContent %s",
		content.Name,
	)

	return nil
}

func (ctrl *VMSnapshotController) getSnapshotPVC(namespace, volumeName string) (*corev1.PersistentVolumeClaim, error) {
	obj, exists, err := ctrl.PVCInformer.GetStore().GetByKey(cacheKeyFunc(namespace, volumeName))
	if err != nil {
		return nil, err
	}

	if !exists {
		return nil, nil
	}

	pvc := obj.(*corev1.PersistentVolumeClaim).DeepCopy()

	if pvc.Status.Phase != corev1.ClaimBound {
		log.Log.Warningf("Unbound PVC %s/%s", pvc.Namespace, pvc.Name)
		return nil, nil
	}

	if pvc.Spec.StorageClassName == nil {
		log.Log.Warningf("No storage class for PVC %s/%s", pvc.Namespace, pvc.Name)
		return nil, nil
	}

	volumeSnapshotClass, err := ctrl.getVolumeSnapshotClassName(*pvc.Spec.StorageClassName)
	if err != nil {
		return nil, err
	}

	if volumeSnapshotClass != "" {
		return pvc, nil
	}

	log.Log.Warningf("No VolumeSnapshotClass for %s", *pvc.Spec.StorageClassName)

	return nil, nil
}

func (ctrl *VMSnapshotController) getVolumeSnapshotClassName(storageClassName string) (string, error) {
	obj, exists, err := ctrl.StorageClassInformer.GetStore().GetByKey(storageClassName)
	if !exists || err != nil {
		return "", err
	}

	storageClass := obj.(*storagev1.StorageClass).DeepCopy()

	obj, exists, err = ctrl.StorageProfileInformer.GetStore().GetByKey(storageClassName)
	if err != nil {
		return "", err
	}
	if exists {
		storageProfile := obj.(*cdiv1.StorageProfile)
		defaultSCSnapClass := storageProfile.Status.SnapshotClass
		if defaultSCSnapClass != nil && *defaultSCSnapClass != "" {
			if vsc, err := ctrl.getVolumeSnapshotClass(*defaultSCSnapClass); err != nil || vsc == nil {
				return "", err
			}

			return *defaultSCSnapClass, nil
		}
	}

	var matches []vsv1.VolumeSnapshotClass
	volumeSnapshotClasses := ctrl.getVolumeSnapshotClasses()
	for _, volumeSnapshotClass := range volumeSnapshotClasses {
		if volumeSnapshotClass.Driver == storageClass.Provisioner {
			matches = append(matches, volumeSnapshotClass)
		}
	}

	if len(matches) == 0 {
		log.Log.V(3).Infof("No VolumeSnapshotClass for %s", storageClassName)
		return "", nil
	}

	if len(matches) == 1 {
		return matches[0].Name, nil
	}

	for _, volumeSnapshotClass := range matches {
		for annotation := range volumeSnapshotClass.Annotations {
			if annotation == defaultVolumeSnapshotClassAnnotation {
				return volumeSnapshotClass.Name, nil
			}
		}
	}

	return "", fmt.Errorf("%d matching VolumeSnapshotClasses for %s", len(matches), storageClassName)
}

func (ctrl *VMSnapshotController) updateSnapshotStatus(vmSnapshot *snapshotv1.VirtualMachineSnapshot, source snapshotSource) (*snapshotv1.VirtualMachineSnapshot, error) {
	f := false
	vmSnapshotCpy := vmSnapshot.DeepCopy()
	if vmSnapshotCpy.Status == nil {
		vmSnapshotCpy.Status = &snapshotv1.VirtualMachineSnapshotStatus{
			ReadyToUse: &f,
		}
	}

	content, err := ctrl.getContent(vmSnapshot)
	if err != nil {
		return vmSnapshot, err
	}

	if source != nil {
		uid := source.UID()
		vmSnapshotCpy.Status.SourceUID = &uid
	}

	if content != nil && content.Status != nil {
		// content exists and is initialized
		vmSnapshotCpy.Status.VirtualMachineSnapshotContentName = &content.Name
		vmSnapshotCpy.Status.CreationTime = content.Status.CreationTime
		vmSnapshotCpy.Status.ReadyToUse = content.Status.ReadyToUse
		// a failed snapshot keeps the error it failed with, like its reason
		if !vmSnapshotFailed(vmSnapshot) || vmSnapshotError(vmSnapshot) == nil {
			vmSnapshotCpy.Status.Error = content.Status.Error
		}
	}

	failureReason, failed, err := ctrl.vmSnapshotFailure(vmSnapshotCpy, content)
	if err != nil {
		return vmSnapshot, err
	}

	// terminal phase 1 - failed
	if failed {
		failureCondition := newFailureCondition(corev1.ConditionTrue, failureReason)
		if blocker := vmSnapshotBlocker(vmSnapshotCpy); blocker != "" && failureReason == vmSnapshotDeadlineExceededError {
			failureCondition.Message = fmt.Sprintf("%s: %s", failureReason, blocker)
		}
		vmSnapshotCpy.Status.Phase = snapshotv1.Failed
		updateSnapshotCondition(vmSnapshotCpy, failureCondition)
		updateSnapshotCondition(vmSnapshotCpy, newProgressingCondition(corev1.ConditionFalse, "Operation failed"))
		// terminal phase 2 - succeeded
	} else if vmSnapshotSucceeded(vmSnapshotCpy) || vmSnapshotCpy.Status.CreationTime != nil {
		vmSnapshotCpy.Status.Phase = snapshotv1.Succeeded
		updateSnapshotCondition(vmSnapshotCpy, newProgressingCondition(corev1.ConditionFalse, "Operation complete"))
		if err := ctrl.updateSnapshotSnapshotableVolumes(vmSnapshotCpy, content); err != nil {
			return nil, err
		}
		metrics.HandleSucceededVMSnapshot(vmSnapshotCpy)
	} else {
		vmSnapshotCpy.Status.Phase = snapshotv1.InProgress
		if source != nil {
			if source.Locked() {
				updateSnapshotCondition(vmSnapshotCpy, newProgressingCondition(corev1.ConditionTrue, source.LockMsg()))
			} else {
				updateSnapshotCondition(vmSnapshotCpy, newProgressingCondition(corev1.ConditionFalse, source.LockMsg()))
			}

			updateSnapshotSourceIndications(vmSnapshotCpy, source)
		} else {
			updateSnapshotCondition(vmSnapshotCpy, newProgressingCondition(corev1.ConditionFalse, "Source does not exist"))
		}

		if vmSnapshotDeleting(vmSnapshotCpy) {
			vmSnapshotCpy.Status.Phase = snapshotv1.Deleting
			updateSnapshotCondition(vmSnapshotCpy, newProgressingCondition(corev1.ConditionFalse, "VM snapshot is deleting"))
		}
	}

	if VmSnapshotReady(vmSnapshotCpy) {
		updateSnapshotCondition(vmSnapshotCpy, newReadyCondition(corev1.ConditionTrue, "Ready"))
	} else {
		updateSnapshotCondition(vmSnapshotCpy, newReadyCondition(corev1.ConditionFalse, "Not ready"))
	}

	if vmSnapshotError(vmSnapshotCpy) != nil {
		updateSnapshotCondition(vmSnapshotCpy, newProgressingCondition(corev1.ConditionFalse, "In error state"))
	}

	if !equality.Semantic.DeepEqual(vmSnapshot.Status, vmSnapshotCpy.Status) {
		if _, err := ctrl.Client.VirtualMachineSnapshot(vmSnapshotCpy.Namespace).UpdateStatus(context.Background(), vmSnapshotCpy, metav1.UpdateOptions{}); err != nil {
			return nil, err
		}
		return vmSnapshotCpy, nil
	}

	return vmSnapshot, nil
}

// IndicationMessage returns a human-readable message for each indication
func IndicationMessage(indication snapshotv1.Indication) string {
	if message, ok := snapshotIndicationMessages[indication]; ok {
		return message
	}

	return "Unknown indication"
}

// updateSnapshotSourceIndications updates both the old and new indication fields
func updateSnapshotSourceIndications(snapshot *snapshotv1.VirtualMachineSnapshot, source snapshotSource) {
	if source.Online() {
		indications := sets.New(snapshot.Status.Indications...)
		indications = sets.Insert(indications, snapshotv1.VMSnapshotOnlineSnapshotIndication)

		if source.Paused() {
			indications = sets.Insert(indications, snapshotv1.VMSnapshotPausedIndication)
		} else if source.GuestAgent() {
			indications = sets.Insert(indications, snapshotv1.VMSnapshotGuestAgentIndication)
			snapErr := snapshot.Status.Error
			if snapErr != nil && snapErr.Message != nil &&
				strings.Contains(*snapErr.Message, VSSFreezeLimitReached) {
				indications = sets.Insert(indications, snapshotv1.VMSnapshotQuiesceTimeoutIndication)
			}
		} else {
			indications = sets.Insert(indications, snapshotv1.VMSnapshotNoGuestAgentIndication)
		}

		indicationsList := sets.List(indications)

		// Update the old field for backward compatibility
		snapshot.Status.Indications = indicationsList

		// Update the new sourceIndications field
		var sourceIndications []snapshotv1.SourceIndication
		for _, indication := range indicationsList {
			sourceIndications = append(sourceIndications, snapshotv1.SourceIndication{
				Indication: indication,
				Message:    IndicationMessage(indication),
			})
		}
		snapshot.Status.SourceIndications = sourceIndications
	} else {
		// For offline snapshots, no indications are needed
		snapshot.Status.Indications = nil
		snapshot.Status.SourceIndications = nil
	}
}

func (ctrl *VMSnapshotController) addPartialSnapshotIndication(snapshot *snapshotv1.VirtualMachineSnapshot) {
	for _, indication := range snapshot.Status.SourceIndications {
		if indication.Indication == snapshotv1.VMSnapshotPartialSnapshotIndication {
			return
		}
	}

	partialSnapshotIndication := snapshotv1.SourceIndication{
		Indication: snapshotv1.VMSnapshotPartialSnapshotIndication,
		Message:    IndicationMessage(snapshotv1.VMSnapshotPartialSnapshotIndication),
	}
	snapshot.Status.SourceIndications = append(snapshot.Status.SourceIndications, partialSnapshotIndication)

	// Keep deprecated field in sync without rebuilding the slice
	indications := sets.New(snapshot.Status.Indications...)
	if !indications.Has(snapshotv1.VMSnapshotPartialSnapshotIndication) {
		snapshot.Status.Indications = append(snapshot.Status.Indications, snapshotv1.VMSnapshotPartialSnapshotIndication)
	}
}

func (ctrl *VMSnapshotController) updateSnapshotSnapshotableVolumes(snapshot *snapshotv1.VirtualMachineSnapshot, content *snapshotv1.VirtualMachineSnapshotContent) error {
	if content == nil {
		return nil
	}
	vm := content.Spec.Source.VirtualMachine
	if vm == nil || vm.Spec.Template == nil {
		return nil
	}
	volumes, err := storageutils.GetVolumes(vm, ctrl.Client, storageutils.WithAllVolumes)
	if err != nil && !storageutils.IsErrNoBackendPVC(err) {
		return err
	}

	volumeBackups := make(map[string]bool)
	for _, volumeBackup := range content.Spec.VolumeBackups {
		volumeBackups[volumeBackup.VolumeName] = true
	}

	var excludedVolumes []string
	var includedVolumes []string
	hasExcludedSnapshottableVolume := false
	for _, volume := range volumes {
		if _, ok := volumeBackups[volume.Name]; ok {
			includedVolumes = append(includedVolumes, volume.Name)
		} else {
			excludedVolumes = append(excludedVolumes, volume.Name)
			// Track if any excluded volume was snapshottable
			if !hasExcludedSnapshottableVolume && ctrl.isVolumeSnapshottable(&volume) {
				hasExcludedSnapshottableVolume = true
			}
		}
	}
	snapshot.Status.SnapshotVolumes = &snapshotv1.SnapshotVolumesLists{
		IncludedVolumes: includedVolumes,
		ExcludedVolumes: excludedVolumes,
	}

	if hasExcludedSnapshottableVolume {
		ctrl.addPartialSnapshotIndication(snapshot)
	}

	return nil
}

func (ctrl *VMSnapshotController) updateVolumeSnapshotStatuses(vm *kubevirtv1.VirtualMachine) error {
	log.Log.V(3).Infof("Update volume snapshot status for VM [%s/%s]", vm.Namespace, vm.Name)

	vmCopy := vm.DeepCopy()
	volumes, err := storageutils.GetVolumes(vmCopy, ctrl.Client, storageutils.WithAllVolumes)
	if err != nil && !storageutils.IsErrNoBackendPVC(err) {
		return err
	}

	var statuses []kubevirtv1.VolumeSnapshotStatus
	for _, volume := range volumes {
		log.Log.V(3).Infof("Update volume snapshot status for volume [%s]", volume.Name)
		status := ctrl.getVolumeSnapshotStatus(vmCopy, &volume)
		statuses = append(statuses, status)
	}

	vmCopy.Status.VolumeSnapshotStatuses = statuses
	if equality.Semantic.DeepEqual(vmCopy.Status.VolumeSnapshotStatuses, vm.Status.VolumeSnapshotStatuses) {
		return nil
	}
	_, err = ctrl.Client.VirtualMachine(vmCopy.Namespace).UpdateStatus(context.Background(), vmCopy, metav1.UpdateOptions{})
	return err
}

func (ctrl *VMSnapshotController) getVolumeSnapshotStatus(vm *kubevirtv1.VirtualMachine, volume *kubevirtv1.Volume) kubevirtv1.VolumeSnapshotStatus {
	snapshottable := ctrl.isVolumeSnapshottable(volume)
	if !snapshottable {
		return kubevirtv1.VolumeSnapshotStatus{
			Name:    volume.Name,
			Enabled: false,
			Reason:  fmt.Sprintf("Snapshot is not supported for this volumeSource type [%s]", volume.Name),
		}
	}

	sc, err := ctrl.getVolumeStorageClass(vm.Namespace, volume)
	if err != nil {
		return kubevirtv1.VolumeSnapshotStatus{Name: volume.Name, Enabled: false, Reason: err.Error()}
	}

	snap, err := ctrl.getVolumeSnapshotClassName(sc)
	if err != nil {
		return kubevirtv1.VolumeSnapshotStatus{Name: volume.Name, Enabled: false, Reason: err.Error()}
	}

	if snap == "" {
		return kubevirtv1.VolumeSnapshotStatus{
			Name:    volume.Name,
			Enabled: false,
			Reason:  fmt.Sprintf("No VolumeSnapshotClass: Volume snapshots are not configured for this StorageClass [%s] [%s]", sc, volume.Name),
		}
	}

	return kubevirtv1.VolumeSnapshotStatus{Name: volume.Name, Enabled: true}
}

func (ctrl *VMSnapshotController) isVolumeSnapshottable(volume *kubevirtv1.Volume) bool {
	return volume.VolumeSource.PersistentVolumeClaim != nil ||
		volume.VolumeSource.DataVolume != nil ||
		volume.VolumeSource.MemoryDump != nil
}

func (ctrl *VMSnapshotController) getStorageClassNameForPVC(pvcKey string) (string, error) {
	obj, exists, err := ctrl.PVCInformer.GetStore().GetByKey(pvcKey)
	if err != nil {
		return "", err
	}

	if !exists {
		log.Log.V(3).Infof("PVC not in cache [%s]", pvcKey)
		return "", fmt.Errorf("PVC not found")
	}
	pvc := obj.(*corev1.PersistentVolumeClaim)
	if pvc.Spec.StorageClassName != nil {
		return *pvc.Spec.StorageClassName, nil
	}
	return "", nil
}

func (ctrl *VMSnapshotController) getVolumeStorageClass(namespace string, volume *kubevirtv1.Volume) (string, error) {
	// TODO Add Ephemeral (add "|| volume.VolumeSource.Ephemeral != nil" to the `if` below)
	if volume.VolumeSource.PersistentVolumeClaim != nil {
		pvcKey := cacheKeyFunc(namespace, volume.VolumeSource.PersistentVolumeClaim.ClaimName)
		storageClassName, err := ctrl.getStorageClassNameForPVC(pvcKey)
		if err != nil {
			return "", err
		}
		return storageClassName, nil
	}

	if volume.VolumeSource.MemoryDump != nil {
		pvcKey := cacheKeyFunc(namespace, volume.VolumeSource.MemoryDump.ClaimName)
		storageClassName, err := ctrl.getStorageClassNameForPVC(pvcKey)
		if err != nil {
			return "", err
		}
		return storageClassName, nil
	}

	if volume.VolumeSource.DataVolume != nil {
		storageClassName, err := ctrl.getStorageClassNameForDV(namespace, volume.VolumeSource.DataVolume.Name)
		if err != nil {
			return "", err
		}
		return storageClassName, nil
	}

	return "", fmt.Errorf("volume type has no StorageClass defined")
}

func (ctrl *VMSnapshotController) getStorageClassNameForDV(namespace string, dvName string) (string, error) {
	// First, look up DV's StorageClass
	key := cacheKeyFunc(namespace, dvName)

	obj, exists, err := ctrl.DVInformer.GetStore().GetByKey(key)
	if err != nil {
		return "", err
	}

	if !exists {
		log.Log.V(3).Infof("DV is not in cache [%s]", key)
		return ctrl.getStorageClassNameForPVC(key)
	}

	dv := obj.(*cdiv1.DataVolume)
	if dv.Spec.PVC != nil && dv.Spec.PVC.StorageClassName != nil && *dv.Spec.PVC.StorageClassName != "" {
		return *dv.Spec.PVC.StorageClassName, nil
	}

	// Second, see if DV is owned by a VM, and if so, if the DVTemplate has a StorageClass
	for _, or := range dv.OwnerReferences {
		if or.Kind == "VirtualMachine" {

			vmKey := cacheKeyFunc(namespace, or.Name)
			storeObj, exists, err := ctrl.VMInformer.GetStore().GetByKey(vmKey)
			if err != nil || !exists {
				continue
			}

			vm, ok := storeObj.(*kubevirtv1.VirtualMachine)
			if !ok {
				continue
			}

			for _, dvTemplate := range vm.Spec.DataVolumeTemplates {
				if dvTemplate.Name == dvName && dvTemplate.Spec.PVC != nil && dvTemplate.Spec.PVC.StorageClassName != nil {
					return *dvTemplate.Spec.PVC.StorageClassName, nil
				}
			}
		}
	}

	// Third, if everything else fails, wait for PVC to read its StorageClass
	// NOTE: this will give possibly incorrect `false` value for the status until the
	// PVC is ready.
	return ctrl.getStorageClassNameForPVC(key)
}

func (ctrl *VMSnapshotController) getVM(vmSnapshot *snapshotv1.VirtualMachineSnapshot) (*kubevirtv1.VirtualMachine, error) {
	vmName := vmSnapshot.Spec.Source.Name

	obj, exists, err := ctrl.VMInformer.GetStore().GetByKey(cacheKeyFunc(vmSnapshot.Namespace, vmName))
	if err != nil {
		return nil, err
	}

	if !exists {
		return nil, nil
	}

	return obj.(*kubevirtv1.VirtualMachine).DeepCopy(), nil
}

func (ctrl *VMSnapshotController) getContent(vmSnapshot *snapshotv1.VirtualMachineSnapshot) (*snapshotv1.VirtualMachineSnapshotContent, error) {
	contentName := GetVMSnapshotContentName(vmSnapshot)
	obj, exists, err := ctrl.VMSnapshotContentInformer.GetStore().GetByKey(cacheKeyFunc(vmSnapshot.Namespace, contentName))
	if err != nil {
		return nil, err
	}

	if !exists {
		return nil, nil
	}

	return obj.(*snapshotv1.VirtualMachineSnapshotContent).DeepCopy(), nil
}

func (ctrl *VMSnapshotController) getVMSnapshot(vmSnapshotContent *snapshotv1.VirtualMachineSnapshotContent) (*snapshotv1.VirtualMachineSnapshot, error) {
	vmSnapshotName := vmSnapshotContent.Spec.VirtualMachineSnapshotName
	if vmSnapshotName == nil {
		return nil, fmt.Errorf("VirtualMachineSnapshotName is not initialized in vm snapshot content")
	}

	obj, exists, err := ctrl.VMSnapshotInformer.GetStore().GetByKey(cacheKeyFunc(vmSnapshotContent.Namespace, *vmSnapshotName))
	if err != nil || !exists {
		return nil, err
	}

	return obj.(*snapshotv1.VirtualMachineSnapshot).DeepCopy(), nil
}

func (ctrl *VMSnapshotController) getVMI(vm *kubevirtv1.VirtualMachine) (*kubevirtv1.VirtualMachineInstance, bool, error) {
	key, err := controller.KeyFunc(vm)
	if err != nil {
		return nil, false, err
	}

	obj, exists, err := ctrl.VMIInformer.GetStore().GetByKey(key)
	if err != nil || !exists {
		return nil, exists, err
	}

	return obj.(*kubevirtv1.VirtualMachineInstance).DeepCopy(), true, nil
}

func updateSnapshotCondition(ss *snapshotv1.VirtualMachineSnapshot, c snapshotv1.Condition) {
	ss.Status.Conditions = updateCondition(ss.Status.Conditions, c)
}
