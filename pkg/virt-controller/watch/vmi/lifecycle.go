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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	k8sv1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	k8sfield "k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/trace"

	virtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"k8s.io/apimachinery/pkg/api/equality"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/dra"
	metrics "kubevirt.io/kubevirt/pkg/monitoring/metrics/common/vmisync"
	backendstorage "kubevirt.io/kubevirt/pkg/storage/backend-storage"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/storage/virtiofs"
	"kubevirt.io/kubevirt/pkg/util/hardware"
	"kubevirt.io/kubevirt/pkg/util/migrations"
	"kubevirt.io/kubevirt/pkg/virt-controller/services"
	"kubevirt.io/kubevirt/pkg/virt-controller/watch/common"
	"kubevirt.io/kubevirt/pkg/virt-controller/watch/descheduler"
	"kubevirt.io/kubevirt/pkg/virt-controller/watch/topology"
	"kubevirt.io/kubevirt/pkg/vmitrait"
)

const (
	// notReadyToStartContainersGracePeriod is how long a scheduled pod may report
	// PodReadyToStartContainers=False before the VMI reports it on the Ready condition,
	// skipping the brief window every healthy pod spends setting up its sandbox.
	notReadyToStartContainersGracePeriod = 30 * time.Second
)

func (c *Controller) sync(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod, dataVolumes []*cdiv1.DataVolume) (common.SyncError, *k8sv1.Pod) {
	key := controller.VirtualMachineInstanceKey(vmi)
	defer virtControllerVMIWorkQueueTracer.StepTrace(key, "sync", trace.Field{Key: "VMI Name", Value: vmi.Name})

	if vmi.DeletionTimestamp != nil {
		err := c.deleteAllMatchingPods(vmi)
		if err != nil {
			return common.NewSyncError(fmt.Errorf("failed to delete pod: %v", err), controller.FailedDeletePodReason), pod
		}
		return nil, pod
	}

	if vmi.IsFinal() {
		err := c.deleteAllAttachmentPods(vmi)
		if err != nil {
			return common.NewSyncError(fmt.Errorf("failed to delete attachment pods: %v", err), controller.FailedHotplugSyncReason), pod
		}
		return nil, pod
	}

	if err := c.deleteOrphanedAttachmentPods(vmi); err != nil {
		log.Log.Reason(err).Errorf("failed to delete orphaned attachment pods %s: %v", key, err)
		// do not return; just log the error
	}

	dataVolumesReady, isWaitForFirstConsumer, syncErr := c.areDataVolumesReady(vmi, dataVolumes)
	if syncErr != nil {
		return syncErr, pod
	}

	if vmi.IsMigrationTarget() && !vmi.IsMigrationTargetNodeLabelSet() {
		// VMI is a receiver VMI, and not fully synced, wait for the sync to complete
		return nil, pod
	}
	if !controller.PodExists(pod) {
		// If we came ever that far to detect that we already created a pod, we don't create it again
		if !vmi.IsUnprocessed() {
			return nil, pod
		}
		// let's check if we already have topology hints or if we are still waiting for them
		if vmi.Status.TopologyHints == nil && c.topologyHinter.IsTscFrequencyRequired(vmi) {
			log.Log.V(3).Object(vmi).Infof("Delaying pod creation until topology hints are set")
			return nil, pod
		}
		// ensure that all dataVolumes associated with the VMI are ready before creating the pod
		if !dataVolumesReady {
			log.Log.V(3).Object(vmi).Infof("Delaying pod creation while DataVolume populates or while we wait for PVCs to appear.")
			return nil, pod
		}
		// ensure the VMI doesn't have an unfinished migration before creating the pod
		activeMigration, err := migrations.ActiveMigrationExistsForVMI(c.migrationIndexer, vmi)
		if err != nil {
			return common.NewSyncError(err, controller.FailedCreatePodReason), pod
		}
		if activeMigration {
			log.Log.V(3).Object(vmi).Infof("Delaying pod creation because an active migration exists for the VMI.")
			// We still need to return an error to ensure the VMI gets re-enqueued
			return common.NewSyncError(fmt.Errorf("active migration exists"), controller.FailedCreatePodReason), pod
		}

		backendStoragePVCName, syncErr := c.handleBackendStorage(vmi)
		if syncErr != nil {
			return syncErr, pod
		}
		// If a backend-storage PVC was just created but not yet seen by the informer, give it time
		if !c.pvcExpectations.SatisfiedExpectations(key) {
			return nil, pod
		}
		backendStorageReady, err := c.backendStorage.IsPVCReady(vmi, backendStoragePVCName)
		if err != nil {
			return common.NewSyncError(err, controller.FailedBackendStorageProbeReason), pod
		}
		if !backendStorageReady {
			log.Log.V(2).Object(vmi).Infof("Delaying pod creation while backend storage populates.")
			return common.NewSyncError(fmt.Errorf("PVC pending"), controller.BackendStorageNotReadyReason), pod
		}

		// Block pod creation if VMI uses ContainerPath volumes but feature gate is disabled
		containerPathVolumes := virtiofs.GetContainerPathVolumesWithFilesystems(vmi)
		if len(containerPathVolumes) > 0 && !c.clusterConfig.ContainerPathVolumesEnabled() {
			err := fmt.Errorf("VMI has ContainerPath volumes but the ContainerPathVolumes feature gate is disabled")
			c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, virtv1.ContainerPathVolumesDisabledReason, "Cannot create pod: %v", err)
			return common.NewSyncError(err, virtv1.ContainerPathVolumesDisabledReason), pod
		}

		var templatePod *k8sv1.Pod
		if isWaitForFirstConsumer {
			log.Log.V(3).Object(vmi).Infof("Scheduling temporary pod for WaitForFirstConsumer DV")
			templatePod, err = c.templateService.RenderLaunchManifestNoVm(vmi)
		} else {
			templatePod, err = c.templateService.RenderLaunchManifest(vmi)
		}
		if _, ok := err.(storagetypes.PvcNotFoundError); ok {
			c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, controller.FailedPvcNotFoundReason, services.FailedToRenderLaunchManifestErrFormat, err)
			return &informalSyncError{fmt.Errorf(services.FailedToRenderLaunchManifestErrFormat, err), controller.FailedPvcNotFoundReason}, pod
		} else if err != nil {
			return common.NewSyncError(fmt.Errorf(services.FailedToRenderLaunchManifestErrFormat, err), controller.FailedCreatePodReason), pod
		}

		var validateErrors []error
		for _, cause := range c.validateNetworkSpec(k8sfield.NewPath("spec"), &vmi.Spec, c.clusterConfig) {
			validateErrors = append(validateErrors, errors.New(cause.String()))
		}
		if validateErr := errors.Join(validateErrors...); validateErrors != nil {
			return common.NewSyncError(fmt.Errorf("failed create validation: %v", validateErr), "FailedCreateValidation"), pod
		}

		// The real pod and the WaitForFirstConsumer temporary pod both reference this claim. The
		// temporary pod is deleted before the real pod is created. Migration targets are rendered
		// on another path and cannot share the claim.
		if dra.CPUsFromDRA(vmi, c.clusterConfig.CPUsWithDRAGateEnabled()) {
			if err := dra.CreateCPUResourceClaim(context.Background(), vmi, c.clientset); err != nil {
				c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, controller.FailedCreatePodReason, "Error creating CPU ResourceClaim: %v", err)
				return common.NewSyncError(fmt.Errorf("failed to create CPU ResourceClaim: %v", err), controller.FailedCreatePodReason), pod
			}
		}

		vmiKey := controller.VirtualMachineInstanceKey(vmi)
		pod, err := c.createPod(vmiKey, vmi.Namespace, templatePod)
		if k8serrors.IsForbidden(err) && strings.Contains(err.Error(), "violates PodSecurity") {
			psaErr := fmt.Errorf("failed to create pod for vmi %s/%s, it needs a privileged namespace to run: %w", vmi.GetNamespace(), vmi.GetName(), err)
			c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, controller.FailedCreatePodReason, services.FailedToRenderLaunchManifestErrFormat, psaErr)
			return common.NewSyncError(psaErr, controller.FailedCreatePodReason), nil
		}
		if err != nil {
			c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, controller.FailedCreatePodReason, "Error creating pod: %v", err)
			return common.NewSyncError(fmt.Errorf("failed to create virtual machine pod: %v", err), controller.FailedCreatePodReason), nil
		}
		c.recorder.Eventf(vmi, k8sv1.EventTypeNormal, controller.SuccessfulCreatePodReason, "Created virtual machine pod %s", pod.Name)
		return nil, pod
	}

	if !isWaitForFirstConsumer {
		err := c.cleanupWaitForFirstConsumerTemporaryPods(vmi, pod)
		if err != nil {
			return common.NewSyncError(fmt.Errorf("failed to clean up temporary pods: %v", err), controller.FailedHotplugSyncReason), pod
		}
	}

	// Check if pod is missing expected virtiofs containers for ContainerPath volumes.
	// This can happen if the feature gate was disabled after the VMI was created,
	// causing the pod mutating webhook to not inject the required containers.
	if !isTempPod(pod) {
		missingContainers := virtiofs.MissingContainerPathContainers(vmi, pod)
		if len(missingContainers) > 0 {
			err := fmt.Errorf("pod is missing virtiofs containers for ContainerPath volumes: %v", missingContainers)
			c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, virtv1.MissingVirtiofsContainersReason, "Pod sync error: %v", err)
			return common.NewSyncError(err, virtv1.MissingVirtiofsContainersReason), pod
		}
	}

	if !isTempPod(pod) && controller.IsPodReady(pod) {
		newAnnotations := map[string]string{descheduler.EvictOnlyAnnotation: ""}
		maps.Copy(newAnnotations, c.netAnnotationsGenerator.GenerateFromActivePod(vmi, pod))
		patchedPod, err := controller.SyncPodAnnotations(c.clientset, pod, newAnnotations)
		if err != nil {
			return common.NewSyncError(err, controller.FailedPodPatchReason), pod
		}
		pod = patchedPod

		_, podIsMarkedForEviction := pod.GetAnnotations()[descheduler.EvictionInProgressAnnotation]
		if vmi.IsMarkedForEviction() && !podIsMarkedForEviction {
			patchedPod, err = descheduler.MarkEvictionInProgress(c.clientset, pod)
			if err != nil {
				return common.NewSyncError(err, controller.FailedPodPatchReason), pod
			}
		}
		if !vmi.IsMarkedForEviction() && podIsMarkedForEviction {
			patchedPod, err = descheduler.MarkEvictionCompleted(c.clientset, pod)
			if err != nil {
				return common.NewSyncError(err, controller.FailedPodPatchReason), pod
			}
		}
		pod = patchedPod

		hotplugVolumes := storagetypes.GetHotplugVolumes(vmi, pod)
		hotplugAttachmentPods, err := controller.AttachmentPods(pod, c.podIndexer)
		if err != nil {
			return common.NewSyncError(fmt.Errorf("failed to get attachment pods: %v", err), controller.FailedHotplugSyncReason), pod
		}

		if pod.DeletionTimestamp == nil && needsHandleHotplug(hotplugVolumes, hotplugAttachmentPods) {
			var hotplugSyncErr common.SyncError
			hotplugSyncErr = c.handleHotplugVolumes(hotplugVolumes, hotplugAttachmentPods, vmi, pod, dataVolumes)
			if hotplugSyncErr != nil {
				if hotplugSyncErr.Reason() == controller.MissingAttachmentPodReason {
					// We are missing an essential hotplug pod. Delete all pods associated with the VMI.
					if err := c.deleteAllMatchingPods(vmi); err != nil {
						log.Log.Warningf("failed to deleted VMI %s pods: %v", vmi.GetUID(), err)
					}
				} else {
					return hotplugSyncErr, pod
				}
			}
		}
	}
	return nil, pod
}

