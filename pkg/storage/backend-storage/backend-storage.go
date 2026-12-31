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

package backendstorage

import (
	"context"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	corev1 "kubevirt.io/api/core/v1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
	"kubevirt.io/client-go/kubecli"
	"kubevirt.io/client-go/log"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"kubevirt.io/kubevirt/pkg/apimachinery"
	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/storage/cbt"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/tpm"
	"kubevirt.io/kubevirt/pkg/util"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
)

const (
	PVCPrefix  = "persistent-state-for"
	PVCSize    = "10Mi"
	VolumeName = PVCPrefix + "-this-vm"

	// VMStateOwnerLabel maps a VirtualMachineState PVC to its owning VM by UID.
	VMStateOwnerLabel = "kubevirt.io/vmStateOwner"
	// VMStateInUseByLabel records the UID of the VMI currently using the PVC.
	VMStateInUseByLabel = "kubevirt.io/vmStateInUseBy"
)

var ErrVMStatePVCNotFound = fmt.Errorf("virtualMachineState source PVC not found")

func HasDeclarativeVMState(vmiSpec *corev1.VirtualMachineInstanceSpec) bool {
	return util.HasDeclarativeVMStateSpec(vmiSpec)
}

// ownerUIDForVMI returns the owning VM's UID, or the VMI's own UID for a standalone VMI with no owner.
func ownerUIDForVMI(vmi *corev1.VirtualMachineInstance) string {
	if controllerRef := metav1.GetControllerOf(vmi); controllerRef != nil {
		return string(controllerRef.UID)
	}
	return string(vmi.UID)
}

// PVCMetadataForVMI keeps the full name when the label must be shortened.
// The controller needs that name to enqueue the VMI and distinguish it from
// a VM whose literal name equals the shortened label.
func PVCMetadataForVMI(name string) metav1.ObjectMeta {
	id := apimachinery.CalculateVirtualMachineInstanceID(name)
	meta := metav1.ObjectMeta{Labels: map[string]string{PVCPrefix: id}}
	if id != name {
		meta.Annotations = map[string]string{corev1.OwnerVMINameAnnotation: name}
	}
	return meta
}

// VMINameForPVC resolves the persistent-state-for label, including older PVCs
// which carry the VMI name directly in the label.
func VMINameForPVC(pvc *v1.PersistentVolumeClaim) (string, bool) {
	id, found := pvc.Labels[PVCPrefix]
	if !found {
		return "", false
	}
	name := pvc.Annotations[corev1.OwnerVMINameAnnotation]
	if name != "" && apimachinery.CalculateVirtualMachineInstanceID(name) == id {
		return name, true
	}
	return id, true
}

// PVCBaseName keeps the prefix used by the migration watcher and leaves room
// for the trailing dash in generateName.
func PVCBaseName(name string) string {
	if len(PVCPrefix+"-"+name+"-") > content.DNS1123SubdomainMaxLength {
		// A truncated DNS subdomain can have a dot immediately before the hash.
		name = strings.ReplaceAll(apimachinery.CalculateVirtualMachineInstanceID(name), ".", "-")
	}
	return PVCPrefix + "-" + name
}

func PVCForVMI(pvcStore cache.Store, vmi *corev1.VirtualMachineInstance) *v1.PersistentVolumeClaim {
	if pvc := pvcForCompletedMigration(pvcStore, vmi); pvc != nil {
		return pvc
	}
	if HasDeclarativeVMState(&vmi.Spec) {
		return declarativePVCForVMI(pvcStore, vmi)
	}

	var legacyPVC *v1.PersistentVolumeClaim
	legacyName := PVCPrefix + "-" + vmi.Name

	objs := pvcStore.List()
	for _, obj := range objs {
		pvc := obj.(*v1.PersistentVolumeClaim)
		if pvc.Namespace != vmi.Namespace {
			continue
		}
		if pvc.DeletionTimestamp != nil {
			continue
		}
		name, found := VMINameForPVC(pvc)
		if found && name == vmi.Name {
			return pvc
		}
		if !found && pvc.Name == legacyName {
			legacyPVC = pvc
		}
	}

	return legacyPVC
}

