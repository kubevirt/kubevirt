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

package common_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"kubevirt.io/kubevirt/pkg/virt-controller/watch/common"
)

var _ = Describe("SyncMetadataKeys", func() {
	DescribeTable("should sync only the keys matching the patterns",
		func(patterns []string, src, dst, expected map[string]string, expectedChanged bool) {
			Expect(common.SyncMetadataKeys(patterns, src, dst)).To(Equal(expectedChanged))
			Expect(dst).To(Equal(expected))
		},
		Entry("should copy a changed value of an exact key",
			[]string{"vendor.io/key"},
			map[string]string{"vendor.io/key": "new"},
			map[string]string{"vendor.io/key": "old", "other": "x"},
			map[string]string{"vendor.io/key": "new", "other": "x"},
			true,
		),
		Entry("should remove an exact key that is missing from the source",
			[]string{"vendor.io/key"},
			map[string]string{},
			map[string]string{"vendor.io/key": "old", "other": "x"},
			map[string]string{"other": "x"},
			true,
		),
		Entry("should report no change when an exact key is already equal",
			[]string{"vendor.io/key"},
			map[string]string{"vendor.io/key": "v"},
			map[string]string{"vendor.io/key": "v"},
			map[string]string{"vendor.io/key": "v"},
			false,
		),
		Entry("should add, update and remove the keys matching a prefix wildcard",
			[]string{"vendor.io/*"},
			map[string]string{"vendor.io/a": "1", "vendor.io/b": "2", "other": "src"},
			map[string]string{"vendor.io/a": "0", "vendor.io/c": "3", "other": "dst"},
			map[string]string{"vendor.io/a": "1", "vendor.io/b": "2", "other": "dst"},
			true,
		),
		Entry("should report no change when an exact key and a prefix wildcard both match an equal value",
			[]string{"vendor.io/*", "vendor.io/a"},
			map[string]string{"vendor.io/a": "1"},
			map[string]string{"vendor.io/a": "1"},
			map[string]string{"vendor.io/a": "1"},
			false,
		),
		Entry("should report a change when an exact key and a prefix wildcard overlap",
			[]string{"vendor.io/*", "vendor.io/a"},
			map[string]string{"vendor.io/a": "1", "vendor.io/b": "2"},
			map[string]string{"vendor.io/a": "0", "vendor.io/c": "3", "other": "dst"},
			map[string]string{"vendor.io/a": "1", "vendor.io/b": "2", "other": "dst"},
			true,
		),
		Entry("should preserve a foreign key in dst when an exact key and a prefix wildcard are listed together",
			[]string{"vendor.io/key", "vendor.io/*"},
			map[string]string{"vendor.io/key": "new", "vendor.io/a": "1"},
			map[string]string{"vendor.io/key": "old", "other.io/foreign": "owned-by-other"},
			map[string]string{"vendor.io/key": "new", "vendor.io/a": "1", "other.io/foreign": "owned-by-other"},
			true,
		),
		Entry("should remove matching keys when the source is nil",
			[]string{"vendor.io/*"},
			nil,
			map[string]string{"vendor.io/a": "1", "other": "x"},
			map[string]string{"other": "x"},
			true,
		),
		Entry("should ignore a bare '*' pattern",
			[]string{"*"},
			map[string]string{"a": "1"},
			map[string]string{"b": "2"},
			map[string]string{"b": "2"},
			false,
		),
		Entry("should ignore an empty pattern",
			[]string{""},
			map[string]string{"": "1"},
			map[string]string{"a": "2"},
			map[string]string{"a": "2"},
			false,
		),
		Entry("should ignore a pattern with more than one wildcard",
			[]string{"*vendor.io*"},
			map[string]string{"vendor.io/a": "1"},
			map[string]string{"vendor.io/b": "2"},
			map[string]string{"vendor.io/b": "2"},
			false,
		),
		Entry("should sync per-network keys with a suffix wildcard and leave foreign keys alone",
			[]string{"ovn.kubernetes.io/security_groups", "*.ovn.kubernetes.io/security_groups"},
			map[string]string{
				"ovn.kubernetes.io/security_groups":           "sg-1,sg-2",
				"net-a.ns1.ovn.kubernetes.io/security_groups": "sg-3",
			},
			map[string]string{
				"ovn.kubernetes.io/security_groups":           "sg-1",
				"net-a.ns1.ovn.kubernetes.io/security_groups": "sg-old",
				"net-b.ns1.ovn.kubernetes.io/security_groups": "sg-stale",
				"ovn.kubernetes.io/allocated":                 "true",
			},
			map[string]string{
				"ovn.kubernetes.io/security_groups":           "sg-1,sg-2",
				"net-a.ns1.ovn.kubernetes.io/security_groups": "sg-3",
				"ovn.kubernetes.io/allocated":                 "true",
			},
			true,
		),
		Entry("should sync keys matching a suffix wildcard and leave keys without the suffix alone",
			[]string{"*.vendor.io/key"},
			map[string]string{"net-a.vendor.io/key": "1", "vendor.io/key": "x"},
			map[string]string{"net-b.vendor.io/key": "stale", "vendor.io/key": "own"},
			map[string]string{"net-a.vendor.io/key": "1", "vendor.io/key": "own"},
			true,
		),
		Entry("should sync keys matching an infix wildcard and leave keys outside it alone",
			[]string{"net-*.vendor.io/key"},
			map[string]string{"net-a.vendor.io/key": "1", "vendor.io/key": "x"},
			map[string]string{"net-b.vendor.io/key": "stale", "vendor.io/key": "own"},
			map[string]string{"net-a.vendor.io/key": "1", "vendor.io/key": "own"},
			true,
		),
		Entry("should not match a key shorter than the prefix and suffix combined",
			[]string{"ab*ba"},
			map[string]string{"abba": "1", "aba": "2"},
			map[string]string{},
			map[string]string{"abba": "1"},
			true,
		),
	)
})
