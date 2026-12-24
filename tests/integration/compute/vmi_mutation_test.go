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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	"kubevirt.io/kubevirt/tests/integration/framework"
)

const mutationQGSSocket = "/var/run/tdx-qgs/integration.socket"

func mutationVMI() *v1.VirtualMachineInstance {
	vmi := libvmi.New(libvmi.WithMemoryRequest("128Mi"))
	vmi.Spec.Architecture = "amd64"
	return vmi
}

func isolatedMutationVMI() *v1.VirtualMachineInstance {
	vmi := mutationVMI()
	vmi.Spec.Domain.CPU = &v1.CPU{Cores: 2, Threads: 1, Sockets: 1, DedicatedCPUPlacement: true, IsolateEmulatorThread: true}
	return vmi
}

func tdxMutationVMI() *v1.VirtualMachineInstance {
	vmi := mutationVMI()
	libvmi.WithUefi(false)(vmi)
	vmi.Spec.Domain.Features = &v1.Features{SMM: &v1.FeatureState{Enabled: new(false)}}
	vmi.Spec.Domain.LaunchSecurity = &v1.LaunchSecurity{TDX: &v1.TDX{}}
	return vmi
}

func admitMutationVMI(ctx context.Context, f *framework.Framework, ns string, vmi *v1.VirtualMachineInstance) *v1.VirtualMachineInstance {
	GinkgoHelper()
	admitted, err := f.VirtClient().VirtualMachineInstance(ns).Create(ctx, vmi,
		metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	Expect(err).NotTo(HaveOccurred())
	return admitted
}

var _ = Describe("VMI mutation contract", Ordered, ContinueOnFailure, func() {
	var f *framework.Framework

	BeforeAll(func() {
		config := mutationAdmissionConfig()
		config.DeveloperConfiguration = &v1.DeveloperConfiguration{
			FeatureGates: []string{featuregate.AlignCPUsGate, featuregate.WorkloadEncryptionTDX},
		}
		config.ConfidentialCompute = &v1.ConfidentialComputeConfiguration{TDX: &v1.TDXConfiguration{
			Attestation: &v1.TDXAttestationConfiguration{QgsSocketPath: new(mutationQGSSocket)},
		}}
		f = framework.New(framework.WithVMIWebhooks(), framework.WithKubeVirtConfig(config),
			framework.WithKubeVirtAnnotations(map[string]string{v1.EmulatorThreadCompleteToEvenParity: ""}))
		f.Start(context.Background())
	})

	It("applies the exact configured backend defaults and initializes core lifecycle state", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		vmi := mutationVMI()
		vmi.Finalizers = []string{"example.com/preserve"}
		started := time.Now().Truncate(time.Second)
		admitted := admitMutationVMI(ctx, f, ns, vmi)
		Expect(admitted.Spec.Architecture).To(Equal("amd64"))
		Expect(admitted.Spec.Domain.Machine.Type).To(Equal(mutationAMD64Machine))
		Expect(admitted.Spec.Domain.CPU.Model).To(Equal(mutationCPUModel))
		Expect(admitted.Annotations).To(HaveKeyWithValue(v1.PciTopologyVersionAnnotation, v1.PciTopologyVersionV3))
		Expect(admitted.Annotations).NotTo(HaveKey(v1.EmulatorThreadCompleteToEvenParity))
		Expect(admitted.Annotations).NotTo(HaveKey(v1.QGSSocketPathAnnotation), "a configured QGS socket is only copied to a TDX VMI")
		Expect(admitted.Status.RuntimeUser).To(Equal(uint64(107)))
		Expect(admitted.Finalizers).To(ContainElements("example.com/preserve", v1.VirtualMachineInstanceFinalizer))
		Expect(admitted.Status.Phase).To(Equal(v1.Pending))
		Expect(admitted.Status.PhaseTransitionTimestamps).To(HaveLen(1))
		Expect(admitted.Status.PhaseTransitionTimestamps[0].Phase).To(Equal(v1.Pending))
		Expect(admitted.Status.PhaseTransitionTimestamps[0].PhaseTransitionTimestamp.Time).To(BeTemporally(">=", started))
		Expect(admitted.Status.PhaseTransitionTimestamps[0].PhaseTransitionTimestamp.Time).To(BeTemporally("<=", time.Now()))
	})

	It("preserves explicit machine, CPU and topology values on CREATE and does not repeat CREATE mutation on UPDATE", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		vmi := mutationVMI()
		vmi.Spec.Domain.Machine = &v1.Machine{Type: "pc-q35-8.2"}
		vmi.Spec.Domain.CPU = &v1.CPU{Model: "host-passthrough"}
		vmi.Annotations = map[string]string{v1.PciTopologyVersionAnnotation: v1.PciTopologyVersionV2}
		admitted, err := f.VirtClient().VirtualMachineInstance(ns).Create(ctx, vmi, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(admitted.Spec.Domain.Machine.Type).To(Equal("pc-q35-8.2"))
		Expect(admitted.Spec.Domain.CPU.Model).To(Equal("host-passthrough"))
		Expect(admitted.Annotations).To(HaveKeyWithValue(v1.PciTopologyVersionAnnotation, v1.PciTopologyVersionV2))
		updated, err := f.VirtClient().VirtualMachineInstance(ns).Patch(ctx, admitted.Name, types.MergePatchType,
			[]byte(`{"metadata":{"annotations":{"kubevirt.io/pci-topology-version":null}}}`),
			metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Spec.Domain.Machine).To(Equal(admitted.Spec.Domain.Machine))
		Expect(updated.Spec.Domain.CPU).To(Equal(admitted.Spec.Domain.CPU))
		Expect(updated.Annotations).NotTo(HaveKey(v1.PciTopologyVersionAnnotation))
	})

	It("does not annotate a non-PCIe machine", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		vmi := mutationVMI()
		vmi.Spec.Domain.Machine = &v1.Machine{Type: "pc-i440fx-2.12"}
		admitted := admitMutationVMI(ctx, f, ns, vmi)
		Expect(admitted.Spec.Domain.Machine.Type).To(Equal("pc-i440fx-2.12"))
		Expect(admitted.Annotations).NotTo(HaveKey(v1.PciTopologyVersionAnnotation))
	})

	It("copies the parity annotation only for isolated emulator threads", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		admitted := admitMutationVMI(ctx, f, ns, isolatedMutationVMI())
		Expect(admitted.Annotations).To(HaveKeyWithValue(v1.EmulatorThreadCompleteToEvenParity, ""))
		unisolated := isolatedMutationVMI()
		unisolated.Spec.Domain.CPU.IsolateEmulatorThread = false
		admitted = admitMutationVMI(ctx, f, ns, unisolated)
		Expect(admitted.Annotations).NotTo(HaveKey(v1.EmulatorThreadCompleteToEvenParity))
	})

	It("copies the configured QGS socket to a valid TDX VMI", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		admitted := admitMutationVMI(ctx, f, ns, tdxMutationVMI())
		Expect(admitted.Annotations).To(HaveKeyWithValue(v1.QGSSocketPathAnnotation, mutationQGSSocket))
	})
})

