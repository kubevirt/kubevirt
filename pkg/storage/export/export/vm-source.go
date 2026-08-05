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
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"
	virtv1 "kubevirt.io/api/core/v1"
	exportv1 "kubevirt.io/api/export/v1"
	"kubevirt.io/client-go/log"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/pointer"
	storageutils "kubevirt.io/kubevirt/pkg/storage/utils"

	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
)

type VMSource struct {
	sourceVolumes        *sourceVolumes
	vmManifestInputsFunc func() (*virtv1.VirtualMachine, []*cdiv1.DataVolume, error)
}

func NewVMSource(sourceVolumes *sourceVolumes, vmManifestInputsFunc func() (*virtv1.VirtualMachine, []*cdiv1.DataVolume, error)) *VMSource {
	return &VMSource{
		sourceVolumes:        sourceVolumes,
		vmManifestInputsFunc: vmManifestInputsFunc,
	}
}

func (s *VMSource) IsSourceAvailable() bool {
	return s.sourceVolumes.isSourceAvailable()
}

func (s *VMSource) HasContent() bool {
	return s.sourceVolumes.hasContent()
}

func (s *VMSource) SourceCondition() exportv1.Condition {
	return s.sourceVolumes.sourceCondition
}

func (s *VMSource) ReadyCondition() exportv1.Condition {
	return s.sourceVolumes.ReadyCondition()
}

func (s *VMSource) ConfigurePod(pod *corev1.Pod) {
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
		Name:  "EXPORT_VM_DEF_URI",
		Value: manifestsPath,
	})
	s.sourceVolumes.configurePodVolumes(pod)
}

func (s *VMSource) ConfigureExportLink(exportLink *exportv1.VirtualMachineExportLink, paths *ServerPaths, vmExport *exportv1.VirtualMachineExport, pod *corev1.Pod, hostAndBase, scheme string) {
	s.sourceVolumes.populateLink(exportLink, paths, pod, hostAndBase, scheme, defaultVolumeNamer)
}

func (s *VMSource) UpdateStatus(vmExport *exportv1.VirtualMachineExport, pod *corev1.Pod, svc *corev1.Service) (time.Duration, error) {
	var requeue time.Duration

	vmExport.Status.VirtualMachineName = pointer.P(vmExport.Spec.Source.Name)

	if !s.HasContent() {
		vmExport.Status.Phase = exportv1.Skipped
	}

	if !s.sourceVolumes.isPopulated && s.ReadyCondition().Reason != vmNotFoundReason {
		requeue = requeueTime
	}

	return requeue, nil
}

func (s *VMSource) ManifestData() (key string, data []byte, extra map[string]string, err error) {
	if s.vmManifestInputsFunc == nil {
		return "", nil, nil, nil
	}
	vm, dvs, err := s.vmManifestInputsFunc()
	if err != nil {
		return "", nil, nil, err
	}
	return vmManifestData(vm, dvs)
}

func (s *VMSource) SupportsOCI() bool {
	return true
}

func vmManifestData(vm *virtv1.VirtualMachine, dvs []*cdiv1.DataVolume) (key string, data []byte, extra map[string]string, err error) {
	if vm == nil {
		return "", nil, nil, nil
	}

	data, err = generateVMDefinitionFromVm(vm)
	if err != nil {
		return "", nil, nil, err
	}
	extra, err = extraVMData(dvs)
	if err != nil {
		return "", nil, nil, err
	}

	return vmManifest, data, extra, nil
}

func generateVMDefinitionFromVm(vm *virtv1.VirtualMachine) ([]byte, error) {
	expandedVm := vm.DeepCopy()
	// Clear status
	expandedVm.Status = virtv1.VirtualMachineStatus{}
	expandedVm.ManagedFields = nil
	cleanedObjectMeta := metav1.ObjectMeta{}
	cleanedObjectMeta.Name = expandedVm.ObjectMeta.Name
	cleanedObjectMeta.Namespace = expandedVm.ObjectMeta.Namespace
	cleanedObjectMeta.Labels = expandedVm.ObjectMeta.Labels
	cleanedObjectMeta.Annotations = expandedVm.Annotations
	expandedVm.ObjectMeta = cleanedObjectMeta

	// Update dvTemplates if exists
	expandedVm, err := updateHttpSourceDataVolumeTemplate(expandedVm)
	if err != nil {
		return nil, err
	}
	vmBytes, err := json.Marshal(expandedVm)
	if err != nil {
		return nil, err
	}
	return vmBytes, nil
}

func extraVMData(dvs []*cdiv1.DataVolume) (map[string]string, error) {
	extra := make(map[string]string)
	for _, datavolume := range dvs {
		if datavolume != nil {
			dvBytes, err := json.Marshal(datavolume)
			if err != nil {
				return nil, err
			}
			extra[fmt.Sprintf("dv-%s", datavolume.Name)] = string(dvBytes)
		}
	}
	return extra, nil
}

