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
	libvirt "github.com/vladikr/go-libvirt"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli/lv"
)

// migrateTypedParams is the parameter list for virDomainMigratePerform3Params.
// KubeVirt always sets MIGRATE_PEER2PEER, so MigrateToURI3 is this one RPC.
func migrateTypedParams(params *lv.DomainMigrateParameters) []libvirt.Param {
	if params == nil {
		return nil
	}
	var out []libvirt.Param
	if params.URISet {
		out = append(out, stringTyped("migrate_uri", params.URI))
	}
	if params.DestNameSet {
		out = append(out, stringTyped("destination_name", params.DestName))
	}
	if params.DestXMLSet {
		out = append(out, stringTyped("destination_xml", params.DestXML))
	}
	if params.PersistXMLSet {
		out = append(out, stringTyped("persistent_xml", params.PersistXML))
	}
	if params.BandwidthSet {
		out = append(out, libvirt.Param{Field: "bandwidth", Value: uint64(params.Bandwidth)})
	}
	if params.GraphicsURISet {
		out = append(out, stringTyped("graphics_uri", params.GraphicsURI))
	}
	if params.ListenAddressSet {
		out = append(out, stringTyped("listen_address", params.ListenAddress))
	}
	if params.MigrateDisksSet {
		for _, disk := range params.MigrateDisks {
			out = append(out, stringTyped("migrate_disks", disk))
		}
	}
	if params.DisksURISet {
		out = append(out, stringTyped("disks_uri", params.DisksURI))
	}
	if params.MigrateDisksDetectZeroesSet {
		for _, disk := range params.MigrateDisksDetectZeroesList {
			out = append(out, stringTyped("migrate_disks_detect_zeroes", disk))
		}
	}
	if params.CompressionSet {
		out = append(out, stringTyped("compression", params.Compression))
	}
	if params.ParallelConnectionsSet {
		out = append(out, libvirt.Param{Field: "parallel.connections", Value: int32(int32(params.ParallelConnections))})
	}
	if params.TLSDestinationSet {
		out = append(out, stringTyped("tls.destination", params.TLSDestination))
	}
	if params.BandwidthAvailSwitchoverSet {
		out = append(out, libvirt.Param{Field: "bandwidth.avail.switchover", Value: uint64(params.BandwidthAvailSwitchover)})
	}
	return out
}

func stringTyped(field, value string) libvirt.Param {
	return libvirt.Param{Field: field, Value: value}
}
