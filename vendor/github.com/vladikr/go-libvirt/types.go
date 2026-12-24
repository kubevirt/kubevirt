package libvirt

import "fmt"

// Program is the libvirt remote program number, REMOTE_PROGRAM.
const Program uint32 = 0x20008086

// Version is the remote protocol version virtqemud accepts.
const Version uint32 = 1

// Domain is one libvirt domain, as the remote protocol identifies it.
type Domain struct {
	Name string
	UUID [16]byte
	ID   int32
}

// Param is one remote_typed_param value.
type Param struct {
	Field string
	Value any
}

// Error is a libvirt remote_error reduced to the code and message virt-launcher checks.
type Error struct {
	Code    int32
	Message string
}

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("libvirt error %d", e.Code)
	}
	return e.Message
}

// JobInfo is the fixed part of a domain job, without the typed-parameter stats.
type JobInfo struct {
	Type          int32
	TimeElapsed   uint64
	TimeRemaining uint64
	DataTotal     uint64
	DataProcessed uint64
	DataRemaining uint64
	MemTotal      uint64
	MemProcessed  uint64
	MemRemaining  uint64
	FileTotal     uint64
	FileProcessed uint64
	FileRemaining uint64
}

// DomainInfo is the remote_domain_get_info_ret fields.
type DomainInfo struct {
	State     uint8
	MaxMem    uint64
	Memory    uint64
	NrVirtCPU uint16
	CPUTime   uint64
}

// NodeInfo is the remote_node_get_info_ret fields.
type NodeInfo struct {
	Model   [32]byte
	Memory  uint64
	CPUs    int32
	MHz     int32
	Nodes   int32
	Sockets int32
	Cores   int32
	Threads int32
}

// BlockInfo is allocation, capacity, and physical size in bytes.
type BlockInfo struct {
	Allocation uint64
	Capacity   uint64
	Physical   uint64
}

// DiskError is one disk and its error code.
type DiskError struct {
	Disk  string
	Error int32
}

// MemoryStat is one guest memory counter.
type MemoryStat struct {
	Tag   int32
	Value uint64
}

// BlockJobInfo is the progress of one block job.
type BlockJobInfo struct {
	Found     bool
	Type      int32
	Bandwidth uint64
	Current   uint64
	End       uint64
}

// DomainStats is one domain and the typed parameters returned for it.
type DomainStats struct {
	Domain Domain
	Params []Param
}
