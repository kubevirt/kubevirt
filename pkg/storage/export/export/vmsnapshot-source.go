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

package export

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"
	virtv1 "kubevirt.io/api/core/v1"
	exportv1 "kubevirt.io/api/export/v1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
	"kubevirt.io/client-go/log"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"kubevirt.io/kubevirt/pkg/pointer"

	"kubevirt.io/kubevirt/pkg/controller"

	"kubevirt.io/kubevirt/pkg/storage/snapshot"
)

const (
	allPVCsReady    = "AllPVCsReady"
	notAllPVCsReady = "NotAllPVCsReady"
)

type VMSnapshotSource struct {
	sourceVolumes        *sourceVolumes
	vmName               string
	vmManifestInputsFunc func() (*virtv1.VirtualMachine, []*cdiv1.DataVolume, error)
}

func NewVMSnapshotSource(sourceVolumes *sourceVolumes, vmName string, vmManifestInputsFunc func() (*virtv1.VirtualMachine, []*cdiv1.DataVolume, error)) *VMSnapshotSource {
	return &VMSnapshotSource{
		sourceVolumes:        sourceVolumes,
		vmName:               vmName,
		vmManifestInputsFunc: vmManifestInputsFunc,
	}
}

func (s *VMSnapshotSource) IsSourceAvailable() bool {
	return s.sourceVolumes.isSourceAvailable()
}

func (s *VMSnapshotSource) HasContent() bool {
	return s.sourceVolumes.hasContent()
}

func (s *VMSnapshotSource) SourceCondition() exportv1.Condition {
	return s.sourceVolumes.sourceCondition
}

func (s *VMSnapshotSource) ReadyCondition() exportv1.Condition {
	return s.sourceVolumes.ReadyCondition()
}

func (s *VMSnapshotSource) ConfigurePod(pod *corev1.Pod) {
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
		Name:  "EXPORT_VM_DEF_URI",
		Value: manifestsPath,
	})
	s.sourceVolumes.configurePodVolumes(pod)
}

func (s *VMSnapshotSource) ConfigureExportLink(exportLink *exportv1.VirtualMachineExportLink, paths *ServerPaths, vmExport *exportv1.VirtualMachineExport, pod *corev1.Pod, hostAndBase, scheme string) {
	volumeNamer := func(pvcName string) string {
		return strings.TrimPrefix(pvcName, fmt.Sprintf("%s-", vmExport.Name))
	}
	s.sourceVolumes.populateLink(exportLink, paths, pod, hostAndBase, scheme, volumeNamer)
}

func (s *VMSnapshotSource) UpdateStatus(vmExport *exportv1.VirtualMachineExport, pod *corev1.Pod, svc *corev1.Service) (time.Duration, error) {
	vmExport.Status.VirtualMachineName = pointer.P(s.vmName)

	if err := s.updateVMSnapshotExportStatusConditions(vmExport); err != nil {
		return 0, err
	}

	return 0, nil
}

func (s *VMSnapshotSource) ManifestData() (key string, data []byte, extra map[string]string, err error) {
	if s.vmManifestInputsFunc == nil {
		return "", nil, nil, nil
	}
	vm, dvs, err := s.vmManifestInputsFunc()
	if err != nil {
		return "", nil, nil, err
	}
	return vmManifestData(vm, dvs)
}

func (s *VMSnapshotSource) SupportsOCI() bool {
	return true
}

func (s *VMSnapshotSource) updateVMSnapshotExportStatusConditions(vmExportCopy *exportv1.VirtualMachineExport) error {
	// Handle no volumes case
	if !s.HasContent() {
		vmExportCopy.Status.Conditions = updateCondition(vmExportCopy.Status.Conditions, s.SourceCondition())
		if s.SourceCondition().Reason == noVolumeSnapshotReason || s.SourceCondition().Reason == VMSnapshotNotFoundReason {
			vmExportCopy.Status.Phase = exportv1.Skipped
		}
		return nil
	}

	condition := newVolumesCreatedCondition(corev1.ConditionFalse, notAllPVCsReady, "Not all PVCs are ready")

	allReady := true
	for _, volume := range s.sourceVolumes.volumes {
		if volume.pvc.Status.Phase != corev1.ClaimBound {
			allReady = false
			break
		}
	}
	if allReady {
		condition = newVolumesCreatedCondition(corev1.ConditionTrue, allPVCsReady, "")
	}

	vmExportCopy.Status.Conditions = updateCondition(vmExportCopy.Status.Conditions, condition)
	return nil
}