// updateStatus handles the VMI's lifecycle status updates.
func (c *Controller) updateStatus(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod, dataVolumes []*cdiv1.DataVolume, syncErr common.SyncError) error {
	key := controller.VirtualMachineInstanceKey(vmi)
	defer virtControllerVMIWorkQueueTracer.StepTrace(key, "updateStatus", trace.Field{Key: "VMI Name", Value: vmi.Name})

	hasFailedDataVolume := storagetypes.HasFailedDataVolumes(dataVolumes)

	// there is no reason to check for waitForFirstConsumer is there are failed DV's
	hasWffcDataVolume := !hasFailedDataVolume && storagetypes.HasWFFCDataVolumes(dataVolumes)
	conditionManager := controller.NewVirtualMachineInstanceConditionManager()
	podConditionManager := controller.NewPodConditionManager()

	vmiCopy := vmi.DeepCopy()

	// Migrate the deprecated non-domain-qualified VMI finalizer
	// ("foregroundDeleteVirtualMachine") to the current domain-qualified form
	// ("kubevirt.io/foregroundDeleteVirtualMachine"). This handles VMIs created
	// before PR #15096 and silences the API server warning from issue #12342.
	if controller.HasFinalizer(vmiCopy, virtv1.DeprecatedVirtualMachineInstanceFinalizer) {
		controller.RemoveFinalizer(vmiCopy, virtv1.DeprecatedVirtualMachineInstanceFinalizer)
		controller.AddFinalizer(vmiCopy, virtv1.VirtualMachineInstanceFinalizer)
	}

	vmiPodExists := controller.PodExists(pod) && !isTempPod(pod)
	tempPodExists := controller.PodExists(pod) && isTempPod(pod)

	vmiCopy, err := c.setActivePods(vmiCopy)
	if err != nil {
		return fmt.Errorf("Error detecting vmi pods: %v", err)
	}

	c.syncReadyConditionFromPod(vmiCopy, pod)
	if vmiPodExists {
		var foundImage string
		for _, container := range pod.Spec.Containers {
			if container.Name == "compute" {
				foundImage = container.Image
				break
			}
		}
		vmiCopy = c.setLauncherContainerInfo(vmiCopy, foundImage)

		if err := c.syncPausedConditionToPod(vmiCopy, pod); err != nil {
			return fmt.Errorf("error syncing paused condition to pod: %v", err)
		}

		if pod, err = c.syncDynamicAnnotationsAndLabelsToPod(vmiCopy, pod); err != nil {
			return fmt.Errorf("error syncing annotations and labels to pod: %v", err)
		}

	}

	aggregateDataVolumesConditions(vmiCopy, dataVolumes)

	if pvc := backendstorage.PVCForVMI(c.pvcIndexer, vmi); pvc != nil {
		c.backendStorage.UpdateVolumeStatus(vmiCopy, pvc)
	}

	if c.clusterConfig.VmiMemoryOverheadReportEnabled() && vmiPodExists {
		c.updateMemoryOverheadStatusFromPod(vmiCopy, pod)
	}

	migrationTargetFailed := vmiCopy.IsMigrationTarget() &&
		vmiCopy.Status.MigrationState != nil && vmiCopy.Status.MigrationState.Failed

	switch {
	case vmi.IsUnprocessed():
		if vmiPodExists {
			vmiCopy.Status.Phase = virtv1.Scheduling
		} else if vmi.DeletionTimestamp != nil || hasFailedDataVolume {
			vmiCopy.Status.Phase = virtv1.Failed
		} else if vmi.IsMigrationTarget() && !vmi.IsMigrationTargetNodeLabelSet() {
			vmiCopy.Status.Phase = virtv1.WaitingForSync
			if err := c.addTopologyHints(vmi, vmiCopy); err != nil {
				return err
			}
		} else {
			vmiCopy.Status.Phase = virtv1.Pending
			if err := c.addTopologyHints(vmi, vmiCopy); err != nil {
				return err
			}
			if hasWffcDataVolume {
				condition := virtv1.VirtualMachineInstanceCondition{
					Type:   virtv1.VirtualMachineInstanceProvisioning,
					Status: k8sv1.ConditionTrue,
				}
				if !conditionManager.HasCondition(vmiCopy, condition.Type) {
					vmiCopy.Status.Conditions = append(vmiCopy.Status.Conditions, condition)
				}
				if tempPodExists {
					// Add PodScheduled False condition to the VM
					if podConditionManager.HasConditionWithStatus(pod, k8sv1.PodScheduled, k8sv1.ConditionFalse) {
						conditionManager.AddPodCondition(vmiCopy, podConditionManager.GetCondition(pod, k8sv1.PodScheduled))
					} else if conditionManager.HasCondition(vmiCopy, virtv1.VirtualMachineInstanceConditionType(k8sv1.PodScheduled)) {
						// Remove PodScheduling condition from the VM
						conditionManager.RemoveCondition(vmiCopy, virtv1.VirtualMachineInstanceConditionType(k8sv1.PodScheduled))
					}
					if controller.IsPodFailedOrGoingDown(pod) {
						vmiCopy.Status.Phase = virtv1.Failed
					}
				}
			}
			if syncErr != nil && syncErr.Reason() == controller.FailedPvcNotFoundReason {
				condition := virtv1.VirtualMachineInstanceCondition{
					Type:    virtv1.VirtualMachineInstanceConditionType(k8sv1.PodScheduled),
					Reason:  k8sv1.PodReasonUnschedulable,
					Message: syncErr.Error(),
					Status:  k8sv1.ConditionFalse,
				}
				if conditionManager.HasCondition(vmiCopy, condition.Type) {
					conditionManager.RemoveCondition(vmiCopy, condition.Type)
				}
				vmiCopy.Status.Conditions = append(vmiCopy.Status.Conditions, condition)
			}
		}
	case vmi.IsScheduling():
		// Remove InstanceProvisioning condition from the VM
		if conditionManager.HasCondition(vmiCopy, virtv1.VirtualMachineInstanceProvisioning) {
			conditionManager.RemoveCondition(vmiCopy, virtv1.VirtualMachineInstanceProvisioning)
		}
		if vmiPodExists {
			// ensure that the QOS class on the VMI matches to Pods QOS class
			if pod.Status.QOSClass == "" {
				vmiCopy.Status.QOSClass = nil
			} else {
				vmiCopy.Status.QOSClass = &pod.Status.QOSClass
			}

			// Add PodScheduled False condition to the VM
			if podConditionManager.HasConditionWithStatus(pod, k8sv1.PodScheduled, k8sv1.ConditionFalse) {
				conditionManager.AddPodCondition(vmiCopy, podConditionManager.GetCondition(pod, k8sv1.PodScheduled))
			} else if conditionManager.HasCondition(vmiCopy, virtv1.VirtualMachineInstanceConditionType(k8sv1.PodScheduled)) {
				// Remove PodScheduling condition from the VM
				conditionManager.RemoveCondition(vmiCopy, virtv1.VirtualMachineInstanceConditionType(k8sv1.PodScheduled))
			}

			if imageErr := checkForContainerImageError(pod); imageErr != nil {
				// only overwrite syncErr if imageErr != nil
				syncErr = imageErr
			} else if syncErr == nil {
				if mountErr := c.checkForVolumeMountError(vmiCopy, pod); mountErr != nil {
					syncErr = mountErr
				}
			}

			if controller.IsPodReady(pod) && vmi.DeletionTimestamp == nil {
				// fail vmi creation if CPU pinning has been requested but the Pod QOS is not Guaranteed
				podQosClass := pod.Status.QOSClass
				if podQosClass != k8sv1.PodQOSGuaranteed && vmi.IsCPUDedicated() {
					c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, controller.FailedGuaranteePodResourcesReason, "failed to guarantee pod resources")
					syncErr = common.NewSyncError(fmt.Errorf("failed to guarantee pod resources"), controller.FailedGuaranteePodResourcesReason)
					break
				}

				// Storage
				// Initialize the volume status field with information
				// about the PVCs that the VMI is consuming. This prevents
				// virt-handler from needing to make API calls to GET the pvc
				// during reconcile
				if err := c.updateVolumeStatus(vmiCopy, pod, dataVolumes); err != nil {
					return err
				}

				// Network
				if err := c.netStatusUpdater.Update(vmiCopy, pod); err != nil {
					log.Log.Errorf("failed to update the interface status: %v", err)
				}

				// vmi is still owned by the controller but pod is already ready,
				// so let's hand over the vmi too
				vmiCopy.Status.Phase = virtv1.Scheduled
				if vmiCopy.Labels == nil {
					vmiCopy.Labels = map[string]string{}
				}
				vmiCopy.ObjectMeta.Labels[virtv1.NodeNameLabel] = pod.Spec.NodeName
				vmiCopy.Status.NodeName = pod.Spec.NodeName

				// Set the VMI migration transport now before the VMI can be migrated
				// The status field was needed to support multiple transports (legacy, unix)
				// The field was read by (target) launcher in order to setup proxies
				vmiCopy.Status.MigrationTransport = virtv1.MigrationTransportUnix

				// Allocate the CID if VSOCK is enabled.
				if vmitrait.IsAutoAttachVSOCK(vmiCopy) {
					if err := c.cidsMap.Allocate(vmiCopy); err != nil {
						return err
					}
				}
			} else if controller.IsPodDownOrGoingDown(pod) {
				if vmiCopy.IsMigrationTarget() {
					log.Log.Object(vmi).V(2).Infof("setting VMI to WaitingForSync while scheduling because pod is down")
					vmiCopy.Status.Phase = virtv1.WaitingForSync
				} else {
					vmiCopy.Status.Phase = virtv1.Failed
				}
			}
		} else {
			if vmiCopy.IsMigrationTarget() {
				log.Log.Object(vmi).V(2).Infof("setting VMI to WaitingForSync while scheduling because pod does not exist")
				vmiCopy.Status.Phase = virtv1.WaitingForSync
			} else {
				log.Log.Object(vmi).V(5).Infof("setting VMI to failed during scheduling because pod does not exist")
				vmiCopy.Status.Phase = virtv1.Failed
			}
		}
	case vmi.IsFinal():
		podsOwnedByVMI, err := c.listPodsOwnedByVMI(vmi)
		if err != nil {
			return err
		}

		if len(podsOwnedByVMI) == 0 {
			log.Log.V(3).Object(vmi).Infof("all pods have been deleted, removing finalizer")
			controller.RemoveFinalizer(vmiCopy, virtv1.DeprecatedVirtualMachineInstanceFinalizer)
			controller.RemoveFinalizer(vmiCopy, virtv1.VirtualMachineInstanceFinalizer)
			if vmiCopy.Labels != nil {
				delete(vmiCopy.Labels, virtv1.OutdatedLauncherImageLabel)
			}
			vmiCopy.Status.LauncherContainerImageVersion = ""
		}

		if !c.hasOwnerVM(vmi) && len(vmiCopy.Finalizers) > 0 {
			// if there's no owner VM around still, then remove the VM controller's finalizer if it exists
			controller.RemoveFinalizer(vmiCopy, virtv1.VirtualMachineControllerFinalizer)
		}

	case vmi.IsRunning():
		if !vmiPodExists {
			log.Log.Object(vmi).V(5).Infof("setting VMI to failed while running because pod does not exist")
			vmiCopy.Status.Phase = virtv1.Failed
			break
		}

		if pod.Status.Phase == k8sv1.PodSucceeded && vmi.IsDecentralizedMigration() && vmi.Status.MigrationState != nil && vmi.Status.MigrationState.Completed {
			vmiCopy.Status.Phase = virtv1.Succeeded
			break
		}

		// Storage
		if err := c.updateVolumeStatus(vmiCopy, pod, dataVolumes); err != nil {
			return err
		}

		// Network
		if err := c.netStatusUpdater.Update(vmiCopy, pod); err != nil {
			log.Log.Errorf("failed to update the interface status: %v", err)
		}

		if c.requireCPUHotplug(vmiCopy) {
			syncHotplugCondition(vmiCopy, virtv1.VirtualMachineInstanceVCPUChange)
		}

		if c.requireMemoryHotplug(vmiCopy) {
			c.syncMemoryHotplug(vmiCopy)
		}

		if c.requireVolumesUpdate(vmiCopy) {
			c.syncVolumesUpdate(vmiCopy)
		}

		c.syncMigrationRequiredCondition(vmiCopy, pod)

	case vmi.IsScheduled():
		if !vmiPodExists || (vmiCopy.IsMigrationTarget() && controller.PodIsDown(pod)) || migrationTargetFailed {
			if vmiCopy.IsMigrationTarget() {
				log.Log.Object(vmi).V(2).Infof("setting VMI to WaitingForSync while scheduled because pod does not exist, is down, or migration failed")
				vmiCopy.Status.Phase = virtv1.WaitingForSync
				if vmiCopy.Status.MigrationState != nil {
					vmiCopy.Status.MigrationState.Failed = true
					vmiCopy.Status.MigrationState.Completed = true
					vmiCopy.Status.MigrationState.EndTimestamp = new(metav1.Now())
				}
				break
			}
			log.Log.Object(vmi).V(5).Infof("setting VMI to failed while scheduled because pod does not exist")
			vmiCopy.Status.Phase = virtv1.Failed
			break
		}

		if err := c.updateVolumeStatus(vmiCopy, pod, dataVolumes); err != nil {
			return err
		}
	case vmi.IsWaitingForSync():
		if vmi.DeletionTimestamp != nil {
			// Deleted VMI while waiting for sync, remove finalizers.
			log.Log.Object(vmi).V(1).Infof("deleting VMI while waiting for sync, removing finalizers")
			controller.RemoveFinalizer(vmiCopy, virtv1.DeprecatedVirtualMachineInstanceFinalizer)
			controller.RemoveFinalizer(vmiCopy, virtv1.VirtualMachineInstanceFinalizer)

			if !c.hasOwnerVM(vmi) && len(vmiCopy.Finalizers) > 0 {
				// if there's no owner VM around still, then remove the VM controller's finalizer if it exists
				controller.RemoveFinalizer(vmiCopy, virtv1.VirtualMachineControllerFinalizer)
			}
		} else if vmiPodExists && !migrationTargetFailed && !(vmiCopy.IsMigrationTarget() && controller.PodIsDown(pod)) {
			vmiCopy.Status.Phase = virtv1.Scheduling
		}
	default:
		return fmt.Errorf("unknown vmi phase %v", vmi.Status.Phase)
	}

	if vmiCopy.IsMarkedForEviction() {
		if !conditionManager.HasConditionWithStatus(vmiCopy, virtv1.VirtualMachineInstanceEvictionRequested, k8sv1.ConditionTrue) {
			now := v1.Now()
			conditionManager.UpdateCondition(vmiCopy, &virtv1.VirtualMachineInstanceCondition{
				Type:               virtv1.VirtualMachineInstanceEvictionRequested,
				Status:             k8sv1.ConditionTrue,
				Reason:             virtv1.VirtualMachineInstanceReasonEvictionRequested,
				Message:            "VMI is marked for eviction",
				LastProbeTime:      now,
				LastTransitionTime: now,
			})
		}
	} else {
		conditionManager.RemoveCondition(vmiCopy, virtv1.VirtualMachineInstanceEvictionRequested)
	}

	// VMI is owned by virt-handler, so patch instead of update
	if vmi.IsRunning() || vmi.IsScheduled() {
		patchSet := prepareVMIPatch(vmi, vmiCopy)
		if patchSet.IsEmpty() {
			return nil
		}
		patchBytes, err := patchSet.GeneratePayload()
		if err != nil {
			return fmt.Errorf("error preparing VMI patch: %v", err)
		}

		log.Log.Object(vmi).V(5).Infof("patching VMI: %s", string(patchBytes))
		_, err = c.clientset.VirtualMachineInstance(vmi.Namespace).Patch(context.Background(), vmi.Name, types.JSONPatchType, patchBytes, v1.PatchOptions{})
		// We could not retry if the "test" fails but we have no sane way to detect that right now: https://github.com/kubernetes/kubernetes/issues/68202 for details
		// So just retry like with any other errors
		if err != nil {
			return fmt.Errorf("patching of vmi conditions and activePods failed: %v", err)
		}
		metrics.VMISynced(vmi.Namespace, vmi.Name)

		return nil
	}

	reason := ""
	if syncErr != nil {
		reason = syncErr.Reason()
	}
	conditionManager.CheckFailure(vmiCopy, syncErr, reason)
	controller.SetVMIPhaseTransitionTimestamp(&vmi.Status, &vmiCopy.Status)

	// If we detect a change on the vmi we update the vmi
	vmiChanged := !equality.Semantic.DeepEqual(vmi.Status, vmiCopy.Status) || !equality.Semantic.DeepEqual(vmi.Finalizers, vmiCopy.Finalizers) || !equality.Semantic.DeepEqual(vmi.Annotations, vmiCopy.Annotations) || !equality.Semantic.DeepEqual(vmi.Labels, vmiCopy.Labels)
	if vmiChanged {
		c.vmiExpectations.SetExpectations(key, 1, 0)
		_, err = c.clientset.VirtualMachineInstance(vmi.Namespace).Update(context.Background(), vmiCopy, v1.UpdateOptions{})
		if err != nil {
			c.vmiExpectations.SetExpectations(key, 0, 0)
			return err
		}
		metrics.VMISynced(vmiCopy.Namespace, vmiCopy.Name)
	}

	return nil
}

