package libvirt

// Event is one asynchronous libvirt message.
type Event interface {
	eventProc() uint32
}

// LifecycleEvent is a domain lifecycle callback.
type LifecycleEvent struct {
	CallbackID int32
	Domain     Domain
	Event      int32
	Detail     int32
}

func (LifecycleEvent) eventProc() uint32 { return procDomainEventCallbackLifecycle }

// RebootEvent is a domain reboot callback.
type RebootEvent struct {
	CallbackID int32
	Domain     Domain
}

func (RebootEvent) eventProc() uint32 { return procDomainEventCallbackReboot }

// DeviceEvent is a device added or removed callback.
type DeviceEvent struct {
	CallbackID int32
	Domain     Domain
	Alias      string
	Removed    bool
}

func (e DeviceEvent) eventProc() uint32 {
	if e.Removed {
		return procDomainEventCallbackDeviceRemoved
	}
	return procDomainEventCallbackDeviceAdded
}

// AgentEvent is a guest-agent lifecycle callback.
type AgentEvent struct {
	CallbackID int32
	Domain     Domain
	State      int32
	Reason     int32
}

func (AgentEvent) eventProc() uint32 { return procDomainEventCallbackAgentLifecycle }

// MigrationIterationEvent reports a migration iteration.
type MigrationIterationEvent struct {
	CallbackID int32
	Domain     Domain
	Iteration  int32
}

func (MigrationIterationEvent) eventProc() uint32 { return procDomainEventCallbackMigrationIter }

// JobCompletedEvent carries the typed parameters of a finished job.
type JobCompletedEvent struct {
	CallbackID int32
	Domain     Domain
	Params     []Param
}

func (JobCompletedEvent) eventProc() uint32 { return procDomainEventCallbackJobCompleted }

// BlockJobEvent is a block-job-2 message.
type BlockJobEvent struct {
	CallbackID int32
	Domain     Domain
	Disk       string
	Type       int32
	Status     int32
}

func (BlockJobEvent) eventProc() uint32 { return procDomainEventBlockJob2 }

// MemoryDeviceSizeEvent reports a changed memory-device size.
type MemoryDeviceSizeEvent struct {
	CallbackID int32
	Domain     Domain
	Alias      string
	Size       uint64
}

func (MemoryDeviceSizeEvent) eventProc() uint32 { return procDomainEventMemoryDeviceSizeChange }

// RawEvent is a message this client does not decode.
type RawEvent struct {
	Proc    uint32
	Payload []byte
}

func (e RawEvent) eventProc() uint32 { return e.Proc }

func decodeEvent(proc uint32, payload []byte) (Event, error) {
	d := buf{b: payload}
	switch proc {
	case procDomainEventCallbackLifecycle:
		id, dom, err := callbackDomain(&d)
		if err != nil {
			return nil, err
		}
		event, err := d.i32d()
		if err != nil {
			return nil, err
		}
		detail, err := d.i32d()
		if err != nil {
			return nil, err
		}
		return LifecycleEvent{CallbackID: id, Domain: dom, Event: event, Detail: detail}, nil
	case procDomainEventCallbackReboot:
		id, dom, err := callbackNestedDomain(&d)
		if err != nil {
			return nil, err
		}
		return RebootEvent{CallbackID: id, Domain: dom}, nil
	case procDomainEventCallbackDeviceAdded, procDomainEventCallbackDeviceRemoved:
		id, err := d.i32d()
		if err != nil {
			return nil, err
		}
		dom, err := d.domaind()
		if err != nil {
			return nil, err
		}
		alias, err := d.strd()
		if err != nil {
			return nil, err
		}
		return DeviceEvent{CallbackID: id, Domain: dom, Alias: alias, Removed: proc == procDomainEventCallbackDeviceRemoved}, nil
	case procDomainEventCallbackAgentLifecycle:
		id, dom, err := callbackDomain(&d)
		if err != nil {
			return nil, err
		}
		state, err := d.i32d()
		if err != nil {
			return nil, err
		}
		reason, err := d.i32d()
		if err != nil {
			return nil, err
		}
		return AgentEvent{CallbackID: id, Domain: dom, State: state, Reason: reason}, nil
	case procDomainEventCallbackMigrationIter:
		id, dom, err := callbackDomain(&d)
		if err != nil {
			return nil, err
		}
		iteration, err := d.i32d()
		if err != nil {
			return nil, err
		}
		return MigrationIterationEvent{CallbackID: id, Domain: dom, Iteration: iteration}, nil
	case procDomainEventCallbackJobCompleted:
		id, dom, err := callbackDomain(&d)
		if err != nil {
			return nil, err
		}
		params, err := d.paramsd()
		if err != nil {
			return nil, err
		}
		return JobCompletedEvent{CallbackID: id, Domain: dom, Params: params}, nil
	case procDomainEventBlockJob2:
		id, dom, err := callbackDomain(&d)
		if err != nil {
			return nil, err
		}
		disk, err := d.strd()
		if err != nil {
			return nil, err
		}
		typ, err := d.i32d()
		if err != nil {
			return nil, err
		}
		status, err := d.i32d()
		if err != nil {
			return nil, err
		}
		return BlockJobEvent{CallbackID: id, Domain: dom, Disk: disk, Type: typ, Status: status}, nil
	case procDomainEventMemoryDeviceSizeChange:
		id, dom, err := callbackDomain(&d)
		if err != nil {
			return nil, err
		}
		alias, err := d.strd()
		if err != nil {
			return nil, err
		}
		size, err := d.u64d()
		if err != nil {
			return nil, err
		}
		return MemoryDeviceSizeEvent{CallbackID: id, Domain: dom, Alias: alias, Size: size}, nil
	default:
		return RawEvent{Proc: proc, Payload: append([]byte(nil), payload...)}, nil
	}
}

func callbackDomain(d *buf) (int32, Domain, error) {
	id, err := d.i32d()
	if err != nil {
		return 0, Domain{}, err
	}
	dom, err := d.domaind()
	return id, dom, err
}

// Reboot wraps the domain in a nested message, but the bytes are the same
// as callback id followed by a domain.
func callbackNestedDomain(d *buf) (int32, Domain, error) { return callbackDomain(d) }
