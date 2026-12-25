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

package metadata

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("SafeData", func() {

	Context("Load", func() {
		It("should return zero value and false when data is not initialized", func() {
			data := &SafeData[string]{}

			value, initialized := data.Load()

			Expect(value).To(Equal(""))
			Expect(initialized).To(BeFalse())
		})

		It("should return stored data and true when initialized", func() {
			data := &SafeData[string]{}
			data.Set("hello")

			value, initialized := data.Load()

			Expect(value).To(Equal("hello"))
			Expect(initialized).To(BeTrue())
		})
	})

	Context("Set", func() {
		It("should update data and mark it as initialized", func() {
			data := &SafeData[string]{}

			data.Set("hello")

			value, initialized := data.Load()

			Expect(value).To(Equal("hello"))
			Expect(initialized).To(BeTrue())
		})

		It("should not send a notification", func() {
			notifications := make(chan struct{}, 1)
			data := &SafeData[string]{
				dirtyChannel: notifications,
			}

			data.Set("hello")

			Expect(notifications).To(BeEmpty())
		})
	})

	Context("Store", func() {
		It("should update data, initialize it and send a notification", func() {
			notifications := make(chan struct{}, 1)
			data := &SafeData[string]{
				dirtyChannel: notifications,
			}

			data.Store("hello")

			value, initialized := data.Load()

			Expect(value).To(Equal("hello"))
			Expect(initialized).To(BeTrue())
			Expect(notifications).To(HaveLen(1))
		})

		It("should not block when the notification channel is full", func() {
			notifications := make(chan struct{}, 1)
			notifications <- struct{}{}

			data := &SafeData[string]{
				dirtyChannel: notifications,
			}

			data.Store("hello")

			value, initialized := data.Load()

			Expect(value).To(Equal("hello"))
			Expect(initialized).To(BeTrue())
			Expect(notifications).To(HaveLen(1))
		})

		It("should work without a notification channel", func() {
			data := &SafeData[string]{}

			data.Store("hello")

			value, initialized := data.Load()

			Expect(value).To(Equal("hello"))
			Expect(initialized).To(BeTrue())
		})
	})

	Context("WithSafeBlock", func() {
		It("should provide the current data and initialization status", func() {
			data := &SafeData[string]{}
			data.Set("hello")

			var receivedValue string
			var receivedInitialized bool

			data.WithSafeBlock(func(value *string, initialized bool) {
				receivedValue = *value
				receivedInitialized = initialized
			})

			Expect(receivedValue).To(Equal("hello"))
			Expect(receivedInitialized).To(BeTrue())
		})

		It("should mark data as initialized even when it is not changed", func() {
			data := &SafeData[string]{}

			data.WithSafeBlock(func(value *string, initialized bool) {
				Expect(initialized).To(BeFalse())
				Expect(*value).To(Equal(""))
			})

			_, initialized := data.Load()
			Expect(initialized).To(BeTrue())
		})

		It("should notify when data changes", func() {
			notifications := make(chan struct{}, 1)
			data := &SafeData[string]{
				dirtyChannel: notifications,
			}

			data.WithSafeBlock(func(value *string, initialized bool) {
				*value = "hello"
			})

			value, initialized := data.Load()

			Expect(value).To(Equal("hello"))
			Expect(initialized).To(BeTrue())
			Expect(notifications).To(HaveLen(1))
		})

		It("should not notify when data remains unchanged", func() {
			notifications := make(chan struct{}, 1)
			data := &SafeData[string]{
				dirtyChannel: notifications,
			}
			data.Set("hello")

			data.WithSafeBlock(func(value *string, initialized bool) {
				Expect(*value).To(Equal("hello"))
			})

			Expect(notifications).To(BeEmpty())
		})

		It("should not block when the notification channel is full", func() {
			notifications := make(chan struct{}, 1)
			notifications <- struct{}{}

			data := &SafeData[string]{
				dirtyChannel: notifications,
			}

			data.WithSafeBlock(func(value *string, initialized bool) {
				*value = "hello"
			})

			Expect(notifications).To(HaveLen(1))
		})
	})

	Context("String", func() {
		It("should return the string representation of the stored data", func() {
			data := &SafeData[string]{}
			data.Set("hello")

			Expect(data.String()).To(Equal("hello"))
		})

		It("should return the string representation of a zero value", func() {
			data := &SafeData[int]{}

			Expect(data.String()).To(Equal("0"))
		})
	})
})
