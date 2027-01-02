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

package virthandler

import (
	"github.com/rhobs/operator-observability-toolkit/pkg/operatormetrics"
	"k8s.io/client-go/tools/cache"
	"libvirt.org/go/libvirtxml"

	"kubevirt.io/kubevirt/pkg/monitoring/metrics/common/client"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/common/vmisync"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/common/workqueue"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler/domainstats"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler/gpuinfo"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler/migrationdomainstats"
)

// SetupMetrics wires up the virt-handler metrics. dirtyRateEnabled reports
// whether continuous dirty rate collection is enabled; it is consulted on
// every scrape, and a nil value disables the collection.
func SetupMetrics(
	nodeName string, maxRequestsInFlight int,
	sourceVMIInformer, globalVMIInformer cache.SharedIndexInformer, domainInformer cache.SharedInformer,
	machines []libvirtxml.CapsGuestMachine, dirtyRateEnabled func() bool,
) error {
	if err := workqueue.SetupMetrics(); err != nil {
		return err
	}

	if err := client.SetupMetrics(); err != nil {
		return err
	}

	if err := vmisync.SetupMetrics(); err != nil {
		return err
	}

	metricsToRegister := [][]operatormetrics.Metric{componentMetrics, versionMetrics, machineTypeMetrics, guestPanicMetrics}

	if err := operatormetrics.RegisterMetrics(metricsToRegister...); err != nil {
		return err
	}
	SetVersionInfo()
	SetNodeName(nodeName)
	ReportDeprecatedMachineTypes(machines, nodeName)
	reportMachineTypeInfo(machines, nodeName)

	domainstats.SetupDomainStatsCollector(maxRequestsInFlight, sourceVMIInformer, dirtyRateEnabled)
	gpuinfo.Setup(nodeName, sourceVMIInformer)

	if err := migrationdomainstats.SetupMigrationStatsCollector(nodeName, sourceVMIInformer, globalVMIInformer, domainInformer); err != nil {
		return err
	}

	return operatormetrics.RegisterCollector(
		domainstats.Collector,
		domainstats.DomainDirtyRateStatsCollector,
		migrationdomainstats.MigrationStatsCollector,
		gpuinfo.Collector,
	)
}

func ListMetrics() []operatormetrics.Metric {
	return operatormetrics.ListMetrics()
}
