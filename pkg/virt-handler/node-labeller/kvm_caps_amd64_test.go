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

package nodelabeller

import (
	"errors"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAvailableMSRsReadsKernelSizedBuffer(t *testing.T) {
	want := []uint32{HV_X64_MSR_VP_INDEX, HV_X64_MSR_SCONTROL}
	calls := 0
	got, err := availableMSRs(func(buf []uint32) error {
		calls++
		if calls == 1 {
			if len(buf) != 1 || buf[0] != 0 {
				t.Fatalf("first ioctl buffer = %v, want a zero count", buf)
			}
			buf[0] = uint32(len(want))
			return unix.E2BIG
		}
		if len(buf) != len(want)+1 || buf[0] != uint32(len(want)) {
			t.Fatalf("second ioctl buffer = %v, want space for %d MSRs", buf, len(want))
		}
		copy(buf[1:], want)
		return nil
	})
	if err != nil || !slices.Equal(got, want) || calls != 2 {
		t.Fatalf("got MSRs %v, error %v and %d ioctl calls; want %v and two successful steps", got, err, calls, want)
	}
}

func TestAvailableMSRsHandlesIoctlFailure(t *testing.T) {
	for _, step := range []string{"sizing", "reading"} {
		t.Run(step, func(t *testing.T) {
			calls := 0
			got, err := availableMSRs(func(buf []uint32) error {
				calls++
				if calls == 1 && step == "reading" {
					buf[0] = 1
					return unix.E2BIG
				}
				return unix.EIO
			})
			if got != nil || !errors.Is(err, unix.EIO) {
				t.Fatalf("got MSRs %v and error %v, want nil and EIO", got, err)
			}
		})
	}
}

func TestAvailableMSRsHandlesEmptyList(t *testing.T) {
	got, err := availableMSRs(func(buf []uint32) error {
		if len(buf) != 1 || buf[0] != 0 {
			t.Fatalf("ioctl buffer = %v, want only a zero count", buf)
		}
		return nil
	})
	if err != nil || len(got) != 0 {
		t.Fatalf("got MSRs %v and error %v, want an empty list", got, err)
	}
}

func TestHasCapExtensionDoesNotReportSupportOnIoctlFailure(t *testing.T) {
	if hasCapExtension(^uintptr(0), kvmCapHyperv) {
		t.Fatal("a capability check on an invalid file descriptor reported support")
	}
}
