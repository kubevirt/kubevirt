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
	"encoding/binary"
	"io"
	"net"
	"os"
	"testing"

	libvirt "github.com/vladikr/go-libvirt"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli/lv"
)

func TestDomainStatsFromParams(t *testing.T) {
	parsed := domainStatsFromParams([]libvirt.Param{
		{Field: "cpu.time", Value: uint64(42)},
		{Field: "vcpu.current", Value: uint32(1)},
		{Field: "vcpu.0.state", Value: int32(1)},
		{Field: "vcpu.0.time", Value: uint64(7)},
		{Field: "net.count", Value: uint32(1)},
		{Field: "net.0.name", Value: "eth0"},
		{Field: "net.0.rx.bytes", Value: uint64(99)},
		{Field: "block.count", Value: uint32(1)},
		{Field: "block.0.name", Value: "vda"},
		{Field: "block.0.capacity", Value: uint64(1000)},
		{Field: "balloon.current", Value: uint64(2048)},
		{Field: "dirtyrate.calc_status", Value: int32(int32(lv.DOMAIN_DIRTYRATE_MEASURED))},
		{Field: "dirtyrate.megabytes_per_second", Value: int32(15)},
	})
	if parsed.Cpu == nil || !parsed.Cpu.TimeSet || parsed.Cpu.Time != 42 {
		t.Fatalf("cpu = %+v", parsed.Cpu)
	}
	if len(parsed.Vcpu) != 1 || !parsed.Vcpu[0].TimeSet || parsed.Vcpu[0].Time != 7 || parsed.Vcpu[0].State != 1 {
		t.Fatalf("vcpu = %+v", parsed.Vcpu)
	}
	if len(parsed.Net) != 1 || parsed.Net[0].Name != "eth0" || parsed.Net[0].RxBytes != 99 {
		t.Fatalf("net = %+v", parsed.Net)
	}
	if len(parsed.Block) != 1 || parsed.Block[0].Name != "vda" || parsed.Block[0].Capacity != 1000 {
		t.Fatalf("block = %+v", parsed.Block)
	}
	if parsed.Balloon == nil || parsed.Balloon.Current != 2048 {
		t.Fatalf("balloon = %+v", parsed.Balloon)
	}
	if parsed.DirtyRate == nil || !parsed.DirtyRate.CalcStatusSet || parsed.DirtyRate.MegabytesPerSecond != 15 {
		t.Fatalf("dirty rate = %+v", parsed.DirtyRate)
	}
}

func TestJobInfoFromParamsKeepsIterationAndBandwidth(t *testing.T) {
	info := jobInfoFromParams([]libvirt.Param{
		{Field: "data_remaining", Value: uint64(50)},
		{Field: "time_elapsed", Value: uint64(10)},
		{Field: "memory_iteration", Value: uint64(3)},
		{Field: "memory_bps", Value: uint64(1000)},
		{Field: "memory_dirty_rate", Value: uint64(7)},
		{Field: "auto_converge_throttle", Value: int32(20)},
		{Field: "vfio_data_transferred", Value: uint64(9)},
	})
	if !info.MemIterationSet || info.MemIteration != 3 {
		t.Fatalf("iteration = %t %d", info.MemIterationSet, info.MemIteration)
	}
	if !info.MemBpsSet || info.MemBps != 1000 || !info.DataRemainingSet || !info.TimeElapsedSet {
		t.Fatalf("progress fields = %+v", info)
	}
	if !info.MemDirtyRateSet || info.MemDirtyRate != 7 {
		t.Fatalf("dirty rate = %t %d", info.MemDirtyRateSet, info.MemDirtyRate)
	}
	if !info.AutoConvergeThrottleSet || info.AutoConvergeThrottle != 20 {
		t.Fatalf("throttle = %t %d", info.AutoConvergeThrottleSet, info.AutoConvergeThrottle)
	}
	if !info.VFIODataTransferredSet || info.VFIODataTransferred != 9 {
		t.Fatalf("vfio = %t %d", info.VFIODataTransferredSet, info.VFIODataTransferred)
	}
}

func TestGuestInfoFromParams(t *testing.T) {
	info := guestInfoFromParams([]libvirt.Param{
		{Field: "hostname", Value: "guest"},
		{Field: "os.name", Value: "Fedora"},
		{Field: "if.count", Value: uint32(1)},
		{Field: "if.0.name", Value: "eth0"},
		{Field: "if.0.hwaddr", Value: "52:54:00:00:00:01"},
		{Field: "if.0.addr.count", Value: uint32(1)},
		{Field: "if.0.addr.0.type", Value: "ipv4"},
		{Field: "if.0.addr.0.addr", Value: "10.0.0.2"},
		{Field: "load.1m", Value: float64(0.5)},
	})
	if !info.HostnameSet || info.Hostname != "guest" {
		t.Fatalf("hostname = %+v", info.Hostname)
	}
	if info.OS == nil || info.OS.Name != "Fedora" {
		t.Fatalf("os = %+v", info.OS)
	}
	if len(info.Interfaces) != 1 || info.Interfaces[0].Name != "eth0" || len(info.Interfaces[0].Addrs) != 1 || info.Interfaces[0].Addrs[0].Addr != "10.0.0.2" {
		t.Fatalf("interfaces = %+v", info.Interfaces)
	}
	if info.Load == nil || !info.Load.Load1MSet || info.Load.Load1M != 0.5 {
		t.Fatalf("load = %+v", info.Load)
	}
}

