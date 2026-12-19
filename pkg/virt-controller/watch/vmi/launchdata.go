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
	"encoding/json"
	"fmt"

	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/util"
)

// launchDataState is the outcome of resolving the LaunchData CR referenced by
// a VMI. A VMI that does not reference a LaunchData resolves to
// launchDataNotRequired, which is the only state besides launchDataReady that
// allows the virt-launcher pod to be created.
type launchDataState int

const (
	// launchDataNotRequired means the VMI does not reference a LaunchData CR.
	launchDataNotRequired launchDataState = iota
	// launchDataReady means the referenced CR exists, it is owned by the VMI's
	// owning VirtualMachine and it carries the digest required by the platform.
	launchDataReady
	// launchDataNotFound means the referenced CR does not exist yet.
	launchDataNotFound
	// launchDataInvalid means the referenced CR exists but cannot be used to
	// launch this VMI.
	launchDataInvalid
)

// launchDataResolution is the result of resolving a VMI's launchDataRef,
// together with the message explaining a non-ready state.
type launchDataResolution struct {
	state      launchDataState
	launchData *v1.LaunchData
	message    string
}

// canCreatePod reports whether the virt-launcher pod may be created.
func (r launchDataResolution) canCreatePod() bool {
	return r.state == launchDataNotRequired || r.state == launchDataReady
}

// addLaunchData handles the addition of a LaunchData, enqueuing affected VMIs.
func (c *Controller) addLaunchData(obj interface{}) {
	launchData := obj.(*v1.LaunchData)
	if launchData.DeletionTimestamp != nil {
		return
	}
	for _, vmi := range c.listVMIsMatchingLaunchData(launchData.Namespace, launchData.Name) {
		log.Log.V(4).Infof("LaunchData %s/%s created for vmi %s", launchData.Namespace, launchData.Name, vmi.Name)
		c.enqueueVirtualMachine(vmi)
	}
}

// deleteLaunchData handles the deletion of a LaunchData, enqueuing affected VMIs.
func (c *Controller) deleteLaunchData(obj interface{}) {
	launchData, ok := obj.(*v1.LaunchData)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			log.Log.Reason(fmt.Errorf(tombstoneGetObjectErrFmt, obj)).Error(deleteNotifFailed)
			return
		}
		launchData, ok = tombstone.Obj.(*v1.LaunchData)
		if !ok {
			log.Log.Reason(fmt.Errorf("tombstone contained object that is not a LaunchData %#v", obj)).Error(deleteNotifFailed)
			return
		}
	}
	for _, vmi := range c.listVMIsMatchingLaunchData(launchData.Namespace, launchData.Name) {
		log.Log.V(4).Infof("LaunchData %s/%s deleted for vmi %s", launchData.Namespace, launchData.Name, vmi.Name)
		c.enqueueVirtualMachine(vmi)
	}
}

// listVMIsMatchingLaunchData finds all VMIs that reference the given LaunchData name.
func (c *Controller) listVMIsMatchingLaunchData(namespace, name string) []*v1.VirtualMachineInstance {
	var result []*v1.VirtualMachineInstance
	for _, obj := range c.vmiIndexer.List() {
		vmi := obj.(*v1.VirtualMachineInstance)
		if vmi.Namespace != namespace {
			continue
		}
		if ref, hasRef := util.LaunchDataRef(vmi); hasRef && ref == name {
			result = append(result, vmi.DeepCopy())
		}
	}
	return result
}

