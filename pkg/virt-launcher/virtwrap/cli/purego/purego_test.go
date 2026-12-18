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
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/digitalocean/go-libvirt/socket/dialers"
	"libvirt.org/go/libvirt"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/errors"
)

const (
	remoteProgram   = 0x20008086
	procAuthList    = 66
	procOpen        = 1
	procClose       = 2
	procDefine      = 350
	procCreate      = 196
	procGetState    = 212
	procLookup      = 23
	procGetXML      = 14
	procList        = 273
	procDestroy     = 234
	procScreenshot  = 211
	procBlockInfo   = 194
	procSnap        = 185
	procMigrate     = 305
	procStats       = 344
	procCheckpoint  = 411
	procDiskErr     = 263
	procLaunchSet   = 439
	procFDAssociate = 443

	statusOK    = 0
	statusError = 1
	replyType   = 1
)

func TestDefineStartAndState(t *testing.T) {
	server := newRPCServer(t)
	defer server.close()

	conn := dialClient(t, server)
	defer conn.Close()

	dom, err := conn.DomainDefineXML("<domain type='qemu'><name>test</name></domain>")
	if err != nil {
		t.Fatalf("define: %v", err)
	}
	name, err := dom.GetName()
	if err != nil {
		t.Fatal(err)
	}
	if name != "test" {
		t.Fatalf("defined domain name = %q", name)
	}
	uuid, err := dom.GetUUIDString()
	if err != nil {
		t.Fatal(err)
	}
	if uuid != "11111111-1111-1111-1111-111111111111" {
		t.Fatalf("uuid = %q", uuid)
	}
	if err := dom.Free(); err != nil {
		t.Fatal(err)
	}

	if err := dom.CreateWithFlags(libvirt.DOMAIN_NONE); err != nil {
		t.Fatalf("create: %v", err)
	}
	state, reason, err := dom.GetState()
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	if state != libvirt.DOMAIN_RUNNING || reason != 1 {
		t.Fatalf("state = %d reason = %d", state, reason)
	}

	xml, err := dom.GetXMLDesc(0)
	if err != nil {
		t.Fatalf("xml: %v", err)
	}
	if xml != "<domain type='qemu'><name>test</name></domain>" {
		t.Fatalf("xml = %q", xml)
	}

	doms, err := conn.ListAllDomains(libvirt.CONNECT_LIST_DOMAINS_ACTIVE)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(doms) != 1 {
		t.Fatalf("list len = %d", len(doms))
	}
	if err := dom.DestroyFlags(libvirt.DOMAIN_DESTROY_GRACEFUL); err != nil {
		t.Fatalf("destroy: %v", err)
	}
}

func TestLookupMissingDomain(t *testing.T) {
	server := newRPCServer(t)
	defer server.close()
	conn := dialClient(t, server)
	defer conn.Close()

	_, err := conn.LookupDomainByName("missing")
	if !errors.IsNotFound(err) {
		t.Fatalf("lookup error = %v, want ERR_NO_DOMAIN", err)
	}
}

