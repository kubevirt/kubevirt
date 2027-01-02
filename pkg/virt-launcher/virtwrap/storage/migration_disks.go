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
	"encoding/xml"
	"fmt"
	"sync"

	"libvirt.org/go/libvirt"
	"libvirt.org/go/libvirtxml"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
)

const (
	migrationNamespace = "http://kubevirt.io/migration"
	migrationPrefix    = "kubevirt-migration"
)

type domainMetadata struct {
	Sizes overlaySizes `xml:"http://kubevirt.io/migration disks"`
}

type overlaySizes struct {
	XMLName xml.Name      `xml:"disks"`
	Disks   []overlaySize `xml:"disk"`
}

type overlaySize struct {
	Name string `xml:"name,attr"`
	Size int64  `xml:"size,attr"`
}

func RecordMigrationOverlaySizes(conn cli.Connection, dom cli.VirDomain, disks []api.Disk) error {
	diskSizes := sync.OnceValues(conn.GetDiskSizes)
	sizes := overlaySizes{}
	for i := range disks {
		if !DiskHasDataStore(&disks[i]) {
			continue
		}
		name := disks[i].Alias.GetName()
		current, err := diskSizes()
		if err != nil {
			return fmt.Errorf("failed to get the sizes of the disks: %w", err)
		}
		size := current[disks[i].Target.Device]
		if size == 0 {
			return fmt.Errorf("libvirt reports no size for disk %s", name)
		}
		sizes.Disks = append(sizes.Disks, overlaySize{Name: name, Size: int64(size)})
	}
	if len(sizes.Disks) == 0 {
		return nil
	}
	content, err := xml.Marshal(sizes)
	if err != nil {
		return fmt.Errorf("failed to marshal migration overlay sizes: %w", err)
	}
	return dom.SetMetadata(libvirt.DOMAIN_METADATA_ELEMENT, string(content),
		migrationPrefix, migrationNamespace, libvirt.DOMAIN_AFFECT_LIVE)
}

func MigrationOverlaySizes(domain *libvirtxml.Domain) (map[string]int64, error) {
	sizes := map[string]int64{}
	if domain.Metadata == nil {
		return sizes, nil
	}
	xmlBytes, err := xml.Marshal(domain.Metadata)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal domain metadata: %w", err)
	}
	metadata := domainMetadata{}
	if err := xml.Unmarshal(xmlBytes, &metadata); err != nil {
		return nil, fmt.Errorf("failed to unmarshal migration overlay sizes: %w", err)
	}
	for _, disk := range metadata.Sizes.Disks {
		sizes[disk.Name] = disk.Size
	}
	return sizes, nil
}