// declarativePVCForVMI resolves the live VirtualMachineState PVC: status, then owner label, then source.name.
func declarativePVCForVMI(pvcStore cache.Store, vmi *corev1.VirtualMachineInstance) *v1.PersistentVolumeClaim {
	if vmi.Status.VirtualMachineStateVolume != nil && vmi.Status.VirtualMachineStateVolume.PersistentVolumeClaimInfo != nil {
		if pvc := nonTerminatingPVCByName(pvcStore, vmi.Namespace, vmi.Status.VirtualMachineStateVolume.PersistentVolumeClaimInfo.ClaimName); pvc != nil {
			return pvc
		}
	}

	ownerUID := ownerUIDForVMI(vmi)
	var owned *v1.PersistentVolumeClaim
	matches := 0
	for _, obj := range pvcStore.List() {
		pvc := obj.(*v1.PersistentVolumeClaim)
		if pvc.Namespace != vmi.Namespace || pvc.DeletionTimestamp != nil {
			continue
		}
		if pvc.Labels[VMStateOwnerLabel] != ownerUID {
			continue
		}
		matches++
		// Multiple PVCs can share the owner label after an interrupted migration; pick the newest.
		if owned == nil || pvc.CreationTimestamp.After(owned.CreationTimestamp.Time) {
			owned = pvc
		} else if pvc.CreationTimestamp.Equal(&owned.CreationTimestamp) && pvc.UID > owned.UID {
			// Using UID as an arbitrary tiebreaker in case both pvcs have the same creation timestamp
			owned = pvc
		}
	}
	if matches > 1 {
		log.Log.Warningf("VMI %s/%s has %d VirtualMachineState PVCs sharing the owner label, picked the newest (%s); this usually means a migration handoff was interrupted", vmi.Namespace, vmi.Name, matches, owned.Name)
	}
	if owned != nil {
		return owned
	}

	if source := vmi.Spec.VirtualMachineState.Source; source != nil {
		return nonTerminatingPVCByName(pvcStore, vmi.Namespace, source.Name)
	}

	return nil
}

func pvcForCompletedMigration(pvcStore cache.Store, vmi *corev1.VirtualMachineInstance) *v1.PersistentVolumeClaim {
	state := vmi.Status.MigrationState
	if state == nil || !state.Completed || state.Failed || vmi.IsDecentralizedMigration() ||
		state.TargetPersistentStatePVCName == state.SourcePersistentStatePVCName {
		return nil
	}
	// The VMI is already using the target PVC, even if the informer still shows the source as current.
	return nonTerminatingPVCByName(pvcStore, vmi.Namespace, state.TargetPersistentStatePVCName)
}

func nonTerminatingPVCByName(pvcStore cache.Store, namespace, name string) *v1.PersistentVolumeClaim {
	if name == "" {
		return nil
	}
	obj, exists, err := pvcStore.GetByKey(controller.NamespacedKey(namespace, name))
	if err != nil || !exists {
		return nil
	}
	pvc := obj.(*v1.PersistentVolumeClaim)
	if pvc.DeletionTimestamp != nil {
		return nil
	}
	return pvc
}

func pvcForMigrationTargetFromStore(pvcStore cache.Store, migration *corev1.VirtualMachineInstanceMigration) *v1.PersistentVolumeClaim {
	objs := pvcStore.List()
	for _, obj := range objs {
		pvc := obj.(*v1.PersistentVolumeClaim)
		if pvc.Namespace != migration.Namespace {
			continue
		}
		migrationName, found := pvc.Labels[corev1.MigrationNameLabel]
		if found && migrationName == migration.Name {
			return pvc
		}
	}

	return nil

}

func PVCForMigrationTarget(pvcStore cache.Store, migration *corev1.VirtualMachineInstanceMigration) *v1.PersistentVolumeClaim {
	if migration.Status.MigrationState != nil && migration.Status.MigrationState.TargetPersistentStatePVCName != "" {
		key := controller.NamespacedKey(migration.Namespace, migration.Status.MigrationState.TargetPersistentStatePVCName)
		obj, exists, err := pvcStore.GetByKey(key)
		if err != nil || !exists {
			return nil
		}
		return obj.(*v1.PersistentVolumeClaim)
	}

	return pvcForMigrationTargetFromStore(pvcStore, migration)
}

func RecoverFromBrokenMigration(client kubecli.KubevirtClient, migration *corev1.VirtualMachineInstanceMigration, pvcStore cache.Store, vmi *corev1.VirtualMachineInstance, launcherImage string) error {
	if migration.Status.MigrationState == nil ||
		migration.Status.MigrationState.TargetPersistentStatePVCName == migration.Status.MigrationState.SourcePersistentStatePVCName {
		// The migration either didn't actually start, or the backend storage is RWX.
		// In both cases we consider the migration as failed.
		migration.Status.Phase = corev1.MigrationFailed
		return nil
	}

	// An interrupted migration exists. Using a job to check if the source PVC contains /meta/migrated,
	// which would indicate that the libvirt migration finished.
	// A JobComplete condition indicates the file is present, the migration was successful and the target PVC prevails
	// A JobFailed condition indicated the file is absent, the migration didn't finish and the source PVC prevails

	jobName := "recover-" + migration.Name

	job, err := client.BatchV1().Jobs(vmi.Namespace).Get(context.Background(), jobName, metav1.GetOptions{})
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			return err
		}
		job = buildRecoveryJob(jobName, launcherImage, migration)
		job, err = client.BatchV1().Jobs(vmi.Namespace).Create(context.Background(), job, metav1.CreateOptions{})
		if err != nil {
			return err
		}
		// The job was just created, return an error to be re-enqueued to check on the job
		return fmt.Errorf("a migration recovery had to be initiated")
	}

	for _, c := range job.Status.Conditions {
		switch c.Type {
		case batchv1.JobComplete:
			if c.Status == v1.ConditionTrue {
				err = MigrationHandoff(client, pvcStore, migration, vmi)
				if err == nil {
					migration.Status.Phase = corev1.MigrationSucceeded
				}
				return err
			}
		case batchv1.JobFailed:
			if c.Status == v1.ConditionTrue {
				if c.Reason == batchv1.JobReasonPodFailurePolicy {
					// The job ran properly but didn't find /meta/migrated, meaning the migration failed
					err = MigrationAbort(client, pvcStore, migration)
					if err == nil {
						migration.Status.Phase = corev1.MigrationFailed
					}
					return err
				} else {
					// The job failed to run properly. Deleting it to retry asap.
					// Ignoring the deletion error because the job may already be gone, or will get auto-removed anyway.
					_ = client.BatchV1().Jobs(job.Namespace).Delete(context.Background(), job.Name, metav1.DeleteOptions{
						PropagationPolicy: pointer.P(metav1.DeletePropagationBackground),
					})
					return fmt.Errorf("%s", c.Message)
				}
			}
		default:
			break
		}
	}

	return fmt.Errorf("migration recovery job still running")
}

