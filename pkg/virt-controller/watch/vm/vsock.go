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
	"kubevirt.io/kubevirt/pkg/defaults"
	"kubevirt.io/kubevirt/pkg/util/migrations"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	"kubevirt.io/kubevirt/pkg/vmitrait"
)

const (
	vsockLiveUpdateDeferredReason = "VSOCKLiveUpdateDeferred"
	vsockLiveUpdatePatchedReason  = "VSOCKLiveUpdatePatched"

	vsockGateDisabledReason        = "VSOCKGateDisabled"
	vsockHotplugGateDisabledReason = "VSOCKHotplugGateDisabled"
	vsockRolloutStrategyReason     = "VSOCKRolloutStrategyIneligible"
	vsockLiveMigrateMissingReason  = "VSOCKLiveMigrateMissing"
	vsockNotMigratableReason       = "VSOCKNotMigratable"
	vsockPCIeHotplugReason         = "VSOCKPCIeHotplugUnsupported"
	vsockRemovalRestartReason      = "VSOCKRemovalRequiresRestart"
)

func vsockRequestEnabled(spec *virtv1.VirtualMachineSpec) bool {
	return spec != nil && spec.Template != nil &&
		spec.Template.Spec.Domain.Devices.AutoattachVSOCK != nil &&
		*spec.Template.Spec.Domain.Devices.AutoattachVSOCK
}

func (c *Controller) handleVSOCKChangeRequest(vm *virtv1.VirtualMachine, vmi *virtv1.VirtualMachineInstance) error {
	if vmi == nil || vmi.DeletionTimestamp != nil || !vmi.IsRunning() {
		return nil
	}

	if vmi.Status.VSOCKCID != nil || vmitrait.IsAutoAttachVSOCK(vmi) {
		return nil
	}

	if !vsockRequestEnabled(&vm.Spec) {
		return nil
	}

	if controller.NewVirtualMachineConditionManager().HasCondition(vm, virtv1.VirtualMachineRestartRequired) {
		return nil
	}

	kv := c.clusterConfig.GetConfigFromKubeVirtCR()

	if reason, _ := vsockEnablementBlocker(kv, vmi); reason != "" {
		return nil
	}

	if !isKubeVirtInfrastructureSettled(kv) {
		c.recorder.Event(vm, k8score.EventTypeNormal, vsockLiveUpdateDeferredReason,
			"Deferring VSOCK live update: KubeVirt infrastructure is not ready")
		return nil
	}
	if migrations.IsMigrating(vmi) || c.hasUnfinishedMigration(vmi) {
		c.recorder.Event(vm, k8score.EventTypeNormal, vsockLiveUpdateDeferredReason,
			"Deferring VSOCK live update: another migration is in progress")
		return nil
	}

	log.Log.Object(vmi).V(2).Info("Enabling VSOCK on the running VMI")
	return c.patchVMIAutoattachVSOCK(vm, vmi)
}

func (c *Controller) vsockRestartReason(vm *virtv1.VirtualMachine, vmi *virtv1.VirtualMachineInstance) (string, string) {
	requested := vsockRequestEnabled(&vm.Spec)
	if requested == vmitrait.IsAutoAttachVSOCK(vmi) {
		return "", ""
	}
	if !requested {
		return vsockRemovalRestartReason,
			"VSOCK removed in template spec. Restart the VM to remove the applied VSOCK configuration"
	}
	return vsockEnablementBlocker(c.clusterConfig.GetConfigFromKubeVirtCR(), vmi)
}

func vsockEnablementBlocker(kv *virtv1.KubeVirt, vmi *virtv1.VirtualMachineInstance) (string, string) {
	if kv == nil {
		kv = &virtv1.KubeVirt{}
	}
	switch {
	case !featuregate.IsEnabled(featuregate.VSOCKGate, kv.Spec.Configuration.DeveloperConfiguration):
		return vsockGateDisabledReason, "VSOCK hotplug requires the VSOCK feature gate to be enabled"
	case !featuregate.IsEnabled(featuregate.VSOCKHotplugGate, kv.Spec.Configuration.DeveloperConfiguration):
		return vsockHotplugGateDisabledReason, "VSOCK hotplug requires the VSOCKHotplug feature gate to be enabled"
	case !isVMRolloutStrategyLiveUpdate(kv):
		return vsockRolloutStrategyReason, "VSOCK hotplug is only available with the LiveUpdate VM rollout strategy"
	case !hasLiveMigrateMethod(kv):
		return vsockLiveMigrateMissingReason, "VSOCK hotplug requires the LiveMigrate workload update method"
	case !vmi.IsMigratable():
		return vsockNotMigratableReason, "VSOCK hotplug is only available for migratable VMs"
	case !supportsVSOCKHotplug(vmi):
		return vsockPCIeHotplugReason, "VSOCK hotplug is only available for VMs with PCIe hotplug support"
	}
	return "", ""
}

