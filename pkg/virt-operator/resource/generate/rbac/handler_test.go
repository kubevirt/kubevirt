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

package rbac

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("handler role", func() {
	It("grants get, list, create, and patch on leases", func() {
		role := newHandlerRole("kubevirt")

		var verbs []string
		for _, rule := range role.Rules {
			if len(rule.Resources) == 1 && rule.Resources[0] == "leases" {
				Expect(rule.APIGroups).To(Equal([]string{"coordination.k8s.io"}))
				verbs = append(verbs, rule.Verbs...)
			}
		}
		Expect(verbs).To(ConsistOf("get", "list", "create", "patch"))
	})
})
