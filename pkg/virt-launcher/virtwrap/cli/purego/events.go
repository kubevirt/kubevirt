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

	golibvirt "github.com/digitalocean/go-libvirt"
	"libvirt.org/go/libvirt"

	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
)

func (c *Connection) DomainEventLifecycleRegister(callback cli.LifecycleEventCallback) error {
	return c.addPersistent(func(parent context.Context) (context.CancelFunc, error) {
		ctx, cancel := context.WithCancel(parent)
		ch, err := c.lv.LifecycleEvents(ctx)
		if err != nil {
			cancel()
			return nil, asLibvirtError(err)
		}
		go func() {
			for event := range ch {
				callback(event.Dom.Name, &libvirt.DomainEventLifecycle{
					Event:  libvirt.DomainEventType(event.Event),
					Detail: int(event.Detail),
				})
			}
		}()
		return cancel, nil
	})
}

func (c *Connection) DomainEventRebootRegister(callback cli.RebootEventCallback) error {
	return c.subscribePersistent(golibvirt.DomainEventIDReboot, func(event any) {
		msg, ok := event.(*golibvirt.DomainEventCallbackRebootMsg)
		if !ok {
			logUnexpectedEvent("reboot", event)
			return
		}
		callback(msg.Msg.Dom.Name)
	})
}

func (c *Connection) DomainEventDeviceAddedRegister(callback cli.DeviceAddedEventCallback) error {
	return c.subscribePersistent(golibvirt.DomainEventIDDeviceAdded, func(event any) {
		msg, ok := event.(*golibvirt.DomainEventCallbackDeviceAddedMsg)
		if !ok {
			logUnexpectedEvent("device-added", event)
			return
		}
		callback(msg.Dom.Name, &libvirt.DomainEventDeviceAdded{DevAlias: msg.DevAlias})
	})
}

func (c *Connection) DomainEventDeviceRemovedRegister(callback cli.DeviceRemovedEventCallback) error {
	return c.subscribePersistent(golibvirt.DomainEventIDDeviceRemoved, func(event any) {
		msg, ok := event.(*golibvirt.DomainEventCallbackDeviceRemovedMsg)
		if !ok {
			logUnexpectedEvent("device-removed", event)
			return
		}
		callback(msg.Msg.Dom.Name, &libvirt.DomainEventDeviceRemoved{DevAlias: msg.Msg.DevAlias})
	})
}

func (c *Connection) DomainEventMemoryDeviceSizeChangeRegister(callback cli.MemoryDeviceSizeChangeEventCallback) error {
	return c.subscribePersistent(golibvirt.DomainEventIDMemoryDeviceSizeChange, func(event any) {
		msg, ok := event.(*golibvirt.DomainEventMemoryDeviceSizeChangeMsg)
		if !ok {
			logUnexpectedEvent("memory-device-size-change", event)
			return
		}
		callback(msg.Dom.Name, &libvirt.DomainEventMemoryDeviceSizeChange{
			Alias: msg.Alias,
			Size:  msg.Size,
		})
	})
}

func (c *Connection) DomainEventJobCompletedRegister(callback cli.JobCompletedEventCallback) error {
	return c.subscribePersistent(golibvirt.DomainEventIDJobCompleted, func(event any) {
		msg, ok := event.(*golibvirt.DomainEventCallbackJobCompletedMsg)
		if !ok {
			logUnexpectedEvent("job-completed", event)
			return
		}
		info := jobInfoFromParams(msg.Params)
		callback(msg.Dom.Name, &libvirt.DomainEventJobCompleted{Info: *info})
	})
}

func (c *Connection) AgentEventLifecycleRegister(callback cli.AgentLifecycleEventCallback) error {
	return c.subscribePersistent(golibvirt.DomainEventIDAgentLifecycle, func(event any) {
		msg, ok := event.(*golibvirt.DomainEventCallbackAgentLifecycleMsg)
		if !ok {
			logUnexpectedEvent("agent-lifecycle", event)
			return
		}
		callback(msg.Dom.Name, &libvirt.DomainEventAgentLifecycle{
			State:  libvirt.ConnectDomainEventAgentLifecycleState(msg.State),
			Reason: libvirt.ConnectDomainEventAgentLifecycleReason(msg.Reason),
		})
	})
}

