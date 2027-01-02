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
	"fmt"
	"path"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"

	exportv1 "kubevirt.io/api/export/v1"
	"kubevirt.io/client-go/log"

	backupv1 "kubevirt.io/api/backup/v1beta1"
	virtv1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/apimachinery"
	"kubevirt.io/kubevirt/pkg/controller"
	backendstorage "kubevirt.io/kubevirt/pkg/storage/backend-storage"
	"kubevirt.io/kubevirt/pkg/storage/cbtpaths"
)

const (
	backupsBasePath                = "/exports"
	vmBackupReadyReason            = "VirtualMachineBackupReady"
	vmBackupNotReadyMessage        = "VMBackup is not progressing"
	vmBackupNotExist               = "VMBackup does not exist yet"
	vmBackupNoProgressingCondition = "VMBackup progressing condition not found"
	vmBackupNoContent              = "VMBackup has no included volumes"
	vmBackupNoVMI                  = "VirtualMachineInstance of the VMBackup does not exist"
	vmBackupNoBackendStorage       = "VirtualMachineInstance of the VMBackup has no backend storage to serve the backup from"

	nbdVolumeName = "backup-nbd"
	nbdDir        = "/var/run/kubevirt/backup-nbd"
	nbdSocketPath = nbdDir + "/" + cbtpaths.NBDSocketName
)

type VMBackupSource struct {
	vmBackup *backupv1.VirtualMachineBackup
	vmi      *virtv1.VirtualMachineInstance
}

func NewVMBackupSource(vmBackup *backupv1.VirtualMachineBackup, vmi *virtv1.VirtualMachineInstance) *VMBackupSource {
	return &VMBackupSource{
		vmBackup: vmBackup,
		vmi:      vmi,
	}
}

func (s *VMBackupSource) IsSourceAvailable() bool {
	return s.vmBackup != nil &&
		s.vmBackup.Status != nil &&
		meta.IsStatusConditionTrue(s.vmBackup.Status.Conditions, string(backupv1.ConditionProgressing)) &&
		s.vmi != nil &&
		backendstorage.CurrentPVCName(s.vmi) != ""
}

func (s *VMBackupSource) HasContent() bool {
	return s.vmBackup.Status != nil && len(s.vmBackup.Status.IncludedVolumes) > 0
}

func (s *VMBackupSource) SourceCondition() exportv1.Condition {
	if s.vmBackup == nil {
		return newReadyCondition(corev1.ConditionFalse, vmBackupReadyReason, vmBackupNotExist)
	}
	if s.vmBackup.Status == nil {
		return newReadyCondition(corev1.ConditionFalse, vmBackupReadyReason, vmBackupNotReadyMessage)
	}
	if !s.HasContent() {
		return newReadyCondition(corev1.ConditionFalse, vmBackupReadyReason, vmBackupNoContent)
	}
	cond := meta.FindStatusCondition(s.vmBackup.Status.Conditions, string(backupv1.ConditionProgressing))
	if cond == nil {
		return newReadyCondition(corev1.ConditionFalse, vmBackupReadyReason, vmBackupNoProgressingCondition)
	}
	if cond.Status == metav1.ConditionFalse {
		return newReadyCondition(corev1.ConditionFalse, vmBackupReadyReason, cond.Message)
	}
	if s.vmi == nil {
		return newReadyCondition(corev1.ConditionFalse, vmBackupReadyReason, vmBackupNoVMI)
	}
	if backendstorage.CurrentPVCName(s.vmi) == "" {
		return newReadyCondition(corev1.ConditionFalse, vmBackupReadyReason, vmBackupNoBackendStorage)
	}
	return newReadyCondition(corev1.ConditionTrue, vmBackupReadyReason, cond.Message)
}

func (s *VMBackupSource) ReadyCondition() exportv1.Condition {
	if !s.IsSourceAvailable() || !s.HasContent() {
		return newReadyCondition(corev1.ConditionFalse, initializingReason, "")
	}
	return exportv1.Condition{}
}

func (s *VMBackupSource) ConfigurePod(pod *corev1.Pod) {
	for index, volume := range s.vmBackup.Status.IncludedVolumes {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  fmt.Sprintf("BACKUP%d_BACKUP_PATH", index),
			Value: volume.VolumeName,
		}, corev1.EnvVar{
			Name:  fmt.Sprintf("BACKUP%d_DATA_URI", index),
			Value: backupDataURI(volume.VolumeName),
		}, corev1.EnvVar{
			Name:  fmt.Sprintf("BACKUP%d_MAP_URI", index),
			Value: backupMapURI(volume.VolumeName),
		}, corev1.EnvVar{
			Name:  fmt.Sprintf("BACKUP%d_TYPE", index),
			Value: string(volume.Type),
		})
	}
	if s.vmBackup.Status != nil {
		if s.vmBackup.Status.CheckpointName != nil {
			pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
				Name:  "BACKUP_CHECKPOINT",
				Value: *s.vmBackup.Status.CheckpointName,
			})
		}
	}

	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
		Name:  "BACKUP_NBD_SOCKET",
		Value: nbdSocketPath,
	})

	s.configurePodAffinity(pod)
	s.configurePodTolerations(pod)
	s.configurePodNBDVolume(pod)
}

