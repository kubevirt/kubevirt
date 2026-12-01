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

package vm

import (
	"context"
	"fmt"
	"slices"

	k8score "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	virtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/controller"
	com "kubevirt.io/kubevirt/pkg/handler-launcher-com"
	"kubevirt.io/kubevirt/pkg/util/migrations"
	"kubevirt.io/kubevirt/pkg/vmitrait"
)

const (
	vsockLiveUpdateDeferredReason   = "VSOCKLiveUpdateDeferred"
	vsockLiveUpdatePatchedReason    = "VSOCKLiveUpdatePatched"
	vsockLiveUpdateRolledBackReason = "VSOCKLiveUpdateRolledBack"

	vsockGateDisabledReason       = "VSOCKGateDisabled"
	vsockRolloutStrategyReason    = "VSOCKRolloutStrategyIneligible"
	vsockLiveMigrateMissingReason = "VSOCKLiveMigrateMissing"
	vsockNotMigratableReason      = "VSOCKNotMigratable"
	vsockAttachmentFailedReason   = "VSOCKLiveUpdateFailed"
	vsockRemovalRestartReason     = "VSOCKRemovalRequiresRestart"
)

func vsockRequestEnabled(spec *virtv1.VirtualMachineSpec) bool {
	return spec != nil && spec.Template != nil &&
		spec.Template.Spec.Domain.Devices.AutoattachVSOCK != nil &&
		*spec.Template.Spec.Domain.Devices.AutoattachVSOCK
}

func vsockEnablementAppliedToVMI(lastSeenVM, currentVM *virtv1.VirtualMachine, vmi *virtv1.VirtualMachineInstance) bool {
	if lastSeenVM == nil || currentVM == nil || vmi == nil {
		return false
	}
	if vsockRequestEnabled(&lastSeenVM.Spec) {
		return false
	}
	if !vsockRequestEnabled(&currentVM.Spec) {
		return false
	}
	return vmitrait.IsAutoAttachVSOCK(vmi)
}

func vsockEnablementPending(lastSeenVM, currentVM *virtv1.VirtualMachine, vmi *virtv1.VirtualMachineInstance) bool {
	if lastSeenVM == nil || currentVM == nil || vmi == nil {
		return false
	}
	if vsockRequestEnabled(&lastSeenVM.Spec) {
		return false
	}
	if !vsockRequestEnabled(&currentVM.Spec) {
		return false
	}
	return !vmitrait.IsAutoAttachVSOCK(vmi)
}

func (c *Controller) handleVSOCKChangeRequest(vm *virtv1.VirtualMachine, vmi *virtv1.VirtualMachineInstance) error {
	if vmi == nil || vmi.DeletionTimestamp != nil || !vmi.IsRunning() {
		return nil
	}

	if vmi.Status.VSOCKCID != nil {
		return nil
	}

	vmCopyWithInstancetype := vm.DeepCopy()
	if err := c.instancetypeController.ApplyToVM(vmCopyWithInstancetype); err != nil {
		return err
	}

	if !vsockRequestEnabled(&vmCopyWithInstancetype.Spec) {
		return nil
	}

	if vmitrait.IsAutoAttachVSOCK(vmi) {
		return nil
	}

	if !c.isVSOCKLiveUpdateEligible(vmi) {
		return nil
	}

	if !c.isKubeVirtInfrastructureSettled() {
		c.recorder.Event(vm, k8score.EventTypeNormal, vsockLiveUpdateDeferredReason,
			"Deferring VSOCK live update: KubeVirt infrastructure is not ready")
		return nil
	}
	if migrations.IsMigrating(vmi) {
		c.recorder.Event(vm, k8score.EventTypeNormal, vsockLiveUpdateDeferredReason,
			"Deferring VSOCK live update: another migration is in progress")
		return nil
	}

	logger := log.Log.Object(vmi)
	logger.V(2).Info("Enabling VSOCK on the running VMI")
	return c.patchVMIAutoattachVSOCK(vm, vmi, true)
}

func (c *Controller) syncVSOCKLiveUpdate(lastSeenVMSpec *virtv1.VirtualMachineSpec, vm *virtv1.VirtualMachine, vmi *virtv1.VirtualMachineInstance) error {
	if vmi == nil || vmi.DeletionTimestamp != nil || !vmi.IsRunning() {
		return nil
	}
	if lastSeenVMSpec == nil {
		return nil
	}

	lastSeenVM := &virtv1.VirtualMachine{
		ObjectMeta: vm.DeepCopy().ObjectMeta,
		Spec:       *lastSeenVMSpec.DeepCopy(),
	}
	if err := c.instancetypeController.ApplyToVM(lastSeenVM); err != nil {
		return err
	}
	if vsockRequestEnabled(&lastSeenVM.Spec) {
		return nil
	}

	vmCopyWithInstancetype := vm.DeepCopy()
	if err := c.instancetypeController.ApplyToVM(vmCopyWithInstancetype); err != nil {
		return err
	}

	if vsockRequestEnabled(&vmCopyWithInstancetype.Spec) && vmitrait.IsAutoAttachVSOCK(vmi) &&
		vmi.Status.VSOCKCID == nil && c.isVSOCKLiveUpdateEligible(vmi) {
		return nil
	}

	if vmitrait.IsAutoAttachVSOCK(vmi) && vmi.Status.VSOCKCID == nil {
		original := lastSeenVM.Spec.Template.Spec.Domain.Devices.AutoattachVSOCK
		log.Log.Object(vmi).V(2).Info("Reverting a pending VSOCK live-enablement request")
		if err := c.patchVMIAutoattachVSOCKValue(vmi, original); err != nil {
			return err
		}
		c.recorder.Event(vm, k8score.EventTypeNormal, vsockLiveUpdateRolledBackReason,
			"Reverted a pending VSOCK live-enablement request")
	}
	return nil
}

