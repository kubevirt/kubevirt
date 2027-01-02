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

package domainstats

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k6tv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/api"

	"kubevirt.io/kubevirt/pkg/monitoring/metrics/testing"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler/collector"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/stats"
)

var _ = Describe("dirty rate metrics", func() {
	Context("on Collect", func() {
		var (
			vmiStats  *VirtualMachineInstanceStats
			vmiReport *VirtualMachineInstanceReport
		)

		BeforeEach(func() {
			vmiStats = &VirtualMachineInstanceStats{
				DomainStats: &stats.DomainStats{
					DirtyRate: &stats.DomainStatsDirtyRate{
						MegabytesPerSecondSet: true,
						MegabytesPerSecond:    54,
					},
				},
			}

			vmiReport = newVirtualMachineInstanceReport(api.NewMinimalVMI("test-vmi"), vmiStats)
		})

		It("should collect kubevirt_vmi_dirty_rate_bytes_per_second metrics values", func() {
			const expectedValue = 54.0 * 1024 * 1024
			crs := dirtyRateMetrics{}.Collect(vmiReport)
			Expect(crs).To(ContainElement(testing.GomegaContainsCollectorResultMatcher(dirtyRateBytesPerSecond, expectedValue)))
		})

		It("result should be empty if stat not populated or set is false", func() {
			vmiStats.DomainStats.DirtyRate = &stats.DomainStatsDirtyRate{
				MegabytesPerSecondSet: false,
			}
			crs := dirtyRateMetrics{}.Collect(vmiReport)
			Expect(crs).To(BeEmpty())
		})
	})

	Context("dirty rate collector filtering", func() {
		optedIn := func(name string) *k6tv1.VirtualMachineInstance {
			vmi := api.NewMinimalVMI(name)
			if vmi.Annotations == nil {
				vmi.Annotations = map[string]string{}
			}
			vmi.Annotations[k6tv1.ContinuousDirtyRateMetricAnnotation] = "true"
			return vmi
		}

		It("should only collect from running, non-migrating, opted-in VMIs", func() {
			running := optedIn("running")
			running.Status.Phase = k6tv1.Running

			scheduled := optedIn("scheduled")
			scheduled.Status.Phase = k6tv1.Scheduled

			migrating := optedIn("migrating")
			migrating.Status.Phase = k6tv1.Running
			now := metav1.Now()
			migrating.Status.MigrationState = &k6tv1.VirtualMachineInstanceMigrationState{StartTimestamp: &now}

			optedOut := api.NewMinimalVMI("opted-out")
			optedOut.Status.Phase = k6tv1.Running

			rc := &recCollector{}
			execDomainDirtyRateStatsCollector(rc,
				[]*k6tv1.VirtualMachineInstance{running, scheduled, migrating, optedOut})
			Expect(rc.collected).To(ConsistOf(HaveField("Name", "running")))
		})

		DescribeTable("should not collect from a running VMI whose opt-in annotation is",
			func(value string) {
				vmi := api.NewMinimalVMI("vmi")
				vmi.Status.Phase = k6tv1.Running
				vmi.Annotations = map[string]string{k6tv1.ContinuousDirtyRateMetricAnnotation: value}

				rc := &recCollector{}
				execDomainDirtyRateStatsCollector(rc, []*k6tv1.VirtualMachineInstance{vmi})
				Expect(rc.collected).To(BeEmpty())
			},
			Entry("false", "false"),
			Entry("empty", ""),
			Entry("any other value", "yes"),
		)
	})
})

type recCollector struct {
	collector.Collector
	collected []*k6tv1.VirtualMachineInstance
}

func (rc *recCollector) Collect(vmis []*k6tv1.VirtualMachineInstance, scraper collector.MetricsScraper, _ time.Duration) ([]string, bool) {
	rc.collected = vmis
	scraper.Complete()
	return nil, true
}
