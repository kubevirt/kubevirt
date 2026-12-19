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

package purego

import (
	"context"

	libvirt "github.com/vladikr/go-libvirt"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli/lv"
)

func (c *Connection) DomainEventLifecycleRegister(callback cli.LifecycleEventCallback) error {
	return c.subscribePersistent(libvirt.EventLifecycle, func(event libvirt.Event) {
		msg, ok := event.(libvirt.LifecycleEvent)
		if !ok {
			logUnexpectedEvent("lifecycle", event)
			return
		}
		callback(msg.Domain.Name, &lv.DomainEventLifecycle{
			Event:  lv.DomainEventType(msg.Event),
			Detail: int(msg.Detail),
		})
	})
}

func (c *Connection) DomainEventRebootRegister(callback cli.RebootEventCallback) error {
	return c.subscribePersistent(libvirt.EventReboot, func(event libvirt.Event) {
		msg, ok := event.(libvirt.RebootEvent)
		if !ok {
			logUnexpectedEvent("reboot", event)
			return
		}
		callback(msg.Domain.Name)
	})
}

func (c *Connection) DomainEventDeviceAddedRegister(callback cli.DeviceAddedEventCallback) error {
	return c.subscribePersistent(libvirt.EventDeviceAdded, func(event libvirt.Event) {
		msg, ok := event.(libvirt.DeviceEvent)
		if !ok || msg.Removed {
			logUnexpectedEvent("device-added", event)
			return
		}
		callback(msg.Domain.Name, &lv.DomainEventDeviceAdded{DevAlias: msg.Alias})
	})
}

func (c *Connection) DomainEventDeviceRemovedRegister(callback cli.DeviceRemovedEventCallback) error {
	return c.subscribePersistent(libvirt.EventDeviceRemoved, func(event libvirt.Event) {
		msg, ok := event.(libvirt.DeviceEvent)
		if !ok || !msg.Removed {
			logUnexpectedEvent("device-removed", event)
			return
		}
		callback(msg.Domain.Name, &lv.DomainEventDeviceRemoved{DevAlias: msg.Alias})
	})
}

func (c *Connection) DomainEventMemoryDeviceSizeChangeRegister(callback cli.MemoryDeviceSizeChangeEventCallback) error {
	return c.subscribePersistent(libvirt.EventMemoryDeviceSizeChange, func(event libvirt.Event) {
		msg, ok := event.(libvirt.MemoryDeviceSizeEvent)
		if !ok {
			logUnexpectedEvent("memory-device-size-change", event)
			return
		}
		callback(msg.Domain.Name, &lv.DomainEventMemoryDeviceSizeChange{
			Alias: msg.Alias,
			Size:  msg.Size,
		})
	})
}

func (c *Connection) DomainEventJobCompletedRegister(callback cli.JobCompletedEventCallback) error {
	return c.subscribePersistent(libvirt.EventJobCompleted, func(event libvirt.Event) {
		msg, ok := event.(libvirt.JobCompletedEvent)
		if !ok {
			logUnexpectedEvent("job-completed", event)
			return
		}
		info := jobInfoFromParams(msg.Params)
		callback(msg.Domain.Name, &lv.DomainEventJobCompleted{Info: *info})
	})
}

func (c *Connection) AgentEventLifecycleRegister(callback cli.AgentLifecycleEventCallback) error {
	return c.subscribePersistent(libvirt.EventAgentLifecycle, func(event libvirt.Event) {
		msg, ok := event.(libvirt.AgentEvent)
		if !ok {
			logUnexpectedEvent("agent-lifecycle", event)
			return
		}
		callback(msg.Domain.Name, &lv.DomainEventAgentLifecycle{
			State:  lv.ConnectDomainEventAgentLifecycleState(msg.State),
			Reason: lv.ConnectDomainEventAgentLifecycleReason(msg.Reason),
		})
	})
}

