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
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli/lv"
)

// Event callbacks carry the domain name. The pure-Go client fills it from the
// RPC event without a cgo domain pointer.

type LifecycleEventCallback func(domainName string, event *lv.DomainEventLifecycle)
type RebootEventCallback func(domainName string)
type DeviceAddedEventCallback func(domainName string, event *lv.DomainEventDeviceAdded)
type DeviceRemovedEventCallback func(domainName string, event *lv.DomainEventDeviceRemoved)
type MigrationIterationEventCallback func(domainName string, event *lv.DomainEventMigrationIteration)
type AgentLifecycleEventCallback func(domainName string, event *lv.DomainEventAgentLifecycle)
type JobCompletedEventCallback func(domainName string, event *lv.DomainEventJobCompleted)
type MemoryDeviceSizeChangeEventCallback func(domainName string, event *lv.DomainEventMemoryDeviceSizeChange)
type BlockJobEventCallback func(domainName string, event *lv.DomainEventBlockJob)