func TestMigrateToURI3(t *testing.T) {
	server := newRPCServer(t)
	defer server.close()
	conn := dialClient(t, server)
	defer conn.Close()

	dom, err := conn.LookupDomainByName("test")
	if err != nil {
		t.Fatal(err)
	}
	params := &libvirt.DomainMigrateParameters{
		URISet:          true,
		URI:             "unix:///tmp/migrate.sock",
		DestNameSet:     true,
		DestName:        "target",
		BandwidthSet:    true,
		Bandwidth:       64,
		MigrateDisksSet: true,
		MigrateDisks:    []string{"disk0", "disk1"},
	}
	if err := dom.MigrateToURI3("qemu+tcp://dest/system", params, libvirt.MIGRATE_LIVE|libvirt.MIGRATE_PEER2PEER); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

func TestSocketAndURI(t *testing.T) {
	socket, uri := socketAndURI("qemu:///system")
	if socket != virtqemudSocket || uri != golibvirt.QEMUSystem {
		t.Fatalf("system uri: socket=%s uri=%s", socket, uri)
	}
	socket, uri = socketAndURI("qemu+unix:///session?socket=/var/run/libvirt/virtqemud-sock")
	if socket != "/var/run/libvirt/virtqemud-sock" || uri != golibvirt.QEMUSession {
		t.Fatalf("session uri: socket=%s uri=%s", socket, uri)
	}
}

func dialClient(t *testing.T, server *rpcServer) *Connection {
	t.Helper()
	lv := golibvirt.NewWithDialer(dialers.NewAlreadyConnected(server.client))
	if err := lv.ConnectToURI(golibvirt.QEMUSystem); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Connection{
		lv:       lv,
		uri:      golibvirt.QEMUSystem,
		stop:     make(chan struct{}),
		ctx:      ctx,
		cancel:   cancel,
		volatile: map[int]context.CancelFunc{},
	}
}

type rpcServer struct {
	client net.Conn
	done   chan struct{}
}

func newRPCServer(t *testing.T) *rpcServer {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	srv := &rpcServer{client: clientConn, done: make(chan struct{})}
	go srv.serve(serverConn)
	return srv
}

func (s *rpcServer) close() {
	s.client.Close()
	<-s.done
}

func (s *rpcServer) serve(conn net.Conn) {
	defer close(s.done)
	defer conn.Close()
	for {
		var lengthBuf [4]byte
		if _, err := io.ReadFull(conn, lengthBuf[:]); err != nil {
			return
		}
		length := binary.BigEndian.Uint32(lengthBuf[:])
		if length < 28 {
			return
		}
		rest := make([]byte, length-4)
		if _, err := io.ReadFull(conn, rest); err != nil {
			return
		}
		packet := append(lengthBuf[:], rest...)
		proc := binary.BigEndian.Uint32(packet[12:16])
		serial := binary.BigEndian.Uint32(packet[20:24])
		if proc == procScreenshot {
			if !writeScreenshot(conn, proc, serial) {
				return
			}
			continue
		}
		if _, err := conn.Write(responseFor(proc, serial, packet[28:])); err != nil {
			return
		}
	}
}

func responseFor(proc, serial uint32, payload []byte) []byte {
	switch proc {
	case procAuthList:
		return packet(proc, serial, statusOK, xdrU32(1, 0))
	case procOpen, procClose, procDestroy:
		return packet(proc, serial, statusOK, nil)
	case procLookup:
		name, _ := readXDRString(payload)
		if name == "missing" {
			return packet(proc, serial, statusError, xdrError(uint32(libvirt.ERR_NO_DOMAIN), "Domain not found"))
		}
		return packet(proc, serial, statusOK, domainRecord("test", 7))
	case procDefine, procCreate:
		return packet(proc, serial, statusOK, domainRecord("test", 7))
	case procGetState:
		return packet(proc, serial, statusOK, xdrU32(uint32(libvirt.DOMAIN_RUNNING), 1))
	case procGetXML:
		return packet(proc, serial, statusOK, xdrString("<domain type='qemu'><name>test</name></domain>"))
	case procList:
		payload := append(xdrU32(1), domainRecord("test", 7)...)
		payload = append(payload, xdrU32(1)...)
		return packet(proc, serial, statusOK, payload)
	case procBlockInfo:
		return packet(proc, serial, statusOK, xdrU64(10, 20, 30))
	case procStats:
		return packet(proc, serial, statusOK, xdrU32(0))
	case procMigrate, procLaunchSet, procFDAssociate:
		return packet(proc, serial, statusOK, xdrU32(0))
	case procSnap, procCheckpoint:
		return packet(proc, serial, statusOK, append(xdrString("snap"), domainRecord("test", 7)...))
	case procDiskErr:
		body := xdrU32(1)
		body = append(body, xdrString("vda")...)
		body = append(body, xdrU32(uint32(libvirt.DOMAIN_DISK_ERROR_NO_SPACE))...)
		body = append(body, xdrU32(1)...)
		return packet(proc, serial, statusOK, body)
	default:
		return packet(proc, serial, statusError, xdrError(uint32(libvirt.ERR_NO_DOMAIN), "domain not found"))
	}
}

func packet(proc, serial, status uint32, payload []byte) []byte {
	length := 28 + len(payload)
	buf := make([]byte, length)
	binary.BigEndian.PutUint32(buf[0:4], uint32(length))
	binary.BigEndian.PutUint32(buf[4:8], remoteProgram)
	binary.BigEndian.PutUint32(buf[8:12], 1)
	binary.BigEndian.PutUint32(buf[12:16], proc)
	binary.BigEndian.PutUint32(buf[16:20], replyType)
	binary.BigEndian.PutUint32(buf[20:24], serial)
	binary.BigEndian.PutUint32(buf[24:28], status)
	copy(buf[28:], payload)
	return buf
}

func domainRecord(name string, id uint32) []byte {
	buf := append([]byte{}, xdrString(name)...)
	buf = append(buf, bytes.Repeat([]byte{0x11}, 16)...)
	return append(buf, xdrU32(id)...)
}

func writeScreenshot(conn net.Conn, proc, serial uint32) bool {
	// virtqemud sends the MIME type in the procedure reply, then the image
	// as stream packets, then an empty stream terminator.
	mime := xdrU32(1)
	mime = append(mime, xdrString("image/png")...)
	if _, err := conn.Write(packet(proc, serial, statusOK, mime)); err != nil {
		return false
	}
	if _, err := conn.Write(typedPacket(proc, serial, streamType, statusContinue, []byte("PNG"))); err != nil {
		return false
	}
	_, err := conn.Write(typedPacket(proc, serial, streamType, statusOK, nil))
	return err == nil
}

const (
	streamType     = 3
	statusContinue = 2
)

func typedPacket(proc, serial, kind, status uint32, payload []byte) []byte {
	buf := packet(proc, serial, status, payload)
	binary.BigEndian.PutUint32(buf[16:20], kind)
	return buf
}

func xdrU64(values ...uint64) []byte {
	buf := make([]byte, 8*len(values))
	for i, value := range values {
		binary.BigEndian.PutUint64(buf[i*8:], value)
	}
	return buf
}

func xdrU32(values ...uint32) []byte {
	buf := make([]byte, 4*len(values))
	for i, value := range values {
		binary.BigEndian.PutUint32(buf[i*4:], value)
	}
	return buf
}

func readXDRString(payload []byte) (string, bool) {
	if len(payload) < 4 {
		return "", false
	}
	n := binary.BigEndian.Uint32(payload[:4])
	if uint32(len(payload)) < 4+n {
		return "", false
	}
	return string(payload[4 : 4+n]), true
}

func xdrString(value string) []byte {
	buf := xdrU32(uint32(len(value)))
	buf = append(buf, value...)
	if pad := (4 - len(value)%4) % 4; pad != 0 {
		buf = append(buf, make([]byte, pad)...)
	}
	return buf
}

func xdrError(code uint32, message string) []byte {
	// code, domain, 1-byte padding aligned to 4, message, level.
	buf := xdrU32(code, 0)
	buf = append(buf, 0, 0, 0, 0)
	buf = append(buf, xdrString(message)...)
	return append(buf, xdrU32(0)...)
}
