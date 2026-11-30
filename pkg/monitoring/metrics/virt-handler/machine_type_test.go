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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
	"libvirt.org/go/libvirtxml"
)

var _ = Describe("Machine type metrics", func() {
	BeforeEach(func() {
		deprecatedMachineTypeMetric.Reset()
	})

	It("publishes the legacy metric only for explicitly deprecated machine types", func() {
		machines := []libvirtxml.CapsGuestMachine{
			{Name: "pc-q35-8.2", Deprecated: "yes"},
			{Name: "pc-q35-9.0", Deprecated: "no"},
			{Name: "pc-q35-9.1"},
		}

		ReportDeprecatedMachineTypes(machines, "test-node")

		Expect(scrapeMachineTypeSamples(deprecatedMachineTypeMetric)).To(ConsistOf(
			`kubevirt_node_deprecated_machine_types{machine_type="pc-q35-8.2",node="test-node"} 1`,
		))
	})
})

func scrapeMachineTypeSamples(collector prometheus.Collector) []string {
	registry := prometheus.NewPedanticRegistry()
	Expect(registry.Register(collector)).To(Succeed())
	families, err := registry.Gather()
	Expect(err).ToNot(HaveOccurred())

	var exposition strings.Builder
	for _, family := range families {
		_, err := expfmt.MetricFamilyToText(&exposition, family)
		Expect(err).ToNot(HaveOccurred())
	}

	var samples []string
	for line := range strings.SplitSeq(exposition.String(), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			samples = append(samples, line)
		}
	}
	return samples
}
