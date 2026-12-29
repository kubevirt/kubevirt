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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/tests/integration/framework"
)

var _ = Describe("VMI admission", Ordered, ContinueOnFailure, func() {
	var f *framework.Framework

	BeforeAll(func() {
		f = framework.New(framework.WithVMIWebhooks())
		f.Start(context.Background())
	})

	It("defaults the backend configuration and initializes the core lifecycle", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		vmi := libvmi.New(libvmi.WithMemoryRequest("128Mi"))
		Expect(vmi.Spec.Domain.Machine).To(BeNil())

		admitted, err := f.VirtClient().VirtualMachineInstance(ns).Create(ctx, vmi, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		Expect(err).NotTo(HaveOccurred())
		Expect(admitted.Spec.Domain.Machine).NotTo(BeNil())
		Expect(admitted.Spec.Domain.Machine.Type).NotTo(BeEmpty())
		Expect(admitted.Spec.Domain.CPU).NotTo(BeNil())
		Expect(admitted.Spec.Domain.CPU.Model).NotTo(BeEmpty())
		Expect(admitted.Finalizers).To(ContainElement(v1.VirtualMachineInstanceFinalizer))
		Expect(admitted.Status.Phase).To(Equal(v1.Pending))
		Expect(admitted.Status.PhaseTransitionTimestamps).To(HaveLen(1))
		Expect(admitted.Status.PhaseTransitionTimestamps[0].Phase).To(Equal(v1.Pending))
	})

	It("preserves explicit backend defaults", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		vmi := libvmi.New(libvmi.WithMemoryRequest("128Mi"), libvmi.WithCPUModel("host-passthrough"))
		admitted, err := f.VirtClient().VirtualMachineInstance(ns).Create(ctx, vmi, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		Expect(err).NotTo(HaveOccurred())
		Expect(admitted.Spec.Domain.CPU.Model).To(Equal("host-passthrough"))
	})

	It("rejects creation with reserved core metadata", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		vmi := libvmi.New(libvmi.WithMemoryRequest("128Mi"))
		vmi.Labels = map[string]string{v1.CreatedByLabel: "user-chosen-owner"}
		_, err := f.VirtClient().VirtualMachineInstance(ns).Create(ctx, vmi, metav1.CreateOptions{})
		Expect(err).To(MatchError(errors.IsInvalid, "IsInvalid"))
		Expect(err).To(MatchError(ContainSubstring("reserved kubevirt.io/ labels")))
		_, err = f.VirtClient().VirtualMachineInstance(ns).Get(ctx, vmi.Name, metav1.GetOptions{})
		Expect(err).To(MatchError(errors.IsNotFound, "IsNotFound"))
	})

	It("allows ordinary metadata updates while protecting status and the spec", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		vmi, err := f.VirtClient().VirtualMachineInstance(ns).Create(ctx,
			libvmi.New(libvmi.WithMemoryRequest("128Mi")), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		// Dry-run updates isolate admission from asynchronous controller writes.
		Eventually(ctx, func(g Gomega) {
			current, getErr := f.VirtClient().VirtualMachineInstance(ns).Get(ctx, vmi.Name, metav1.GetOptions{})
			g.Expect(getErr).NotTo(HaveOccurred())
			opts := metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}}
			statusPatch := []byte(fmt.Sprintf(
				`{"metadata":{"resourceVersion":%q,"annotations":{"example.com/note":"allowed"}},"status":{"phase":"Failed"}}`,
				current.ResourceVersion,
			))
			admitted, updateErr := f.VirtClient().VirtualMachineInstance(ns).Patch(ctx, current.Name, types.MergePatchType, statusPatch, opts)
			g.Expect(updateErr).NotTo(HaveOccurred())
			g.Expect(admitted.Annotations).To(HaveKeyWithValue("example.com/note", "allowed"))
			g.Expect(admitted.Status).To(Equal(current.Status))

			specPatch := []byte(fmt.Sprintf(`{"metadata":{"resourceVersion":%q},"spec":{"hostname":"changed-hostname"}}`, current.ResourceVersion))
			_, updateErr = f.VirtClient().VirtualMachineInstance(ns).Patch(ctx, current.Name, types.MergePatchType, specPatch, opts)
			g.Expect(updateErr).To(MatchError(errors.IsInvalid, "IsInvalid"))
			g.Expect(updateErr).To(MatchError(ContainSubstring("update of VMI object is restricted")))
		}).Should(Succeed())
	})

	It("rejects reserved metadata changes on update", func(ctx SpecContext) {
		ns := f.CreateNamespace(ctx)
		vmi, err := f.VirtClient().VirtualMachineInstance(ns).Create(ctx,
			libvmi.New(libvmi.WithMemoryRequest("128Mi")), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = f.VirtClient().VirtualMachineInstance(ns).Patch(ctx, vmi.Name, types.MergePatchType,
			[]byte(`{"metadata":{"labels":{"kubevirt.io/created-by":"user-chosen-owner"}}}`),
			metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
		Expect(err).To(MatchError(errors.IsInvalid, "IsInvalid"))
		Expect(err).To(MatchError(ContainSubstring("reserved kubevirt.io/ labels")))
	})
})