func (s *VMBackupSource) configurePodAffinity(pod *corev1.Pod) {
	if pod.Spec.Affinity == nil {
		pod.Spec.Affinity = &corev1.Affinity{}
	}
	if pod.Spec.Affinity.PodAffinity == nil {
		pod.Spec.Affinity.PodAffinity = &corev1.PodAffinity{}
	}
	pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution = append(
		pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
		corev1.PodAffinityTerm{
			LabelSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					virtv1.AppLabel:                      "virt-launcher",
					virtv1.VirtualMachineInstanceIDLabel: apimachinery.CalculateVirtualMachineInstanceID(s.vmi.Name),
				},
			},
			TopologyKey: corev1.LabelHostname,
		},
	)
}

func (s *VMBackupSource) configurePodTolerations(pod *corev1.Pod) {
	pod.Spec.Tolerations = append(pod.Spec.Tolerations, s.vmi.Spec.Tolerations...)
}

func (s *VMBackupSource) configurePodNBDVolume(pod *corev1.Pod) {
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name: nbdVolumeName,
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: backendstorage.CurrentPVCName(s.vmi),
				ReadOnly:  true,
			},
		},
	})
	pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      nbdVolumeName,
		MountPath: nbdDir,
		SubPath:   path.Join(cbtpaths.BackupNBDSubPath, cbtpaths.NBDSocketDir),
		ReadOnly:  true,
	})
}

func (s *VMBackupSource) ConfigureExportLink(exportLink *exportv1.VirtualMachineExportLink, paths *ServerPaths, vmExport *exportv1.VirtualMachineExport, pod *corev1.Pod, hostAndBase, scheme string) {
	if pod == nil {
		return
	}

	if s.vmBackup.Status == nil || !s.HasContent() {
		return
	}

	for _, volume := range s.vmBackup.Status.IncludedVolumes {
		backupInfo := paths.GetBackupInfo(volume.VolumeName)
		if backupInfo == nil {
			log.Log.Warningf("Backup %s not found in paths", volume.VolumeName)
			continue
		}

		eb := exportv1.VirtualMachineExportBackup{
			Name: volume.VolumeName,
		}

		if backupInfo.DataURI != "" {
			eb.Endpoints = append(eb.Endpoints, exportv1.VirtualMachineExportBackupEndpoint{
				Endpoint: exportv1.Data,
				Url:      scheme + path.Join(hostAndBase, backupInfo.DataURI),
			})
		}

		if backupInfo.MapURI != "" {
			eb.Endpoints = append(eb.Endpoints, exportv1.VirtualMachineExportBackupEndpoint{
				Endpoint: exportv1.Map,
				Url:      scheme + path.Join(hostAndBase, backupInfo.MapURI),
			})
		}

		if len(eb.Endpoints) == 0 {
			log.Log.Warningf("No endpoints found for backup %s", volume.VolumeName)
			continue
		}

		exportLink.Backups = append(exportLink.Backups, eb)
	}
}

func (s *VMBackupSource) UpdateStatus(vmExport *exportv1.VirtualMachineExport, pod *corev1.Pod, svc *corev1.Service) (time.Duration, error) {
	var requeue time.Duration
	if !s.IsSourceAvailable() {
		log.Log.V(4).Infof("Source is not available %s, requeuing", s.SourceCondition().Message)
		requeue = requeueTime
	}

	vmExport.Status.Conditions = updateCondition(vmExport.Status.Conditions, s.SourceCondition())
	return requeue, nil
}

func (s *VMBackupSource) ManifestData() (key string, data []byte, extra map[string]string, err error) {
	return "", nil, nil, nil
}

func (s *VMBackupSource) SupportsOCI() bool {
	return false
}

func (ctrl *VMExportController) handleVMBackup(obj any) {
	if unknown, ok := obj.(cache.DeletedFinalStateUnknown); ok && unknown.Obj != nil {
		obj = unknown.Obj
	}

	if backup, ok := obj.(*backupv1.VirtualMachineBackup); ok {
		backupKey, _ := cache.MetaNamespaceKeyFunc(backup)
		keys, err := ctrl.VMExportInformer.GetIndexer().IndexKeys("virtualmachinebackup", backupKey)
		if err != nil {
			utilruntime.HandleError(err)
			return
		}

		for _, key := range keys {
			log.Log.V(3).Infof("Adding VMExport due to backup %s", backupKey)
			ctrl.vmExportQueue.Add(key)
		}
	}
}

