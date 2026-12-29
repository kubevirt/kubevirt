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
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/tests/integration/framework"
)

var _ = Describe("VM status admission baseline", Ordered, ContinueOnFailure, func() {
	var f *framework.Framework
	BeforeAll(func() {
		f = framework.New(framework.WithVMStatusWebhook(), framework.WithVMIWebhooks())
		f.Start(context.Background())
	})

	It("validates hotplug requests and revalidates the template against current backend configuration", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		vm := libvmi.NewVirtualMachine(libvmi.New(libvmi.WithMemoryRequest("128Mi")))
		halted := v1.RunStrategyHalted
		vm.Spec.RunStrategy = &halted
		vm.Spec.Running = nil
		vm, err := f.VirtClient().VirtualMachine(ns).Create(ctx, vm, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		request := v1.VirtualMachineVolumeRequest{AddVolumeOptions: &v1.AddVolumeOptions{
			Name: "hotplug",
			Disk: &v1.Disk{Name: "hotplug", Disk: &v1.DiskTarget{Bus: v1.DiskBusSCSI}},
			VolumeSource: &v1.HotplugVolumeSource{PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
				ClaimName: "hotplug-pvc",
			}},
		}}
		patchStatus := func(requests []v1.VirtualMachineVolumeRequest) error {
			patch, marshalErr := json.Marshal(map[string]any{"status": map[string]any{"volumeRequests": requests}})
			Expect(marshalErr).NotTo(HaveOccurred())
			_, patchErr := f.VirtClient().VirtualMachine(ns).Patch(ctx, vm.Name, types.MergePatchType, patch,
				metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}}, "status")
			return patchErr
		}

		Expect(patchStatus([]v1.VirtualMachineVolumeRequest{request})).To(Succeed())
		malformed := request.DeepCopy()
		malformed.RemoveVolumeOptions = &v1.RemoveVolumeOptions{Name: "hotplug"}
		err = patchStatus([]v1.VirtualMachineVolumeRequest{*malformed})
		Expect(err).To(MatchError(errors.IsInvalid, "IsInvalid"))
		Expect(err).To(MatchError(ContainSubstring("not both")))

		f.UpdateKubeVirtConfig(&v1.KubeVirtConfiguration{EmulatedMachines: []string{"unmatched-machine"}})
		DeferCleanup(func() { f.UpdateKubeVirtConfig(&v1.KubeVirtConfiguration{}) })
		err = patchStatus([]v1.VirtualMachineVolumeRequest{request})
		Expect(err).To(MatchError(errors.IsInvalid, "IsInvalid"))
		Expect(err).To(MatchError(ContainSubstring("spec.template.spec.domain.machine.type")))
		Expect(patchStatus(nil)).To(Succeed(), "ordinary status changes do not revalidate the VMI template")
	})
	It("revalidates the live VMI independently of its VM template", func(ctx SpecContext) {
		f.UpdateKubeVirtConfig(&v1.KubeVirtConfiguration{EmulatedMachines: []string{"q35", "pc-q35-8.2"}})
		DeferCleanup(func() { f.UpdateKubeVirtConfig(&v1.KubeVirtConfiguration{}) })
		ns := f.CreateNamespace(ctx)
		vm := libvmi.NewVirtualMachine(
			libvmi.New(libvmi.WithMemoryRequest("128Mi"), libvmi.WithArchitecture("amd64")),
			libvmi.WithRunStrategy(v1.RunStrategyManual),
		)
		vm.Spec.Template.Spec.Domain.Machine = &v1.Machine{Type: "q35"}
		vm, err := f.VirtClient().VirtualMachine(ns).Create(ctx, vm, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		liveVMI := libvmi.New()
		liveVMI.Name = vm.Name
		liveVMI.Spec = *vm.Spec.Template.Spec.DeepCopy()
		liveVMI.Spec.Domain.Machine.Type = "pc-q35-8.2"
		liveVMI.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(vm, v1.VirtualMachineGroupVersionKind)}
		_, err = f.VirtClient().VirtualMachineInstance(ns).Create(ctx, liveVMI, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		request := v1.VirtualMachineVolumeRequest{AddVolumeOptions: &v1.AddVolumeOptions{
			Name: "hotplug",
			Disk: &v1.Disk{Name: "hotplug", Disk: &v1.DiskTarget{Bus: v1.DiskBusSCSI}},
			VolumeSource: &v1.HotplugVolumeSource{PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
				ClaimName: "hotplug-pvc",
			}},
		}}
		patchStatus := func(ready bool) error {
			patch, marshalErr := json.Marshal(map[string]any{"status": map[string]any{
				"ready": ready, "volumeRequests": []v1.VirtualMachineVolumeRequest{request},
			}})
			Expect(marshalErr).NotTo(HaveOccurred())
			_, patchErr := f.VirtClient().VirtualMachine(ns).Patch(ctx, vm.Name, types.MergePatchType, patch,
				metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}}, "status")
			return patchErr
		}

		Expect(patchStatus(true)).To(Succeed(), "both template and live VMI machine types are initially supported")
		f.UpdateKubeVirtConfig(&v1.KubeVirtConfiguration{EmulatedMachines: []string{"q35"}})
		Expect(patchStatus(false)).To(Succeed(), "the unchanged template remains supported when live-VMI validation is skipped")
		err = patchStatus(true)
		Expect(err).To(MatchError(errors.IsInvalid, "IsInvalid"))
		Expect(err).To(MatchError(ContainSubstring("pc-q35-8.2")))
		Expect(err).To(MatchError(ContainSubstring("spec.template.spec.domain.machine.type")))
	})
})
