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

package network

import (
	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
)

var (
	NetworksToHotplugWhoseInterfacesAreNotInTheDomain = networksToHotplugWhoseInterfacesAreNotInTheDomain
	NewVirtIOInterfaceManager                         = newVirtIOInterfaceManager
	InterfacesToHotUnplug                             = interfacesToHotUnplug
)

const LibvirtInterfaceLinkStateDown = libvirtInterfaceLinkStateDown

type VMConfigurator = vmConfigurator

func (vim *virtIOInterfaceManager) HotplugVirtioInterface(vmi *v1.VirtualMachineInstance, currentDomain, updatedDomain *api.Domain) error {
	return vim.hotplugVirtioInterface(vmi, currentDomain, updatedDomain)
}

func (vim *virtIOInterfaceManager) UpdateDomainLinkState(currentDomain, desiredDomain *api.Domain) error {
	return vim.updateDomainLinkState(currentDomain, desiredDomain)
}
