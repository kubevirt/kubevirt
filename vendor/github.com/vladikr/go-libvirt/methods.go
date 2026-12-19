package libvirt

import (
	"io"
	"os"
)

func (c *Client) CloseConnection() error {
	_, err := c.call(typeCall, procConnectClose, nil, nil, false)
	return err
}

func (c *Client) Version() (uint64, error) {
	payload, err := c.call(typeCall, procConnectGetVersion, nil, nil, false)
	if err != nil {
		return 0, err
	}
	d := buf{b: payload}
	return d.u64d()
}

func (c *Client) NodeInfo() (NodeInfo, error) {
	payload, err := c.call(typeCall, procNodeGetInfo, nil, nil, false)
	if err != nil {
		return NodeInfo{}, err
	}
	d := buf{b: payload}
	model, err := d.fixed(32)
	if err != nil {
		return NodeInfo{}, err
	}
	info := NodeInfo{}
	copy(info.Model[:], model)
	if info.Memory, err = d.u64d(); err != nil {
		return NodeInfo{}, err
	}
	if info.CPUs, err = d.i32d(); err != nil {
		return NodeInfo{}, err
	}
	if info.MHz, err = d.i32d(); err != nil {
		return NodeInfo{}, err
	}
	if info.Nodes, err = d.i32d(); err != nil {
		return NodeInfo{}, err
	}
	if info.Sockets, err = d.i32d(); err != nil {
		return NodeInfo{}, err
	}
	if info.Cores, err = d.i32d(); err != nil {
		return NodeInfo{}, err
	}
	info.Threads, err = d.i32d()
	return info, err
}

func (c *Client) ListDomains(flags uint32) ([]Domain, error) {
	var args buf
	args.i32(1)
	args.u32(flags)
	payload, err := c.call(typeCall, procConnectListAllDomains, args.b, nil, false)
	if err != nil {
		return nil, err
	}
	return decodeDomains(payload)
}

func (c *Client) LookupDomain(name string) (Domain, error) {
	var args buf
	args.str(name)
	payload, err := c.call(typeCall, procDomainLookupByName, args.b, nil, false)
	if err != nil {
		return Domain{}, err
	}
	d := buf{b: payload}
	return d.domaind()
}

func (c *Client) DefineXML(xml string) (Domain, error) {
	var args buf
	args.str(xml)
	args.u32(0)
	payload, err := c.call(typeCall, procDomainDefineXMLFlags, args.b, nil, false)
	if err != nil {
		return Domain{}, err
	}
	d := buf{b: payload}
	return d.domaind()
}

func (c *Client) Create(dom Domain, flags uint32) (Domain, error) {
	var args buf
	args.domain(dom)
	args.u32(flags)
	payload, err := c.call(typeCall, procDomainCreateWithFlags, args.b, nil, false)
	if err != nil {
		return Domain{}, err
	}
	d := buf{b: payload}
	return d.domaind()
}

func (c *Client) State(dom Domain) (state int32, reason int32, err error) {
	var args buf
	args.domain(dom)
	args.u32(0)
	payload, err := c.call(typeCall, procDomainGetState, args.b, nil, false)
	if err != nil {
		return 0, 0, err
	}
	d := buf{b: payload}
	state, err = d.i32d()
	if err != nil {
		return 0, 0, err
	}
	reason, err = d.i32d()
	return state, reason, err
}

func (c *Client) XML(dom Domain, flags uint32) (string, error) {
	var args buf
	args.domain(dom)
	args.u32(flags)
	payload, err := c.call(typeCall, procDomainGetXMLDesc, args.b, nil, false)
	if err != nil {
		return "", err
	}
	d := buf{b: payload}
	return d.strd()
}

func (c *Client) domainFlags(proc uint32, dom Domain, flags uint32) error {
	var args buf
	args.domain(dom)
	args.u32(flags)
	_, err := c.call(typeCall, proc, args.b, nil, false)
	return err
}

func (c *Client) Suspend(dom Domain) error { return c.domainFlags(procDomainSuspend, dom, 0) }
func (c *Client) Resume(dom Domain) error  { return c.domainFlags(procDomainResume, dom, 0) }
func (c *Client) Shutdown(dom Domain, flags uint32) error {
	return c.domainFlags(procDomainShutdownFlags, dom, flags)
}
func (c *Client) Destroy(dom Domain, flags uint32) error {
	return c.domainFlags(procDomainDestroyFlags, dom, flags)
}
func (c *Client) Undefine(dom Domain, flags uint32) error {
	return c.domainFlags(procDomainUndefineFlags, dom, flags)
}
func (c *Client) Reboot(dom Domain, flags uint32) error {
	return c.domainFlags(procDomainReboot, dom, flags)
}
func (c *Client) Reset(dom Domain, flags uint32) error {
	return c.domainFlags(procDomainReset, dom, flags)
}
func (c *Client) AbortJob(dom Domain) error { return c.domainFlags(procDomainAbortJob, dom, 0) }