func buildRecoveryJob(jobName, launcherImage string, migration *corev1.VirtualMachineInstanceMigration) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: jobName,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(migration, corev1.VirtualMachineInstanceMigrationGroupVersionKind),
			},
		},
		Spec: batchv1.JobSpec{
			ActiveDeadlineSeconds:   pointer.P(int64(30)),
			BackoffLimit:            pointer.P(int32(0)),
			TTLSecondsAfterFinished: pointer.P(int32(30)),
			PodFailurePolicy: &batchv1.PodFailurePolicy{
				Rules: []batchv1.PodFailurePolicyRule{{
					Action: batchv1.PodFailurePolicyActionFailJob,
					OnExitCodes: &batchv1.PodFailurePolicyOnExitCodesRequirement{
						ContainerName: pointer.P("container"),
						Operator:      "In",
						Values:        []int32{42},
					},
				}},
			},
			Template: v1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: jobName + "-",
				},
				Spec: v1.PodSpec{
					RestartPolicy: v1.RestartPolicyNever,
					SecurityContext: &v1.PodSecurityContext{
						RunAsNonRoot: pointer.P(true),
						SeccompProfile: &v1.SeccompProfile{
							Type: v1.SeccompProfileTypeRuntimeDefault,
						},
					},
					Containers: []v1.Container{{
						Name: "container",
						SecurityContext: &v1.SecurityContext{
							AllowPrivilegeEscalation: pointer.P(false),
							Capabilities:             &v1.Capabilities{Drop: []v1.Capability{"ALL"}},
						},
						Image:   launcherImage,
						Command: []string{"bash"},
						Args:    []string{"-c", "ls /meta/migrated || exit 42"},
						VolumeMounts: []v1.VolumeMount{{
							Name:      "backend-storage",
							MountPath: "/meta",
							SubPath:   "meta",
						}},
					}},
					Volumes: []v1.Volume{{
						Name: "backend-storage",
						VolumeSource: v1.VolumeSource{
							PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
								ClaimName: migration.Status.MigrationState.SourcePersistentStatePVCName,
							},
						},
					}},
				},
			},
		},
	}

}

// PVCLabelPatch updates the label and full name together during adoption,
// migration handoff and snapshot restore.
func PVCLabelPatch(pvc *v1.PersistentVolumeClaim, name string) *patch.PatchSet {
	meta := PVCMetadataForVMI(name)
	labelPatch := addLabelPatch(pvc, PVCPrefix, meta.Labels[PVCPrefix])
	if meta.Annotations == nil {
		return labelPatch
	}
	if len(pvc.Annotations) == 0 {
		labelPatch.AddOption(patch.WithAdd("/metadata/annotations", meta.Annotations))
	} else {
		labelPatch.AddOption(patch.WithAdd("/metadata/annotations/"+patch.EscapeJSONPointer(corev1.OwnerVMINameAnnotation), name))
	}
	return labelPatch
}

func (bs *BackendStorage) labelLegacyPVC(pvc *v1.PersistentVolumeClaim, name string) {
	labelPatchPayload, err := PVCLabelPatch(pvc, name).GeneratePayload()
	if err == nil {
		_, err = bs.client.CoreV1().PersistentVolumeClaims(pvc.Namespace).Patch(context.Background(), pvc.Name, types.JSONPatchType, labelPatchPayload, metav1.PatchOptions{})
		if err != nil {
			log.Log.Reason(err).Warningf("failed to label legacy PVC %s/%s", pvc.Namespace, pvc.Name)
		}
	}
}

func IsBackendStorageVolume(v corev1.VolumeStatus) bool {
	// TODO https://github.com/kubevirt/kubevirt/issues/17369
	// simplify to volume.Name == VolumeName
	return strings.HasPrefix(v.Name, PVCPrefix)
}

func CurrentPVCName(vmi *corev1.VirtualMachineInstance) string {
	for _, volume := range vmi.Status.VolumeStatus {
		if IsBackendStorageVolume(volume) {
			return volume.PersistentVolumeClaimInfo.ClaimName
		}
	}

	return ""
}

