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
	"fmt"
	"strconv"
	"strings"
	"time"

	libvirt "github.com/vladikr/go-libvirt"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli/lv"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/stats"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/statsconv"
)

func (c *Connection) GetAllDomainStats(statsTypes lv.DomainStatsTypes, flags lv.ConnectGetAllDomainStatsFlags) ([]lv.DomainStats, error) {
	records, err := c.domainStatRecords(statsTypes, flags)
	if err != nil {
		return nil, err
	}
	out := make([]lv.DomainStats, len(records))
	for i, record := range records {
		// The cgo *Domain handle is not available on this client. Callers that
		// need the name, memory stats, or CPU pin map use GetDomainStats.
		out[i] = *domainStatsFromParams(record.Params)
	}
	return out, nil
}

func (c *Connection) GetDomainStats(statsTypes lv.DomainStatsTypes, migrateJobInfo *stats.DomainJobInfo, flags lv.ConnectGetAllDomainStatsFlags) ([]*stats.DomainStats, error) {
	records, err := c.domainStatRecords(statsTypes, flags)
	if err != nil {
		return nil, err
	}
	hostCPUs := 0
	if len(records) > 0 {
		hostCPUs, err = c.hostCPUCount()
		if err != nil {
			return nil, err
		}
	}

	list := make([]*stats.DomainStats, 0, len(records))
	for _, record := range records {
		dom := &Domain{conn: c, dom: record.Domain}
		parsed := domainStatsFromParams(record.Params)
		memStats, err := dom.MemoryStats(uint32(lv.DOMAIN_MEMORY_STAT_NR), 0)
		if err != nil {
			return list, err
		}
		stat := &stats.DomainStats{}
		if err := statsconv.Convert_libvirt_DomainStats_to_stats_DomainStats(dom, parsed, memStats, migrateJobInfo, parsed.DirtyRate, stat); err != nil {
			return list, err
		}
		cpuMap, err := c.vcpuPinMap(record.Domain, hostCPUs)
		if err != nil {
			return list, err
		}
		stat.CPUMap = cpuMap
		stat.CPUMapSet = true
		list = append(list, stat)
	}
	return list, nil
}