func (c *Client) deviceXML(proc uint32, dom Domain, xml string, flags uint32) error {
	var args buf
	args.domain(dom)
	args.str(xml)
	args.u32(flags)
	_, err := c.call(typeCall, proc, args.b, nil, false)
	return err
}

func (c *Client) AttachDevice(dom Domain, xml string, flags uint32) error {
	return c.deviceXML(procDomainAttachDeviceFlags, dom, xml, flags)
}
func (c *Client) UpdateDevice(dom Domain, xml string, flags uint32) error {
	return c.deviceXML(procDomainUpdateDeviceFlags, dom, xml, flags)
}
func (c *Client) DetachDevice(dom Domain, xml string, flags uint32) error {
	return c.deviceXML(procDomainDetachDeviceFlags, dom, xml, flags)
}

func (c *Client) BlockResize(dom Domain, disk string, size uint64, flags uint32) error {
	var args buf
	args.domain(dom)
	args.str(disk)
	args.u64(size)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainBlockResize, args.b, nil, false)
	return err
}

func (c *Client) SetVcpus(dom Domain, count, flags uint32) error {
	var args buf
	args.domain(dom)
	args.u32(count)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainSetVcpusFlags, args.b, nil, false)
	return err
}

func (c *Client) PinVcpu(dom Domain, vcpu uint32, cpuMap []byte, flags uint32) error {
	var args buf
	args.domain(dom)
	args.u32(vcpu)
	args.bytes(cpuMap)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainPinVcpuFlags, args.b, nil, false)
	return err
}

func (c *Client) PinEmulator(dom Domain, cpuMap []byte, flags uint32) error {
	var args buf
	args.domain(dom)
	args.bytes(cpuMap)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainPinEmulator, args.b, nil, false)
	return err
}

func (c *Client) VcpuPinInfo(dom Domain, ncpus, maplen int32, flags uint32) ([]byte, int32, error) {
	var args buf
	args.domain(dom)
	args.i32(ncpus)
	args.i32(maplen)
	args.u32(flags)
	payload, err := c.call(typeCall, procDomainGetVcpuPinInfo, args.b, nil, false)
	if err != nil {
		return nil, 0, err
	}
	d := buf{b: payload}
	maps, err := d.bytesd()
	if err != nil {
		return nil, 0, err
	}
	num, err := d.i32d()
	return maps, num, err
}

func (c *Client) BlockInfo(dom Domain, path string, flags uint32) (BlockInfo, error) {
	var args buf
	args.domain(dom)
	args.str(path)
	args.u32(flags)
	payload, err := c.call(typeCall, procDomainGetBlockInfo, args.b, nil, false)
	if err != nil {
		return BlockInfo{}, err
	}
	d := buf{b: payload}
	info := BlockInfo{}
	if info.Allocation, err = d.u64d(); err != nil {
		return BlockInfo{}, err
	}
	if info.Capacity, err = d.u64d(); err != nil {
		return BlockInfo{}, err
	}
	info.Physical, err = d.u64d()
	return info, err
}

func (c *Client) GetGuestInfo(dom Domain, types, flags uint32) ([]Param, error) {
	var args buf
	args.domain(dom)
	args.u32(types)
	args.u32(flags)
	return c.paramReturn(procDomainGetGuestInfo, args.b)
}

func (c *Client) GetAllDomainStats(stats, flags uint32) ([]DomainStats, error) {
	var args buf
	args.u32(0)
	args.u32(stats)
	args.u32(flags)
	payload, err := c.call(typeCall, procConnectGetAllDomainStats, args.b, nil, false)
	if err != nil {
		return nil, err
	}
	d := buf{b: payload}
	n, err := d.u32d()
	if err != nil {
		return nil, err
	}
	out := make([]DomainStats, 0, n)
	for range n {
		dom, err := d.domaind()
		if err != nil {
			return nil, err
		}
		params, err := d.paramsd()
		if err != nil {
			return nil, err
		}
		out = append(out, DomainStats{Domain: dom, Params: params})
	}
	return out, nil
}

