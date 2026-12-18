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
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/digitalocean/go-libvirt/socket/dialers"
	"libvirt.org/go/libvirt"

	"kubevirt.io/client-go/log"

	virtwait "kubevirt.io/kubevirt/pkg/apimachinery/wait"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/stats"
)

// virtqemudSocket is the socket KubeVirt's monolithic virtqemud listens on.
// qemu:///system does not name it, and go-libvirt's default is libvirt-sock.
const virtqemudSocket = "/var/run/libvirt/virtqemud-sock"

// qemuAgentCommandDefault is VIR_DOMAIN_QEMU_AGENT_COMMAND_DEFAULT.
const qemuAgentCommandDefault int32 = -1

// Connection is a pure-Go client for the libvirt RPC socket.
type Connection struct {
	lv         *golibvirt.Libvirt
	uri        golibvirt.ConnectURI
	socketPath string

	mu          sync.Mutex
	stop        chan struct{}
	stopOnce    sync.Once
	closing     bool
	ctx         context.Context
	cancel      context.CancelFunc
	reconnectCh chan bool
	nextID      int
	volatile    map[int]context.CancelFunc
	persistent  []eventRegistration
}

type eventRegistration struct {
	restart func(parent context.Context) (context.CancelFunc, error)
	cancel  context.CancelFunc
}

var _ cli.Connection = (*Connection)(nil)

// New dials virtqemud and completes the libvirt RPC handshake.
// user and pass are accepted for signature compatibility with the cgo client.
// The local virtqemud socket uses auth-none, so they are not sent.
func New(uri string, user string, pass string, checkInterval time.Duration) (cli.Connection, error) {
	return NewWithTimeout(uri, user, pass, checkInterval, cli.ConnectionInterval, cli.ConnectionTimeout)
}

