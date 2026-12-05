//go:build linux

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

package validatingadmissionpolicies_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"kubevirt.io/kubevirt/pkg/virt-controller/services"
	vap "kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components/validatingadmissionpolicies"
)

var _ = Describe("Host device resource names", func() {
	It("should list the virt-controller device constants and leave tun and vhost-net out", func() {
		policy := vap.NewHostDevicesValidatingAdmissionPolicy(controllerUser)
		var expr string
		for _, variable := range policy.Spec.Variables {
			if variable.Name == "managedHostDeviceResources" {
				expr = variable.Expression
			}
		}
		Expect(expr).NotTo(BeEmpty())

		for _, name := range []string{
			services.SevDevice,
			services.VhostVsockDevice,
			services.TdxDevice,
			services.IOMMUFDDevice,
			services.PrDevice,
		} {
			Expect(expr).To(ContainSubstring(name))
		}
		Expect(expr).NotTo(ContainSubstring(services.TunDevice))
		Expect(expr).NotTo(ContainSubstring(services.VhostNetDevice))
	})
})
