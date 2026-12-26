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

package compute

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/tests/framework/kubevirt"
	"kubevirt.io/kubevirt/tests/framework/matcher"
	"kubevirt.io/kubevirt/tests/libkubevirt"
	"kubevirt.io/kubevirt/tests/libkubevirt/config"
	"kubevirt.io/kubevirt/tests/libpod"
	"kubevirt.io/kubevirt/tests/libvmifact"
	"kubevirt.io/kubevirt/tests/libvmops"
	"kubevirt.io/kubevirt/tests/testsuite"
)

const (
	templateLabelKey      = "example.com/tier"
	templateAnnotationKey = "example.com/owner"
	externalLabelKey      = "added.example.com/by"
	appliedLogFilters     = "3:remote 1:*"
	desiredLogFilters     = "3:util.json 1:*"
)

var _ = Describe(SIG("VM template metadata", Serial, func() {
	var virtClient kubecli.KubevirtClient

	BeforeEach(func() {
		virtClient = kubevirt.Client()
	})

	setRolloutStrategy := func(strategy v1.VMRolloutStrategy) {
		err := config.RegisterKubevirtConfigChange(config.WithVMRolloutStrategy(new(strategy)))
		Expect(err).ToNot(HaveOccurred())
		currentKv := libkubevirt.GetCurrentKv(virtClient)
		config.WaitForConfigToBePropagatedToComponent(
			"kubevirt.io=virt-controller",
			currentKv.ResourceVersion,
			config.ExpectResourceVersionToBeLessEqualThanConfigVersion,
			time.Minute,
		)
	}

	startVM := func(opts ...libvmi.Option) (*v1.VirtualMachine, *v1.VirtualMachineInstance, *k8sv1.Pod) {
		vm := libvmi.NewVirtualMachine(libvmifact.NewGuestless(opts...), libvmi.WithRunStrategy(v1.RunStrategyHalted))
		vm, err := virtClient.VirtualMachine(testsuite.GetTestNamespace(vm)).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		vm = libvmops.StartVirtualMachine(vm)
		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		pod, err := libpod.GetPodByVirtualMachineInstance(vmi, vmi.Namespace)
		Expect(err).ToNot(HaveOccurred())
		return vm, vmi, pod
	}

	patchVM := func(vm *v1.VirtualMachine, options ...patch.PatchOption) {
		payload, err := patch.New(options...).GeneratePayload()
		Expect(err).ToNot(HaveOccurred())
		_, err = virtClient.VirtualMachine(vm.Namespace).Patch(context.Background(), vm.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
		Expect(err).ToNot(HaveOccurred())
	}

	templateLabel := func(key string) string {
		return "/spec/template/metadata/labels/" + patch.EscapeJSONPointer(key)
	}
	templateAnnotation := func(key string) string {
		return "/spec/template/metadata/annotations/" + patch.EscapeJSONPointer(key)
	}

	// currentMetadata returns the metadata of the VMI and its virt-launcher pod, and checks that
	// neither was replaced.
	currentMetadata := func(g Gomega, vm *v1.VirtualMachine, vmiUID, podUID types.UID) (vmiMeta, podMeta metav1.ObjectMeta) {
		vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(vmi.UID).To(Equal(vmiUID), "the VMI must not be recreated")
		pod, err := libpod.GetPodByVirtualMachineInstance(vmi, vmi.Namespace)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(pod.UID).To(Equal(podUID), "the virt-launcher pod must not be replaced")
		return vmi.ObjectMeta, pod.ObjectMeta
	}

	expectNoMigration := func(g Gomega, vm *v1.VirtualMachine) {
		migrations, err := virtClient.VirtualMachineInstanceMigration(vm.Namespace).List(context.Background(), metav1.ListOptions{
			LabelSelector: v1.MigrationSelectorLabel + "=" + vm.Name,
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(migrations.Items).To(BeEmpty())
	}

	It("should apply ordinary template changes in place with the LiveUpdate rollout strategy", func() {
		setRolloutStrategy(v1.VMRolloutStrategyLiveUpdate)

		By("Starting a VM with a template label and annotation")
		vm, vmi, pod := startVM(
			libvmi.WithLabel(templateLabelKey, "db"),
			libvmi.WithAnnotation(templateAnnotationKey, "team-a"),
		)

		By("Updating the label and the annotation")
		patchVM(vm,
			patch.WithReplace(templateLabel(templateLabelKey), "web"),
			patch.WithReplace(templateAnnotation(templateAnnotationKey), "team-b"),
		)
		Eventually(func(g Gomega) {
			vmiMeta, podMeta := currentMetadata(g, vm, vmi.UID, pod.UID)
			for _, meta := range []metav1.ObjectMeta{vmiMeta, podMeta} {
				g.Expect(meta.Labels).To(HaveKeyWithValue(templateLabelKey, "web"))
				g.Expect(meta.Annotations).To(HaveKeyWithValue(templateAnnotationKey, "team-b"))
			}
		}, 2*time.Minute, time.Second).Should(Succeed())

		By("Adding a label that is not in the template to the VMI and to the pod")
		payload, err := patch.New(patch.WithAdd("/metadata/labels/"+patch.EscapeJSONPointer(externalLabelKey), "someone")).GeneratePayload()
		Expect(err).ToNot(HaveOccurred())
		_, err = virtClient.VirtualMachineInstance(vm.Namespace).Patch(
			context.Background(), vm.Name, types.JSONPatchType, payload, metav1.PatchOptions{},
		)
		Expect(err).ToNot(HaveOccurred())
		_, err = virtClient.CoreV1().Pods(pod.Namespace).Patch(
			context.Background(), pod.Name, types.JSONPatchType, payload, metav1.PatchOptions{},
		)
		Expect(err).ToNot(HaveOccurred())

		By("Removing the label and the annotation from the template")
		patchVM(vm,
			patch.WithRemove(templateLabel(templateLabelKey)),
			patch.WithRemove(templateAnnotation(templateAnnotationKey)),
		)

		By("Expecting the VMI and the pod to carry only the desired keys")
		Eventually(func(g Gomega) {
			vmiMeta, podMeta := currentMetadata(g, vm, vmi.UID, pod.UID)
			for _, meta := range []metav1.ObjectMeta{vmiMeta, podMeta} {
				g.Expect(meta.Labels).ToNot(HaveKey(templateLabelKey))
				g.Expect(meta.Labels).ToNot(HaveKey(externalLabelKey))
				g.Expect(meta.Annotations).ToNot(HaveKey(templateAnnotationKey))
			}
		}, 2*time.Minute, time.Second).Should(Succeed())

		By("Expecting no migration and no restart request")
		Consistently(func(g Gomega) {
			expectNoMigration(g, vm)
			g.Expect(matcher.ThisVM(vm)()).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	})

	It("should leave all template changes for the next start with the Stage rollout strategy", func() {
		setRolloutStrategy(v1.VMRolloutStrategyStage)

		By("Starting a VM with a template label and libvirt log filters")
		vm, vmi, pod := startVM(
			libvmi.WithLabel(templateLabelKey, "db"),
			libvmi.WithAnnotation(v1.CustomLibvirtLogFiltersAnnotation, appliedLogFilters),
		)
		Expect(libpod.LookupComputeContainer(pod).Args).To(ContainElements("--libvirt-log-filters", appliedLogFilters))

		By("Changing the label and the libvirt log filters in the template")
		patchVM(vm,
			patch.WithReplace(templateLabel(templateLabelKey), "web"),
			patch.WithReplace(templateAnnotation(v1.CustomLibvirtLogFiltersAnnotation), desiredLogFilters),
		)

		By("Expecting the running VMI and virt-launcher pod to be left untouched")
		Eventually(matcher.ThisVM(vm), time.Minute, time.Second).Should(matcher.HaveConditionTrue(v1.VirtualMachineRestartRequired))
		Consistently(func(g Gomega) {
			vmiMeta, podMeta := currentMetadata(g, vm, vmi.UID, pod.UID)
			for _, meta := range []metav1.ObjectMeta{vmiMeta, podMeta} {
				g.Expect(meta.Labels).To(HaveKeyWithValue(templateLabelKey, "db"))
				g.Expect(meta.Annotations).To(HaveKeyWithValue(v1.CustomLibvirtLogFiltersAnnotation, appliedLogFilters))
			}
			expectNoMigration(g, vm)
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("Restarting the VM")
		vm = libvmops.StartVirtualMachine(libvmops.StopVirtualMachine(vm))

		By("Expecting the new VMI and virt-launcher pod to use the template values")
		newVMI, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(newVMI.UID).ToNot(Equal(vmi.UID))
		newPod, err := libpod.GetPodByVirtualMachineInstance(newVMI, newVMI.Namespace)
		Expect(err).ToNot(HaveOccurred())
		Expect(newPod.Labels).To(HaveKeyWithValue(templateLabelKey, "web"))
		Expect(libpod.LookupComputeContainer(newPod).Args).To(ContainElements("--libvirt-log-filters", desiredLogFilters))
		Eventually(matcher.ThisVM(vm), time.Minute, time.Second).Should(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))
	})
}))