func (c *Connection) DomainEventMigrationIterationRegister(callback cli.MigrationIterationEventCallback) (int, error) {
	return c.subscribeVolatile(golibvirt.DomainEventIDMigrationIteration, func(event any) {
		msg, ok := event.(*golibvirt.DomainEventCallbackMigrationIterationMsg)
		if !ok {
			logUnexpectedEvent("migration-iteration", event)
			return
		}
		callback(msg.Dom.Name, &libvirt.DomainEventMigrationIteration{Iteration: int(msg.Iteration)})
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
	return c.subscribeVolatile(golibvirt.DomainEventIDDeviceRemoved, func(event any) {
		msg, ok := event.(*golibvirt.DomainEventCallbackDeviceRemovedMsg)
		if !ok {
			logUnexpectedEvent("device-removed", event)
			return
		}
		name := msg.Msg.Dom.Name
		if only != "" && name != only {
			return
		}
		callback(name, &libvirt.DomainEventDeviceRemoved{DevAlias: msg.Msg.DevAlias})
	})
}

func (c *Connection) VolatileDomainEventBlockJobRegister(callback cli.BlockJobEventCallback) (int, error) {
	return c.subscribeVolatile(golibvirt.DomainEventIDBlockJob2, func(event any) {
		msg, ok := event.(*golibvirt.DomainEventBlockJob2Msg)
		if !ok {
			logUnexpectedEvent("block-job-2", event)
			return
		}
		callback(msg.Dom.Name, &libvirt.DomainEventBlockJob{
			Disk:   msg.Dst,
			Type:   libvirt.DomainBlockJobType(msg.Type),
			Status: libvirt.ConnectDomainEventBlockJobStatus(msg.Status),
		})
	})
}

func (c *Connection) subscribePersistent(eventID golibvirt.DomainEventID, handle func(any)) error {
	return c.addPersistent(func(parent context.Context) (context.CancelFunc, error) {
		return c.watch(parent, eventID, handle)
	})
}

func (c *Connection) subscribeVolatile(eventID golibvirt.DomainEventID, handle func(any)) (int, error) {
	c.mu.Lock()
	parent := c.ctx
	c.mu.Unlock()
	cancel, err := c.watch(parent, eventID, handle)
	if err != nil {
		return 0, err
	}
	return c.addVolatile(cancel), nil
}

func (c *Connection) watch(parent context.Context, eventID golibvirt.DomainEventID, handle func(any)) (context.CancelFunc, error) {
	ctx, cancel := context.WithCancel(parent)
	events, err := c.lv.SubscribeEvents(ctx, eventID, nil)
	if err != nil {
		cancel()
		return nil, asLibvirtError(err)
	}
	go func() {
		for event := range events {
			handle(event)
		}
	}()
	return cancel, nil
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

func jobInfoFromParams(params []golibvirt.TypedParam) *libvirt.DomainJobInfo {
	info := &libvirt.DomainJobInfo{}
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
				info.Operation, info.OperationSet = libvirt.DomainJobOperationType(value), true
			}
		case jobSuccess:
			if value, ok := uintParam(param.Value); ok {
				info.JobSuccess, info.JobSuccessSet = value != 0, true
			}
		case jobErrorMessage:
			if value, ok := param.Value.I.(string); ok {
				info.ErrorMessage, info.ErrorMessageSet = value, true
			}
		}
	}
	return info
}

func uintParam(value golibvirt.TypedParamValue) (uint64, bool) {
	switch typed := value.I.(type) {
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

func intParam(value golibvirt.TypedParamValue) (int, bool) {
	switch typed := value.I.(type) {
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

func stringParam(value golibvirt.TypedParamValue) (string, bool) {
	typed, ok := value.I.(string)
	return typed, ok
}

func floatParam(value golibvirt.TypedParamValue) (float64, bool) {
	switch typed := value.I.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	default:
		return 0, false
	}
}
