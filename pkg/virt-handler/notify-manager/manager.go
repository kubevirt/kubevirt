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
	"errors"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"
)

func NewUpgradeAwareManager(old *pipeManager, new *notifyV2Manager) *upgradeAwareManager {
	return &upgradeAwareManager{
		pipeManager:     old,
		notifyV2Manager: new,
	}
}

type upgradeAwareManager struct {
	pipeManager     *pipeManager
	notifyV2Manager *notifyV2Manager
}

func (m *upgradeAwareManager) StartDomainNotify(domainPipeStopChan <-chan struct{}, vmi *v1.VirtualMachineInstance) error {
	err := m.notifyV2Manager.StartDomainNotify(domainPipeStopChan, vmi)
	if errors.Is(err, notImplemented) {
		log.Log.Object(vmi).Info("Launcher doesn't support notify v2")
		return m.pipeManager.StartDomainNotify(domainPipeStopChan, vmi)
	}
	return err
}