func (ctrl *VMExportController) handleVMExport(obj interface{}) {
	if unknown, ok := obj.(cache.DeletedFinalStateUnknown); ok && unknown.Obj != nil {
		obj = unknown.Obj
	}

	if vmExport, ok := obj.(*exportv1.VirtualMachineExport); ok {
		objName, err := cache.DeletionHandlingMetaNamespaceKeyFunc(vmExport)
		if err != nil {
			log.Log.Errorf(failedKeyFromObjectFmt, err, vmExport)
			return
		}
		log.Log.V(3).Infof(enqueuedForSyncFmt, objName)
		ctrl.vmExportQueue.Add(objName)
	}
}

func (ctrl *VMExportController) handleVM(obj interface{}) {
	if unknown, ok := obj.(cache.DeletedFinalStateUnknown); ok && unknown.Obj != nil {
		obj = unknown.Obj
	}

	if vm, ok := obj.(*virtv1.VirtualMachine); ok {
		vmKey, _ := cache.MetaNamespaceKeyFunc(vm)
		keys, err := ctrl.VMExportInformer.GetIndexer().IndexKeys("vm", vmKey)
		if err != nil {
			utilruntime.HandleError(err)
			return
		}
		for _, key := range keys {
			log.Log.V(3).Infof("Adding VMExport due to vm %s", vmKey)
			ctrl.vmExportQueue.Add(key)
		}
	}
}

func (ctrl *VMExportController) handleVMI(obj interface{}) {
	if unknown, ok := obj.(cache.DeletedFinalStateUnknown); ok && unknown.Obj != nil {
		obj = unknown.Obj
	}

	if vmi, ok := obj.(*virtv1.VirtualMachineInstance); ok {
		vm := ctrl.getVMFromVMI(vmi)
		if vm != nil {
			vmKey, _ := cache.MetaNamespaceKeyFunc(vm)
			keys, err := ctrl.VMExportInformer.GetIndexer().IndexKeys("vm", vmKey)
			if err != nil {
				utilruntime.HandleError(err)
				return
			}
			for _, key := range keys {
				log.Log.V(3).Infof("Adding VMExport due to VM %s", vmKey)
				ctrl.vmExportQueue.Add(key)
			}
			return
		}
		pvcs := ctrl.getPVCsFromVMI(vmi)
		for _, pvc := range pvcs {
			log.Log.V(3).Infof("Adding VMExport due to PVC %s/%s", pvc.Namespace, pvc.Name)
			ctrl.handlePVC(pvc)
		}
	}
}

func (ctrl *VMExportController) getPVCsFromVMI(vmi *virtv1.VirtualMachineInstance) []*corev1.PersistentVolumeClaim {
	var pvcs []*corev1.PersistentVolumeClaim

	// No need to handle error when using VMI to fetch volumes
	volumes, _ := storageutils.GetVolumes(vmi, ctrl.VirtClient, storageutils.WithAllVolumes)

	for _, volume := range volumes {
		pvcName := storagetypes.PVCNameFromVirtVolume(&volume)
		if pvc, err := ctrl.getPVCsFromName(vmi.Namespace, pvcName); err != nil {
			log.Log.V(3).Infof("Error getting PVC %s/%s: %v", vmi.Namespace, pvcName, err)
		} else if pvc != nil {
			pvcs = append(pvcs, pvc)
		}
	}
	return pvcs
}

func (ctrl *VMExportController) getOwnerVMexportKey(obj metav1.Object) string {
	ownerRef := metav1.GetControllerOf(obj)
	var key string
	if ownerRef != nil {
		if ownerRef.Kind == exportGVK.Kind && ownerRef.APIVersion == exportGVK.GroupVersion().String() {
			key = controller.NamespacedKey(obj.GetNamespace(), ownerRef.Name)
		}
	}
	return key
}