func HasPersistentEFI(vmiSpec *corev1.VirtualMachineInstanceSpec) bool {
	if vmiSpec.Domain.Firmware == nil ||
		vmiSpec.Domain.Firmware.Bootloader == nil ||
		vmiSpec.Domain.Firmware.Bootloader.EFI == nil {
		return false
	}
	persistent := vmiSpec.Domain.Firmware.Bootloader.EFI.Persistent
	// A declarative state PVC implies EFI state is kept unless explicitly opted out.
	if HasDeclarativeVMState(vmiSpec) {
		return persistent == nil || *persistent
	}
	return persistent != nil && *persistent
}

func IsBackendStorageNeeded(obj interface{}) bool {
	switch obj := obj.(type) {
	case *corev1.VirtualMachine:
		if obj.Spec.Template == nil {
			return false
		}
		return HasDeclarativeVMState(&obj.Spec.Template.Spec) ||
			tpm.HasPersistentDevice(&obj.Spec.Template.Spec) ||
			HasPersistentEFI(&obj.Spec.Template.Spec) ||
			cbt.HasCBTStateEnabled(obj.Status.ChangedBlockTracking)
	case *snapshotv1.VirtualMachine:
		if obj.Spec.Template == nil {
			return false
		}
		// CBT alone doesn't require backend storage restoration for snapshot VMs
		return HasDeclarativeVMState(&obj.Spec.Template.Spec) ||
			tpm.HasPersistentDevice(&obj.Spec.Template.Spec) ||
			HasPersistentEFI(&obj.Spec.Template.Spec)
	case *corev1.VirtualMachineInstance:
		return HasDeclarativeVMState(&obj.Spec) ||
			tpm.HasPersistentDevice(&obj.Spec) ||
			HasPersistentEFI(&obj.Spec) ||
			cbt.HasCBTStateEnabled(obj.Status.ChangedBlockTracking)
	default:
		log.Log.Errorf("unsupported object type: %T", obj)
		return false
	}
}

// HasLegacyBackendStorage reports whether obj needs the implicit API's VM-specific backend storage.
func HasLegacyBackendStorage(obj interface{}) bool {
	if !IsBackendStorageNeeded(obj) {
		return false
	}
	switch obj := obj.(type) {
	case *corev1.VirtualMachine:
		return !HasDeclarativeVMState(&obj.Spec.Template.Spec)
	case *snapshotv1.VirtualMachine:
		return !HasDeclarativeVMState(&obj.Spec.Template.Spec)
	case *corev1.VirtualMachineInstance:
		return !HasDeclarativeVMState(&obj.Spec)
	default:
		return true
	}
}

// MigrationHandoff runs at the end of a successful live migration.
// It labels the target backend-storage PVC as current for the VM and deletes the source backend-storage PVC.
func MigrationHandoff(client kubecli.KubevirtClient, pvcStore cache.Store, migration *corev1.VirtualMachineInstanceMigration, vmi *corev1.VirtualMachineInstance) error {
	if migration == nil || migration.Status.MigrationState == nil ||
		(migration.Status.MigrationState.SourcePersistentStatePVCName == "" && !migration.IsDecentralized()) ||
		migration.Status.MigrationState.TargetPersistentStatePVCName == "" {
		return fmt.Errorf("missing source and/or target PVC name(s)")
	}

	sourcePVC := migration.Status.MigrationState.SourcePersistentStatePVCName
	targetPVC := migration.Status.MigrationState.TargetPersistentStatePVCName

	if sourcePVC == targetPVC {
		// RWX backend-storage, nothing to do
		return nil
	}

	// Let's label the target first, then remove the source.
	// The target might already be labelled if this function was already called for this migration
	target := pvcForMigrationTargetFromStore(pvcStore, migration)
	if target == nil {
		return fmt.Errorf("target PVC not found for migration %s/%s", migration.Namespace, migration.Name)
	}
	existing, ok := VMINameForPVC(target)
	if ok && existing != migration.Spec.VMIName {
		return fmt.Errorf("target PVC for %s is already labelled for another VMI: %s", migration.Spec.VMIName, existing)
	}

	if _, migrationLabelExists := target.Labels[corev1.MigrationNameLabel]; migrationLabelExists {
		targetPatch := PVCLabelPatch(target, migration.Spec.VMIName)
		targetPatch.AddOption(
			patch.WithTest("/metadata/labels/"+patch.EscapeJSONPointer(corev1.MigrationNameLabel), migration.Name),
			patch.WithRemove("/metadata/labels/"+patch.EscapeJSONPointer(corev1.MigrationNameLabel)),
		)
		if HasDeclarativeVMState(&vmi.Spec) {
			// CreatePVCForMigrationTarget doesn't set this label; the handoff does.
			targetPatch.AddOption(patch.WithAdd("/metadata/labels/"+patch.EscapeJSONPointer(VMStateOwnerLabel), ownerUIDForVMI(vmi)))
		}
		labelPatchPayload, err := targetPatch.GeneratePayload()

		if err != nil {
			return fmt.Errorf("failed to generate PVC patch: %v", err)
		}
		_, err = client.CoreV1().PersistentVolumeClaims(migration.Namespace).Patch(context.Background(), targetPVC, types.JSONPatchType, labelPatchPayload, metav1.PatchOptions{})
		if err != nil {
			return fmt.Errorf("failed to patch PVC: %v", err)
		}
	}

	if sourcePVC != "" {
		obj, exists, err := pvcStore.GetByKey(controller.NamespacedKey(migration.Namespace, sourcePVC))
		if err != nil {
			return err
		}
		if exists {
			pvc := obj.(*v1.PersistentVolumeClaim)
			if IsControllerOwnedPVCByUID(pvc, ownerUIDForVMI(vmi)) {
				err := client.CoreV1().PersistentVolumeClaims(migration.Namespace).Delete(context.Background(), sourcePVC, metav1.DeleteOptions{})
				if err != nil && !k8serrors.IsNotFound(err) {
					return fmt.Errorf("failed to delete PVC: %v", err)
				}
			} else {
				// A source-adopted PVC may not have been created by Kubevirt, so don't delete it.
				var removeOpts []patch.PatchOption
				if _, labelled := pvc.Labels[PVCPrefix]; labelled {
					removeOpts = append(removeOpts, patch.WithRemove("/metadata/labels/"+patch.EscapeJSONPointer(PVCPrefix)))
					if owner, exists := pvc.Annotations[corev1.OwnerVMINameAnnotation]; exists && owner == migration.Spec.VMIName {
						removeOpts = append(removeOpts, patch.WithRemove("/metadata/annotations/"+patch.EscapeJSONPointer(corev1.OwnerVMINameAnnotation)))
					}
				}
				if _, labelled := pvc.Labels[VMStateOwnerLabel]; labelled && HasDeclarativeVMState(&vmi.Spec) {
					removeOpts = append(removeOpts, patch.WithRemove("/metadata/labels/"+patch.EscapeJSONPointer(VMStateOwnerLabel)))
				}
				if len(removeOpts) > 0 {
					patchPayload, err := patch.New(removeOpts...).GeneratePayload()
					if err != nil {
						return fmt.Errorf("failed to generate PVC patch: %v", err)
					}
					_, err = client.CoreV1().PersistentVolumeClaims(migration.Namespace).Patch(context.Background(), sourcePVC, types.JSONPatchType, patchPayload, metav1.PatchOptions{})
					if err != nil {
						return fmt.Errorf("failed to patch PVC: %v", err)
					}
				}
			}
		}
	}

	return nil
}