func (c *Controller) addTopologyHints(vmi *virtv1.VirtualMachineInstance, vmiCopy *virtv1.VirtualMachineInstance) error {
	if vmi.Status.TopologyHints == nil {
		if topologyHints, tscRequirement, err := c.topologyHinter.TopologyHintsForVMI(vmi); err != nil && tscRequirement == topology.RequiredForBoot {
			c.recorder.Event(vmi, k8sv1.EventTypeWarning, controller.FailedGatherhingClusterTopologyHints, err.Error())
			return common.NewSyncError(err, controller.FailedGatherhingClusterTopologyHints)
		} else if topologyHints != nil {
			vmiCopy.Status.TopologyHints = topologyHints
		}
	}
	return nil
}

// prepareVMIPatch generates a patch set for updating the VMI status.
func prepareVMIPatch(oldVMI, newVMI *virtv1.VirtualMachineInstance) *patch.PatchSet {
	patchSet := patch.New()

	// TODO(vladikr): Move to storage
	if !equality.Semantic.DeepEqual(newVMI.Status.VolumeStatus, oldVMI.Status.VolumeStatus) {
		// VolumeStatus changed which means either removed or added volumes.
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
	// We don't own the object anymore, so patch instead of update
	vmiConditions := controller.NewVirtualMachineInstanceConditionManager()
	if !vmiConditions.ConditionsEqual(oldVMI, newVMI) {
		patchSet.AddOption(
			patch.WithTest("/status/conditions", oldVMI.Status.Conditions),
			patch.WithReplace("/status/conditions", newVMI.Status.Conditions),
		)
		log.Log.V(3).Object(oldVMI).Infof("Patching VMI conditions")
	}

	if !equality.Semantic.DeepEqual(newVMI.Status.ActivePods, oldVMI.Status.ActivePods) {
		patchSet.AddOption(
			patch.WithTest("/status/activePods", oldVMI.Status.ActivePods),
			patch.WithReplace("/status/activePods", newVMI.Status.ActivePods),
		)
		log.Log.V(3).Object(oldVMI).Infof("Patching VMI activePods")
	}

	if newVMI.Status.Phase != oldVMI.Status.Phase {
		patchSet.AddOption(
			patch.WithTest("/status/phase", oldVMI.Status.Phase),
			patch.WithReplace("/status/phase", newVMI.Status.Phase),
		)
		log.Log.V(3).Object(oldVMI).Infof("Patching VMI phase")
	}

	if newVMI.Status.LauncherContainerImageVersion != oldVMI.Status.LauncherContainerImageVersion {
		if oldVMI.Status.LauncherContainerImageVersion == "" {
			patchSet.AddOption(patch.WithAdd("/status/launcherContainerImageVersion", newVMI.Status.LauncherContainerImageVersion))
		} else {
			patchSet.AddOption(
				patch.WithTest("/status/launcherContainerImageVersion", oldVMI.Status.LauncherContainerImageVersion),
				patch.WithReplace("/status/launcherContainerImageVersion", newVMI.Status.LauncherContainerImageVersion),
			)
		}
	}

	if !equality.Semantic.DeepEqual(oldVMI.Labels, newVMI.Labels) {
		if oldVMI.Labels == nil {
			patchSet.AddOption(patch.WithAdd("/metadata/labels", newVMI.Labels))
		} else {
			patchSet.AddOption(
				patch.WithTest("/metadata/labels", oldVMI.Labels),
				patch.WithReplace("/metadata/labels", newVMI.Labels),
			)
		}
	}

	if !equality.Semantic.DeepEqual(oldVMI.Finalizers, newVMI.Finalizers) {
		if oldVMI.Finalizers == nil {
			patchSet.AddOption(patch.WithAdd("/metadata/finalizers", newVMI.Finalizers))
		} else {
			patchSet.AddOption(
				patch.WithTest("/metadata/finalizers", oldVMI.Finalizers),
				patch.WithReplace("/metadata/finalizers", newVMI.Finalizers),
			)
		}
	}

	// Sort network interfaces by name to ensure that the order does not affect the equality check.
	// Prior to this an API patch flood would occur - see: https://github.com/kubevirt/kubevirt/issues/14442
	cmpFunc := func(a, b virtv1.VirtualMachineInstanceNetworkInterface) int {
		return strings.Compare(a.Name, b.Name)
	}
	newInterfaces := slices.SortedFunc(slices.Values(newVMI.Status.Interfaces), cmpFunc)
	oldInterfaces := slices.SortedFunc(slices.Values(oldVMI.Status.Interfaces), cmpFunc)

	// TODO(vladikr): Move to networking
	if !equality.Semantic.DeepEqual(newInterfaces, oldInterfaces) {
		patchSet.AddOption(
			patch.WithTest("/status/interfaces", oldVMI.Status.Interfaces),
			patch.WithAdd("/status/interfaces", newVMI.Status.Interfaces),
		)
		log.Log.V(3).Object(oldVMI).Infof("Patching Interface Status")
	}

	return patchSet
}

// These "dynamic" annotations/labels are Pod annotations/labels which may diverge from the VMI over time that we want to keep in sync.
func (c *Controller) syncDynamicAnnotationsAndLabelsToPod(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) (*k8sv1.Pod, error) {
	patchSet := patch.New()
	newPodAnnotations := maps.Clone(pod.Annotations)
	if newPodAnnotations == nil {
		newPodAnnotations = map[string]string{}
	}
	newPodLabels := maps.Clone(pod.Labels)
	if newPodLabels == nil {
		newPodLabels = map[string]string{}
	}

	syncMap := func(patterns []string, vmiMap, podNewMap, podOrigMap map[string]string, subPath string) {
		changed := false

		syncKey := func(key string) {
			vmiVal, vmiExists := vmiMap[key]
			podVal, podExists := podNewMap[key]
			if vmiExists == podExists && vmiVal == podVal {
				return
			}
			changed = true
			if !vmiExists {
				delete(podNewMap, key)
				return
			}
			podNewMap[key] = vmiVal
		}

		syncPrefix := func(prefix string) {
			visited := map[string]struct{}{}
			for key := range vmiMap {
				if strings.HasPrefix(key, prefix) {
					visited[key] = struct{}{}
					syncKey(key)
				}
			}
			for key := range podNewMap {
				if strings.HasPrefix(key, prefix) {
					if _, ok := visited[key]; ok {
						continue
					}
					visited[key] = struct{}{}
					syncKey(key)
				}
			}
		}

		for _, pattern := range patterns {
			if pattern == "" {
				continue
			}
			if before, ok := strings.CutSuffix(pattern, "*"); ok {
				prefix := before
				// Reject bare "*" to prevent accidental sync-all. Only prefix wildcards like "vendor.io/*" are supported.
				if prefix == "" {
					continue
				}
				syncPrefix(prefix)
				continue
			}
			syncKey(pattern)
		}

		if !changed {
			return
		}

		if podOrigMap == nil {
			patchSet.AddOption(patch.WithAdd("/metadata/"+subPath, podNewMap))
		} else {
			patchSet.AddOption(
				patch.WithTest("/metadata/"+subPath, podOrigMap),
				patch.WithReplace("/metadata/"+subPath, podNewMap),
			)
		}
	}

	dynamicLabels := []string{virtv1.NodeNameLabel, virtv1.OutdatedLauncherImageLabel}
	dynamicLabels = append(dynamicLabels, c.additionalLauncherLabelsSync...)

	generatedAnnotations, err := c.storageAnnotationsGenerator.Generate(vmi)
	if err != nil {
		return pod, fmt.Errorf("failed to generate storage annotations: %v", err)
	}

	dynamicAnnotations := []string{descheduler.EvictPodAnnotationKeyAlpha, descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction}
	dynamicAnnotations = append(dynamicAnnotations, c.additionalLauncherAnnotationsSync...)
	dynamicAnnotations = append(dynamicAnnotations, c.storageAnnotationsGenerator.ManagedAnnotationKeys()...)

	syncMap(
		dynamicLabels,
		vmi.Labels, newPodLabels, pod.ObjectMeta.Labels, "labels",
	)

	annotationsToSync := maps.Clone(vmi.Annotations)
	maps.Copy(annotationsToSync, generatedAnnotations)

	syncMap(
		dynamicAnnotations,
		annotationsToSync, newPodAnnotations, pod.ObjectMeta.Annotations, "annotations",
	)

	if patchSet.IsEmpty() {
		return pod, nil
	}

	patchBytes, err := patchSet.GeneratePayload()
	if err != nil {
		return pod, err
	}

	updatedPod, err := c.clientset.CoreV1().Pods(pod.Namespace).Patch(
		context.Background(), pod.Name, types.JSONPatchType, patchBytes, v1.PatchOptions{},
	)
	if err != nil {
		log.Log.Object(pod).Errorf("failed to sync dynamic pod annotations and labels during sync: %v", err)
		return pod, err
	}

	return updatedPod, nil
}

func (c *Controller) setLauncherContainerInfo(vmi *virtv1.VirtualMachineInstance, curPodImage string) *virtv1.VirtualMachineInstance {
	if curPodImage != "" && curPodImage != c.templateService.GetLauncherImage() {
		if vmi.Labels == nil {
			vmi.Labels = map[string]string{}
		}
		vmi.Labels[virtv1.OutdatedLauncherImageLabel] = ""
	} else {
		if vmi.Labels != nil {
			delete(vmi.Labels, virtv1.OutdatedLauncherImageLabel)
		}
	}
	vmi.Status.LauncherContainerImageVersion = curPodImage
	return vmi
}

func (c *Controller) hasOwnerVM(vmi *virtv1.VirtualMachineInstance) bool {
	controllerRef := v1.GetControllerOf(vmi)
	if controllerRef == nil || controllerRef.Kind != virtv1.VirtualMachineGroupVersionKind.Kind {
		return false
	}
	obj, exists, _ := c.vmStore.GetByKey(controller.NamespacedKey(vmi.Namespace, controllerRef.Name))
	if !exists {
		return false
	}
	ownerVM := obj.(*virtv1.VirtualMachine)
	return controllerRef.UID == ownerVM.UID
}

// syncReadyConditionFromPod sets the VMI Ready condition from the pod state. A pod scheduled
// but not yet ready to start its containers is reported once past a grace period; while still
// within it, the VMI is re-enqueued to re-check, since a stuck pod emits no further updates.
func (c *Controller) syncReadyConditionFromPod(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) {
	vmiConditions := controller.NewVirtualMachineInstanceConditionManager()
	podConditions := controller.NewPodConditionManager()
	now := v1.Now()
	if pod == nil || isTempPod(pod) {
		vmiConditions.UpdateCondition(vmi, &virtv1.VirtualMachineInstanceCondition{
			Type:               virtv1.VirtualMachineInstanceReady,
			Status:             k8sv1.ConditionFalse,
			Reason:             virtv1.PodNotExistsReason,
			Message:            "virt-launcher pod has not yet been scheduled",
			LastProbeTime:      now,
			LastTransitionTime: now,
		})
	} else if controller.IsPodDownOrGoingDown(pod) {
		vmiConditions.UpdateCondition(vmi, &virtv1.VirtualMachineInstanceCondition{
			Type:               virtv1.VirtualMachineInstanceReady,
			Status:             k8sv1.ConditionFalse,
			Reason:             virtv1.PodTerminatingReason,
			Message:            "virt-launcher pod is terminating",
			LastProbeTime:      now,
			LastTransitionTime: now,
		})
	} else if !vmi.IsRunning() {
		reason := virtv1.GuestNotRunningReason
		message := "Guest VM is not reported as running"
		// Past the grace period, report a pod stuck not-ready-to-start-containers (e.g. a
		// failed sandbox setup) with a stable, cause-agnostic reason so consumers have a
		// single signal to watch. Forward the pod condition's message when present (e.g.
		// "no pod sandbox exists") to spare users inspecting the pod, falling back to a
		// generic one for kubelets that omit it; while still pending, re-enqueue to
		// re-check when grace elapses.
		if remaining, awaiting := notReadyToStartContainersGrace(pod); awaiting {
			if remaining <= 0 {
				reason = controller.PodNotReadyToStartContainersReason
				message = "virt-launcher pod is not yet ready to start containers"
				if cond := podConditions.GetCondition(pod, k8sv1.PodReadyToStartContainers); cond != nil && cond.Message != "" {
					message = cond.Message
				}
			} else {
				c.Queue.AddAfter(controller.VirtualMachineInstanceKey(vmi), remaining)
			}
		}
		vmiConditions.UpdateCondition(vmi, &virtv1.VirtualMachineInstanceCondition{
			Type:               virtv1.VirtualMachineInstanceReady,
			Status:             k8sv1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			LastProbeTime:      now,
			LastTransitionTime: now,
		})
	} else if podReadyCond := podConditions.GetCondition(pod, k8sv1.PodReady); podReadyCond != nil {
		vmiConditions.UpdateCondition(vmi, &virtv1.VirtualMachineInstanceCondition{
			Type:               virtv1.VirtualMachineInstanceReady,
			Status:             podReadyCond.Status,
			Reason:             podReadyCond.Reason,
			Message:            podReadyCond.Message,
			LastProbeTime:      podReadyCond.LastProbeTime,
			LastTransitionTime: podReadyCond.LastTransitionTime,
		})
	} else {
		vmiConditions.UpdateCondition(vmi, &virtv1.VirtualMachineInstanceCondition{
			Type:               virtv1.VirtualMachineInstanceReady,
			Status:             k8sv1.ConditionFalse,
			Reason:             virtv1.PodConditionMissingReason,
			Message:            "virt-launcher pod is missing the Ready condition",
			LastProbeTime:      now,
			LastTransitionTime: now,
		})
	}
}

func (c *Controller) syncPausedConditionToPod(vmi *virtv1.VirtualMachineInstance, originalPod *k8sv1.Pod) error {
	vmiConditions := controller.NewVirtualMachineInstanceConditionManager()
	podConditions := controller.NewPodConditionManager()
	newPod := originalPod.DeepCopy()
	now := v1.Now()
	if vmiConditions.HasConditionWithStatus(vmi, virtv1.VirtualMachineInstancePaused, k8sv1.ConditionTrue) {
		if podConditions.HasConditionWithStatus(originalPod, virtv1.VirtualMachineUnpaused, k8sv1.ConditionTrue) {
			podConditions.UpdateCondition(newPod, &k8sv1.PodCondition{
				Type:               virtv1.VirtualMachineUnpaused,
				Status:             k8sv1.ConditionFalse,
				Reason:             "Paused",
				Message:            "the virtual machine is paused",
				LastProbeTime:      now,
				LastTransitionTime: now,
			})
		}
	} else {
		if !podConditions.HasConditionWithStatus(originalPod, virtv1.VirtualMachineUnpaused, k8sv1.ConditionTrue) {
			podConditions.UpdateCondition(newPod, &k8sv1.PodCondition{
				Type:               virtv1.VirtualMachineUnpaused,
				Status:             k8sv1.ConditionTrue,
				Reason:             "NotPaused",
				Message:            "the virtual machine is not paused",
				LastProbeTime:      now,
				LastTransitionTime: now,
			})
		}
	}
	if podConditions.ConditionsEqual(originalPod, newPod) {
		return nil
	}
	originalBytes, err := json.Marshal(originalPod)
	if err != nil {
		return fmt.Errorf("could not serialize original object: %v", err)
	}
	modifiedBytes, err := json.Marshal(newPod)
	patchBytes, err := strategicpatch.CreateTwoWayMergePatch(originalBytes, modifiedBytes, k8sv1.Pod{})
	if err != nil {
		return fmt.Errorf("error preparing pod patch: %v", err)
	}
	log.Log.V(3).Object(originalPod).Infof("Patching pod conditions")
	_, err = c.clientset.CoreV1().Pods(originalPod.Namespace).Patch(context.TODO(), originalPod.Name, types.StrategicMergePatchType, patchBytes, v1.PatchOptions{}, "status")
	// We could not retry if the "test" fails but we have no sane way to detect that right now:
	// https://github.com/kubernetes/kubernetes/issues/68202 for details
	// So just retry like with any other errors
	if err != nil {
		log.Log.Object(originalPod).Errorf("Patching of pod conditions failed: %v", err)
		return fmt.Errorf("patching of pod conditions failed: %v", err)
	}
	return nil
}

// isContainerImageErrorReason reports whether a container waiting reason indicates an image
// reference or pull failure for a containerDisk volume.
func isContainerImageErrorReason(reason string) bool {
	return reason == controller.ErrImagePullReason ||
		reason == controller.ImagePullBackOffReason ||
		reason == controller.InvalidImageNameReason
}

// checkForContainerImageError checks if an error has occurred while handling the image of any of the pod's containers
// (including init containers), and returns a syncErr with the details of the error, or nil otherwise.
func checkForContainerImageError(pod *k8sv1.Pod) common.SyncError {
	containerStatuses := append(append([]k8sv1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
	for _, containerStatus := range containerStatuses {
		if containerStatus.State.Waiting == nil {
			continue
		}
		reason := containerStatus.State.Waiting.Reason
		if isContainerImageErrorReason(reason) {
			return common.NewSyncError(fmt.Errorf("%s", containerStatus.State.Waiting.Message), reason)
		}
	}
	return nil
}

const (
	// Give kubelet time to mount volumes before virt-controller reads pod events.
	volumeMountFailureGracePeriod = 30 * time.Second
	volumeMountRetryInterval      = 15 * time.Second
	volumeMountMaxRetries         = 6
	// Kubelet waits up to 2 minutes and 2 seconds between retries of a failed mount.
	// An event older than that, plus one check, is no longer being reported.
	volumeMountFailureFreshness = 2*time.Minute + 2*time.Second + volumeMountRetryInterval
	// Same limit as a Kubernetes condition message.
	maxSyncConditionMessageLen = 32 * 1024
	// Kubelet uses this text when the event names the volume that failed to mount.
	volumeMountSetupFailure = "MountVolume.SetUp failed"
)

// checkForVolumeMountError checks if kubelet reported FailedMount for the virt-launcher pod
// and returns a syncErr with the event message, or nil otherwise.
// Every volume kubelet is still reporting is included. A condition recorded
// before this pod is dropped so the new pod's events can be stored.
func (c *Controller) checkForVolumeMountError(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) common.SyncError {
	if !isPodBlockedOnVolumeMount(pod) {
		return nil
	}
	dropFailedMountFromPreviousPod(vmi, pod)

	key := controller.VirtualMachineInstanceKey(vmi)
	waited := time.Since(volumeMountCheckStart(pod))
	if waited < volumeMountFailureGracePeriod {
		c.Queue.AddAfter(key, volumeMountFailureGracePeriod-waited)
		return nil
	}

	message, specific, err := c.findFailedMountMessage(pod)
	if err != nil {
		log.Log.Object(vmi).Errorf("failed to list virt-launcher pod events: %v", err)
		if failedMount := currentFailedMountError(vmi); failedMount != nil {
			c.Queue.AddAfter(key, volumeMountRetryInterval)
			return failedMount
		}
		if shouldRetryVolumeMountCheck(pod) {
			c.Queue.AddAfter(key, volumeMountRetryInterval)
		}
		return nil
	}
	// A timeout event does not name the volume. Keep looking for one that does
	// until the retries run out.
	if message == "" || (!specific && shouldRetryVolumeMountCheck(pod)) {
		if shouldRetryVolumeMountCheck(pod) {
			c.Queue.AddAfter(key, volumeMountRetryInterval)
		}
		return nil
	}

	message = truncateSyncConditionMessage(message)
	c.Queue.AddAfter(key, volumeMountRetryInterval)
	return failedMountSyncError(vmi, message)
}

func isPodBlockedOnVolumeMount(pod *k8sv1.Pod) bool {
	if pod == nil || pod.DeletionTimestamp != nil || pod.Status.Phase != k8sv1.PodPending {
		return false
	}
	return controller.NewPodConditionManager().HasConditionWithStatus(pod, k8sv1.PodScheduled, k8sv1.ConditionTrue)
}

func currentFailedMountError(vmi *virtv1.VirtualMachineInstance) common.SyncError {
	cond := controller.NewVirtualMachineInstanceConditionManager().GetCondition(vmi, virtv1.VirtualMachineInstanceSynchronized)
	if cond == nil || cond.Status != k8sv1.ConditionFalse || cond.Reason != controller.FailedMountReason {
		return nil
	}
	return common.NewSyncError(fmt.Errorf("%s", cond.Message), controller.FailedMountReason)
}

// dropFailedMountFromPreviousPod removes a FailedMount condition recorded for an older pod.
// CheckFailure does not change the message when the reason stays the same.
func dropFailedMountFromPreviousPod(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) {
	conditionManager := controller.NewVirtualMachineInstanceConditionManager()
	cond := conditionManager.GetCondition(vmi, virtv1.VirtualMachineInstanceSynchronized)
	if cond == nil || cond.Status != k8sv1.ConditionFalse || cond.Reason != controller.FailedMountReason {
		return
	}
	if !pod.CreationTimestamp.IsZero() && cond.LastTransitionTime.Before(&pod.CreationTimestamp) {
		conditionManager.RemoveCondition(vmi, virtv1.VirtualMachineInstanceSynchronized)
	}
}

// failedMountSyncError returns the FailedMount syncErr for message.
// CheckFailure does not change the message when the reason stays the same,
// so a different message replaces the recorded condition.
func failedMountSyncError(vmi *virtv1.VirtualMachineInstance, message string) common.SyncError {
	conditionManager := controller.NewVirtualMachineInstanceConditionManager()
	cond := conditionManager.GetCondition(vmi, virtv1.VirtualMachineInstanceSynchronized)
	if cond != nil && cond.Status == k8sv1.ConditionFalse && cond.Reason == controller.FailedMountReason && cond.Message != message {
		conditionManager.RemoveCondition(vmi, virtv1.VirtualMachineInstanceSynchronized)
	}
	return common.NewSyncError(fmt.Errorf("%s", message), controller.FailedMountReason)
}

func shouldRetryVolumeMountCheck(pod *k8sv1.Pod) bool {
	deadline := volumeMountFailureGracePeriod + volumeMountRetryInterval*time.Duration(volumeMountMaxRetries)
	return time.Since(volumeMountCheckStart(pod)) < deadline
}

// volumeMountCheckStart is when kubelet can start mounting volumes for this pod.
func volumeMountCheckStart(pod *k8sv1.Pod) time.Time {
	cond := controller.NewPodConditionManager().GetCondition(pod, k8sv1.PodScheduled)
	if cond != nil && cond.Status == k8sv1.ConditionTrue && !cond.LastTransitionTime.IsZero() {
		return cond.LastTransitionTime.Time
	}
	return pod.CreationTimestamp.Time
}

func (c *Controller) findFailedMountMessage(pod *k8sv1.Pod) (message string, specific bool, err error) {
	events, err := c.clientset.CoreV1().Events(pod.Namespace).List(context.Background(), metav1.ListOptions{
		FieldSelector: fmt.Sprintf("involvedObject.uid=%s", pod.UID),
	})
	if err != nil {
		return "", false, err
	}

	now := time.Now()
	latestByVolume := map[string]*k8sv1.Event{}
	var newestGeneric *k8sv1.Event
	for i := range events.Items {
		event := &events.Items[i]
		if event.Reason != controller.FailedMountReason || event.InvolvedObject.UID != pod.UID || event.Message == "" {
			continue
		}
		if !mountEventIsFresh(event, now) {
			continue
		}
		if !strings.Contains(event.Message, volumeMountSetupFailure) {
			if newestGeneric == nil || eventHappenedAfter(event, newestGeneric) {
				newestGeneric = event
			}
			continue
		}
		name, ok := mountedVolumeName(event.Message)
		if !ok {
			name = event.Message
		}
		previous := latestByVolume[name]
		if previous == nil || eventHappenedAfter(event, previous) {
			latestByVolume[name] = event
		}
	}
	if len(latestByVolume) > 0 {
		names := slices.Sorted(maps.Keys(latestByVolume))
		parts := make([]string, 0, len(names))
		for _, name := range names {
			parts = append(parts, latestByVolume[name].Message)
		}
		return strings.Join(parts, "\n"), true, nil
	}
	if newestGeneric != nil {
		return newestGeneric.Message, false, nil
	}
	return "", false, nil
}

func mountEventIsFresh(event *k8sv1.Event, now time.Time) bool {
	return !eventTime(event).Before(now.Add(-volumeMountFailureFreshness))
}

func mountedVolumeName(message string) (string, bool) {
	const prefix = `MountVolume.SetUp failed for volume "`
	if !strings.HasPrefix(message, prefix) {
		return "", false
	}
	name, _, found := strings.Cut(message[len(prefix):], `"`)
	if !found || name == "" {
		return "", false
	}
	return name, true
}

func eventHappenedAfter(event, other *k8sv1.Event) bool {
	return eventTime(event).After(eventTime(other))
}

func eventTime(event *k8sv1.Event) time.Time {
	if !event.LastTimestamp.IsZero() {
		return event.LastTimestamp.Time
	}
	if !event.EventTime.IsZero() {
		return event.EventTime.Time
	}
	return event.FirstTimestamp.Time
}

func truncateSyncConditionMessage(message string) string {
	if len(message) <= maxSyncConditionMessageLen {
		return message
	}
	truncated := message[:maxSyncConditionMessageLen]
	for !utf8.ValidString(truncated) {
		truncated = truncated[:len(truncated)-1]
	}
	return truncated
}

// isPodNotReadyToStartContainers reports whether a scheduled, non-terminating pod has
// PodReadyToStartContainers=False. Only a present+False condition counts, so its absence
// on clusters that do not emit it is never treated as a failure.
func isPodNotReadyToStartContainers(pod *k8sv1.Pod) bool {
	if pod.Status.Phase != k8sv1.PodPending || pod.DeletionTimestamp != nil {
		return false
	}
	podConditions := controller.NewPodConditionManager()
	if !podConditions.HasConditionWithStatus(pod, k8sv1.PodScheduled, k8sv1.ConditionTrue) {
		return false
	}
	return podConditions.HasConditionWithStatus(pod, k8sv1.PodReadyToStartContainers, k8sv1.ConditionFalse)
}

// notReadyToStartContainersGrace reports whether the pod is awaiting its containers (see
// isPodNotReadyToStartContainers) and, if so, the grace remaining before it is reported
// (non-positive once elapsed). Measured from the PodReadyToStartContainers transition time,
// falling back to pod creation time when that is missing so a just-created pod is not reported
// early.
func notReadyToStartContainersGrace(pod *k8sv1.Pod) (time.Duration, bool) {
	if !isPodNotReadyToStartContainers(pod) {
		return 0, false
	}
	since := pod.CreationTimestamp.Time
	if cond := controller.NewPodConditionManager().GetCondition(pod, k8sv1.PodReadyToStartContainers); cond != nil && !cond.LastTransitionTime.IsZero() {
		since = cond.LastTransitionTime.Time
	}
	return notReadyToStartContainersGracePeriod - time.Since(since), true
}

func (c *Controller) deleteAllMatchingPods(vmi *virtv1.VirtualMachineInstance) error {
	pods, err := c.listPodsOwnedByVMI(vmi)
	if err != nil {
		return err
	}
	vmiKey := controller.VirtualMachineInstanceKey(vmi)
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil && !isPodFinal(pod) {
			continue
		}
		if err = c.deletePod(vmiKey, pod, v1.DeleteOptions{}); err != nil {
			c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, controller.FailedDeletePodReason, "Failed to delete virtual machine pod %s", pod.Name)
			return err
		}
		c.recorder.Eventf(vmi, k8sv1.EventTypeNormal, controller.SuccessfulDeletePodReason, "Deleted virtual machine pod %s", pod.Name)
	}
	return nil
}

func isPodFinal(pod *k8sv1.Pod) bool {
	return pod.Status.Phase == k8sv1.PodSucceeded || pod.Status.Phase == k8sv1.PodFailed
}

func (c *Controller) listPodsFromNamespace(namespace string) ([]*k8sv1.Pod, error) {
	objs, err := c.podIndexer.ByIndex(cache.NamespaceIndex, namespace)
	if err != nil {
		return nil, err
	}
	pods := []*k8sv1.Pod{}
	for _, obj := range objs {
		pod := obj.(*k8sv1.Pod)
		pods = append(pods, pod)
	}
	return pods, nil
}

func (c *Controller) listPodsOwnedByVMI(vmi *virtv1.VirtualMachineInstance) ([]*k8sv1.Pod, error) {
	pods, err := c.listPodsFromNamespace(vmi.Namespace)
	if err != nil {
		return nil, err
	}
	var ownedPods []*k8sv1.Pod
	for _, pod := range pods {
		if v1.IsControlledBy(pod, vmi) {
			ownedPods = append(ownedPods, pod)
		}
	}
	return ownedPods, nil
}

func (c *Controller) setActivePods(vmi *virtv1.VirtualMachineInstance) (*virtv1.VirtualMachineInstance, error) {
	pods, err := c.listPodsOwnedByVMI(vmi)
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 && vmi.Status.ActivePods == nil {
		return vmi, nil
	}
	activePods := make(map[types.UID]string)
	for _, pod := range pods {
		if controller.PodIsDown(pod) {
			continue
		}
		activePods[pod.UID] = pod.Spec.NodeName
	}
	vmi.Status.ActivePods = activePods
	return vmi, nil
}

func (c *Controller) deletePod(vmiKey string, pod *k8sv1.Pod, options v1.DeleteOptions) error {
	c.podExpectations.ExpectDeletions(vmiKey, []string{controller.PodKey(pod)})
	err := c.clientset.CoreV1().Pods(pod.Namespace).Delete(context.Background(), pod.Name, options)
	if err != nil {
		c.podExpectations.DeletionObserved(vmiKey, controller.PodKey(pod))
		if k8serrors.IsNotFound(err) {
			return nil
		}
	}
	return err
}

func (c *Controller) createPod(key, namespace string, pod *k8sv1.Pod) (*k8sv1.Pod, error) {
	c.podExpectations.ExpectCreations(key, 1)
	pod, err := c.clientset.CoreV1().Pods(namespace).Create(context.Background(), pod, v1.CreateOptions{})
	if err != nil {
		c.podExpectations.CreationObserved(key)
	}
	return pod, err
}

func isTempPod(pod *k8sv1.Pod) bool {
	_, ok := pod.Annotations[virtv1.EphemeralProvisioningObject]
	return ok
}

func (c *Controller) cleanupWaitForFirstConsumerTemporaryPods(vmi *virtv1.VirtualMachineInstance, virtLauncherPod *k8sv1.Pod) error {
	triggerPods, err := c.waitForFirstConsumerTemporaryPods(vmi, virtLauncherPod)
	if err != nil {
		return err
	}
	return c.deleteRunningOrFinishedWFFCPods(vmi, triggerPods...)
}

func (c *Controller) deleteRunningOrFinishedWFFCPods(vmi *virtv1.VirtualMachineInstance, pods ...*k8sv1.Pod) error {
	for _, pod := range pods {
		err := c.deleteRunningFinishedOrFailedPod(vmi, pod)
		if err != nil && !k8serrors.IsNotFound(err) {
			c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, controller.FailedDeletePodReason, "Failed to delete WaitForFirstConsumer temporary pod %s", pod.Name)
			return err
		}
		c.recorder.Eventf(vmi, k8sv1.EventTypeNormal, controller.SuccessfulDeletePodReason, "Deleted WaitForFirstConsumer temporary pod %s", pod.Name)
	}
	return nil
}

