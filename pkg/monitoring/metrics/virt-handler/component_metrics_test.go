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
	io_prometheus_client "github.com/prometheus/client_model/go"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Domain list errors metric", func() {
	BeforeEach(func() {
		domainListErrors.Reset()
		SetNodeName("test-node")
	})

	It("should increment the counter for a node", func() {
		IncDomainListErrors()

		dto := &io_prometheus_client.Metric{}
		counter, err := domainListErrors.GetMetricWithLabelValues("test-node")
		Expect(err).ToNot(HaveOccurred())
		Expect(counter).ToNot(BeNil())
		Expect(counter.Write(dto)).To(Succeed())
		Expect(*dto.Counter.Value).To(Equal(1.0))
	})

	It("should accumulate counts across multiple errors", func() {
		IncDomainListErrors()
		IncDomainListErrors()
		IncDomainListErrors()

		dto := &io_prometheus_client.Metric{}
		counter, err := domainListErrors.GetMetricWithLabelValues("test-node")
		Expect(err).ToNot(HaveOccurred())
		Expect(counter).ToNot(BeNil())
		Expect(counter.Write(dto)).To(Succeed())
		Expect(*dto.Counter.Value).To(Equal(3.0))
	})

	It("should track different nodes independently", func() {
		SetNodeName("node-1")
		IncDomainListErrors()
		IncDomainListErrors()
		SetNodeName("node-2")
		IncDomainListErrors()

		dto1 := &io_prometheus_client.Metric{}
		counter1, err := domainListErrors.GetMetricWithLabelValues("node-1")
		Expect(err).ToNot(HaveOccurred())
		Expect(counter1).ToNot(BeNil())
		Expect(counter1.Write(dto1)).To(Succeed())
		Expect(*dto1.Counter.Value).To(Equal(2.0))

		dto2 := &io_prometheus_client.Metric{}
		counter2, err := domainListErrors.GetMetricWithLabelValues("node-2")
		Expect(err).ToNot(HaveOccurred())
		Expect(counter2).ToNot(BeNil())
		Expect(counter2.Write(dto2)).To(Succeed())
		Expect(*dto2.Counter.Value).To(Equal(1.0))
	})
})
