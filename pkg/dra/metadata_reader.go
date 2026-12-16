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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kubevirt.io/client-go/log"

	// TODO: Replace with k8s.io types when KEP-5304 is implemented in kubernetes
	"kubevirt.io/kubevirt/pkg/dra/metadata"
)

// KEP-5304 defines the in-container directory layout for DRA device metadata files.
// See: kubernetes/enhancements#5304, k8s.io/dynamic-resource-allocation/api/metadata
const (
	metadataBasePath             = "/var/run/kubernetes.io/dra-device-attributes"
	resourceClaimsSubdir         = "resourceclaims"
	resourceClaimTemplatesSubdir = "resourceclaimtemplates"
	metadataFileSuffix           = "-metadata.json"
)

// MetadataReader reads the KEP-5304 device metadata of one request of a
// ResourceClaim.
type MetadataReader interface {
	// ResourceClaimMetadata returns the metadata of a directly referenced
	// ResourceClaim, by its name.
	ResourceClaimMetadata(claimName, requestName string) (*metadata.DeviceMetadata, error)
	// ResourceClaimTemplateMetadata returns the metadata of a claim created
	// from a ResourceClaimTemplate, by its pod-local claim name.
	ResourceClaimTemplateMetadata(podClaimName, requestName string) (*metadata.DeviceMetadata, error)
}

// ContainerMetadataReader reads the metadata files that the kubelet mounts
// into the container under /var/run/kubernetes.io/dra-device-attributes.
type ContainerMetadataReader struct {
	// root is prepended to the container path. It is empty except in tests,
	// which point it at a temporary directory.
	root string
}

// ResourceClaimMetadata reads
// resourceclaims/{claimName}/{requestName}/{driverName}-metadata.json.
func (r ContainerMetadataReader) ResourceClaimMetadata(claimName, requestName string) (*metadata.DeviceMetadata, error) {
	return readMetadataFromDir(filepath.Join(r.root, metadataBasePath, resourceClaimsSubdir), claimName, requestName)
}

// ResourceClaimTemplateMetadata reads
// resourceclaimtemplates/{podClaimName}/{requestName}/{driverName}-metadata.json.
func (r ContainerMetadataReader) ResourceClaimTemplateMetadata(podClaimName, requestName string) (*metadata.DeviceMetadata, error) {
	return readMetadataFromDir(filepath.Join(r.root, metadataBasePath, resourceClaimTemplatesSubdir), podClaimName, requestName)
}

// readMetadataFromDir reads the single metadata file matching
// {basePath}/{claimName}/{requestName}/*-metadata.json.
// KubeVirt expects exactly one driver per request; multiple files indicate
// a count > 1 allocation across drivers which is not supported.
func readMetadataFromDir(basePath, claimName, requestName string) (*metadata.DeviceMetadata, error) {
	pattern := filepath.Join(basePath, claimName, requestName, "*"+metadataFileSuffix)
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("failed to glob metadata for claim %q request %q: %w", claimName, requestName, err)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("failed to read metadata for claim %q request %q: no files matching %s", claimName, requestName, pattern)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf(
			"found %d metadata files for claim %q request %q but KubeVirt only supports exactly one driver per request",
			len(matches),
			claimName,
			requestName,
		)
	}
	log.Log.Infof("Reading DRA device metadata file %s", matches[0])
	return readMetadataFile(matches[0])
}

// readMetadataFile reads a KEP-5304 metadata file. The file is a JSON stream
// containing the same data encoded once per API version (newest first).
// We iterate through the stream and decode the first object whose apiVersion
// we understand, skipping unknown versions so that a driver upgrade does not
// break older consumers.
func readMetadataFile(path string) (*metadata.DeviceMetadata, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening metadata file %q: %w", path, err)
	}
	defer f.Close()

	md, err := decodeMetadataFromStream(json.NewDecoder(f))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return md, nil
}

// decodeMetadataFromStream is a lightweight equivalent of
// devicemetadata.DecodeMetadataFromStream that iterates a JSON stream and
// returns the first object whose apiVersion is supported. Entries whose
// apiVersion is not supported by KubeVirt (e.g. a newer version written by an
// upgraded driver) are skipped silently. Any other failure is fatal.
func decodeMetadataFromStream(dec *json.Decoder) (*metadata.DeviceMetadata, error) {
	var unknownVersions []string
	for dec.More() {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("read object from metadata stream: %w", err)
		}

		var peek struct {
			APIVersion string `json:"apiVersion"`
		}
		if err := json.Unmarshal(raw, &peek); err != nil {
			return nil, fmt.Errorf("decode metadata object: %w", err)
		}
		if peek.APIVersion == "" {
			return nil, fmt.Errorf("decode metadata object: missing apiVersion")
		}

		if !metadata.IsSupportedAPIVersion(peek.APIVersion) {
			unknownVersions = append(unknownVersions, peek.APIVersion)
			continue
		}

		var md metadata.DeviceMetadata
		if err := json.Unmarshal(raw, &md); err != nil {
			return nil, fmt.Errorf("decode %s: %w", peek.APIVersion, err)
		}
		return &md, nil
	}
	if len(unknownVersions) == 0 {
		return nil, fmt.Errorf("no metadata objects found in stream")
	}
	return nil, fmt.Errorf("no compatible metadata version found in stream (unknown versions: %s)", strings.Join(unknownVersions, ", "))
}
