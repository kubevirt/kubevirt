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

package hypervisor

import (
	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/hypervisor/kvm"
	"kubevirt.io/kubevirt/pkg/hypervisor/mshv"
	"kubevirt.io/kubevirt/pkg/virt-handler/cgroup"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
)

type VirtRuntime interface {
	HandleHousekeeping(vmi *v1.VirtualMachineInstance, cgroupManager cgroup.Manager, domain *api.Domain) error
	AdjustResources(vmi *v1.VirtualMachineInstance, config *v1.KubeVirtConfiguration) error
}

func GetVirtRuntime(hypervisorName string) VirtRuntime {
	logger := log.Log.With("controller", "vm")
	switch hypervisorName {
	case v1.HyperVDirectHypervisorName:
		detect := func(vmi *v1.VirtualMachineInstance) (mshv.PodIsolation, error) {
			res, err := isolation.Detect(vmi)
			if err != nil {
				return nil, err
			}
			return res, nil
		}
		return mshv.NewMshvVirtRuntime(detect, logger)
	default:
		detect := func(vmi *v1.VirtualMachineInstance) (kvm.PodIsolation, error) {
			res, err := isolation.Detect(vmi)
			if err != nil {
				return nil, err
			}
			return res, nil
		}
		return kvm.NewKvmVirtRuntime(detect, logger)
	}
}
