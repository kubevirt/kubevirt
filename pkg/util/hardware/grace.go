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

package hardware

import (
	"encoding/json"
	"fmt"
	"strings"

	v1 "kubevirt.io/api/core/v1"
)

const (
	nvidiaPCIVendorID          = "10DE"
	nvidiaGraceGPUDeviceID2342 = "2342"
	nvidiaGraceGPUDeviceID2348 = "2348"
	nvidiaGraceGPUDeviceID2941 = "2941"
	nvidiaGraceGPUDeviceID31A1 = "31A1"
	nvidiaGraceGPUDeviceID31C2 = "31C2"
	nvidiaGraceGPUDeviceID31C3 = "31C3"
	nvidiaVeraGPUDeviceID3041  = "3041"
	nvidiaVeraGPUDeviceID307F  = "307F"
)

var nvidiaGraceGPUDeviceIDs = map[string]struct{}{
	nvidiaGraceGPUDeviceID2342: {},
	nvidiaGraceGPUDeviceID2348: {},
	nvidiaGraceGPUDeviceID2941: {},
	nvidiaGraceGPUDeviceID31A1: {},
	nvidiaGraceGPUDeviceID31C2: {},
	nvidiaGraceGPUDeviceID31C3: {},
	nvidiaVeraGPUDeviceID3041:  {},
	nvidiaVeraGPUDeviceID307F:  {},
}

type PCIVendorSelector struct {
	VendorID string
	DeviceID string
}

func IsNVIDIAGraceGPU(vendorID, deviceID string) bool {
	if NormalizePCIID(vendorID) != nvidiaPCIVendorID {
		return false
	}
	_, ok := nvidiaGraceGPUDeviceIDs[NormalizePCIID(deviceID)]
	return ok
}

func IsNVIDIAPCIVendor(vendorID string) bool {
	return NormalizePCIID(vendorID) == nvidiaPCIVendorID
}

func IsNVIDIAGracePCIVendorSelector(selector string) bool {
	parsedSelector, ok := ParsePCIVendorSelector(selector)
	if !ok {
		return false
	}
	return IsNVIDIAGraceGPU(parsedSelector.VendorID, parsedSelector.DeviceID)
}

func IsAmbiguousNVIDIAPCIVendorSelector(selector string) bool {
	parsedSelector, ok := ParsePCIVendorSelector(selector)
	if !ok {
		return false
	}
	return IsNVIDIAPCIVendor(parsedSelector.VendorID) && parsedSelector.DeviceID == "*"
}

func ParsePCIVendorSelector(selector string) (PCIVendorSelector, bool) {
	parts := strings.Split(selector, ":")
	if len(parts) != 2 {
		return PCIVendorSelector{}, false
	}

	parsedSelector := PCIVendorSelector{
		VendorID: NormalizePCIID(parts[0]),
		DeviceID: NormalizePCIID(parts[1]),
	}
	if !isHexPCIID(parsedSelector.VendorID) {
		return PCIVendorSelector{}, false
	}
	if parsedSelector.DeviceID != "*" && !isHexPCIID(parsedSelector.DeviceID) {
		return PCIVendorSelector{}, false
	}
	return parsedSelector, true
}

func isHexPCIID(id string) bool {
	if len(id) != 4 {
		return false
	}
	for _, char := range id {
		if !strings.ContainsRune("0123456789ABCDEF", char) {
			return false
		}
	}
	return true
}

// GracePCIDeviceIDs classifies devices against the built-in Grace IDs and an
// immutable snapshot of administrator-configured additional vendor/device pairs.
// Its zero value recognizes the built-in IDs only.
type GracePCIDeviceIDs struct {
	additional map[PCIVendorSelector]struct{}
}

// NewGracePCIDeviceIDs validates exact hexadecimal vendor:device pairs and
// rejects duplicates, including IDs already in the built-in Grace table.
// Classification does not establish device compatibility or replace platform,
// permitted-device, or assigned-device verification.
func NewGracePCIDeviceIDs(additionalIDs []string) (GracePCIDeviceIDs, error) {
	return newGracePCIDeviceIDs(additionalIDs, true)
}

// GracePCIDeviceIDsForRuntime tolerates a previously configured ID becoming a
// built-in ID after an upgrade. New CR updates still reject redundant IDs.
func GracePCIDeviceIDsForRuntime(additionalIDs []string) (GracePCIDeviceIDs, error) {
	return newGracePCIDeviceIDs(additionalIDs, false)
}

func newGracePCIDeviceIDs(additionalIDs []string, rejectBuiltins bool) (GracePCIDeviceIDs, error) {
	ids := GracePCIDeviceIDs{additional: make(map[PCIVendorSelector]struct{}, len(additionalIDs))}
	for index, id := range additionalIDs {
		// Configuration accepts only exact pairs; the runtime selector parser
		// also accepts prefixes, whitespace and wildcards for other callers.
		if len(id) != 9 || id[4] != ':' || !isHexPCIID(strings.ToUpper(id[:4])) || !isHexPCIID(strings.ToUpper(id[5:])) {
			return GracePCIDeviceIDs{}, fmt.Errorf("additionalPCIDeviceIDs[%d]: %q must be an exact hexadecimal vendor:device pair", index, id)
		}
		selector := PCIVendorSelector{VendorID: strings.ToUpper(id[:4]), DeviceID: strings.ToUpper(id[5:])}
		if IsNVIDIAGraceGPU(selector.VendorID, selector.DeviceID) {
			if !rejectBuiltins {
				continue
			}
			return GracePCIDeviceIDs{}, fmt.Errorf("additionalPCIDeviceIDs[%d]: %q is already a built-in Grace device", index, id)
		}
		if _, exists := ids.additional[selector]; exists {
			return GracePCIDeviceIDs{}, fmt.Errorf("additionalPCIDeviceIDs[%d]: %q duplicates an additional PCI device ID", index, id)
		}
		ids.additional[selector] = struct{}{}
	}
	return ids, nil
}

