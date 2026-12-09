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
	"slices"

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
	"kubevirt.io/kubevirt/pkg/testutils"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"

	virtcontroller "kubevirt.io/kubevirt/pkg/controller"
)

var _ = Describe("VSOCK live update", func() {
	var (
		controller               *Controller
		virtFakeClient           *kubevirtfake.Clientset
		kvStore                  cache.Store
		patchedVMI               *virtv1.VirtualMachineInstance
		patchResourceVer         string
		config                   *virtconfig.ClusterConfig
		recorder                 *record.FakeRecorder
		addVMI                   func(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachineInstance
		withRollout              func(strategy virtv1.VMRolloutStrategy)
		withWorkloadMeths        func(methods ...virtv1.WorkloadUpdateMethod)
		withFeatureGates         func(gates ...string)
		withDisabledFeatureGates func(gates ...string)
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
		patchResourceVer = ""

		controller = &Controller{
			clientset:              virtClient,
			recorder:               recorder,
			clusterConfig:          config,
			instancetypeController: instancetypecontroller.NewControllerStub(),
			Queue:                  workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
			vmiIndexer:             cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}),
			vmIndexer:              cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}),
			migrationIndexer: cache.NewIndexer(cache.MetaNamespaceKeyFunc,
				virtcontroller.GetVirtualMachineInstanceMigrationInformerIndexers()),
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
		withDisabledFeatureGates = func(gates ...string) {
			updateKV(func(spec *virtv1.KubeVirtSpec) {
				spec.Configuration.DeveloperConfiguration.FeatureGates = slices.DeleteFunc(
					spec.Configuration.DeveloperConfiguration.FeatureGates,
					func(gate string) bool { return slices.Contains(gates, gate) },
				)
				spec.Configuration.DeveloperConfiguration.DisabledFeatureGates = gates
			})
		}

		addVMI = func(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachineInstance {
			created, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Create(
				context.Background(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			return created
		}

		withFeatureGates(featuregate.VSOCKGate, featuregate.VSOCKHotplugGate)
		withRollout(virtv1.VMRolloutStrategyLiveUpdate)
		withWorkloadMeths(virtv1.WorkloadUpdateMethodLiveMigrate)
	})

	Context("eligibility", func() {
		It("should be eligible with both gates, LiveUpdate rollout and LiveMigrate method on a migratable VMI", func() {
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)
			reason, message := vsockEnablementBlocker(controller.clusterConfig.GetConfigFromKubeVirtCR(), vmi)
			Expect(reason).To(BeEmpty())
			Expect(message).To(BeEmpty())
		})

		const pcieHotplugMessage = "VSOCK hotplug is only available for VMs with PCIe hotplug support"

		DescribeTable("should not be eligible", func(setup func(vmi *virtv1.VirtualMachineInstance), expectedReason, expectedMessage string) {
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)
			setup(vmi)

			reason, message := vsockEnablementBlocker(controller.clusterConfig.GetConfigFromKubeVirtCR(), vmi)
			Expect(reason).To(Equal(expectedReason))
			Expect(message).To(Equal(expectedMessage))
		},
			Entry("when the VSOCK gate is disabled", func(_ *virtv1.VirtualMachineInstance) {
				withDisabledFeatureGates(featuregate.VSOCKGate)
			}, vsockGateDisabledReason, "VSOCK hotplug requires the VSOCK feature gate to be enabled"),
			Entry("when the VSOCKHotplug gate is not enabled", func(_ *virtv1.VirtualMachineInstance) {
				withFeatureGates(featuregate.VSOCKGate)
			}, vsockHotplugGateDisabledReason, "VSOCK hotplug requires the VSOCKHotplug feature gate to be enabled"),
			Entry("with the Stage rollout strategy", func(_ *virtv1.VirtualMachineInstance) {
				withRollout(virtv1.VMRolloutStrategyStage)
			}, vsockRolloutStrategyReason, "VSOCK hotplug is only available with the LiveUpdate VM rollout strategy"),
			Entry("without the LiveMigrate workload update method", func(_ *virtv1.VirtualMachineInstance) {
				withWorkloadMeths()
			}, vsockLiveMigrateMissingReason, "VSOCK hotplug requires the LiveMigrate workload update method"),
			Entry("with a non-migratable VMI", func(vmi *virtv1.VirtualMachineInstance) {
				vmi.Status.Conditions = nil
			}, vsockNotMigratableReason, "VSOCK hotplug is only available for migratable VMs"),
			Entry("with an i440fx machine", func(vmi *virtv1.VirtualMachineInstance) {
				vmi.Spec.Domain.Machine = &virtv1.Machine{Type: "pc-i440fx-10.1"}
			}, vsockPCIeHotplugReason, pcieHotplugMessage),
			Entry("with s390x architecture", func(vmi *virtv1.VirtualMachineInstance) {
				vmi.Spec.Architecture = "s390x"
			}, vsockPCIeHotplugReason, pcieHotplugMessage),
			Entry("with ppc64le architecture", func(vmi *virtv1.VirtualMachineInstance) {
				vmi.Spec.Architecture = "ppc64le"
			}, vsockPCIeHotplugReason, pcieHotplugMessage),
			Entry("with devices on the root complex", func(vmi *virtv1.VirtualMachineInstance) {
				vmi.Annotations = map[string]string{virtv1.PlacePCIDevicesOnRootComplex: "true"}
			}, vsockPCIeHotplugReason, pcieHotplugMessage),
		)

		DescribeTable("should support PCIe hotplug machines", func(arch, machine string) {
			vmi := newRunningVMI(nil, nil)
			vmi.Spec.Architecture = arch
			vmi.Spec.Domain.Machine = &virtv1.Machine{Type: machine}
			addMigratableCondition(vmi)
			reason, message := vsockEnablementBlocker(controller.clusterConfig.GetConfigFromKubeVirtCR(), vmi)
			Expect(reason).To(BeEmpty())
			Expect(message).To(BeEmpty())
		},
			Entry("amd64 q35", "amd64", "pc-q35-10.1"),
			Entry("arm64 virt", "arm64", "virt-10.1"),
		)
	})

	Context("enablement request", func() {
		It("should patch the running VMI when the request is eligible", func() {
			vm := newVM(new(true))
			vmi := addVMI(newRunningVMI(nil, nil))
			addMigratableCondition(vmi)

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).NotTo(BeNil())
			Expect(patchedVMI.Spec.Domain.Devices.AutoattachVSOCK).To(Equal(new(true)))
			Expect(patchResourceVer).To(Equal(vmi.ResourceVersion))
		})

		It("should replace an explicitly disabled request on the running VMI", func() {
			vm := newVM(new(true))
			vmi := addVMI(newRunningVMI(new(false), nil))
			addMigratableCondition(vmi)

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())

			stored, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(
				context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(stored.Spec.Domain.Devices.AutoattachVSOCK).To(HaveValue(BeTrue()))
		})

		It("should not patch a VMI that already requests VSOCK", func() {
			vm := newVM(new(true))
			vmi := newRunningVMI(new(true), nil)
			addMigratableCondition(vmi)

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
		})

		DescribeTable("should not patch the VMI when the VM does not request VSOCK", func(vsock *bool) {
			vm := newVM(vsock)
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
		},
			Entry("with VSOCK unset", nil),
			Entry("with VSOCK explicitly disabled", new(false)),
		)

		It("should not accept an enablement when another change requires a restart", func() {
			vm := newVM(new(true))
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)
			setRestartRequired(vm, "another change requires a restart")

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
		})

		It("should not accept an enablement when CPU hotplug requires a restart in the same sync", func() {
			vm := newVM(new(true))
			vm.Spec.Template.Spec.Domain.CPU = &virtv1.CPU{Sockets: 1, MaxSockets: 4}
			vmi := newRunningVMI(nil, nil)
			vmi.Spec.Domain.CPU = &virtv1.CPU{Sockets: 2, MaxSockets: 4}
			addMigratableCondition(vmi)

			Expect(controller.handleCPUChangeRequest(vm, vmi)).To(Succeed())
			Expect(getCondition(vm, virtv1.VirtualMachineRestartRequired)).NotTo(BeNil())
			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
		})

		It("should not patch when the CID is allocated", func() {
			vm := newVM(new(true))
			vmi := newRunningVMI(nil, new(uint32(42)))
			addMigratableCondition(vmi)

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
		})

		DescribeTable("should leave ineligible VMIs unchanged", func(setup func(vmi *virtv1.VirtualMachineInstance)) {
			vm := newVM(new(true))
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)
			setup(vmi)

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
		},
			Entry("without VSOCKHotplug", func(_ *virtv1.VirtualMachineInstance) {
				withFeatureGates(featuregate.VSOCKGate)
			}),
			Entry("without VSOCK", func(_ *virtv1.VirtualMachineInstance) {
				withDisabledFeatureGates(featuregate.VSOCKGate)
			}),
			Entry("without PCIe hotplug", func(vmi *virtv1.VirtualMachineInstance) {
				vmi.Spec.Domain.Machine = &virtv1.Machine{Type: "pc-i440fx-10.1"}
			}),
			Entry("with devices on the root complex", func(vmi *virtv1.VirtualMachineInstance) {
				vmi.Annotations = map[string]string{virtv1.PlacePCIDevicesOnRootComplex: "true"}
			}),
		)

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

		It("should defer while an unfinished migration object exists", func() {
			vm := newVM(new(true))
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)

			// The migration exists but has not started transferring the
			// guest, so the VMI does not report a migration state yet.
			migration := &virtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{Name: "testmigration", Namespace: vmi.Namespace},
				Spec:       virtv1.VirtualMachineInstanceMigrationSpec{VMIName: vmi.Name},
			}
			Expect(controller.migrationIndexer.Add(migration)).To(Succeed())

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
			Expect(readEvent(recorder)).To(ContainSubstring("Deferring VSOCK live update"))
		})

		It("should apply the request once the migration reached a terminal phase", func() {
			vm := newVM(new(true))
			vmi := addVMI(newRunningVMI(nil, nil))
			addMigratableCondition(vmi)

			migration := &virtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{Name: "testmigration", Namespace: vmi.Namespace},
				Spec:       virtv1.VirtualMachineInstanceMigrationSpec{VMIName: vmi.Name},
				Status:     virtv1.VirtualMachineInstanceMigrationStatus{Phase: virtv1.MigrationSucceeded},
			}
			Expect(controller.migrationIndexer.Add(migration)).To(Succeed())

			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).NotTo(BeNil())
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

	Context("accepted requests", func() {
		DescribeTable("should preserve applied requests when prerequisites change", func(change func(vmi *virtv1.VirtualMachineInstance)) {
			for _, cid := range []*uint32{nil, new(uint32(42))} {
				bootVM := newVM(new(false))
				vm := newVM(new(true))
				vmi := newRunningVMI(new(true), cid)
				addMigratableCondition(vmi)
				change(vmi)

				Expect(controller.syncRestartRequired(&bootVM.Spec, vm, vmi)).To(BeFalse())
				Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
				Expect(patchedVMI).To(BeNil())
				Expect(vmi.Spec.Domain.Devices.AutoattachVSOCK).To(HaveValue(BeTrue()))
				Expect(vmi.Status.VSOCKCID).To(Equal(cid))
			}
		},
			Entry("VSOCKHotplug disabled", func(_ *virtv1.VirtualMachineInstance) {
				withFeatureGates(featuregate.VSOCKGate)
			}),
			Entry("VSOCK disabled", func(_ *virtv1.VirtualMachineInstance) {
				withDisabledFeatureGates(featuregate.VSOCKGate)
			}),
			Entry("both gates disabled", func(_ *virtv1.VirtualMachineInstance) {
				withFeatureGates()
				withDisabledFeatureGates(featuregate.VSOCKGate)
			}),
			Entry("Stage rollout strategy", func(_ *virtv1.VirtualMachineInstance) {
				withRollout(virtv1.VMRolloutStrategyStage)
			}),
			Entry("LiveMigrate removed", func(_ *virtv1.VirtualMachineInstance) {
				withWorkloadMeths()
			}),
			Entry("no longer migratable", func(vmi *virtv1.VirtualMachineInstance) {
				vmi.Status.Conditions = nil
			}),
		)

		DescribeTable("should require a restart to withdraw a request before CID assignment", func(bootValue, requestedValue *bool) {
			bootVM := newVM(bootValue)
			vm := newVM(requestedValue)
			vmi := newRunningVMI(new(true), nil)
			addMigratableCondition(vmi)

			Expect(controller.syncRestartRequired(&bootVM.Spec, vm, vmi)).To(BeTrue())
			Expect(getCondition(vm, virtv1.VirtualMachineRestartRequired).Reason).To(Equal(vsockRemovalRestartReason))
			Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
			Expect(patchedVMI).To(BeNil())
			Expect(vmi.Spec.Domain.Devices.AutoattachVSOCK).To(HaveValue(BeTrue()))
		},
			Entry("unset at boot and withdrawn", nil, nil),
			Entry("unset at boot and disabled", nil, new(false)),
			Entry("disabled at boot and withdrawn", new(false), nil),
			Entry("disabled at boot and disabled", new(false), new(false)),
		)
	})

	Context("restart requirement evaluation", func() {
		bootVM := func(vsock *bool) *virtv1.VirtualMachine { return newVM(vsock) }

		DescribeTable("should clear RestartRequired when an unaccepted request is withdrawn", func(atBoot, withdrawn *bool) {
			withFeatureGates(featuregate.VSOCKGate)
			boot := bootVM(atBoot)
			vm := newVM(new(true))
			vmi := newRunningVMI(atBoot, nil)
			addMigratableCondition(vmi)

			Expect(controller.syncRestartRequired(&boot.Spec, vm, vmi)).To(BeTrue())
			vm.Spec.Template.Spec.Domain.Devices.AutoattachVSOCK = withdrawn
			Expect(controller.syncRestartRequired(&boot.Spec, vm, vmi)).To(BeFalse())
			Expect(getCondition(vm, virtv1.VirtualMachineRestartRequired)).To(BeNil())
		},
			Entry("explicitly disabled after being unset at boot", nil, new(false)),
			Entry("unset after being explicitly disabled at boot", new(false), nil),
		)

		It("should not report a restart requirement for an applied enablement after a switch to Stage", func() {
			withRollout(virtv1.VMRolloutStrategyStage)
			lastSeenVM := bootVM(new(false))
			currentVM := newVM(new(true))
			vmi := newRunningVMI(new(true), new(uint32(42)))

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, currentVM, vmi)).To(BeFalse())
		})

		It("should not report a restart requirement for a pending eligible request", func() {
			lastSeenVM := bootVM(new(false))
			currentVM := newVM(new(true))
			vmi := newRunningVMI(nil, nil)
			addMigratableCondition(vmi)

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, currentVM, vmi)).To(BeFalse())
		})

		DescribeTable("should surface the enablement blocker on the RestartRequired condition",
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
			Entry("for a cluster configuration blocker",
				func(vmi *virtv1.VirtualMachineInstance) {
					addMigratableCondition(vmi)
					withDisabledFeatureGates(featuregate.VSOCKGate)
				},
				vsockGateDisabledReason, "VSOCK hotplug requires the VSOCK feature gate to be enabled",
			),
			Entry("for a VMI blocker",
				func(_ *virtv1.VirtualMachineInstance) {},
				vsockNotMigratableReason, "VSOCK hotplug is only available for migratable VMs",
			),
		)

		DescribeTable("should activate an existing request once prerequisites are satisfied",
			func(makeIneligible, restore func(vmi *virtv1.VirtualMachineInstance)) {
				lastSeenVM := bootVM(new(false))
				vm := newVM(new(true))
				vmi := addVMI(newRunningVMI(nil, nil))
				addMigratableCondition(vmi)
				makeIneligible(vmi)

				Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeTrue())
				Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
				Expect(patchedVMI).To(BeNil())

				restore(vmi)
				Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeFalse())
				Expect(getCondition(vm, virtv1.VirtualMachineRestartRequired)).To(BeNil())
				Expect(controller.handleVSOCKChangeRequest(vm, vmi)).To(Succeed())
				Expect(patchedVMI).NotTo(BeNil())
				Expect(patchedVMI.Spec.Domain.Devices.AutoattachVSOCK).To(HaveValue(BeTrue()))
			},
			Entry("VSOCKHotplug enabled",
				func(_ *virtv1.VirtualMachineInstance) { withFeatureGates(featuregate.VSOCKGate) },
				func(_ *virtv1.VirtualMachineInstance) {
					withFeatureGates(featuregate.VSOCKGate, featuregate.VSOCKHotplugGate)
				}),
			Entry("VSOCK re-enabled",
				func(_ *virtv1.VirtualMachineInstance) { withDisabledFeatureGates(featuregate.VSOCKGate) },
				func(_ *virtv1.VirtualMachineInstance) { withDisabledFeatureGates() }),
			Entry("LiveUpdate rollout restored",
				func(_ *virtv1.VirtualMachineInstance) { withRollout(virtv1.VMRolloutStrategyStage) },
				func(_ *virtv1.VirtualMachineInstance) { withRollout(virtv1.VMRolloutStrategyLiveUpdate) }),
			Entry("LiveMigrate restored",
				func(_ *virtv1.VirtualMachineInstance) { withWorkloadMeths() },
				func(_ *virtv1.VirtualMachineInstance) { withWorkloadMeths(virtv1.WorkloadUpdateMethodLiveMigrate) }),
			Entry("migratability restored",
				func(vmi *virtv1.VirtualMachineInstance) { vmi.Status.Conditions = nil },
				func(vmi *virtv1.VirtualMachineInstance) { addMigratableCondition(vmi) }),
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
			vmi := newRunningVMI(new(true), new(uint32(42)))

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeTrue())
			cond := getCondition(vm, virtv1.VirtualMachineRestartRequired)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(vsockRemovalRestartReason))
			Expect(cond.Message).To(ContainSubstring("VSOCK removed in template spec"))
		})

		It("should report a restart requirement for a removal requested at boot time", func() {
			lastSeenVM := bootVM(new(true))
			vm := newVM(new(false))
			vmi := newRunningVMI(new(true), new(uint32(42)))

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeTrue())
			cond := getCondition(vm, virtv1.VirtualMachineRestartRequired)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(vsockRemovalRestartReason))
			Expect(cond.Message).To(ContainSubstring("VSOCK removed in template spec"))
		})

		It("should leave attachment failures on the VMI without requiring a restart", func() {
			lastSeenVM := bootVM(new(false))
			vm := newVM(new(true))
			vmi := newRunningVMI(new(true), new(uint32(42)))
			vmi.Status.Conditions = []virtv1.VirtualMachineInstanceCondition{
				{
					Type:   virtv1.VirtualMachineInstanceSynchronized,
					Status: k8score.ConditionFalse,
					Reason: com.VSOCKHotplugFailedReason,
				},
			}

			Expect(controller.syncRestartRequired(&lastSeenVM.Spec, vm, vmi)).To(BeFalse())
			Expect(getCondition(vm, virtv1.VirtualMachineRestartRequired)).To(BeNil())
			Expect(vmi.Status.Conditions[0].Reason).To(Equal(com.VSOCKHotplugFailedReason))
		})

		It("should not report an attachment failure of an unrelated VMI state", func() {
			lastSeenVM := bootVM(new(false))
			vm := newVM(new(true))
			vmi := newRunningVMI(new(true), new(uint32(42)))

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

	Context("migration update requeue", func() {
		BeforeEach(func() {
			Expect(controller.vmiIndexer.Add(newRunningVMI(nil, nil))).To(Succeed())
			Expect(controller.vmIndexer.Add(newVM(new(true)))).To(Succeed())
		})

		newMigration := func(rv string, final bool) *virtv1.VirtualMachineInstanceMigration {
			migration := &virtv1.VirtualMachineInstanceMigration{
				ObjectMeta: metav1.ObjectMeta{Name: "testmigration", Namespace: metav1.NamespaceDefault, ResourceVersion: rv},
				Spec:       virtv1.VirtualMachineInstanceMigrationSpec{VMIName: "testvm"},
			}
			if final {
				migration.Status.Phase = virtv1.MigrationSucceeded
			}
			return migration
		}

		expectRequeue := func() {
			Expect(controller.Queue.Len()).To(Equal(1))
			key, _ := controller.Queue.Get()
			controller.Queue.Done(key)
			Expect(key).To(Equal(metav1.NamespaceDefault + "/testvm"))
		}

		It("should requeue the VM of the migrated VMI once the migration is final", func() {
			controller.handleMigrationUpdate(newMigration("1", false), newMigration("2", true))
			expectRequeue()
		})

		It("should not requeue while the migration is still unfinished", func() {
			controller.handleMigrationUpdate(newMigration("1", false), newMigration("2", false))
			Expect(controller.Queue.Len()).To(BeZero())
		})

		It("should requeue when an unfinished migration is deleted", func() {
			controller.handleMigrationDelete(newMigration("1", false))
			expectRequeue()
		})
	})

	Context("KubeVirt update requeue", func() {
		var queue workqueue.TypedRateLimitingInterface[string]

		BeforeEach(func() {
			queue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			DeferCleanup(queue.ShutDown)
			for i, request := range []*bool{nil, new(false), new(true)} {
				vm := newVM(request)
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

		DescribeTable("should requeue VMs requesting VSOCK only for eligibility-relevant changes",
			func(oldKV, newKV *virtv1.KubeVirt, expectRequeue bool) {
				controller.handleKubeVirtUpdate(oldKV, newKV)
				if expectRequeue {
					Expect(queue.Len()).To(Equal(1))
					key, _ := queue.Get()
					queue.Done(key)
					Expect(key).To(Equal(metav1.NamespaceDefault + "/testvm-2"))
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
			Entry("explicitly enabling the already enabled Beta VSOCK gate",
				kvWith(func(kv *virtv1.KubeVirt) {}),
				kvWith(func(kv *virtv1.KubeVirt) {
					kv.Spec.Configuration.DeveloperConfiguration = &virtv1.DeveloperConfiguration{FeatureGates: []string{featuregate.VSOCKGate}}
				}),
				false,
			),
			Entry("feature gate disabled",
				kvWith(func(kv *virtv1.KubeVirt) {}),
				kvWith(func(kv *virtv1.KubeVirt) {
					kv.Spec.Configuration.DeveloperConfiguration = &virtv1.DeveloperConfiguration{DisabledFeatureGates: []string{featuregate.VSOCKGate}}
				}),
				true,
			),
			Entry("VSOCKHotplug enabled",
				kvWith(func(kv *virtv1.KubeVirt) {}),
				kvWith(func(kv *virtv1.KubeVirt) {
					kv.Spec.Configuration.DeveloperConfiguration = &virtv1.DeveloperConfiguration{FeatureGates: []string{featuregate.VSOCKHotplugGate}}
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
			Entry("deployment still unsettled",
				kvWith(func(kv *virtv1.KubeVirt) { kv.Status.ObservedDeploymentID = "a" }),
				kvWith(func(kv *virtv1.KubeVirt) { kv.Status.ObservedDeploymentID = "b" }),
				false,
			),
			Entry("infrastructure became ready",
				kvWith(func(kv *virtv1.KubeVirt) { kv.Status.Phase = virtv1.KubeVirtPhaseDeploying }),
				kvWith(func(kv *virtv1.KubeVirt) { kv.Status.Phase = virtv1.KubeVirtPhaseDeployed }),
				true,
			),
			Entry("unrelated gate changed",
				kvWith(func(kv *virtv1.KubeVirt) {}),
				kvWith(func(kv *virtv1.KubeVirt) {
					kv.Spec.Configuration.DeveloperConfiguration = &virtv1.DeveloperConfiguration{FeatureGates: []string{featuregate.CPUManager}}
				}),
				false,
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
