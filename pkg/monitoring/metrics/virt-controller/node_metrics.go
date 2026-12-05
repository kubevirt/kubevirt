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
	ioprometheusclient "github.com/prometheus/client_model/go"
	"github.com/rhobs/operator-observability-toolkit/pkg/operatormetrics"
)

var (
	nodeMetrics = []operatormetrics.Metric{
		nodeUnresponsiveTotal,
	}

	nodeUnresponsiveTotal = operatormetrics.NewCounter(
		operatormetrics.MetricOpts{
			Name: "kubevirt_node_unresponsive_total",
			Help: "Total number of times a node became unresponsive. Incremented once per transition into the unresponsive state.",
		},
	)
)

func IncNodeUnresponsive() {
	nodeUnresponsiveTotal.Inc()
}

func GetNodeUnresponsiveCount() (float64, error) {
	dto := &ioprometheusclient.Metric{}
	if err := nodeUnresponsiveTotal.Write(dto); err != nil {
		return 0, err
	}
	return dto.GetCounter().GetValue(), nil
}