// IsControllerOwnedPVC reports whether pvc carries a controller owner reference.
func IsControllerOwnedPVC(pvc *v1.PersistentVolumeClaim) bool {
	return metav1.GetControllerOf(pvc) != nil
}

// IsControllerOwnedPVCByUID reports whether pvc's controller owner reference matches ownerUID.
func IsControllerOwnedPVCByUID(pvc *v1.PersistentVolumeClaim, ownerUID string) bool {
	controllerRef := metav1.GetControllerOf(pvc)
	return controllerRef != nil && string(controllerRef.UID) == ownerUID
}

// MigrationAbort removes the target backend-storage PVC while it still belongs to the migration.
func MigrationAbort(client kubecli.KubevirtClient, pvcStore cache.Store, migration *corev1.VirtualMachineInstanceMigration) error {
	if migration == nil || migration.Status.MigrationState == nil ||
		migration.Status.MigrationState.TargetPersistentStatePVCName == "" {
		return nil
	}

	sourcePVC := migration.Status.MigrationState.SourcePersistentStatePVCName
	targetPVC := migration.Status.MigrationState.TargetPersistentStatePVCName

	if sourcePVC == targetPVC {
		// RWX backend-storage, nothing to delete
		return nil
	}

	pvc := PVCForMigrationTarget(pvcStore, migration)
	if pvc == nil {
		return nil
	}
	if migrationName, exists := pvc.Labels[corev1.MigrationNameLabel]; !exists || migrationName != migration.Name {
		return nil
	}
	// Handoff removes the migration label. Delete only the PVC version we checked.
	err := client.CoreV1().PersistentVolumeClaims(migration.Namespace).Delete(context.Background(), targetPVC, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &pvc.UID, ResourceVersion: &pvc.ResourceVersion},
	})
	if err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete PVC: %w", err)
	}

	return nil
}

type BackendStorage struct {
	client        kubecli.KubevirtClient
	clusterConfig *virtconfig.ClusterConfig
	scStore       cache.Store
	spStore       cache.Store
	pvcStore      cache.Store
}

func NewBackendStorage(client kubecli.KubevirtClient, clusterConfig *virtconfig.ClusterConfig, scStore cache.Store, spStore cache.Store, pvcStore cache.Store) *BackendStorage {
	return &BackendStorage{
		client:        client,
		clusterConfig: clusterConfig,
		scStore:       scStore,
		spStore:       spStore,
		pvcStore:      pvcStore,
	}
}

