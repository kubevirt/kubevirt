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

package vsock

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"

	"github.com/mdlayher/vsock"
	"k8s.io/client-go/util/certificate"
	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/network/netns"
	kvtls "kubevirt.io/kubevirt/pkg/util/tls"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
	virtvsock "kubevirt.io/kubevirt/pkg/vsock"
	"kubevirt.io/kubevirt/pkg/vsock/mode"
)

type vsockDialFunc func(contextID, port uint32, cfg *vsock.Config) (*vsock.Conn, error)

type netnsDoFunc func(pid int, fn func() error) error

type TLSConn interface {
	net.Conn
	Handshake() error
}

type tlsWrapperFunc func(conn net.Conn) TLSConn

type Dialer struct {
	isolationDetector isolation.PodIsolationDetector
	servers           *ServerCache
	procPath          string
	netnsDoFn         netnsDoFunc
	dialFn            vsockDialFunc
	tlsWrapperFn      tlsWrapperFunc
}

func NewDialer(
	isolationDetector isolation.PodIsolationDetector,
	serverCache *ServerCache,
	procPath string,
	netnsFn netnsDoFunc,
	dialFn vsockDialFunc,
	tlsWrapperFn tlsWrapperFunc,
) *Dialer {
	return &Dialer{
		isolationDetector: isolationDetector,
		servers:           serverCache,
		procPath:          procPath,
		dialFn:            dialFn,
		netnsDoFn:         netnsFn,
		tlsWrapperFn:      tlsWrapperFn,
	}
}

func NewDefaultDialer(
	isolationDetector isolation.PodIsolationDetector,
	certManager certificate.Manager,
	caManager kvtls.ClientCAManager,
) *Dialer {
	return NewDialer(isolationDetector,
		NewServerCache(caManager),
		mode.DefaultProcPath,
		func(pid int, fn func() error) error { return netns.New(pid).Do(fn) },
		vsock.Dial,
		func(conn net.Conn) TLSConn {
			return tls.Client(conn, &tls.Config{
				InsecureSkipVerify: true, //nolint:gosec
				MinVersion:         tls.VersionTLS13,
				GetClientCertificate: func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
					cert := certManager.Current()
					if cert == nil {
						return nil, fmt.Errorf("missing VSOCK certificate")
					}
					return cert, nil
				},
			})
		})
}

func (d *Dialer) Dial(vmi *v1.VirtualMachineInstance, port uint32, useTLS bool) (net.Conn, error) {
	if vmi.Status.VSOCKCID == nil {
		return nil, fmt.Errorf("VSOCK is not enabled for the VM")
	}

	isolationRes, err := d.isolationDetector.Detect(vmi)
	if err != nil {
		return nil, fmt.Errorf("failed to detect pod isolation: %w", err)
	}

	pid := isolationRes.Pid()

	cid := *vmi.Status.VSOCKCID
	vsockMode := mode.ModeGlobal

	var conn net.Conn
	var releaseCAServer func()
	nsErr := d.netnsDoFn(pid, func() error {
		if mode.VsockNsMode(d.procPath) == mode.ModeLocal {
			vsockMode = mode.ModeLocal

			if useTLS {
				var serverErr error
				releaseCAServer, serverErr = d.servers.StartCAServer(pid)
				if serverErr != nil {
					return serverErr
				}
			}
		}

		log.Log.Object(vmi).Infof("Connecting to %d:%d in %s mode", cid, port, vsockMode)
		c, err := d.dialFn(cid, port, &vsock.Config{})
		// shortcut: VMs started in local mode by v1.10 use the legacy CID until restarted, drop once v1.10 is out of support.
		if err != nil && vsockMode == mode.ModeLocal && cid != virtvsock.LegacyLocalCID {
			log.Log.Object(vmi).Infof("Connecting to legacy %d:%d in %s mode", virtvsock.LegacyLocalCID, port, vsockMode)
			// Keep the error of the allocated CID if the legacy one fails too
			if legacyConn, legacyErr := d.dialFn(virtvsock.LegacyLocalCID, port, &vsock.Config{}); legacyErr == nil {
				c, err, cid = legacyConn, nil, virtvsock.LegacyLocalCID
			}
		}
		if err != nil {
			return fmt.Errorf("failed to dial VSOCK %d:%d: %w", cid, port, err)
		}
		conn = c
		return nil
	})
	defer func() {
		if releaseCAServer != nil {
			releaseCAServer()
		}
	}()
	if nsErr != nil {
		return nil, fmt.Errorf("failed to dial VSOCK for VM: %w", nsErr)
	}

	if !useTLS {
		log.Log.Object(vmi).Infof("Connected to %d:%d in %s mode", cid, port, vsockMode)
		return conn, nil
	}

	// The TLS connection and handshake is done outside of netns.Do(),
	// otherwise blocking this goroutine would also block the OS thread,
	// leaving less threads to run other goroutines.
	tlsConn := d.tlsWrapperFn(conn)
	if err := tlsConn.Handshake(); err != nil {
		closeErr := tlsConn.Close()
		return nil, errors.Join(
			fmt.Errorf("failed to connect to VSOCK port %d in VM %s/%s over TLS: %w", port, vmi.Namespace, vmi.Name, err),
			closeErr,
		)
	}
	log.Log.Object(vmi).Infof("Connected to VSOCK port %d in VM %s/%s over TLS", port, vmi.Namespace, vmi.Name)
	return tlsConn, nil
}
