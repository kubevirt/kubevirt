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
package ip

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("getIPZeroAddress", func() {
	It("returns the IPv4 zero address when IPv6 is disabled", func() {
		Expect(getIPZeroAddress(true)).To(Equal("0.0.0.0"))
	})

	It("returns the IPv6 zero address when IPv6 is enabled", func() {
		Expect(getIPZeroAddress(false)).To(Equal("::"))
	})
})
