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

package tsc

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
)

var _ = Describe("IsManualFrequencyRequired", func() {
	newVmi := func(options ...libvmi.Option) *v1.VirtualMachineInstance {
		vmi := libvmi.New(options...)
		vmi.Status.TopologyHints = &v1.TopologyHints{TSCFrequency: new(int64(12345))}
		return vmi
	}

	It("is set when the invtsc feature exists", func() {
		vmi := newVmi(libvmi.WithCPUFeature("invtsc", "require"))
		Expect(IsManualFrequencyRequired(vmi)).To(BeTrue())
	})

	It("is set when HyperV reenlightenment is enabled", func() {
		vmi := newVmi()
		vmi.Spec.Domain.Features = &v1.Features{
			Hyperv: &v1.FeatureHyperv{
				Reenlightenment: &v1.FeatureState{Enabled: new(true)},
			},
		}
		Expect(IsManualFrequencyRequired(vmi)).To(BeTrue())
	})
})