func (ctrl *VMExportController) handleVMSnapshot(obj interface{}) {
	if unknown, ok := obj.(cache.DeletedFinalStateUnknown); ok && unknown.Obj != nil {
		obj = unknown.Obj
	}

	if snapshot, ok := obj.(*snapshotv1.VirtualMachineSnapshot); ok {
		snapshotKey, _ := cache.MetaNamespaceKeyFunc(snapshot)
		keys, err := ctrl.VMExportInformer.GetIndexer().IndexKeys("vmsnapshot", snapshotKey)
		if err != nil {
			utilruntime.HandleError(err)
			return
		}
		for _, key := range keys {
			log.Log.V(3).Infof("Adding VMExport due to VMSnapshot %s", snapshotKey)
			ctrl.vmExportQueue.Add(key)
		}
	}
}

func (ctrl *VMExportController) getPVCFromSourceVMSnapshot(vmExport *exportv1.VirtualMachineExport) (*sourceVolumes, error) {
	vmSnapshot, exists, err := ctrl.getVmSnapshot(vmExport.Namespace, vmExport.Spec.Source.Name)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &sourceVolumes{
			volumes:         nil,
			inUse:           false,
			isPopulated:     false,
			readyCondition:  newReadyCondition(corev1.ConditionFalse, VMSnapshotNotFoundReason, fmt.Sprintf("VirtualMachineSnapshot %s/%s not found", vmExport.Namespace, vmExport.Spec.Source.Name)),
			sourceCondition: newVolumesCreatedCondition(corev1.ConditionFalse, noVolumeSnapshotReason, fmt.Sprintf("VirtualMachineSnapshot %s/%s does not contain any volume snapshots", vmExport.Namespace, vmExport.Spec.Source.Name)),
		}, nil
	}
	if vmSnapshot.Status != nil && vmSnapshot.Status.ReadyToUse != nil && *vmSnapshot.Status.ReadyToUse {
		volumesToExport, restoreableSnapshots, err := ctrl.restoreSourceVolumesFromVMSnapshot(vmExport, vmSnapshot)
		if err != nil {
			return nil, err
		}
		if len(volumesToExport) == restoreableSnapshots && restoreableSnapshots > 0 {
			return &sourceVolumes{
				volumes:         volumesToExport,
				inUse:           false,
				isPopulated:     true,
				readyCondition:  newReadyCondition(corev1.ConditionFalse, initializingReason, ""),
				sourceCondition: newVolumesCreatedCondition(corev1.ConditionTrue, allPVCsReady, ""),
			}, nil
		}
		if restoreableSnapshots == 0 {
			return &sourceVolumes{
				volumes:         nil,
				inUse:           false,
				isPopulated:     false,
				readyCondition:  newReadyCondition(corev1.ConditionFalse, initializingReason, ""),
				sourceCondition: newVolumesCreatedCondition(corev1.ConditionFalse, noVolumeSnapshotReason, fmt.Sprintf("VirtualMachineSnapshot %s/%s does not contain any volume snapshots", vmExport.Namespace, vmExport.Spec.Source.Name)),
			}, nil
		}
		return &sourceVolumes{
			volumes:         nil,
			inUse:           false,
			isPopulated:     false,
			readyCondition:  newReadyCondition(corev1.ConditionFalse, initializingReason, ""),
			sourceCondition: newVolumesCreatedCondition(corev1.ConditionFalse, notAllPVCsCreatedReason, "Not all PVCs have been successfully restored"),
		}, nil
	}
	return &sourceVolumes{
		volumes:         nil,
		inUse:           false,
		isPopulated:     false,
		readyCondition:  newReadyCondition(corev1.ConditionFalse, notAllPVCsCreatedReason, fmt.Sprintf("VirtualMachineSnapshot %s/%s is not ready to use", vmExport.Namespace, vmExport.Spec.Source.Name)),
		sourceCondition: newVolumesCreatedCondition(corev1.ConditionFalse, notAllPVCsCreatedReason, fmt.Sprintf("VirtualMachineSnapshot %s/%s is not ready to use", vmExport.Namespace, vmExport.Spec.Source.Name)),
	}, nil
}

func (ctrl *VMExportController) restoreSourceVolumesFromVMSnapshot(vmExport *exportv1.VirtualMachineExport, vmSnapshot *snapshotv1.VirtualMachineSnapshot) ([]sourceVolume, int, error) {
	var content *snapshotv1.VirtualMachineSnapshotContent
	var err error
	var volumesToExport []sourceVolume
	exists := false
	totalVolumes := 0

	if vmSnapshot.Status.VirtualMachineSnapshotContentName != nil && *vmSnapshot.Status.VirtualMachineSnapshotContentName != "" {
		content, exists, err = ctrl.getVmSnapshotContent(vmSnapshot.Namespace, *vmSnapshot.Status.VirtualMachineSnapshotContentName)
		if err != nil {
			return nil, 0, err
		}
		if exists {
			sourceVm := content.Spec.Source.VirtualMachine
			totalVolumes = len(content.Status.VolumeSnapshotStatus)

			for _, volumeBackup := range content.Spec.VolumeBackups {
				if pvc, err := ctrl.getOrCreatePVCFromSnapshot(vmExport, &volumeBackup, sourceVm); err != nil {
					return nil, 0, err
				} else {
					volumesToExport = append(volumesToExport, ctrl.newSourceVolume(pvc, volumeBackup.VolumeName))
				}
			}
		}
	}
	return volumesToExport, totalVolumes, err
}

