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

package launcher_clients

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/controller"
	virtcache "kubevirt.io/kubevirt/pkg/virt-handler/cache"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
)

type MockLauncherClientManager struct {
	Client                   cmdclient.LauncherClient
	ClientInfo               *virtcache.LauncherClientInfo
	UnResponsive             bool
	Initialized              bool
	UnResponsiveError        error
	IrrecoverableErr         bool
	GhostRecordStore         *virtcache.GhostRecordStore
	CloseLauncherClientError error
}

// LastKnownUID implements [LauncherClientsManager].
func (m *MockLauncherClientManager) LastKnownUID(namespace string, name string) types.UID {
	return m.GhostRecordStore.LastKnownUID(controller.NamespacedKey(namespace, name))
}

// LookupGhostRecord implements [LauncherClientsManager].
func (m *MockLauncherClientManager) LookupGhostRecord(namespace, name string) (types.UID, string, bool) {
	if m.GhostRecordStore == nil {
		return "", "", false
	}
	record, exists := m.GhostRecordStore.Get(namespace, name)
	if !exists {
		return "", "", false
	}
	return record.UID, record.SocketFile, true
}

func (m *MockLauncherClientManager) GetVerifiedLauncherClient(vmi *v1.VirtualMachineInstance) (client cmdclient.LauncherClient, err error) {
	if m.Client != nil {
		return m.Client, nil
	}
	if m.IrrecoverableErr {
		return nil, markIrrecoverable(fmt.Errorf("Unknown client"))
	}
	return nil, fmt.Errorf("Unknown client")
}

func (m *MockLauncherClientManager) GetLauncherClient(vmi *v1.VirtualMachineInstance) (cmdclient.LauncherClient, error) {
	return m.GetVerifiedLauncherClient(vmi)
}

func (m *MockLauncherClientManager) GetLauncherClientInfo(vmi *v1.VirtualMachineInstance) *virtcache.LauncherClientInfo {
	return m.ClientInfo
}

func (m *MockLauncherClientManager) CloseLauncherClient(vmi *v1.VirtualMachineInstance) error {
	if string(vmi.GetUID()) == "" {
		return nil
	}
	if m.CloseLauncherClientError != nil {
		return m.CloseLauncherClientError
	}
	if m.GhostRecordStore == nil {
		return nil
	}
	err := m.GhostRecordStore.DeleteIfUID(vmi.Namespace, vmi.Name, vmi.UID)
	if errors.Is(err, virtcache.ErrGhostRecordUIDMismatch) {
		return nil
	}
	return err
}

func (m *MockLauncherClientManager) IsLauncherClientUnresponsive(vmi *v1.VirtualMachineInstance) (unresponsive bool, initialized bool, err error) {
	return m.UnResponsive, m.Initialized, m.UnResponsiveError
}
