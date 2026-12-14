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
 */

package disk

import (
	"fmt"
	"strings"

	"libvirt.org/go/libvirtxml"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/storage/cbt"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	convertertypes "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/types"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/storage"
)

// CBTOverlayHook creates the CBT overlays the incoming domain references,
// each at the path of the claim the target VMI names for its volume.
func CBTOverlayHook(_ *convertertypes.ConverterContext, vmi *v1.VirtualMachineInstance, domain *libvirtxml.Domain) error {
	overlays, err := CBTOverlays(vmi, domain)
	if err != nil {
		return err
	}
	return storage.CreateQCOW2Overlays(overlays)
}

// CBTOverlays points each CBT disk of the incoming domain at the overlay of
// the claim the target VMI names for its volume, and returns the overlays to
// create.
func CBTOverlays(vmi *v1.VirtualMachineInstance, domain *libvirtxml.Domain) ([]storage.QCOW2Overlay, error) {
	if domain.Devices == nil {
		return nil, nil
	}
	sizes, err := storage.MigrationOverlaySizes(domain)
	if err != nil {
		return nil, err
	}
	var overlays []storage.QCOW2Overlay
	for i := range domain.Devices.Disks {
		d := &domain.Devices.Disks[i]
		if d.Source == nil || d.Source.DataStore == nil || d.Source.File == nil {
			continue
		}
		dataPath, err := dataFilePath(d.Source.DataStore)
		if err != nil {
			return nil, err
		}
		volume := volumeForAlias(vmi, d.Alias)
		if volume == nil {
			return nil, fmt.Errorf("no target volume for CBT overlay %s", d.Source.File.File)
		}
		d.Source.File.File = cbt.GetQCOW2OverlayPath(vmi, volume)
		overlays = append(overlays, storage.QCOW2Overlay{
			Path:      d.Source.File.File,
			ImagePath: dataPath,
			Size:      sizes[volume.Name],
		})
	}
	return overlays, nil
}

func volumeForAlias(vmi *v1.VirtualMachineInstance, alias *libvirtxml.DomainAlias) *v1.Volume {
	if alias == nil {
		return nil
	}
	name := strings.TrimPrefix(alias.Name, api.UserAliasPrefix)
	for i := range vmi.Spec.Volumes {
		if vmi.Spec.Volumes[i].Name == name {
			return &vmi.Spec.Volumes[i]
		}
	}
	return nil
}

func dataFilePath(dataStore *libvirtxml.DomainDiskDataStore) (string, error) {
	if dataStore.Source != nil {
		switch {
		case dataStore.Source.File != nil:
			return dataStore.Source.File.File, nil
		case dataStore.Source.Block != nil:
			return dataStore.Source.Block.Dev, nil
		}
	}
	return "", fmt.Errorf("CBT data store has no file or block source")
}
