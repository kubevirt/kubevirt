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

package tests_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"

	"kubevirt.io/kubevirt/tests/decorators"
	"kubevirt.io/kubevirt/tests/flags"
	"kubevirt.io/kubevirt/tests/framework/checks"
	"kubevirt.io/kubevirt/tests/framework/kubevirt"
	"kubevirt.io/kubevirt/tests/libdomain"
	"kubevirt.io/kubevirt/tests/libkubevirt"
	kvconfig "kubevirt.io/kubevirt/tests/libkubevirt/config"
	"kubevirt.io/kubevirt/tests/libvmifact"
	"kubevirt.io/kubevirt/tests/libvmops"
	"kubevirt.io/kubevirt/tests/testsuite"
)

var _ = Describe("[sig-compute] vmcoreinfo", decorators.SigCompute, func() {
	var (
		virtClient kubecli.KubevirtClient
		originalKV *v1.KubeVirt
	)

	BeforeEach(func() {
		if checks.IsS390X(testsuite.Arch) {
			Skip("the vmcoreinfo device requires fw_cfg, which s390x does not provide")
		}
		virtClient = kubevirt.Client()
		originalKV = libkubevirt.GetCurrentKv(virtClient)
	})

	withVMCoreInfo := func(enabled bool) libvmi.Option {
		return func(vmi *v1.VirtualMachineInstance) {
			if vmi.Spec.Domain.Features == nil {
				vmi.Spec.Domain.Features = &v1.Features{}
			}
			vmi.Spec.Domain.Features.Vmcoreinfo = &v1.FeatureState{Enabled: pointer.P(enabled)}
		}
	}

	// expectVMCoreInfoState checks the state of <vmcoreinfo> in the running
	// domain; an empty state means the element is absent.
	expectVMCoreInfoState := func(vmi *v1.VirtualMachineInstance, expectedState string) {
		domainSpec, err := libdomain.GetRunningVMIDomainSpec(vmi)
		Expect(err).NotTo(HaveOccurred())

		if expectedState == "" {
			if domainSpec.Features != nil {
				Expect(domainSpec.Features.VMCoreInfo).To(BeNil())
			}
			return
		}

		Expect(domainSpec.Features).NotTo(BeNil())
		Expect(domainSpec.Features.VMCoreInfo).NotTo(BeNil())
		Expect(domainSpec.Features.VMCoreInfo.State).To(Equal(expectedState))
	}

	disableVmcoreinfoClusterWide := func() {
		kvConfig := originalKV.Spec.Configuration.DeepCopy()
		if kvConfig.VirtualMachineOptions == nil {
			kvConfig.VirtualMachineOptions = &v1.VirtualMachineOptions{}
		}
		kvConfig.VirtualMachineOptions.DisableVmcoreinfo = &v1.DisableVmcoreinfo{}
		kvconfig.UpdateKubeVirtConfigValueAndWait(*kvConfig)

		DeferCleanup(func() {
			kvconfig.UpdateKubeVirtConfigValueAndWait(originalKV.Spec.Configuration)
		})
	}

	It("should be enabled for a newly created VMI", func() {
		vmi := libvmops.RunVMIAndExpectLaunch(
			libvmifact.NewGuestless(),
			flags.StartupTimeoutSecondsTiny(),
		)

		expectVMCoreInfoState(vmi, "on")
	})

	It("should not be enabled when the VMI disables it", func() {
		vmi := libvmops.RunVMIAndExpectLaunch(
			libvmifact.NewGuestless(withVMCoreInfo(false)),
			flags.StartupTimeoutSecondsTiny(),
		)

		expectVMCoreInfoState(vmi, "")
	})

	Context("with cluster-wide disableVmcoreinfo", Serial, func() {
		It("should not be enabled when the cluster disables it", func() {
			disableVmcoreinfoClusterWide()

			vmi := libvmops.RunVMIAndExpectLaunch(
				libvmifact.NewGuestless(),
				flags.StartupTimeoutSecondsTiny(),
			)

			expectVMCoreInfoState(vmi, "")
		})

		It("should not be enabled when the cluster disables it, even if the VMI asks for it", func() {
			disableVmcoreinfoClusterWide()

			vmi := libvmops.RunVMIAndExpectLaunch(
				libvmifact.NewGuestless(withVMCoreInfo(true)),
				flags.StartupTimeoutSecondsTiny(),
			)

			expectVMCoreInfoState(vmi, "")
		})
	})
})
