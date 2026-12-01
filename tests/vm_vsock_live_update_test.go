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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8smetav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"
	kvcorev1 "kubevirt.io/client-go/kubevirt/typed/core/v1"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	"kubevirt.io/kubevirt/pkg/virt-controller/services"

	"kubevirt.io/kubevirt/tests/console"
	"kubevirt.io/kubevirt/tests/decorators"
	"kubevirt.io/kubevirt/tests/flags"
	"kubevirt.io/kubevirt/tests/framework/cleanup"
	"kubevirt.io/kubevirt/tests/framework/kubevirt"
	. "kubevirt.io/kubevirt/tests/framework/matcher"
	"kubevirt.io/kubevirt/tests/libkubevirt"
	"kubevirt.io/kubevirt/tests/libkubevirt/config"
	"kubevirt.io/kubevirt/tests/libmigration"
	"kubevirt.io/kubevirt/tests/libnet"
	"kubevirt.io/kubevirt/tests/libnode"
	"kubevirt.io/kubevirt/tests/libpod"
	"kubevirt.io/kubevirt/tests/libvmifact"
	"kubevirt.io/kubevirt/tests/libwait"
	"kubevirt.io/kubevirt/tests/testsuite"
)

var _ = Describe("[sig-compute]VSOCK live update", decorators.SigCompute, decorators.SigComputeMigrations,
	decorators.VSOCK, decorators.RequiresTwoSchedulableNodes, decorators.VMLiveUpdateRolloutStrategy, Serial, func() {
		const guestAgentPort = 1234

		var virtClient kubecli.KubevirtClient

		registerRolloutConfig := func(rolloutStrategy *v1.VMRolloutStrategy, methods []v1.WorkloadUpdateMethod) {
			err := config.RegisterKubevirtConfigChange(
				config.WithVMRolloutStrategy(rolloutStrategy),
				config.WithWorkloadUpdateStrategy(&v1.KubeVirtWorkloadUpdateStrategy{WorkloadUpdateMethods: methods}),
			)
			Expect(err).ToNot(HaveOccurred())

			currentKv := libkubevirt.GetCurrentKv(virtClient)
			config.WaitForConfigToBePropagatedToComponent(
				"kubevirt.io=virt-controller",
				currentKv.ResourceVersion,
				config.ExpectResourceVersionToBeLessEqualThanConfigVersion,
				time.Minute)
		}

		createVM := func(vmi *v1.VirtualMachineInstance) (*v1.VirtualMachine, *v1.VirtualMachineInstance) {
			vmi.Namespace = testsuite.GetTestNamespace(vmi)
			vm := libvmi.NewVirtualMachine(vmi, libvmi.WithRunStrategy(v1.RunStrategyAlways))

			vm, err := virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, k8smetav1.CreateOptions{})
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
			EventuallyWithOffset(1, ThisVM(vm), 360*time.Second, 1*time.Second).Should(BeReady())

			return vm, libwait.WaitForSuccessfulVMIStart(vmi)
		}

		createFedoraVM := func(opts ...libvmi.Option) (*v1.VirtualMachine, *v1.VirtualMachineInstance) {
			vmiOpts := append([]libvmi.Option{libnet.WithMasqueradeNetworking()}, opts...)
			return createVM(libvmifact.NewFedora(vmiOpts...))
		}

		createAlpineVM := func(opts ...libvmi.Option) (*v1.VirtualMachine, *v1.VirtualMachineInstance) {
			vmiOpts := append([]libvmi.Option{libnet.WithMasqueradeNetworking()}, opts...)
			return createVM(libvmifact.NewAlpine(vmiOpts...))
		}

		getVMI := func(vm *v1.VirtualMachine) *v1.VirtualMachineInstance {
			vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, k8smetav1.GetOptions{})
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
			return vmi
		}

		vsockCID := func(vm *v1.VirtualMachine) func() *uint32 {
			return func() *uint32 { return getVMI(vm).Status.VSOCKCID }
		}

		requestedVSOCK := func(vm *v1.VirtualMachine) func() *bool {
			return func() *bool { return getVMI(vm).Spec.Domain.Devices.AutoattachVSOCK }
		}

		patchAutoattachVSOCK := func(vm *v1.VirtualMachine, value *bool) {
			patchSet := patch.New()
			if value == nil {
				patchSet.AddOption(patch.WithRemove("/spec/template/spec/domain/devices/autoattachVSOCK"))
			} else {
				patchSet.AddOption(patch.WithAdd("/spec/template/spec/domain/devices/autoattachVSOCK", *value))
			}

			patchBytes, err := patchSet.GeneratePayload()
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
			_, err = virtClient.VirtualMachine(vm.Namespace).Patch(context.Background(), vm.Name, types.JSONPatchType, patchBytes, k8smetav1.PatchOptions{})
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
		}

		expectAutoMigration := func(vmi *v1.VirtualMachineInstance) *v1.VirtualMachineInstanceMigration {
			var autoMigration *v1.VirtualMachineInstanceMigration
			EventuallyWithOffset(1, func() bool {
				migrations, err := virtClient.VirtualMachineInstanceMigration(vmi.Namespace).List(context.Background(), k8smetav1.ListOptions{
					LabelSelector: fmt.Sprintf("%s=%s", v1.MigrationSelectorLabel, vmi.Name),
				})
				if err != nil {
					return false
				}
				for i := range migrations.Items {
					migration := &migrations.Items[i]
					if k8smetav1.HasAnnotation(migration.ObjectMeta, v1.WorkloadUpdateMigrationAnnotation) && migration.Status.Phase != v1.MigrationFailed {
						autoMigration = migration
						return true
					}
				}
				return false
			}, 60*time.Second, time.Second).Should(BeTrue(), "a workload-update migration should be created")
			return autoMigration
		}

		completeLiveEnablement := func(vm *v1.VirtualMachine, vmi *v1.VirtualMachineInstance) *v1.VirtualMachineInstance {
			libmigration.ExpectMigrationToSucceedWithDefaultTimeout(virtClient, expectAutoMigration(vmi))
			EventuallyWithOffset(1, vsockCID(vm), 2*time.Minute, 2*time.Second).ShouldNot(BeNil())
			return getVMI(vm)
		}

		guestBootID := func(vmi *v1.VirtualMachineInstance) string {
			out, err := console.RunCommandAndStoreOutput(vmi, "cat /proc/sys/kernel/random/boot_id", 30*time.Second)
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
			return strings.TrimSpace(out)
		}

		expectGuestVSOCKDevice := func(vmi *v1.VirtualMachineInstance) {
			EventuallyWithOffset(1, func() error {
				return console.RunCommand(vmi, "test -c /dev/vsock", 30*time.Second)
			}, 2*time.Minute, 2*time.Second).Should(Succeed(), "Could not find a vsock device")
		}

		expectVSOCKPending := func(vmi *v1.VirtualMachineInstance) {
			_, err := virtClient.VirtualMachineInstance(vmi.Namespace).VSOCK(
				vmi.Name, &v1.VSOCKOptions{TargetPort: guestAgentPort})
			ExpectWithOffset(1, err).To(HaveOccurred())

			var asyncErr *kvcorev1.AsyncSubresourceError
			ExpectWithOffset(1, errors.As(err, &asyncErr)).To(BeTrue())
			ExpectWithOffset(1, asyncErr.GetStatusCode()).To(Equal(http.StatusConflict))
			ExpectWithOffset(1, asyncErr.Error()).To(ContainSubstring("VSOCK device is not attached yet"))
		}

		BeforeEach(func() {
			if testsuite.Arch != "amd64" && testsuite.Arch != "arm64" {
				Skip("VSOCK live update requires PCIe hotplug support")
			}
			virtClient = kubevirt.Client()
			config.EnableFeatureGate(featuregate.VSOCKHotplugGate)
			registerRolloutConfig(new(v1.VMRolloutStrategyLiveUpdate),
				[]v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate})
		})

		Context("live enablement", func() {
			BeforeEach(func() {
				Expect(flags.KubeVirtExampleGuestAgentPath).ToNot(BeEmpty(), `"example-guest-agent-path" argument is not specified`)
			})

			DescribeTable("should enable VSOCK on a running VM without rebooting the guest", func(useTLS bool) {
				By("Creating a VM without VSOCK")
				vm, vmi := createFedoraVM()
				vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToFedora)
				Expect(vmi.Status.VSOCKCID).To(BeNil())
				bootID := guestBootID(vmi)

				By("Enabling VSOCK in the VM template")
				patchAutoattachVSOCK(vm, new(true))

				By("Waiting for the workload updater to migrate the VM and for the CID to be allocated")
				vmi = completeLiveEnablement(vm, vmi)
				cid := *vmi.Status.VSOCKCID

				By("Ensuring the VM does not require a restart")
				Consistently(ThisVM(vm), 10*time.Second, 1*time.Second).
					Should(HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))

				By("Ensuring the new launcher Pod requests the vhost-vsock device")
				compute, err := libpod.LookupComputeContainerFromVmi(vmi)
				Expect(err).ToNot(HaveOccurred())
				Expect(compute).NotTo(BeNil(), "failed to find compute container")
				quantity, exists := compute.Resources.Limits[services.VhostVsockDevice]
				Expect(exists).To(BeTrue(), "the compute container must request the vhost-vsock device")
				Expect(quantity.Value()).To(Equal(int64(1)))

				By("Ensuring the guest did not reboot")
				Expect(guestBootID(vmi)).To(Equal(bootID))

				By("Ensuring the guest sees the VSOCK device and its CID")
				expectGuestVSOCKDevice(vmi)
				expectGuestVSOCKCID(vmi, guestVisibleVSOCKCID(vmi))

				By("Copying and starting the guest agent")
				copyExampleGuestAgent(vmi)
				Expect(startExampleGuestAgent(vmi, useTLS, guestAgentPort)).To(Succeed())

				By("Echoing a message off the guest via the API")
				expectVSOCKEchoViaAPI(vmi, guestAgentPort, useTLS)

				By("Migrating the VM again")
				later := libmigration.New(vmi.Name, vmi.Namespace)
				later = libmigration.RunMigrationAndExpectToCompleteWithDefaultTimeout(virtClient, later)
				vmi = libmigration.ConfirmVMIPostMigration(virtClient, vmi, later)

				By("Ensuring the enablement survived the later migration")
				Expect(guestBootID(vmi)).To(Equal(bootID))
				expectVSOCKEchoViaAPI(vmi, guestAgentPort, useTLS)
				Expect(getVMI(vm).Status.VSOCKCID).To(HaveValue(Equal(cid)))
			},
				Entry("with TLS on both sides", true),
				Entry("without TLS on both sides", false),
			)

			It("should start the VM with VSOCK from boot after a restart", func() {
				By("Creating a VM without VSOCK")
				vm, vmi := createFedoraVM()
				vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToFedora)
				bootID := guestBootID(vmi)

				By("Enabling VSOCK in the VM template")
				patchAutoattachVSOCK(vm, new(true))
				completeLiveEnablement(vm, vmi)

				By("Restarting the VM with only boot-time VSOCK enabled")
				config.DisableFeatureGate(featuregate.VSOCKHotplugGate)
				vmi = getVMI(vm)
				err := virtClient.VirtualMachine(vm.Namespace).Stop(context.Background(), vm.Name, &v1.StopOptions{GracePeriod: new(int64(0))})
				Expect(err).ToNot(HaveOccurred())
				Expect(libwait.WaitForVirtualMachineToDisappearWithTimeout(vmi, 120*time.Second)).To(Succeed())

				err = virtClient.VirtualMachine(vm.Namespace).Start(context.Background(), vm.Name, &v1.StartOptions{})
				Expect(err).ToNot(HaveOccurred())
				Eventually(ThisVM(vm), 480*time.Second, 1*time.Second).Should(BeReady())
				vmi = libwait.WaitForSuccessfulVMIStart(vmi)

				By("Ensuring the VM started with VSOCK from boot")
				Expect(vmi.Status.VSOCKCID).NotTo(BeNil())
				vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToFedora)
				expectGuestVSOCKDevice(vmi)
				expectGuestVSOCKCID(vmi, guestVisibleVSOCKCID(vmi))
				Expect(guestBootID(vmi)).NotTo(Equal(bootID))
			})
		})

		Context("policy and pending-state handling", func() {
			It("should keep boot-time VSOCK available with VSOCKHotplug disabled", func() {
				config.DisableFeatureGate(featuregate.VSOCKHotplugGate)
				vm, vmi := createAlpineVM(libvmi.WithAutoattachVSOCK(true))
				vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToAlpine)
				Expect(vmi.Status.VSOCKCID).NotTo(BeNil())
				Consistently(ThisVM(vm), 10*time.Second, time.Second).
					Should(HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))
			})

			It("should activate a staged request when VSOCKHotplug is enabled without another template edit", func() {
				config.DisableFeatureGate(featuregate.VSOCKHotplugGate)
				vm, vmi := createAlpineVM()
				vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToAlpine)
				bootID := guestBootID(vmi)

				By("Staging VSOCK enablement while its hotplug gate is disabled")
				patchAutoattachVSOCK(vm, new(true))
				Eventually(ThisVM(vm), 2*time.Minute, 2*time.Second).
					Should(HaveConditionTrueWithReason(v1.VirtualMachineRestartRequired, "VSOCKHotplugGateDisabled"))
				Expect(getVMI(vm).Spec.Domain.Devices.AutoattachVSOCK).To(BeNil())

				By("Enabling the hotplug gate without editing the VM")
				config.EnableFeatureGate(featuregate.VSOCKHotplugGate)
				completeLiveEnablement(vm, vmi)
				Eventually(ThisVM(vm), time.Minute, time.Second).
					Should(HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))
				Expect(guestBootID(getVMI(vm))).To(Equal(bootID))
			})

			It("should require a restart without PCIe hotplug support and leave the VMI unchanged", func() {
				vm, vmi := createAlpineVM(libvmi.WithAnnotation(v1.PlacePCIDevicesOnRootComplex, "true"))
				vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToAlpine)

				patchAutoattachVSOCK(vm, new(true))
				Eventually(ThisVM(vm), 2*time.Minute, 2*time.Second).
					Should(HaveConditionTrueWithReason(v1.VirtualMachineRestartRequired, "VSOCKPCIeHotplugUnsupported"))
				Consistently(requestedVSOCK(vm), 10*time.Second, 2*time.Second).Should(BeNil())
				Expect(getVMI(vm).Status.VSOCKCID).To(BeNil())
			})

			It("should report RestartRequired and leave the VMI unchanged with the Stage rollout strategy", func() {
				registerRolloutConfig(new(v1.VMRolloutStrategyStage),
					[]v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate})

				By("Creating a VM without VSOCK")
				vm, vmi := createAlpineVM()
				vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToAlpine)

				By("Enabling VSOCK in the VM template")
				patchAutoattachVSOCK(vm, new(true))

				By("Expecting RestartRequired with the rollout-strategy reason")
				Eventually(ThisVM(vm), 2*time.Minute, 2*time.Second).Should(And(
					HaveConditionTrueWithReason(v1.VirtualMachineRestartRequired, "VSOCKRolloutStrategyIneligible"),
					HaveConditionTrueWithMessage(v1.VirtualMachineRestartRequired,
						"VSOCK hotplug is only available with the LiveUpdate VM rollout strategy"),
				))

				By("Expecting the VMI to be left unchanged")
				Consistently(requestedVSOCK(vm), 10*time.Second, 2*time.Second).Should(BeNil())
				Expect(getVMI(vm).Status.VSOCKCID).To(BeNil())
			})

			It("should report RestartRequired without the LiveMigrate workload update method", func() {
				registerRolloutConfig(new(v1.VMRolloutStrategyLiveUpdate), []v1.WorkloadUpdateMethod{})

				By("Creating a VM without VSOCK")
				vm, vmi := createAlpineVM()
				vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToAlpine)

				By("Enabling VSOCK in the VM template")
				patchAutoattachVSOCK(vm, new(true))

				By("Expecting RestartRequired with the workload-method reason")
				Eventually(ThisVM(vm), 2*time.Minute, 2*time.Second).Should(And(
					HaveConditionTrueWithReason(v1.VirtualMachineRestartRequired, "VSOCKLiveMigrateMissing"),
					HaveConditionTrueWithMessage(v1.VirtualMachineRestartRequired,
						"VSOCK hotplug requires the LiveMigrate workload update method"),
				))

				By("Expecting the VMI to be left unchanged")
				Consistently(requestedVSOCK(vm), 10*time.Second, 2*time.Second).Should(BeNil())
			})

			It("should keep the device and require a restart when VSOCK is removed from the template", func() {
				By("Creating a VM with VSOCK enabled")
				vm, vmi := createAlpineVM(libvmi.WithAutoattachVSOCK(true))
				vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToAlpine)
				Expect(vmi.Status.VSOCKCID).NotTo(BeNil())
				expectGuestVSOCKDevice(vmi)

				By("Removing VSOCK from the VM template")
				patchAutoattachVSOCK(vm, nil)

				By("Expecting RestartRequired with the removal reason")
				Eventually(ThisVM(vm), 2*time.Minute, 2*time.Second).Should(And(
					HaveConditionTrueWithReason(v1.VirtualMachineRestartRequired, "VSOCKRemovalRequiresRestart"),
					HaveConditionTrueWithMessage(v1.VirtualMachineRestartRequired,
						"VSOCK removed in template spec. Restart the VM to remove the applied VSOCK configuration"),
				))

				By("Expecting the device to stay attached to the running VMI")
				Consistently(vsockCID(vm), 10*time.Second, 2*time.Second).ShouldNot(BeNil())
				Expect(getVMI(vm).Spec.Domain.Devices.AutoattachVSOCK).To(HaveValue(BeTrue()))
				expectGuestVSOCKDevice(vmi)
			})

			DescribeTable("should preserve an applied request when prerequisites change",
				func(change func(vm *v1.VirtualMachine), hostDeviceAvailable, withdrawn bool) {
					Expect(flags.KubeVirtExampleGuestAgentPath).ToNot(BeEmpty(), `"example-guest-agent-path" argument is not specified`)
					By("Pinning the VM to a single node to keep the workload-update migration pending")
					nodes := libnode.GetAllSchedulableNodes(virtClient)
					Expect(len(nodes.Items)).To(BeNumerically(">=", 2))
					label := cleanup.TestLabelForNamespace(testsuite.GetTestNamespace(nil))
					libnode.AddLabelToNode(nodes.Items[0].Name, label, "vsock")
					DeferCleanup(func() {
						for _, node := range nodes.Items {
							libnode.RemoveLabelFromNode(node.Name, label)
						}
					})
					template := libvmifact.NewFedora(
						libnet.WithMasqueradeNetworking(),
						libvmi.WithNodeAffinityForLabel(label, "vsock"),
					)

					By("Creating a VM without VSOCK")
					vm, vmi := createVM(template)
					vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToFedora)
					bootID := guestBootID(vmi)

					By("Enabling VSOCK in the VM template")
					patchAutoattachVSOCK(vm, new(true))

					By("Waiting for the VMI to request VSOCK")
					Eventually(requestedVSOCK(vm), 2*time.Minute, 2*time.Second).Should(HaveValue(BeTrue()))

					By("Waiting for the workload-update migration to be created")
					stuck := expectAutoMigration(vmi)
					Expect(getVMI(vm)).To(HaveConditionTrue(v1.VirtualMachineInstanceMigrationRequired))

					By("Expecting the CID to stay unallocated while the migration cannot complete")
					Consistently(vsockCID(vm), 30*time.Second, 5*time.Second).Should(BeNil())

					By("Expecting VSOCK connections to be rejected as pending")
					expectVSOCKPending(getVMI(vm))

					By("Changing prerequisites after the request has been applied")
					change(vm)

					By("Expecting the applied request to remain on the VMI")
					Consistently(requestedVSOCK(vm), 10*time.Second, 2*time.Second).Should(HaveValue(BeTrue()))

					if withdrawn {
						Eventually(ThisVM(vm), 2*time.Minute, 2*time.Second).
							Should(HaveConditionTrueWithReason(v1.VirtualMachineRestartRequired, "VSOCKRemovalRequiresRestart"))
					} else {
						Consistently(ThisVM(vm), 10*time.Second, 2*time.Second).
							Should(HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))
					}
					Expect(getVMI(vm).Status.VSOCKCID).To(BeNil())
					expectVSOCKPending(getVMI(vm))

					By("Allowing the migration to schedule on the remaining nodes without another VM edit")
					for _, node := range nodes.Items[1:] {
						libnode.AddLabelToNode(node.Name, label, "vsock")
					}

					if hostDeviceAvailable {
						libmigration.ExpectMigrationToSucceedWithDefaultTimeout(virtClient, stuck)
					} else {
						By("Expecting the request to stay pending while no node provides the host device")
						Consistently(vsockCID(vm), 30*time.Second, 5*time.Second).Should(BeNil())
						Expect(getVMI(vm).Spec.Domain.Devices.AutoattachVSOCK).To(HaveValue(BeTrue()))
						expectVSOCKPending(getVMI(vm))

						By("Restoring the host device without another VM edit")
						config.EnableFeatureGate(featuregate.VSOCKGate)
					}
					Eventually(vsockCID(vm), time.Duration(flags.MigrationTimeout())*time.Second, 2*time.Second).ShouldNot(BeNil())
					vmi = getVMI(vm)
					Expect(vmi.Spec.Domain.Devices.AutoattachVSOCK).To(HaveValue(BeTrue()))
					Expect(guestBootID(vmi)).To(Equal(bootID))
					expectGuestVSOCKDevice(vmi)
					expectGuestVSOCKCID(vmi, guestVisibleVSOCKCID(vmi))
					copyExampleGuestAgent(vmi)
					Expect(startExampleGuestAgent(vmi, false, guestAgentPort)).To(Succeed())
					expectVSOCKEchoViaAPI(vmi, guestAgentPort, false)

					if withdrawn {
						By("Expecting the restart requirement to persist after the device was attached")
						Eventually(ThisVM(vm), 2*time.Minute, 2*time.Second).
							Should(HaveConditionTrueWithReason(v1.VirtualMachineRestartRequired, "VSOCKRemovalRequiresRestart"))
					}
				},
				Entry("VSOCKHotplug disabled", func(_ *v1.VirtualMachine) {
					config.DisableFeatureGate(featuregate.VSOCKHotplugGate)
				}, true, false),
				Entry("VSOCK disabled", func(_ *v1.VirtualMachine) {
					config.DisableFeatureGate(featuregate.VSOCKGate)
					Eventually(func() int {
						nodes := libnode.GetAllSchedulableNodes(virtClient)
						advertising := 0
						for i := range nodes.Items {
							quantity := nodes.Items[i].Status.Allocatable[services.VhostVsockDevice]
							if quantity.Sign() > 0 {
								advertising++
							}
						}
						return advertising
					}, time.Minute, 2*time.Second).Should(BeZero(), "nodes should stop advertising the vhost-vsock device")
				}, false, false),
				Entry("rollout strategy changed to Stage", func(_ *v1.VirtualMachine) {
					registerRolloutConfig(new(v1.VMRolloutStrategyStage), []v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate})
				}, true, false),
				Entry("LiveMigrate removed", func(_ *v1.VirtualMachine) {
					registerRolloutConfig(new(v1.VMRolloutStrategyLiveUpdate), []v1.WorkloadUpdateMethod{})
				}, true, false),
				Entry("request withdrawn before CID assignment", func(vm *v1.VirtualMachine) {
					patchAutoattachVSOCK(vm, nil)
				}, true, true),
			)
		})
	})
