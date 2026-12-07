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
 * Copyright The KubeVirt Authors
 *
 */

package cache_test

import (
	"fmt"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	virtcache "kubevirt.io/kubevirt/tools/cache"
)

var _ = Describe("time defined cache", func() {

	getMockCalcFunc := func() func() (int, error) {
		mockValue := 0
		return func() (int, error) {
			mockValue++
			return mockValue, nil
		}
	}

	DescribeTable("should get new or cached value according to refresh duration", func(refreshDurationPassed bool) {
		minRefreshDuration := 123 * time.Second
		if refreshDurationPassed {
			minRefreshDuration = 0
		}
		cache, err := virtcache.NewTimeDefinedCache(minRefreshDuration, false, getMockCalcFunc())
		Expect(err).ToNot(HaveOccurred())
		value, err := cache.Get()
		Expect(err).ToNot(HaveOccurred())
		Expect(value).To(Equal(1))

		value, err = cache.Get()
		Expect(err).ToNot(HaveOccurred())

		if refreshDurationPassed {
			Expect(value).To(Equal(2))
		} else {
			Expect(value).To(Equal(1))
		}
	},
		Entry("should get the same value if the refresh duration has not passed", false),
		Entry("should get a new value if the refresh duration has passed", true),
	)

	It("should recalculate the value after reset even if the refresh duration has not passed", func() {
		cache, err := virtcache.NewTimeDefinedCache(123*time.Second, true, getMockCalcFunc())
		Expect(err).ToNot(HaveOccurred())

		value, err := cache.Get()
		Expect(err).ToNot(HaveOccurred())
		Expect(value).To(Equal(1))

		cache.Reset()

		value, err = cache.Get()
		Expect(err).ToNot(HaveOccurred())
		Expect(value).To(Equal(2))
	})

	It("should not return the old value after reset if re-calculation fails", func() {
		calls := 0
		cache, err := virtcache.NewTimeDefinedCache(123*time.Second, true, func() (int, error) {
			calls++
			if calls > 1 {
				return 0, fmt.Errorf("mock error")
			}
			return 42, nil
		})
		Expect(err).ToNot(HaveOccurred())

		value, err := cache.Get()
		Expect(err).ToNot(HaveOccurred())
		Expect(value).To(Equal(42))

		cache.Reset()

		value, err = cache.Get()
		Expect(err).To(HaveOccurred())
		Expect(value).To(BeZero())
	})

	It("should return an error if the re-calculation function is not set", func() {
		var dummyFunc func() (int, error)
		dummyFunc = nil

		_, err := virtcache.NewTimeDefinedCache(0, false, dummyFunc)
		Expect(err).To(HaveOccurred())
	})

	It("when multiple go routines get a value only one is recalculating and others get the same cached value", func() {
		firstCallBarrier := make(chan struct{})
		recalcFunctionCallsCount := int64(0)

		recalcFunc := func() (int, error) {
			atomic.AddInt64(&recalcFunctionCallsCount, 1)
			firstCallBarrier <- struct{}{}
			return int(recalcFunctionCallsCount), nil
		}

		cache, err := virtcache.NewTimeDefinedCache(time.Hour, true, recalcFunc)
		Expect(err).ToNot(HaveOccurred())

		const goroutineCount = 20
		getReturnValues := make(chan int)
		defer close(getReturnValues)
		getValueFromCache := func() {
			defer GinkgoRecover()
			ret, err := cache.Get()
			Expect(err).ShouldNot(HaveOccurred())
			getReturnValues <- ret
		}

		for i := 0; i < goroutineCount; i++ {
			go getValueFromCache()
		}

		Consistently(getReturnValues).Should(BeEmpty(), "all go routines should wait for the first one to finish")
		Eventually(firstCallBarrier).Should(Receive(), "first go routine should start re-calculating")

		var val int
		for _ = range goroutineCount {
			Eventually(getReturnValues).Should(Receive(&val), "Get() calls are expected to return the cached value")
			Expect(val).To(Equal(1))
		}
		Expect(getReturnValues).NotTo(Receive())
		Expect(firstCallBarrier).To(BeEmpty(), "ensure no other go routine called the re-calculation function")
	})

	Context("keep value updated", func() {
		It("should keep value updated if method is used", func() {
			By("creating a cache with a refresh duration")
			cache, err := virtcache.NewTimeDefinedCache(100*time.Millisecond, true, getMockCalcFunc())
			Expect(err).ToNot(HaveOccurred())

			By("using the KeepValueUpdated() method")
			stopChannel := make(chan struct{})
			err = cache.KeepValueUpdated(stopChannel)
			Expect(err).ToNot(HaveOccurred())

			By("ensuring the value is updated")
			time.Sleep(320 * time.Millisecond)
			value, err := cache.Get()
			Expect(err).ToNot(HaveOccurred())

			Expect(value).To(BeNumerically(">=", 3))

			By("stopping the value update")
			close(stopChannel)
			value, err = cache.Get()
			Expect(err).ToNot(HaveOccurred())

			By("ensuring the value is not updated anymore")
			time.Sleep(120 * time.Millisecond)
			newValue, err := cache.Get()
			Expect(err).ToNot(HaveOccurred())

			Expect(value + 1).To(Equal(newValue))
		})

		It("should return an error if the refresh duration is zero", func() {
			cache, err := virtcache.NewTimeDefinedCache(0, false, getMockCalcFunc())
			Expect(err).ToNot(HaveOccurred())

			stopChannel := make(chan struct{})
			err = cache.KeepValueUpdated(stopChannel)
			Expect(err).To(HaveOccurred(), "it should be illegal to use KeepValueUpdated() with a zero refresh duration")
		})
	})

	Context("get async", func() {
		It("should return the fresh value without re-calculating", func() {
			recalcCalls := int32(0)
			cache, err := virtcache.NewTimeDefinedCache(time.Hour, true, func() (int, error) {
				atomic.AddInt32(&recalcCalls, 1)
				return 42, nil
			})
			Expect(err).ToNot(HaveOccurred())

			cache.Set(7)

			value, err := cache.GetAsync()
			Expect(err).ToNot(HaveOccurred())
			Expect(value).To(Equal(7))
			Expect(atomic.LoadInt32(&recalcCalls)).To(BeZero())
		})

		It("should return an error while the value is calculated in the background", func() {
			release := make(chan struct{})
			cache, err := virtcache.NewTimeDefinedCache(time.Hour, true, func() (int, error) {
				<-release
				return 42, nil
			})
			Expect(err).ToNot(HaveOccurred())

			value, err := cache.GetAsync()
			Expect(err).To(HaveOccurred())
			Expect(value).To(BeZero())

			close(release)
			Eventually(func(g Gomega) {
				value, err := cache.GetAsync()
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(value).To(Equal(42))
			}).Should(Succeed())
		})

		It("should re-calculate only once while multiple callers get the value", func() {
			recalcCalls := int32(0)
			started := make(chan struct{})
			release := make(chan struct{})
			cache, err := virtcache.NewTimeDefinedCache(time.Hour, true, func() (int, error) {
				atomic.AddInt32(&recalcCalls, 1)
				started <- struct{}{}
				<-release
				return 42, nil
			})
			Expect(err).ToNot(HaveOccurred())

			for i := 0; i < 10; i++ {
				_, err := cache.GetAsync()
				Expect(err).To(HaveOccurred())
			}
			Eventually(started).Should(Receive(), "the background re-calculation should have started")
			Expect(atomic.LoadInt32(&recalcCalls)).To(Equal(int32(1)))

			close(release)
			Eventually(func(g Gomega) {
				value, err := cache.GetAsync()
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(value).To(Equal(42))
			}).Should(Succeed())
			Expect(atomic.LoadInt32(&recalcCalls)).To(Equal(int32(1)))
		})

		It("should serve the stale value while it is re-calculated in the background", func() {
			recalcCalls := int32(0)
			started := make(chan struct{})
			release := make(chan struct{})
			cache, err := virtcache.NewTimeDefinedCache(time.Nanosecond, true, func() (int, error) {
				atomic.AddInt32(&recalcCalls, 1)
				started <- struct{}{}
				<-release
				return 42, nil
			})
			Expect(err).ToNot(HaveOccurred())

			cache.Set(7)
			time.Sleep(10 * time.Millisecond)

			value, err := cache.GetAsync()
			Expect(err).ToNot(HaveOccurred())
			Expect(value).To(Equal(7))

			value, err = cache.GetAsync()
			Expect(err).ToNot(HaveOccurred())
			Expect(value).To(Equal(7))
			Eventually(started).Should(Receive(), "the background re-calculation should have started")
			Expect(atomic.LoadInt32(&recalcCalls)).To(Equal(int32(1)))

			close(release)
			Eventually(func(g Gomega) {
				value, err := cache.GetAsync()
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(value).To(Equal(42))
			}).Should(Succeed())
		})

		It("should drop the result of a re-calculation that started before a reset", func() {
			attempts := int32(0)
			release := make(chan struct{})
			cache, err := virtcache.NewTimeDefinedCache(time.Hour, true, func() (int, error) {
				if atomic.AddInt32(&attempts, 1) == 1 {
					<-release
					return 42, nil
				}
				return 0, fmt.Errorf("re-calculation failed")
			})
			Expect(err).ToNot(HaveOccurred())

			_, err = cache.GetAsync()
			Expect(err).To(HaveOccurred())

			cache.Reset()
			close(release)

			// The result calculated before the reset is dropped: the value
			// stays unavailable and a new re-calculation is started, which
			// fails and keeps the value empty.
			Consistently(func(g Gomega) {
				value, err := cache.GetAsync()
				g.Expect(err).To(HaveOccurred())
				g.Expect(value).To(BeZero())
			}).Should(Succeed())
			Expect(atomic.LoadInt32(&attempts)).To(BeNumerically(">=", 2))
		})
	})

	It("re-set a recalculation function", func() {
		cache, err := virtcache.NewTimeDefinedCache(0, false, getMockCalcFunc())
		Expect(err).ToNot(HaveOccurred())

		value, err := cache.Get()
		Expect(err).ToNot(HaveOccurred())
		Expect(value).To(Equal(1))

		const magicNumber = 42
		newFunc := func() (int, error) {
			return magicNumber, nil
		}
		cache.SetReCalcFunc(newFunc)

		value, err = cache.Get()
		Expect(err).ToNot(HaveOccurred())
		Expect(value).To(Equal(magicNumber))
	})

})