func (c *Client) GetJobInfo(dom Domain) (JobInfo, error) {
	var args buf
	args.domain(dom)
	payload, err := c.call(typeCall, procDomainGetJobInfo, args.b, nil, false)
	if err != nil {
		return JobInfo{}, err
	}
	d := buf{b: payload}
	info := JobInfo{}
	if info.Type, err = d.i32d(); err != nil {
		return JobInfo{}, err
	}
	fields := []*uint64{
		&info.TimeElapsed, &info.TimeRemaining, &info.DataTotal, &info.DataProcessed, &info.DataRemaining,
		&info.MemTotal, &info.MemProcessed, &info.MemRemaining, &info.FileTotal, &info.FileProcessed, &info.FileRemaining,
	}
	for _, field := range fields {
		if *field, err = d.u64d(); err != nil {
			return JobInfo{}, err
		}
	}
	return info, nil
}

func (c *Client) GetJobStats(dom Domain, flags uint32) (int32, []Param, error) {
	var args buf
	args.domain(dom)
	args.u32(flags)
	payload, err := c.call(typeCall, procDomainGetJobStats, args.b, nil, false)
	if err != nil {
		return 0, nil, err
	}
	d := buf{b: payload}
	typ, err := d.i32d()
	if err != nil {
		return 0, nil, err
	}
	params, err := d.paramsd()
	return typ, params, err
}

func (c *Client) Migrate(dom Domain, uri string, params []Param, flags uint32) error {
	var args buf
	args.domain(dom)
	args.optStr(&uri)
	if err := args.params(params); err != nil {
		return err
	}
	args.bytes(nil)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainMigratePerform3Params, args.b, nil, false)
	return err
}

func (c *Client) MigrateStartPostCopy(dom Domain, flags uint32) error {
	return c.domainFlags(procDomainMigrateStartPostCopy, dom, flags)
}

func (c *Client) SetMaxDowntime(dom Domain, downtime uint64, flags uint32) error {
	var args buf
	args.domain(dom)
	args.u64(downtime)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainMigrateSetMaxDowntime, args.b, nil, false)
	return err
}

func (c *Client) StartDirtyRate(dom Domain, seconds int32, flags uint32) error {
	var args buf
	args.domain(dom)
	args.i32(seconds)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainStartDirtyRateCalc, args.b, nil, false)
	return err
}

func (c *Client) DiskErrors(dom Domain, maxErrors uint32, flags uint32) ([]DiskError, error) {
	var args buf
	args.domain(dom)
	args.u32(maxErrors)
	args.u32(flags)
	payload, err := c.call(typeCall, procDomainGetDiskErrors, args.b, nil, false)
	if err != nil {
		return nil, err
	}
	d := buf{b: payload}
	n, err := d.u32d()
	if err != nil {
		return nil, err
	}
	out := make([]DiskError, 0, n)
	for range n {
		disk, err := d.strd()
		if err != nil {
			return nil, err
		}
		code, err := d.i32d()
		if err != nil {
			return nil, err
		}
		out = append(out, DiskError{Disk: disk, Error: code})
	}
	return out, nil
}

func (c *Client) Screenshot(dom Domain, screen, flags uint32) (mime string, image []byte, err error) {
	var args buf
	args.domain(dom)
	args.u32(screen)
	args.u32(flags)
	serial, ch, err := c.begin(Program, typeCall, procDomainScreenshot, args.b, nil)
	if err != nil {
		return "", nil, err
	}
	defer c.end(serial)

	// virtqemud sends the MIME type in the procedure reply when that reply is
	// OK, and the image as later packets. Those later packets are type Reply,
	// not Stream. A CONTINUE reply is itself image data. An empty payload or
	// status OK ends the stream.
	first, err := readReply(ch)
	if err != nil {
		return "", nil, err
	}
	if first.status == statusContinue {
		image = append(image, first.payload...)
	} else if len(first.payload) > 0 {
		mime, err = optionalString(first.payload)
		if err != nil {
			return "", nil, err
		}
	}
	for {
		pkt, err := readReply(ch)
		if err != nil {
			return "", nil, err
		}
		if pkt.status == statusOK || len(pkt.payload) == 0 {
			if mime == "" && len(pkt.payload) > 0 {
				if parsed, perr := optionalString(pkt.payload); perr == nil {
					mime = parsed
				}
			}
			return mime, image, nil
		}
		image = append(image, pkt.payload...)
	}
}

func readReply(ch <-chan packet) (packet, error) {
	pkt, ok := <-ch
	if !ok {
		return packet{}, io.ErrClosedPipe
	}
	if pkt.status == statusError {
		return packet{}, decodeError(pkt.payload)
	}
	return pkt, nil
}