func (ctrl *VMExportController) isSourceBackup(source *exportv1.VirtualMachineExportSpec) bool {
	return source != nil && (source.Source.APIGroup == nil || *source.Source.APIGroup == backupv1.SchemeGroupVersion.Group) && source.Source.Kind == "VirtualMachineBackup"
}

func (ctrl *VMExportController) getBackup(namespace, name string) (*backupv1.VirtualMachineBackup, bool, error) {
	key := controller.NamespacedKey(namespace, name)
	obj, exists, err := ctrl.VMBackupInformer.GetStore().GetByKey(key)
	if err != nil || !exists {
		return nil, exists, err
	}
	return obj.(*backupv1.VirtualMachineBackup).DeepCopy(), true, nil
}

func (ctrl *VMExportController) getVMBackupFromExport(vmExport *exportv1.VirtualMachineExport) (*backupv1.VirtualMachineBackup, error) {
	vmBackup, exists, err := ctrl.getBackup(vmExport.Namespace, vmExport.Spec.Source.Name)
	if err != nil {
		return nil, fmt.Errorf("error fetching backup %s/%s: %w", vmExport.Namespace, vmExport.Spec.Source.Name, err)
	}
	if !exists {
		return nil, fmt.Errorf("VirtualMachineBackup not found: %s/%s", vmExport.Namespace, vmExport.Spec.Source.Name)
	}
	return vmBackup, nil
}

func backupMapURI(volumeName string) string {
	return path.Join(backupsBasePath, volumeName, "map")
}

func backupDataURI(volumeName string) string {
	return path.Join(backupsBasePath, volumeName, "data")
}

func (ctrl *VMExportController) getBackupTracker(namespace, name string) (*backupv1.VirtualMachineBackupTracker, bool, error) {
	key := controller.NamespacedKey(namespace, name)
	obj, exists, err := ctrl.VMBackupTrackerInformer.GetStore().GetByKey(key)
	if err != nil || !exists {
		return nil, exists, err
	}
	return obj.(*backupv1.VirtualMachineBackupTracker).DeepCopy(), true, nil
}

// latestTrackerCheckpointsForVM returns the latest checkpoint of every tracker on
// this VM, not just the one this backup is using, since a VM can have more than one.
func (ctrl *VMExportController) latestTrackerCheckpointsForVM(namespace, vmName string) ([]string, error) {
	objs, err := ctrl.VMBackupTrackerInformer.GetIndexer().ByIndex("vmi", controller.NamespacedKey(namespace, vmName))
	if err != nil {
		return nil, fmt.Errorf("error listing backup trackers for VM %s/%s: %w", namespace, vmName, err)
	}
	var checkpoints []string
	for _, obj := range objs {
		tracker, ok := obj.(*backupv1.VirtualMachineBackupTracker)
		if !ok {
			continue
		}
		if tracker.Status != nil && tracker.Status.LatestCheckpoint != nil && tracker.Status.LatestCheckpoint.Name != "" {
			checkpoints = append(checkpoints, tracker.Status.LatestCheckpoint.Name)
		}
	}
	return checkpoints, nil
}

// getBackupSourceVMI resolves the VMI of the backup's source, handling both
// direct VM sources and VirtualMachineBackupTracker sources.
func (ctrl *VMExportController) getBackupSourceVMI(vmBackup *backupv1.VirtualMachineBackup) (*virtv1.VirtualMachineInstance, error) {
	var vmName string

	if vmBackup.Spec.Source.Kind == backupv1.VirtualMachineBackupTrackerGroupVersionKind.Kind {
		tracker, exists, err := ctrl.getBackupTracker(vmBackup.Namespace, vmBackup.Spec.Source.Name)
		if err != nil {
			return nil, fmt.Errorf("error fetching backup tracker %s/%s: %w", vmBackup.Namespace, vmBackup.Spec.Source.Name, err)
		}
		if !exists {
			return nil, fmt.Errorf("VirtualMachineBackupTracker not found: %s/%s", vmBackup.Namespace, vmBackup.Spec.Source.Name)
		}
		vmName = tracker.Spec.Source.Name
	} else {
		vmName = vmBackup.Spec.Source.Name
	}

	objKey := controller.NamespacedKey(vmBackup.Namespace, vmName)
	obj, exists, err := ctrl.VMIInformer.GetStore().GetByKey(objKey)
	if err != nil {
		return nil, fmt.Errorf("error fetching VMI %s: %w", objKey, err)
	}
	if !exists {
		return nil, nil
	}

	return obj.(*virtv1.VirtualMachineInstance), nil
}
