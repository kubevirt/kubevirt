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

package storage

import (
	"fmt"
	"os/exec"
	"time"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/tpm"
	"kubevirt.io/kubevirt/pkg/util"
	api "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	domainerrors "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/errors"
)

func (m *StorageManager) FreezeVMI(vmi *v1.VirtualMachineInstance, unfreezeTimeoutSeconds int32) error {
	if m.MigrationInProgress() {
		return fmt.Errorf("failed to freeze VMI, VMI is currently during migration")
	}

	fsFreeze, _ := m.metadataCache.FSFreezeStatus.Load()
	if fsFreeze.Status == api.FSFrozen {
		return nil
	}
	if !m.beginFreezing() {
		return fmt.Errorf("freezing is already in progress for VMI %s", vmi.Name)
	}
	defer m.endFreezing()

	domainName := api.VMINamespaceKeyFunc(vmi)
	safetyUnfreezeTimeout := time.Duration(unfreezeTimeoutSeconds) * time.Second

	// The fsfreeze doesn't apply to the TPM, so we can at least do a fsync to the state
	// directory to ensure data integrity. This explicit sync ensures that pending
	// writes to the swtpm backing files are flushed to disk.
	if tpm.HasPersistentDevice(&vmi.Spec) {
		cmd := exec.Command("/usr/bin/sync", util.PathForSwtpm(vmi))
		out, err := cmd.CombinedOutput()
		if err != nil {
			log.Log.Errorf("fsync error to TPM state directory: %s, output: %s", err.Error(), out)
			return err
		}
	}

	domain, err := m.virConn.LookupDomainByName(domainName)
	if err != nil {
		log.Log.Errorf("Domain lookup failed: %v", err)
		return err
	}
	defer domain.Free()

	log.Log.V(3).Infof("Freezing VMI %s", vmi.Name)
	if err := domain.FSFreeze(nil, 0); err != nil {
		log.Log.Errorf("Failed to freeze vmi, %s", err.Error())
		// The guest may be frozen despite the error, don't skip the next unfreeze.
		m.metadataCache.FSFreezeStatus.Set(api.FSFreeze{})
		return err
	}

	m.metadataCache.FSFreezeStatus.Store(api.FSFreeze{Status: api.FSFrozen})

	m.cancelSafetyUnfreeze()
	if safetyUnfreezeTimeout != 0 {
		go m.scheduleSafetyVMIUnfreeze(vmi, safetyUnfreezeTimeout)
	}
	return nil
}

func (m *StorageManager) UnfreezeVMI(vmi *v1.VirtualMachineInstance) error {
	m.cancelSafetyUnfreeze()

	if m.IsFreezing() {
		return fmt.Errorf("cannot unfreeze VMI %s, freezing is still in progress", vmi.Name)
	}

	fsFreeze, _ := m.metadataCache.FSFreezeStatus.Load()
	if fsFreeze.Status == api.FSThawed {
		return nil
	}

	domainName := api.VMINamespaceKeyFunc(vmi)
	domain, err := m.virConn.LookupDomainByName(domainName)
	if err != nil {
		log.Log.Errorf("Domain lookup failed: %v", err)
		return err
	}
	defer domain.Free()

	thawErr := domain.FSThaw(nil, 0)

	// The guest agent thaws the guest before it answers, also when it answers with an error.
	// Any other failure leaves the guest in an unknown state, don't skip the next freeze or unfreeze.
	if thawErr == nil || domainerrors.IsAgentCommandFailed(thawErr) {
		m.metadataCache.FSFreezeStatus.Store(api.FSFreeze{Status: api.FSThawed})
	} else {
		m.metadataCache.FSFreezeStatus.Set(api.FSFreeze{})
	}

	if thawErr != nil {
		log.Log.Errorf("Failed to unfreeze vmi, %s", thawErr.Error())
		return thawErr
	}

	return nil
}

func (m *StorageManager) scheduleSafetyVMIUnfreeze(vmi *v1.VirtualMachineInstance, unfreezeTimeout time.Duration) {
	select {
	case <-time.After(unfreezeTimeout):
		log.Log.Warningf("Unfreeze was not called for vmi %s for more then %v, initiating unfreeze",
			vmi.Name, unfreezeTimeout)
		m.UnfreezeVMI(vmi)
	case <-m.cancelSafetyUnfreezeChan:
		log.Log.V(3).Infof("Canceling scheduled Unfreeze for vmi %s", vmi.Name)
		// aborted
	}
}

func (m *StorageManager) cancelSafetyUnfreeze() {
	select {
	case m.cancelSafetyUnfreezeChan <- struct{}{}:
	default:
	}
}