func (c *Connection) DomainEventMigrationIterationRegister(callback cli.MigrationIterationEventCallback) (int, error) {
	return c.subscribeVolatile(libvirt.EventMigrationIteration, func(event libvirt.Event) {
		msg, ok := event.(libvirt.MigrationIterationEvent)
		if !ok {
			logUnexpectedEvent("migration-iteration", event)
			return
		}
		callback(msg.Domain.Name, &lv.DomainEventMigrationIteration{Iteration: int(msg.Iteration)})
	})
}

func (c *Connection) VolatileDomainEventDeviceRemovedRegister(domain cli.VirDomain, callback cli.DeviceRemovedEventCallback) (int, error) {
	var only string
	if domain != nil {
		name, err := domain.GetName()
		if err != nil {
			return 0, err
		}
		only = name
	}
	return c.subscribeVolatile(libvirt.EventDeviceRemoved, func(event libvirt.Event) {
		msg, ok := event.(libvirt.DeviceEvent)
		if !ok || !msg.Removed {
			logUnexpectedEvent("device-removed", event)
			return
		}
		if only != "" && msg.Domain.Name != only {
			return
		}
		callback(msg.Domain.Name, &lv.DomainEventDeviceRemoved{DevAlias: msg.Alias})
	})
}

func (c *Connection) VolatileDomainEventBlockJobRegister(callback cli.BlockJobEventCallback) (int, error) {
	return c.subscribeVolatile(libvirt.EventBlockJob2, func(event libvirt.Event) {
		msg, ok := event.(libvirt.BlockJobEvent)
		if !ok {
			logUnexpectedEvent("block-job-2", event)
			return
		}
		callback(msg.Domain.Name, &lv.DomainEventBlockJob{
			Disk:   msg.Disk,
			Type:   lv.DomainBlockJobType(msg.Type),
			Status: lv.ConnectDomainEventBlockJobStatus(msg.Status),
		})
	})
}

func (c *Connection) subscribePersistent(eventID int32, handle func(libvirt.Event)) error {
	return c.addPersistent(func(context.Context) (context.CancelFunc, error) {
		return c.watch(eventID, handle)
	})
}

func (c *Connection) subscribeVolatile(eventID int32, handle func(libvirt.Event)) (int, error) {
	cancel, err := c.watch(eventID, handle)
	if err != nil {
		return 0, err
	}
	return c.addVolatile(cancel), nil
}

func (c *Connection) watch(eventID int32, handle func(libvirt.Event)) (context.CancelFunc, error) {
	id, err := c.rpc().RegisterEvent(eventID, nil)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	c.mu.Lock()
	if c.subs == nil {
		c.subs = map[int32]func(libvirt.Event){}
	}
	c.subs[id] = handle
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.subs, id)
		c.mu.Unlock()
	}, nil
}

func eventCallbackID(event libvirt.Event) (int32, bool) {
	switch typed := event.(type) {
	case libvirt.LifecycleEvent:
		return typed.CallbackID, true
	case libvirt.RebootEvent:
		return typed.CallbackID, true
	case libvirt.DeviceEvent:
		return typed.CallbackID, true
	case libvirt.AgentEvent:
		return typed.CallbackID, true
	case libvirt.MigrationIterationEvent:
		return typed.CallbackID, true
	case libvirt.JobCompletedEvent:
		return typed.CallbackID, true
	case libvirt.BlockJobEvent:
		return typed.CallbackID, true
	case libvirt.MemoryDeviceSizeEvent:
		return typed.CallbackID, true
	default:
		return 0, false
	}
}

func logUnexpectedEvent(kind string, event any) {
	log.Log.Errorf("pure-Go libvirt client received unexpected %s event payload %T", kind, event)
}