func optionalString(payload []byte) (string, error) {
	value, _, err := (&buf{b: payload}).optStrd()
	return value, err
}

func (c *Client) FDAssociate(dom Domain, name string, flags uint32, files []*os.File) error {
	var args buf
	args.domain(dom)
	args.str(name)
	args.u32(flags)
	_, err := c.call(typeCallWithFD, procDomainFdAssociate, args.b, files, false)
	return err
}

func (c *Client) RegisterEvent(eventID int32, dom *Domain) (int32, error) {
	var args buf
	args.i32(eventID)
	args.optDomain(dom)
	payload, err := c.call(typeCall, procConnectDomainEventCallbackRegister, args.b, nil, false)
	if err != nil {
		return 0, err
	}
	d := buf{b: payload}
	return d.i32d()
}

func (c *Client) SEVInfo() ([]Param, error) {
	var args buf
	args.i32(16)
	args.u32(0)
	return c.paramReturn(procNodeGetSevInfo, args.b)
}

func (c *Client) LaunchSecurityInfo(dom Domain, flags uint32) ([]Param, error) {
	var args buf
	args.domain(dom)
	args.u32(flags)
	return c.paramReturn(procDomainGetLaunchSecurityInfo, args.b)
}

func (c *Client) SetLaunchSecurity(dom Domain, params []Param, flags uint32) error {
	var args buf
	args.domain(dom)
	if err := args.params(params); err != nil {
		return err
	}
	args.u32(flags)
	_, err := c.call(typeCall, procDomainSetLaunchSecurityState, args.b, nil, false)
	return err
}

func (c *Client) SnapshotXML(dom Domain, xml string, flags uint32) error {
	return c.xmlWithDomain(procDomainSnapshotCreateXML, dom, xml, flags)
}

func (c *Client) CheckpointXML(dom Domain, xml string, flags uint32) error {
	return c.xmlWithDomain(procDomainCheckpointCreateXML, dom, xml, flags)
}

func (c *Client) xmlWithDomain(proc uint32, dom Domain, xml string, flags uint32) error {
	var args buf
	args.domain(dom)
	args.str(xml)
	args.u32(flags)
	_, err := c.call(typeCall, proc, args.b, nil, false)
	return err
}

func (c *Client) paramReturn(proc uint32, args []byte) ([]Param, error) {
	payload, err := c.call(typeCall, proc, args, nil, false)
	if err != nil {
		return nil, err
	}
	d := buf{b: payload}
	return d.paramsd()
}

const (
	qemuProgram            uint32 = 0x20008087
	procQEMUDomainAgentCmd uint32 = 3
)

func (c *Client) GetDomainInfo(dom Domain) (DomainInfo, error) {
	var args buf
	args.domain(dom)
	payload, err := c.call(typeCall, procDomainGetInfo, args.b, nil, false)
	if err != nil {
		return DomainInfo{}, err
	}
	d := buf{b: payload}
	info := DomainInfo{}
	state, err := d.u32d()
	if err != nil {
		return DomainInfo{}, err
	}
	info.State = uint8(state)
	if info.MaxMem, err = d.u64d(); err != nil {
		return DomainInfo{}, err
	}
	if info.Memory, err = d.u64d(); err != nil {
		return DomainInfo{}, err
	}
	nr, err := d.u32d()
	if err != nil {
		return DomainInfo{}, err
	}
	info.NrVirtCPU = uint16(nr)
	info.CPUTime, err = d.u64d()
	return info, err
}

func (c *Client) AgentCommand(dom Domain, command string, timeout int32, flags uint32) (string, error) {
	var args buf
	args.domain(dom)
	args.str(command)
	args.i32(timeout)
	args.u32(flags)
	payload, err := c.callOn(qemuProgram, typeCall, procQEMUDomainAgentCmd, args.b, nil, false)
	if err != nil {
		return "", err
	}
	d := buf{b: payload}
	result, _, err := d.optStrd()
	return result, err
}

func (c *Client) MemoryStats(dom Domain, maxStats uint32, flags uint32) ([]MemoryStat, error) {
	var args buf
	args.domain(dom)
	args.u32(maxStats)
	args.u32(flags)
	payload, err := c.call(typeCall, procDomainMemoryStats, args.b, nil, false)
	if err != nil {
		return nil, err
	}
	d := buf{b: payload}
	n, err := d.u32d()
	if err != nil {
		return nil, err
	}
	out := make([]MemoryStat, 0, n)
	for range n {
		tag, err := d.i32d()
		if err != nil {
			return nil, err
		}
		val, err := d.u64d()
		if err != nil {
			return nil, err
		}
		out = append(out, MemoryStat{Tag: tag, Value: val})
	}
	return out, nil
}

