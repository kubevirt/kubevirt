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

package virthandler

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/rhobs/operator-observability-toolkit/pkg/operatormetrics"
	"k8s.io/apimachinery/pkg/util/version"
	"libvirt.org/go/libvirtxml"
)

var (
	machineTypeMetrics = []operatormetrics.Metric{
		deprecatedMachineTypeMetric,
		machineTypeInfoMetric,
	}

	deprecatedMachineTypeMetric = operatormetrics.NewGaugeVec(
		operatormetrics.MetricOpts{
			Name: "kubevirt_node_deprecated_machine_types",
			Help: "List of deprecated machine types based on the capabilities of individual nodes, as detected by virt-handler.",
		},
		[]string{"machine_type", "node"},
	)
	machineTypeInfoMetric = operatormetrics.NewGaugeVec(
		operatormetrics.MetricOpts{
			Name: "kubevirt_node_machine_type_info",
			Help: "Machine types reported by virt-handler for each node, with deprecation status " +
				"and the latest non-deprecated canonical version per machine family.",
		},
		[]string{"machine_type", "node", "machine_family", "deprecated", "latest"},
	)

	// Keep a qualifier such as "rhel" in the family so each version series is compared separately.
	versionedMachineType = regexp.MustCompile(`^(.+-[[:alpha:]]*)(\d+\.\d+(?:\.\d+)?)$`)
)

func ReportDeprecatedMachineTypes(machines []libvirtxml.CapsGuestMachine, nodeName string) {
	for _, machine := range machines {
		if machine.Deprecated == "yes" {
			deprecatedMachineTypeMetric.WithLabelValues(machine.Name, nodeName).Set(1)
		}
	}
}

func reportMachineTypeInfo(machines []libvirtxml.CapsGuestMachine, nodeName string) {
	type machineTypeInfo struct {
		family     string
		deprecated bool
		version    *version.Version
	}

	inventory := make([]machineTypeInfo, len(machines))
	latestVersions := make(map[string]*version.Version)
	for i, machine := range machines {
		family, machineVersion := machineTypeFamilyAndVersion(machine.Name)
		info := machineTypeInfo{family: family, deprecated: machine.Deprecated == "yes"}
		if !info.deprecated && machine.Canonical == "" && machineVersion != nil {
			info.version = machineVersion
			if latestVersion := latestVersions[family]; latestVersion == nil || machineVersion.GreaterThan(latestVersion) {
				latestVersions[family] = machineVersion
			}
		}
		inventory[i] = info
	}

	for i, machine := range machines {
		info := inventory[i]
		latest := info.version != nil && info.version.EqualTo(latestVersions[info.family])
		machineTypeInfoMetric.WithLabelValues(
			machine.Name, nodeName, info.family, strconv.FormatBool(info.deprecated), strconv.FormatBool(latest),
		).Set(1)
	}
}

func machineTypeFamilyAndVersion(name string) (string, *version.Version) {
	matches := versionedMachineType.FindStringSubmatch(name)
	if matches == nil {
		return "", nil
	}

	machineVersion, err := version.ParseGeneric(matches[2])
	if err != nil {
		return "", nil
	}
	return strings.TrimSuffix(matches[1], "-"), machineVersion
}