// NewWithTimeout dials virtqemud until the handshake succeeds or the timeout elapses.
func NewWithTimeout(uri string, _ string, _ string, checkInterval, connectionInterval, connectionTimeout time.Duration) (cli.Connection, error) {
	socketPath, connectURI := socketAndURI(uri)
	log.Log.V(1).Infof("Connecting to libvirt daemon via pure-Go client: socket=%s uri=%s", socketPath, connectURI)

	var lv *golibvirt.Libvirt
	err := virtwait.PollImmediately(connectionInterval, connectionTimeout, func(_ context.Context) (bool, error) {
		dialer := dialers.NewLocal(dialers.WithSocket(socketPath), dialers.WithLocalTimeout(connectionInterval))
		candidate := golibvirt.NewWithDialer(dialer)
		if err := candidate.ConnectToURI(connectURI); err != nil {
			log.Log.V(2).Infof("pure-Go libvirt handshake failed: %v", err)
			return false, nil
		}
		lv = candidate
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("cannot connect to libvirt daemon: %v", err)
	}
	log.Log.V(1).Info("Connected to libvirt daemon via pure-Go client")

	ctx, cancel := context.WithCancel(context.Background())
	conn := &Connection{
		lv:         lv,
		uri:        connectURI,
		socketPath: socketPath,
		stop:       make(chan struct{}),
		ctx:        ctx,
		cancel:     cancel,
		volatile:   map[int]context.CancelFunc{},
	}
	conn.installWatchdog(checkInterval)
	return conn, nil
}

func socketAndURI(raw string) (string, golibvirt.ConnectURI) {
	socketPath := virtqemudSocket
	connectURI := golibvirt.QEMUSystem
	if strings.Contains(raw, "session") {
		connectURI = golibvirt.QEMUSession
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return socketPath, connectURI
	}
	if socket := parsed.Query().Get("socket"); socket != "" {
		socketPath = socket
	}
	return socketPath, connectURI
}

func (c *Connection) Close() (int, error) {
	c.mu.Lock()
	c.closing = true
	cancel := c.cancel
	c.mu.Unlock()

	c.stopOnce.Do(func() { close(c.stop) })
	if cancel != nil {
		cancel()
	}
	if err := c.lv.Disconnect(); err != nil {
		return 0, err
	}
	return 0, nil
}

func (c *Connection) SetReconnectChan(reconnect chan bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reconnectCh = reconnect
}

func (c *Connection) LookupDomainByName(name string) (cli.VirDomain, error) {
	dom, err := c.lv.DomainLookupByName(name)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return &Domain{conn: c, dom: dom}, nil
}

func (c *Connection) DomainDefineXML(xml string) (cli.VirDomain, error) {
	// Flags 0 is virDomainDefineXML. DefineXMLFlags is the RPC virtqemud implements.
	dom, err := c.lv.DomainDefineXMLFlags(xml, 0)
	if err != nil {
		return nil, asLibvirtError(err)
	}
	return &Domain{conn: c, dom: dom}, nil
}

func (c *Connection) ListAllDomains(flags libvirt.ConnectListAllDomainsFlags) ([]cli.VirDomain, error) {
	doms, _, err := c.lv.ConnectListAllDomains(1, golibvirt.ConnectListAllDomainsFlags(flags))
	if err != nil {
		return nil, asLibvirtError(err)
	}
	out := make([]cli.VirDomain, len(doms))
	for i := range doms {
		out[i] = &Domain{conn: c, dom: doms[i]}
	}
	return out, nil
}

func (c *Connection) GetQemuVersion() (string, error) {
	version, err := c.lv.ConnectGetVersion()
	if err != nil {
		return "", asLibvirtError(err)
	}
	// Same packing as virConnectGetVersion: major * 1_000_000 + minor * 1_000 + release.
	major := version / 1000000
	version -= major * 1000000
	minor := version / 1000
	release := version - minor*1000
	return fmt.Sprintf("QEMU %d.%d.%d", major, minor, release), nil
}

func (c *Connection) QemuAgentCommand(command string, domainName string) (string, error) {
	dom, err := c.lv.DomainLookupByName(domainName)
	if err != nil {
		return "", asLibvirtError(err)
	}
	result, err := c.lv.QEMUDomainAgentCommand(dom, command, qemuAgentCommandDefault, 0)
	if err != nil {
		return "", asLibvirtError(err)
	}
	if len(result) == 0 {
		return "", nil
	}
	return result[0], nil
}

func (c *Connection) NewStream(libvirt.StreamFlags) (cli.Stream, error) {
	return nil, unsupported("NewStream")
}

func (c *Connection) GetAllDomainStats(libvirt.DomainStatsTypes, libvirt.ConnectGetAllDomainStatsFlags) ([]libvirt.DomainStats, error) {
	return nil, unsupported("GetAllDomainStats")
}

func (c *Connection) GetDomainStats(libvirt.DomainStatsTypes, *stats.DomainJobInfo, libvirt.ConnectGetAllDomainStatsFlags) ([]*stats.DomainStats, error) {
	return nil, unsupported("GetDomainStats")
}

func (c *Connection) GetDomainDirtyRate(time.Duration, libvirt.DomainDirtyRateCalcFlags) ([]*stats.DomainStatsDirtyRate, error) {
	return nil, unsupported("GetDomainDirtyRate")
}

func (c *Connection) GetSEVInfo() (*api.SEVNodeParameters, error) {
	return nil, unsupported("GetSEVInfo")
}

func (c *Connection) installWatchdog(checkInterval time.Duration) {
	if checkInterval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(checkInterval)
		defer ticker.Stop()
		for {
			select {
			case <-c.stop:
				return
			case <-ticker.C:
				if c.lv.IsConnected() {
					continue
				}
				if err := c.reconnect(); err != nil {
					log.Log.Reason(err).Error("Failed to reconnect pure-Go libvirt client")
				}
			}
		}
	}()
}

func (c *Connection) reconnect() error {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return nil
	}
	regs := append([]eventRegistration(nil), c.persistent...)
	c.mu.Unlock()

	if err := c.lv.ConnectToURI(c.uri); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	restarted := make([]eventRegistration, 0, len(regs))
	for _, reg := range regs {
		if reg.cancel != nil {
			reg.cancel()
		}
		next, err := reg.restart(ctx)
		if err != nil {
			cancel()
			return err
		}
		reg.cancel = next
		restarted = append(restarted, reg)
	}

	c.mu.Lock()
	if c.cancel != nil {
		c.cancel()
	}
	c.ctx = ctx
	c.cancel = cancel
	c.persistent = restarted
	ch := c.reconnectCh
	c.mu.Unlock()

	log.Log.Info("Reconnected pure-Go libvirt client")
	if ch != nil {
		select {
		case ch <- true:
		default:
		}
	}
	return nil
}

func (c *Connection) addPersistent(restart func(parent context.Context) (context.CancelFunc, error)) error {
	c.mu.Lock()
	parent := c.ctx
	c.mu.Unlock()

	cancel, err := restart(parent)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.persistent = append(c.persistent, eventRegistration{restart: restart, cancel: cancel})
	c.mu.Unlock()
	return nil
}

func (c *Connection) addVolatile(cancel context.CancelFunc) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	id := c.nextID
	c.volatile[id] = cancel
	return id
}

func (c *Connection) DomainEventDeregister(registrationID int) error {
	c.mu.Lock()
	cancel, ok := c.volatile[registrationID]
	if ok {
		delete(c.volatile, registrationID)
	}
	c.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown libvirt event registration %d", registrationID)
	}
	cancel()
	return nil
}