func (c *Controller) deleteRunningFinishedOrFailedPod(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) error {
	zero := int64(0)
	if pod.Status.Phase == k8sv1.PodRunning || pod.Status.Phase == k8sv1.PodSucceeded || pod.Status.Phase == k8sv1.PodFailed {
		vmiKey := controller.VirtualMachineInstanceKey(vmi)
		return c.deletePod(vmiKey, pod, v1.DeleteOptions{GracePeriodSeconds: &zero})
	}
	return nil
}

func (c *Controller) waitForFirstConsumerTemporaryPods(vmi *virtv1.VirtualMachineInstance, virtLauncherPod *k8sv1.Pod) ([]*k8sv1.Pod, error) {
	var temporaryPods []*k8sv1.Pod
	// Get all pods from the namespace
	pods, err := c.listPodsFromNamespace(vmi.Namespace)
	if err != nil {
		return temporaryPods, err
	}
	for _, pod := range pods {
		// Cleanup candidates are temporary pods that are either controlled by the VMI or the virt launcher pod
		if !isTempPod(pod) {
			continue
		}
		if v1.IsControlledBy(pod, vmi) {
			temporaryPods = append(temporaryPods, pod)
		}
		if v1.IsControlledBy(pod, virtLauncherPod) {
			temporaryPods = append(temporaryPods, pod)
		}
	}
	return temporaryPods, nil
}