func (c *Controller) hasUnfinishedMigration(vmi *virtv1.VirtualMachineInstance) bool {
	objs, err := c.migrationIndexer.ByIndex(controller.ByVMINameIndex, controller.NamespacedKey(vmi.Namespace, vmi.Name))
	if err != nil {
		log.Log.Object(vmi).Reason(err).Error("Failed to use byVMIName index for migrations")
		return true
	}
	for _, obj := range objs {
		if !obj.(*virtv1.VirtualMachineInstanceMigration).IsFinal() {
			return true
		}
	}
	return false
}

func supportsVSOCKHotplug(vmi *virtv1.VirtualMachineInstance) bool {
	return defaults.SupportsPCIeHotplug(&vmi.Spec) &&
		vmi.Annotations[virtv1.PlacePCIDevicesOnRootComplex] != "true"
}

func isVMRolloutStrategyLiveUpdate(kv *virtv1.KubeVirt) bool {
	strategy := kv.Spec.Configuration.VMRolloutStrategy
	return strategy == nil || *strategy == virtv1.VMRolloutStrategyLiveUpdate
}

func hasLiveMigrateMethod(kv *virtv1.KubeVirt) bool {
	return kv != nil && slices.Contains(kv.Spec.WorkloadUpdateStrategy.WorkloadUpdateMethods, virtv1.WorkloadUpdateMethodLiveMigrate)
}

func isKubeVirtInfrastructureSettled(kv *virtv1.KubeVirt) bool {
	return kv != nil && kv.Status.Phase == virtv1.KubeVirtPhaseDeployed &&
		kv.Status.ObservedDeploymentID == kv.Status.TargetDeploymentID
}

func (c *Controller) requeueVSOCKRequests(oldKV, newKV *virtv1.KubeVirt) {
	if !vsockPolicyChanged(oldKV, newKV) {
		return
	}

	for _, obj := range c.vmIndexer.List() {
		if vm := obj.(*virtv1.VirtualMachine); vsockRequestEnabled(&vm.Spec) {
			c.enqueueVm(vm)
		}
	}
}

func vsockPolicyChanged(oldKV, newKV *virtv1.KubeVirt) bool {
	oldConfig, newConfig := &oldKV.Spec.Configuration, &newKV.Spec.Configuration
	for _, gate := range []string{featuregate.VSOCKGate, featuregate.VSOCKHotplugGate} {
		if featuregate.IsEnabled(gate, oldConfig.DeveloperConfiguration) != featuregate.IsEnabled(gate, newConfig.DeveloperConfiguration) {
			return true
		}
	}
	return isVMRolloutStrategyLiveUpdate(oldKV) != isVMRolloutStrategyLiveUpdate(newKV) ||
		hasLiveMigrateMethod(oldKV) != hasLiveMigrateMethod(newKV) ||
		isKubeVirtInfrastructureSettled(oldKV) != isKubeVirtInfrastructureSettled(newKV)
}

func (c *Controller) patchVMIAutoattachVSOCK(vm *virtv1.VirtualMachine, vmi *virtv1.VirtualMachineInstance) error {
	patchBytes, err := patch.New(
		patch.WithTest("/metadata/resourceVersion", vmi.ResourceVersion),
		patch.WithAdd("/spec/domain/devices/autoattachVSOCK", true),
	).GeneratePayload()
	if err != nil {
		return err
	}

	_, err = c.clientset.VirtualMachineInstance(vmi.Namespace).Patch(context.Background(), vmi.Name, types.JSONPatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patching VMI autoattachVSOCK failed: %w", err)
	}

	c.recorder.Event(vm, k8score.EventTypeNormal, vsockLiveUpdatePatchedReason,
		"Applied the VSOCK request to the running VMI")
	return nil
}