func (ctrl *VMExportController) getVMFromVMI(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachine {
	ownerRef := metav1.GetControllerOf(vmi)
	if ownerRef != nil {
		if ownerRef.Kind == "VirtualMachine" && ownerRef.APIVersion == virtv1.GroupVersion.String() {
			if vm, exists, err := ctrl.getVm(vmi.Namespace, ownerRef.Name); !exists || err != nil {
				log.Log.V(3).Infof("Unable to get owner VM %s/%s for VMI %s/%s", vmi.Namespace, ownerRef.Name, vmi.Namespace, vmi.Name)
			} else {
				return vm
			}
		}
	}
	return nil
}

func (ctrl *VMExportController) isSourceInUseVM(vmExport *exportv1.VirtualMachineExport) (bool, string, error) {
	vmi, exists, err := ctrl.getVmi(vmExport.Namespace, vmExport.Spec.Source.Name)
	if err != nil {
		return false, "", err
	}
	if exists {
		// Only if the VMI is running, the source VM is in use
		if vmi.Status.Phase != virtv1.Succeeded && vmi.Status.Phase != virtv1.Failed {
			return exists, fmt.Sprintf("Virtual Machine %s/%s is running", vmi.Namespace, vmi.Name), nil
		}
		return false, "", nil
	}
	return exists, "", nil
}

func (ctrl *VMExportController) getPVCFromSourceVM(vmExport *exportv1.VirtualMachineExport) (*sourceVolumes, error) {
	sourceVolumes := &sourceVolumes{
		volumes:         []sourceVolume{},
		inUse:           false,
		isPopulated:     false,
		readyCondition:  newReadyCondition(corev1.ConditionFalse, initializingReason, ""),
		sourceCondition: exportv1.Condition{},
	}

	vm, exists, err := ctrl.getVm(vmExport.Namespace, vmExport.Spec.Source.Name)
	if err != nil {
		return nil, err
	}
	if !exists {
		sourceVolumes.readyCondition = newReadyCondition(corev1.ConditionFalse, vmNotFoundReason,
			fmt.Sprintf("Virtual Machine %s/%s not found", vmExport.Namespace, vmExport.Spec.Source.Name))
		return sourceVolumes, nil
	}

	volumesToExport, allPopulated, err := ctrl.getSourceVolumesFromVM(vm)
	if err != nil {
		return nil, err
	}
	log.Log.V(3).Infof("Number of volumes found for VM %s/%s, %d, allPopulated %t", vmExport.Namespace, vmExport.Spec.Source.Name, len(volumesToExport), allPopulated)

	sourceVolumes.isPopulated = allPopulated

	if len(volumesToExport) == 0 {
		sourceVolumes.isPopulated = true
		sourceVolumes.readyCondition = newReadyCondition(corev1.ConditionFalse, noVolumeVMReason,
			fmt.Sprintf("Virtual Machine %s/%s has no volumes", vmExport.Namespace, vmExport.Spec.Source.Name))
	} else if !allPopulated {
		sourceVolumes.readyCondition = newReadyCondition(corev1.ConditionFalse, volumesNotPopulatedReason,
			fmt.Sprintf("Not all volumes in the Virtual Machine %s/%s are populated", vmExport.Namespace, vmExport.Spec.Source.Name))
	} else {
		inUse, availableMessage, err := ctrl.isSourceInUseVM(vmExport)
		if err != nil {
			return nil, err
		}
		sourceVolumes.inUse = inUse

		if inUse {
			sourceVolumes.readyCondition = newReadyCondition(corev1.ConditionFalse, inUseReason, availableMessage)
		}
	}

	sourceVolumes.volumes = volumesToExport

	return sourceVolumes, nil
}

func (ctrl *VMExportController) getSourceVolumesFromVM(vm *virtv1.VirtualMachine) ([]sourceVolume, bool, error) {
	var volumesToExport []sourceVolume
	allPopulated := true

	volumes, err := storageutils.GetVolumes(vm, ctrl.VirtClient, storageutils.WithAllVolumes)
	if err != nil {
		if storageutils.IsErrNoBackendPVC(err) {
			// No backend pvc when we should have one, lets wait
			return nil, false, nil
		}
		return nil, false, err
	}

	for _, volume := range volumes {
		pvcName := storagetypes.PVCNameFromVirtVolume(&volume)
		if pvcName == "" {
			continue
		}
		pvc, exists, err := ctrl.getPvc(vm.Namespace, pvcName)
		if err != nil {
			return nil, false, err
		}
		if exists {
			populated, err := ctrl.isPVCPopulated(pvc)
			if err != nil {
				return nil, false, err
			}
			volumesToExport = append(volumesToExport, ctrl.newSourceVolume(pvc, volume.Name))
			if !populated {
				allPopulated = false
			}
			continue
		}
		if volume.DataVolume != nil {
			// PVC has not been created yet, otherwise exist would be true. Setting allPopulated to false will
			// trigger a requeue
			log.Log.V(2).Infof("Found data volume %s but PVC does not exist yet", volume.DataVolume.Name)
			allPopulated = false
		}
	}
	return volumesToExport, allPopulated, nil
}

func (ctrl *VMExportController) isSourceVM(source *exportv1.VirtualMachineExportSpec) bool {
	return source != nil && source.Source.APIGroup != nil && *source.Source.APIGroup == virtv1.SchemeGroupVersion.Group && source.Source.Kind == "VirtualMachine"
}

func (ctrl *VMExportController) getVm(namespace, name string) (*virtv1.VirtualMachine, bool, error) {
	key := controller.NamespacedKey(namespace, name)
	obj, exists, err := ctrl.VMInformer.GetStore().GetByKey(key)
	if err != nil || !exists {
		return nil, exists, err
	}
	return obj.(*virtv1.VirtualMachine).DeepCopy(), true, nil
}

func (ctrl *VMExportController) getVmi(namespace, name string) (*virtv1.VirtualMachineInstance, bool, error) {
	key := controller.NamespacedKey(namespace, name)
	obj, exists, err := ctrl.VMIInformer.GetStore().GetByKey(key)
	if err != nil || !exists {
		return nil, exists, err
	}
	return obj.(*virtv1.VirtualMachineInstance).DeepCopy(), true, nil
}