func (c *Connection) GetDomainDirtyRate(calculationDuration time.Duration, flags lv.DomainDirtyRateCalcFlags) ([]*stats.DomainStatsDirtyRate, error) {
	statsFlags := lv.CONNECT_GET_ALL_DOMAINS_STATS_RUNNING | lv.CONNECT_GET_ALL_DOMAINS_STATS_PAUSED
	records, err := c.domainStatRecords(lv.DOMAIN_STATS_DIRTYRATE, statsFlags)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("failed to get dirty rate stats: no domains to measure")
	}

	seconds := int32(calculationDuration.Seconds())
	if seconds < 1 {
		seconds = 1
	}
	for _, record := range records {
		if err := c.rpc().StartDirtyRate(record.Domain, seconds, uint32(flags)); err != nil {
			log.Log.Reason(err).Warning("Can't start dirty rate calc")
		}
	}

	// The calculation runs inside QEMU. Refetch the snapshot after it has had
	// time to finish, then poll briefly for DOMAIN_DIRTYRATE_MEASURED.
	time.Sleep(calculationDuration)
	deadline := time.Now().Add(time.Second)
	var lastErr error
	for {
		records, err = c.domainStatRecords(lv.DOMAIN_STATS_DIRTYRATE, statsFlags)
		if err != nil {
			return nil, err
		}
		rates, err := measuredDirtyRates(records)
		if err == nil {
			return rates, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	return nil, fmt.Errorf("failed to get dirty rate stats: %w", lastErr)
}

func (c *Connection) domainStatRecords(
	statsTypes lv.DomainStatsTypes,
	flags lv.ConnectGetAllDomainStatsFlags,
) ([]libvirt.DomainStats, error) {
	records, err := c.rpc().GetAllDomainStats(uint32(statsTypes), uint32(flags))
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return records, nil
}

func (c *Connection) hostCPUCount() (int, error) {
	info, err := c.rpc().NodeInfo()
	if err != nil {
		return 0, asLibvirtError(err)
	}
	count := int(info.Nodes) * int(info.Sockets) * int(info.Cores) * int(info.Threads)
	if count <= 0 {
		count = 1
	}
	return count, nil
}

func (c *Connection) vcpuPinMap(dom libvirt.Domain, hostCPUs int) ([][]bool, error) {
	info, err := c.rpc().GetDomainInfo(dom)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	nvcpus := int(info.NrVirtCPU)
	if nvcpus == 0 || hostCPUs == 0 {
		return [][]bool{}, nil
	}
	maplen := int32((hostCPUs + 7) / 8)
	raw, _, err := c.rpc().VcpuPinInfo(dom, int32(nvcpus), maplen, uint32(lv.DOMAIN_AFFECT_CURRENT))
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return cpuMapFromBytes(raw, nvcpus, hostCPUs, int(maplen)), nil
}

func cpuMapFromBytes(raw []byte, nvcpus, hostCPUs, maplen int) [][]bool {
	maps := make([][]bool, nvcpus)
	for i := 0; i < nvcpus; i++ {
		maps[i] = make([]bool, hostCPUs)
		for j := 0; j < hostCPUs; j++ {
			offset := i*maplen + j/8
			if offset < 0 || offset >= len(raw) {
				continue
			}
			if raw[offset]&(1<<uint(j%8)) != 0 {
				maps[i][j] = true
			}
		}
	}
	return maps
}

func measuredDirtyRates(records []libvirt.DomainStats) ([]*stats.DomainStatsDirtyRate, error) {
	rates := make([]*stats.DomainStatsDirtyRate, 0, len(records))
	for _, record := range records {
		info := domainStatsFromParams(record.Params).DirtyRate
		if info == nil {
			log.Log.Warning("Dirty rate info is nil")
			continue
		}
		if !info.CalcStatusSet {
			return nil, fmt.Errorf("dirty rate stats calculation status is not set")
		}
		if info.CalcStatus != int(lv.DOMAIN_DIRTYRATE_MEASURED) {
			return nil, fmt.Errorf("dirty calc status is %d", info.CalcStatus)
		}
		rates = append(rates, statsconv.Convert_libvirt_DomainStatsDirtyRate_To_stats_DomainStatsDirtyRate(info))
	}
	if len(rates) == 0 {
		return nil, fmt.Errorf("dirty rate info is nil")
	}
	return rates, nil
}

func domainStatsFromParams(params []libvirt.Param) *lv.DomainStats {
	stats := &lv.DomainStats{}
	vcpuCount := indexedCount(params, "vcpu.current")
	netCount := indexedCount(params, "net.count")
	blockCount := indexedCount(params, "block.count")
	if vcpuCount > 0 {
		stats.Vcpu = make([]lv.DomainStatsVcpu, vcpuCount)
	}
	if netCount > 0 {
		stats.Net = make([]lv.DomainStatsNet, netCount)
	}
	if blockCount > 0 {
		stats.Block = make([]lv.DomainStatsBlock, blockCount)
	}
	for _, param := range params {
		applyDomainStat(stats, param)
	}
	return stats
}

func indexedCount(params []libvirt.Param, field string) int {
	for _, param := range params {
		if param.Field == field {
			if value, ok := intParam(param.Value); ok && value > 0 {
				return value
			}
		}
	}
	return 0
}

func applyDomainStat(stats *lv.DomainStats, param libvirt.Param) {
	switch param.Field {
	case "cpu.time":
		setU64(&stats.Cpu, func(cpu *lv.DomainStatsCPU) { cpu.Time, cpu.TimeSet = mustU64(param.Value) })
	case "cpu.user":
		setU64(&stats.Cpu, func(cpu *lv.DomainStatsCPU) { cpu.User, cpu.UserSet = mustU64(param.Value) })
	case "cpu.system":
		setU64(&stats.Cpu, func(cpu *lv.DomainStatsCPU) { cpu.System, cpu.SystemSet = mustU64(param.Value) })
	case "balloon.current":
		setBalloon(stats, func(balloon *lv.DomainStatsBalloon) { balloon.Current, balloon.CurrentSet = mustU64(param.Value) })
	default:
		if applyIndexedStat(stats, param) {
			return
		}
		applyDirtyRate(stats, param)
	}
}

func applyIndexedStat(stats *lv.DomainStats, param libvirt.Param) bool {
	if n, ok := indexOf(param.Field, "vcpu.", ".state"); ok {
		stats.Vcpu = grow(stats.Vcpu, n)
		if value, ok := intParam(param.Value); ok {
			stats.Vcpu[n].State = lv.VcpuState(value)
			stats.Vcpu[n].StateSet = true
		}
		return true
	}
	if n, ok := indexOf(param.Field, "vcpu.", ".time"); ok {
		stats.Vcpu = grow(stats.Vcpu, n)
		stats.Vcpu[n].Time, stats.Vcpu[n].TimeSet = mustU64(param.Value)
		return true
	}
	if n, ok := indexOf(param.Field, "vcpu.", ".wait"); ok {
		stats.Vcpu = grow(stats.Vcpu, n)
		stats.Vcpu[n].Wait, stats.Vcpu[n].WaitSet = mustU64(param.Value)
		return true
	}
	if n, ok := indexOf(param.Field, "vcpu.", ".delay"); ok {
		stats.Vcpu = grow(stats.Vcpu, n)
		stats.Vcpu[n].Delay, stats.Vcpu[n].DelaySet = mustU64(param.Value)
		return true
	}
	if n, ok := indexOf(param.Field, "net.", ".name"); ok {
		stats.Net = grow(stats.Net, n)
		stats.Net[n].Name, stats.Net[n].NameSet = stringParam(param.Value)
		return true
	}
	if assignNet(stats, param) || assignBlock(stats, param) {
		return true
	}
	return false
}

func assignNet(stats *lv.DomainStats, param libvirt.Param) bool {
	fields := []struct {
		suffix string
		set    func(*lv.DomainStatsNet, uint64)
	}{
		{".rx.bytes", func(n *lv.DomainStatsNet, v uint64) { n.RxBytes, n.RxBytesSet = v, true }},
		{".rx.pkts", func(n *lv.DomainStatsNet, v uint64) { n.RxPkts, n.RxPktsSet = v, true }},
		{".rx.errs", func(n *lv.DomainStatsNet, v uint64) { n.RxErrs, n.RxErrsSet = v, true }},
		{".rx.drop", func(n *lv.DomainStatsNet, v uint64) { n.RxDrop, n.RxDropSet = v, true }},
		{".tx.bytes", func(n *lv.DomainStatsNet, v uint64) { n.TxBytes, n.TxBytesSet = v, true }},
		{".tx.pkts", func(n *lv.DomainStatsNet, v uint64) { n.TxPkts, n.TxPktsSet = v, true }},
		{".tx.errs", func(n *lv.DomainStatsNet, v uint64) { n.TxErrs, n.TxErrsSet = v, true }},
		{".tx.drop", func(n *lv.DomainStatsNet, v uint64) { n.TxDrop, n.TxDropSet = v, true }},
	}
	for _, field := range fields {
		n, ok := indexOf(param.Field, "net.", field.suffix)
		if !ok {
			continue
		}
		value, ok := uintParam(param.Value)
		if !ok {
			return true
		}
		stats.Net = grow(stats.Net, n)
		field.set(&stats.Net[n], value)
		return true
	}
	return false
}

func assignBlock(stats *lv.DomainStats, param libvirt.Param) bool {
	if n, ok := indexOf(param.Field, "block.", ".name"); ok {
		stats.Block = grow(stats.Block, n)
		stats.Block[n].Name, stats.Block[n].NameSet = stringParam(param.Value)
		return true
	}
	if n, ok := indexOf(param.Field, "block.", ".path"); ok {
		stats.Block = grow(stats.Block, n)
		stats.Block[n].Path, stats.Block[n].PathSet = stringParam(param.Value)
		return true
	}
	if n, ok := indexOf(param.Field, "block.", ".backingIndex"); ok {
		stats.Block = grow(stats.Block, n)
		if value, ok := intParam(param.Value); ok && value >= 0 {
			stats.Block[n].BackingIndex = uint(value)
			stats.Block[n].BackingIndexSet = true
		}
		return true
	}
	u64Fields := []struct {
		suffix string
		set    func(*lv.DomainStatsBlock, uint64)
	}{
		{".rd.reqs", func(b *lv.DomainStatsBlock, v uint64) { b.RdReqs, b.RdReqsSet = v, true }},
		{".rd.bytes", func(b *lv.DomainStatsBlock, v uint64) { b.RdBytes, b.RdBytesSet = v, true }},
		{".rd.times", func(b *lv.DomainStatsBlock, v uint64) { b.RdTimes, b.RdTimesSet = v, true }},
		{".wr.reqs", func(b *lv.DomainStatsBlock, v uint64) { b.WrReqs, b.WrReqsSet = v, true }},
		{".wr.bytes", func(b *lv.DomainStatsBlock, v uint64) { b.WrBytes, b.WrBytesSet = v, true }},
		{".wr.times", func(b *lv.DomainStatsBlock, v uint64) { b.WrTimes, b.WrTimesSet = v, true }},
		{".fl.reqs", func(b *lv.DomainStatsBlock, v uint64) { b.FlReqs, b.FlReqsSet = v, true }},
		{".fl.times", func(b *lv.DomainStatsBlock, v uint64) { b.FlTimes, b.FlTimesSet = v, true }},
		{".errors", func(b *lv.DomainStatsBlock, v uint64) { b.Errors, b.ErrorsSet = v, true }},
		{".allocation", func(b *lv.DomainStatsBlock, v uint64) { b.Allocation, b.AllocationSet = v, true }},
		{".capacity", func(b *lv.DomainStatsBlock, v uint64) { b.Capacity, b.CapacitySet = v, true }},
		{".physical", func(b *lv.DomainStatsBlock, v uint64) { b.Physical, b.PhysicalSet = v, true }},
	}
	for _, field := range u64Fields {
		n, ok := indexOf(param.Field, "block.", field.suffix)
		if !ok {
			continue
		}
		value, ok := uintParam(param.Value)
		if !ok {
			return true
		}
		stats.Block = grow(stats.Block, n)
		field.set(&stats.Block[n], value)
		return true
	}
	return false
}

func applyDirtyRate(stats *lv.DomainStats, param libvirt.Param) {
	ensureDirty := func() *lv.DomainStatsDirtyRate {
		if stats.DirtyRate == nil {
			stats.DirtyRate = &lv.DomainStatsDirtyRate{}
		}
		return stats.DirtyRate
	}
	switch param.Field {
	case "dirtyrate.calc_status":
		if value, ok := intParam(param.Value); ok {
			rate := ensureDirty()
			rate.CalcStatus, rate.CalcStatusSet = value, true
		}
	case "dirtyrate.calc_start_time":
		if value, ok := intParam(param.Value); ok {
			rate := ensureDirty()
			rate.CalcStartTime, rate.CalcStartTimeSet = int64(value), true
		}
	case "dirtyrate.calc_period":
		if value, ok := intParam(param.Value); ok {
			rate := ensureDirty()
			rate.CalcPeriod, rate.CalcPeriodSet = value, true
		}
	case "dirtyrate.megabytes_per_second":
		if value, ok := intParam(param.Value); ok {
			rate := ensureDirty()
			rate.MegabytesPerSecond, rate.MegabytesPerSecondSet = int64(value), true
		}
	}
}

func setU64(cpu **lv.DomainStatsCPU, set func(*lv.DomainStatsCPU)) {
	if *cpu == nil {
		*cpu = &lv.DomainStatsCPU{}
	}
	set(*cpu)
}

func setBalloon(stats *lv.DomainStats, set func(*lv.DomainStatsBalloon)) {
	if stats.Balloon == nil {
		stats.Balloon = &lv.DomainStatsBalloon{}
	}
	set(stats.Balloon)
}

func mustU64(value any) (uint64, bool) {
	return uintParam(value)
}

func indexOf(field, prefix, suffix string) (int, bool) {
	if !strings.HasPrefix(field, prefix) || !strings.HasSuffix(field, suffix) {
		return 0, false
	}
	middle := strings.TrimSuffix(strings.TrimPrefix(field, prefix), suffix)
	if middle == "" || strings.Contains(middle, ".") {
		return 0, false
	}
	n, err := strconv.Atoi(middle)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func grow[T any](items []T, index int) []T {
	if index < len(items) {
		return items
	}
	grown := make([]T, index+1)
	copy(grown, items)
	return grown
}
