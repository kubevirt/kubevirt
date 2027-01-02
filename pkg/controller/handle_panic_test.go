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

package controller_test

import (
	"bytes"
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/controller"
)

var _ = Describe("HandlePanic", func() {
	It("should log a readable stack trace", func() {
		output := &bytes.Buffer{}
		log.Log.SetIOWriter(output)
		DeferCleanup(func() {
			log.Log.SetIOWriter(GinkgoWriter)
		})

		func() {
			defer controller.HandlePanic()
			panic("boom")
		}()

		entry := map[string]any{}
		Expect(json.Unmarshal(output.Bytes(), &entry)).To(Succeed())
		Expect(entry).To(HaveKeyWithValue("msg", "boom"))
		Expect(entry).To(HaveKeyWithValue("stacktrace", ContainSubstring("goroutine")))
	})
})
