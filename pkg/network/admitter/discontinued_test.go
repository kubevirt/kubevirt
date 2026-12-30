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

package admitter_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfield "k8s.io/apimachinery/pkg/util/validation/field"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/network/admitter"
)

var _ = Describe("Validate discontinued bindings", func() {
	DescribeTable("should be rejected",
		func(interfaceBindingMethod v1.InterfaceBindingMethod, expectedMessage, expectedField string) {
			vmi := libvmi.New(
				libvmi.WithInterface(v1.Interface{
					Name:                   "default",
					InterfaceBindingMethod: interfaceBindingMethod,
				}),
				libvmi.WithNetwork(libvmi.PodNetwork("default")),
			)

			validator := admitter.NewValidator(k8sfield.NewPath("fake"), &vmi.Spec, stubClusterConfigChecker{})
			causes := validator.ValidateCreation()
			Expect(causes).To(
				ConsistOf(metav1.StatusCause{
					Type:    "FieldValueInvalid",
					Message: expectedMessage,
					Field:   expectedField,
				}),
			)
		},
		Entry("SLIRP binding",
			v1.InterfaceBindingMethod{DeprecatedSlirp: &v1.DeprecatedInterfaceSlirp{}},
			"Slirp interface support has been discontinued since v1.3",
			"fake.domain.devices.interfaces[0].slirp",
		),
		Entry("Discontinued Passt binding",
			v1.InterfaceBindingMethod{DeprecatedPasst: &v1.DeprecatedInterfacePasst{}},
			"Passt network binding has been discontinued since v1.3",
			"fake.domain.devices.interfaces[0].passt",
		),
		Entry("Discontinued macvtap binding",
			v1.InterfaceBindingMethod{DeprecatedMacvtap: &v1.DeprecatedInterfaceMacvtap{}},
			"Macvtap network binding has been discontinued since v1.3",
			"fake.domain.devices.interfaces[0].macvtap",
		),
	)
})
