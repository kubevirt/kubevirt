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

package vm

import (
	"context"
	"encoding/json"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	k8score "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	virtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"

	com "kubevirt.io/kubevirt/pkg/handler-launcher-com"
	instancetypecontroller "kubevirt.io/kubevirt/pkg/instancetype/controller/vm"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/testutils"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
)

var _ = Describe("VSOCK live update", func() {
	var (
		controller        *Controller
		virtFakeClient    *kubevirtfake.Clientset
		kvStore           cache.Store
		patchedVMI        *virtv1.VirtualMachineInstance
		vsockRemoved      bool
		patchResourceVer  string
		config            *virtconfig.ClusterConfig
		recorder          *record.FakeRecorder
		addVMI            func(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachineInstance
		withRollout       func(strategy virtv1.VMRolloutStrategy)
		withWorkloadMeths func(methods ...virtv1.WorkloadUpdateMethod)
		withFeatureGates  func(gates ...string)
		disableVSOCKGate  func()
	)

	newVM := func(vsock *bool) *virtv1.VirtualMachine {
		return &virtv1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "testvm",
				Namespace: metav1.NamespaceDefault,
				UID:       "vm-uid",
			},
			Spec: virtv1.VirtualMachineSpec{
				Running: new(true),
				Template: &virtv1.VirtualMachineInstanceTemplateSpec{
					Spec: virtv1.VirtualMachineInstanceSpec{
						Domain: virtv1.DomainSpec{
							Devices: virtv1.Devices{
								AutoattachVSOCK: vsock,
							},
						},
					},
				},
			},
		}
	}

	newRunningVMI := func(vsock *bool, cid *uint32) *virtv1.VirtualMachineInstance {
		vmi := libvmi.New(
			libvmi.WithName("testvm"),
			libvmi.WithNamespace(metav1.NamespaceDefault),
		)
		vmi.ResourceVersion = "42"
		vmi.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(
			newVM(nil), virtv1.VirtualMachineGroupVersionKind)}
		vmi.Spec.Domain.Devices.AutoattachVSOCK = vsock
		vmi.Status.Phase = virtv1.Running
		vmi.Status.VSOCKCID = cid
		return vmi
	}

	BeforeEach(func() {
		virtFakeClient = kubevirtfake.NewSimpleClientset()
		virtFakeClient.PrependReactor("patch", "virtualmachineinstances", func(action testing.Action) (bool, runtime.Object, error) {
			patchAction, ok := action.(testing.PatchActionImpl)
			Expect(ok).To(BeTrue())
			var ops []map[string]any
			Expect(json.Unmarshal(patchAction.Patch, &ops)).To(Succeed())
			for _, op := range ops {
				if op["path"] == "/spec/domain/devices/autoattachVSOCK" {
					patchedVMI = &virtv1.VirtualMachineInstance{}
					if value, exists := op["value"]; exists {
						if enabled, ok := value.(bool); ok {
							patchedVMI.Spec.Domain.Devices.AutoattachVSOCK = &enabled
						}
					} else {
						vsockRemoved = true
					}
				}
				if op["path"] == "/metadata/resourceVersion" {
					patchResourceVer = op["value"].(string)
				}
			}
			return false, nil, nil
		})

		ctrl := gomock.NewController(GinkgoT())
		virtClient := kubecli.NewMockKubevirtClient(ctrl)
		virtClient.EXPECT().VirtualMachineInstance(metav1.NamespaceDefault).Return(
			virtFakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault),
		).AnyTimes()

		config, _, kvStore = testutils.NewFakeClusterConfigUsingKVConfig(&virtv1.KubeVirtConfiguration{})
		recorder = record.NewFakeRecorder(100)
		patchedVMI = nil
		vsockRemoved = false
		patchResourceVer = ""

		controller = &Controller{
			clientset:              virtClient,
			recorder:               recorder,
			clusterConfig:          config,
			kubeVirtStore:          kvStore,
			instancetypeController: instancetypecontroller.NewControllerStub(),
		}

		// All configuration helpers update the same KubeVirt object, so they
		// compose instead of replacing each other.
		updateKV := func(mutate func(spec *virtv1.KubeVirtSpec)) {
			const kvKey = "kubevirt/kubevirt"
			kv := &virtv1.KubeVirt{
				ObjectMeta: metav1.ObjectMeta{Name: "kubevirt", Namespace: "kubevirt"},
			}
			if obj, exists, err := kvStore.GetByKey(kvKey); err == nil && exists {
				kv = obj.(*virtv1.KubeVirt).DeepCopy()
			}
			mutate(&kv.Spec)
			testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)
		}
		withRollout = func(strategy virtv1.VMRolloutStrategy) {
			updateKV(func(spec *virtv1.KubeVirtSpec) {
				spec.Configuration.VMRolloutStrategy = &strategy
			})
		}
		withWorkloadMeths = func(methods ...virtv1.WorkloadUpdateMethod) {
			updateKV(func(spec *virtv1.KubeVirtSpec) {
				spec.WorkloadUpdateStrategy.WorkloadUpdateMethods = methods
			})
		}
		withFeatureGates = func(gates ...string) {
			updateKV(func(spec *virtv1.KubeVirtSpec) {
				spec.Configuration.DeveloperConfiguration = &virtv1.DeveloperConfiguration{FeatureGates: gates}
			})
		}
		disableVSOCKGate = func() {
			updateKV(func(spec *virtv1.KubeVirtSpec) {
				spec.Configuration.DeveloperConfiguration = &virtv1.DeveloperConfiguration{DisabledFeatureGates: []string{"VSOCK"}}
			})
		}

		addVMI = func(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachineInstance {
			created, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Create(
				context.Background(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			return created
		}

		withRollout(virtv1.VMRolloutStrategyLiveUpdate)
		withWorkloadMeths(virtv1.WorkloadUpdateMethodLiveMigrate)
	})

	Context("eligibility", func() {
		It("should be eligible with gate, LiveUpdate rollout and LiveMigrate method on a migratable VMI", func() {
			withFeatureGates("VSOCK")
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)
			Expect(controller.isVSOCKLiveUpdateEligible(vmi)).To(BeTrue())
		})

		DescribeTable("should not be eligible", func(setup func(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachineInstance) {
			Expect(controller.isVSOCKLiveUpdateEligible(setup(newRunningVMI(nil, nil)))).To(BeFalse())
		},
			Entry("when the VSOCK gate is disabled", func(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachineInstance {
				disableVSOCKGate()
				return vmi
			}),
			Entry("with the Stage rollout strategy", func(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachineInstance {
				withFeatureGates("VSOCK")
				withRollout(virtv1.VMRolloutStrategyStage)
				return vmi
			}),
			Entry("without the LiveMigrate workload update method", func(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachineInstance {
				withFeatureGates("VSOCK")
				withWorkloadMeths()
				return vmi
			}),
			Entry("with a non-migratable VMI", func(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachineInstance {
				withFeatureGates("VSOCK")
				return vmi
			}),
		)
	})

	Context("enablement request", func() {
		BeforeEach(func() {
			withFeatureGates("VSOCK")
		})

		It("should patch the running VMI when the request is eligible", func() {
			vm := newVM(new(true))
			vmi := addVMI(newRunningVMI(nil, nil))
			addMigratableCondition(vmi)

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).NotTo(BeNil())
			Expect(patchedVMI.Spec.Domain.Devices.AutoattachVSOCK).To(Equal(new(true)))
			Expect(patchResourceVer).To(Equal(vmi.ResourceVersion))
		})

		It("should not patch a VMI that already requests VSOCK", func() {
			vm := newVM(new(true))
			vmi := newRunningVMI(new(true), nil)
			addMigratableCondition(vmi)

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
		})

		It("should not patch when the CID is allocated", func() {
			vm := newVM(new(true))
			vmi := newRunningVMI(nil, pointer.P[uint32](42))
			addMigratableCondition(vmi)

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
		})

		It("should defer while a migration is in progress", func() {
			vm := newVM(new(true))
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)
			now := metav1.Now()
			vmi.Status.MigrationState = &virtv1.VirtualMachineInstanceMigrationState{
				StartTimestamp: &now,
			}

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
			Expect(readEvent(recorder)).To(ContainSubstring("Deferring VSOCK live update"))
		})

		It("should defer while the infrastructure is not settled", func() {
			vm := newVM(new(true))
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)

			// An infrastructure update in progress: the observed deployment
			// no longer matches the target deployment.
			obj, exists, err := kvStore.GetByKey("kubevirt/kubevirt")
			Expect(err).NotTo(HaveOccurred())
			Expect(exists).To(BeTrue())
			updating := obj.(*virtv1.KubeVirt).DeepCopy()
			updating.Status.ObservedDeploymentID = "observed-1"
			updating.Status.TargetDeploymentID = "target-2"
			Expect(kvStore.Update(updating)).To(Succeed())

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
			Expect(readEvent(recorder)).To(ContainSubstring("Deferring VSOCK live update"))
		})
	})

	Context("cancellation and reporting", func() {
		bootSpec := func(vsock *bool) *virtv1.VirtualMachineSpec {
			vm := newVM(vsock)
			return &vm.Spec
		}

		BeforeEach(func() {
			withFeatureGates("VSOCK")
		})

		It("should restore the boot revision's value of a withdrawn pending request", func() {
			vm := newVM(nil)
			vmi := addVMI(newRunningVMI(new(true), nil))
			addMigratableCondition(vmi)

			Expect(controller.syncVSOCKLiveUpdate(bootSpec(new(false)), vm, vmi)).To(Succeed())
			Expect(patchedVMI).NotTo(BeNil())
			Expect(patchedVMI.Spec.Domain.Devices.AutoattachVSOCK).To(Equal(new(false)))
			Expect(patchResourceVer).To(Equal(vmi.ResourceVersion))
		})

		It("should restore an unset boot value with a remove operation", func() {
			vm := newVM(nil)
			vmi := addVMI(newRunningVMI(new(true), nil))
			addMigratableCondition(vmi)

			Expect(controller.syncVSOCKLiveUpdate(bootSpec(nil), vm, vmi)).To(Succeed())
			Expect(vsockRemoved).To(BeTrue(), "expected a remove operation")
		})

		It("should not revert a request whose CID was allocated", func() {
			vm := newVM(nil)
			vmi := newRunningVMI(new(true), pointer.P[uint32](42))
			addMigratableCondition(vmi)

			Expect(controller.syncVSOCKLiveUpdate(bootSpec(nil), vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
		})

		It("should keep a pending eligible request", func() {
			vm := newVM(new(true))
			vmi := newRunningVMI(new(true), nil)
			addMigratableCondition(vmi)

			Expect(controller.syncVSOCKLiveUpdate(bootSpec(new(false)), vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
		})

		It("should revert a pending request that lost its eligibility", func() {
			withRollout(virtv1.VMRolloutStrategyStage)
			vm := newVM(new(true))
			vmi := addVMI(newRunningVMI(new(true), nil))
			addMigratableCondition(vmi)

			Expect(controller.syncVSOCKLiveUpdate(bootSpec(new(false)), vm, vmi)).To(Succeed())
			Expect(patchedVMI).NotTo(BeNil())
			Expect(patchedVMI.Spec.Domain.Devices.AutoattachVSOCK).To(Equal(new(false)))
		})
	})

	Context("restart requirement evaluation", func() {
		bootVM := func(vsock *bool) *virtv1.VirtualMachine { return newVM(vsock) }

		It("should not report a restart requirement for an applied enablement after a switch to Stage", func() {
			withRollout(virtv1.VMRolloutStrategyStage)
			lastSeenVM := bootVM(new(false))
			currentVM := newVM(new(true))
			vmi := newRunningVMI(new(true), pointer.P[uint32](42))

			Expect(vsockEnablementAppliedToVMI(lastSeenVM, currentVM, vmi)).To(BeTrue())
			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, currentVM, vmi)).To(BeFalse())
		})

		It("should not report a restart requirement for a pending eligible request", func() {
			withFeatureGates("VSOCK")
			lastSeenVM := bootVM(new(false))
			currentVM := newVM(new(true))
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)

			Expect(vsockEnablementPending(lastSeenVM, currentVM, vmi)).To(BeTrue())
			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, currentVM, vmi)).To(BeFalse())
		})

		DescribeTable("should report an explanatory message for an ineligible request",
			func(setup func(vmi *virtv1.VirtualMachineInstance), expectedReason, expectedMessage string) {
				lastSeenVM := bootVM(new(false))
				vm := newVM(new(true))
				vmi := newRunningVMI(nil, nil)
				setup(vmi)

				Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeTrue())
				cond := getCondition(vm, virtv1.VirtualMachineRestartRequired)
				Expect(cond).NotTo(BeNil())
				Expect(cond.Reason).To(Equal(expectedReason))
				Expect(cond.Message).To(Equal(expectedMessage))
			},
			Entry("when the VSOCK gate is disabled",
				func(vmi *virtv1.VirtualMachineInstance) {
					addMigratableCondition(vmi)
					disableVSOCKGate()
				},
				vsockGateDisabledReason, "VSOCK hotplug requires the VSOCK feature gate to be enabled",
			),
			Entry("with the Stage rollout strategy",
				func(vmi *virtv1.VirtualMachineInstance) {
					addMigratableCondition(vmi)
					withRollout(virtv1.VMRolloutStrategyStage)
				},
				vsockRolloutStrategyReason, "VSOCK hotplug is only available with the LiveUpdate VM rollout strategy",
			),
			Entry("without the LiveMigrate workload update method",
				func(vmi *virtv1.VirtualMachineInstance) {
					addMigratableCondition(vmi)
					withWorkloadMeths()
				},
				vsockLiveMigrateMissingReason, "VSOCK hotplug requires the LiveMigrate workload update method",
			),
			Entry("with a non-migratable VMI",
				func(vmi *virtv1.VirtualMachineInstance) {},
				vsockNotMigratableReason, "VSOCK hotplug is only available for migratable VMs",
			),
		)

		It("should keep the generic message when other changes require a restart too", func() {
			withRollout(virtv1.VMRolloutStrategyStage)
			lastSeenVM := bootVM(new(false))
			vm := newVM(new(true))
			vm.Spec.Template.Spec.Domain.Firmware = &virtv1.Firmware{UUID: "b5bb2c0b-31ab-4e75-b0b3-bd2d1a1d4b0f"}
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeTrue())
			cond := getCondition(vm, virtv1.VirtualMachineRestartRequired)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Message).To(Equal("a non-live-updatable field was changed in the template spec"))
		})

		It("should report a restart requirement for a removal after a live enablement", func() {
			lastSeenVM := bootVM(new(false))
			vm := newVM(nil)
			vmi := newRunningVMI(new(true), pointer.P[uint32](42))

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeTrue())
			cond := getCondition(vm, virtv1.VirtualMachineRestartRequired)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(vsockRemovalRestartReason))
			Expect(cond.Message).To(ContainSubstring("VSOCK removed in template spec"))
		})

		It("should report a restart requirement for a removal requested at boot time", func() {
			lastSeenVM := bootVM(new(true))
			vm := newVM(new(false))
			vmi := newRunningVMI(new(true), pointer.P[uint32](42))

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeTrue())
			cond := getCondition(vm, virtv1.VirtualMachineRestartRequired)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(vsockRemovalRestartReason))
			Expect(cond.Message).To(ContainSubstring("VSOCK removed in template spec"))
		})

		It("should reflect an attachment failure as a restart requirement", func() {
			lastSeenVM := bootVM(new(false))
			vm := newVM(new(true))
			vmi := newRunningVMI(new(true), pointer.P[uint32](42))
			vmi.Status.Conditions = []virtv1.VirtualMachineInstanceCondition{
				{
					Type:   virtv1.VirtualMachineInstanceSynchronized,
					Status: k8score.ConditionFalse,
					Reason: com.VSOCKHotplugFailedReason,
				},
			}

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeTrue())
			cond := getCondition(vm, virtv1.VirtualMachineRestartRequired)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(vsockAttachmentFailedReason))
			Expect(cond.Message).To(ContainSubstring("VSOCK live attachment failed"))
		})

		It("should not report an attachment failure of an unrelated VMI state", func() {
			lastSeenVM := bootVM(new(false))
			vm := newVM(new(true))
			vmi := newRunningVMI(new(true), pointer.P[uint32](42))

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeFalse())
			Expect(getCondition(vm, virtv1.VirtualMachineRestartRequired)).To(BeNil())
		})

		It("should not rewrite the restart condition on repeated syncs", func() {
			withRollout(virtv1.VMRolloutStrategyStage)
			lastSeenVM := bootVM(new(false))
			vm := newVM(new(true))
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeTrue())
			first := *getCondition(vm, virtv1.VirtualMachineRestartRequired)

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeTrue())
			Expect(*getCondition(vm, virtv1.VirtualMachineRestartRequired)).To(Equal(first))
		})
	})

	Context("KubeVirt update requeue", func() {
		var queue workqueue.TypedRateLimitingInterface[string]

		BeforeEach(func() {
			queue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			for i := range 3 {
				vm := newVM(nil)
				vm.Name = fmt.Sprintf("testvm-%d", i)
				Expect(indexer.Add(vm)).To(Succeed())
			}
			controller.Queue = queue
			controller.vmIndexer = indexer
		})

		kvWith := func(mutate func(kv *virtv1.KubeVirt)) *virtv1.KubeVirt {
			kv := &virtv1.KubeVirt{
				ObjectMeta: metav1.ObjectMeta{Name: "kubevirt", Namespace: "kubevirt"},
			}
			mutate(kv)
			return kv
		}

		DescribeTable("should requeue all VMs only for eligibility-relevant changes",
			func(oldKV, newKV *virtv1.KubeVirt, expectRequeue bool) {
				controller.handleKubeVirtUpdate(oldKV, newKV)
				if expectRequeue {
					Expect(queue.Len()).To(Equal(3))
				} else {
					Expect(queue.Len()).To(BeZero())
				}
			},
			Entry("rollout strategy changed",
				kvWith(func(kv *virtv1.KubeVirt) {
					s := virtv1.VMRolloutStrategyStage
					kv.Spec.Configuration.VMRolloutStrategy = &s
				}),
				kvWith(func(kv *virtv1.KubeVirt) {
					s := virtv1.VMRolloutStrategyLiveUpdate
					kv.Spec.Configuration.VMRolloutStrategy = &s
				}),
				true,
			),
			Entry("rollout strategy unchanged",
				kvWith(func(kv *virtv1.KubeVirt) {
					s := virtv1.VMRolloutStrategyLiveUpdate
					kv.Spec.Configuration.VMRolloutStrategy = &s
				}),
				kvWith(func(kv *virtv1.KubeVirt) {
					s := virtv1.VMRolloutStrategyLiveUpdate
					kv.Spec.Configuration.VMRolloutStrategy = &s
				}),
				false,
			),
			Entry("feature gate added",
				kvWith(func(kv *virtv1.KubeVirt) {}),
				kvWith(func(kv *virtv1.KubeVirt) {
					kv.Spec.Configuration.DeveloperConfiguration = &virtv1.DeveloperConfiguration{FeatureGates: []string{"VSOCK"}}
				}),
				true,
			),
			Entry("feature gate disabled",
				kvWith(func(kv *virtv1.KubeVirt) {}),
				kvWith(func(kv *virtv1.KubeVirt) {
					kv.Spec.Configuration.DeveloperConfiguration = &virtv1.DeveloperConfiguration{DisabledFeatureGates: []string{"VSOCK"}}
				}),
				true,
			),
			Entry("workload update methods changed",
				kvWith(func(kv *virtv1.KubeVirt) {}),
				kvWith(func(kv *virtv1.KubeVirt) {
					kv.Spec.WorkloadUpdateStrategy.WorkloadUpdateMethods = []virtv1.WorkloadUpdateMethod{virtv1.WorkloadUpdateMethodLiveMigrate}
				}),
				true,
			),
			Entry("deployment id changed",
				kvWith(func(kv *virtv1.KubeVirt) { kv.Status.ObservedDeploymentID = "a" }),
				kvWith(func(kv *virtv1.KubeVirt) { kv.Status.ObservedDeploymentID = "b" }),
				true,
			),
			Entry("unrelated spec change",
				kvWith(func(kv *virtv1.KubeVirt) {}),
				kvWith(func(kv *virtv1.KubeVirt) {
					kv.Spec.Configuration.DeveloperConfiguration = &virtv1.DeveloperConfiguration{UseEmulation: true}
				}),
				false,
			),
			Entry("unrelated status change",
				kvWith(func(kv *virtv1.KubeVirt) { kv.Status.DefaultArchitecture = "amd64" }),
				kvWith(func(kv *virtv1.KubeVirt) { kv.Status.DefaultArchitecture = "arm64" }),
				false,
			),
		)
	})
})

func addMigratableCondition(vmi *virtv1.VirtualMachineInstance) {
	vmi.Status.Conditions = append(vmi.Status.Conditions, virtv1.VirtualMachineInstanceCondition{
		Type:   virtv1.VirtualMachineInstanceIsMigratable,
		Status: k8score.ConditionTrue,
	})
}

func getCondition(vm *virtv1.VirtualMachine, condType virtv1.VirtualMachineConditionType) *virtv1.VirtualMachineCondition {
	for i := range vm.Status.Conditions {
		if vm.Status.Conditions[i].Type == condType {
			return &vm.Status.Conditions[i]
		}
	}
	return nil
}

func readEvent(recorder *record.FakeRecorder) string {
	select {
	case event := <-recorder.Events:
		return event
	default:
		return ""
	}
}
