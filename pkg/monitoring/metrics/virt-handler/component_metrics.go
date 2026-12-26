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
	"kubevirt.io/client-go/log"
)

var virtHandlerNodeName string

func SetNodeName(name string) {
	virtHandlerNodeName = name
}

var (
	componentMetrics = []operatormetrics.Metric{
		virtHandlerReady,
		domainListErrors,
	}

	virtHandlerReady = operatormetrics.NewGauge(
		operatormetrics.MetricOpts{
			Name: "kubevirt_virt_handler_ready_status",
			Help: "Indication for a virt-handler that is ready to serve requests.",
		},
	)

	domainListErrors = operatormetrics.NewCounterVec(
		operatormetrics.MetricOpts{
			Name: "kubevirt_virt_handler_domain_list_errors_total",
			Help: "Total number of errors encountered while listing libvirt domains.",
		},
		[]string{"node"},
	)
)

func SetVirtHandlerReady() {
	virtHandlerReady.Set(1)
}

func SetVirtHandlerNotReady() {
	virtHandlerReady.Set(0)
}

func GetDomainListErrors() *operatormetrics.CounterVec {
	return domainListErrors
}

func IncDomainListErrors() {
	counter, err := domainListErrors.GetMetricWithLabelValues(virtHandlerNodeName)
	if err != nil {
		log.Log.Reason(err).Errorf("failed to get domain list errors counter for node %s", virtHandlerNodeName)
		return
	}
	counter.Inc()
}
