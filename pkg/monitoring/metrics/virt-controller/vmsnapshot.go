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

package virtcontroller

import (
	"github.com/rhobs/operator-observability-toolkit/pkg/operatormetrics"

	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
)

var (
	vmSnapshotCollector = operatormetrics.Collector{
		Metrics: []operatormetrics.Metric{
			VMSnapshotSucceededTimestamp,
		},
		CollectCallback: vmSnapshotCollectorCallback,
	}

	VMSnapshotSucceededTimestamp = operatormetrics.NewGaugeVec(
		operatormetrics.MetricOpts{
			Name: "kubevirt_vmsnapshot_succeeded_timestamp_seconds",
			Help: "Returns the timestamp of successful virtual machine snapshot.",
		},
		[]string{"name", "snapshot_name", "namespace"},
	)
)

func vmSnapshotCollectorCallback() []operatormetrics.CollectorResult {
	if stores.VMSnapshot == nil {
		return []operatormetrics.CollectorResult{}
	}

	cachedObjs := stores.VMSnapshot.List()
	if len(cachedObjs) == 0 {
		return []operatormetrics.CollectorResult{}
	}

	snapshots := make([]*snapshotv1.VirtualMachineSnapshot, 0, len(cachedObjs))
	for _, obj := range cachedObjs {
		snapshot, ok := obj.(*snapshotv1.VirtualMachineSnapshot)
		if !ok {
			continue
		}
		snapshots = append(snapshots, snapshot)
	}

	return reportVMSnapshotStats(snapshots)
}

// reportVMSnapshotStats builds the result set from the snapshots currently present
// in the informer store. Because the series are rebuilt on every scrape, snapshots
// that have been deleted simply stop being reported.
func reportVMSnapshotStats(snapshots []*snapshotv1.VirtualMachineSnapshot) []operatormetrics.CollectorResult {
	cr := []operatormetrics.CollectorResult{}

	for _, snapshot := range snapshots {
		if snapshot.Status == nil || snapshot.Status.Phase != snapshotv1.Succeeded {
			continue
		}

		if snapshot.Status.CreationTime == nil {
			continue
		}

		cr = append(cr, operatormetrics.CollectorResult{
			Metric: VMSnapshotSucceededTimestamp,
			Labels: []string{snapshot.Spec.Source.Name, snapshot.Name, snapshot.Namespace},
			Value:  float64(snapshot.Status.CreationTime.Unix()),
		})
	}

	return cr
}