func (bs *BackendStorage) getStorageClass() (string, error) {
	storageClass := bs.clusterConfig.GetVMStateStorageClass()
	if storageClass != "" {
		return storageClass, nil
	}

	k8sDefault := ""
	kvDefault := ""
	for _, obj := range bs.scStore.List() {
		sc := obj.(*storagev1.StorageClass)
		if sc.Annotations["storageclass.kubevirt.io/is-default-virt-class"] == "true" {
			kvDefault = sc.Name
		}
		if sc.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" {
			k8sDefault = sc.Name
		}
	}

	if kvDefault != "" {
		return kvDefault, nil
	} else if k8sDefault != "" {
		return k8sDefault, nil
	} else {
		return "", fmt.Errorf("no default storage class found")
	}
}

func (bs *BackendStorage) getAccessMode(storageClass string, mode v1.PersistentVolumeMode) v1.PersistentVolumeAccessMode {
	// The default access mode should be RWX if the storage class was manually specified.
	// However, if we're using the cluster default storage class, default to access mode RWO.
	accessMode := v1.ReadWriteMany
	if bs.clusterConfig.GetVMStateStorageClass() == "" {
		accessMode = v1.ReadWriteOnce
	}

	// Storage profiles are guaranteed to have the same name as their storage class
	obj, exists, err := bs.spStore.GetByKey(storageClass)
	if err != nil {
		log.Log.Reason(err).Infof("couldn't access storage profiles, defaulting to %s", accessMode)
		return accessMode
	}
	if !exists {
		log.Log.Infof("no storage profile found for %s, defaulting to %s", storageClass, accessMode)
		return accessMode
	}
	storageProfile := obj.(*cdiv1.StorageProfile)

	if storageProfile.Status.ClaimPropertySets == nil || len(storageProfile.Status.ClaimPropertySets) == 0 {
		log.Log.Infof("no ClaimPropertySets in storage profile %s, defaulting to %s", storageProfile.Name, accessMode)
		return accessMode
	}

	foundrwo := false
	for _, property := range storageProfile.Status.ClaimPropertySets {
		if property.VolumeMode == nil || *property.VolumeMode != mode || property.AccessModes == nil {
			continue
		}
		for _, accessMode := range property.AccessModes {
			switch accessMode {
			case v1.ReadWriteMany:
				return v1.ReadWriteMany
			case v1.ReadWriteOnce:
				foundrwo = true
			}
		}
	}
	if foundrwo {
		return v1.ReadWriteOnce
	}

	return accessMode
}

func (bs *BackendStorage) UpdateVolumeStatus(vmi *corev1.VirtualMachineInstance, pvc *v1.PersistentVolumeClaim) {
	if vmi.Status.VolumeStatus == nil {
		vmi.Status.VolumeStatus = []corev1.VolumeStatus{}
	}
	for i := range vmi.Status.VolumeStatus {
		if IsBackendStorageVolume(vmi.Status.VolumeStatus[i]) {
			vmi.Status.VolumeStatus[i].Name = VolumeName
			if vmi.Status.VolumeStatus[i].PersistentVolumeClaimInfo == nil {
				vmi.Status.VolumeStatus[i].PersistentVolumeClaimInfo = &corev1.PersistentVolumeClaimInfo{}
			}
			vmi.Status.VolumeStatus[i].PersistentVolumeClaimInfo.ClaimName = pvc.Name
			vmi.Status.VolumeStatus[i].PersistentVolumeClaimInfo.AccessModes = pvc.Spec.AccessModes
			return
		}
	}
	vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, corev1.VolumeStatus{
		Name: VolumeName,
		PersistentVolumeClaimInfo: &corev1.PersistentVolumeClaimInfo{
			ClaimName:   pvc.Name,
			AccessModes: pvc.Spec.AccessModes,
		},
	})
}

func (bs *BackendStorage) createPVC(vmi *corev1.VirtualMachineInstance, meta metav1.ObjectMeta) (*v1.PersistentVolumeClaim, error) {
	storageClass, err := bs.getStorageClass()
	if err != nil {
		return nil, err
	}
	mode := v1.PersistentVolumeFilesystem
	accessMode := bs.getAccessMode(storageClass, mode)
	ownerReferences := vmi.OwnerReferences
	if len(vmi.OwnerReferences) == 0 {
		// If the VMI has no owner, then it did not originate from a VM.
		// In that case, we tie the PVC to the VMI, rendering it quite useless since it won't actually persist.
		// The alternative is to remove this `if` block, allowing the PVC to persist after the VMI is deleted.
		// However, that would pose security and littering concerns.
		ownerReferences = []metav1.OwnerReference{
			*metav1.NewControllerRef(vmi, corev1.VirtualMachineInstanceGroupVersionKind),
		}
	}

	// Adding this label to allow the PVC to be processed by the CDI WebhookPvcRendering mutating webhook,
	// which must be enabled in the CDI CR via feature gate.
	// This mutating webhook processes the PVC based on its associated StorageProfile.
	// For example, a profile can define a minimum supported volume size via the annotation:
	// cdi.kubevirt.io/minimumSupportedPvcSize: 4Gi
	// This helps avoid issues with provisioners that reject the hardcoded 10Mi PVC size used here.
	meta.Labels[storagetypes.LabelApplyStorageProfile] = "true"

	pvcSize := resource.MustParse(PVCSize)
	if cbt.HasCBTStateEnabled(vmi.Status.ChangedBlockTracking) {
		pvcSize.Add(resource.MustParse(cbt.CBTBackendStateOverhead))
	}

	meta.GenerateName = PVCBaseName(vmi.Name) + "-"
	meta.OwnerReferences = ownerReferences
	pvc := &v1.PersistentVolumeClaim{
		ObjectMeta: meta,
		Spec: v1.PersistentVolumeClaimSpec{
			AccessModes: []v1.PersistentVolumeAccessMode{accessMode},
			Resources: v1.VolumeResourceRequirements{
				Requests: v1.ResourceList{v1.ResourceStorage: pvcSize},
			},
			StorageClassName: &storageClass,
			VolumeMode:       &mode,
		},
	}

	pvc, err = bs.client.CoreV1().PersistentVolumeClaims(vmi.Namespace).Create(context.Background(), pvc, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}

	return pvc, nil
}

