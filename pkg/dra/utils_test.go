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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/api/metadata"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/dra"
)

type claimRequest struct {
	name    string
	request string
}

// fakeMetadataReader serves metadata from memory, keyed by the claim name the
// reader is asked for and the request name.
type fakeMetadataReader struct {
	claims    map[claimRequest]*metadata.DeviceMetadata
	templates map[claimRequest]*metadata.DeviceMetadata
}

func (r fakeMetadataReader) ReadResourceClaimMetadata(claimName, requestName string) (*metadata.DeviceMetadata, error) {
	return lookupMetadata(r.claims, claimName, requestName)
}

func (r fakeMetadataReader) ReadResourceClaimTemplateMetadata(podClaimName, requestName string) (*metadata.DeviceMetadata, error) {
	return lookupMetadata(r.templates, podClaimName, requestName)
}

func lookupMetadata(mds map[claimRequest]*metadata.DeviceMetadata, name, requestName string) (*metadata.DeviceMetadata, error) {
	md, ok := mds[claimRequest{name: name, request: requestName}]
	if !ok {
		return nil, fmt.Errorf("no metadata for claim %q request %q", name, requestName)
	}
	return md, nil
}

var _ = Describe("DRA device metadata", func() {
	const pciAddress = "0000:03:00.0"

	newMetadata := func(requestName string, devices ...metadata.Device) *metadata.DeviceMetadata {
		return &metadata.DeviceMetadata{
			Requests: []metadata.DeviceMetadataRequest{{
				Name:    requestName,
				Devices: devices,
			}},
		}
	}

	pciDevice := func(address string) metadata.Device {
		return metadata.Device{
			Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
				dra.PCIBusIDAttribute: {StringValue: new(address)},
			},
		}
	}

	directClaim := func(claimRefName, resourceClaimName string) []v1.VirtualMachineInstanceResourceClaim {
		return []v1.VirtualMachineInstanceResourceClaim{{
			Name:              claimRefName,
			ResourceClaimName: new(resourceClaimName),
		}}
	}

	templateClaim := func(claimRefName string) []v1.VirtualMachineInstanceResourceClaim {
		return []v1.VirtualMachineInstanceResourceClaim{{
			Name:                      claimRefName,
			ResourceClaimTemplateName: new("gpu-template"),
		}}
	}

	// directReader serves md for request "gpu" of ResourceClaim "claim".
	directReader := func(md *metadata.DeviceMetadata) fakeMetadataReader {
		return fakeMetadataReader{
			claims: map[claimRequest]*metadata.DeviceMetadata{{name: "claim", request: "gpu"}: md},
		}
	}

	Context("claim routing", func() {
		It("reads a directly referenced claim by its ResourceClaim name", func() {
			reader := fakeMetadataReader{
				claims: map[claimRequest]*metadata.DeviceMetadata{
					{name: "allocated-claim", request: "gpu"}: newMetadata("gpu", pciDevice(pciAddress)),
				},
			}

			addr, err := dra.GetPCIAddressForClaim(reader, directClaim("claim-ref", "allocated-claim"), "claim-ref", "gpu")
			Expect(err).ToNot(HaveOccurred())
			Expect(addr).To(Equal(pciAddress))
		})

		It("reads a template claim by its pod-local claim name", func() {
			reader := fakeMetadataReader{
				templates: map[claimRequest]*metadata.DeviceMetadata{
					{name: "claim-ref", request: "gpu"}: newMetadata("gpu", pciDevice(pciAddress)),
				},
			}

			addr, err := dra.GetPCIAddressForClaim(reader, templateClaim("claim-ref"), "claim-ref", "gpu")
			Expect(err).ToNot(HaveOccurred())
			Expect(addr).To(Equal(pciAddress))
		})

		It("returns an error when the claim reference is missing", func() {
			_, err := dra.GetPCIAddressForClaim(fakeMetadataReader{}, nil, "missing", "gpu")
			Expect(err).To(MatchError(`metadata not found for claim "missing"`))
		})

		It("returns the reader's error", func() {
			_, err := dra.GetPCIAddressForClaim(fakeMetadataReader{}, directClaim("claim-ref", "claim"), "claim-ref", "gpu")
			Expect(err).To(MatchError(`no metadata for claim "claim" request "gpu"`))
		})
	})

	Context("attribute extraction", func() {
		It("extracts a PCI address", func() {
			reader := directReader(newMetadata("gpu", pciDevice(pciAddress)))

			addr, err := dra.GetPCIAddressForClaim(reader, directClaim("claim-ref", "claim"), "claim-ref", "gpu")
			Expect(err).ToNot(HaveOccurred())
			Expect(addr).To(Equal(pciAddress))
		})

		It("extracts an mdev UUID", func() {
			uuid := "123e4567-e89b-12d3-a456-426614174000"
			reader := directReader(newMetadata("gpu", metadata.Device{
				Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
					dra.MDevUUIDAttribute: {StringValue: new(uuid)},
				},
			}))

			result, err := dra.GetMDevUUIDForClaim(reader, directClaim("claim-ref", "claim"), "claim-ref", "gpu")
			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(Equal(uuid))
		})

		DescribeTable("rejects unsupported metadata",
			func(md *metadata.DeviceMetadata, expectedError string) {
				_, err := dra.GetPCIAddressForClaim(directReader(md), directClaim("claim-ref", "claim"), "claim-ref", "gpu")
				Expect(err).To(MatchError(ContainSubstring(expectedError)))
			},
			Entry("missing request", newMetadata("other"), `request "gpu" not found in metadata for claim "claim-ref"`),
			Entry("no devices", newMetadata("gpu"), `request "gpu" has no devices`),
			Entry("multiple devices", newMetadata("gpu", metadata.Device{}, metadata.Device{}), "count > 1 is not supported"),
			Entry("missing PCI attribute", newMetadata("gpu", metadata.Device{}), "pciBusID not found"),
		)

		It("returns error when mdevUUID attribute is missing", func() {
			reader := directReader(newMetadata("gpu", metadata.Device{}))
			_, err := dra.GetMDevUUIDForClaim(reader, directClaim("claim-ref", "claim"), "claim-ref", "gpu")
			Expect(err).To(MatchError(ContainSubstring("mdevUUID not found")))
		})
	})
})