// Contains accepts the same normalized PCI identity format as sysfs readers.
func (ids GracePCIDeviceIDs) Contains(vendorID, deviceID string) bool {
	if IsNVIDIAGraceGPU(vendorID, deviceID) {
		return true
	}
	_, exists := ids.additional[PCIVendorSelector{VendorID: NormalizePCIID(vendorID), DeviceID: NormalizePCIID(deviceID)}]
	return exists
}

// MatchesSelector classifies an exact permitted-host-device selector. Additional
// IDs never turn a wildcard resource into an exact Grace device request.
func (ids GracePCIDeviceIDs) MatchesSelector(selector string) bool {
	parsed, ok := ParsePCIVendorSelector(selector)
	return ok && ids.Contains(parsed.VendorID, parsed.DeviceID)
}

// IsAmbiguousSelector identifies wildcard selectors that could allocate a
// built-in or configured Grace device without an exact classification.
func (ids GracePCIDeviceIDs) IsAmbiguousSelector(selector string) bool {
	parsed, ok := ParsePCIVendorSelector(selector)
	if !ok || parsed.DeviceID != "*" {
		return false
	}
	if IsNVIDIAPCIVendor(parsed.VendorID) {
		return true
	}
	for additional := range ids.additional {
		if additional.VendorID == parsed.VendorID {
			return true
		}
	}
	return false
}

// AdditionalGraceDeviceRequests records only the aliases/selectors whose
// classification depends on additional IDs. It never enables unpermitted devices.
func AdditionalGraceDeviceRequests(vmi *v1.VirtualMachineInstance, config *v1.KubeVirtConfiguration) (map[string]string, error) {
	var additional []string
	if config.GraceIOVirtualization != nil {
		additional = config.GraceIOVirtualization.AdditionalPCIDeviceIDs
	}
	ids, err := GracePCIDeviceIDsForRuntime(additional)
	if err != nil {
		return nil, err
	}
	resources := map[string]string{}
	selectors := map[string]map[string]struct{}{}
	if config.PermittedHostDevices != nil {
		for _, device := range config.PermittedHostDevices.PciHostDevices {
			parsed, ok := ParsePCIVendorSelector(device.PCIVendorSelector)
			if selectors[device.ResourceName] == nil {
				selectors[device.ResourceName] = map[string]struct{}{}
			}
			identity := device.PCIVendorSelector
			if ok {
				identity = parsed.VendorID + ":" + parsed.DeviceID
			}
			selectors[device.ResourceName][identity] = struct{}{}
			if ok && ids.MatchesSelector(device.PCIVendorSelector) && !IsNVIDIAGraceGPU(parsed.VendorID, parsed.DeviceID) {
				resources[device.ResourceName] = parsed.VendorID + ":" + parsed.DeviceID
			}
		}
	}
	requests := map[string]string{}
	for _, device := range vmi.Spec.Domain.Devices.GPUs {
		if id, ok := resources[device.DeviceName]; ok {
			if len(selectors[device.DeviceName]) != 1 {
				return nil, fmt.Errorf("configurable Grace resource %q must map to one exact PCI identity", device.DeviceName)
			}
			requests["gpu-"+device.Name] = id
		}
	}
	for _, device := range vmi.Spec.Domain.Devices.HostDevices {
		if id, ok := resources[device.DeviceName]; ok {
			if len(selectors[device.DeviceName]) != 1 {
				return nil, fmt.Errorf("configurable Grace resource %q must map to one exact PCI identity", device.DeviceName)
			}
			requests["hostdevice-"+device.Name] = id
		}
	}
	return requests, nil
}

// GraceAdditionalDeviceRequests reads the immutable admission expectation. This
// does not carry the cluster ID set and cannot override launch-time checks.
func GraceAdditionalDeviceRequests(vmi *v1.VirtualMachineInstance) (map[string]string, error) {
	value, exists := vmi.Annotations[v1.GraceAdditionalDeviceAliasesAnnotation]
	if !exists {
		return nil, nil
	}
	var requests map[string]string
	if err := json.Unmarshal([]byte(value), &requests); err != nil || len(requests) == 0 {
		return nil, fmt.Errorf("invalid %s annotation", v1.GraceAdditionalDeviceAliasesAnnotation)
	}
	aliases := map[string]bool{}
	for _, device := range vmi.Spec.Domain.Devices.GPUs {
		aliases["gpu-"+device.Name] = true
	}
	for _, device := range vmi.Spec.Domain.Devices.HostDevices {
		aliases["hostdevice-"+device.Name] = true
	}
	for alias, id := range requests {
		parsed, ok := ParsePCIVendorSelector(id)
		if !aliases[alias] || !ok || len(id) != 9 || !isHexPCIID(parsed.DeviceID) {
			return nil, fmt.Errorf("invalid Grace device expectation for alias %q", alias)
		}
	}
	return requests, nil
}