func declarativeOwnerReferences(vmi *corev1.VirtualMachineInstance) []metav1.OwnerReference {
	if controllerRef := metav1.GetControllerOf(vmi); controllerRef != nil {
		return []metav1.OwnerReference{*controllerRef}
	}
	return []metav1.OwnerReference{
		*metav1.NewControllerRef(vmi, corev1.VirtualMachineInstanceGroupVersionKind),
	}
}

func (bs *BackendStorage) createPVCFromTemplate(vmi *corev1.VirtualMachineInstance, labels map[string]string) (*v1.PersistentVolumeClaim, error) {
	template := vmi.Spec.VirtualMachineState.VolumeClaimTemplate
	spec := template.Spec.DeepCopy()

	mode := v1.PersistentVolumeFilesystem
	spec.VolumeMode = &mode

	if spec.StorageClassName == nil || *spec.StorageClassName == "" {
		storageClass, err := bs.getStorageClass()
		if err != nil {
			return nil, err
		}
		spec.StorageClassName = &storageClass
	}

	if len(spec.AccessModes) == 0 {
		spec.AccessModes = []v1.PersistentVolumeAccessMode{bs.getAccessMode(*spec.StorageClassName, mode)}
	}

	if spec.Resources.Requests == nil {
		spec.Resources.Requests = v1.ResourceList{}
	}
	if _, ok := spec.Resources.Requests[v1.ResourceStorage]; !ok {
		spec.Resources.Requests[v1.ResourceStorage] = resource.MustParse(PVCSize)
	}

	// Merge the template's metadata, letting the controller-managed labels take precedence.
	for k, v := range template.ObjectMeta.Labels {
		if _, ok := labels[k]; !ok {
			labels[k] = v
		}
	}
	// Needed for the CDI WebhookPvcRendering mutating webhook; see createPVC for details.
	labels[storagetypes.LabelApplyStorageProfile] = "true"

	pvc := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName:    PVCBaseName(vmi.Name) + "-",
			OwnerReferences: declarativeOwnerReferences(vmi),
			Labels:          labels,
			Annotations:     template.ObjectMeta.Annotations,
		},
		Spec: *spec,
	}

	pvc, err := bs.client.CoreV1().PersistentVolumeClaims(vmi.Namespace).Create(context.Background(), pvc, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}

	return pvc, nil
}

func addLabelPatch(pvc *v1.PersistentVolumeClaim, key, value string) *patch.PatchSet {
	labelPatch := patch.New()
	// Guard against a concurrent adopter racing to set the same label first.
	labelPatch.AddOption(patch.WithTest("/metadata/resourceVersion", pvc.ResourceVersion))
	if len(pvc.Labels) == 0 {
		labelPatch.AddOption(patch.WithAdd("/metadata/labels", map[string]string{key: value}))
	} else {
		labelPatch.AddOption(patch.WithAdd("/metadata/labels/"+patch.EscapeJSONPointer(key), value))
	}
	return labelPatch
}

