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

package dra

import (
	"fmt"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/api/metadata"
	"k8s.io/dynamic-resource-allocation/devicemetadata"

	v1 "kubevirt.io/api/core/v1"
)

// MetadataReader reads the KEP-5304 device metadata of one request of a
// ResourceClaim.
type MetadataReader interface {
	// ReadResourceClaimMetadata reads the metadata of a directly referenced
	// ResourceClaim, by its name.
	ReadResourceClaimMetadata(claimName, requestName string) (*metadata.DeviceMetadata, error)
	// ReadResourceClaimTemplateMetadata reads the metadata of a claim created
	// from a ResourceClaimTemplate, by its pod-local claim name.
	ReadResourceClaimTemplateMetadata(podClaimName, requestName string) (*metadata.DeviceMetadata, error)
}

// ContainerMetadataReader reads the metadata files that the kubelet mounts
// into the container under metadata.ContainerDir.
type ContainerMetadataReader struct{}

func (ContainerMetadataReader) ReadResourceClaimMetadata(claimName, requestName string) (*metadata.DeviceMetadata, error) {
	return devicemetadata.ReadResourceClaimMetadata(claimName, requestName)
}

func (ContainerMetadataReader) ReadResourceClaimTemplateMetadata(podClaimName, requestName string) (*metadata.DeviceMetadata, error) {
	return devicemetadata.ReadResourceClaimTemplateMetadata(podClaimName, requestName)
}

// IsGPUDRA returns true if the GPU is a DRA GPU
func IsGPUDRA(gpu v1.GPU) bool {
	return gpu.DeviceName == "" && gpu.ClaimRequest != nil
}

// IsHostDeviceDRA returns true if the HostDevice is a DRA HostDevice
func IsHostDeviceDRA(hd v1.HostDevice) bool {
	return hd.DeviceName == "" && hd.ClaimRequest != nil
}

// Well-known attribute keys for device identification
const (
	// PCIBusIDAttribute is the standard attribute for PCI device address (passthrough GPUs)
	PCIBusIDAttribute = resourcev1.QualifiedName("resource.kubernetes.io/pciBusID")
	// MDevUUIDAttribute is the attribute for mediated device UUID (vGPUs)
	// Note: This is not yet standardized under resource.kubernetes.io
	MDevUUIDAttribute = resourcev1.QualifiedName("mdevUUID")
)

// GetPCIAddressForClaim returns the PCI address for a device in the given claim and request.
// It lazily reads the KEP-5304 metadata file at lookup time.
func GetPCIAddressForClaim(
	reader MetadataReader,
	resourceClaims []v1.VirtualMachineInstanceResourceClaim,
	claimRefName,
	requestName string,
) (string, error) {
	device, err := resolveDevice(reader, resourceClaims, claimRefName, requestName)
	if err != nil {
		return "", err
	}

	if attr, ok := device.Attributes[PCIBusIDAttribute]; ok {
		if attr.StringValue != nil && *attr.StringValue != "" {
			return *attr.StringValue, nil
		}
	}
	return "", fmt.Errorf("pciBusID not found for claim %q request %q", claimRefName, requestName)
}

// GetMDevUUIDForClaim returns the mdev UUID for a device in the given claim and request.
// It lazily reads the KEP-5304 metadata file at lookup time.
func GetMDevUUIDForClaim(
	reader MetadataReader,
	resourceClaims []v1.VirtualMachineInstanceResourceClaim,
	claimRefName,
	requestName string,
) (string, error) {
	device, err := resolveDevice(reader, resourceClaims, claimRefName, requestName)
	if err != nil {
		return "", err
	}

	if attr, ok := device.Attributes[MDevUUIDAttribute]; ok {
		if attr.StringValue != nil && *attr.StringValue != "" {
			return *attr.StringValue, nil
		}
	}
	return "", fmt.Errorf("mdevUUID not found for claim %q request %q", claimRefName, requestName)
}

// resolveDevice finds and reads the metadata file for a specific claim ref and
// request, returning the single device from that request.
func resolveDevice(
	reader MetadataReader,
	resourceClaims []v1.VirtualMachineInstanceResourceClaim,
	claimRefName,
	requestName string,
) (*metadata.Device, error) {
	md, err := resolveClaimMetadata(reader, resourceClaims, claimRefName, requestName)
	if err != nil {
		return nil, err
	}

	for _, req := range md.Requests {
		if req.Name == requestName {
			if len(req.Devices) == 0 {
				return nil, fmt.Errorf("request %q has no devices", requestName)
			}
			if len(req.Devices) > 1 {
				return nil, fmt.Errorf(
					"request %q has %d devices but KubeVirt only supports exactly one device per request (count > 1 is not supported)",
					requestName,
					len(req.Devices),
				)
			}
			return &req.Devices[0], nil
		}
	}
	return nil, fmt.Errorf(
		"request %q not found in metadata for claim %q (available requests: %v)",
		requestName,
		claimRefName,
		metadataRequestNames(md),
	)
}

// resolveClaimMetadata reads the metadata for a claim ref + request pair.
// Direct claims are read by their ResourceClaim name, template claims by their
// pod-local claim name. The reader merges the files of every driver that
// serves the request.
func resolveClaimMetadata(
	reader MetadataReader,
	resourceClaims []v1.VirtualMachineInstanceResourceClaim,
	claimRefName,
	requestName string,
) (*metadata.DeviceMetadata, error) {
	for _, rc := range resourceClaims {
		if rc.Name != claimRefName {
			continue
		}
		if rc.ResourceClaimName != nil {
			return reader.ReadResourceClaimMetadata(*rc.ResourceClaimName, requestName)
		}
		return reader.ReadResourceClaimTemplateMetadata(rc.Name, requestName)
	}
	return nil, fmt.Errorf("metadata not found for claim %q", claimRefName)
}

func metadataRequestNames(md *metadata.DeviceMetadata) []string {
	names := make([]string, 0, len(md.Requests))
	for _, req := range md.Requests {
		names = append(names, req.Name)
	}
	return names
}