func TestCPUMapFromBytes(t *testing.T) {
	// Two host CPUs, one vcpu, bit 1 set.
	maps := cpuMapFromBytes([]byte{0x2}, 1, 2, 1)
	if len(maps) != 1 || len(maps[0]) != 2 || maps[0][0] || !maps[0][1] {
		t.Fatalf("cpu map = %+v", maps)
	}
}

func TestBlockInfoDiskErrorsSnapshotAndStats(t *testing.T) {
	server := newRPCServer(t)
	defer server.close()
	conn := dialClient(t, server)
	defer conn.Close()
	dom, err := conn.LookupDomainByName("test")
	if err != nil {
		t.Fatal(err)
	}

	info, err := dom.GetBlockInfo("vda", 0)
	if err != nil {
		t.Fatal(err)
	}
	if info.Allocation != 10 || info.Capacity != 20 || info.Physical != 30 {
		t.Fatalf("block info = %+v", info)
	}

	diskErrs, err := dom.GetDiskErrors(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(diskErrs) != 1 || diskErrs[0].Disk != "vda" || diskErrs[0].Error != lv.DOMAIN_DISK_ERROR_NO_SPACE {
		t.Fatalf("disk errors = %+v", diskErrs)
	}

	snap, err := dom.CreateSnapshotXML("<domainsnapshot/>", lv.DOMAIN_SNAPSHOT_CREATE_DISK_ONLY)
	if err != nil || snap != nil {
		t.Fatalf("snapshot = %v err = %v", snap, err)
	}
	chk, err := dom.CreateCheckpointXML("<domaincheckpoint/>", lv.DOMAIN_CHECKPOINT_CREATE_REDEFINE)
	if err != nil || chk != nil {
		t.Fatalf("checkpoint = %v err = %v", chk, err)
	}

	domStats, err := conn.GetDomainStats(lv.DOMAIN_STATS_STATE, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(domStats) != 0 {
		t.Fatalf("stats = %+v", domStats)
	}
	if _, err := conn.GetDomainDirtyRate(0, 0); err == nil {
		t.Fatal("expected dirty rate error with no domains")
	}

	if err := dom.SetLaunchSecurityState(&lv.DomainLaunchSecurityStateParameters{
		SEVSecretSet:       true,
		SEVSecret:          "secret",
		SEVSecretHeaderSet: true,
		SEVSecretHeader:    "header",
	}, 0); err != nil {
		t.Fatal(err)
	}

	stream, err := conn.NewStream(0)
	if err != nil {
		t.Fatal(err)
	}
	mime, err := dom.Screenshot(stream, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if mime != "image/png" {
		t.Fatalf("mime = %q", mime)
	}
	data, err := io.ReadAll(stream)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "PNG" {
		t.Fatalf("screenshot = %q", data)
	}
}

func TestFDAssociateSendsTheDescriptor(t *testing.T) {
	clientConn, serverConn, err := unixPair()
	if err != nil {
		t.Fatal(err)
	}
	defer clientConn.Close()
	defer serverConn.Close()

	got := make(chan receivedFD, 1)
	go serveUnix(serverConn, got)

	client, err := libvirt.New(clientConn, qemuSystemURI)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	conn := &Connection{lv: client, subs: map[int32]func(libvirt.Event){}}
	dom := &Domain{conn: conn, dom: libvirt.Domain{Name: "test", ID: 7}}
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readEnd.Close()
	defer writeEnd.Close()

	if err := dom.FDAssociate("iommu", []os.File{*writeEnd}, 0); err != nil {
		t.Fatal(err)
	}
	packet := <-got
	if packet.proc != 443 || packet.kind != 4 || packet.fds != 1 {
		t.Fatalf("fd packet = %+v", packet)
	}
}

type receivedFD struct {
	proc uint32
	kind uint32
	fds  int
}

func unixPair() (*net.UnixConn, *net.UnixConn, error) {
	fds, err := syscallSocketpair()
	if err != nil {
		return nil, nil, err
	}
	file0 := os.NewFile(uintptr(fds[0]), "fd0")
	file1 := os.NewFile(uintptr(fds[1]), "fd1")
	defer file0.Close()
	defer file1.Close()
	first, err := net.FileConn(file0)
	if err != nil {
		return nil, nil, err
	}
	second, err := net.FileConn(file1)
	if err != nil {
		first.Close()
		return nil, nil, err
	}
	return first.(*net.UnixConn), second.(*net.UnixConn), nil
}

func serveUnix(conn *net.UnixConn, got chan<- receivedFD) {
	defer close(got)
	for {
		buf := make([]byte, 1024)
		oob := make([]byte, 256)
		n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
		if err != nil || n < 28 {
			return
		}
		proc := binary.BigEndian.Uint32(buf[12:16])
		serial := binary.BigEndian.Uint32(buf[20:24])
		if proc == 443 {
			scms, _ := syscallParseRights(oob[:oobn])
			got <- receivedFD{proc: proc, kind: binary.BigEndian.Uint32(buf[16:20]), fds: len(scms)}
		}
		_, _ = conn.Write(responseFor(proc, serial, nil))
	}
}