func (ctrl *VMExportController) getOrCreatePVCFromSnapshot(vmExport *exportv1.VirtualMachineExport, volumeBackup *snapshotv1.VolumeBackup, sourceVm *snapshotv1.VirtualMachine) (*corev1.PersistentVolumeClaim, error) {
	if volumeBackup.VolumeSnapshotName == nil {
		log.Log.Errorf("VolumeSnapshot name missing %+v", volumeBackup)
		return nil, fmt.Errorf("missing VolumeSnapshot name")
	}
	restorePVCName := fmt.Sprintf("%s-%s", vmExport.Name, volumeBackup.PersistentVolumeClaim.Name)

	if pvc, exists, err := ctrl.getPvc(vmExport.Namespace, restorePVCName); err != nil {
		return nil, err
	} else if exists {
		return pvc, nil
	}

	volumeSnapshot, err := ctrl.VolumeSnapshotProvider.GetVolumeSnapshot(vmExport.Namespace, *volumeBackup.VolumeSnapshotName)
	if err != nil {
		return nil, err
	}

	// leaving source name and namespace blank because we don't care in this context
	pvc, err := snapshot.CreateRestorePVCDefForExport(restorePVCName, volumeSnapshot, volumeBackup)
	if err != nil {
		return nil, err
	}
	if volumeBackupIsKubeVirtContent(volumeBackup, sourceVm) {
		if len(pvc.GetAnnotations()) == 0 {
			pvc.SetAnnotations(make(map[string]string))
		}
		pvc.Annotations[annContentType] = string(cdiv1.DataVolumeKubeVirt)
	}
	pvc.SetOwnerReferences([]metav1.OwnerReference{
		{
			APIVersion:         exportGVK.GroupVersion().String(),
			Kind:               exportGVK.Kind,
			Name:               vmExport.Name,
			UID:                vmExport.UID,
			Controller:         pointer.P(true),
			BlockOwnerDeletion: pointer.P(true),
		},
	})

	pvc, err = ctrl.VirtClient.CoreV1().PersistentVolumeClaims(vmExport.Namespace).Create(context.Background(), pvc, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	return pvc, nil
}

func (ctrl *VMExportController) getVmNameFromVmSnapshot(vmExport *exportv1.VirtualMachineExport) string {
	if ctrl.isSourceVMSnapshot(&vmExport.Spec) {
		if vmSnapshot, exists, err := ctrl.getVmSnapshot(vmExport.Namespace, vmExport.Spec.Source.Name); err != nil {
			log.Log.V(3).Infof("Error getting snapshot %v", err)
			return ""
		} else if exists {
			return vmSnapshot.Spec.Source.Name
		}
	}
	return ""
}

func (ctrl *VMExportController) isSourceVMSnapshot(source *exportv1.VirtualMachineExportSpec) bool {
	return source != nil && source.Source.APIGroup != nil && *source.Source.APIGroup == snapshotv1.SchemeGroupVersion.Group && source.Source.Kind == "VirtualMachineSnapshot"
}

func (ctrl *VMExportController) getVmSnapshot(namespace, name string) (*snapshotv1.VirtualMachineSnapshot, bool, error) {
	key := controller.NamespacedKey(namespace, name)
	obj, exists, err := ctrl.VMSnapshotInformer.GetStore().GetByKey(key)
	if err != nil || !exists {
		return nil, exists, err
	}
	return obj.(*snapshotv1.VirtualMachineSnapshot).DeepCopy(), true, nil
}

func (ctrl *VMExportController) getVmSnapshotContent(namespace, name string) (*snapshotv1.VirtualMachineSnapshotContent, bool, error) {
	key := controller.NamespacedKey(namespace, name)
	obj, exists, err := ctrl.VMSnapshotContentInformer.GetStore().GetByKey(key)
	if err != nil || !exists {
		return nil, exists, err
	}
	return obj.(*snapshotv1.VirtualMachineSnapshotContent).DeepCopy(), true, nil
}

func volumeBackupIsKubeVirtContent(volumeBackup *snapshotv1.VolumeBackup, sourceVm *snapshotv1.VirtualMachine) bool {
	if sourceVm != nil && sourceVm.Spec.Template != nil {
		for _, volume := range sourceVm.Spec.Template.Spec.Volumes {
			if volume.Name == volumeBackup.VolumeName && (volume.DataVolume != nil || volume.PersistentVolumeClaim != nil) {
				return true
			}
		}
	}
	return false
}