// resolveLaunchData resolves the LaunchData CR referenced by the VMI and
// reports whether it can be used to launch this VMI.
//
// A VMI that references a LaunchData is never launched without it: if the
// feature gate is off, the CR is missing, it belongs to another VM, or it does
// not carry the digest the platform measures, the pod is not created. Starting
// such a VMI anyway would boot a confidential guest whose launch register was
// never populated, which the guest can only detect once it has already booted.
func (c *Controller) resolveLaunchData(vmi *v1.VirtualMachineInstance) launchDataResolution {
	launchDataRef, hasRef := util.LaunchDataRef(vmi)
	if !hasRef {
		return launchDataResolution{state: launchDataNotRequired}
	}

	if !c.clusterConfig.InjectLaunchDataEnabled() {
		return launchDataResolution{
			state: launchDataInvalid,
			message: fmt.Sprintf("VMI references LaunchData %s but the InjectLaunchData "+
				"feature gate is not enabled", launchDataRef),
		}
	}

	key := controller.NamespacedKey(vmi.Namespace, launchDataRef)
	obj, exists, err := c.launchDataIndexer.GetByKey(key)
	if err != nil {
		return launchDataResolution{
			state:   launchDataNotFound,
			message: fmt.Sprintf("failed to look up LaunchData %s: %v", key, err),
		}
	}
	if !exists {
		return launchDataResolution{
			state:   launchDataNotFound,
			message: fmt.Sprintf("LaunchData %s does not exist, waiting for it to appear", key),
		}
	}

	launchData := obj.(*v1.LaunchData)

	// A LaunchData belongs to exactly one VM, named by its controller
	// ownerReference. Without this check a user could point a second VM at a
	// LaunchData provisioned for the first one and have it launch with someone
	// else's attested configuration.
	//
	// The comparison is by UID, not by name: a VM that is deleted and recreated
	// with the same name is a different VM and must not inherit the data. It is
	// done here rather than left to garbage collection, which deletes the
	// LaunchData of a deleted VM asynchronously; until it does, the stale
	// LaunchData still exists and only the UID tells the two VMs apart.
	//
	// A standalone VMI has no owning VirtualMachine, so it cannot use this
	// feature. Admission already rejects such a VMI; this is the second check.
	vmRef, ok := util.OwningVirtualMachine(vmi)
	if !ok {
		return launchDataResolution{
			state: launchDataInvalid,
			message: fmt.Sprintf("LaunchData %s can only be used by a VMI owned by a "+
				"VirtualMachine, but this VMI has no VirtualMachine owner", key),
		}
	}
	launchDataOwner, ok := util.OwningVirtualMachine(launchData)
	if !ok {
		return launchDataResolution{
			state:   launchDataInvalid,
			message: fmt.Sprintf("LaunchData %s is not owned by a VirtualMachine", key),
		}
	}
	if launchDataOwner.UID != vmRef.UID {
		return launchDataResolution{
			state: launchDataInvalid,
			message: fmt.Sprintf("LaunchData %s is owned by VirtualMachine %s (uid %s), not by the "+
				"VMI's owning VirtualMachine %s (uid %s)",
				key, launchDataOwner.Name, launchDataOwner.UID, vmRef.Name, vmRef.UID),
		}
	}

	// Each platform measures its own register, so the CR must carry the digest
	// for the platform this VMI actually runs on. Admission only guarantees
	// that exactly one of the two is set, because it does not see the VMI.
	switch {
	case util.IsTDXVMI(vmi):
		if launchData.Spec.InitData.MRConfigId == "" {
			return launchDataResolution{
				state:   launchDataInvalid,
				message: fmt.Sprintf("VMI uses TDX but LaunchData %s does not set initData mrConfigId", key),
			}
		}
	case util.IsSEVSNPVMI(vmi):
		if launchData.Spec.InitData.HostData == "" {
			return launchDataResolution{
				state:   launchDataInvalid,
				message: fmt.Sprintf("VMI uses SEV-SNP but LaunchData %s does not set initData hostData", key),
			}
		}
	default:
		return launchDataResolution{
			state:   launchDataInvalid,
			message: fmt.Sprintf("LaunchData %s is only supported for TDX or SEV-SNP VMIs", key),
		}
	}

	return launchDataResolution{state: launchDataReady, launchData: launchData}
}

// injectLaunchDataEnvVars adds the LaunchData values as environment variables
// to the compute container of the pod template, where the virt-launcher
// converter reads them when building the libvirt domain.
func injectLaunchDataEnvVars(pod *k8sv1.Pod, launchData *v1.LaunchData) {
	if launchData == nil || len(pod.Spec.Containers) == 0 {
		return
	}

	initData := launchData.Spec.InitData
	env := &pod.Spec.Containers[0].Env

	if initData.MRConfigId != "" {
		*env = append(*env, k8sv1.EnvVar{
			Name:  v1.LaunchDataMRConfigIdEnvVar,
			Value: initData.MRConfigId,
		})
	}
	if initData.HostData != "" {
		*env = append(*env, k8sv1.EnvVar{
			Name:  v1.LaunchDataHostDataEnvVar,
			Value: initData.HostData,
		})
	}
	if len(initData.OEMStrings) > 0 {
		// Marshalling a []string cannot fail.
		oemJSON, _ := json.Marshal(initData.OEMStrings)
		*env = append(*env, k8sv1.EnvVar{
			Name:  v1.LaunchDataOEMStringsEnvVar,
			Value: string(oemJSON),
		})
	}
}

// updateLaunchDataCondition sets the LaunchDataReady condition on the VMI
// status. VMIs that do not reference a LaunchData never carry the condition.
func updateLaunchDataCondition(vmiCopy *v1.VirtualMachineInstance, resolution launchDataResolution) {
	if resolution.state == launchDataNotRequired {
		return
	}

	condition := v1.VirtualMachineInstanceCondition{
		Type:    v1.VirtualMachineInstanceLaunchDataReady,
		Status:  k8sv1.ConditionFalse,
		Message: resolution.message,
	}

	switch resolution.state {
	case launchDataReady:
		condition.Status = k8sv1.ConditionTrue
		condition.Reason = v1.VirtualMachineInstanceReasonLaunchDataReady
		condition.Message = "LaunchData CR resolved"
	case launchDataNotFound:
		condition.Reason = v1.VirtualMachineInstanceReasonLaunchDataNotFound
	default:
		condition.Reason = v1.VirtualMachineInstanceReasonLaunchDataInvalid
	}

	controller.NewVirtualMachineInstanceConditionManager().UpdateCondition(vmiCopy, &condition)
}