func (c *Controller) vsockRestartReason(lastSeenVM, currentVM *virtv1.VirtualMachine, vmi *virtv1.VirtualMachineInstance) (string, string) {
	if vmi == nil {
		return "", ""
	}
	if !vsockRequestEnabled(&currentVM.Spec) && vmi.Status.VSOCKCID != nil {
		return vsockRemovalRestartReason,
			"VSOCK removed in template spec. The device is attached to the running VMI; restart the VM to remove it"
	}
	if vsockAttachmentFailed(vmi) {
		return vsockAttachmentFailedReason,
			"VSOCK live attachment failed; automatic retries continue. Restarting the VM applies the requested configuration."
	}
	if vsockEnablementPending(lastSeenVM, currentVM, vmi) && !c.isVSOCKLiveUpdateEligible(vmi) {
		switch {
		case !c.clusterConfig.VSOCKEnabled():
			return vsockGateDisabledReason, "VSOCK hotplug requires the VSOCK feature gate to be enabled"
		case !c.clusterConfig.IsVMRolloutStrategyLiveUpdate():
			return vsockRolloutStrategyReason, "VSOCK hotplug is only available with the LiveUpdate VM rollout strategy"
		case !c.liveMigrateWorkloadUpdateMethodEnabled():
			return vsockLiveMigrateMissingReason, "VSOCK hotplug requires the LiveMigrate workload update method"
		case !vmi.IsMigratable():
			return vsockNotMigratableReason, "VSOCK hotplug is only available for migratable VMs"
		}
	}
	return "", ""
}

func vsockAttachmentFailed(vmi *virtv1.VirtualMachineInstance) bool {
	if !vmitrait.IsAutoAttachVSOCK(vmi) || vmi.Status.VSOCKCID == nil {
		return false
	}
	cm := controller.NewVirtualMachineInstanceConditionManager()
	cond := cm.GetCondition(vmi, virtv1.VirtualMachineInstanceSynchronized)
	return cond != nil &&
		cond.Status == k8score.ConditionFalse &&
		cond.Reason == com.VSOCKHotplugFailedReason
}

func (c *Controller) isVSOCKLiveUpdateEligible(vmi *virtv1.VirtualMachineInstance) bool {
	return c.clusterConfig.VSOCKEnabled() &&
		c.clusterConfig.IsVMRolloutStrategyLiveUpdate() &&
		c.liveMigrateWorkloadUpdateMethodEnabled() &&
		vmi.IsMigratable()
}

func (c *Controller) liveMigrateWorkloadUpdateMethodEnabled() bool {
	for _, obj := range c.kubeVirtStore.List() {
		kv, ok := obj.(*virtv1.KubeVirt)
		if !ok {
			continue
		}
		if slices.Contains(kv.Spec.WorkloadUpdateStrategy.WorkloadUpdateMethods, virtv1.WorkloadUpdateMethodLiveMigrate) {
			return true
		}
	}
	return false
}

func (c *Controller) isKubeVirtInfrastructureSettled() bool {
	for _, obj := range c.kubeVirtStore.List() {
		kv, ok := obj.(*virtv1.KubeVirt)
		if !ok {
			continue
		}
		if kv.Status.Phase == virtv1.KubeVirtPhaseDeployed &&
			kv.Status.ObservedDeploymentID == kv.Status.TargetDeploymentID {
			return true
		}
	}
	return false
}

func (c *Controller) patchVMIAutoattachVSOCK(vm *virtv1.VirtualMachine, vmi *virtv1.VirtualMachineInstance, enable bool) error {
	c.recorder.Event(vm, k8score.EventTypeNormal, vsockLiveUpdatePatchedReason,
		"Applying the VSOCK request to the running VMI")
	return c.patchVMIAutoattachVSOCKValue(vmi, &enable)
}

func (c *Controller) patchVMIAutoattachVSOCKValue(vmi *virtv1.VirtualMachineInstance, value *bool) error {
	patchSet := patch.New(
		patch.WithTest("/metadata/resourceVersion", vmi.ResourceVersion),
	)
	if vmi.Spec.Domain.Devices.AutoattachVSOCK == nil {
		if value != nil {
			patchSet.AddOption(patch.WithAdd("/spec/domain/devices/autoattachVSOCK", *value))
		}
	} else {
		if value == nil {
			patchSet.AddOption(patch.WithRemove("/spec/domain/devices/autoattachVSOCK"))
		} else {
			patchSet.AddOption(
				patch.WithTest("/spec/domain/devices/autoattachVSOCK", *vmi.Spec.Domain.Devices.AutoattachVSOCK),
				patch.WithReplace("/spec/domain/devices/autoattachVSOCK", *value),
			)
		}
	}

	if patchSet.IsEmpty() {
		return nil
	}

	patchBytes, err := patchSet.GeneratePayload()
	if err != nil {
		return err
	}

	_, err = c.clientset.VirtualMachineInstance(vmi.Namespace).Patch(context.Background(), vmi.Name, types.JSONPatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patching VMI autoattachVSOCK failed: %w", err)
	}
	return nil
}
