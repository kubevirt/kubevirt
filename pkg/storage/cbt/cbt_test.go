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

package cbt_test

import (
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"
	"kubevirt.io/client-go/kubevirt/fake"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/storage/cbt"
	"kubevirt.io/kubevirt/pkg/storage/cbtpaths"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/util"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
)

var (
	labelSelector = &metav1.LabelSelector{
		MatchLabels: cbt.CBTLabel,
	}
)

var _ = Describe("CBT", func() {
	var (
		kv             *v1.KubeVirt
		k8sClient      *k8sfake.Clientset
		virtClient     *kubecli.MockKubevirtClient
		virtFakeClient *fake.Clientset
		config         *virtconfig.ClusterConfig
		kvStore        cache.Store
		nsStore        cache.Store
		vm             *v1.VirtualMachine
		vmi            *v1.VirtualMachineInstance
	)

	BeforeEach(func() {
		virtClient = kubecli.NewMockKubevirtClient(gomock.NewController(GinkgoT()))
		virtFakeClient = fake.NewSimpleClientset()
		config, _, kvStore = testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})

		// Set up mock client
		virtClient.EXPECT().VirtualMachineInstance(metav1.NamespaceDefault).Return(
			virtFakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault),
		).AnyTimes()
		namespaceInformer, _ := testutils.NewFakeInformerFor(&k8sv1.Namespace{})
		nsStore = namespaceInformer.GetStore()

		k8sClient = k8sfake.NewSimpleClientset()
		virtClient.EXPECT().CoreV1().Return(k8sClient.CoreV1()).AnyTimes()
	})

	updateKubeVirtWithLabelSelector := func(vmLabelSelector, nsLabelSelector *metav1.LabelSelector, enableFeatureGate bool) {
		kv = &v1.KubeVirt{
			Spec: v1.KubeVirtSpec{
				Configuration: v1.KubeVirtConfiguration{
					ChangedBlockTrackingLabelSelectors: &v1.ChangedBlockTrackingSelectors{
						VirtualMachineLabelSelector: vmLabelSelector,
						NamespaceLabelSelector:      nsLabelSelector,
					},
				},
			},
		}
		if enableFeatureGate {
			kv.Spec.Configuration.DeveloperConfiguration = &v1.DeveloperConfiguration{
				FeatureGates: []string{featuregate.IncrementalBackupGate},
			}
		}
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)
	}

	disableFeatureGate := func() {
		kv.Spec.Configuration.DeveloperConfiguration = &v1.DeveloperConfiguration{
			DisabledFeatureGates: []string{featuregate.IncrementalBackupGate},
		}
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)
	}

	// Helper functions for test setup
	setupVMMatchingLabelSelector := func() {
		updateKubeVirtWithLabelSelector(labelSelector, nil, true)
		vmi = libvmi.New(libvmi.WithNamespace(k8sv1.NamespaceDefault))
		vm = libvmi.NewVirtualMachine(vmi, libvmi.WithLabels(cbt.CBTLabel))
	}

	setupVMNotMatchingSelector := func() {
		updateKubeVirtWithLabelSelector(labelSelector, nil, true)
		vmi = libvmi.New(libvmi.WithNamespace(k8sv1.NamespaceDefault))
		vm = libvmi.NewVirtualMachine(vmi) // No CBT labels
	}

	setupNamespaceMatchingSelector := func() {
		updateKubeVirtWithLabelSelector(nil, labelSelector, true)
		ns := &k8sv1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   k8sv1.NamespaceDefault,
				Labels: cbt.CBTLabel,
			},
		}
		nsStore.Add(ns)
		vmi = libvmi.New(libvmi.WithNamespace(k8sv1.NamespaceDefault))
		vm = libvmi.NewVirtualMachine(vmi) // No CBT labels on VM
	}

	Context("SyncVMChangedBlockTrackingState", func() {
		DescribeTable("No kubevirt CR ChangedBlockTrackingLabelSelectors expect no updates", func(vmiExists bool) {
			kv = &v1.KubeVirt{
				Spec: v1.KubeVirtSpec{
					Configuration: v1.KubeVirtConfiguration{},
				},
			}
			testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)

			vmi = libvmi.New(libvmi.WithNamespace(k8sv1.NamespaceDefault))
			vm = libvmi.NewVirtualMachine(vmi, libvmi.WithLabels(cbt.CBTLabel))
			updatedVM := vm.DeepCopy()
			var updatedVMI *v1.VirtualMachineInstance
			if vmiExists {
				updatedVMI = vmi.DeepCopy()
			}
			cbt.SyncVMChangedBlockTrackingState(updatedVM, updatedVMI, config, nsStore)
			Expect(updatedVM).To(Equal(vm))
			if vmiExists {
				Expect(updatedVMI).To(Equal(vmi))
			} else {
				Expect(updatedVMI).To(BeNil())
			}
		},
			Entry("VM only", false),
			Entry("VM and VMI", true),
		)

		Context("Enable CBT Transitions - VM matches Label Selector", func() {
			BeforeEach(setupVMMatchingLabelSelector)

			Context("No VMI scenarios", func() {
				DescribeTable("should transition VM state correctly when no VMI exists",
					func(initialVMState, expectedVMState v1.ChangedBlockTrackingState) {
						cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, initialVMState)
						cbt.SyncVMChangedBlockTrackingState(vm, nil, config, nsStore)
						Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(expectedVMState))
					},
					Entry("Undefined -> Initializing", v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingInitializing),
					Entry("PendingRestart -> Initializing", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingInitializing),
					Entry("Initializing -> Initializing", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingInitializing),
					Entry("Disabled -> Initializing", v1.ChangedBlockTrackingDisabled, v1.ChangedBlockTrackingInitializing),
					Entry("Enabled -> Enabled", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled),
				)
			})

			Context("VMI exists scenarios", func() {
				DescribeTable("should transition VM state correctly based on VMI state",
					func(initialVMState, vmiState, expectedVMState v1.ChangedBlockTrackingState) {
						cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, initialVMState)
						cbtpaths.SetCBTState(&vmi.Status.ChangedBlockTracking, vmiState)
						cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
						Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(expectedVMState))
					},
					// From Undefined
					Entry("Undefined + any VMI -> PendingRestart", v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingPendingRestart),

					// From PendingRestart
					Entry("PendingRestart + VMI Enabled -> Enabled", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled),
					Entry("PendingRestart + VMI Initializing -> Initializing", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingInitializing),
					Entry("PendingRestart + VMI Undefined -> PendingRestart", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingPendingRestart),

					// From Initializing
					Entry("Initializing + VMI Enabled -> Enabled", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled),
					Entry("Initializing + VMI Initializing -> Initializing", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingInitializing),
					Entry("Initializing + VMI Undefined -> Initializing", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingInitializing),

					// From Enabled
					Entry("Enabled + VMI Enabled -> Enabled", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled),
					Entry("Enabled + VMI Initializing -> Initializing", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingInitializing),
					Entry("Enabled + VMI Undefined -> Initializing", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingInitializing),

					// From Disabled
					Entry("Disabled + VMI Enabled -> Enabled", v1.ChangedBlockTrackingDisabled, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled),
					Entry("Disabled + VMI Initializing -> Initializing", v1.ChangedBlockTrackingDisabled, v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingInitializing),
					Entry("Disabled + VMI Undefined -> PendingRestart", v1.ChangedBlockTrackingDisabled, v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingPendingRestart),
				)
			})
		})

		Context("Enable CBT Transitions - Namespace matches Label Selector", func() {
			BeforeEach(setupNamespaceMatchingSelector)

			Context("No VMI scenarios", func() {
				DescribeTable("should transition VM state correctly when no VMI exists",
					func(initialVMState, expectedVMState v1.ChangedBlockTrackingState) {
						cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, initialVMState)
						cbt.SyncVMChangedBlockTrackingState(vm, nil, config, nsStore)
						Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(expectedVMState))
					},
					Entry("Undefined -> Initializing", v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingInitializing),
					Entry("PendingRestart -> Initializing", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingInitializing),
					Entry("Initializing -> Initializing", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingInitializing),
					Entry("Disabled -> Initializing", v1.ChangedBlockTrackingDisabled, v1.ChangedBlockTrackingInitializing),
					Entry("Enabled -> Enabled", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled),
				)
			})

			Context("VMI exists scenarios", func() {
				DescribeTable("should transition VM state correctly based on VMI state",
					func(initialVMState, vmiState, expectedVMState v1.ChangedBlockTrackingState) {
						cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, initialVMState)
						cbtpaths.SetCBTState(&vmi.Status.ChangedBlockTracking, vmiState)
						cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
						Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(expectedVMState))
					},
					Entry("Undefined + VMI Undefined -> PendingRestart", v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingPendingRestart),
					Entry("PendingRestart + VMI Enabled -> Enabled", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled),
					Entry("Initializing + VMI Enabled -> Enabled", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled),
					Entry("Enabled + VMI Enabled -> Enabled", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled),
				)
			})
		})

		Context("Disable CBT Transitions - VM does not match Label Selector", func() {
			BeforeEach(setupVMNotMatchingSelector)

			Context("No VMI scenarios", func() {
				DescribeTable("should transition VM state correctly when no VMI exists",
					func(initialVMState, expectedVMState v1.ChangedBlockTrackingState) {
						cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, initialVMState)
						cbt.SyncVMChangedBlockTrackingState(vm, nil, config, nsStore)
						Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(expectedVMState))
					},
					Entry("Undefined -> Undefined", v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingUndefined),
					Entry("PendingRestart -> Disabled", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingDisabled),
					Entry("Initializing -> Disabled", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingDisabled),
					Entry("Enabled -> Disabled", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingDisabled),
					Entry("Disabled -> Disabled", v1.ChangedBlockTrackingDisabled, v1.ChangedBlockTrackingDisabled),
				)
			})

			Context("VMI exists scenarios", func() {
				DescribeTable("should transition VM state correctly based on VMI state",
					func(initialVMState, vmiState, expectedVMState v1.ChangedBlockTrackingState) {
						cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, initialVMState)
						cbtpaths.SetCBTState(&vmi.Status.ChangedBlockTracking, vmiState)
						cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
						Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(expectedVMState))
					},
					// From Undefined - no change
					Entry("Undefined + any VMI -> Undefined", v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingUndefined),

					// Need restart when VMI has active CBT
					Entry("PendingRestart + VMI Enabled -> PendingRestart", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingPendingRestart),
					Entry("PendingRestart + VMI Initializing -> PendingRestart", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingPendingRestart),
					Entry("Initializing + VMI Enabled -> PendingRestart", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingPendingRestart),
					Entry("Initializing + VMI Initializing -> PendingRestart", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingPendingRestart),
					Entry("Enabled + VMI Enabled -> PendingRestart", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingPendingRestart),
					Entry("Enabled + VMI Initializing -> PendingRestart", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingPendingRestart),

					// Can disable immediately when VMI has no CBT
					Entry("PendingRestart + VMI Undefined -> Disabled", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingDisabled),
					Entry("Initializing + VMI Undefined -> Disabled", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingDisabled),
					Entry("Enabled + VMI Undefined -> Disabled", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingDisabled),

					// Disabled can disable immediately
					Entry("Disabled + VMI Enabled -> Disabled", v1.ChangedBlockTrackingDisabled, v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingDisabled),
					Entry("Disabled + VMI Initializing -> Disabled", v1.ChangedBlockTrackingDisabled, v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingDisabled),
					Entry("Disabled + VMI Undefined -> Disabled", v1.ChangedBlockTrackingDisabled, v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingDisabled),
				)
			})
		})

		Context("VM matches VM Label Selector", func() {
			BeforeEach(func() {
				setupVMMatchingLabelSelector()
			})

			DescribeTable("should set CBT state to ", func(vmiExists, fgDisabled bool, expectedStatus v1.ChangedBlockTrackingState) {
				if fgDisabled {
					disableFeatureGate()
				}
				if !vmiExists {
					vmi = nil
				}
				cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
				Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(expectedStatus))
			},
				Entry("Initializing if VMI does not exist", false, false, v1.ChangedBlockTrackingInitializing),
				Entry("PendingRestart if VMI exists and cbtStatus is undefined", true, false, v1.ChangedBlockTrackingPendingRestart),
				Entry("FGDisabled if FG is disabled and VMI does not exist", false, true, v1.ChangedBlockTrackingFGDisabled),
				Entry("FGDisabled if FG is disabled and VMI exists with no CBT", true, true, v1.ChangedBlockTrackingFGDisabled),
			)

			It("should set CBT state to enabled if vmi state is enabled", func() {
				cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingInitializing)
				cbtpaths.SetCBTState(&vmi.Status.ChangedBlockTracking, v1.ChangedBlockTrackingEnabled)
				cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
				Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(v1.ChangedBlockTrackingEnabled))
			})
		})

		Context("VM namespace matches Namespace Label Selector", func() {
			BeforeEach(func() {
				setupNamespaceMatchingSelector()
			})

			It("should set VM CBT state to Initializing when namespace matches if VMI does not exist", func() {
				cbt.SyncVMChangedBlockTrackingState(vm, nil, config, nsStore)
				Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(v1.ChangedBlockTrackingInitializing))
			})

			DescribeTable("should set CBT state to ", func(vmiExists, fgDisabled bool, expectedStatus v1.ChangedBlockTrackingState) {
				if fgDisabled {
					disableFeatureGate()
				}
				if !vmiExists {
					vmi = nil
				}
				cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
				Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(expectedStatus))
			},
				Entry("Initializing for VM when namespace matches if VMI does not exist", false, false, v1.ChangedBlockTrackingInitializing),
				Entry("PendingRestart for VM when namespace matches if VMI exist", true, false, v1.ChangedBlockTrackingPendingRestart),
				Entry("FGDisabled if FG is disabled and VMI does not exist", false, true, v1.ChangedBlockTrackingFGDisabled),
				Entry("FGDisabled if FG is disabled and VMI exists with no CBT", true, true, v1.ChangedBlockTrackingFGDisabled),
			)
		})

		Context("Feature Gate Disabled Transitions", func() {
			Context("VM matches selector", func() {
				BeforeEach(setupVMMatchingLabelSelector)

				DescribeTable("should handle FG disabled correctly",
					func(initialVMState, vmiState v1.ChangedBlockTrackingState, vmiExists bool, expectedVMState v1.ChangedBlockTrackingState) {
						cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, initialVMState)
						if vmiExists {
							cbtpaths.SetCBTState(&vmi.Status.ChangedBlockTracking, vmiState)
						} else {
							vmi = nil
						}
						disableFeatureGate()
						cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
						Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(expectedVMState))
					},
					// VM is stopped (no VMI) - can mark FGDisabled immediately since no active CBT to clean up
					Entry("VM had CBT enabled, now stopped -> FGDisabled", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingUndefined, false, v1.ChangedBlockTrackingFGDisabled),
					Entry("VM was initializing CBT, now stopped -> FGDisabled", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingUndefined, false, v1.ChangedBlockTrackingFGDisabled),
					Entry("VM never had CBT, stopped -> FGDisabled", v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingUndefined, false, v1.ChangedBlockTrackingFGDisabled),

					// VM is running with active CBT - must wait for restart to disable CBT in libvirt
					Entry("VM and VMI both have CBT active -> PendingRestart", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled, true, v1.ChangedBlockTrackingPendingRestart),
					Entry("VM and VMI both initializing CBT -> PendingRestart", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingInitializing, true, v1.ChangedBlockTrackingPendingRestart),

					// VM is running but VMI has no active CBT - can mark FGDisabled immediately
					Entry("VM running but never started CBT -> FGDisabled", v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingUndefined, true, v1.ChangedBlockTrackingFGDisabled),
				)

				It("should skip processing if already FGDisabled", func() {
					cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingFGDisabled)
					disableFeatureGate()
					cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
					Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(v1.ChangedBlockTrackingFGDisabled))
				})

				It("should transition from PendingRestart to FGDisabled after VMI is gone", func() {
					// Simulate: FG disabled while VMI running with CBT
					cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingEnabled)
					cbtpaths.SetCBTState(&vmi.Status.ChangedBlockTracking, v1.ChangedBlockTrackingEnabled)
					disableFeatureGate()
					cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
					Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(v1.ChangedBlockTrackingPendingRestart))

					// Simulate: VMI restarted (no VMI now)
					cbt.SyncVMChangedBlockTrackingState(vm, nil, config, nsStore)
					Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(v1.ChangedBlockTrackingFGDisabled))
				})
			})

			Context("VM does not match selector", func() {
				BeforeEach(setupVMNotMatchingSelector)

				DescribeTable("should handle FG disabled correctly when VM doesn't match selector",
					func(initialVMState, vmiState v1.ChangedBlockTrackingState, vmiExists bool, expectNil bool) {
						cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, initialVMState)
						if vmiExists {
							cbtpaths.SetCBTState(&vmi.Status.ChangedBlockTracking, vmiState)
						} else {
							vmi = nil
						}
						disableFeatureGate()
						cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
						if expectNil {
							Expect(vm.Status.ChangedBlockTracking).To(BeNil())
						} else {
							Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(v1.ChangedBlockTrackingPendingRestart))
						}
					},
					// No VMI - set to nil
					Entry("Enabled + no VMI -> nil", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingUndefined, false, true),
					Entry("Undefined + no VMI -> nil", v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingUndefined, false, true),

					// VMI exists with CBT enabled - need restart first
					Entry("Enabled + VMI Enabled -> PendingRestart", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingEnabled, true, false),
					Entry("Initializing + VMI Initializing -> PendingRestart", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingInitializing, true, false),

					// VMI exists but has no CBT - set to nil
					Entry("Enabled + VMI Undefined -> nil", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingUndefined, true, true),
					Entry("Undefined + VMI Undefined -> nil", v1.ChangedBlockTrackingUndefined, v1.ChangedBlockTrackingUndefined, true, true),
				)

				It("should transition from PendingRestart to nil after VMI is gone", func() {
					// Simulate: FG disabled while VMI running with CBT
					cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingEnabled)
					cbtpaths.SetCBTState(&vmi.Status.ChangedBlockTracking, v1.ChangedBlockTrackingEnabled)
					disableFeatureGate()
					cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
					Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(v1.ChangedBlockTrackingPendingRestart))

					// Simulate: VMI restarted (no VMI now)
					cbt.SyncVMChangedBlockTrackingState(vm, nil, config, nsStore)
					Expect(vm.Status.ChangedBlockTracking).To(BeNil())
				})
			})
		})

		Context("Edge Cases and Error Handling", func() {
			BeforeEach(setupVMMatchingLabelSelector)

			It("should reset invalid VM CBT state to Undefined", func() {
				cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, "invalid-state")
				cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
				Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(v1.ChangedBlockTrackingUndefined))
			})

			Context("VM no longer matches Label Selector", func() {
				BeforeEach(func() {
					setupVMNotMatchingSelector()
				})

				It("should handle empty CBT state as Undefined", func() {
					cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingUndefined)
					cbt.SyncVMChangedBlockTrackingState(vm, nil, config, nsStore)
					Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(v1.ChangedBlockTrackingUndefined))
				})

				It("should disable CBT if VMI is nil and vm has CBT state", func() {
					cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, v1.ChangedBlockTrackingEnabled)
					cbt.SyncVMChangedBlockTrackingState(vm, nil, config, nsStore)
					Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(v1.ChangedBlockTrackingDisabled))
				})

				DescribeTable("should set CBT to", func(vmCBTState, expectedState v1.ChangedBlockTrackingState, vmiStateExists bool) {
					cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, vmCBTState)
					if vmiStateExists {
						cbtpaths.SetCBTState(&vmi.Status.ChangedBlockTracking, v1.ChangedBlockTrackingInitializing)
					}
					cbt.SyncVMChangedBlockTrackingState(vm, vmi, config, nsStore)
					Expect(cbtpaths.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(expectedState))
				},
					Entry("PendingRestart if VMI exists and has CBT enabled", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingPendingRestart, true),
					Entry("PendingRestart if VMI exists and has CBT Initializing", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingPendingRestart, true),
					Entry("PendingRestart if VMI exists and has CBT PendingRestart", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingPendingRestart, true),
					Entry("Disabled if VMI doesnt exists and has CBT enabled", v1.ChangedBlockTrackingEnabled, v1.ChangedBlockTrackingDisabled, false),
					Entry("Disabled if VMI doesnt exists and has CBT Initializing", v1.ChangedBlockTrackingInitializing, v1.ChangedBlockTrackingDisabled, false),
					Entry("Disabled if VMI doesnt exists and has CBT PendingRestart", v1.ChangedBlockTrackingPendingRestart, v1.ChangedBlockTrackingDisabled, false),
				)
			})
		})
	})

	Context("SetChangedBlockTrackingOnVMI", func() {
		type testCase struct {
			fgEnabled         bool
			vmMatchesSelector bool
			initialVMIState   *v1.ChangedBlockTrackingState
			initialVMState    *v1.ChangedBlockTrackingState
			expectedVMIState  v1.ChangedBlockTrackingState
			expectNil         bool
		}

		BeforeEach(func() {
			setupVMNotMatchingSelector()
		})

		DescribeTable("should handle CBT state based on feature gate and VM selector matching",
			func(tc testCase) {
				if tc.vmMatchesSelector {
					setupVMMatchingLabelSelector()
				}
				if tc.initialVMIState != nil {
					cbtpaths.SetCBTState(&vmi.Status.ChangedBlockTracking, *tc.initialVMIState)
				}
				if tc.initialVMState != nil {
					cbtpaths.SetCBTState(&vm.Status.ChangedBlockTracking, *tc.initialVMState)
				}
				if !tc.fgEnabled {
					disableFeatureGate()
				}

				cbt.SetChangedBlockTrackingOnVMI(vm, vmi, config, nsStore)

				if tc.expectNil {
					Expect(vmi.Status.ChangedBlockTracking).To(BeNil())
				} else {
					Expect(cbtpaths.CBTState(vmi.Status.ChangedBlockTracking)).To(Equal(tc.expectedVMIState))
				}
			},
			// Feature gate disabled - VMI status should remain unchanged
			Entry("FG disabled, VMI has no CBT - status remains nil", testCase{
				expectNil: true,
			}),
			Entry("FG disabled, VMI had CBT enabled - status remains Enabled", testCase{
				vmMatchesSelector: true,
				initialVMIState:   pointer.P(v1.ChangedBlockTrackingEnabled),
				expectedVMIState:  v1.ChangedBlockTrackingEnabled,
			}),
			Entry("FG disabled, VMI had CBT initializing - status remains Initializing", testCase{
				vmMatchesSelector: true,
				initialVMIState:   pointer.P(v1.ChangedBlockTrackingInitializing),
				expectedVMIState:  v1.ChangedBlockTrackingInitializing,
			}),
			// Feature gate enabled
			Entry("FG enabled, VM matches selector - VMI state set to Initializing", testCase{
				fgEnabled:         true,
				vmMatchesSelector: true,
				expectedVMIState:  v1.ChangedBlockTrackingInitializing,
			}),
			Entry("FG enabled, VM doesn't match, VM has CBT state - VMI state set to Disabled", testCase{
				fgEnabled:        true,
				initialVMState:   pointer.P(v1.ChangedBlockTrackingEnabled),
				expectedVMIState: v1.ChangedBlockTrackingDisabled,
			}),
			Entry("FG enabled, VM doesn't match, VM has no CBT state - VMI state Undefined", testCase{
				fgEnabled: true,
			}),
		)
	})

	Context("IsCBTEligibleVolume", func() {
		DescribeTable("should return correct eligibility for volume types",
			func(volumeSource v1.VolumeSource, expected bool) {
				volume := &v1.Volume{Name: "test-volume", VolumeSource: volumeSource}
				disks := []v1.Disk{{Name: "test-volume", DiskDevice: v1.DiskDevice{Disk: &v1.DiskTarget{}}}}
				Expect(cbtpaths.IsCBTEligibleVolume(volume, disks)).To(Equal(expected))
			},
			Entry("PVC", v1.VolumeSource{PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "test-pvc"}}}, true),
			Entry("DataVolume", v1.VolumeSource{DataVolume: &v1.DataVolumeSource{Name: "test-dv"}}, true),
			Entry("HostDisk", v1.VolumeSource{HostDisk: &v1.HostDisk{Path: "/tmp/disk.img"}}, false),
			Entry("ContainerDisk", v1.VolumeSource{ContainerDisk: &v1.ContainerDiskSource{Image: "test:latest"}}, false),
			Entry("ConfigMap", v1.VolumeSource{ConfigMap: &v1.ConfigMapVolumeSource{LocalObjectReference: k8sv1.LocalObjectReference{Name: "test-config"}}}, false),
			Entry("Secret", v1.VolumeSource{Secret: &v1.SecretVolumeSource{SecretName: "test-secret"}}, false),
			Entry("EmptyDisk", v1.VolumeSource{EmptyDisk: &v1.EmptyDiskSource{Capacity: resource.MustParse("1Gi")}}, false),
			Entry("CloudInit", v1.VolumeSource{CloudInitNoCloud: &v1.CloudInitNoCloudSource{UserData: "test"}}, false),
		)

		DescribeTable("should only track PVCs backing a plain writable disk",
			func(vmi *v1.VirtualMachineInstance, expected bool) {
				Expect(cbtpaths.IsCBTEligibleVolume(&vmi.Spec.Volumes[0], vmi.Spec.Domain.Devices.Disks)).To(Equal(expected))
			},
			Entry("writable disk",
				libvmi.New(libvmi.WithPersistentVolumeClaim("vol", "pvc")), true),
			Entry("read-only disk",
				libvmi.New(libvmi.WithPersistentVolumeClaim("vol", "pvc", func(d *v1.Disk) { d.Disk.ReadOnly = true })), false),
			Entry("shareable disk",
				libvmi.New(libvmi.WithPersistentVolumeClaim("vol", "pvc", libvmi.WithDiskShareable())), false),
			Entry("CD-ROM",
				libvmi.New(libvmi.WithCDRom("vol", v1.DiskBusSATA, "pvc")), false),
			Entry("LUN",
				libvmi.New(libvmi.WithPersistentVolumeClaimLun("vol", "pvc", false)), false),
			Entry("virtiofs filesystem",
				libvmi.New(libvmi.WithFilesystemPVC("pvc")), false),
		)
	})

	Context("PathForCBT", func() {
		It("should return the canonical VMState PVC path when the declarative virtualMachineState API is used", func() {
			vmi := libvmi.New(libvmi.WithNamespace(k8sv1.NamespaceDefault))
			vmi.Spec.VirtualMachineState = &v1.VirtualMachineStateSpec{VolumeClaimTemplate: &k8sv1.PersistentVolumeClaimTemplate{}}
			Expect(cbtpaths.PathForCBT(vmi)).To(Equal(filepath.Join(util.VMStatePVCMountPath, util.VMStateDirCBT)))
		})
	})

	Context("GetQCOW2OverlayPath", func() {
		overlayPath := func(volumeName, claimName string, withVolume func(diskName, pvcName string, diskOpts ...libvmi.DiskOption) libvmi.Option) string {
			vmi := libvmi.New(withVolume(volumeName, claimName))
			return cbtpaths.GetQCOW2OverlayPath(vmi, &vmi.Spec.Volumes[0])
		}

		It("should give a volume pointed at another claim a different overlay", func() {
			Expect(overlayPath("disk", "claim-a", libvmi.WithPersistentVolumeClaim)).
				ToNot(Equal(overlayPath("disk", "claim-b", libvmi.WithPersistentVolumeClaim)))
		})

		It("should give each volume on a claim its own overlay", func() {
			Expect(overlayPath("disk-a", "claim", libvmi.WithPersistentVolumeClaim)).
				ToNot(Equal(overlayPath("disk-b", "claim", libvmi.WithPersistentVolumeClaim)))
		})

		It("should keep the overlay when a DataVolume volume is referenced by its PVC", func() {
			Expect(overlayPath("disk", "claim", libvmi.WithDataVolume)).
				To(Equal(overlayPath("disk", "claim", libvmi.WithPersistentVolumeClaim)))
		})

		It("should keep the backend-PVC-relative overlay path a suffix of the launcher's absolute path", func() {
			vmi := libvmi.New(libvmi.WithPersistentVolumeClaim("disk", "claim"))
			Expect(cbtpaths.GetQCOW2OverlayPath(vmi, &vmi.Spec.Volumes[0])).To(HaveSuffix(cbtpaths.GetQCOW2OverlayBackendPath("disk", "claim")))
		})
	})
})
