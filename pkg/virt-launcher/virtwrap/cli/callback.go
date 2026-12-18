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

package cli

import (
	"libvirt.org/go/libvirt"

	"kubevirt.io/client-go/log"
)

// Event callbacks carry the domain name instead of a *libvirt.Domain.
// The cgo client resolves the name before invoking them. A pure-Go client
// can deliver the same callbacks without constructing a cgo domain pointer.

type LifecycleEventCallback func(domainName string, event *libvirt.DomainEventLifecycle)
type RebootEventCallback func(domainName string)
type DeviceAddedEventCallback func(domainName string, event *libvirt.DomainEventDeviceAdded)
type DeviceRemovedEventCallback func(domainName string, event *libvirt.DomainEventDeviceRemoved)
type MigrationIterationEventCallback func(domainName string, event *libvirt.DomainEventMigrationIteration)
type AgentLifecycleEventCallback func(domainName string, event *libvirt.DomainEventAgentLifecycle)
type JobCompletedEventCallback func(domainName string, event *libvirt.DomainEventJobCompleted)
type MemoryDeviceSizeChangeEventCallback func(domainName string, event *libvirt.DomainEventMemoryDeviceSizeChange)
type BlockJobEventCallback func(domainName string, event *libvirt.DomainEventBlockJob)

func domainNameFromEvent(d *libvirt.Domain) string {
	if d == nil {
		return ""
	}
	name, err := d.GetName()
	if err != nil {
		log.Log.Reason(err).Info("Could not determine name of libvirt domain in event callback.")
		return ""
	}
	return name
}

func adaptLifecycle(callback LifecycleEventCallback) libvirt.DomainEventLifecycleCallback {
	return func(_ *libvirt.Connect, d *libvirt.Domain, event *libvirt.DomainEventLifecycle) {
		callback(domainNameFromEvent(d), event)
	}
}

func adaptReboot(callback RebootEventCallback) libvirt.DomainEventGenericCallback {
	return func(_ *libvirt.Connect, d *libvirt.Domain) {
		callback(domainNameFromEvent(d))
	}
}

func adaptDeviceAdded(callback DeviceAddedEventCallback) libvirt.DomainEventDeviceAddedCallback {
	return func(_ *libvirt.Connect, d *libvirt.Domain, event *libvirt.DomainEventDeviceAdded) {
		callback(domainNameFromEvent(d), event)
	}
}

func adaptDeviceRemoved(callback DeviceRemovedEventCallback) libvirt.DomainEventDeviceRemovedCallback {
	return func(_ *libvirt.Connect, d *libvirt.Domain, event *libvirt.DomainEventDeviceRemoved) {
		callback(domainNameFromEvent(d), event)
	}
}

func adaptMigrationIteration(callback MigrationIterationEventCallback) libvirt.DomainEventMigrationIterationCallback {
	return func(_ *libvirt.Connect, d *libvirt.Domain, event *libvirt.DomainEventMigrationIteration) {
		callback(domainNameFromEvent(d), event)
	}
}

func adaptAgentLifecycle(callback AgentLifecycleEventCallback) libvirt.DomainEventAgentLifecycleCallback {
	return func(_ *libvirt.Connect, d *libvirt.Domain, event *libvirt.DomainEventAgentLifecycle) {
		callback(domainNameFromEvent(d), event)
	}
}

func adaptJobCompleted(callback JobCompletedEventCallback) libvirt.DomainEventJobCompletedCallback {
	return func(_ *libvirt.Connect, d *libvirt.Domain, event *libvirt.DomainEventJobCompleted) {
		callback(domainNameFromEvent(d), event)
	}
}

func adaptMemoryDeviceSizeChange(callback MemoryDeviceSizeChangeEventCallback) libvirt.DomainEventMemoryDeviceSizeChangeCallback {
	return func(_ *libvirt.Connect, d *libvirt.Domain, event *libvirt.DomainEventMemoryDeviceSizeChange) {
		callback(domainNameFromEvent(d), event)
	}
}

func adaptBlockJob(callback BlockJobEventCallback) libvirt.DomainEventBlockJobCallback {
	return func(_ *libvirt.Connect, d *libvirt.Domain, event *libvirt.DomainEventBlockJob) {
		callback(domainNameFromEvent(d), event)
	}
}
