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

package multus_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"kubevirt.io/kubevirt/pkg/network/multus"
)

var _ = Describe("Network selection annotation merge", func() {
	const podNamespace = "default"

	DescribeTable("should preserve long external shorthand network names when adding a network",
		func(nameLength int) {
			current := strings.Repeat("a", nameLength)
			desired := `[{"name":"extra-net","interface":"pod2"}]`

			merged, err := multus.MergeNetworkSelectionAnnotations(podNamespace, current, desired)

			Expect(err).NotTo(HaveOccurred())
			Expect(merged).To(MatchJSON(`[{"name":"` + current + `"},{"name":"extra-net","interface":"pod2"}]`))
		},
		Entry("one character beyond the DNS label limit", 64),
		Entry("the maximum Kubernetes NAD name length", 253),
	)

	DescribeTable("should merge network selection annotations",
		func(current, desired string, absent []string, expected string) {
			merged, err := multus.MergeNetworkSelectionAnnotations(podNamespace, current, desired, absent...)

			Expect(err).NotTo(HaveOccurred())
			Expect(merged).To(MatchJSON(expected))
		},
		Entry("should preserve an external shorthand selection when adding a network",
			"sriov-net, monitoring-net",
			`[{"name":"sriov-net"},{"name":"extra-net","interface":"pod2"}]`,
			[]string{},
			`[{"name":"sriov-net"},{"name":"monitoring-net"},{"name":"extra-net","interface":"pod2"}]`,
		),
		Entry("should merge namespace-qualified shorthand selections with requested interfaces",
			" default/sriov-net@pod1 , other/monitoring-net@net2 ",
			`[{"name":"sriov-net","namespace":"default","interface":"pod1","mac":"02:00:00:00:00:02"}]`,
			[]string{},
			`[`+
				`{"name":"sriov-net","namespace":"default","interface":"pod1","mac":"02:00:00:00:00:02"},`+
				`{"name":"monitoring-net","namespace":"other","interface":"net2"}]`,
		),
		Entry("should remove a shorthand selection using a JSON absent annotation",
			"sriov-net@pod1,monitoring-net",
			`[{"name":"extra-net","interface":"pod2"}]`,
			[]string{`[{"name":"sriov-net","namespace":"default","interface":"pod1"}]`},
			`[{"name":"monitoring-net"},{"name":"extra-net","interface":"pod2"}]`,
		),
		Entry("should remove a JSON selection using a shorthand absent annotation",
			`[{"name":"sriov-net","namespace":"default","interface":"pod1"},{"name":"monitoring-net"}]`,
			"extra-net@pod2",
			[]string{"sriov-net@pod1"},
			`[{"name":"monitoring-net"},{"name":"extra-net","interface":"pod2"}]`,
		),
		Entry("should preserve external JSON fields when the desired annotation uses shorthand",
			`[{"name":"sriov-net","interface":"pod1","mac":"02:00:00:00:00:02","bandwidth":{"ingressRate":100}}]`,
			"sriov-net@pod1",
			[]string{},
			`[{"name":"sriov-net","interface":"pod1","mac":"02:00:00:00:00:02","bandwidth":{"ingressRate":100}}]`,
		),
		Entry("should preserve fields not owned by KubeVirt",
			`[{"name":"some-net","namespace":"default","interface":"pod1","mac":"00:00:00:00:00:00","foo":"bar","ips":["192.0.2.1"]}]`,
			`[{"name":"some-net","namespace":"default","interface":"pod1","mac":"02:00:00:00:00:02"}]`,
			[]string{},
			`[{"foo":"bar","ips":["192.0.2.1"],"interface":"pod1","mac":"02:00:00:00:00:02","name":"some-net","namespace":"default"}]`,
		),
		Entry("should merge an element that omits the namespace with its desired counterpart",
			`[{"name":"some-net","interface":"pod1","foo":"bar"}]`,
			`[{"name":"some-net","namespace":"default","interface":"pod1","mac":"02:00:00:00:00:02"}]`,
			[]string{},
			`[{"foo":"bar","interface":"pod1","mac":"02:00:00:00:00:02","name":"some-net","namespace":"default"}]`,
		),
		Entry("should preserve the current MAC when the desired annotation omits it",
			`[{"name":"some-net","namespace":"default","interface":"pod1","mac":"00:00:00:00:00:00","foo":"bar"}]`,
			`[{"name":"some-net","namespace":"default","interface":"pod1"}]`,
			[]string{},
			`[{"foo":"bar","interface":"pod1","mac":"00:00:00:00:00:00","name":"some-net","namespace":"default"}]`,
		),
		Entry("should remove a current element with an explicit namespace via an absent element without one",
			`[
				{"name":"some-net","namespace":"default","interface":"pod1"},
				{"name":"other-net","namespace":"default","interface":"pod2"}
			]`,
			`[{"name":"other-net","namespace":"default","interface":"pod2"}]`,
			[]string{`[{"name":"some-net","interface":"pod1"}]`},
			`[{"name":"other-net","namespace":"default","interface":"pod2"}]`,
		),
		Entry("should preserve nested extra values and nested cni-args extras",
			`[{
				"name":"some-net","namespace":"default","interface":"pod1",
				"nested":{"a":[1,2,{"b":null}]},
				"cni-args":{"deviceID":"0000:01:00.0","meta":{"vf":3}}
			}]`,
			`[{"name":"some-net","namespace":"default","interface":"pod1"}]`,
			[]string{},
			`[{
				"cni-args":{"deviceID":"0000:01:00.0","meta":{"vf":3}},
				"interface":"pod1","name":"some-net","namespace":"default",
				"nested":{"a":[1,2,{"b":null}]}
			}]`,
		),
		Entry("should not change cni-args",
			`[{"name":"some-net","namespace":"default","interface":"pod1","cni-args":{"deviceID":"0000:01:00.0","logicNetworkName":"default"}}]`,
			`[{"name":"some-net","namespace":"default","interface":"pod1"}]`,
			[]string{},
			`[{"cni-args":{"deviceID":"0000:01:00.0","logicNetworkName":"default"},"interface":"pod1","name":"some-net","namespace":"default"}]`,
		),
		Entry("should retain desired cni-args when the current element has none",
			`[{"name":"some-net","interface":"pod1"}]`,
			`[{"name":"some-net","interface":"pod1","cni-args":{"logicNetworkName":"net1","deviceID":"desired-device"}}]`,
			[]string{},
			`[{"name":"some-net","interface":"pod1","cni-args":{"logicNetworkName":"net1","deviceID":"desired-device"}}]`,
		),
		Entry("should add the desired logical name while preserving current cni-args extras",
			`[{"name":"some-net","interface":"pod1","cni-args":{"deviceID":"current-device"}}]`,
			`[{"name":"some-net","interface":"pod1","cni-args":{"logicNetworkName":"net1"}}]`,
			[]string{},
			`[{"name":"some-net","interface":"pod1","cni-args":{"logicNetworkName":"net1","deviceID":"current-device"}}]`,
		),
		Entry("should prefer the desired logical name and current cni-args extras",
			`[{"name":"some-net","interface":"pod1","cni-args":{"logicNetworkName":"old","deviceID":"current-device"}}]`,
			`[{"name":"some-net","interface":"pod1","cni-args":{"logicNetworkName":"new","deviceID":"desired-device"}}]`,
			[]string{},
			`[{"name":"some-net","interface":"pod1","cni-args":{"logicNetworkName":"new","deviceID":"current-device"}}]`,
		),
		Entry("should preserve the current logical name when desired cni-args omit it",
			`[{"name":"some-net","interface":"pod1","cni-args":{"logicNetworkName":"net1","deviceID":"current-device"}}]`,
			`[{"name":"some-net","interface":"pod1","cni-args":{}}]`,
			[]string{},
			`[{"name":"some-net","interface":"pod1","cni-args":{"logicNetworkName":"net1","deviceID":"current-device"}}]`,
		),
		Entry("should support multiple binding plugins using the same NAD",
			`[
				{"name":"binding-net","namespace":"default","cni-args":{"deviceID":"0000:01:00.0","logicNetworkName":"net1"}},
				{"name":"binding-net","namespace":"default","cni-args":{"logicNetworkName":"net2"}}
			]`,
			`[
				{"name":"binding-net","namespace":"default","cni-args":{"logicNetworkName":"net1"}},
				{"name":"binding-net","namespace":"default","cni-args":{"logicNetworkName":"net2"}}
			]`,
			[]string{},
			`[
				{"cni-args":{"deviceID":"0000:01:00.0","logicNetworkName":"net1"},"name":"binding-net","namespace":"default"},
				{"cni-args":{"logicNetworkName":"net2"},"name":"binding-net","namespace":"default"}
			]`,
		),
		Entry("should remove only the absent binding plugin using the same NAD",
			`[
				{"name":"binding-net","namespace":"default","cni-args":{"deviceID":"0000:01:00.0","logicNetworkName":"net1"}},
				{"name":"binding-net","namespace":"default","cni-args":{"logicNetworkName":"net2"}},
				{"name":"binding-net","namespace":"default"}
			]`,
			`[{"name":"binding-net","namespace":"default","cni-args":{"logicNetworkName":"net1"}}]`,
			[]string{`[{"name":"binding-net","namespace":"default","cni-args":{"logicNetworkName":"net2"}}]`},
			`[
				{"cni-args":{"deviceID":"0000:01:00.0","logicNetworkName":"net1"},"name":"binding-net","namespace":"default"},
				{"name":"binding-net","namespace":"default"}
			]`,
		),
		Entry("should preserve external NADs sharing a binding plugin's logical network name",
			`[
				{"name":"external-net","namespace":"default","cni-args":{"logicNetworkName":"net1","deviceID":"external-device"}},
				{"name":"binding-net","namespace":"other","cni-args":{"logicNetworkName":"net1"}},
				{"name":"binding-net","namespace":"default","cni-args":{"logicNetworkName":"net1","deviceID":"binding-device"}}
			]`,
			`[{"name":"binding-net","namespace":"default","cni-args":{"logicNetworkName":"net1"}}]`,
			[]string{},
			`[
				{"name":"external-net","namespace":"default","cni-args":{"logicNetworkName":"net1","deviceID":"external-device"}},
				{"name":"binding-net","namespace":"other","cni-args":{"logicNetworkName":"net1"}},
				{"name":"binding-net","namespace":"default","cni-args":{"logicNetworkName":"net1","deviceID":"binding-device"}}
			]`,
		),
		Entry("should not remove external NADs sharing an absent binding plugin's logical network name",
			`[
				{"name":"external-net","namespace":"default","cni-args":{"logicNetworkName":"net1"}},
				{"name":"binding-net","namespace":"other","cni-args":{"logicNetworkName":"net1"}},
				{"name":"binding-net","namespace":"default","cni-args":{"logicNetworkName":"net1"}}
			]`,
			`[]`,
			[]string{`[{"name":"binding-net","namespace":"default","cni-args":{"logicNetworkName":"net1"}}]`},
			`[
				{"name":"external-net","namespace":"default","cni-args":{"logicNetworkName":"net1"}},
				{"name":"binding-net","namespace":"other","cni-args":{"logicNetworkName":"net1"}}
			]`,
		),
		Entry("should not identify elements that have an interface request by their cni-args logicNetworkName",
			`[
				{"name":"some-net","namespace":"default","interface":"pod1","cni-args":{"logicNetworkName":"shared"}},
				{"name":"other-net","namespace":"default","interface":"pod2","cni-args":{"logicNetworkName":"shared"}}
			]`,
			`[{"name":"some-net","namespace":"default","interface":"pod1"}]`,
			[]string{`[{"name":"other-net","namespace":"default","interface":"pod2","cni-args":{"logicNetworkName":"shared"}}]`},
			`[
				{"cni-args":{"logicNetworkName":"shared"},"interface":"pod1","name":"some-net","namespace":"default"}
			]`,
		),
		Entry("should remove only absent elements and preserve external-only elements",
			`[
				{"name":"some-net","namespace":"default","interface":"pod1","foo":"bar"},
				{"name":"other-net","namespace":"default","interface":"pod2"},
				{"name":"external-net","namespace":"default"}
			]`,
			`[{"name":"other-net","namespace":"default","interface":"pod2"}]`,
			[]string{`[{"name":"some-net","namespace":"default","interface":"pod1"}]`},
			`[
				{"name":"other-net","namespace":"default","interface":"pod2"},
				{"name":"external-net","namespace":"default"}
			]`,
		),
		Entry("should remove elements from multiple absent annotations",
			`[
				{"name":"some-net","namespace":"default","interface":"pod1"},
				{"name":"other-net","namespace":"default","interface":"pod2"},
				{"name":"external-net","namespace":"default"}
			]`,
			`[{"name":"other-net","namespace":"default","interface":"pod2"}]`,
			[]string{
				`[{"name":"some-net","namespace":"default","interface":"pod1"}]`,
				`[{"name":"external-net","namespace":"default"}]`,
			},
			`[{"name":"other-net","namespace":"default","interface":"pod2"}]`,
		),
		Entry("should remove elements from overlapping absent annotations",
			`[
				{"name":"some-net","namespace":"default","interface":"pod1"},
				{"name":"other-net","namespace":"default","interface":"pod2"}
			]`,
			`[
				{"name":"some-net","namespace":"default","interface":"pod1"},
				{"name":"other-net","namespace":"default","interface":"pod2"}
			]`,
			[]string{
				`[{"name":"some-net","interface":"pod1"}]`,
				`[{"name":"some-net","namespace":"default","interface":"pod1"}]`,
			},
			`[{"name":"other-net","namespace":"default","interface":"pod2"}]`,
		),
		Entry("should not append a new desired element that is also absent",
			`[{"name":"external-net"}]`,
			`[
				{"name":"some-net","interface":"pod1"},
				{"name":"other-net","interface":"pod2"}
			]`,
			[]string{`[{"name":"some-net","namespace":"default","interface":"pod1"}]`},
			`[{"name":"external-net"},{"name":"other-net","interface":"pod2"}]`,
		),
		Entry("should support multiple attachments to the same NAD",
			`[
				{"name":"some-net","namespace":"default","interface":"pod1","foo":"bar"},
				{"name":"some-net","namespace":"default","interface":"pod2","baz":"qux"}
			]`,
			`[{"name":"some-net","namespace":"default","interface":"pod2"}]`,
			[]string{`[{"name":"some-net","namespace":"default","interface":"pod1"}]`},
			`[{"baz":"qux","interface":"pod2","name":"some-net","namespace":"default"}]`,
		),
		Entry("should preserve external-only elements when all KubeVirt-owned elements are removed",
			`[
				{"name":"some-net","namespace":"default","interface":"pod1"},
				{"name":"external-net","namespace":"default"}
			]`,
			"",
			[]string{`[{"name":"some-net","namespace":"default","interface":"pod1"}]`},
			`[{"name":"external-net","namespace":"default"}]`,
		),
	)

	DescribeTable("should preserve the current annotation when the desired annotation is a semantic no-op",
		func(current, desired string) {
			merged, err := multus.MergeNetworkSelectionAnnotations(podNamespace, current, desired)

			Expect(err).NotTo(HaveOccurred())
			Expect(merged).To(Equal(current))
		},
		Entry("JSON",
			`[ { "name": "some-net", "namespace": "default", "interface": "pod1", "foo": "bar" } ]`,
			`[{"name":"some-net","namespace":"default","interface":"pod1"}]`,
		),
		Entry("shorthand", " some-net@pod1 ", "some-net@pod1"),
		Entry("shorthand matched by JSON", "some-net@pod1", `[{"name":"some-net","interface":"pod1"}]`),
	)

	DescribeTable("should fall back to the desired annotation when the current annotation is invalid",
		func(current string) {
			desired := `[{"name":"some-net","namespace":"default","interface":"pod1"}]`

			merged, err := multus.MergeNetworkSelectionAnnotations(podNamespace, current, desired)

			Expect(err).NotTo(HaveOccurred())
			Expect(merged).To(Equal(desired))
		},
		Entry("malformed JSON", "{not-json"),
		Entry("malformed shorthand", "namespace/name/extra"),
	)

	It("should fall back to the desired annotation when the current annotation has an invalid element", func() {
		desired := `[{"name":"some-net","namespace":"default","interface":"pod1"}]`

		merged, err := multus.MergeNetworkSelectionAnnotations(podNamespace, `[{"interface":"pod1"}]`, desired)

		Expect(err).NotTo(HaveOccurred())
		Expect(merged).To(Equal(desired))
	})

	It("should fail when the desired annotation is not valid JSON", func() {
		_, err := multus.MergeNetworkSelectionAnnotations(podNamespace, "", "{not-json")

		Expect(err).To(HaveOccurred())
	})

	It("should fail when an absent annotation is not valid JSON", func() {
		_, err := multus.MergeNetworkSelectionAnnotations(podNamespace, "", "", "{not-json")

		Expect(err).To(HaveOccurred())
	})

	DescribeTable("should reject invalid shorthand in desired and absent annotations",
		func(annotation string) {
			_, err := multus.MergeNetworkSelectionAnnotations(podNamespace, "", annotation)
			Expect(err).To(HaveOccurred())

			_, err = multus.MergeNetworkSelectionAnnotations(podNamespace, "", "", annotation)
			Expect(err).To(HaveOccurred())
		},
		Entry("missing name", "namespace/@pod1"),
		Entry("extra namespace separator", "namespace/name/extra"),
		Entry("extra interface separator", "some-net@pod1@pod2"),
		Entry("invalid network name", "some_net"),
		Entry("network name containing a dot", "some.net"),
		Entry("network name starting with a hyphen", "-some-net"),
		Entry("network name ending with a hyphen", "some-net-"),
		Entry("invalid namespace", "some_namespace/some-net"),
		Entry("empty selection", "some-net,"),
		Entry("interface with whitespace", "some-net@pod 1"),
		Entry("interface too long", "some-net@abcdefghijklmnop"),
	)

	It("should fail when a desired element has a non-object cni-args field", func() {
		_, err := multus.MergeNetworkSelectionAnnotations(podNamespace, "", `[{"name":"some-net","cni-args":"not-an-object"}]`)

		Expect(err).To(HaveOccurred())
	})

	It("should fail when a desired element is missing the name field", func() {
		_, err := multus.MergeNetworkSelectionAnnotations(podNamespace, "", `[{"interface":"pod1"}]`)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`missing the "name" field`))
	})

	It("should fail when the desired annotation has duplicate elements", func() {
		_, err := multus.MergeNetworkSelectionAnnotations(
			podNamespace,
			`[{"name":"some-net","namespace":"default","interface":"pod1"}]`,
			`[
				{"name":"some-net","namespace":"default","interface":"pod1"},
				{"name":"some-net","namespace":"default","interface":"pod1"}
			]`,
		)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("duplicate network selection element"))
	})

	It("should update managed fields without duplicating them or losing external fields", func() {
		current := `[{
			"NAME":"some-net","NAMESPACE":"default","INTERFACE":"pod1","MAC":"00:00:00:00:00:00",
			"CNI-ARGS":{"LogicNetworkName":"net1","deviceID":"0000:01:00.0"},
			"bandwidth":{"ingressRate":9007199254740993}
		}]`
		desired := `[{"name":"some-net","namespace":"default","interface":"pod1","mac":"02:00:00:00:00:02"}]`

		merged, err := multus.MergeNetworkSelectionAnnotations(podNamespace, current, desired)

		Expect(err).NotTo(HaveOccurred())
		Expect(merged).To(Equal(
			`[{"bandwidth":{"ingressRate":9007199254740993},` +
				`"cni-args":{"deviceID":"0000:01:00.0","logicNetworkName":"net1"},` +
				`"interface":"pod1","mac":"02:00:00:00:00:02","name":"some-net","namespace":"default"}]`,
		))
	})

	It("should preserve large integer values in extra fields", func() {
		current := `[{"name":"some-net","interface":"pod1","count":9007199254740993}]`

		merged, err := multus.MergeNetworkSelectionAnnotations(
			podNamespace,
			current,
			`[{"name":"some-net","namespace":"default","interface":"pod1"}]`,
		)

		Expect(err).NotTo(HaveOccurred())
		Expect(merged).To(Equal(`[{"count":9007199254740993,"interface":"pod1","name":"some-net","namespace":"default"}]`))
	})
})
