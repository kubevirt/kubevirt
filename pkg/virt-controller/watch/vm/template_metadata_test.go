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
	"errors"
	"maps"

	"go.uber.org/mock/gomock"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	k8sv1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	v1 "kubevirt.io/api/core/v1"
	cdifake "kubevirt.io/client-go/containerizeddataimporter/fake"
	"kubevirt.io/client-go/kubecli"
	"kubevirt.io/client-go/kubevirt/fake"
	kvtesting "kubevirt.io/client-go/testing"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	virtcontroller "kubevirt.io/kubevirt/pkg/controller"
	controllertesting "kubevirt.io/kubevirt/pkg/controller/testing"
	instancetypecontroller "kubevirt.io/kubevirt/pkg/instancetype/controller/vm"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/network/istio"
	"kubevirt.io/kubevirt/pkg/render/metadata"
	"kubevirt.io/kubevirt/pkg/storage/velero"
	"kubevirt.io/kubevirt/pkg/testutils"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-controller/watch/descheduler"
	watchtesting "kubevirt.io/kubevirt/pkg/virt-controller/watch/testing"
)

var _ = Describe("VirtualMachine template labels and annotations", func() {
	var (
		controller     *Controller
		mockQueue      *testutils.MockWorkQueue[string]
		virtFakeClient *fake.Clientset
		kvStore        cache.Store
	)

	BeforeEach(func() {
		virtClient := kubecli.NewMockKubevirtClient(gomock.NewController(GinkgoT()))
		virtFakeClient = fake.NewSimpleClientset()
		virtFakeClient.PrependReactor("update", "virtualmachines",
			UpdateReactor(SubresourceHandle, virtFakeClient.Tracker(), ModifyStatusOnlyVM))
		virtFakeClient.PrependReactor("update", "virtualmachines",
			UpdateReactor(Handle, virtFakeClient.Tracker(), ModifyVM))
		virtFakeClient.PrependReactor("patch", "virtualmachines",
			PatchReactor(SubresourceHandle, virtFakeClient.Tracker(), ModifyStatusOnlyVM))
		virtFakeClient.PrependReactor("patch", "virtualmachines",
			PatchReactor(Handle, virtFakeClient.Tracker(), ModifyVM))

		dataVolumeInformer, _ := testutils.NewFakeInformerFor(&cdiv1.DataVolume{})
		dataSourceInformer, _ := testutils.NewFakeInformerFor(&cdiv1.DataSource{})
		kvInformer, _ := testutils.NewFakeInformerFor(&v1.KubeVirt{})
		vmiInformer, _ := testutils.NewFakeInformerWithIndexersFor(&v1.VirtualMachineInstance{}, virtcontroller.GetVMIInformerIndexers())
		vmInformer, _ := testutils.NewFakeInformerWithIndexersFor(&v1.VirtualMachine{}, virtcontroller.GetVirtualMachineInformerIndexers())
		pvcInformer, _ := testutils.NewFakeInformerFor(&k8sv1.PersistentVolumeClaim{})
		namespaceInformer, _ := testutils.NewFakeInformerFor(&k8sv1.Namespace{})
		Expect(namespaceInformer.GetStore().Add(&k8sv1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: metav1.NamespaceDefault}})).To(Succeed())
		crInformer, _ := testutils.NewFakeInformerWithIndexersFor(&appsv1.ControllerRevision{}, cache.Indexers{
			"vm": func(obj any) ([]string, error) {
				cr := obj.(*appsv1.ControllerRevision)
				for _, ref := range cr.OwnerReferences {
					if ref.Kind == "VirtualMachine" {
						return []string{string(ref.UID)}, nil
					}
				}
				return nil, nil
			},
		})

		var config *virtconfig.ClusterConfig
		config, _, kvStore = testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
		mockQueue = testutils.NewMockWorkQueue(testutils.NewFrozenClockRateLimitingQueue("virt-controller-vm"))
		controller, _ = NewController(mockQueue,
			vmiInformer,
			vmInformer,
			dataVolumeInformer,
			dataSourceInformer,
			kvInformer,
			namespaceInformer,
			pvcInformer,
			crInformer,
			record.NewFakeRecorder(100),
			virtClient,
			config,
			nil,
			instancetypecontroller.NewControllerStub(),
		)

		virtClient.EXPECT().VirtualMachineInstance(metav1.NamespaceDefault).Return(
			virtFakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault),
		).AnyTimes()
		virtClient.EXPECT().VirtualMachine(metav1.NamespaceDefault).Return(
			virtFakeClient.KubevirtV1().VirtualMachines(metav1.NamespaceDefault),
		).AnyTimes()
		virtClient.EXPECT().GeneratedKubeVirtClient().Return(virtFakeClient).AnyTimes()
		cdiClient := cdifake.NewSimpleClientset()
		virtClient.EXPECT().CdiClient().Return(cdiClient).AnyTimes()
		cdiClient.Fake.PrependReactor("*", "*", func(action testing.Action) (bool, runtime.Object, error) {
			Expect(action).To(BeNil())
			return true, nil, nil
		})
		k8sClient := k8sfake.NewSimpleClientset()
		virtClient.EXPECT().AppsV1().Return(k8sClient.AppsV1()).AnyTimes()
		virtClient.EXPECT().CoreV1().Return(k8sClient.CoreV1()).AnyTimes()
		virtClient.EXPECT().AuthorizationV1().Return(k8sClient.AuthorizationV1()).AnyTimes()
	})

	// createVMRevision returns the controller revision that records the spec the VM was started with.
	createVMRevision := func(vm *v1.VirtualMachine) *appsv1.ControllerRevision {
		vmBytes, err := json.Marshal(vm)
		Expect(err).ToNot(HaveOccurred())
		var raw map[string]any
		Expect(json.Unmarshal(vmBytes, &raw)).To(Succeed())
		data, err := json.Marshal(map[string]any{"spec": raw["spec"]})
		Expect(err).ToNot(HaveOccurred())
		return &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{
				Name:            getVMRevisionName(vm.UID, vm.Generation),
				Namespace:       vm.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(vm, v1.VirtualMachineGroupVersionKind)},
			},
			Data:     runtime.RawExtension{Raw: data},
			Revision: vm.Generation,
		}
	}

	addVirtualMachine := func(vm *v1.VirtualMachine) {
		key, err := virtcontroller.KeyFunc(vm)
		Expect(err).ToNot(HaveOccurred())
		controller.Queue.Add(key)
		Expect(controller.vmIndexer.Add(vm)).To(Succeed())
	}

	sanityExecute := func() {
		controllertesting.SanityExecute(controller, []cache.Store{
			controller.vmiIndexer, controller.vmIndexer, controller.dataSourceStore, controller.dataVolumeStore,
			controller.namespaceStore, controller.pvcStore, controller.crIndexer,
		}, Default)
	}

	Context("template labels and annotations", func() {
		const (
			userKey          = "example.com/team"
			otherUserKey     = "example.com/tier"
			externalKey      = "added.example.com/by"
			protectedLabel   = v1.NodeNameLabel
			ovnAnnotation    = "k8s.ovn.org/pod-networks"
			calicoAnnotation = "cni.projectcalico.org/ipAddrs"
			logFilters       = v1.CustomLibvirtLogFiltersAnnotation
			initialValue     = "initial"
			updatedValue     = "updated"
			deschedulerEvict = descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction
			appliedFilters   = "3:remote 1:*"
			desiredFilters   = "3:util.json 1:*"
		)

		setConfig := func(strategy v1.VMRolloutStrategy, methods ...v1.WorkloadUpdateMethod) {
			testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
				Spec: v1.KubeVirtSpec{
					Configuration:          v1.KubeVirtConfiguration{VMRolloutStrategy: new(strategy)},
					WorkloadUpdateStrategy: v1.KubeVirtWorkloadUpdateStrategy{WorkloadUpdateMethods: methods},
				},
			})
		}

		// newVMAndVMIStartedWith returns a running VM with the given template labels and annotations,
		// and its VMI with the given extra labels and annotations. The start revision of the VM, which
		// the RestartRequired condition is evaluated against, has the given started template metadata.
		newVMAndVMIStartedWith := func(
			templateLabels, templateAnnotations, startedLabels, startedAnnotations, vmiLabels, vmiAnnotations map[string]string,
		) (*v1.VirtualMachine, *v1.VirtualMachineInstance) {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)
			vm.Generation = 1
			startedVM := vm.DeepCopy()
			startedVM.Spec.Template.ObjectMeta.Labels = startedLabels
			startedVM.Spec.Template.ObjectMeta.Annotations = startedAnnotations
			Expect(controller.crIndexer.Add(createVMRevision(startedVM))).To(Succeed())
			vm.Spec.Template.ObjectMeta.Labels = templateLabels
			vm.Spec.Template.ObjectMeta.Annotations = templateAnnotations
			vmi.Labels = maps.Clone(vmiLabels)
			maps.Copy(vmi.Annotations, vmiAnnotations)
			vmi.Status.VirtualMachineRevisionName = getVMRevisionName(vm.UID, vm.Generation)
			return vm, vmi
		}

		// newVMAndVMI returns a running VM and its VMI, which was started from the template the VMI
		// metadata comes from.
		newVMAndVMI := func(templateLabels, templateAnnotations, vmiLabels, vmiAnnotations map[string]string) (*v1.VirtualMachine, *v1.VirtualMachineInstance) {
			return newVMAndVMIStartedWith(templateLabels, templateAnnotations, vmiLabels, vmiAnnotations, vmiLabels, vmiAnnotations)
		}

		runSync := func(vm *v1.VirtualMachine, vmi *v1.VirtualMachineInstance) (*v1.VirtualMachine, *v1.VirtualMachineInstance) {
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			addVirtualMachine(vm)
			vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

			sanityExecute()

			updatedVMI, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			updatedVM, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			return updatedVM, updatedVMI
		}

		vmiPatches := func() int {
			return len(kvtesting.FilterActions(&virtFakeClient.Fake, "patch", "virtualmachineinstances"))
		}

		hasRestartRequired := func(vm *v1.VirtualMachine) bool {
			return virtcontroller.NewVirtualMachineConditionManager().HasCondition(vm, v1.VirtualMachineRestartRequired)
		}

		DescribeTable("should reconcile template annotations with the VMI under LiveUpdate", func(templateAnnotations, vmiAnnotations, expected map[string]string, expectedPatches int) {
			setConfig(v1.VMRolloutStrategyLiveUpdate)
			vm, vmi := newVMAndVMI(nil, templateAnnotations, nil, nil)
			expectedAnnotations := maps.Clone(vmi.Annotations)
			maps.Copy(vmi.Annotations, vmiAnnotations)
			maps.Copy(expectedAnnotations, expected)

			_, updated := runSync(vm, vmi)

			Expect(updated.Annotations).To(Equal(expectedAnnotations))
			Expect(vmiPatches()).To(Equal(expectedPatches))
		},
			Entry("adds an ordinary annotation",
				map[string]string{userKey: initialValue},
				map[string]string{},
				map[string]string{userKey: initialValue},
				1,
			),
			Entry("updates an ordinary annotation",
				map[string]string{userKey: updatedValue},
				map[string]string{userKey: initialValue},
				map[string]string{userKey: updatedValue},
				1,
			),
			Entry("removes an ordinary annotation that was removed from the template",
				map[string]string{},
				map[string]string{userKey: initialValue},
				map[string]string{},
				1,
			),
			Entry("removes an ordinary annotation that was added to the VMI directly",
				map[string]string{userKey: initialValue},
				map[string]string{userKey: initialValue, externalKey: initialValue},
				map[string]string{userKey: initialValue},
				1,
			),
			Entry("does nothing when the VMI is in sync",
				map[string]string{userKey: initialValue, otherUserKey: initialValue},
				map[string]string{userKey: initialValue, otherUserKey: initialValue},
				map[string]string{userKey: initialValue, otherUserKey: initialValue},
				0,
			),
			Entry("keeps protected annotations that are not in the template",
				map[string]string{},
				map[string]string{ovnAnnotation: "{}", v1.DeprecatedNonRootVMIAnnotation: ""},
				map[string]string{ovnAnnotation: "{}", v1.DeprecatedNonRootVMIAnnotation: ""},
				0,
			),
			Entry("never changes a protected annotation",
				map[string]string{ovnAnnotation: "{\"changed\":true}"},
				map[string]string{ovnAnnotation: "{}"},
				map[string]string{ovnAnnotation: "{}"},
				0,
			),
			Entry("never changes a render-affecting annotation in place",
				map[string]string{logFilters: desiredFilters},
				map[string]string{logFilters: appliedFilters},
				map[string]string{logFilters: appliedFilters},
				0,
			),
			Entry("never removes a render-affecting annotation in place",
				map[string]string{},
				map[string]string{logFilters: appliedFilters},
				map[string]string{logFilters: appliedFilters},
				0,
			),
			Entry("never changes a boot-only annotation in place",
				map[string]string{v1.DisablePCIHole64: "true"},
				map[string]string{},
				map[string]string{},
				0,
			),
			Entry("keeps syncing the descheduler annotation",
				map[string]string{deschedulerEvict: updatedValue},
				map[string]string{deschedulerEvict: initialValue},
				map[string]string{deschedulerEvict: updatedValue},
				1,
			),
		)

		It("should remove the descheduler annotation when it is removed from the template", func() {
			setConfig(v1.VMRolloutStrategyLiveUpdate)
			vm, vmi := newVMAndVMI(nil, nil, nil, map[string]string{deschedulerEvict: initialValue})

			_, updated := runSync(vm, vmi)

			Expect(updated.Annotations).ToNot(HaveKey(deschedulerEvict))
		})

		DescribeTable("should reconcile template labels with the VMI under LiveUpdate", func(templateLabels, vmiLabels, expectedLabels map[string]string) {
			setConfig(v1.VMRolloutStrategyLiveUpdate)
			vm, vmi := newVMAndVMI(templateLabels, nil, vmiLabels, nil)

			_, updated := runSync(vm, vmi)

			Expect(updated.Labels).To(Equal(expectedLabels))
		},
			Entry("adds and updates ordinary labels",
				map[string]string{userKey: updatedValue, otherUserKey: initialValue},
				map[string]string{userKey: initialValue},
				map[string]string{userKey: updatedValue, otherUserKey: initialValue},
			),
			Entry("removes ordinary labels, also when added to the VMI directly, and keeps a protected one",
				map[string]string{},
				map[string]string{userKey: initialValue, externalKey: initialValue, protectedLabel: "node01"},
				map[string]string{protectedLabel: "node01"},
			),
			Entry("never changes a protected label",
				map[string]string{protectedLabel: "node02", userKey: initialValue},
				map[string]string{protectedLabel: "node01", userKey: initialValue},
				map[string]string{protectedLabel: "node01", userKey: initialValue},
			),
			Entry("never changes a render-affecting label in place",
				map[string]string{metadata.LogVerbosityLabel: "6"},
				map[string]string{metadata.LogVerbosityLabel: "2"},
				map[string]string{metadata.LogVerbosityLabel: "2"},
			),
		)

		It("should leave template changes for the next start under Stage", func() {
			setConfig(v1.VMRolloutStrategyStage)
			vm, vmi := newVMAndVMI(
				map[string]string{userKey: updatedValue},
				map[string]string{userKey: updatedValue, deschedulerEvict: updatedValue},
				map[string]string{userKey: initialValue, externalKey: initialValue},
				map[string]string{userKey: initialValue, externalKey: initialValue},
			)

			updatedVM, updated := runSync(vm, vmi)

			Expect(updated.Labels).To(Equal(map[string]string{userKey: initialValue, externalKey: initialValue}))
			Expect(updated.Annotations).To(HaveKeyWithValue(userKey, initialValue))
			Expect(updated.Annotations).To(HaveKeyWithValue(externalKey, initialValue))
			Expect(updated.Annotations).ToNot(HaveKey(deschedulerEvict),
				"the descheduler annotations of the template take effect at the next start too")
			Expect(hasRestartRequired(updatedVM)).To(BeTrue())
		})

		DescribeTable("should set RestartRequired for changes that are not applied to the running VMI", func(strategy v1.VMRolloutStrategy, templateLabels, templateAnnotations, vmiLabels, vmiAnnotations map[string]string, expected bool) {
			setConfig(strategy)
			vm, vmi := newVMAndVMI(templateLabels, templateAnnotations, vmiLabels, vmiAnnotations)

			updatedVM, _ := runSync(vm, vmi)

			Expect(hasRestartRequired(updatedVM)).To(Equal(expected))
		},
			Entry("not with LiveUpdate for an ordinary change",
				v1.VMRolloutStrategyLiveUpdate,
				map[string]string{userKey: updatedValue}, map[string]string{userKey: updatedValue},
				map[string]string{userKey: initialValue}, map[string]string{userKey: initialValue},
				false,
			),
			Entry("with LiveUpdate for a render-affecting annotation",
				v1.VMRolloutStrategyLiveUpdate,
				nil, map[string]string{logFilters: desiredFilters},
				nil, map[string]string{logFilters: appliedFilters},
				true,
			),
			Entry("with LiveUpdate for a render-affecting label",
				v1.VMRolloutStrategyLiveUpdate,
				map[string]string{metadata.DebugLogsLabel: "true"}, nil,
				nil, nil,
				true,
			),
			Entry("with LiveUpdate for an Istio annotation",
				v1.VMRolloutStrategyLiveUpdate,
				nil, map[string]string{istio.InjectSidecarAnnotation: "true"},
				nil, nil,
				true,
			),
			Entry("with LiveUpdate for a boot-only annotation",
				v1.VMRolloutStrategyLiveUpdate,
				nil, map[string]string{v1.DisablePCIHole64: "true"},
				nil, nil,
				true,
			),
			Entry("with LiveUpdate for a protected key changed since start",
				v1.VMRolloutStrategyLiveUpdate,
				nil, map[string]string{calicoAnnotation: "[\"10.0.0.2\"]"},
				nil, map[string]string{calicoAnnotation: "[\"10.0.0.1\"]"},
				true,
			),
			Entry("with Stage for an ordinary change",
				v1.VMRolloutStrategyStage,
				nil, map[string]string{userKey: updatedValue},
				nil, map[string]string{userKey: initialValue},
				true,
			),
			Entry("with Stage for a descheduler annotation changed since start",
				v1.VMRolloutStrategyStage,
				nil, map[string]string{deschedulerEvict: updatedValue},
				nil, map[string]string{deschedulerEvict: initialValue},
				true,
			),
			Entry("not with LiveUpdate for a descheduler annotation, which is mirrored",
				v1.VMRolloutStrategyLiveUpdate,
				nil, map[string]string{deschedulerEvict: updatedValue},
				nil, map[string]string{deschedulerEvict: initialValue},
				false,
			),
			Entry("with Stage for a protected key changed since start",
				v1.VMRolloutStrategyStage,
				nil, map[string]string{calicoAnnotation: "[\"10.0.0.2\"]"},
				nil, map[string]string{calicoAnnotation: "[\"10.0.0.1\"]"},
				true,
			),
			Entry("not with Stage when the VMI is in sync",
				v1.VMRolloutStrategyStage,
				map[string]string{userKey: initialValue}, map[string]string{logFilters: appliedFilters},
				map[string]string{userKey: initialValue}, map[string]string{logFilters: appliedFilters},
				false,
			),
		)

		DescribeTable("should not treat annotations applied from the instancetype or preference as changes", func(strategy v1.VMRolloutStrategy) {
			setConfig(strategy)
			controller.instancetypeController = &annotatingInstancetypeHandler{
				instancetypeHandler: instancetypecontroller.NewControllerStub(),
				annotations:         map[string]string{userKey: initialValue, logFilters: appliedFilters},
			}
			vm, vmi := newVMAndVMI(nil, nil, nil, map[string]string{userKey: initialValue, logFilters: appliedFilters})

			updatedVM, updated := runSync(vm, vmi)

			Expect(updated.Annotations).To(HaveKeyWithValue(userKey, initialValue))
			Expect(updated.Annotations).To(HaveKeyWithValue(logFilters, appliedFilters))
			Expect(vmiPatches()).To(BeZero())
			Expect(hasRestartRequired(updatedVM)).To(BeFalse())
		},
			Entry("with the LiveUpdate rollout strategy", v1.VMRolloutStrategyLiveUpdate),
			Entry("with the Stage rollout strategy", v1.VMRolloutStrategyStage),
		)

		DescribeTable("should not set RestartRequired for keys that are only on the VMI", func(strategy v1.VMRolloutStrategy) {
			setConfig(strategy)
			vm, vmi := newVMAndVMIStartedWith(
				nil, nil,
				nil, nil,
				map[string]string{externalKey: initialValue, protectedLabel: "node01"},
				map[string]string{v1.DisablePCIHole64: "true", ovnAnnotation: "{}"},
			)

			updatedVM, _ := runSync(vm, vmi)

			Expect(hasRestartRequired(updatedVM)).To(BeFalse())
		},
			Entry("with the LiveUpdate rollout strategy", v1.VMRolloutStrategyLiveUpdate),
			Entry("with the Stage rollout strategy", v1.VMRolloutStrategyStage),
		)

		It("should remove RestartRequired once the template matches the running VMI again", func() {
			setConfig(v1.VMRolloutStrategyStage)
			vm, vmi := newVMAndVMI(nil, map[string]string{userKey: initialValue}, nil, map[string]string{userKey: initialValue})
			vm.Status.Conditions = append(vm.Status.Conditions, v1.VirtualMachineCondition{
				Type:    v1.VirtualMachineRestartRequired,
				Status:  k8sv1.ConditionTrue,
				Message: templateMetadataRestartMessage,
			})

			updatedVM, _ := runSync(vm, vmi)

			Expect(hasRestartRequired(updatedVM)).To(BeFalse())
		})

		It("should retry with backoff when the VMI keys are changed again during the update", func() {
			setConfig(v1.VMRolloutStrategyLiveUpdate)
			virtFakeClient.Fake.PrependReactor("patch", "virtualmachineinstances", func(action testing.Action) (bool, runtime.Object, error) {
				// Answer like a mutating admission policy that removes the label again.
				patchAction := action.(testing.PatchAction)
				obj, err := virtFakeClient.Tracker().Get(patchAction.GetResource(), patchAction.GetNamespace(), patchAction.GetName())
				return true, obj, err
			})
			vm, vmi := newVMAndVMI(map[string]string{userKey: updatedValue}, nil, nil, nil)

			runSync(vm, vmi)

			Expect(vmiPatches()).To(Equal(1))
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
		})

		DescribeTable("should not change template keys when the startup metadata cannot be computed", func(strategy v1.VMRolloutStrategy) {
			setConfig(strategy)
			controller.instancetypeController = &annotatingInstancetypeHandler{
				instancetypeHandler: instancetypecontroller.NewControllerStub(),
				err:                 errors.New("instancetype revision not found"),
			}
			vm, vmi := newVMAndVMI(nil, map[string]string{userKey: updatedValue}, nil, map[string]string{userKey: initialValue})

			updatedVM, updated := runSync(vm, vmi)

			Expect(updated.Annotations).To(HaveKeyWithValue(userKey, initialValue))
			Expect(hasRestartRequired(updatedVM)).To(BeFalse())
		},
			Entry("with the LiveUpdate rollout strategy", v1.VMRolloutStrategyLiveUpdate),
			Entry("with the Stage rollout strategy", v1.VMRolloutStrategyStage),
		)

		It("should keep the VMI untouched when a patch conflicts and retry", func() {
			setConfig(v1.VMRolloutStrategyLiveUpdate)
			virtFakeClient.Fake.PrependReactor("patch", "virtualmachineinstances", func(_ testing.Action) (bool, runtime.Object, error) {
				return true, nil, k8serrors.NewConflict(v1.Resource("virtualmachineinstances"), "testvmi", errors.New("conflict"))
			})
			vm, vmi := newVMAndVMI(map[string]string{userKey: updatedValue}, nil, nil, nil)

			_, updated := runSync(vm, vmi)

			Expect(updated.Labels).ToNot(HaveKey(userKey))
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
		})

		It("should continue with the other changes of the VM when the patch is rejected", func() {
			setConfig(v1.VMRolloutStrategyLiveUpdate)
			virtFakeClient.Fake.PrependReactor("patch", "virtualmachineinstances", func(_ testing.Action) (bool, runtime.Object, error) {
				return true, nil, k8serrors.NewForbidden(v1.Resource("virtualmachineinstances"), "testvmi", errors.New("denied by policy"))
			})
			vm, vmi := newVMAndVMI(map[string]string{userKey: updatedValue}, nil, nil, nil)
			vmi.Annotations[v1.PciTopologyVersionAnnotation] = "v3"

			updatedVM, updated := runSync(vm, vmi)

			Expect(updated.Labels).ToNot(HaveKey(userKey))
			Expect(updatedVM.Spec.Template.ObjectMeta.Annotations).To(HaveKeyWithValue(v1.PciTopologyVersionAnnotation, "v3"),
				"the VM is still updated")
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1), "the rejected update is retried with backoff")
		})

		Context("with render-affecting changes", func() {
			setMigratable := func(vmi *v1.VirtualMachineInstance) {
				vmi.Status.Conditions = append(vmi.Status.Conditions, v1.VirtualMachineInstanceCondition{
					Type:   v1.VirtualMachineInstanceIsMigratable,
					Status: k8sv1.ConditionTrue,
				})
			}

			setMigrating := func(vmi *v1.VirtualMachineInstance) {
				setMigratable(vmi)
				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
					TargetNode: "node02", StartTimestamp: new(metav1.Now()),
				}
			}

			setHandedOff := func(vmi *v1.VirtualMachineInstance) {
				setMigratable(vmi)
				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{TargetNode: "node02"}
			}

			setPreviouslyMigrated := func(failed bool) func(*v1.VirtualMachineInstance) {
				return func(vmi *v1.VirtualMachineInstance) {
					setMigratable(vmi)
					vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
						TargetNode: "node02", StartTimestamp: new(metav1.Now()), EndTimestamp: new(metav1.Now()),
						Completed: !failed, Failed: failed,
					}
				}
			}

			noChange := func(*v1.VirtualMachineInstance) {}

			DescribeTable("should hand a change to the VMI only when it can be rolled out by live migration", func(
				strategy v1.VMRolloutStrategy, methods []v1.WorkloadUpdateMethod, prepare func(*v1.VirtualMachineInstance),
				expectedVerbosity, expectedFilters string, expectRestartRequired bool,
			) {
				setConfig(strategy, methods...)
				vm, vmi := newVMAndVMI(
					map[string]string{metadata.LogVerbosityLabel: "6"}, map[string]string{logFilters: desiredFilters},
					map[string]string{metadata.LogVerbosityLabel: "2"}, map[string]string{logFilters: appliedFilters},
				)
				prepare(vmi)

				updatedVM, updated := runSync(vm, vmi)

				Expect(updated.Labels).To(HaveKeyWithValue(metadata.LogVerbosityLabel, expectedVerbosity))
				Expect(updated.Annotations).To(HaveKeyWithValue(logFilters, expectedFilters))
				Expect(hasRestartRequired(updatedVM)).To(Equal(expectRestartRequired))
			},
				Entry("with LiveUpdate, live migration of workloads and a live-migratable VMI",
					v1.VMRolloutStrategyLiveUpdate, []v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate}, setMigratable,
					"6", desiredFilters, false),
				Entry("not while the VMI is migrating, without requiring a restart",
					v1.VMRolloutStrategyLiveUpdate, []v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate}, setMigrating,
					"2", appliedFilters, false),
				Entry("not while the VMI is handed to a migration target that has not started, without requiring a restart",
					v1.VMRolloutStrategyLiveUpdate, []v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate}, setHandedOff,
					"2", appliedFilters, false),
				Entry("after an earlier migration completed",
					v1.VMRolloutStrategyLiveUpdate, []v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate}, setPreviouslyMigrated(false),
					"6", desiredFilters, false),
				Entry("after an earlier migration failed",
					v1.VMRolloutStrategyLiveUpdate, []v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate}, setPreviouslyMigrated(true),
					"6", desiredFilters, false),
				Entry("not when the VMI is not live-migratable",
					v1.VMRolloutStrategyLiveUpdate, []v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate}, noChange,
					"2", appliedFilters, true),
				Entry("not when workloads may only be evicted",
					v1.VMRolloutStrategyLiveUpdate, []v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodEvict}, setMigratable,
					"2", appliedFilters, true),
				Entry("not with Stage",
					v1.VMRolloutStrategyStage, []v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate}, setMigratable,
					"2", appliedFilters, true),
			)

			DescribeTable("should require a restart for a change handed to the VMI that can no longer be rolled out", func(migratable, expected bool) {
				setConfig(v1.VMRolloutStrategyLiveUpdate, v1.WorkloadUpdateMethodLiveMigrate)
				vm, vmi := newVMAndVMIStartedWith(
					nil, map[string]string{logFilters: desiredFilters},
					nil, map[string]string{logFilters: appliedFilters},
					nil, map[string]string{logFilters: desiredFilters},
				)
				if migratable {
					setMigratable(vmi)
				}
				vmi.Status.Conditions = append(vmi.Status.Conditions, v1.VirtualMachineInstanceCondition{
					Type:   v1.VirtualMachineInstanceMigrationRequired,
					Status: k8sv1.ConditionTrue,
					Reason: v1.VirtualMachineInstanceReasonAutoMigrationDueToAnnotationLabelChange,
				})

				updatedVM, _ := runSync(vm, vmi)

				Expect(hasRestartRequired(updatedVM)).To(Equal(expected))
			},
				Entry("when the VMI is no longer live-migratable", false, true),
				Entry("not while it waits for the migration", true, false),
			)

			It("should require a restart for the Istio sidecar injection with passt", func() {
				setConfig(v1.VMRolloutStrategyLiveUpdate, v1.WorkloadUpdateMethodLiveMigrate)
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vm.Generation = 1
				vmi.Spec.Networks = []v1.Network{*v1.DefaultPodNetwork()}
				vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{libvmi.NewInterface(v1.DefaultPodNetwork().Name, libvmi.WithPasstBinding())}
				vm.Spec.Template.Spec = *vmi.Spec.DeepCopy()
				Expect(controller.crIndexer.Add(createVMRevision(vm))).To(Succeed())
				vmi.Status.VirtualMachineRevisionName = getVMRevisionName(vm.UID, vm.Generation)
				vm.Spec.Template.ObjectMeta.Annotations = map[string]string{istio.InjectSidecarAnnotation: "true"}
				setMigratable(vmi)

				updatedVM, updated := runSync(vm, vmi)

				Expect(updated.Annotations).ToNot(HaveKey(istio.InjectSidecarAnnotation))
				Expect(hasRestartRequired(updatedVM)).To(BeTrue())
			})

			It("should keep the VMI untouched when the patch conflicts and retry", func() {
				setConfig(v1.VMRolloutStrategyLiveUpdate, v1.WorkloadUpdateMethodLiveMigrate)
				virtFakeClient.Fake.PrependReactor("patch", "virtualmachineinstances", func(_ testing.Action) (bool, runtime.Object, error) {
					return true, nil, k8serrors.NewConflict(v1.Resource("virtualmachineinstances"), "testvmi", errors.New("conflict"))
				})
				vm, vmi := newVMAndVMI(nil, map[string]string{logFilters: desiredFilters}, nil, map[string]string{logFilters: appliedFilters})
				setMigratable(vmi)

				_, updated := runSync(vm, vmi)

				Expect(updated.Annotations).To(HaveKeyWithValue(logFilters, appliedFilters))
				Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
			})

			It("should continue with the other changes of the VM when the patch is rejected", func() {
				setConfig(v1.VMRolloutStrategyLiveUpdate, v1.WorkloadUpdateMethodLiveMigrate)
				virtFakeClient.Fake.PrependReactor("patch", "virtualmachineinstances", func(_ testing.Action) (bool, runtime.Object, error) {
					return true, nil, k8serrors.NewForbidden(v1.Resource("virtualmachineinstances"), "testvmi", errors.New("denied by policy"))
				})
				vm, vmi := newVMAndVMI(nil, map[string]string{logFilters: desiredFilters}, nil, map[string]string{logFilters: appliedFilters})
				setMigratable(vmi)
				vmi.Annotations[v1.PciTopologyVersionAnnotation] = "v3"

				updatedVM, updated := runSync(vm, vmi)

				Expect(updated.Annotations).To(HaveKeyWithValue(logFilters, appliedFilters))
				Expect(updatedVM.Spec.Template.ObjectMeta.Annotations).To(HaveKeyWithValue(v1.PciTopologyVersionAnnotation, "v3"),
					"the VM is still updated")
				Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1), "the rejected update is retried with backoff")
			})

			DescribeTable("should remove a render-affecting key that is not desired", func(templateAnnotations, vmiAnnotations map[string]string, removedKey string) {
				setConfig(v1.VMRolloutStrategyLiveUpdate, v1.WorkloadUpdateMethodLiveMigrate)
				vm, vmi := newVMAndVMI(nil, templateAnnotations, nil, vmiAnnotations)
				setMigratable(vmi)

				updatedVM, updated := runSync(vm, vmi)

				Expect(updated.Annotations).ToNot(HaveKey(removedKey))
				Expect(hasRestartRequired(updatedVM)).To(BeFalse())
			},
				Entry("when it was removed from the template",
					map[string]string{}, map[string]string{logFilters: appliedFilters}, logFilters),
				Entry("when it was added to the VMI directly",
					map[string]string{logFilters: appliedFilters},
					map[string]string{logFilters: appliedFilters, v1.KeepLauncherAfterFailureAnnotation: "true"},
					v1.KeepLauncherAfterFailureAnnotation),
			)

			It("should keep holding boot-only and protected keys when render-affecting changes are rolled out", func() {
				setConfig(v1.VMRolloutStrategyLiveUpdate, v1.WorkloadUpdateMethodLiveMigrate)
				vm, vmi := newVMAndVMI(
					map[string]string{protectedLabel: "node02"},
					map[string]string{logFilters: desiredFilters, v1.DisablePCIHole64: "true", ovnAnnotation: "{}"},
					map[string]string{protectedLabel: "node01"},
					map[string]string{logFilters: appliedFilters},
				)
				setMigratable(vmi)

				updatedVM, updated := runSync(vm, vmi)

				Expect(updated.Annotations).To(HaveKeyWithValue(logFilters, desiredFilters))
				Expect(updated.Annotations).ToNot(HaveKey(v1.DisablePCIHole64))
				Expect(updated.Annotations).ToNot(HaveKey(ovnAnnotation))
				Expect(updated.Labels).To(HaveKeyWithValue(protectedLabel, "node01"))
				Expect(hasRestartRequired(updatedVM)).To(BeTrue(), "the boot-only change requires a restart")
			})
		})

		DescribeTable("should sync the velero skip hooks annotation from the VM metadata", func(strategy v1.VMRolloutStrategy, vmValue, vmiValue, expected *string) {
			setConfig(strategy)
			vm, vmi := newVMAndVMI(nil, nil, nil, nil)
			if vmValue != nil {
				vm.Annotations[velero.SkipHooksAnnotation] = *vmValue
			}
			if vmiValue != nil {
				vmi.Annotations[velero.SkipHooksAnnotation] = *vmiValue
			}

			updatedVM, updated := runSync(vm, vmi)

			if expected == nil {
				Expect(updated.Annotations).ToNot(HaveKey(velero.SkipHooksAnnotation))
			} else {
				Expect(updated.Annotations).To(HaveKeyWithValue(velero.SkipHooksAnnotation, *expected))
			}
			Expect(hasRestartRequired(updatedVM)).To(BeFalse())
		},
			Entry("adds it with LiveUpdate", v1.VMRolloutStrategyLiveUpdate, new("true"), nil, new("true")),
			Entry("removes it with LiveUpdate", v1.VMRolloutStrategyLiveUpdate, nil, new("true"), nil),
			Entry("adds it with Stage", v1.VMRolloutStrategyStage, new("true"), nil, new("true")),
		)
	})
})

// annotatingInstancetypeHandler adds annotations to a VMI when the instancetype and preference are
// applied, like the annotations of an instancetype or preference spec.
type annotatingInstancetypeHandler struct {
	instancetypeHandler
	annotations map[string]string
	err         error
}

func (h *annotatingInstancetypeHandler) ApplyToVMI(vm *v1.VirtualMachine, vmi *v1.VirtualMachineInstance) error {
	if h.err != nil {
		return h.err
	}
	if err := h.instancetypeHandler.ApplyToVMI(vm, vmi); err != nil {
		return err
	}
	if vmi.Annotations == nil {
		vmi.Annotations = map[string]string{}
	}
	for key, value := range h.annotations {
		if _, exists := vmi.Annotations[key]; !exists {
			vmi.Annotations[key] = value
		}
	}
	return nil
}