// job stat field names from libvirt's virDomainGetJobStats typed parameters.
const (
	jobTimeElapsed   = "time_elapsed"
	jobTimeRemaining = "time_remaining"
	jobDowntime      = "downtime"
	jobDataTotal     = "data_total"
	jobDataProcessed = "data_processed"
	jobDataRemaining = "data_remaining"
	jobMemTotal      = "memory_total"
	jobMemProcessed  = "memory_processed"
	jobMemRemaining  = "memory_remaining"
	jobDiskTotal     = "disk_total"
	jobDiskProcessed = "disk_processed"
	jobDiskRemaining = "disk_remaining"
	jobOperation     = "operation"
	jobSuccess       = "success"
	jobErrorMessage  = "errmsg"
)

func jobInfoFromParams(params []libvirt.Param) *lv.DomainJobInfo {
	info := &lv.DomainJobInfo{}
	for _, param := range params {
		switch param.Field {
		case jobTimeElapsed:
			if value, ok := uintParam(param.Value); ok {
				info.TimeElapsed, info.TimeElapsedSet = value, true
			}
		case jobTimeRemaining:
			if value, ok := uintParam(param.Value); ok {
				info.TimeRemaining, info.TimeRemainingSet = value, true
			}
		case jobDowntime:
			if value, ok := uintParam(param.Value); ok {
				info.Downtime, info.DowntimeSet = value, true
			}
		case jobDataTotal:
			if value, ok := uintParam(param.Value); ok {
				info.DataTotal, info.DataTotalSet = value, true
			}
		case jobDataProcessed:
			if value, ok := uintParam(param.Value); ok {
				info.DataProcessed, info.DataProcessedSet = value, true
			}
		case jobDataRemaining:
			if value, ok := uintParam(param.Value); ok {
				info.DataRemaining, info.DataRemainingSet = value, true
			}
		case jobMemTotal:
			if value, ok := uintParam(param.Value); ok {
				info.MemTotal, info.MemTotalSet = value, true
			}
		case jobMemProcessed:
			if value, ok := uintParam(param.Value); ok {
				info.MemProcessed, info.MemProcessedSet = value, true
			}
		case jobMemRemaining:
			if value, ok := uintParam(param.Value); ok {
				info.MemRemaining, info.MemRemainingSet = value, true
			}
		case jobDiskTotal:
			if value, ok := uintParam(param.Value); ok {
				info.DiskTotal, info.DiskTotalSet = value, true
			}
		case jobDiskProcessed:
			if value, ok := uintParam(param.Value); ok {
				info.DiskProcessed, info.DiskProcessedSet = value, true
			}
		case jobDiskRemaining:
			if value, ok := uintParam(param.Value); ok {
				info.DiskRemaining, info.DiskRemainingSet = value, true
			}
		case jobOperation:
			if value, ok := uintParam(param.Value); ok {
				info.Operation, info.OperationSet = lv.DomainJobOperationType(value), true
			}
		case jobSuccess:
			if value, ok := uintParam(param.Value); ok {
				info.JobSuccess, info.JobSuccessSet = value != 0, true
			}
		case jobErrorMessage:
			if value, ok := param.Value.(string); ok {
				info.ErrorMessage, info.ErrorMessageSet = value, true
			}
		}
	}
	return info
}

func uintParam(value any) (uint64, bool) {
	switch typed := value.(type) {
	case uint64:
		return typed, true
	case uint32:
		return uint64(typed), true
	case int64:
		if typed < 0 {
			return 0, false
		}
		return uint64(typed), true
	case int32:
		if typed < 0 {
			return 0, false
		}
		return uint64(typed), true
	default:
		return 0, false
	}
}

func intParam(value any) (int, bool) {
	switch typed := value.(type) {
	case int32:
		return int(typed), true
	case int64:
		return int(typed), true
	case uint32:
		return int(typed), true
	case uint64:
		return int(typed), true
	default:
		return 0, false
	}
}

func stringParam(value any) (string, bool) {
	typed, ok := value.(string)
	return typed, ok
}

func floatParam(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	default:
		return 0, false
	}
}