func (c *Client) stringsCall(proc uint32, dom Domain, values []string, flags uint32) (int32, error) {
	var args buf
	args.domain(dom)
	args.u32(uint32(len(values)))
	for _, value := range values {
		args.str(value)
	}
	args.u32(flags)
	payload, err := c.call(typeCall, proc, args.b, nil, false)
	if err != nil {
		return 0, err
	}
	d := buf{b: payload}
	return d.i32d()
}

func (c *Client) Freeze(dom Domain, mounts []string, flags uint32) (int32, error) {
	return c.stringsCall(procDomainFsfreeze, dom, mounts, flags)
}

func (c *Client) Thaw(dom Domain, mounts []string, flags uint32) (int32, error) {
	return c.stringsCall(procDomainFsthaw, dom, mounts, flags)
}

func (c *Client) CoreDump(dom Domain, to string, format, flags uint32) error {
	var args buf
	args.domain(dom)
	args.str(to)
	args.u32(format)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainCoreDumpWithFormat, args.b, nil, false)
	return err
}

func (c *Client) BackupBegin(dom Domain, backupXML, checkpointXML string, flags uint32) error {
	var args buf
	args.domain(dom)
	args.str(backupXML)
	if checkpointXML == "" {
		args.optStr(nil)
	} else {
		args.optStr(&checkpointXML)
	}
	args.u32(flags)
	_, err := c.call(typeCall, procDomainBackupBegin, args.b, nil, false)
	return err
}

func (c *Client) BlockCommit(dom Domain, disk, base, top string, bandwidth uint64, flags uint32) error {
	var args buf
	args.domain(dom)
	args.str(disk)
	args.optStr(emptyAsNil(base))
	args.optStr(emptyAsNil(top))
	args.u64(bandwidth)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainBlockCommit, args.b, nil, false)
	return err
}

func (c *Client) BlockJobAbort(dom Domain, path string, flags uint32) error {
	var args buf
	args.domain(dom)
	args.str(path)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainBlockJobAbort, args.b, nil, false)
	return err
}

func (c *Client) BlockJobInfo(dom Domain, path string, flags uint32) (BlockJobInfo, error) {
	var args buf
	args.domain(dom)
	args.str(path)
	args.u32(flags)
	payload, err := c.call(typeCall, procDomainGetBlockJobInfo, args.b, nil, false)
	if err != nil {
		return BlockJobInfo{}, err
	}
	d := buf{b: payload}
	info := BlockJobInfo{}
	found, err := d.i32d()
	if err != nil {
		return BlockJobInfo{}, err
	}
	info.Found = found != 0
	if info.Type, err = d.i32d(); err != nil {
		return BlockJobInfo{}, err
	}
	if info.Bandwidth, err = d.u64d(); err != nil {
		return BlockJobInfo{}, err
	}
	if info.Current, err = d.u64d(); err != nil {
		return BlockJobInfo{}, err
	}
	info.End, err = d.u64d()
	return info, err
}

func (c *Client) SetTime(dom Domain, seconds int64, nseconds, flags uint32) error {
	var args buf
	args.domain(dom)
	args.i64(seconds)
	args.u32(nseconds)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainSetTime, args.b, nil, false)
	return err
}

func (c *Client) SetUserPassword(dom Domain, user, password string, flags uint32) error {
	var args buf
	args.domain(dom)
	args.optStr(&user)
	args.optStr(&password)
	args.u32(flags)
	_, err := c.call(typeCall, procDomainSetUserPassword, args.b, nil, false)
	return err
}

func (c *Client) SetAuthorizedSSHKeys(dom Domain, user string, keys []string, flags uint32) error {
	var args buf
	args.domain(dom)
	args.str(user)
	args.u32(uint32(len(keys)))
	for _, key := range keys {
		args.str(key)
	}
	args.u32(flags)
	_, err := c.call(typeCall, procDomainAuthorizedSSHKeysSet, args.b, nil, false)
	return err
}

func emptyAsNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func decodeDomains(payload []byte) ([]Domain, error) {
	d := buf{b: payload}
	n, err := d.u32d()
	if err != nil {
		return nil, err
	}
	out := make([]Domain, 0, n)
	for range n {
		dom, err := d.domaind()
		if err != nil {
			return nil, err
		}
		out = append(out, dom)
	}
	return out, nil
}
