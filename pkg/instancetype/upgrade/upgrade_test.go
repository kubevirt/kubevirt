//nolint:dupl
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
package upgrade_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	appsv1 "k8s.io/api/apps/v1"
	k8sv1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	virtv1 "kubevirt.io/api/core/v1"
	instancetypeapi "kubevirt.io/api/instancetype"
	instancetypev1beta1 "kubevirt.io/api/instancetype/v1beta1"
	"kubevirt.io/client-go/kubecli"
	fakeclientset "kubevirt.io/client-go/kubevirt/fake"

	"kubevirt.io/kubevirt/pkg/instancetype/revision"
	"kubevirt.io/kubevirt/pkg/instancetype/upgrade"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/testutils"
)

func deepCopyList(objects []any) []any {
	for i := range objects {
		objects[i] = objects[i].(runtime.Object).DeepCopyObject()
	}
	return objects
}

var _ = Describe("ControllerRevision upgrades", func() {
	type upgrader interface {
		Upgrade(vm *virtv1.VirtualMachine) error
	}

	var (
		vm *virtv1.VirtualMachine

		virtClient   *kubecli.MockKubevirtClient
		fakeVMClient *fakeclientset.Clientset

		upgradeHandler                  upgrader
		controllerrevisionInformerStore cache.Store
	)

	sanityUpgrade := func(vm *virtv1.VirtualMachine) error {
		stores := []cache.Store{controllerrevisionInformerStore}
		var listOfObjects [][]any

		for _, store := range stores {
			listOfObjects = append(listOfObjects, deepCopyList(store.List()))
		}

		err := upgradeHandler.Upgrade(vm)

		for i, objects := range listOfObjects {
			ExpectWithOffset(1, stores[i].List()).To(ConsistOf(objects...))
		}
		return err
	}

	BeforeEach(func() {
		controllerrevisionInformer, _ := testutils.NewFakeInformerFor(&appsv1.ControllerRevision{})
		controllerrevisionInformerStore = controllerrevisionInformer.GetStore()

		ctrl := gomock.NewController(GinkgoT())
		virtClient = kubecli.NewMockKubevirtClient(ctrl)

		// Create a single fake clientset to be reused across all calls
		fakeVMClient = fakeclientset.NewSimpleClientset()

		virtClient.EXPECT().AppsV1().Return(k8sfake.NewSimpleClientset().AppsV1()).AnyTimes()

		virtClient.EXPECT().VirtualMachine(metav1.NamespaceDefault).Return(
			fakeVMClient.KubevirtV1().VirtualMachines(metav1.NamespaceDefault),
		).AnyTimes()

		vm = libvmi.NewVirtualMachine(
			libvmi.New(libvmi.WithNamespace(k8sv1.NamespaceDefault)),
			libvmi.WithInstancetype("foo"),
			libvmi.WithPreference("bar"),
		)

		upgradeHandler = upgrade.New(controllerrevisionInformerStore, virtClient)
	})

	createControllerRevisionFromObject := func(obj runtime.Object) *appsv1.ControllerRevision {
		originalCR, err := revision.CreateControllerRevision(vm, obj)
		Expect(err).ToNot(HaveOccurred())

		originalCR.Data.Raw, err = json.Marshal(originalCR.Data.Object)
		Expect(err).ToNot(HaveOccurred())

		return originalCR
	}

	DescribeTable("should upgrade ControllerRevisions containing", func(
		createInstancetypeCR func() *appsv1.ControllerRevision,
		createPreferenceCR func() *appsv1.ControllerRevision,
	) {
		originalInstancetypeCR := createInstancetypeCR()
		Expect(controllerrevisionInformerStore.Add(originalInstancetypeCR)).To(Succeed())
		vm.Status.InstancetypeRef = &virtv1.InstancetypeStatusRef{
			ControllerRevisionRef: &virtv1.ControllerRevisionRef{
				Name: originalInstancetypeCR.Name,
			},
		}

		originalPreferenceCR := createPreferenceCR()
		Expect(controllerrevisionInformerStore.Add(originalPreferenceCR)).To(Succeed())
		vm.Status.PreferenceRef = &virtv1.InstancetypeStatusRef{
			ControllerRevisionRef: &virtv1.ControllerRevisionRef{
				Name: originalPreferenceCR.Name,
			},
		}

		var err error
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		Expect(sanityUpgrade(vm)).To(Succeed())

		vm, err = virtClient.VirtualMachine(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())

		Expect(vm.Status.InstancetypeRef.ControllerRevisionRef.Name).ToNot(Equal(originalInstancetypeCR.Name))

		_, err = virtClient.AppsV1().ControllerRevisions(vm.Namespace).Get(
			context.Background(), originalInstancetypeCR.Name, metav1.GetOptions{},
		)
		Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))

		newInstancetypeCR, err := virtClient.AppsV1().ControllerRevisions(vm.Namespace).Get(
			context.Background(), vm.Status.InstancetypeRef.ControllerRevisionRef.Name, metav1.GetOptions{},
		)
		Expect(err).ToNot(HaveOccurred())

		Expect(upgrade.IsObjectLatestVersion(newInstancetypeCR)).To(BeTrue())
		if originalKindLabel, hasLabel := originalInstancetypeCR.Labels[instancetypeapi.ControllerRevisionObjectKindLabel]; hasLabel {
			Expect(newInstancetypeCR.Labels).To(HaveKeyWithValue(instancetypeapi.ControllerRevisionObjectKindLabel, originalKindLabel))
		}

		Expect(vm.Status.PreferenceRef.ControllerRevisionRef.Name).ToNot(Equal(originalPreferenceCR.Name))

		_, err = virtClient.AppsV1().ControllerRevisions(vm.Namespace).Get(
			context.Background(), originalPreferenceCR.Name, metav1.GetOptions{},
		)
		Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))

		newPreferenceCR, err := virtClient.AppsV1().ControllerRevisions(vm.Namespace).Get(
			context.Background(), vm.Status.PreferenceRef.ControllerRevisionRef.Name, metav1.GetOptions{},
		)
		Expect(err).ToNot(HaveOccurred())

		Expect(upgrade.IsObjectLatestVersion(newPreferenceCR)).To(BeTrue())
		if originalKindLabel, hasLabel := originalPreferenceCR.Labels[instancetypeapi.ControllerRevisionObjectKindLabel]; hasLabel {
			Expect(newPreferenceCR.Labels).To(HaveKeyWithValue(instancetypeapi.ControllerRevisionObjectKindLabel, originalKindLabel))
		}
	},
		Entry("v1beta1 VirtualMachineClusterPreference & VirtualMachineClusterInstancetype without version label",
			func() *appsv1.ControllerRevision {
				cr := createControllerRevisionFromObject(
					&instancetypev1beta1.VirtualMachineClusterInstancetype{
						Name:      "instancetype",
						Namespace: vm.Namespace,
						Spec: instancetypev1beta1.VirtualMachineInstancetypeSpec{
							CPU: instancetypev1beta1.CPUInstancetype{
								Guest: uint32(1),
							},
							Memory: instancetypev1beta1.MemoryInstancetype{
								Guest: resource.MustParse("128Mi"),
							},
						},
					},
				)
				cr.Name = "legacy-clusterinstancetype-cr-name"
				delete(cr.Labels, instancetypeapi.ControllerRevisionObjectVersionLabel)
				return cr
			},
			func() *appsv1.ControllerRevision {
				cr := createControllerRevisionFromObject(
					&instancetypev1beta1.VirtualMachineClusterPreference{
						Name:      "preference",
						Namespace: vm.Namespace,
						Spec: instancetypev1beta1.VirtualMachinePreferenceSpec{
							CPU: &instancetypev1beta1.CPUPreferences{
								PreferredCPUTopology: new(instancetypev1beta1.Sockets),
							},
						},
					},
				)
				cr.Name = "legacy-clusterpreference-cr-name"
				delete(cr.Labels, instancetypeapi.ControllerRevisionObjectVersionLabel)
				return cr
			},
		),
		Entry("v1beta1 VirtualMachinePreference & VirtualMachineInstancetype without version label",
			func() *appsv1.ControllerRevision {
				cr := createControllerRevisionFromObject(
					&instancetypev1beta1.VirtualMachineInstancetype{
						Name:      "instancetype",
						Namespace: vm.Namespace,
						Spec: instancetypev1beta1.VirtualMachineInstancetypeSpec{
							CPU: instancetypev1beta1.CPUInstancetype{
								Guest: uint32(1),
							},
							Memory: instancetypev1beta1.MemoryInstancetype{
								Guest: resource.MustParse("128Mi"),
							},
						},
					},
				)
				cr.Name = "legacy-instancetype-cr-name"
				delete(cr.Labels, instancetypeapi.ControllerRevisionObjectVersionLabel)
				return cr
			},
			func() *appsv1.ControllerRevision {
				cr := createControllerRevisionFromObject(
					&instancetypev1beta1.VirtualMachinePreference{
						Name:      "preference",
						Namespace: vm.Namespace,
						Spec: instancetypev1beta1.VirtualMachinePreferenceSpec{
							CPU: &instancetypev1beta1.CPUPreferences{
								PreferredCPUTopology: new(instancetypev1beta1.Sockets),
							},
						},
					},
				)
				cr.Name = "legacy-preference-cr-name"
				delete(cr.Labels, instancetypeapi.ControllerRevisionObjectVersionLabel)
				return cr
			},
		),
	)

	DescribeTable("should leave latest ControllerRevisions unchanged", func(commonVersion string) {
		var labels map[string]string
		if commonVersion != "" {
			labels = map[string]string{
				instancetypeapi.ControllerRevisionObjectCommonInstancetypesVersionLabel: commonVersion,
			}
		}

		instancetypeCR := createControllerRevisionFromObject(&instancetypev1beta1.VirtualMachineClusterInstancetype{
			Name:   vm.Spec.Instancetype.Name,
			Labels: labels,
		})
		preferenceCR := createControllerRevisionFromObject(&instancetypev1beta1.VirtualMachineClusterPreference{
			Name:   vm.Spec.Preference.Name,
			Labels: labels,
		})
		Expect(upgrade.IsObjectLatestVersion(instancetypeCR)).To(BeTrue())
		Expect(upgrade.IsObjectLatestVersion(preferenceCR)).To(BeTrue())
		Expect(controllerrevisionInformerStore.Add(instancetypeCR)).To(Succeed())
		Expect(controllerrevisionInformerStore.Add(preferenceCR)).To(Succeed())
		vm.Status.InstancetypeRef = &virtv1.InstancetypeStatusRef{
			ControllerRevisionRef: &virtv1.ControllerRevisionRef{Name: instancetypeCR.Name},
		}
		vm.Status.PreferenceRef = &virtv1.InstancetypeStatusRef{
			ControllerRevisionRef: &virtv1.ControllerRevisionRef{Name: preferenceCR.Name},
		}
		originalVM := vm.DeepCopy()

		Expect(sanityUpgrade(vm)).To(Succeed())
		Expect(vm).To(Equal(originalVM))
		Expect(fakeVMClient.Actions()).To(BeEmpty())

		createdRevisions, err := virtClient.AppsV1().ControllerRevisions(vm.Namespace).List(context.Background(), metav1.ListOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(createdRevisions.Items).To(BeEmpty())
	},
		Entry("with the common-instancetypes version label", "v1.7.0"),
		Entry("without the common-instancetypes version label", ""),
	)

	DescribeTable("should not upgrade ControllerRevisions containing", func(
		createInstancetypeCR func() *appsv1.ControllerRevision,
		createPreferenceCR func() *appsv1.ControllerRevision,
	) {
		originalInstancetypeCR := createInstancetypeCR()
		Expect(controllerrevisionInformerStore.Add(originalInstancetypeCR)).To(Succeed())
		vm.Spec.Instancetype = &virtv1.InstancetypeMatcher{
			RevisionName: originalInstancetypeCR.Name,
		}

		originalPreferenceCR := createPreferenceCR()
		Expect(controllerrevisionInformerStore.Add(originalPreferenceCR)).To(Succeed())
		vm.Spec.Preference = &virtv1.PreferenceMatcher{
			RevisionName: originalPreferenceCR.Name,
		}

		var err error
		vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		Expect(sanityUpgrade(vm)).To(Succeed())

		vm, err = virtClient.VirtualMachine(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())

		Expect(vm.Spec.Instancetype.RevisionName).To(Equal(originalInstancetypeCR.Name))
		Expect(vm.Spec.Preference.RevisionName).To(Equal(originalPreferenceCR.Name))

		// Repeat the Upgrade call to show it is idempotent
		Expect(sanityUpgrade(vm)).To(Succeed())

		vm, err = virtClient.VirtualMachine(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())

		Expect(vm.Spec.Instancetype.RevisionName).To(Equal(originalInstancetypeCR.Name))
		Expect(vm.Spec.Preference.RevisionName).To(Equal(originalPreferenceCR.Name))
	},
		Entry("v1beta1 VirtualMachineClusterPreference & VirtualMachineClusterInstancetype",
			func() *appsv1.ControllerRevision {
				return createControllerRevisionFromObject(
					&instancetypev1beta1.VirtualMachineClusterInstancetype{
						Name:      "instancetype",
						Namespace: vm.Namespace,
						Spec: instancetypev1beta1.VirtualMachineInstancetypeSpec{
							CPU: instancetypev1beta1.CPUInstancetype{
								Guest: uint32(1),
							},
							Memory: instancetypev1beta1.MemoryInstancetype{
								Guest: resource.MustParse("128Mi"),
							},
						},
					},
				)
			},
			func() *appsv1.ControllerRevision {
				return createControllerRevisionFromObject(
					&instancetypev1beta1.VirtualMachineClusterPreference{
						Name:      "preference",
						Namespace: vm.Namespace,
						Spec: instancetypev1beta1.VirtualMachinePreferenceSpec{
							CPU: &instancetypev1beta1.CPUPreferences{
								PreferredCPUTopology: new(instancetypev1beta1.Sockets),
							},
						},
					},
				)
			},
		),
		Entry("v1beta1 VirtualMachinePreference & VirtualMachineInstancetype",
			func() *appsv1.ControllerRevision {
				return createControllerRevisionFromObject(
					&instancetypev1beta1.VirtualMachineInstancetype{
						Name:      "instancetype",
						Namespace: vm.Namespace,
						Spec: instancetypev1beta1.VirtualMachineInstancetypeSpec{
							CPU: instancetypev1beta1.CPUInstancetype{
								Guest: uint32(1),
							},
							Memory: instancetypev1beta1.MemoryInstancetype{
								Guest: resource.MustParse("128Mi"),
							},
						},
					},
				)
			},
			func() *appsv1.ControllerRevision {
				return createControllerRevisionFromObject(
					&instancetypev1beta1.VirtualMachinePreference{
						Name:      "preference",
						Namespace: vm.Namespace,
						Spec: instancetypev1beta1.VirtualMachinePreferenceSpec{
							CPU: &instancetypev1beta1.CPUPreferences{
								PreferredCPUTopology: new(instancetypev1beta1.Sockets),
							},
						},
					},
				)
			},
		),
	)

	It("should update vm.ObjectMeta.ResourceVersion after PatchStatus during Upgrade", func() {
		// Add reactor to simulate ResourceVersion incrementation on PatchStatus
		// This reactor ONLY sets ResourceVersion and doesn't try to apply the patch
		// The test focuses on verifying the fix: vm.ObjectMeta = patchedVM.ObjectMeta
		resourceVersionCounter := 0
		fakeVMClient.Fake.PrependReactor("patch", "virtualmachines", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
			patchAction := action.(testing.PatchAction)
			if patchAction.GetSubresource() == "status" {
				resourceVersionCounter++
				// Return a minimal VM with updated ResourceVersion
				// This simulates what a real API server would return
				return true, &virtv1.VirtualMachine{
					Name:            patchAction.GetName(),
					Namespace:       patchAction.GetNamespace(),
					ResourceVersion: fmt.Sprintf("%d", resourceVersionCounter),
				}, nil
			}
			return false, nil, nil
		})

		// Create a ControllerRevision without version label to trigger upgrade
		instancetypeCR := createControllerRevisionFromObject(
			&instancetypev1beta1.VirtualMachineClusterInstancetype{
				Name:      "test-instancetype",
				Namespace: vm.Namespace,
				Spec: instancetypev1beta1.VirtualMachineInstancetypeSpec{
					CPU: instancetypev1beta1.CPUInstancetype{
						Guest: uint32(2),
					},
					Memory: instancetypev1beta1.MemoryInstancetype{
						Guest: resource.MustParse("256Mi"),
					},
				},
			},
		)
		instancetypeCR.Name = "test-instancetype-cr"
		delete(instancetypeCR.Labels, instancetypeapi.ControllerRevisionObjectVersionLabel)

		Expect(controllerrevisionInformerStore.Add(instancetypeCR)).To(Succeed())
		vm.Status.InstancetypeRef = &virtv1.InstancetypeStatusRef{
			ControllerRevisionRef: &virtv1.ControllerRevisionRef{
				Name: instancetypeCR.Name,
			},
		}

		var err error
		vm, err = fakeVMClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		// Manually set initial ResourceVersion since fake clientset doesn't populate it on Create
		vm.ResourceVersion = "0"
		initialResourceVersion := vm.ResourceVersion
		Expect(initialResourceVersion).ToNot(BeEmpty())

		// Call Upgrade which will internally call PatchStatus
		err = upgradeHandler.Upgrade(vm)
		Expect(err).ToNot(HaveOccurred())

		// Verify that ResourceVersion was updated by PatchStatus
		// The fake clientset increments ResourceVersion on updates
		Expect(vm.ResourceVersion).ToNot(Equal(initialResourceVersion))
		Expect(vm.ResourceVersion).ToNot(BeEmpty())

		// Verify that the upgrade actually happened
		Expect(vm.Status.InstancetypeRef.ControllerRevisionRef.Name).ToNot(Equal(instancetypeCR.Name))
	})
})

