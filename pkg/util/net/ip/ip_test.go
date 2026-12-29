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

package ip_test

import (
	"net"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"kubevirt.io/client-go/testutils"

	"kubevirt.io/kubevirt/pkg/util/net/ip"
)

func TestIp(t *testing.T) {
	testutils.KubeVirtTestSuiteSetup(t)
}

var _ = Describe("IP utils test", func() {
	Context("IsLoopbackAddress", func() {
		It("should detect IPv4 loopback address", func() {
			result := ip.IsLoopbackAddress(ip.IPv4Loopback)
			Expect(result).To(BeTrue())
		})

		It("should detect IPv4 non loopback address", func() {
			result := ip.IsLoopbackAddress("128.0.0.1")
			Expect(result).To(BeFalse())
		})

		It("should detect IPv6 loopback address", func() {
			result := ip.IsLoopbackAddress(net.IPv6loopback.String())
			Expect(result).To(BeTrue())
		})

		It("should detect IPv6 non loopback address", func() {
			result := ip.IsLoopbackAddress("fd00:10:244:0:1::e")
			Expect(result).To(BeFalse())
		})
	})

	Context("NormalizeIPAddress", func() {
		It("should not normalize IPv4 address", func() {
			address := ip.NormalizeIPAddress(ip.IPv4Loopback)
			Expect(address).To(Equal(ip.IPv4Loopback))
		})

		It("should normalize non normalized IPv6 address", func() {
			address := ip.NormalizeIPAddress("fd00:10:244:0:1::e")
			Expect(address).To(Equal("[fd00:10:244:0:1::e]"))
		})

		It("should keep normalized IPv6 address", func() {
			address := ip.NormalizeIPAddress("[fd00:10:244:0:1::e]")
			Expect(address).To(Equal("[fd00:10:244:0:1::e]"))
		})

		It("should keep invalid IPv6 address unchanged", func() {
			address := ip.NormalizeIPAddress("::x")
			Expect(address).To(Equal("::x"))
		})
	})
})
