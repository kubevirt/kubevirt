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
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"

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

var _ = Describe("[sig-compute] vmcoreinfo", decorators.SigCompute, Serial, func() {
	var (
		virtClient kubecli.KubevirtClient
		originalKV *v1.KubeVirt
	)

	BeforeEach(func() {
		virtClient = kubevirt.Client()
		originalKV = libkubevirt.GetCurrentKv(virtClient)
		kvconfig.EnableFeatureGate(featuregate.VMCoreInfo)

		DeferCleanup(func() {
			kvconfig.UpdateKubeVirtConfigValueAndWait(originalKV.Spec.Configuration)
		})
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

	expectPersistedVMCoreInfo := func(vmi *v1.VirtualMachineInstance, enabled bool) {
		persisted, err := virtClient.VirtualMachineInstance(vmi.Namespace).Get(
			context.Background(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(persisted.Spec.Domain.Features).NotTo(BeNil())
		Expect(persisted.Spec.Domain.Features.Vmcoreinfo).NotTo(BeNil())
		Expect(persisted.Spec.Domain.Features.Vmcoreinfo.Enabled).NotTo(BeNil())
		Expect(*persisted.Spec.Domain.Features.Vmcoreinfo.Enabled).To(Equal(enabled))
	}

	expectNoPersistedVMCoreInfo := func(vmi *v1.VirtualMachineInstance) {
		persisted, err := virtClient.VirtualMachineInstance(vmi.Namespace).Get(
			context.Background(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		if persisted.Spec.Domain.Features != nil {
			Expect(persisted.Spec.Domain.Features.Vmcoreinfo).To(BeNil())
		}
	}

	disableVMCoreInfoClusterWide := func() {
		kvConfig := libkubevirt.GetCurrentKv(virtClient).Spec.Configuration.DeepCopy()
		if kvConfig.VirtualMachineOptions == nil {
			kvConfig.VirtualMachineOptions = &v1.VirtualMachineOptions{}
		}
		kvConfig.VirtualMachineOptions.DisableVMCoreInfo = &v1.DisableVMCoreInfo{}
		kvconfig.UpdateKubeVirtConfigValueAndWait(*kvConfig)

		DeferCleanup(func() {
			kvconfig.UpdateKubeVirtConfigValueAndWait(originalKV.Spec.Configuration)
		})
	}

	Context("on architectures with fw_cfg", func() {
		BeforeEach(func() {
			if checks.IsS390X(testsuite.Arch) {
				Skip("the vmcoreinfo device requires fw_cfg, which s390x does not provide")
			}
		})

		It("should be enabled for a newly created VMI", func() {
			vmi := libvmops.RunVMIAndExpectLaunch(
				libvmifact.NewGuestless(),
				flags.StartupTimeoutSecondsTiny(),
			)

			expectVMCoreInfoState(vmi, "on")
			expectPersistedVMCoreInfo(vmi, true)
		})

		It("should not be defaulted when the feature gate is disabled", func() {
			kvconfig.DisableFeatureGate(featuregate.VMCoreInfo)

			vmi := libvmops.RunVMIAndExpectLaunch(
				libvmifact.NewGuestless(),
				flags.StartupTimeoutSecondsTiny(),
			)

			expectVMCoreInfoState(vmi, "")
			expectNoPersistedVMCoreInfo(vmi)
		})

		It("should reject an explicit request when the feature gate is disabled", func() {
			kvconfig.DisableFeatureGate(featuregate.VMCoreInfo)

			vmi := libvmifact.NewGuestless(withVMCoreInfo(true))
			_, err := virtClient.VirtualMachineInstance(testsuite.GetTestNamespace(vmi)).
				Create(context.Background(), vmi, metav1.CreateOptions{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(featuregate.VMCoreInfo))
		})

		It("should not be enabled when the VMI disables it", func() {
			vmi := libvmops.RunVMIAndExpectLaunch(
				libvmifact.NewGuestless(withVMCoreInfo(false)),
				flags.StartupTimeoutSecondsTiny(),
			)

			expectVMCoreInfoState(vmi, "")
			expectPersistedVMCoreInfo(vmi, false)
		})

		Context("with cluster-wide disableVMCoreInfo", func() {
			It("should not be enabled when the cluster disables it", func() {
				disableVMCoreInfoClusterWide()

				vmi := libvmops.RunVMIAndExpectLaunch(
					libvmifact.NewGuestless(),
					flags.StartupTimeoutSecondsTiny(),
				)

				expectVMCoreInfoState(vmi, "")
				expectPersistedVMCoreInfo(vmi, false)
			})

			It("should not be enabled when the cluster disables it, even if the VMI asks for it", func() {
				disableVMCoreInfoClusterWide()

				vmi := libvmops.RunVMIAndExpectLaunch(
					libvmifact.NewGuestless(withVMCoreInfo(true)),
					flags.StartupTimeoutSecondsTiny(),
				)

				expectVMCoreInfoState(vmi, "")
				expectPersistedVMCoreInfo(vmi, false)
			})
		})
	})

	Context("on s390x", decorators.WgS390x, decorators.RequiresS390X, func() {
		BeforeEach(func() {
			if !checks.IsS390X(testsuite.Arch) {
				Skip("this test requires s390x")
			}
		})

		It("should ignore a device request because s390x has no fw_cfg", func() {
			vmi := libvmops.RunVMIAndExpectLaunchIgnoreWarnings(
				libvmifact.NewGuestless(withVMCoreInfo(true)),
				flags.StartupTimeoutSecondsSmall(),
			)

			expectVMCoreInfoState(vmi, "")
		})

		Context("with cluster-wide disableVMCoreInfo", func() {
			It("should record the cluster opt-out even though the device is unsupported", func() {
				disableVMCoreInfoClusterWide()

				vmi := libvmops.RunVMIAndExpectLaunch(
					libvmifact.NewGuestless(withVMCoreInfo(true)),
					flags.StartupTimeoutSecondsSmall(),
				)

				expectVMCoreInfoState(vmi, "")
				expectPersistedVMCoreInfo(vmi, false)
			})
		})
	})
})
