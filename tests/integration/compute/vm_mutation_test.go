/*
This file is part of the KubeVirt project

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

Copyright The KubeVirt Authors.
*/

package compute_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/tests/integration/framework"
)

const (
	mutationAMD64Machine = "pc-q35-9.2"
	mutationARM64Machine = "virt-9.2"
	mutationCPUModel     = "Skylake-Client"
)

func mutationAdmissionConfig() *v1.KubeVirtConfiguration {
	return &v1.KubeVirtConfiguration{
		CPUModel: mutationCPUModel,
		ArchitectureConfiguration: &v1.ArchConfiguration{
			DefaultArchitecture: "amd64",
			Amd64: &v1.ArchSpecificConfiguration{
				MachineType: mutationAMD64Machine, EmulatedMachines: []string{"pc-q35-*", "pc-i440fx-*"},
			},
			Arm64: &v1.ArchSpecificConfiguration{
				MachineType: mutationARM64Machine, EmulatedMachines: []string{"virt*"},
			},
		},
	}
}

func mutationVM() *v1.VirtualMachine {
	vm := libvmi.NewVirtualMachine(libvmi.New(libvmi.WithMemoryRequest("128Mi")))
	vm.Spec.RunStrategy = new(v1.RunStrategyHalted)
	return vm
}

var _ = Describe("VM mutation contract", Ordered, ContinueOnFailure, func() {
	var f *framework.Framework

	BeforeAll(func() {
		f = framework.New(framework.WithKubeVirtConfig(mutationAdmissionConfig()))
		f.Start(context.Background())
	})

	It("selects the configured machine after resolving the default or explicit architecture", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		for _, tc := range []struct{ arch, expectedArch, machine string }{
			{expectedArch: "amd64", machine: mutationAMD64Machine},
			{arch: "arm64", expectedArch: "arm64", machine: mutationARM64Machine},
		} {
			vm := mutationVM()
			vm.Spec.Template.Spec.Architecture = tc.arch
			admitted, err := f.VirtClient().VirtualMachine(ns).Create(ctx, vm,
				metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
			Expect(err).NotTo(HaveOccurred())
			Expect(admitted.Spec.Template.Spec.Architecture).To(Equal(tc.expectedArch))
			Expect(admitted.Spec.Template.Spec.Domain.Machine.Type).To(Equal(tc.machine))
			Expect(admitted.Spec.Template.ObjectMeta.Annotations).To(HaveKeyWithValue(v1.PciTopologyVersionAnnotation, v1.PciTopologyVersionV3))
		}
	})

	It("preserves explicit architecture, machine, firmware identifiers and topology across CREATE and UPDATE", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		vm := mutationVM()
		vm.Spec.Template.Spec.Architecture = "amd64"
		vm.Spec.Template.Spec.Domain.Machine = &v1.Machine{Type: "pc-q35-8.2"}
		vm.Spec.Template.Spec.Domain.Firmware = &v1.Firmware{UUID: types.UID("11111111-2222-4333-8444-555555555555"), Serial: "persistent-serial"}
		vm.Spec.Template.ObjectMeta.Annotations = map[string]string{v1.PciTopologyVersionAnnotation: v1.PciTopologyVersionV2}
		admitted, err := f.VirtClient().VirtualMachine(ns).Create(ctx, vm, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		check := func(actual *v1.VirtualMachine) {
			Expect(actual.Spec.Template.Spec.Architecture).To(Equal("amd64"))
			Expect(actual.Spec.Template.Spec.Domain.Machine.Type).To(Equal("pc-q35-8.2"))
			Expect(actual.Spec.Template.Spec.Domain.Firmware).To(Equal(vm.Spec.Template.Spec.Domain.Firmware))
			Expect(actual.Spec.Template.ObjectMeta.Annotations).To(HaveKeyWithValue(v1.PciTopologyVersionAnnotation, v1.PciTopologyVersionV2))
		}
		check(admitted)
		updated, err := f.VirtClient().VirtualMachine(ns).Patch(ctx, admitted.Name, types.MergePatchType,
			[]byte(`{"metadata":{"annotations":{"example.com/recheck":"true"}}}`),
			metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
		Expect(err).NotTo(HaveOccurred())
		check(updated)
	})

	It("generates firmware identifiers once and does not restore a removed PCI annotation during UPDATE", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		admitted, err := f.VirtClient().VirtualMachine(ns).Create(ctx, mutationVM(), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(admitted.Spec.Template.Spec.Domain.Firmware.UUID).NotTo(BeEmpty())
		Expect(admitted.Spec.Template.Spec.Domain.Firmware.Serial).NotTo(BeEmpty())
		Expect(admitted.Spec.Template.ObjectMeta.Annotations).To(HaveKeyWithValue(v1.PciTopologyVersionAnnotation, v1.PciTopologyVersionV3))
		updated, err := f.VirtClient().VirtualMachine(ns).Patch(ctx, admitted.Name, types.MergePatchType,
			[]byte(`{"spec":{"template":{"metadata":{"annotations":{"kubevirt.io/pci-topology-version":null}}}}}`),
			metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Spec.Template.Spec.Domain.Firmware).To(Equal(admitted.Spec.Template.Spec.Domain.Firmware))
		Expect(updated.Spec.Template.ObjectMeta.Annotations).NotTo(HaveKey(v1.PciTopologyVersionAnnotation))
	})

	It("does not add PCI topology to a non-PCIe machine", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		vm := mutationVM()
		vm.Spec.Template.Spec.Domain.Machine = &v1.Machine{Type: "pc-i440fx-2.12"}
		admitted, err := f.VirtClient().VirtualMachine(ns).Create(ctx, vm,
			metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		Expect(err).NotTo(HaveOccurred())
		Expect(admitted.Spec.Template.Spec.Domain.Machine.Type).To(Equal("pc-i440fx-2.12"))
		Expect(admitted.Spec.Template.ObjectMeta.Annotations).NotTo(HaveKey(v1.PciTopologyVersionAnnotation))
	})
})