func (c *Controller) requireCPUHotplug(vmi *virtv1.VirtualMachineInstance) bool {
	if vmi.Status.CurrentCPUTopology == nil || vmi.Spec.Domain.CPU == nil || vmi.Spec.Domain.CPU.MaxSockets == 0 {
		return false
	}
	cpuTopoLogyFromStatus := &virtv1.CPU{
		Cores:   vmi.Status.CurrentCPUTopology.Cores,
		Sockets: vmi.Status.CurrentCPUTopology.Sockets,
		Threads: vmi.Status.CurrentCPUTopology.Threads,
	}
	return hardware.GetNumberOfVCPUs(vmi.Spec.Domain.CPU) != hardware.GetNumberOfVCPUs(cpuTopoLogyFromStatus)
}

func (c *Controller) requireMemoryHotplug(vmi *virtv1.VirtualMachineInstance) bool {
	if vmi.Status.Memory == nil || vmi.Spec.Domain.Memory == nil || vmi.Spec.Domain.Memory.Guest == nil || vmi.Spec.Domain.Memory.MaxGuest == nil {
		return false
	}
	return vmi.Spec.Domain.Memory.Guest.Value() != vmi.Status.Memory.GuestRequested.Value()
}

func (c *Controller) updateMemoryOverheadStatusFromPod(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) {
	if pod == nil || pod.Annotations == nil {
		return
	}
	overheadStr, exists := pod.Annotations[virtv1.MemoryOverheadAnnotationBytes]
	if !exists {
		return
	}
	overheadBytes, err := strconv.ParseInt(overheadStr, 10, 64)
	if err != nil {
		log.Log.Object(vmi).Warningf("Failed to parse memory overhead annotation: %v", err)
		return
	}
	overhead := resource.NewQuantity(overheadBytes, resource.BinarySI)
	if vmi.Status.Memory == nil {
		vmi.Status.Memory = &virtv1.MemoryStatus{}
	}
	vmi.Status.Memory.MemoryOverhead = overhead
}

