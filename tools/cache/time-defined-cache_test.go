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

	Context("error backoff", func() {
		const (
			goodValue      = 42
			recoveredValue = 73
			backoffBase    = 100 * time.Millisecond
		)

		var (
			calls     int
			recovered bool
		)

		recalcFunc := func() (int, error) {
			calls++
			switch {
			case calls == 1:
				return goodValue, nil
			case recovered:
				return recoveredValue, nil
			default:
				return 0, fmt.Errorf("mock error")
			}
		}

		BeforeEach(func() {
			calls, recovered = 0, false
		})

		newCache := func(minRefreshDuration, base, maxBackoff time.Duration) *virtcache.TimeDefinedCache[int] {
			cache, err := virtcache.NewTimeDefinedCache(minRefreshDuration, true, recalcFunc, virtcache.WithErrorBackoff(base, maxBackoff))
			Expect(err).ToNot(HaveOccurred())

			return cache
		}

		It("should serve the last successful value alongside the cached error without re-calculating", func() {
			cache := newCache(0, time.Hour, time.Hour)

			value, err := cache.Get()
			Expect(err).ToNot(HaveOccurred())
			Expect(value).To(Equal(goodValue))

			for range 3 {
				value, err = cache.Get()
				Expect(err).To(HaveOccurred(), "the failure is expected to stay visible to the caller")
				Expect(value).To(Equal(goodValue), "the last successful value is expected to be served alongside the error")
			}
			Expect(calls).To(Equal(2), "only the first of the failing Get() calls is expected to be re-calculated")
		})

		It("should double the backoff for every consecutive failure", func() {
			cache := newCache(0, backoffBase, time.Hour)

			_, err := cache.Get()
			Expect(err).ToNot(HaveOccurred())

			start := time.Now()
			Eventually(func() int {
				_, _ = cache.Get()
				return calls
			}).WithTimeout(10*time.Second).WithPolling(time.Millisecond).Should(Equal(4), "the first call succeeded, so the three after it are failures")

			Expect(time.Since(start)).To(BeNumerically(">=", 3*backoffBase), "consecutive failures are expected to be cached for longer and longer")
		})

		It("should clear the backoff once the re-calculation succeeds again", func() {
			cache := newCache(10*time.Millisecond, backoffBase, backoffBase)

			_, err := cache.Get()
			Expect(err).ToNot(HaveOccurred())

			By("letting the refresh duration elapse so that the next re-calculation fails")
			Eventually(func() error {
				_, err := cache.Get()
				return err
			}).WithTimeout(10 * time.Second).WithPolling(time.Millisecond).Should(HaveOccurred())

			By("recovering once the backoff elapsed")
			recovered = true
			Eventually(cache.Get).WithTimeout(10*time.Second).WithPolling(time.Millisecond).Should(Equal(recoveredValue),
				"a successful re-calculation is expected to clear the cached error")
		})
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
