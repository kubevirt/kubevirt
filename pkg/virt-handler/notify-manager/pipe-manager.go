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
package notifymanager

import (
	"context"
	"fmt"
	"net"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/safepath"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
	"kubevirt.io/kubevirt/pkg/virt-handler/notify-server/auth"
	"kubevirt.io/kubevirt/pkg/virt-handler/notify-server/pipe"
	"kubevirt.io/kubevirt/pkg/vmitrait"
)

// podIsolation is the subset of isolation details needed by this package.
type podIsolation interface {
	MountRoot() (*safepath.Path, error)
}

// detectFunc detects pod isolation for a VMI.
type detectFunc func(vmi *v1.VirtualMachineInstance) (podIsolation, error)

func NewPipeManager(virtShareDir string) *pipeManager {
	return newPipeManager(
		func(vmi *v1.VirtualMachineInstance) (podIsolation, error) {
			res, err := isolation.Detect(vmi)
			if err != nil {
				return nil, err
			}
			return res, nil
		},
		virtShareDir,
	)
}

func newPipeManager(detect detectFunc, virtShareDir string) *pipeManager {
	return &pipeManager{
		detect:       detect,
		virtShareDir: virtShareDir,
	}
}

type pipeManager struct {
	detect       detectFunc
	virtShareDir string
}

func (m *pipeManager) StartDomainNotify(domainPipeStopChan <-chan struct{}, vmi *v1.VirtualMachineInstance) error {
	return m.startDomainNotifyPipe(domainPipeStopChan, vmi)
}

func (m *pipeManager) startDomainNotifyPipe(domainPipeStopChan <-chan struct{}, vmi *v1.VirtualMachineInstance) error {
	res, err := m.detect(vmi)
	if err != nil {
		return fmt.Errorf("failed to detect isolation for launcher pod when setting up notify pipe: %v", err)
	}

	listener, err := pipe.InjectNotify(res, m.virtShareDir, vmitrait.IsNonRoot(vmi))
	if err != nil {
		return err
	}
	ctx := contextFromChan(domainPipeStopChan)
	handleDomainNotifyPipe(ctx, listener, m.virtShareDir, vmi)

	return nil
}

func handleDomainNotifyPipe(ctx context.Context, ln net.Listener, virtShareDir string, vmi *v1.VirtualMachineInstance) {
	// The pipe is dedicated to the VMI, its identity lets the notify server reject events about other VMIs
	connect := pipe.NewConnectToNotifyFunc(virtShareDir, auth.IdentityFromVMI(vmi))
	pipe.Serve(ctx, log.Log.Object(vmi), ln, connect)
}

func contextFromChan(c <-chan struct{}) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-c
		cancel()
	}()
	return ctx
}