// ensureOwnerLabel stamps the owner-UID label onto an adopted PVC that doesn't carry it yet.
func (bs *BackendStorage) ensureOwnerLabel(vmi *corev1.VirtualMachineInstance, pvc *v1.PersistentVolumeClaim) (*v1.PersistentVolumeClaim, error) {
	owner := ownerUIDForVMI(vmi)
	if pvc.Labels[VMStateOwnerLabel] == owner {
		return pvc, nil
	}

	payload, err := addLabelPatch(pvc, VMStateOwnerLabel, owner).GeneratePayload()
	if err != nil {
		return nil, err
	}
	return bs.client.CoreV1().PersistentVolumeClaims(pvc.Namespace).Patch(context.Background(), pvc.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
}

// AcquireVMStateLock records the holder VMI's UID in the PVC's in-use lock label.
func (bs *BackendStorage) AcquireVMStateLock(pvc *v1.PersistentVolumeClaim, holderUID string) error {
	if pvc.Labels[VMStateInUseByLabel] == holderUID {
		return nil
	}

	newLabels := make(map[string]string, len(pvc.Labels)+1)
	for k, v := range pvc.Labels {
		newLabels[k] = v
	}
	newLabels[VMStateInUseByLabel] = holderUID

	patchSet := patch.New()
	if len(pvc.Labels) == 0 {
		// A PVC reaches here already carrying the owner label stamped at creation/adoption time, so
		// this is purely defensive; there's no prior state worth a test-and-set against.
		patchSet.AddOption(patch.WithAdd("/metadata/labels", newLabels))
	} else {
		// Tested against the labels we just read, so a concurrent holder racing in first aborts this patch.
		patchSet.AddOption(
			patch.WithTest("/metadata/labels", pvc.Labels),
			patch.WithReplace("/metadata/labels", newLabels),
		)
	}
	payload, err := patchSet.GeneratePayload()
	if err != nil {
		return err
	}
	_, err = bs.client.CoreV1().PersistentVolumeClaims(pvc.Namespace).Patch(context.Background(), pvc.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
	return err
}

func (bs *BackendStorage) DeletePVCForVMI(vmi *corev1.VirtualMachineInstance, pvcName string) error {
	return bs.client.CoreV1().PersistentVolumeClaims(vmi.Namespace).Delete(context.Background(), pvcName, metav1.DeleteOptions{})
}

func (bs *BackendStorage) CreatePVCForVMI(vmi *corev1.VirtualMachineInstance) (*v1.PersistentVolumeClaim, error) {
	if HasDeclarativeVMState(&vmi.Spec) {
		return bs.createOrAdoptDeclarativePVC(vmi)
	}

	pvc := PVCForVMI(bs.pvcStore, vmi)
	if pvc == nil {
		return bs.createPVC(vmi, PVCMetadataForVMI(vmi.Name))
	}

	if _, exists := pvc.Labels[PVCPrefix]; !exists {
		bs.labelLegacyPVC(pvc, vmi.Name)
	}

	return pvc, nil
}

func (bs *BackendStorage) createOrAdoptDeclarativePVC(vmi *corev1.VirtualMachineInstance) (*v1.PersistentVolumeClaim, error) {
	if pvc := PVCForVMI(bs.pvcStore, vmi); pvc != nil {
		return bs.ensureOwnerLabel(vmi, pvc)
	}

	if vmi.Spec.VirtualMachineState.Source != nil {
		return nil, ErrVMStatePVCNotFound
	}

	return bs.createPVCFromTemplate(vmi, map[string]string{VMStateOwnerLabel: ownerUIDForVMI(vmi)})
}

func (bs *BackendStorage) CreatePVCForMigrationTarget(vmi *corev1.VirtualMachineInstance, migrationName string) (*v1.PersistentVolumeClaim, error) {
	pvc := PVCForVMI(bs.pvcStore, vmi)
	if pvc != nil && storagetypes.HasSharedAccessMode(pvc.Status.AccessModes) {
		// The source PVC is RWX, so it can be used for the target too
		return pvc, nil
	}

	if HasDeclarativeVMState(&vmi.Spec) {
		if vmi.Spec.VirtualMachineState.VolumeClaimTemplate == nil {
			return nil, fmt.Errorf("cannot create a VirtualMachineState migration target: RWO PVC is referenced through source only, with no volumeClaimTemplate")
		}
		return bs.createPVCFromTemplate(vmi, map[string]string{corev1.MigrationNameLabel: migrationName})
	}

	return bs.createPVC(vmi, metav1.ObjectMeta{Labels: map[string]string{corev1.MigrationNameLabel: migrationName}})
}

// IsPVCReady returns true if either:
// - No PVC is needed for the VMI since it doesn't use backend storage
// - The backend storage PVC is bound
// - The backend storage PVC is pending uses a WaitForFirstConsumer storage class
func (bs *BackendStorage) IsPVCReady(vmi *corev1.VirtualMachineInstance, pvcName string) (bool, error) {
	if !IsBackendStorageNeeded(vmi) {
		return true, nil
	}

	obj, exists, err := bs.pvcStore.GetByKey(controller.NamespacedKey(vmi.Namespace, pvcName))
	if err != nil {
		return false, err
	}
	if !exists {
		return false, fmt.Errorf("pvc %s not found in namespace %s", pvcName, vmi.Namespace)
	}
	pvc := obj.(*v1.PersistentVolumeClaim)

	switch pvc.Status.Phase {
	case v1.ClaimBound:
		return true, nil
	case v1.ClaimLost:
		return false, fmt.Errorf("backend storage PVC lost")
	case v1.ClaimPending:
		if pvc.Spec.StorageClassName == nil {
			return false, fmt.Errorf("no storage class name")
		}
		obj, exists, err := bs.scStore.GetByKey(*pvc.Spec.StorageClassName)
		if err != nil {
			return false, err
		}
		if !exists {
			return false, fmt.Errorf("storage class %s not found", *pvc.Spec.StorageClassName)
		}
		sc := obj.(*storagev1.StorageClass)
		if sc.VolumeBindingMode != nil && *sc.VolumeBindingMode == storagev1.VolumeBindingWaitForFirstConsumer {
			return true, nil
		}
	}

	return false, nil
}
