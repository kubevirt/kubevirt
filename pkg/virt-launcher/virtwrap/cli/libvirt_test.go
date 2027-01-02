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

package cli

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli/lv"
)

var _ = Describe("domain state helpers", func() {
	It("treats shutoff and crashed as down", func() {
		Expect(IsDown(lv.DOMAIN_SHUTOFF)).To(BeTrue())
		Expect(IsDown(lv.DOMAIN_CRASHED)).To(BeTrue())
		Expect(IsDown(lv.DOMAIN_RUNNING)).To(BeFalse())
	})

	It("recognizes the paused state", func() {
		Expect(IsPaused(lv.DOMAIN_PAUSED)).To(BeTrue())
		Expect(IsPaused(lv.DOMAIN_RUNNING)).To(BeFalse())
	})
})