var _ = Describe("ControllerRevision upgrade collisions", func() {
	setup := func(crName string) (*virtv1.VirtualMachine, *fakeclientset.Clientset, *k8sfake.Clientset, func() error) {
		informer, _ := testutils.NewFakeInformerFor(&appsv1.ControllerRevision{})
		virtClient := kubecli.NewMockKubevirtClient(gomock.NewController(GinkgoT()))
		vmClient := fakeclientset.NewSimpleClientset()
		k8sClient := k8sfake.NewSimpleClientset()
		virtClient.EXPECT().AppsV1().Return(k8sClient.AppsV1()).AnyTimes()
		virtClient.EXPECT().VirtualMachine(k8sv1.NamespaceDefault).
			Return(vmClient.KubevirtV1().VirtualMachines(k8sv1.NamespaceDefault)).AnyTimes()

		vm := libvmi.NewVirtualMachine(libvmi.New(libvmi.WithNamespace(k8sv1.NamespaceDefault)), libvmi.WithInstancetype("foo"))
		cr, err := revision.CreateControllerRevision(vm, &instancetypev1beta1.VirtualMachineInstancetype{
			Name: "foo", Namespace: vm.Namespace, UID: "uid", Generation: 1,
		})
		Expect(err).ToNot(HaveOccurred())
		cr.Data.Raw, err = json.Marshal(cr.Data.Object)
		Expect(err).ToNot(HaveOccurred())
		if crName != "" {
			cr.Name = crName
		}
		delete(cr.Labels, instancetypeapi.ControllerRevisionObjectVersionLabel)
		_, err = k8sClient.AppsV1().ControllerRevisions(vm.Namespace).Create(context.Background(), cr, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(informer.GetStore().Add(cr)).To(Succeed())
		vm.Status.InstancetypeRef = &virtv1.InstancetypeStatusRef{ControllerRevisionRef: &virtv1.ControllerRevisionRef{Name: cr.Name}}
		vm, err = vmClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		u := upgrade.New(informer.GetStore(), virtClient)
		return vm, vmClient, k8sClient, func() error { return u.Upgrade(vm.DeepCopy()) }
	}

	listCRs := func(k8sClient *k8sfake.Clientset) []appsv1.ControllerRevision {
		GinkgoHelper()
		crs, err := k8sClient.AppsV1().ControllerRevisions(k8sv1.NamespaceDefault).List(context.Background(), metav1.ListOptions{})
		Expect(err).ToNot(HaveOccurred())
		return crs.Items
	}

	getStatusRef := func(vmClient *fakeclientset.Clientset, name string) *virtv1.InstancetypeStatusRef {
		GinkgoHelper()
		vm, err := vmClient.KubevirtV1().VirtualMachines(k8sv1.NamespaceDefault).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		return vm.Status.InstancetypeRef
	}

	It("should upgrade an unlabeled revision that has the default name", func() {
		vm, vmClient, k8sClient, run := setup("")
		Expect(run()).To(Succeed())

		crs := listCRs(k8sClient)
		Expect(crs).To(HaveLen(1))
		Expect(crs[0].Name).To(Equal(vm.Status.InstancetypeRef.ControllerRevisionRef.Name))
		Expect(crs[0].Labels).To(HaveKeyWithValue(
			instancetypeapi.ControllerRevisionObjectVersionLabel, instancetypeapi.LatestVersion,
		))
		Expect(getStatusRef(vmClient, vm.Name)).To(Equal(vm.Status.InstancetypeRef))
	})

	It("should succeed on retry after a failed status patch", func() {
		const legacyName = "legacy-name"
		vm, vmClient, k8sClient, run := setup(legacyName)
		failed := false
		vmClient.PrependReactor("patch", "virtualmachines", func(testing.Action) (bool, runtime.Object, error) {
			if failed {
				return false, nil, nil
			}
			failed = true
			return true, nil, errors.New("conflict")
		})
		Expect(run()).ToNot(Succeed())
		Expect(getStatusRef(vmClient, vm.Name).ControllerRevisionRef.Name).To(Equal(legacyName))

		var leftover appsv1.ControllerRevision
		Expect(listCRs(k8sClient)).To(ConsistOf(
			HaveField("Name", legacyName),
			HaveField("Name", Not(Equal(legacyName))),
		))
		for _, cr := range listCRs(k8sClient) {
			if cr.Name != legacyName {
				leftover = cr
			}
		}

		Expect(run()).To(Succeed())
		Expect(listCRs(k8sClient)).To(ConsistOf(leftover), "the leftover CR should be reused and the legacy CR deleted")
		Expect(getStatusRef(vmClient, vm.Name).ControllerRevisionRef.Name).To(Equal(leftover.Name))
	})
})
