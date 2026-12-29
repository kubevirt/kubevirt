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
package migration

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/tests/console"
	"kubevirt.io/kubevirt/tests/decorators"
	"kubevirt.io/kubevirt/tests/framework/kubevirt"
	"kubevirt.io/kubevirt/tests/framework/matcher"
	"kubevirt.io/kubevirt/tests/libkubevirt"
	"kubevirt.io/kubevirt/tests/libkubevirt/config"
	"kubevirt.io/kubevirt/tests/libnet"
	"kubevirt.io/kubevirt/tests/libpod"
	"kubevirt.io/kubevirt/tests/libvmifact"
	"kubevirt.io/kubevirt/tests/libvmops"
	"kubevirt.io/kubevirt/tests/libwait"
	"kubevirt.io/kubevirt/tests/testsuite"
)

var _ = Describe(SIG("Render-affecting VM template metadata rollout", decorators.RequiresTwoSchedulableNodes,
	decorators.VMLiveUpdateRolloutStrategy, Serial, func() {
		var virtClient kubecli.KubevirtClient

		BeforeEach(func() {
			virtClient = kubevirt.Client()
			err := config.RegisterKubevirtConfigChange(
				config.WithWorkloadUpdateStrategy(&v1.KubeVirtWorkloadUpdateStrategy{
					WorkloadUpdateMethods: []v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate},
				}),
				config.WithVMRolloutStrategy(new(v1.VMRolloutStrategyLiveUpdate)),
			)
			Expect(err).ToNot(HaveOccurred())
			currentKv := libkubevirt.GetCurrentKv(virtClient)
			config.WaitForConfigToBePropagatedToComponent(
				"kubevirt.io=virt-controller",
				currentKv.ResourceVersion,
				config.ExpectResourceVersionToBeLessEqualThanConfigVersion,
				time.Minute,
			)
		})

		It("should apply a libvirt log filters change with one automatic live migration", func() {
			const appliedFilters, desiredFilters = "3:remote 1:*", "3:util.json 1:*"

			By("Starting a migratable VM with libvirt log filters")
			vmi := libvmifact.NewAlpine(
				libnet.WithMasqueradeNetworking(),
				libvmi.WithAnnotation(v1.CustomLibvirtLogFiltersAnnotation, appliedFilters),
			)
			vm := libvmi.NewVirtualMachine(vmi, libvmi.WithRunStrategy(v1.RunStrategyHalted))
			vm, err := virtClient.VirtualMachine(testsuite.GetTestNamespace(vm)).Create(context.Background(), vm, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			vm = libvmops.StartVirtualMachine(vm)
			vmi, err = virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToAlpine)

			sourcePod, err := libpod.GetPodByVirtualMachineInstance(vmi, vmi.Namespace)
			Expect(err).ToNot(HaveOccurred())
			Expect(libpod.LookupComputeContainer(sourcePod).Args).To(ContainElements("--libvirt-log-filters", appliedFilters))

			By("Changing the libvirt log filters in the VM template")
			payload, err := patch.New(
				patch.WithReplace("/spec/template/metadata/annotations/"+patch.EscapeJSONPointer(v1.CustomLibvirtLogFiltersAnnotation), desiredFilters),
			).GeneratePayload()
			Expect(err).ToNot(HaveOccurred())
			_, err = virtClient.VirtualMachine(vm.Namespace).Patch(context.Background(), vm.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
			Expect(err).ToNot(HaveOccurred())

			listMigrations := func(g Gomega) []v1.VirtualMachineInstanceMigration {
				migrations, err := virtClient.VirtualMachineInstanceMigration(vm.Namespace).List(context.Background(), metav1.ListOptions{
					LabelSelector: v1.MigrationSelectorLabel + "=" + vm.Name,
				})
				g.Expect(err).ToNot(HaveOccurred())
				return migrations.Items
			}

			By("Expecting one successful automatic live migration")
			var migration v1.VirtualMachineInstanceMigration
			Eventually(func(g Gomega) {
				migrations := listMigrations(g)
				g.Expect(migrations).To(HaveLen(1))
				g.Expect(migrations[0].Annotations).To(HaveKey(v1.WorkloadUpdateMigrationAnnotation))
				g.Expect(migrations[0].Status.Phase).To(Equal(v1.MigrationSucceeded))
				migration = migrations[0]
			}, 5*time.Minute, 2*time.Second).Should(Succeed())

			By("Expecting the target virt-launcher to use the new libvirt log filters")
			targetPod, err := libpod.GetTargetPodForMigration(&migration)
			Expect(err).ToNot(HaveOccurred())
			Expect(libpod.LookupComputeContainer(targetPod).Args).To(ContainElements("--libvirt-log-filters", desiredFilters))
			Expect(libpod.LookupComputeContainer(targetPod).Args).ToNot(ContainElement(appliedFilters))
			Expect(targetPod.Annotations).To(HaveKeyWithValue(v1.CustomLibvirtLogFiltersAnnotation, desiredFilters))

			By("Expecting the source virt-launcher pod to be unchanged")
			source, err := virtClient.CoreV1().Pods(vm.Namespace).Get(context.Background(), sourcePod.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(source.UID).To(Equal(sourcePod.UID))
			Expect(source.Annotations).To(HaveKeyWithValue(v1.CustomLibvirtLogFiltersAnnotation, appliedFilters))
			Expect(libpod.LookupComputeContainer(source).Args).To(ContainElements("--libvirt-log-filters", appliedFilters))

			By("Expecting the same VMI to run on the target without a pending migration or restart")
			Eventually(func(g Gomega) {
				current, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(current.UID).To(Equal(vmi.UID))
				g.Expect(current.Status.MigrationState).ToNot(BeNil())
				g.Expect(current.Status.MigrationState.MigrationUID).To(Equal(migration.UID))
				g.Expect(current.Annotations).To(HaveKeyWithValue(v1.CustomLibvirtLogFiltersAnnotation, desiredFilters))
				g.Expect(current).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineInstanceMigrationRequired))
			}, 2*time.Minute, 2*time.Second).Should(Succeed())
			Expect(matcher.ThisVM(vm)()).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))

			By("Expecting no further migration")
			Consistently(func(g Gomega) {
				g.Expect(listMigrations(g)).To(HaveLen(1))
			}, time.Minute, 5*time.Second).Should(Succeed())
		})
	}))
