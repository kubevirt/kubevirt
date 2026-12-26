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

package cache

import (
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"kubevirt.io/client-go/log"

	k6tpointer "kubevirt.io/kubevirt/pkg/pointer"
)

type TimeDefinedCache[T any] struct {
	minRefreshDuration time.Duration
	lastRefresh        *time.Time
	value              T
	reCalcFunc         func() (T, error)
	valueLock          *sync.Mutex

	// err backoff
	errBackoffBase  time.Duration
	errBackoffMax   time.Duration
	consecutiveErrs int
	lastErr         *time.Time
	cachedErr       error
}

type cacheOptions struct {
	errBackoffBase time.Duration
	errBackoffMax  time.Duration
}

type Option func(*cacheOptions)

// WithErrorBackoff caches failures as well as successes. While a failure is cached, Get() returns the
// last known value together with the cached error instead of calling the re-calculation function again.
// The backoff is independent of minRefreshDuration, so it applies to caches that always re-calculate too.
func WithErrorBackoff(base, maxBackoff time.Duration) Option {
	return func(o *cacheOptions) {
		o.errBackoffBase = base
		o.errBackoffMax = maxBackoff
	}
}

// NewTimeDefinedCache creates a new cache that will refresh the value every minRefreshDuration. If the value is requested
// before the minRefreshDuration has passed, the cached value will be returned. If minRefreshDuration is zero, the value will always be
// recalculated.
// In addition, a Set() can be used to explicitly set the value.
// If useValueLock is set to true, the value will be locked when being set. If the cache won't be used concurrently, it's safe
// to set this to false.
// By default, only successful re-calculations are cached. See WithErrorBackoff() to cache failures as well.
func NewTimeDefinedCache[T any](minRefreshDuration time.Duration, useValueLock bool, reCalcFunc func() (T, error), opts ...Option) (*TimeDefinedCache[T], error) {
	if reCalcFunc == nil {
		return nil, fmt.Errorf("re-calculation function is not set")
	}

	options := &cacheOptions{}
	for _, opt := range opts {
		opt(options)
	}

	if options.errBackoffBase != 0 || options.errBackoffMax != 0 {
		if options.errBackoffBase <= 0 || options.errBackoffMax < options.errBackoffBase {
			return nil, fmt.Errorf("invalid error backoff: base must be positive and max must not be smaller than base, "+
				"but base is %s and max is %s", options.errBackoffBase.String(), options.errBackoffMax.String())
		}
	}

	t := &TimeDefinedCache[T]{
		minRefreshDuration: minRefreshDuration,
		reCalcFunc:         reCalcFunc,
		errBackoffBase:     options.errBackoffBase,
		errBackoffMax:      options.errBackoffMax,
	}

	if useValueLock {
		t.valueLock = &sync.Mutex{}
	}

	return t, nil
}

func (t *TimeDefinedCache[T]) Get() (T, error) {
	if t.valueLock != nil {
		t.valueLock.Lock()
		defer t.valueLock.Unlock()
	}

	if t.cachedErr != nil && t.lastErr != nil && time.Since(*t.lastErr) <= t.currentErrBackoff() {
		return t.value, t.cachedErr
	}

	if t.lastRefresh != nil && t.minRefreshDuration.Nanoseconds() != 0 && time.Since(*t.lastRefresh) <= t.minRefreshDuration {
		return t.value, nil
	}

	value, err := t.reCalcFunc()
	if err != nil {
		if t.errBackoffBase > 0 {
			t.cachedErr = err
			t.consecutiveErrs++
			t.lastErr = k6tpointer.P(time.Now())
		}
		return t.value, err
	}

	t.setWithoutLock(value)

	return t.value, nil
}

func (t *TimeDefinedCache[T]) Set(value T) {
	if t.valueLock != nil {
		t.valueLock.Lock()
		defer t.valueLock.Unlock()
	}

	t.setWithoutLock(value)
}

// Reset drops the cached value, forcing the next Get() to recalculate it.
func (t *TimeDefinedCache[T]) Reset() {
	if t.valueLock != nil {
		t.valueLock.Lock()
		defer t.valueLock.Unlock()
	}

	var zero T
	t.value = zero
	t.lastRefresh = nil
	t.clearCachedErr()
}

// KeepValueUpdated will keep the value updated in the cache by calling the re-calculation function every minRefreshDuration
// until the stopChannel is closed.
func (t *TimeDefinedCache[T]) KeepValueUpdated(stopChannel chan struct{}) error {
	if t.minRefreshDuration.Nanoseconds() == 0 {
		return fmt.Errorf("KeepValueUpdated can only be used if minRefreshDuration is non-zero, but it is %s", t.minRefreshDuration.String())
	}

	go func() {
		updateCachedValue := func() {
			_, err := t.Get()
			if err != nil {
				log.Log.Errorf("Error updating cache: %v", err)
			}
		}

		wait.JitterUntil(updateCachedValue, t.minRefreshDuration, 0, false, stopChannel)
	}()

	return nil
}

func (t *TimeDefinedCache[T]) setWithoutLock(value T) {
	t.value = value
	t.clearCachedErr()

	if t.lastRefresh == nil || t.minRefreshDuration.Nanoseconds() != 0 {
		t.lastRefresh = k6tpointer.P(time.Now())
	}
}

func (t *TimeDefinedCache[T]) clearCachedErr() {
	t.cachedErr = nil
	t.consecutiveErrs = 0
	t.lastErr = nil
}

func (t *TimeDefinedCache[T]) currentErrBackoff() time.Duration {
	backoff := t.errBackoffBase

	for i := 1; i < t.consecutiveErrs && backoff < t.errBackoffMax; i++ {
		backoff *= 2
	}

	return min(backoff, t.errBackoffMax)
}

func (t *TimeDefinedCache[T]) SetReCalcFunc(reCalcFunc func() (T, error)) {
	t.reCalcFunc = reCalcFunc
}
