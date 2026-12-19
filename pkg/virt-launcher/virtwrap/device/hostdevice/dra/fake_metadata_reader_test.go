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

package dra_test

import (
	"fmt"

	resourcev1 "k8s.io/api/resource/v1"

	"kubevirt.io/kubevirt/pkg/dra/metadata"
)

// fakeMetadataReader serves one device per request of a directly referenced
// ResourceClaim, keyed by "<ResourceClaim name>/<request name>".
type fakeMetadataReader map[string]metadata.Device

func (r fakeMetadataReader) ResourceClaimMetadata(claimName, requestName string) (*metadata.DeviceMetadata, error) {
	device, ok := r[claimName+"/"+requestName]
	if !ok {
		return nil, fmt.Errorf("no metadata for claim %q request %q", claimName, requestName)
	}
	return &metadata.DeviceMetadata{
		Requests: []metadata.DeviceMetadataRequest{{
			Name:    requestName,
			Devices: []metadata.Device{device},
		}},
	}, nil
}

func (r fakeMetadataReader) ResourceClaimTemplateMetadata(podClaimName, _ string) (*metadata.DeviceMetadata, error) {
	return nil, fmt.Errorf("unexpected read of template claim %q", podClaimName)
}

// Attribute keys as a driver writes them in the metadata file.
const (
	pciBusIDAttribute resourcev1.QualifiedName = "resource.kubernetes.io/pciBusID"
	mdevUUIDAttribute resourcev1.QualifiedName = "mdevUUID"
)

func newDevice(attributes map[resourcev1.QualifiedName]string) metadata.Device {
	device := metadata.Device{Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{}}
	for name, value := range attributes {
		device.Attributes[name] = resourcev1.DeviceAttribute{StringValue: new(value)}
	}
	return device
}

// pciDevice returns a passthrough device at the given PCI address.
func pciDevice(address string) metadata.Device {
	return newDevice(map[resourcev1.QualifiedName]string{pciBusIDAttribute: address})
}

// mdevDevice returns a mediated device with the given UUID.
func mdevDevice(uuid string) metadata.Device {
	return newDevice(map[resourcev1.QualifiedName]string{mdevUUIDAttribute: uuid})
}

// mdevDeviceWithParent returns a mediated device whose parent GPU also
// exposes its PCI address.
func mdevDeviceWithParent(uuid, parentAddress string) metadata.Device {
	return newDevice(map[resourcev1.QualifiedName]string{
		mdevUUIDAttribute: uuid,
		pciBusIDAttribute: parentAddress,
	})
}
