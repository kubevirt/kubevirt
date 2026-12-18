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
	golibvirt "github.com/digitalocean/go-libvirt"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli/lv"
)

// migrateTypedParams is the parameter list for virDomainMigratePerform3Params.
// KubeVirt always sets MIGRATE_PEER2PEER, so MigrateToURI3 is this one RPC.
func migrateTypedParams(params *lv.DomainMigrateParameters) []golibvirt.TypedParam {
	if params == nil {
		return nil
	}
	var out []golibvirt.TypedParam
	if params.URISet {
		out = append(out, stringTyped(golibvirt.MigrateParamURI, params.URI))
	}
	if params.DestNameSet {
		out = append(out, stringTyped(golibvirt.MigrateParamDestName, params.DestName))
	}
	if params.DestXMLSet {
		out = append(out, stringTyped(golibvirt.MigrateParamDestXML, params.DestXML))
	}
	if params.PersistXMLSet {
		out = append(out, stringTyped(golibvirt.MigrateParamPersistXML, params.PersistXML))
	}
	if params.BandwidthSet {
		out = append(out, golibvirt.TypedParam{Field: golibvirt.MigrateParamBandwidth, Value: *golibvirt.NewTypedParamValueUllong(params.Bandwidth)})
	}
	if params.GraphicsURISet {
		out = append(out, stringTyped(golibvirt.MigrateParamGraphicsURI, params.GraphicsURI))
	}
	if params.ListenAddressSet {
		out = append(out, stringTyped(golibvirt.MigrateParamListenAddress, params.ListenAddress))
	}
	if params.MigrateDisksSet {
		for _, disk := range params.MigrateDisks {
			out = append(out, stringTyped(golibvirt.MigrateParamMigrateDisks, disk))
		}
	}
	if params.DisksURISet {
		out = append(out, stringTyped(golibvirt.MigrateParamDisksURI, params.DisksURI))
	}
	if params.MigrateDisksDetectZeroesSet {
		for _, disk := range params.MigrateDisksDetectZeroesList {
			out = append(out, stringTyped(golibvirt.MigrateParamMigrateDisksDetectZeroes, disk))
		}
	}
	if params.CompressionSet {
		out = append(out, stringTyped(golibvirt.MigrateParamCompression, params.Compression))
	}
	if params.ParallelConnectionsSet {
		out = append(out, golibvirt.TypedParam{Field: golibvirt.MigrateParamParallelConnections, Value: *golibvirt.NewTypedParamValueInt(int32(params.ParallelConnections))})
	}
	if params.TLSDestinationSet {
		out = append(out, stringTyped(golibvirt.MigrateParamTLSDestination, params.TLSDestination))
	}
	if params.BandwidthAvailSwitchoverSet {
		out = append(out, golibvirt.TypedParam{Field: golibvirt.MigrateParamBandwidthAvailSwitchover, Value: *golibvirt.NewTypedParamValueUllong(params.BandwidthAvailSwitchover)})
	}
	return out
}

func stringTyped(field, value string) golibvirt.TypedParam {
	return golibvirt.TypedParam{Field: field, Value: *golibvirt.NewTypedParamValueString(value)}
}
