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

const (
	HeartbeatLeaseRenewalSuccess = "success"
	HeartbeatLeaseRenewalError   = "error"
)

var (
	heartbeatLeaseMetrics = []operatormetrics.Metric{
		heartbeatLeaseRenewalsTotal,
	}

	heartbeatLeaseRenewalsTotal = operatormetrics.NewCounterVec(
		operatormetrics.MetricOpts{
			Name: "kubevirt_heartbeat_lease_renewals_total",
			Help: "Total virt-handler heartbeat Lease renew attempts, partitioned by result (success or error).",
		},
		[]string{"result"},
	)
)

// initHeartbeatLeaseRenewalSeries creates the closed label set. A CounterVec
// exports nothing until a label value is observed, and the monitoring lane
// requires every registered metric to be present. Gate-off handlers stay at zero.
func initHeartbeatLeaseRenewalSeries() {
	heartbeatLeaseRenewalsTotal.WithLabelValues(HeartbeatLeaseRenewalSuccess).Add(0)
	heartbeatLeaseRenewalsTotal.WithLabelValues(HeartbeatLeaseRenewalError).Add(0)
}

func IncHeartbeatLeaseRenewal(result string) {
	heartbeatLeaseRenewalsTotal.WithLabelValues(result).Inc()
}

func GetHeartbeatLeaseRenewalCount(result string) (float64, error) {
	metric, err := heartbeatLeaseRenewalsTotal.GetMetricWithLabelValues(result)
	if err != nil {
		return 0, err
	}
	dto := &ioprometheusclient.Metric{}
	if err := metric.Write(dto); err != nil {
		return 0, err
	}
	return dto.GetCounter().GetValue(), nil
}