var _ = Describe("VMI mutation with optional defaults disabled", Ordered, ContinueOnFailure, func() {
	var f *framework.Framework

	BeforeAll(func() {
		config := mutationAdmissionConfig()
		config.DeveloperConfiguration = &v1.DeveloperConfiguration{FeatureGates: []string{featuregate.Root, featuregate.WorkloadEncryptionTDX}}
		config.ConfidentialCompute = &v1.ConfidentialComputeConfiguration{TDX: &v1.TDXConfiguration{
			Attestation: &v1.TDXAttestationConfiguration{QgsSocketPath: new("")},
		}}
		f = framework.New(framework.WithVMIWebhooks(), framework.WithKubeVirtConfig(config),
			framework.WithKubeVirtAnnotations(map[string]string{v1.EmulatorThreadCompleteToEvenParity: ""}))
		f.Start(context.Background())
	})

	It("does not force the nonroot runtime user when Root is enabled", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		admitted := admitMutationVMI(ctx, f, ns, mutationVMI())
		Expect(admitted.Status.RuntimeUser).To(BeZero())
	})

	It("does not copy parity when AlignCPUs is disabled even if the KubeVirt annotation exists", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		admitted := admitMutationVMI(ctx, f, ns, isolatedMutationVMI())
		Expect(admitted.Annotations).NotTo(HaveKey(v1.EmulatorThreadCompleteToEvenParity))
	})

	It("does not add a QGS annotation when the socket path is explicitly disabled", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		admitted := admitMutationVMI(ctx, f, ns, tdxMutationVMI())
		Expect(admitted.Annotations).NotTo(HaveKey(v1.QGSSocketPathAnnotation))
	})
})

var _ = Describe("VMI parity without the KubeVirt annotation", Ordered, ContinueOnFailure, func() {
	var f *framework.Framework

	BeforeAll(func() {
		config := mutationAdmissionConfig()
		config.DeveloperConfiguration = &v1.DeveloperConfiguration{
			FeatureGates: []string{featuregate.AlignCPUsGate, featuregate.WorkloadEncryptionTDX},
		}
		f = framework.New(framework.WithVMIWebhooks(), framework.WithKubeVirtConfig(config))
		f.Start(context.Background())
	})

	It("does not add parity just because AlignCPUs is enabled", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		admitted := admitMutationVMI(ctx, f, ns, isolatedMutationVMI())
		Expect(admitted.Annotations).NotTo(HaveKey(v1.EmulatorThreadCompleteToEvenParity))
	})

	It("uses the default QGS socket when confidential-compute configuration is omitted", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		admitted := admitMutationVMI(ctx, f, ns, tdxMutationVMI())
		Expect(admitted.Annotations).To(HaveKeyWithValue(v1.QGSSocketPathAnnotation, virtconfig.DefaultQGSSocketPath))
	})
})
