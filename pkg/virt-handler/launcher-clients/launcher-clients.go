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
	"time"

	"golang.org/x/sync/singleflight"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/controller"
	virtcache "kubevirt.io/kubevirt/pkg/virt-handler/cache"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
)

var IrrecoverableError = errors.New("IrrecoverableError")

func markIrrecoverable(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", IrrecoverableError, err)
}

type LauncherClientsManager interface {
	GetVerifiedLauncherClient(vmi *v1.VirtualMachineInstance) (client cmdclient.LauncherClient, err error)
	GetLauncherClient(vmi *v1.VirtualMachineInstance) (cmdclient.LauncherClient, error)
	GetLauncherClientInfo(vmi *v1.VirtualMachineInstance) *virtcache.LauncherClientInfo
	CloseLauncherClient(vmi *v1.VirtualMachineInstance) error
	IsLauncherClientUnresponsive(vmi *v1.VirtualMachineInstance) (unresponsive bool, initialized bool, err error)
	LastKnownUID(namespace, name string) types.UID
	// LookupGhostRecord returns the UID and launcher socket recorded for the
	// VMI name, which may belong to an older incarnation of the VMI.
	LookupGhostRecord(namespace, name string) (uid types.UID, socketFile string, exists bool)
}

type notifyManager interface {
	StartDomainNotify(<-chan struct{}, *v1.VirtualMachineInstance) error
}

type launcherClientsManager struct {
	connGroup            singleflight.Group
	launcherClients      virtcache.LauncherClientInfoByVMI
	podIsolationDetector isolation.PodIsolationDetector
	notifyManager        notifyManager
	ghostRecordStore     *virtcache.GhostRecordStore
}

func NewLauncherClientsManager(
	podIsolationDetector isolation.PodIsolationDetector,
	notifyManager notifyManager,
	ghostRecordStore *virtcache.GhostRecordStore,
) *launcherClientsManager {

	l := &launcherClientsManager{
		launcherClients:      virtcache.LauncherClientInfoByVMI{},
		podIsolationDetector: podIsolationDetector,
		notifyManager:        notifyManager,
		ghostRecordStore:     ghostRecordStore,
	}

	return l
}

// GetVerifiedLauncherClient returns a launcher client for the given VMI after verifying connectivity.
// Returns two types of errors:
//   - Irrecoverable errors (wrapped with IrrecoverableError): Permanent failures such as
//     socket not found (either during initial client creation or after ping failure) or
//     client creation failure. These indicate the VMI launcher is not available and
//     retrying will not help.
//   - Recoverable errors (not wrapped): Transient failures such as ping failures when the
//     socket still exists or pipe initialization that may succeed on retry.
func (l *launcherClientsManager) GetVerifiedLauncherClient(vmi *v1.VirtualMachineInstance) (client cmdclient.LauncherClient, err error) {
	client, err = l.GetLauncherClient(vmi)
	if err != nil {
		return client, err
	}

	if err := l.verifyLauncherClient(vmi, client); err != nil {
		return nil, err
	}
	return client, nil
}

func (l *launcherClientsManager) verifyLauncherClient(vmi *v1.VirtualMachineInstance, client cmdclient.LauncherClient) error {
	var err error
	if err = client.Ping(); err == nil {
		return nil
	}

	log.Log.Object(vmi).Warningf("Ping vmi failed with %s", err.Error())
	if _, socketErr := cmdclient.FindSocket(vmi); socketErr != nil {
		if errors.Is(socketErr, cmdclient.ErrNoSocketFound) {
			return markIrrecoverable(socketErr)
		}
		return socketErr
	}
	return err
}

// GetLauncherClient returns a launcher client for the given VMI.
// Returns two types of errors:
//   - Irrecoverable errors (wrapped with IrrecoverableError): Permanent failures such as
//     socket not found or client creation failure. These indicate the VMI launcher is not
//     available and retrying will not help.
//   - Recoverable errors (not wrapped): Transient failures such as pipe initialization that may succeed on retry.
func (l *launcherClientsManager) GetLauncherClient(vmi *v1.VirtualMachineInstance) (cmdclient.LauncherClient, error) {
	// Fast path: return cached connection without any synchronization.
	clientInfo, exists := l.launcherClients.Load(vmi.UID)
	if exists && clientInfo.Client != nil {
		return clientInfo.Client, nil
	}

	// Slow path: use singleflight to ensure only one connection is created per VMI
	// even when multiple controllers (VM, MigrationSource, MigrationTarget) race
	// on the same VMI concurrently. Other VMIs are not blocked.
	result, err, _ := l.connGroup.Do(string(vmi.UID), func() (any, error) {
		// Re-check: another goroutine may have created the connection while we waited.
		if clientInfo, exists := l.launcherClients.Load(vmi.UID); exists && clientInfo.Client != nil {
			return clientInfo.Client, nil
		}

		socketFile, err := cmdclient.FindSocket(vmi)
		if err != nil {
			if errors.Is(err, cmdclient.ErrNoSocketFound) {
				return nil, markIrrecoverable(err)
			}
			return nil, err
		}

		err = l.ghostRecordStore.Add(vmi.Namespace, vmi.Name, socketFile, vmi.UID)
		if err != nil {
			return nil, err
		}

		client, err := cmdclient.NewClient(socketFile)
		if err != nil {
			return nil, err
		}

		domainNotifyStopChan := make(chan struct{})
		err = l.notifyManager.StartDomainNotify(domainNotifyStopChan, vmi)
		if err != nil {
			client.Close()
			close(domainNotifyStopChan)
			return nil, err
		}

		l.launcherClients.Store(vmi.UID, &virtcache.LauncherClientInfo{
			Client:              client,
			SocketFile:          socketFile,
			DomainPipeStopChan:  domainNotifyStopChan,
			NotInitializedSince: time.Now(),
			Ready:               true,
		})

		return client, nil
	})
	if err != nil {
		return nil, err
	}

	return result.(cmdclient.LauncherClient), nil
}