func (c *Controller) syncMemoryHotplug(vmi *virtv1.VirtualMachineInstance) {
	syncHotplugCondition(vmi, virtv1.VirtualMachineInstanceMemoryChange)
	// store additionalGuestMemoryOverheadRatio
	overheadRatio := c.clusterConfig.GetConfig().AdditionalGuestMemoryOverheadRatio
	if overheadRatio != nil {
		if vmi.Labels == nil {
			vmi.Labels = map[string]string{}
		}
		vmi.Labels[virtv1.MemoryHotplugOverheadRatioLabel] = *overheadRatio
	}
}

func (c *Controller) syncMigrationRequiredCondition(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) {
	const pendingMigrationReEvalPeriod = 10 * time.Second

	if migrations.IsMigrating(vmi) {
		return
	}

	result := c.netMigrationEvaluator.Evaluate(vmi, pod)

	cm := controller.NewVirtualMachineInstanceConditionManager()
	existingCondition := cm.GetCondition(vmi, virtv1.VirtualMachineInstanceMigrationRequired)

	switch {
	case result == k8sv1.ConditionUnknown && existingCondition == nil:
		return
	case result == k8sv1.ConditionUnknown && existingCondition != nil:
		cm.RemoveCondition(vmi, virtv1.VirtualMachineInstanceMigrationRequired)
		return
	}

	if existingCondition != nil && existingCondition.Status == k8sv1.ConditionTrue {
		return
	}

	cm.UpdateCondition(vmi, newMigrationRequiredCondition(result))

	if result == k8sv1.ConditionTrue {
		return
	}

	// Re-enqueue the VMI object in order to make sure the VMI will be handled again after at most pendingMigrationReEvalPeriod.
	// This is done in order to handle a scenario where the status was set to `False`, and none of the objects
	// the VMI controller watches had changed.
	key, _ := controller.KeyFunc(vmi)
	c.Queue.AddAfter(key, pendingMigrationReEvalPeriod)
}

func newMigrationRequiredCondition(status k8sv1.ConditionStatus) *virtv1.VirtualMachineInstanceCondition {
	reason := virtv1.VirtualMachineInstanceReasonAutoMigrationDueToLiveUpdate
	if status == k8sv1.ConditionFalse {
		reason = virtv1.VirtualMachineInstanceReasonAutoMigrationPending
	}

	return &virtv1.VirtualMachineInstanceCondition{
		Type:               virtv1.VirtualMachineInstanceMigrationRequired,
		Status:             status,
		LastProbeTime:      v1.Time{},
		LastTransitionTime: v1.Now(),
		Reason:             reason,
		Message:            "",
	}
}
