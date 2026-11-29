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
	ioprometheusclient "github.com/prometheus/client_model/go"
	"github.com/rhobs/operator-observability-toolkit/pkg/operatormetrics"
)

var (
	heartbeatMetrics = []operatormetrics.Metric{
		heartbeatNodePatchesTotal,
		heartbeatLeaseRenewalsTotal,
	}

	heartbeatNodePatchesTotal = operatormetrics.NewCounter(
		operatormetrics.MetricOpts{
			Name: "kubevirt_heartbeat_node_patches_total",
			Help: "Total number of successful Node patches sent by the virt-handler heartbeat, including shutdown.",
		},
	)

	// heartbeatLeaseRenewalsTotal is registered before the Lease writer exists.
	// A CounterVec has no series until the first observation, so do not increment
	// it with a zero value. The HeartbeatLease writer will count result=success
	// and result=error.
	heartbeatLeaseRenewalsTotal = operatormetrics.NewCounterVec(
		operatormetrics.MetricOpts{
			Name: "kubevirt_heartbeat_lease_renewals_total",
			Help: "Total virt-handler heartbeat Lease renew attempts, partitioned by result (success or error).",
		},
		[]string{"result"},
	)
)

func IncHeartbeatNodePatch() {
	heartbeatNodePatchesTotal.Inc()
}

func GetHeartbeatNodePatchCount() (float64, error) {
	dto := &ioprometheusclient.Metric{}
	if err := heartbeatNodePatchesTotal.Write(dto); err != nil {
		return 0, err
	}
	return dto.GetCounter().GetValue(), nil
}