func (l *launcherClientsManager) GetLauncherClientInfo(vmi *v1.VirtualMachineInstance) *virtcache.LauncherClientInfo {
	launcherInfo, exists := l.launcherClients.Load(vmi.UID)
	if !exists {
		return nil
	}
	return launcherInfo
}

// CloseLauncherClient closes the launcher client of one VMI incarnation and
// removes its ghost record. Everything is keyed by UID, so closing an older
// incarnation never removes the ghost record of a newer one with the same
// namespace/name.
func (l *launcherClientsManager) CloseLauncherClient(vmi *v1.VirtualMachineInstance) error {
	// UID is required in order to close socket
	if string(vmi.GetUID()) == "" {
		return nil
	}

	clientInfo, exists := l.launcherClients.Load(vmi.UID)
	if exists {
		clientInfo.Close()
	}
	l.launcherClients.Delete(vmi.UID)

	// The ghost record is removed last. A record that belongs to a different
	// incarnation is left alone: this incarnation's cleanup is complete.
	err := l.ghostRecordStore.DeleteIfUID(vmi.Namespace, vmi.Name, vmi.UID)
	if errors.Is(err, virtcache.ErrGhostRecordUIDMismatch) {
		log.Log.Object(vmi).V(3).Infof("keeping the ghost record of a newer incarnation while closing the launcher client for uid %s", vmi.UID)
		return nil
	}
	return err
}

func (l *launcherClientsManager) IsLauncherClientUnresponsive(vmi *v1.VirtualMachineInstance) (unresponsive bool, initialized bool, err error) {
	var socketFile string

	clientInfo, exists := l.launcherClients.Load(vmi.UID)
	if exists {
		if clientInfo.Ready {
			// use cached socket if we previously established a connection
			socketFile = clientInfo.SocketFile
		} else {
			socketFile, err = cmdclient.FindSocket(vmi)
			if err != nil {
				// socket does not exist, but let's see if the pod is still there
				if _, err = cmdclient.FindPodDirOnHost(vmi, cmdclient.SocketDirectoryOnHost); err != nil {
					// no pod meanst that waiting for it to initialize makes no sense
					return true, true, nil
				}
				// pod is still there, if there is no socket let's wait for it to become ready
				if clientInfo.NotInitializedSince.Before(time.Now().Add(-3 * time.Minute)) {
					return true, true, nil
				}
				return false, false, nil
			}
			clientInfo.Ready = true
			clientInfo.SocketFile = socketFile
		}
	} else {
		clientInfo := &virtcache.LauncherClientInfo{
			NotInitializedSince: time.Now(),
			Ready:               false,
		}
		l.launcherClients.Store(vmi.UID, clientInfo)
		// attempt to find the socket if the established connection doesn't currently exist.
		socketFile, err = cmdclient.FindSocket(vmi)
		// no socket file, no VMI, so it's unresponsive
		if err != nil {
			// socket does not exist, but let's see if the pod is still there
			if _, err = cmdclient.FindPodDirOnHost(vmi, cmdclient.SocketDirectoryOnHost); err != nil {
				// no pod means that waiting for it to initialize makes no sense
				return true, true, nil
			}
			return false, false, nil
		}
		clientInfo.Ready = true
		clientInfo.SocketFile = socketFile
	}
	return cmdclient.IsSocketUnresponsive(socketFile), true, nil
}

func (l *launcherClientsManager) LastKnownUID(namespace, name string) types.UID {
	return l.ghostRecordStore.LastKnownUID(controller.NamespacedKey(namespace, name))
}

func (l *launcherClientsManager) LookupGhostRecord(namespace, name string) (types.UID, string, bool) {
	record, exists := l.ghostRecordStore.Get(namespace, name)
	if !exists {
		return "", "", false
	}
	return record.UID, record.SocketFile, true
}
