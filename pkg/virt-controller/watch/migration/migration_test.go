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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	gomegaTypes "github.com/onsi/gomega/types"
	"go.uber.org/mock/gomock"

	k8sv1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	backupv1 "kubevirt.io/api/backup/v1beta1"
	v1 "kubevirt.io/api/core/v1"
	migrationsv1 "kubevirt.io/api/migrations/v1alpha1"
	"kubevirt.io/client-go/api"
	"kubevirt.io/client-go/kubecli"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"
	fakenetworkclient "kubevirt.io/client-go/networkattachmentdefinitionclient/fake"
	kvtesting "kubevirt.io/client-go/testing"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	virtcontroller "kubevirt.io/kubevirt/pkg/controller"
	controllertesting "kubevirt.io/kubevirt/pkg/controller/testing"
	"kubevirt.io/kubevirt/pkg/dra"
	backendstorage "kubevirt.io/kubevirt/pkg/storage/backend-storage"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/util"
	migrationsutil "kubevirt.io/kubevirt/pkg/util/migrations"
	"kubevirt.io/kubevirt/pkg/virt-controller/services"
	operatorutil "kubevirt.io/kubevirt/pkg/virt-operator/util"
)

var _ = Describe("Migration watcher", func() {

	var (
		controller    *Controller
		recorder      *record.FakeRecorder
		virtClientset *kubevirtfake.Clientset
		kubeClient    *fake.Clientset
		networkClient *fakenetworkclient.Clientset
		namespace     k8sv1.Namespace
	)
	const qemuGid int64 = 107

	expectMigrationFinalizerRemoved := func(namespace, name string) {
		updatedVMIM, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMIM.Finalizers).To(BeEmpty())
	}

	expectPodCreation := func(namespace string, uid types.UID, migrationUid types.UID, expectedAntiAffinityCount int, expectedAffinityCount int, expectedNodeAffinityCount int) {
		pods, err := kubeClient.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{
			LabelSelector: fmt.Sprintf("%s=%s,%s=%s", v1.MigrationJobLabel, string(migrationUid), v1.CreatedByLabel, string(uid)),
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(pods.Items).To(HaveLen(1))
		if expectedAntiAffinityCount > 0 || expectedAffinityCount > 0 || expectedNodeAffinityCount > 0 {
			Expect(pods.Items[0].Spec.Affinity).ToNot(BeNil())
			if expectedAntiAffinityCount > 0 {
				Expect(pods.Items[0].Spec.Affinity.PodAntiAffinity).ToNot(BeNil())
				Expect(pods.Items[0].Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution).To(HaveLen(expectedAntiAffinityCount))
			}
			if expectedAffinityCount > 0 {
				Expect(pods.Items[0].Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution).To(HaveLen(expectedAffinityCount))
			}
			if expectedNodeAffinityCount > 0 {
				Expect(pods.Items[0].Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms).To(HaveLen(expectedNodeAffinityCount))
			}
		}
	}

	expectReceiverPodCreation := func(namespace string, uid types.UID, migrationUid types.UID) {
		expectPodCreation(namespace, uid, migrationUid, 0, 0, 0)
	}

	expectPodDoesNotExist := func(namespace, uid, migrationUid string) {
		pods, err := kubeClient.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{
			LabelSelector: fmt.Sprintf("%s=%s,%s=%s", v1.MigrationJobLabel, migrationUid, v1.CreatedByLabel, uid),
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
	}

	expectAttachmentPodCreation := func(namespace, migrationUid string) {
		pods, err := kubeClient.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{
			LabelSelector: fmt.Sprintf("%s=%s,%s=%s", v1.MigrationJobLabel, migrationUid, v1.AppLabel, "hotplug-disk"),
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(pods.Items).To(HaveLen(1))
		Expect(pods.Items[0].Labels[v1.MigrationJobLabel]).To(Equal(migrationUid))
		Expect(pods.Items[0].Spec.Affinity).ToNot(BeNil())
		Expect(pods.Items[0].Spec.Affinity.NodeAffinity).ToNot(BeNil())
		Expect(pods.Items[0].Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms).To(HaveLen(1))
	}

	expectPodAnnotationTimestamp := func(namespace, name, expectedTimestamp string) {
		updatedPod, err := kubeClient.CoreV1().Pods(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedPod).ToNot(BeNil())
		Expect(updatedPod.Annotations).To(HaveKeyWithValue(v1.MigrationTargetReadyTimestamp, expectedTimestamp))
	}

	expectMigrationSchedulingState := func(namespace, name string) {
		updatedVMIM, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMIM.Status.Phase).To(BeEquivalentTo(v1.MigrationScheduling))
	}

	expectMigrationPreparingTargetState := func(namespace, name string) {
		updatedVMIM, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMIM.Status.Phase).To(BeEquivalentTo(v1.MigrationPreparingTarget))
	}

	expectMigrationTargetReadyState := func(namespace, name string) {
		updatedVMIM, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMIM.Status.Phase).To(BeEquivalentTo(v1.MigrationTargetReady))
	}

	expectMigrationRunningState := func(namespace, name string) {
		updatedVMIM, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMIM.Status.Phase).To(BeEquivalentTo(v1.MigrationRunning))
	}

	expectMigrationCompletedState := func(namespace, name string) {
		updatedVMIM, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMIM.Status.Phase).To(BeEquivalentTo(v1.MigrationSucceeded))
	}

	expectMigrationPendingState := func(namespace, name string) {
		updatedVMIM, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMIM.Status.Phase).To(BeEquivalentTo(v1.MigrationPending))
	}

	expectMigrationFailedState := func(namespace, name string) {
		updatedVMIM, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMIM.Status.Phase).To(BeEquivalentTo(v1.MigrationFailed))
	}

	expectMigrationStateUpdated := func(namespace, name string, expectedState *v1.VirtualMachineInstanceMigrationState) {
		updatedVMIM, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMIM.Status.MigrationState).To(Equal(expectedState))
	}

	expectVirtualMachineInstanceMigrationState := func(namespace, name string, matchers ...gomegaTypes.GomegaMatcher) {
		updatedVMI, err := virtClientset.KubevirtV1().VirtualMachineInstances(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMI.Status.MigrationState).To(SatisfyAll(matchers...))
	}

	expectVirtualMachineInstanceLabels := func(namespace, name string, matchers ...gomegaTypes.GomegaMatcher) {
		updatedVMI, err := virtClientset.KubevirtV1().VirtualMachineInstances(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMI.Labels).To(SatisfyAll(matchers...))
	}

	expectVirtualMachineInstanceMigrationConfiguration := func(namespace, name string, expectedConfiguration *v1.VMIMConfigurationOptions) {
		updatedVMI, err := virtClientset.KubevirtV1().VirtualMachineInstances(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMI.Status.MigrationState).ToNot(BeNil())
		Expect(updatedVMI.Status.MigrationState.VMIMConfigurationOptions).ToNot(BeNil())
		Expect(*updatedVMI.Status.MigrationState.VMIMConfigurationOptions).To(BeComparableTo(*expectedConfiguration))
	}

	expectMigrationCondition := func(namespace, name string, conditionType v1.VirtualMachineInstanceMigrationConditionType) {
		updatedVMIM, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMIM.Status.Conditions).To(ContainElement(
			MatchFields(IgnoreExtras, Fields{"Type": BeEquivalentTo(conditionType), "Status": Equal(k8sv1.ConditionTrue)}),
		))
	}

	setConfig := func(kvConfig *v1.KubeVirtConfiguration) {
		config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(kvConfig)
		controller.clusterConfig = config
	}

	BeforeEach(func() {
		virtClient := kubecli.NewMockKubevirtClient(gomock.NewController(GinkgoT()))
		virtClientset = kubevirtfake.NewSimpleClientset()

		vmInformer, _ := testutils.NewFakeInformerFor(&v1.VirtualMachine{})
		vmiInformer, _ := testutils.NewFakeInformerFor(&v1.VirtualMachineInstance{})
		migrationInformer, _ := testutils.NewFakeInformerWithIndexersFor(&v1.VirtualMachineInstanceMigration{}, virtcontroller.GetVirtualMachineInstanceMigrationInformerIndexers())
		podInformer, _ := testutils.NewFakeInformerFor(&k8sv1.Pod{})
		resourceQuotaInformer, _ := testutils.NewFakeInformerFor(&k8sv1.ResourceQuota{})
		namespaceInformer, _ := testutils.NewFakeInformerFor(&k8sv1.Namespace{})
		migrationPolicyInformer, _ := testutils.NewFakeInformerFor(&migrationsv1.MigrationPolicy{})
		recorder = record.NewFakeRecorder(100)
		recorder.IncludeObject = true
		nodeInformer, _ := testutils.NewFakeInformerFor(&k8sv1.Node{})

		pvcInformer, _ := testutils.NewFakeInformerFor(&k8sv1.PersistentVolumeClaim{})
		storageClassInformer, _ := testutils.NewFakeInformerFor(&storagev1.StorageClass{})
		storageProfileInformer, _ := testutils.NewFakeInformerFor(&cdiv1.StorageProfile{})
		kubevirtInformer, _ := testutils.NewFakeInformerFor(&v1.KubeVirt{})
		config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
		controller, _ = NewController(
			services.NewTemplateService("a", 240, "b", "c", "d", "e", "f", pvcInformer.GetStore(), virtClient, config, qemuGid, "g", resourceQuotaInformer.GetStore(), namespaceInformer.GetStore()),
			vmInformer,
			vmiInformer,
			podInformer,
			migrationInformer,
			nodeInformer,
			pvcInformer,
			storageClassInformer,
			storageProfileInformer,
			migrationPolicyInformer,
			resourceQuotaInformer,
			kubevirtInformer,
			recorder,
			virtClient,
			config,
			stubNetworkAnnotationsGenerator{},
		)

		namespace = k8sv1.Namespace{
			Kind: "Namespace",
			Name: metav1.NamespaceDefault,
		}

		// Set up mock client
		kubeClient = fake.NewSimpleClientset(&namespace)
		virtClient.EXPECT().VirtualMachineInstanceMigration(k8sv1.NamespaceDefault).Return(virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(k8sv1.NamespaceDefault)).AnyTimes()
		virtClient.EXPECT().VirtualMachineInstance(k8sv1.NamespaceDefault).Return(virtClientset.KubevirtV1().VirtualMachineInstances(k8sv1.NamespaceDefault)).AnyTimes()
		virtClient.EXPECT().CoreV1().Return(kubeClient.CoreV1()).AnyTimes()
		virtClient.EXPECT().PolicyV1().Return(kubeClient.PolicyV1()).AnyTimes()
		networkClient = fakenetworkclient.NewSimpleClientset()
		virtClient.EXPECT().NetworkClient().Return(networkClient).AnyTimes()
		virtClient.EXPECT().MigrationPolicy().Return(virtClientset.MigrationsV1alpha1().MigrationPolicies()).AnyTimes()
	})

	AfterEach(func() {
		// Ensure that we add checks for expected events to every test
		Expect(recorder.Events).To(BeEmpty())
	})

	addPod := func(pod *k8sv1.Pod) {
		ExpectWithOffset(1, controller.podIndexer.Add(pod)).To(Succeed())
		_, err := kubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
	}

	addVirtualMachineInstance := func(vmi *v1.VirtualMachineInstance) {
		// Annotations and Labels are defined as `omitempty`
		// This means that, if empty, they will be stored as nil in the fakeclient (as real clusters do).
		// Since we are storing the passed vmi resource in the vmiSource Store we need to clean
		// the annotations and the labels in case they are empty to reflect the reality.
		// Otherwise, we are going to create an inconsistency (unreal case) between the Store and
		// the resource in the fakeclient.
		// The latter could lead to failures composing the patch operations.
		if len(vmi.Annotations) == 0 {
			vmi.Annotations = nil
		}
		if len(vmi.Labels) == 0 {
			vmi.Labels = nil
		}
		Expect(controller.vmiStore.Add(vmi)).To(Succeed())
		_, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
	}

	addMigration := func(migration *v1.VirtualMachineInstanceMigration) {
		Expect(controller.migrationIndexer.Add(migration)).To(Succeed())
		key, err := virtcontroller.KeyFunc(migration)
		Expect(err).ToNot(HaveOccurred())
		controller.Queue.Add(key)
		_, err = virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(migration.Namespace).Create(context.Background(), migration, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
	}

	addNode := func(node *k8sv1.Node) {
		Expect(controller.nodeStore.Add(node)).To(Succeed())
		_, err := kubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
	}

	addMigrationPolicies := func(policies ...migrationsv1.MigrationPolicy) {
		for _, policy := range policies {
			Expect(controller.migrationPolicyStore.Add(&policy)).To(Succeed())
			_, err := virtClientset.MigrationsV1alpha1().MigrationPolicies().Create(context.Background(), &policy, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
		}
	}

	getMigrationConfig := func(customConfigs ...*v1.MigrationConfiguration) *v1.VMIMConfigurationOptions {
		Expect(customConfigs).To(Or(BeEmpty(), HaveLen(1)))

		var migrationConfiguration *v1.MigrationConfiguration

		if len(customConfigs) > 0 && customConfigs[0] != nil {
			migrationConfiguration = customConfigs[0]
		} else {
			migrationConfiguration = controller.clusterConfig.GetMigrationConfiguration()
			Expect(migrationConfiguration).ToNot(BeNil())
		}

		return migrationsutil.ToVMIMConfigurationOptions(migrationConfiguration)
	}

	sanityExecute := func() {
		controllertesting.SanityExecute(controller, []cache.Store{
			controller.vmStore, controller.vmiStore, controller.podIndexer, controller.migrationIndexer, controller.nodeStore,
			controller.pvcStore, controller.migrationPolicyStore, controller.resourceQuotaIndexer,
			controller.storageClassStore, controller.storageProfileStore, controller.kubevirtStore,
		}, Default)
	}

	Context("api version annotations", func() {
		type mergePatchMeta struct {
			Metadata struct {
				Annotations     map[string]string `json:"annotations"`
				Labels          map[string]string `json:"labels"`
				ResourceVersion *string           `json:"resourceVersion"`
			} `json:"metadata"`
		}

		var sentPatches [][]byte

		BeforeEach(func() {
			sentPatches = nil
			virtClientset.Fake.PrependReactor("patch", "virtualmachineinstancemigrations", func(action testing.Action) (bool, k8sruntime.Object, error) {
				sentPatches = append(sentPatches, action.(testing.PatchAction).GetPatch())
				return false, nil, nil
			})
		})

		decodePatch := func(payload []byte) mergePatchMeta {
			var patch mergePatchMeta
			ExpectWithOffset(1, json.Unmarshal(payload, &patch)).To(Succeed())
			return patch
		}

		It("should add the annotations and missing selector label, keeping a resourceVersion precondition", func() {
			migration := newMigration("testmigration", "testvmi", v1.MigrationPending)
			delete(migration.Annotations, v1.ControllerAPILatestVersionObservedAnnotation)
			delete(migration.Annotations, v1.ControllerAPIStorageVersionObservedAnnotation)
			migration.ResourceVersion = "42"
			addMigration(migration)

			sanityExecute()

			Expect(sentPatches).To(HaveLen(1))
			patch := decodePatch(sentPatches[0])
			Expect(patch.Metadata.Annotations).To(HaveKeyWithValue(v1.ControllerAPILatestVersionObservedAnnotation, v1.ApiLatestVersion))
			Expect(patch.Metadata.Labels).To(HaveKeyWithValue(v1.MigrationSelectorLabel, "testvmi"))
			Expect(patch.Metadata.ResourceVersion).To(HaveValue(Equal("42")))

			updated, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(migration.Namespace).Get(context.Background(), migration.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.Annotations).To(HaveKeyWithValue(v1.ControllerAPILatestVersionObservedAnnotation, v1.ApiLatestVersion))
			Expect(updated.Annotations).To(HaveKeyWithValue(v1.ControllerAPIStorageVersionObservedAnnotation, v1.ApiStorageVersion))
			Expect(updated.Labels).To(HaveKeyWithValue(v1.MigrationSelectorLabel, "testvmi"))
		})

		It("should preserve unrelated labels when adding the selector label", func() {
			migration := newMigration("testmigration", "testvmi", v1.MigrationPending)
			delete(migration.Annotations, v1.ControllerAPILatestVersionObservedAnnotation)
			delete(migration.Annotations, v1.ControllerAPIStorageVersionObservedAnnotation)
			migration.Labels = map[string]string{"unrelated": "label"}
			addMigration(migration)

			sanityExecute()

			updated, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(migration.Namespace).Get(context.Background(), migration.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.Labels).To(HaveKeyWithValue("unrelated", "label"))
			Expect(updated.Labels).To(HaveKeyWithValue(v1.MigrationSelectorLabel, "testvmi"))
			Expect(updated.Annotations).To(HaveKeyWithValue(v1.ControllerAPILatestVersionObservedAnnotation, v1.ApiLatestVersion))
		})

		It("should patch only the annotations, without precondition, when the selector label exists", func() {
			migration := newMigration("testmigration", "testvmi", v1.MigrationPending)
			delete(migration.Annotations, v1.ControllerAPILatestVersionObservedAnnotation)
			delete(migration.Annotations, v1.ControllerAPIStorageVersionObservedAnnotation)
			migration.Labels = map[string]string{v1.MigrationSelectorLabel: "custom-value"}
			addMigration(migration)

			sanityExecute()

			Expect(sentPatches).To(HaveLen(1))
			patch := decodePatch(sentPatches[0])
			Expect(patch.Metadata.Labels).To(BeNil())
			Expect(patch.Metadata.ResourceVersion).To(BeNil())

			updated, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(migration.Namespace).Get(context.Background(), migration.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.Annotations).To(HaveKeyWithValue(v1.ControllerAPILatestVersionObservedAnnotation, v1.ApiLatestVersion))
			Expect(updated.Labels).To(HaveKeyWithValue(v1.MigrationSelectorLabel, "custom-value"))
		})

		It("should not clobber a selector label the informer has not observed yet", func() {
			// The informer copy is stale: it lacks the selector label, while the
			// live object already carries a custom value. The patch must ship a
			// resourceVersion precondition so the server rejects it, protecting
			// the live label until a retry sees fresher state.
			stale := newMigration("testmigration", "testvmi", v1.MigrationPending)
			delete(stale.Annotations, v1.ControllerAPILatestVersionObservedAnnotation)
			delete(stale.Annotations, v1.ControllerAPIStorageVersionObservedAnnotation)
			stale.ResourceVersion = "41"

			live := stale.DeepCopy()
			live.Labels = map[string]string{v1.MigrationSelectorLabel: "custom-value"}
			live.ResourceVersion = "42"

			key, err := virtcontroller.KeyFunc(stale)
			Expect(err).ToNot(HaveOccurred())
			Expect(controller.migrationIndexer.Add(stale)).To(Succeed())
			controller.Queue.Add(key)
			_, err = virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(live.Namespace).Create(context.Background(), live, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			virtClientset.Fake.PrependReactor("patch", "virtualmachineinstancemigrations", func(action testing.Action) (bool, k8sruntime.Object, error) {
				sentPatches = append(sentPatches, action.(testing.PatchAction).GetPatch())
				return true, nil, k8serrors.NewConflict(
					schema.GroupResource{Group: "kubevirt.io", Resource: "virtualmachineinstancemigrations"},
					stale.Name, errors.New("the object has been modified"))
			})

			sanityExecute()

			Expect(sentPatches).To(HaveLen(1))
			patch := decodePatch(sentPatches[0])
			Expect(patch.Metadata.Labels).To(HaveKeyWithValue(v1.MigrationSelectorLabel, "testvmi"))
			Expect(patch.Metadata.ResourceVersion).To(HaveValue(Equal("41")))

			updated, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(live.Namespace).Get(context.Background(), live.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.Labels).To(HaveKeyWithValue(v1.MigrationSelectorLabel, "custom-value"))
			Expect(updated.Annotations).ToNot(HaveKey(v1.ControllerAPILatestVersionObservedAnnotation))
		})
	})

	Context("Migration with hotplug volumes", func() {
		var (
			vmi           *v1.VirtualMachineInstance
			migration     *v1.VirtualMachineInstanceMigration
			sourcePod     *k8sv1.Pod
			targetPod     *k8sv1.Pod
			attachmentPod *k8sv1.Pod
		)

		BeforeEach(func() {
			vmi = newVirtualMachineWithHotplugVolume("testvmi", v1.Running)
			migration = newMigration("testmigration", vmi.Name, v1.MigrationPending)
			sourcePod = newSourcePodForVirtualMachine(vmi)
			targetPod = newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			attachmentPod = newAttachmentPodForVirtualMachine(targetPod, migration, k8sv1.PodRunning)
		})

		It("should create target attachment pod", func() {
			addMigration(migration)
			vmi.Status.SelinuxContext = "system_u:system_r:container_file_t:s0:c1,c2"
			addVirtualMachineInstance(vmi)
			addPod(sourcePod)
			addPod(targetPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectAttachmentPodCreation(migration.Namespace, string(migration.UID))
		})

		It("should set migration state to scheduling if attachment pod exists", func() {
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(sourcePod)
			addPod(targetPod)
			addPod(attachmentPod)

			sanityExecute()

			expectMigrationSchedulingState(migration.Namespace, migration.Name)
		})

		It("should hand pod over to target virt-handler if attachment pod is ready and running", func() {
			addNodeNameToVMI(vmi, "node02")
			migration.Status.Phase = v1.MigrationScheduled
			targetPod.Spec.NodeName = "node01"
			targetPod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{
				Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}},
			}}

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(sourcePod)
			addPod(targetPod)
			addPod(attachmentPod)

			sanityExecute()

			expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
				"TargetNode":             Equal("node01"),
				"TargetPod":              Equal(targetPod.Name),
				"TargetAttachmentPodUID": Equal(attachmentPod.UID),
				"SourceNode":             Equal("node02"),
				"MigrationUID":           Equal(types.UID("testmigration")),
			})))
			expectVirtualMachineInstanceMigrationConfiguration(vmi.Namespace, vmi.Name, getMigrationConfig())
			expectVirtualMachineInstanceLabels(vmi.Namespace, vmi.Name, HaveKeyWithValue(v1.MigrationTargetNodeNameLabel, "node01"))
			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulHandOverPodReason)
		})

		It("should fail the migration if the attachment pod goes to final state", func() {
			attachmentPod.Status.Phase = k8sv1.PodFailed

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(sourcePod)
			addPod(targetPod)
			addPod(attachmentPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			expectMigrationFailedState(migration.Namespace, migration.Name)
		})
	})

	Context("Migration with hotplug", func() {
		var (
			vmi       *v1.VirtualMachineInstance
			migration *v1.VirtualMachineInstanceMigration
			sourcePod *k8sv1.Pod
			targetPod *k8sv1.Pod
		)

		BeforeEach(func() {
			vmi = newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration = newMigration("testmigration", vmi.Name, v1.MigrationScheduled)
			sourcePod = newSourcePodForVirtualMachine(vmi)
			targetPod = newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"
		})

		Context("CPU", func() {
			It("should annotate VMI with dedicated CPU limits", func() {
				vmi.Spec.Domain = v1.DomainSpec{
					CPU: &v1.CPU{
						DedicatedCPUPlacement: true,
						Cores:                 2,
						Sockets:               1,
						Threads:               1,
					},
				}
				vmi.Status.Conditions = append(vmi.Status.Conditions,
					v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceVCPUChange,
						Status: k8sv1.ConditionTrue,
					})

				targetPod.Spec.Containers = append(targetPod.Spec.Containers, k8sv1.Container{
					Name: "compute",
					Resources: k8sv1.ResourceRequirements{
						Requests: k8sv1.ResourceList{
							k8sv1.ResourceCPU: resource.MustParse("4"),
						},
						Limits: k8sv1.ResourceList{
							k8sv1.ResourceCPU: resource.MustParse("4"),
						},
					},
				})
				targetPod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{
					Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}},
				}}

				addMigration(migration)
				addVirtualMachineInstance(vmi)
				addPod(sourcePod)
				addPod(targetPod)

				sanityExecute()

				testutils.ExpectEvent(recorder, virtcontroller.SuccessfulHandOverPodReason)
				expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
					"TargetNode":   Equal("node01"),
					"TargetPod":    Equal(targetPod.Name),
					"SourceNode":   Equal("node02"),
					"MigrationUID": Equal(types.UID("testmigration")),
				})))
				expectVirtualMachineInstanceMigrationConfiguration(vmi.Namespace, vmi.Name, getMigrationConfig())
				expectVirtualMachineInstanceLabels(vmi.Namespace, vmi.Name, HaveKeyWithValue(v1.MigrationTargetNodeNameLabel, "node01"), HaveKeyWithValue(v1.VirtualMachinePodCPULimitsLabel, "4"))
			})
		})

		Context("Memory", func() {
			DescribeTable("should label VMI with target pod memory requests", func(hugepages *v1.Hugepages, expectedRequests string) {
				guestMemory := resource.MustParse("1Gi")
				vmi.Spec.Domain = v1.DomainSpec{
					Memory: &v1.Memory{
						Guest:     &guestMemory,
						Hugepages: hugepages,
					},
				}

				vmi.Status.Conditions = append(vmi.Status.Conditions,
					v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceMemoryChange,
						Status: k8sv1.ConditionTrue,
					})

				targetPod.Spec.Containers = append(targetPod.Spec.Containers, k8sv1.Container{
					Name: "compute",
					Resources: k8sv1.ResourceRequirements{
						Requests: k8sv1.ResourceList{
							k8sv1.ResourceMemory: resource.MustParse("150Mi"),
						},
					},
				})
				targetPod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{
					Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}},
				}}

				if hugepages != nil {
					resourceName := k8sv1.ResourceName(k8sv1.ResourceHugePagesPrefix + hugepages.PageSize)
					targetPod.Spec.Containers[0].Resources.Requests[resourceName] = guestMemory
				}

				addMigration(migration)
				addVirtualMachineInstance(vmi)
				addPod(sourcePod)
				addPod(targetPod)

				sanityExecute()

				testutils.ExpectEvent(recorder, virtcontroller.SuccessfulHandOverPodReason)
				expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
					"TargetNode":   Equal("node01"),
					"TargetPod":    Equal(targetPod.Name),
					"SourceNode":   Equal("node02"),
					"MigrationUID": Equal(types.UID("testmigration")),
				})))
				expectVirtualMachineInstanceMigrationConfiguration(vmi.Namespace, vmi.Name, getMigrationConfig())
				expectVirtualMachineInstanceLabels(vmi.Namespace, vmi.Name,
					HaveKeyWithValue(v1.MigrationTargetNodeNameLabel, "node01"),
					HaveKeyWithValue(v1.VirtualMachinePodMemoryRequestsLabel, expectedRequests),
				)
			},
				Entry("when using a common VM", nil, "150Mi"),
				Entry("when using 2Mi Hugepages", &v1.Hugepages{PageSize: "2Mi"}, "1174Mi"),
				Entry("when using 1Gi Hugepages", &v1.Hugepages{PageSize: "1Gi"}, "1174Mi"),
			)

			It("should mark migration as succeeded if memory hotplug failed", func() {
				vmi.Status.Conditions = append(vmi.Status.Conditions,
					v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceMemoryChange,
						Status: k8sv1.ConditionFalse,
					},
				)

				addNodeNameToVMI(vmi, "node02")
				runningMigration := newMigration("testmigration", vmi.Name, v1.MigrationRunning)
				runningTargetPod := newTargetPodForVirtualMachine(vmi, runningMigration, k8sv1.PodRunning)
				runningTargetPod.Spec.NodeName = "node01"

				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
					MigrationUID:      runningMigration.UID,
					TargetNode:        "node01",
					SourceNode:        "node02",
					TargetNodeAddress: "10.10.10.10:1234",
					StartTimestamp:    new(metav1.Now()),
					EndTimestamp:      new(metav1.Now()),
					Failed:            false,
					Completed:         true,
				}
				addMigration(runningMigration)
				addVirtualMachineInstance(vmi)
				addPod(newSourcePodForVirtualMachine(vmi))
				addPod(runningTargetPod)

				sanityExecute()

				testutils.ExpectEvent(recorder, virtcontroller.SuccessfulMigrationReason)
				expectMigrationCompletedState(migration.Namespace, migration.Name)
			})
		})
	})

	Context("Migration object in pending state", func() {
		const defaultMaxOutboundMigrationsPerNode = 2

		It("should patch VMI with nonroot user", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			delete(vmi.Annotations, v1.DeprecatedNonRootVMIAnnotation)
			vmi.Status.RuntimeUser = 0
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			addNode(newNode(vmi.Status.NodeName))
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			testutils.ExpectEvents(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectPodCreation(vmi.Namespace, vmi.UID, migration.UID, 1, 0, 0)
			updatedVMI, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVMI.Status.RuntimeUser).To(Equal(uint64(107)))
			Expect(updatedVMI.Annotations).To(HaveKeyWithValue(v1.DeprecatedNonRootVMIAnnotation, "true"))
		})

		It("should create target pod", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			addNode(newNode(vmi.Status.NodeName))
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			testutils.ExpectEvents(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectPodCreation(vmi.Namespace, vmi.UID, migration.UID, 1, 0, 0)
		})

		It("should fail the migration instead of retrying when the source pod holds the CPU DRA claim", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			sourcePod := newSourcePodForVirtualMachine(vmi)
			sourcePod.Spec.ResourceClaims = []k8sv1.PodResourceClaim{{
				Name:              dra.CPUClaimRefName,
				ResourceClaimName: new(dra.CPUResourceClaimName(vmi.Name)),
			}}

			addNode(newNode(vmi.Status.NodeName))
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(sourcePod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			expectMigrationFailedState(migration.Namespace, migration.Name)
			expectPodDoesNotExist(vmi.Namespace, string(vmi.UID), string(migration.UID))
		})

		It("should not create target pod if multiple pods exist in a non finalized state for VMI", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			pod1 := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)
			pod1.Labels[v1.MigrationJobLabel] = "some other job"
			pod2 := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			pod2.Labels[v1.MigrationJobLabel] = "some other job"
			addPod(pod1)
			addPod(pod2)
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			pods, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(pods.Items).To(HaveLen(3))
		})

		It("should create another target pods if only 4 migrations are in progress", func() {
			// It should create a pod for this one
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			addNode(newNode(vmi.Status.NodeName))
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			// Ensure that 4 migrations are there which are in non-final state
			for i := range 4 {
				newVMI := newVirtualMachine(fmt.Sprintf("testvmi%v", i), v1.Running)
				addNodeNameToVMI(newVMI, fmt.Sprintf("node%v", i))
				migration := newMigration(fmt.Sprintf("testmigration%v", i), newVMI.Name, v1.MigrationScheduling)

				addMigration(migration)
				addVirtualMachineInstance(newVMI)
			}

			// Add two pending migrations without a target pod to see that tye get ignored
			for i := range 2 {
				newVMI := newVirtualMachine(fmt.Sprintf("xtestvmi%v", i), v1.Running)
				migration := newMigration(fmt.Sprintf("xtestmigration%v", i), newVMI.Name, v1.MigrationPending)
				addNodeNameToVMI(newVMI, fmt.Sprintf("node%v", i))

				addMigration(migration)
				addVirtualMachineInstance(newVMI)
			}

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectPodCreation(vmi.Namespace, vmi.UID, migration.UID, 1, 0, 0)
			for i := range 2 {
				expectPodDoesNotExist(vmi.Namespace, fmt.Sprintf("xtestvmi%v", i), fmt.Sprintf("xtestmigration%v", i))
			}
		})

		It("should not overload the cluster and only run 5 migrations in parallel", func() {
			// It should create a pod for this one if we would not limit migrations
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			// Ensure that 5 migrations are there which are in non-final state
			for i := range 5 {
				vmi := newVirtualMachine(fmt.Sprintf("testvmi%v", i), v1.Running)
				migration := newMigration(fmt.Sprintf("testmigration%v", i), vmi.Name, v1.MigrationScheduling)
				addNodeNameToVMI(vmi, fmt.Sprintf("node%v", i))

				addMigration(migration)
				addVirtualMachineInstance(vmi)
			}

			sanityExecute()

			expectPodDoesNotExist(vmi.Namespace, "testvmi", "testmigration")
		})

		It("should not overload the cluster and detect pending migrations as running if they have a target pod", func() {
			// It should create a pod for this one if we would not limit migrations
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			// Ensure that 3 migrations are there which are running
			for i := range 3 {
				vmi := newVirtualMachine(fmt.Sprintf("testvmi%v", i), v1.Running)
				migration := newMigration(fmt.Sprintf("testmigration%v", i), vmi.Name, v1.MigrationScheduling)
				addNodeNameToVMI(vmi, fmt.Sprintf("node%v", i))

				addMigration(migration)
				addVirtualMachineInstance(vmi)
			}

			// Ensure that 2 migrations are pending but have a target pod
			for i := range 2 {
				vmi := newVirtualMachine(fmt.Sprintf("xtestvmi%v", i), v1.Running)
				migration := newMigration(fmt.Sprintf("xtestmigration%v", i), vmi.Name, v1.MigrationPending)
				pod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)
				addNodeNameToVMI(vmi, fmt.Sprintf("node%v", i))

				addMigration(migration)
				addVirtualMachineInstance(vmi)
				addPod(pod)
			}

			sanityExecute()

			expectPodDoesNotExist(vmi.Namespace, "testvmi", "testmigration")
		})

		It("should create another target pods if there is only one outbound migration on the node", func() {
			// It should create a pod for this one
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			addNode(newNode(vmi.Status.NodeName))
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			// Ensure that 4 migrations are there which are in non-final state
			for i := range 1 {
				vmi := newVirtualMachine(fmt.Sprintf("testvmi%v", i), v1.Running)
				migration := newMigration(fmt.Sprintf("testmigration%v", i), vmi.Name, v1.MigrationScheduling)

				addMigration(migration)
				addVirtualMachineInstance(vmi)
			}

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectPodCreation(vmi.Namespace, vmi.UID, migration.UID, 1, 0, 0)
		})

		DescribeTable("should properly count decentralized live migrations when creating the target pod", func(phase v1.VirtualMachineInstanceMigrationPhase, otherMigrations int, sameNode, expectedRunning bool) {
			vmi := newReceiverVirtualMachine("testvmi", v1.Pending, "testmigration")
			migration := newDecentralizedReceiverMigration("testmigration", vmi.Name, phase)
			addNodeNameToVMI(vmi, "node")

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			for i := range otherMigrations {
				vmi := newReceiverVirtualMachine(fmt.Sprintf("testvmi%v", i), v1.WaitingForSync, fmt.Sprintf("testmigration%v", i))
				migration := newDecentralizedReceiverMigration(fmt.Sprintf("testmigration%v", i), vmi.Name, v1.MigrationRunning)
				if sameNode {
					addNodeNameToVMI(vmi, "node")
				} else {
					addNodeNameToVMI(vmi, fmt.Sprintf("node%v", i))
				}
				addMigration(migration)
				addVirtualMachineInstance(vmi)
			}
			sanityExecute()
			if expectedRunning {
				testutils.ExpectEvent(recorder, virtcontroller.SuccessfulCreatePodReason)
				expectReceiverPodCreation(vmi.Namespace, vmi.UID, migration.UID)
			} else {
				expectPodDoesNotExist(vmi.Namespace, "testvmi", "testmigration")
			}
		},
			Entry("per node limit, with a Pending decentralized migration, two others running", v1.MigrationPending, defaultMaxOutboundMigrationsPerNode, true, false),
			Entry("per node limit, with a Pending decentralized migration, one other running", v1.MigrationPending, 1, true, true),
			Entry("cluster limit, with a Pending decentralized migration, two others running", v1.MigrationPending, defaultMaxOutboundMigrationsPerNode, false, true),
			Entry("cluster limit, with a Pending decentralized migration, one other running", v1.MigrationPending, 1, false, true),
			Entry("cluster limit, with a Pending decentralized migration, five others running", v1.MigrationPending, 5, false, false),
		)

		DescribeTable("should not overload the node and only run 2 outbound migrations in parallel",
			func(generateVMIandMigration func(int)) {
				// It should create a pod for this one if we would not limit migrations
				vmi := newVirtualMachine("testvmi", v1.Running)
				migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

				addMigration(migration)
				addVirtualMachineInstance(vmi)
				addPod(newSourcePodForVirtualMachine(vmi))

				for i := range defaultMaxOutboundMigrationsPerNode {
					generateVMIandMigration(i)
				}
				sanityExecute()

				expectPodDoesNotExist(vmi.Namespace, "testvmi", "testmigration")
			},
			Entry("with 2 active migrations scheduling",
				func(count int) {
					migratingVMI := newVirtualMachine(fmt.Sprintf("testvmi%v", count), v1.Running)
					activeMigration := newMigration(fmt.Sprintf("testmigration%v", count), migratingVMI.Name, v1.MigrationScheduling)
					addMigration(activeMigration)
					addVirtualMachineInstance(migratingVMI)
				},
			),
			Entry("with 2 active migrations running but virt-handler having ACKed the VMI on the target - bug #14979",
				func(count int) {
					migratingVMI := newVirtualMachine(fmt.Sprintf("testvmi%v", count), v1.Running)
					migratingVMI.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
						SourceNode: migratingVMI.Status.NodeName,
					}
					migratingVMI.Status.NodeName = "target"
					activeMigration := newMigration(fmt.Sprintf("testmigration%v", count), migratingVMI.Name, v1.MigrationRunning)
					addMigration(activeMigration)
					addVirtualMachineInstance(migratingVMI)
				},
			),
		)

		It("should create target pod and not override existing affinity rules", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			antiAffinityTerm := k8sv1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"somelabel": "somekey",
					},
				},
				TopologyKey: k8sv1.LabelHostname,
			}
			affinityTerm := k8sv1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"someotherlabel": "someotherkey",
					},
				},
				TopologyKey: k8sv1.LabelHostname,
			}
			antiAffinityRule := &k8sv1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []k8sv1.PodAffinityTerm{antiAffinityTerm},
			}
			affinityRule := &k8sv1.PodAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []k8sv1.PodAffinityTerm{affinityTerm},
			}

			nodeAffinityRule := &k8sv1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &k8sv1.NodeSelector{
					NodeSelectorTerms: []k8sv1.NodeSelectorTerm{
						{
							MatchExpressions: []k8sv1.NodeSelectorRequirement{
								{
									Key:      k8sv1.LabelHostname,
									Operator: k8sv1.NodeSelectorOpIn,
									Values:   []string{"somenode"},
								},
							},
						},
					},
				},
			}

			vmi.Spec.Affinity = &k8sv1.Affinity{
				NodeAffinity:    nodeAffinityRule,
				PodAntiAffinity: antiAffinityRule,
				PodAffinity:     affinityRule,
			}

			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			addNode(newNode(vmi.Status.NodeName))
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectPodCreation(vmi.Namespace, vmi.UID, migration.UID, 2, 1, 1)
		})

		It("should create target pod merging addedNodeSelector and preserving the labels in the existing NodeSelector and NodeAffinity", func() {
			const commonKey = "topology.kubernetes.io/region"

			vmi := newVirtualMachine("testvmi", v1.Running)
			vmiNodeSelector := map[string]string{
				commonKey:   "us-east-1",
				"vmiLabel1": "vmiValue1",
				"vmiLabel2": "vmiValue2",
			}
			nodeAffinityRule := &k8sv1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &k8sv1.NodeSelector{
					NodeSelectorTerms: []k8sv1.NodeSelectorTerm{
						{
							MatchExpressions: []k8sv1.NodeSelectorRequirement{
								{
									Key:      k8sv1.LabelHostname,
									Operator: k8sv1.NodeSelectorOpIn,
									Values:   []string{"somenode"},
								},
							},
						},
						{
							MatchExpressions: []k8sv1.NodeSelectorRequirement{
								{
									Key:      k8sv1.LabelHostname,
									Operator: k8sv1.NodeSelectorOpIn,
									Values:   []string{"anothernode-ORed"},
								},
							},
						},
					},
				},
			}

			vmi.Spec.NodeSelector = vmiNodeSelector
			vmi.Spec.Affinity = &k8sv1.Affinity{
				NodeAffinity: nodeAffinityRule,
			}

			addedNodeSelector := map[string]string{
				commonKey:          "us-west-1",
				"additionalLabel1": "additionalValue1",
				"additionalLabel2": "additionalValue2",
			}

			By("Enforcing we have a key collision between vmiNodeSelector and addedNodeSelector")
			Expect(addedNodeSelector).To(SatisfyAny(
				func() []OmegaMatcher {
					var keyMatchers []OmegaMatcher
					for k := range vmiNodeSelector {
						keyMatchers = append(keyMatchers, HaveKey(k))
					}
					return keyMatchers
				}()...,
			))

			migration := newMigrationWithAddedNodeSelector("testmigration", vmi.Name, v1.MigrationPending, addedNodeSelector)

			addNode(newNode(vmi.Status.NodeName))
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectPodCreation(vmi.Namespace, vmi.UID, migration.UID, 1, 0, 2)
			targetPod, err := getTargetPod(kubeClient, vmi.Namespace, vmi.UID, migration.UID)
			Expect(err).ToNot(HaveOccurred())
			Expect(targetPod).ToNot(BeNil())
			Expect(targetPod.Spec.Affinity).ToNot(BeNil())
			Expect(targetPod.Spec.Affinity.PodAntiAffinity).ToNot(BeNil())
			Expect(targetPod.Spec.Affinity.NodeAffinity).ToNot(BeNil())
			Expect(targetPod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution).ToNot(BeNil())

			By("Expecting migration target pod to contain all the NodeSelector labels defined on the VM")
			for k, v := range vmiNodeSelector {
				Expect(targetPod.Spec.NodeSelector).To(HaveKeyWithValue(k, v))
			}
			for k, v := range addedNodeSelector {
				if vmiVal, wasPresentOnVMI := vmiNodeSelector[k]; wasPresentOnVMI {
					Expect(targetPod.Spec.NodeSelector).To(HaveKeyWithValue(k, vmiVal))
				} else {
					Expect(targetPod.Spec.NodeSelector).To(HaveKeyWithValue(k, v))
				}
			}

			By("Expecting VMI nodeSelector and affinity to not be altered")
			updatedVMI, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVMI.Spec.NodeSelector).To(Equal(vmi.Spec.NodeSelector))
			Expect(updatedVMI.Spec.Affinity).To(Equal(vmi.Spec.Affinity))

		})

		It("should place migration in scheduling state if pod exists", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			expectMigrationSchedulingState(migration.Namespace, migration.Name)
		})

		DescribeTable("should handle pod stuck in unschedulable state", func(phase v1.VirtualMachineInstanceMigrationPhase, shouldTimeout bool, timeLapse int64, annotationVal string) {
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, phase)

			if annotationVal != "" {
				migration.Annotations[v1.MigrationUnschedulablePodTimeoutSecondsAnnotation] = annotationVal
			}

			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)

			targetPod.Status.Conditions = append(targetPod.Status.Conditions, k8sv1.PodCondition{
				Type:   k8sv1.PodScheduled,
				Status: k8sv1.ConditionFalse,
				Reason: k8sv1.PodReasonUnschedulable,
			})
			targetPod.CreationTimestamp = metav1.NewTime(metav1.Now().Time.Add(time.Duration(-timeLapse) * time.Second))

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			if phase != v1.MigrationScheduled {
				testutils.ExpectEvent(recorder, virtcontroller.MigrationTargetPodUnschedulable)
			}

			if shouldTimeout {
				testutils.ExpectEvent(recorder, virtcontroller.SuccessfulDeletePodReason)
				expectPodDoesNotExist(vmi.Namespace, string(vmi.UID), string(migration.UID))
			}
		},
			Entry("in pending state", v1.MigrationPending, true, defaultUnschedulablePendingTimeoutSeconds, ""),
			Entry("in scheduling state", v1.MigrationScheduling, true, defaultUnschedulablePendingTimeoutSeconds, ""),
			Entry("in scheduled state", v1.MigrationScheduled, false, defaultUnschedulablePendingTimeoutSeconds, ""),
			Entry("in pending state but timeout not hit", v1.MigrationPending, false, defaultUnschedulablePendingTimeoutSeconds-10, ""),
			Entry("in pending state with custom timeout", v1.MigrationPending, true, int64(10), "10"),
			Entry("in pending state with custom timeout not hit", v1.MigrationPending, false, int64(8), "11"),
			Entry("in scheduling state but timeout not hit", v1.MigrationScheduling, false, defaultUnschedulablePendingTimeoutSeconds-10, ""),
		)

		DescribeTable("should handle pod stuck in pending phase for extended period of time", func(phase v1.VirtualMachineInstanceMigrationPhase, shouldTimeout bool, timeLapse int64, annotationVal string) {
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, phase)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)

			targetPod.CreationTimestamp = metav1.NewTime(metav1.Now().Time.Add(time.Duration(-timeLapse) * time.Second))

			if annotationVal != "" {
				migration.Annotations[v1.MigrationPendingPodTimeoutSecondsAnnotation] = annotationVal
			}

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			if shouldTimeout {
				testutils.ExpectEvent(recorder, virtcontroller.SuccessfulDeletePodReason)
				expectPodDoesNotExist(vmi.Namespace, string(vmi.UID), string(migration.UID))
			}
		},
			Entry("in pending state", v1.MigrationPending, true, defaultCatchAllPendingTimeoutSeconds, ""),
			Entry("in scheduling state", v1.MigrationScheduling, true, defaultCatchAllPendingTimeoutSeconds, ""),
			Entry("in scheduled state", v1.MigrationScheduled, false, defaultCatchAllPendingTimeoutSeconds, ""),
			Entry("in pending state but timeout not hit", v1.MigrationPending, false, defaultCatchAllPendingTimeoutSeconds-10, ""),
			Entry("in pending state with custom timeout", v1.MigrationPending, true, int64(10), "10"),
			Entry("in pending state with custom timeout not hit", v1.MigrationPending, false, int64(8), "11"),
			Entry("in scheduling state but timeout not hit", v1.MigrationScheduling, false, defaultCatchAllPendingTimeoutSeconds-10, ""),
		)
	})

	Context("Migration with utility volumes", func() {
		It("should remain in pending while utility volumes present, then transition when removed", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Spec.UtilityVolumes = []v1.UtilityVolume{
				{
					Name:      "test-utility-volume",
					ClaimName: "test-pvc",
				},
			}
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			// Should remain in pending state while utility volumes are present
			sanityExecute()
			expectMigrationPendingState(migration.Namespace, migration.Name)
			expectMigrationCondition(migration.Namespace, migration.Name, v1.VirtualMachineInstanceMigrationBlockedByUtilityVolumes)
			testutils.ExpectEvent(recorder, virtcontroller.UtilityVolumeMigrationPendingReason)

			vmi, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			vmi.Spec.UtilityVolumes = nil
			Expect(controller.vmiStore.Update(vmi)).To(Succeed())
			migrationKey, err := virtcontroller.KeyFunc(migration)
			Expect(err).ToNot(HaveOccurred())
			controller.Queue.Add(migrationKey)

			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"
			addPod(targetPod)

			// Should now transition to scheduling
			sanityExecute()
			expectMigrationSchedulingState(migration.Namespace, migration.Name)
			updatedMigration, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(migration.Namespace).Get(context.Background(), migration.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())

			// Verify condition is removed
			for _, cond := range updatedMigration.Status.Conditions {
				Expect(cond.Type).ToNot(Equal(v1.VirtualMachineInstanceMigrationBlockedByUtilityVolumes), "Condition should be removed after utility volumes detached")
			}
		})

		It("should fail migration when utility volumes timeout is exceeded", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Spec.UtilityVolumes = []v1.UtilityVolume{
				{
					Name:      "test-utility-volume",
					ClaimName: "test-pvc",
				},
			}
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)
			migration.CreationTimestamp = metav1.NewTime(metav1.Now().Time.Add(-151 * time.Second))

			addMigration(migration)

			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			// Should fail the migration
			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			expectMigrationFailedState(migration.Namespace, migration.Name)
		})

		It("should respect custom utility volumes timeout annotation", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Spec.UtilityVolumes = []v1.UtilityVolume{
				{
					Name:      "test-utility-volume",
					ClaimName: "test-pvc",
				},
			}
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)
			migration.Annotations[v1.MigrationUtilityVolumesTimeoutSecondsAnnotation] = "60"
			migration.CreationTimestamp = metav1.NewTime(metav1.Now().Time.Add(-65 * time.Second))

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			expectMigrationFailedState(migration.Namespace, migration.Name)
			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
		})
	})

	Context("Migration blocked by backup", func() {
		It("should set blocked-by-backup condition when backup is in progress", func() {
			start := metav1.Now()
			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Status.ChangedBlockTracking = &v1.ChangedBlockTrackingStatus{
				BackupStatus: &v1.VirtualMachineInstanceBackupStatus{
					BackupName:     "backup-1",
					StartTimestamp: &start,
				},
			}
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			expectMigrationPendingState(migration.Namespace, migration.Name)
			expectMigrationCondition(migration.Namespace, migration.Name, v1.VirtualMachineInstanceMigrationBlockedByBackup)
		})

		It("should remove blocked-by-backup condition once backup completes", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Status.ChangedBlockTracking = &v1.ChangedBlockTrackingStatus{
				BackupStatus: &v1.VirtualMachineInstanceBackupStatus{
					BackupName: "backup-1",
					Completed:  true,
				},
			}
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)
			migration.Status.Conditions = append(migration.Status.Conditions, v1.VirtualMachineInstanceMigrationCondition{
				Type:   v1.VirtualMachineInstanceMigrationBlockedByBackup,
				Status: k8sv1.ConditionTrue,
			})

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"
			addPod(targetPod)

			sanityExecute()

			expectMigrationSchedulingState(migration.Namespace, migration.Name)
			updatedMigration, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(migration.Namespace).Get(context.Background(), migration.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			for _, cond := range updatedMigration.Status.Conditions {
				Expect(cond.Type).ToNot(Equal(v1.VirtualMachineInstanceMigrationBlockedByBackup), "Condition should be removed after backup completes")
			}
		})

		It("should abort backup for system-critical migration", func() {
			start := metav1.Now()
			backupCalled := false
			var receivedOptions *backupv1.BackupOptions

			virtClientset.Fake.PrependReactor("put", "virtualmachineinstances/backup", func(action testing.Action) (bool, k8sruntime.Object, error) {
				switch putAction := action.(type) {
				case kvtesting.PutAction[*backupv1.BackupOptions]:
					backupCalled = true
					receivedOptions = putAction.GetOptions()
					return true, nil, nil
				default:
					return false, nil, nil
				}
			})

			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Status.ChangedBlockTracking = &v1.ChangedBlockTrackingStatus{
				BackupStatus: &v1.VirtualMachineInstanceBackupStatus{
					BackupName:     "backup-1",
					StartTimestamp: &start,
				},
			}
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)
			migration.Spec.Priority = new(v1.PrioritySystemCritical)

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			Expect(backupCalled).To(BeTrue())
			Expect(receivedOptions).ToNot(BeNil())
			Expect(receivedOptions.BackupName).To(Equal("backup-1"))
			Expect(receivedOptions.Cmd).To(Equal(backupv1.Abort))
			expectMigrationCondition(migration.Namespace, migration.Name, v1.VirtualMachineInstanceMigrationBlockedByBackup)
			testutils.ExpectEvent(recorder, "BackupAbortedForMigration")
		})

		It("should not set blocked-by-backup condition when abort backup API fails for system-critical migration", func() {
			start := metav1.Now()
			backupCallCount := 0

			virtClientset.Fake.PrependReactor("put", "virtualmachineinstances/backup", func(action testing.Action) (bool, k8sruntime.Object, error) {
				switch action.(type) {
				case kvtesting.PutAction[*backupv1.BackupOptions]:
					backupCallCount++
					return true, nil, errors.New("backup abort failed")
				default:
					return false, nil, nil
				}
			})

			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Status.ChangedBlockTracking = &v1.ChangedBlockTrackingStatus{
				BackupStatus: &v1.VirtualMachineInstanceBackupStatus{
					BackupName:     "backup-1",
					StartTimestamp: &start,
				},
			}
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)
			migration.Spec.Priority = new(v1.PrioritySystemCritical)

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			Expect(backupCallCount).To(Equal(1), "Backup abort should have been attempted once")
			testutils.ExpectEvent(recorder, "BackupAbortFailed")
			updatedMigration, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(migration.Namespace).Get(context.Background(), migration.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			condMgr := virtcontroller.NewVirtualMachineInstanceMigrationConditionManager()
			Expect(condMgr.HasCondition(updatedMigration, v1.VirtualMachineInstanceMigrationBlockedByBackup)).To(BeFalse(),
				"Condition should not be set when abort backup API fails")
		})

		It("should not call abort backup again when system-critical migration already has blocked-by-backup condition", func() {
			start := metav1.Now()
			backupCallCount := 0

			virtClientset.Fake.PrependReactor("put", "virtualmachineinstances/backup", func(action testing.Action) (bool, k8sruntime.Object, error) {
				switch action.(type) {
				case kvtesting.PutAction[*backupv1.BackupOptions]:
					backupCallCount++
					return true, nil, nil
				default:
					return false, nil, nil
				}
			})

			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Status.ChangedBlockTracking = &v1.ChangedBlockTrackingStatus{
				BackupStatus: &v1.VirtualMachineInstanceBackupStatus{
					BackupName:     "backup-1",
					StartTimestamp: &start,
				},
			}
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)
			migration.Spec.Priority = new(v1.PrioritySystemCritical)

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			Expect(backupCallCount).To(Equal(1), "Backup abort should be called on first reconciliation")
			testutils.ExpectEvent(recorder, "BackupAbortedForMigration")

			// Update indexer with migration that now has BlockedByBackup so second run sees it
			updatedMigration, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(migration.Namespace).Get(context.Background(), migration.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(controller.migrationIndexer.Update(updatedMigration)).To(Succeed())
			migrationKey, err := virtcontroller.KeyFunc(migration)
			Expect(err).ToNot(HaveOccurred())
			controller.Queue.Add(migrationKey)

			sanityExecute()

			Expect(backupCallCount).To(Equal(1), "Backup abort should not be called again when condition already set")
		})
	})

	Context("Migration garbage collection", func() {
		createPod := func(name, ns string) {
			pod := k8sv1.Pod{
				Name:      name,
				Namespace: ns,
				Spec:      k8sv1.PodSpec{},
				Status:    k8sv1.PodStatus{},
			}
			_, err := kubeClient.CoreV1().Pods(ns).Create(context.Background(), &pod, metav1.CreateOptions{})
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
		}
		DescribeTable("should garbage old finalized migration objects", func(phase v1.VirtualMachineInstanceMigrationPhase) {
			vmi := newVirtualMachine("testvmi", v1.Running)

			phasesToGarbageCollect := []v1.VirtualMachineInstanceMigrationPhase{
				v1.MigrationFailed,
				v1.MigrationSucceeded,
			}

			phasesToKeep := []v1.VirtualMachineInstanceMigrationPhase{
				v1.MigrationPhaseUnset,
				v1.MigrationPending,
				v1.MigrationScheduling,
				v1.MigrationPreparingTarget,
				v1.MigrationTargetReady,
				v1.MigrationRunning,
			}

			for _, curPhase := range phasesToKeep {
				for i := range 10 {
					mCopy := newMigration(fmt.Sprintf("should-keep-%s-%d", curPhase, i), vmi.Name, curPhase)
					mCopy.Finalizers = []string{}
					mCopy.Labels = map[string]string{"should-delete": "no"}

					mCopy.CreationTimestamp = metav1.Unix(int64(rand.Intn(100)), int64(0))

					Expect(controller.migrationIndexer.Add(mCopy)).To(Succeed())
					_, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(mCopy.Namespace).Create(context.Background(), mCopy, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
				}
			}

			for _, curPhase := range phasesToGarbageCollect {
				for i := range 10 {
					mCopy := newMigration(fmt.Sprintf("should-delete-%s-%d", curPhase, i), vmi.Name, curPhase)
					mCopy.Labels = map[string]string{"should-delete": "yes"}
					mCopy.CreationTimestamp = metav1.Unix(int64(rand.Intn(100)), int64(0))

					Expect(controller.migrationIndexer.Add(mCopy)).To(Succeed())
					_, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(mCopy.Namespace).Create(context.Background(), mCopy, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
				}
			}

			keyMigration := newMigration("should-keep-key-migration", vmi.Name, phase)
			if keyMigration.IsFinal() {
				keyMigration.Labels = map[string]string{"should-delete": "yes"}
			}
			keyMigration.Finalizers = []string{}
			keyMigration.CreationTimestamp = metav1.Unix(int64(101), int64(0))
			addMigration(keyMigration)

			sourcePod := newSourcePodForVirtualMachine(vmi)
			Expect(controller.podIndexer.Add(sourcePod)).To(Succeed())
			Expect(controller.vmiStore.Add(vmi)).To(Succeed())

			sanityExecute()

			testutils.IgnoreEvents(recorder)
			migrationsStored, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(k8sv1.NamespaceDefault).List(context.Background(), metav1.ListOptions{
				LabelSelector: "should-delete=yes",
			})
			Expect(err).ToNot(HaveOccurred())
			if keyMigration.IsFinal() {
				Expect(migrationsStored.Items).To(HaveLen(defaultFinalizedMigrationGarbageCollectionBuffer))
			} else {
				Expect(migrationsStored.Items).To(HaveLen(len(phasesToGarbageCollect) * 10))
			}

			migrationsStored, err = virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(k8sv1.NamespaceDefault).List(context.Background(), metav1.ListOptions{
				LabelSelector: "should-delete=no",
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(migrationsStored.Items).To(HaveLen(len(phasesToKeep) * 10))
		},
			Entry("in failed phase", v1.MigrationFailed),
			Entry("in succeeded phase", v1.MigrationSucceeded),
			Entry("in unset phase", v1.MigrationPhaseUnset),
			Entry("in pending phase", v1.MigrationPending),
			Entry("in scheduling phase", v1.MigrationScheduling),
			Entry("in preparing target phase", v1.MigrationPreparingTarget),
			Entry("in target ready phase", v1.MigrationTargetReady),
			Entry("in running phase", v1.MigrationRunning),
		)
		It("should garbage collect oldest finalized migrations when exceeding buffer", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addVirtualMachineInstance(vmi)

			baseTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

			// Only the 3 oldest migrations (finalized-mig-0/1/2) exceed the garbage collection buffer (5) and are
			// expected to be deleted below, along with their pods. Each of those 3 migrations gets its own
			// source/target pods and a distinct MigrationState so that we can assert that pod cleanup depends on
			// how the migration ended:
			//  - finalized-mig-0 succeeded, so only its source pod (the old virt-launcher) is stale and gets
			//    deleted, the target pod remains as the VMI's current virt-launcher.
			//  - finalized-mig-1 failed, so only its target pod (the failed virt-launcher) is stale and gets
			//    deleted, the source pod remains as the VMI's current virt-launcher.
			//  - finalized-mig-2 never completed nor failed (its MigrationState is inconclusive), so neither pod
			//    is touched to be safe.
			// This doesn't perfectly reflect a real cluster, where the source/target pods of consecutive
			// migrations would actually be shared (e.g. the target of migration N is the source of migration
			// N+1), but it lets us verify each cleanup path independently.
			By("Creating 8 finalized migrations, only the 3 oldest of which have associated pods")
			for i := range 8 {
				migName := fmt.Sprintf("finalized-mig-%d", i)
				mig := newMigration(migName, vmi.Name, v1.MigrationSucceeded)
				mig.CreationTimestamp = metav1.Time{Time: baseTime.Add(time.Duration(i) * time.Minute)}
				if i < 3 {
					createPod(fmt.Sprintf("source-mig-%d", i), vmi.Namespace)
					createPod(fmt.Sprintf("target-mig-%d", i), vmi.Namespace)
					mig.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
						SourcePod: fmt.Sprintf("source-mig-%d", i),
						TargetPod: fmt.Sprintf("target-mig-%d", i),
					}
					switch i {
					case 0:
						mig.Status.MigrationState.Completed = true
						mig.Status.MigrationState.Failed = false
					case 1:
						mig.Status.MigrationState.Failed = true
					default:
						// migration 2 is left with neither Completed nor Failed set
					}
				}
				Expect(controller.migrationIndexer.Add(mig)).To(Succeed())
				_, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(vmi.Namespace).Create(context.Background(), mig, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
			}

			By("Running garbage collection")
			Expect(controller.garbageCollectFinalizedMigrations(vmi)).To(Succeed())

			By("Expecting only the newest 5 migrations to remain")
			migrationList, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(vmi.Namespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(migrationList.Items).To(WithTransform(func(migrations []v1.VirtualMachineInstanceMigration) []string {
				var migrationNames []string
				for _, migration := range migrations {
					migrationNames = append(migrationNames, migration.Name)
				}
				return migrationNames // No sort needed
			}, ConsistOf("finalized-mig-3", "finalized-mig-4", "finalized-mig-5", "finalized-mig-6", "finalized-mig-7")))

			By("Expecting the target pod of the succeeded migration, the source pod of the failed migration, and both pods of the inconclusive migration to remain")
			podList, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(podList.Items).To(WithTransform(func(pods []k8sv1.Pod) []string {
				var podNames []string
				for _, pod := range pods {
					podNames = append(podNames, pod.Name)
				}
				return podNames // No sort needed
			}, ConsistOf("target-mig-0", "source-mig-1", "source-mig-2", "target-mig-2")))
		})

		It("should handle errors during garbage collection deletions", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addVirtualMachineInstance(vmi)

			baseTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

			By("Creating 6 finalized migrations, 1 above the garbage collection buffer")
			for i := range 6 {
				migName := fmt.Sprintf("finalized-mig-%d", i)
				mig := newMigration(migName, vmi.Name, v1.MigrationSucceeded)
				mig.CreationTimestamp = metav1.Time{Time: baseTime.Add(time.Duration(i) * time.Minute)}
				Expect(controller.migrationIndexer.Add(mig)).To(Succeed())
				_, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(vmi.Namespace).Create(context.Background(), mig, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
			}

			By("Making the migration deletion fail")
			virtClientset.PrependReactor("delete", "virtualmachineinstancemigrations", func(action testing.Action) (handled bool, ret k8sruntime.Object, err error) {
				return true, nil, fmt.Errorf("simulated deletion error")
			})

			By("Expecting the error to propagate")
			err := controller.garbageCollectFinalizedMigrations(vmi)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("simulated deletion error"))
		})
	})

	Context("Migration should immediately fail if", func() {
		DescribeTable("vmi moves to final state", func(phase v1.VirtualMachineInstanceMigrationPhase) {
			vmi := newVirtualMachine("testvmi", v1.Succeeded)
			vmi.DeletionTimestamp = new(metav1.Now())
			migration := newMigration("testmigration", vmi.Name, phase)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: migration.UID,
			}
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			expectMigrationFailedState(migration.Namespace, migration.Name)
		},
			Entry("in running state", v1.MigrationRunning),
			Entry("in unset state", v1.MigrationPhaseUnset),
			Entry("in pending state", v1.MigrationPending),
			Entry("in scheduled state", v1.MigrationScheduled),
			Entry("in scheduling state", v1.MigrationScheduling),
			Entry("in target ready state", v1.MigrationTargetReady),
		)

		DescribeTable("Pod moves to final state", func(phase v1.VirtualMachineInstanceMigrationPhase) {
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, phase)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: migration.UID,
			}
			if phase == v1.MigrationTargetReady {
				vmi.Status.MigrationState.StartTimestamp = new(metav1.Now())
			}
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodSucceeded)
			targetPod.Spec.NodeName = "node01"

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			expectMigrationFailedState(migration.Namespace, migration.Name)
		},
			Entry("in running state", v1.MigrationRunning),
			Entry("in unset state", v1.MigrationPhaseUnset),
			Entry("in pending state", v1.MigrationPending),
			Entry("in scheduled state", v1.MigrationScheduled),
			Entry("in scheduling state", v1.MigrationScheduling),
			Entry("in target ready state", v1.MigrationTargetReady),
		)

		DescribeTable("VMI's migrate state moves to final state", func(phase v1.VirtualMachineInstanceMigrationPhase) {
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, phase)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:   migration.UID,
				Failed:         true,
				Completed:      true,
				StartTimestamp: new(metav1.Now()),
				EndTimestamp:   new(metav1.Now()),
			}
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			expectMigrationFailedState(migration.Namespace, migration.Name)
		},
			Entry("in running state", v1.MigrationRunning),
			Entry("in unset state", v1.MigrationPhaseUnset),
			Entry("in pending state", v1.MigrationPending),
			Entry("in scheduled state", v1.MigrationScheduled),
			Entry("in scheduling state", v1.MigrationScheduling),
			Entry("in target ready state", v1.MigrationTargetReady),
		)
	})

	Context("Migration object ", func() {
		DescribeTable("should hand pod over to target virt-handler if pod is ready and running", func(containerStatus []k8sv1.ContainerStatus) {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationScheduled)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"
			targetPod.Status.ContainerStatuses = containerStatus

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulHandOverPodReason)
			expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
				"TargetNode":   Equal("node01"),
				"TargetPod":    Equal(targetPod.Name),
				"SourceNode":   Equal("node02"),
				"MigrationUID": Equal(types.UID("testmigration")),
			})))
			expectVirtualMachineInstanceMigrationConfiguration(vmi.Namespace, vmi.Name, getMigrationConfig())
			expectVirtualMachineInstanceLabels(vmi.Namespace, vmi.Name, HaveKeyWithValue(v1.MigrationTargetNodeNameLabel, "node01"))
		},
			Entry("with running compute container and no infra container",
				[]k8sv1.ContainerStatus{{
					Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}},
				}},
			),
			Entry("with running compute container and no ready istio-proxy container",
				[]k8sv1.ContainerStatus{{
					Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}},
				}, {Name: "istio-proxy", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}}, Ready: false}},
			),
		)

		DescribeTable("should not hand pod over to target virt-handler if pod is not ready and running", func(containerStatus []k8sv1.ContainerStatus) {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationScheduled)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"
			targetPod.Status.ContainerStatuses = containerStatus

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, BeNil())
		},
			Entry("with not ready infra container and not ready compute container",
				[]k8sv1.ContainerStatus{{Name: "compute", Ready: false}, {Name: "kubevirt-infra", Ready: false}},
			),
			Entry("with not ready compute container and no infra container",
				[]k8sv1.ContainerStatus{{Name: "compute", Ready: false}},
			),
		)

		Context("target pod annotations generation", func() {
			const (
				key1   = "key1"
				value1 = "value1"
				key2   = "key2"
				value2 = "value2"
			)

			It("should patch target pod annotations when network annotations generator returns custom annotations", func() {
				vmi := newVirtualMachine("testvmi", v1.Running)

				migration := newMigration("testmigration", vmi.Name, v1.MigrationScheduled)
				targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)

				controller.netAnnotationsGenerator = stubNetworkAnnotationsGenerator{
					annotations: map[string]string{key1: value1, key2: value2},
				}

				addMigration(migration)
				addVirtualMachineInstance(vmi)
				addPod(newSourcePodForVirtualMachine(vmi))
				addPod(targetPod)

				sanityExecute()

				updatedPod, err := kubeClient.CoreV1().Pods(targetPod.Namespace).Get(context.Background(), targetPod.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())

				Expect(updatedPod.Annotations).To(HaveKeyWithValue(key1, value1))
				Expect(updatedPod.Annotations).To(HaveKeyWithValue(key2, value2))

				testutils.ExpectEvent(recorder, virtcontroller.SuccessfulHandOverPodReason)
			})

			It("should not patch target pod annotations when network annotations generator returns empty map", func() {
				vmi := newVirtualMachine("testvmi", v1.Running)

				migration := newMigration("testmigration", vmi.Name, v1.MigrationScheduled)
				targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)

				controller.netAnnotationsGenerator = stubNetworkAnnotationsGenerator{annotations: map[string]string{}}

				addMigration(migration)
				addVirtualMachineInstance(vmi)
				addPod(newSourcePodForVirtualMachine(vmi))
				addPod(targetPod)

				sanityExecute()

				updatedPod, err := kubeClient.CoreV1().Pods(targetPod.Namespace).Get(context.Background(), targetPod.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())

				Expect(updatedPod.Annotations).ToNot(HaveKey(key1))
				Expect(updatedPod.Annotations).ToNot(HaveKey(key2))

				testutils.ExpectEvent(recorder, virtcontroller.SuccessfulHandOverPodReason)
			})
		})

		It("should hand pod over to target virt-handler with migration config", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationScheduled)

			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"
			targetPod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{
				Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}},
			}}

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulHandOverPodReason)
			expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
				"TargetNode":   Equal("node01"),
				"TargetPod":    Equal(targetPod.Name),
				"SourceNode":   Equal("node02"),
				"MigrationUID": Equal(types.UID("testmigration")),
			})))
			expectVirtualMachineInstanceMigrationConfiguration(vmi.Namespace, vmi.Name, getMigrationConfig())
			expectVirtualMachineInstanceLabels(vmi.Namespace, vmi.Name, HaveKeyWithValue(v1.MigrationTargetNodeNameLabel, "node01"))
		})

		It("should hand pod over to target virt-handler overriding previous state", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "1111-2222-3333-4444",
			}
			migration := newMigration("testmigration", vmi.Name, v1.MigrationScheduled)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"
			targetPod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{
				Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}},
			}}

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulHandOverPodReason)
			expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
				"TargetNode":   Equal("node01"),
				"TargetPod":    Equal(targetPod.Name),
				"SourceNode":   Equal("node02"),
				"MigrationUID": Equal(types.UID("testmigration")),
			})))
			expectVirtualMachineInstanceMigrationConfiguration(vmi.Namespace, vmi.Name, getMigrationConfig())
			expectVirtualMachineInstanceLabels(vmi.Namespace, vmi.Name, HaveKeyWithValue(v1.MigrationTargetNodeNameLabel, "node01"))
		})

		It("should not hand pod over target pod that's already handed over", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationScheduled)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: migration.UID,
			}
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)
			targetPod.Spec.NodeName = "node01"

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
				"MigrationUID": Equal(migration.UID),
			})))
		})

		It("should not transition to PreparingTarget if VMI MigrationState is outdated", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationScheduled)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"

			const oldMigrationUID = "oldmigrationuid"
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: oldMigrationUID,
			}
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulHandOverPodReason)
			expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
				"TargetNode":   Equal("node01"),
				"TargetPod":    Equal(targetPod.Name),
				"SourceNode":   Equal("node02"),
				"MigrationUID": Equal(types.UID("testmigration")),
			})))
			expectVirtualMachineInstanceMigrationConfiguration(vmi.Namespace, vmi.Name, getMigrationConfig())
			expectVirtualMachineInstanceLabels(vmi.Namespace, vmi.Name, HaveKeyWithValue(v1.MigrationTargetNodeNameLabel, "node01"))
		})

		It("should transition to preparing target phase", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationScheduled)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"

			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: migration.UID,
				TargetNode:   "node01",
				SourceNode:   "node02",
				TargetPod:    targetPod.Name,
			}
			vmi.Labels[v1.MigrationTargetNodeNameLabel] = "node01"
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			expectMigrationPreparingTargetState(migration.Namespace, migration.Name)
		})

		It("should transition to target prepared phase", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPreparingTarget)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)
			targetPod.Spec.NodeName = "node01"

			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:      migration.UID,
				TargetNode:        "node01",
				SourceNode:        "node02",
				TargetNodeAddress: "10.10.10.10:1234",
			}
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			expectMigrationTargetReadyState(migration.Namespace, migration.Name)
		})

		It("should transition to running phase", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationTargetReady)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)
			targetPod.Spec.NodeName = "node01"

			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:      migration.UID,
				TargetNode:        "node01",
				SourceNode:        "node02",
				TargetNodeAddress: "10.10.10.10:1234",
				StartTimestamp:    new(metav1.Now()),
			}
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			expectMigrationRunningState(migration.Namespace, migration.Name)
		})

		It("should transition to completed phase", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationRunning)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)
			targetPod.Spec.NodeName = "node01"

			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:                   migration.UID,
				TargetNode:                     "node01",
				SourceNode:                     "node02",
				TargetNodeAddress:              "10.10.10.10:1234",
				StartTimestamp:                 new(metav1.Now()),
				EndTimestamp:                   new(metav1.Now()),
				TargetNodeDomainReadyTimestamp: new(metav1.Now()),
				Failed:                         false,
				Completed:                      true,
			}
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulMigrationReason)
			expectPodAnnotationTimestamp(targetPod.Namespace, targetPod.Name, vmi.Status.MigrationState.TargetNodeDomainReadyTimestamp.String())
			expectMigrationCompletedState(migration.Namespace, migration.Name)
		})

		It("should keep a state PVC migration running until the VM reports the target claim", func() {
			const sourcePVC, targetPVC = "source-pvc", "target-pvc"
			vmi := newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, v1.MigrationRunning)
			migration.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				SourcePersistentStatePVCName: sourcePVC,
				TargetPersistentStatePVCName: targetPVC,
			}
			vmi.Status.MigrationState = migration.Status.MigrationState.DeepCopy()
			vmi.Status.MigrationState.MigrationUID = migration.UID
			vmi.Status.MigrationState.Completed = true
			vmi.Status.VirtualMachineStateVolume = &v1.VolumeStatus{
				Name:                      backendstorage.VolumeName,
				PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{ClaimName: targetPVC},
			}
			vm := &v1.VirtualMachine{Name: vmi.Name, Namespace: vmi.Namespace, UID: "vm-uid"}
			vmi.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(vm, v1.VirtualMachineGroupVersionKind)}
			vm.Status.VirtualMachineStateVolume = vmi.Status.VirtualMachineStateVolume.DeepCopy()
			vm.Status.VirtualMachineStateVolume.PersistentVolumeClaimInfo.ClaimName = sourcePVC
			Expect(controller.vmStateVolumeReady(migration, vmi)).To(BeFalse())
			Expect(controller.vmStore.Add(vm)).To(Succeed())

			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Annotations[v1.MigrationTargetReadyTimestamp] = metav1.Now().String()
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(targetPod)
			sanityExecute()
			expectMigrationRunningState(migration.Namespace, migration.Name)

			updatedVM := vm.DeepCopy()
			updatedVM.Status.VirtualMachineStateVolume = vmi.Status.VirtualMachineStateVolume.DeepCopy()
			Expect(controller.vmStore.Update(updatedVM)).To(Succeed())
			Eventually(controller.Queue.Len).WithTimeout(3 * time.Second).Should(Equal(1))
			sanityExecute()
			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulMigrationReason)
			expectMigrationCompletedState(migration.Namespace, migration.Name)
		})

		It("should not override the MigrationState of a completed migration when a new one is created", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")

			completedMigration := newMigration("completed-migration", vmi.Name, v1.MigrationSucceeded)
			completedMigration.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: completedMigration.UID,
				TargetNode:   "node02",
				SourceNode:   "node01",
				Failed:       false,
				Completed:    true,
			}
			// Create the completed migration object but don't add it to the controller queue
			_, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(completedMigration.Namespace).Create(context.Background(), completedMigration, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			runningMigration := newMigration("running-migration", vmi.Name, v1.MigrationRunning)
			addMigration(runningMigration)

			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:                   runningMigration.UID,
				TargetNode:                     "node01",
				SourceNode:                     "node02",
				TargetNodeAddress:              "10.10.10.10:1234",
				StartTimestamp:                 new(metav1.Now()),
				TargetNodeDomainReadyTimestamp: new(metav1.Now()),
			}

			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(newTargetPodForVirtualMachine(vmi, runningMigration, k8sv1.PodRunning))

			sanityExecute()

			oldMigration, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(completedMigration.Namespace).Get(context.TODO(), completedMigration.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(oldMigration.Status.MigrationState.MigrationUID).To(Equal(completedMigration.UID))
		})

		DescribeTable("should not transit to succeeded phase when VMI status has", func(conditions []v1.VirtualMachineInstanceConditionType) {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationRunning)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)
			targetPod.Spec.NodeName = "node01"

			for _, c := range conditions {
				vmi.Status.Conditions = append(vmi.Status.Conditions,
					v1.VirtualMachineInstanceCondition{
						Type:          c,
						Status:        k8sv1.ConditionTrue,
						LastProbeTime: metav1.Now(),
					})
			}

			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:                   migration.UID,
				TargetNode:                     "node01",
				SourceNode:                     "node02",
				TargetNodeAddress:              "10.10.10.10:1234",
				StartTimestamp:                 new(metav1.Now()),
				EndTimestamp:                   new(metav1.Now()),
				TargetNodeDomainReadyTimestamp: new(metav1.Now()),
				Failed:                         false,
				Completed:                      true,
			}
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			expectMigrationRunningState(migration.Namespace, migration.Name)
			expectPodAnnotationTimestamp(targetPod.Namespace, targetPod.Name, vmi.Status.MigrationState.TargetNodeDomainReadyTimestamp.String())
		},
			Entry("CPU change condition", []v1.VirtualMachineInstanceConditionType{v1.VirtualMachineInstanceVCPUChange}),
			Entry("Memory change condition", []v1.VirtualMachineInstanceConditionType{v1.VirtualMachineInstanceMemoryChange}),
			Entry("CPU and Memory change condition", []v1.VirtualMachineInstanceConditionType{v1.VirtualMachineInstanceMemoryChange, v1.VirtualMachineInstanceVCPUChange}),
		)

		It("should expect MigrationState to be updated on a completed migration", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationSucceeded)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"

			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:      migration.UID,
				TargetNode:        "node01",
				SourceNode:        "node02",
				TargetNodeAddress: "10.10.10.10:1234",
				StartTimestamp:    new(metav1.Now()),
				EndTimestamp:      new(metav1.Now()),
				Failed:            false,
				Completed:         true,
			}
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			expectMigrationStateUpdated(migration.Namespace, migration.Name, vmi.Status.MigrationState)
			expectMigrationFinalizerRemoved(migration.Namespace, migration.Name)
		})

		It("should delete itself if VMI no longer exists", func() {
			migration := newMigration("testmigration", "somevmi", v1.MigrationRunning)
			addMigration(migration)

			sanityExecute()

			_, err := virtClientset.KubevirtV1().VirtualMachineInstanceMigrations(migration.Namespace).Get(context.Background(), migration.Name, metav1.GetOptions{})
			Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))
		})

		It("should abort the migration", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationRunning)
			condition := v1.VirtualMachineInstanceMigrationCondition{
				Type:          v1.VirtualMachineInstanceMigrationAbortRequested,
				Status:        k8sv1.ConditionTrue,
				LastProbeTime: metav1.Now(),
			}
			migration.Status.Conditions = append(migration.Status.Conditions, condition)
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)
			targetPod.Spec.NodeName = "node01"
			migration.DeletionTimestamp = new(metav1.Now())
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:      migration.UID,
				TargetNode:        "node01",
				SourceNode:        "node02",
				TargetNodeAddress: "10.10.10.10:1234",
				StartTimestamp:    new(metav1.Now()),
			}
			controller.addHandOffKey(virtcontroller.MigrationKey(migration))
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulAbortMigrationReason)
			expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
				"TargetNode":     Equal(vmi.Status.MigrationState.TargetNode),
				"SourceNode":     Equal(vmi.Status.MigrationState.SourceNode),
				"MigrationUID":   Equal(vmi.Status.MigrationState.MigrationUID),
				"AbortRequested": BeTrue(),
			})))
		})

		DescribeTable("should finalize migration on VMI if target pod fails before migration starts", func(phase v1.VirtualMachineInstanceMigrationPhase, hasPod bool, podPhase k8sv1.PodPhase, initializeMigrationState bool) {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, phase)

			vmi.Status.MigrationState = nil
			if initializeMigrationState {
				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
					MigrationUID: migration.UID,
					TargetNode:   "node01",
					SourceNode:   "node02",
				}
			}
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			if hasPod {
				targetPod := newTargetPodForVirtualMachine(vmi, migration, podPhase)
				targetPod.Spec.NodeName = "node01"
				addPod(targetPod)
			}

			sanityExecute()

			// in this case, we have two failed events. one for the VMI and one on the Migration object.
			if initializeMigrationState {
				expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
					"TargetNode":     Equal("node01"),
					"SourceNode":     Equal("node02"),
					"MigrationUID":   Equal(types.UID("testmigration")),
					"Completed":      BeTrue(),
					"Failed":         BeTrue(),
					"StartTimestamp": Not(BeNil()),
					"EndTimestamp":   Not(BeNil()),
				})))
				testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			}

			if phase == v1.MigrationFailed {
				if initializeMigrationState {
					expectMigrationStateUpdated(migration.Namespace, migration.Name, vmi.Status.MigrationState)
				}
				expectMigrationFinalizerRemoved(migration.Namespace, migration.Name)
			} else {
				testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
				expectMigrationFailedState(migration.Namespace, migration.Name)
			}
		},
			Entry("in preparing target state", v1.MigrationPreparingTarget, true, k8sv1.PodFailed, true),
			Entry("in target ready state", v1.MigrationTargetReady, true, k8sv1.PodFailed, true),
			Entry("in failed state", v1.MigrationFailed, true, k8sv1.PodFailed, true),
			Entry("in failed state before pod is created", v1.MigrationFailed, false, k8sv1.PodFailed, false),
			Entry("in failed state and pod does not exist", v1.MigrationFailed, false, k8sv1.PodFailed, false),
		)

		It("should finalize migration on VMI when target pod fails after migration proxy is set up", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPreparingTarget)

			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:                   migration.UID,
				TargetNode:                     "node01",
				SourceNode:                     "node02",
				TargetDirectMigrationNodePorts: map[string]int{"49152": 12132},
			}
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodFailed)
			targetPod.Spec.NodeName = "node01"
			addPod(targetPod)

			sanityExecute()

			expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
				"TargetNode":   Equal("node01"),
				"SourceNode":   Equal("node02"),
				"MigrationUID": Equal(types.UID("testmigration")),
				"Completed":    BeTrue(),
				"Failed":       BeTrue(),
				"EndTimestamp": Not(BeNil()),
			})))
			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			expectMigrationFailedState(migration.Namespace, migration.Name)
		})

		It("should set EndTimestamp on failed migration without overwriting existing StartTimestamp", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, "node02")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationFailed)

			pastTime := metav1.NewTime(time.Now().Add(-30 * time.Second).Truncate(time.Second))
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:   migration.UID,
				TargetNode:     "node01",
				SourceNode:     "node02",
				StartTimestamp: &pastTime,
			}
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodFailed)
			targetPod.Spec.NodeName = "node01"
			addPod(targetPod)

			sanityExecute()

			expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, Fields{
				"StartTimestamp": Equal(&pastTime),
				"EndTimestamp":   Not(BeNil()),
				"Completed":      BeTrue(),
				"Failed":         BeTrue(),
			})))
			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
		})

		DescribeTable("with CPU mode which is", func(toDefineHostModelCPU bool) {
			const nodeName = "testNode"

			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, nodeName)
			if toDefineHostModelCPU {
				vmi.Spec.Domain.CPU = &v1.CPU{Model: v1.CPUModeHostModel}
			}

			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			node := newNode(nodeName)
			if toDefineHostModelCPU {
				node.ObjectMeta.Labels = map[string]string{
					v1.HostModelCPULabel + "fake":              "true",
					v1.SupportedHostModelMigrationCPU + "fake": "true",
					v1.HostModelRequiredFeaturesLabel + "fake": "true",
				}
			}

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addNode(node)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectPodCreation(vmi.Namespace, vmi.UID, migration.UID, 1, 0, 1)
			pods, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{
				LabelSelector: fmt.Sprintf("%s=%s,%s=%s", v1.MigrationJobLabel, string(migration.UID), v1.CreatedByLabel, string(vmi.UID)),
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(pods.Items).To(HaveLen(1))
			podHasCpuModeLabelSelector := false
			for key := range pods.Items[0].Spec.NodeSelector {
				if strings.Contains(key, v1.SupportedHostModelMigrationCPU) {
					podHasCpuModeLabelSelector = true
					break
				}
			}
			Expect(podHasCpuModeLabelSelector).To(Equal(toDefineHostModelCPU))
		},
			Entry("host-model should be targeted only to nodes which support the model", true),
			Entry("non-host-model should not be targeted to nodes which support the model", false),
		)
	})

	Context("Migration policy", func() {
		var vmi *v1.VirtualMachineInstance
		var stubNumber int64
		var stubResourceQuantity resource.Quantity
		var targetPod *k8sv1.Pod

		BeforeEach(func() {
			stubNumber = 33425
			stubResourceQuantity = resource.MustParse("25Mi")
		})

		Context("matching and precedence", func() {

			BeforeEach(func() {
				vmi = newVirtualMachine("testvmi", v1.Running)
			})

			type policyInfo struct {
				name                    string
				vmiMatchingLabels       int
				namespaceMatchingLabels int
			}

			DescribeTable("must be done correctly", func(expectedMatchedPolicyName string, policiesToDefine ...policyInfo) {
				policies := make([]migrationsv1.MigrationPolicy, 0)

				for _, info := range policiesToDefine {
					policy := preparePolicyAndVMIWithNSAndVMILabels(vmi, &namespace, info.vmiMatchingLabels, info.namespaceMatchingLabels)
					policy.Name = info.name
					policies = append(policies, *policy)
				}

				policyList := kubecli.NewMinimalMigrationPolicyList(policies...)
				actualMatchedPolicy := matchPolicy(policyList, vmi, &namespace)

				Expect(actualMatchedPolicy).ToNot(BeNil())
				Expect(actualMatchedPolicy.Name).To(Equal(expectedMatchedPolicyName))
			},
				Entry("only one policy should be matched", "one", policyInfo{"one", 1, 4}),
				Entry("most detail policy should be matched", "two",
					policyInfo{"one", 1, 4}, policyInfo{"two", 4, 2}),
				Entry("if two policies are detailed at the same level, matching policy should be the first name in lexicographic order (1)", "aa",
					policyInfo{"aa", 2, 2}, policyInfo{"zz", 2, 2}),
				Entry("if two policies are detailed at the same level, matching policy should be the first name in lexicographic order (2)", "aa",
					policyInfo{"zz", 2, 2}, policyInfo{"aa", 2, 2}),
			)

			It("policy with one non-fitting label should not match", func() {
				const labelKeyFmt = "%s-key-0"

				policy := preparePolicyAndVMIWithNSAndVMILabels(vmi, &namespace, 4, 3)
				_, exists := policy.Spec.Selectors.VirtualMachineInstanceSelector[fmt.Sprintf(labelKeyFmt, policy.Name)]
				Expect(exists).To(BeTrue())

				By("Changing one of the policy's labels to it won't match to VMI")
				policy.Spec.Selectors.VirtualMachineInstanceSelector[fmt.Sprintf(labelKeyFmt, policy.Name)] = "XYZ"
				policyList := kubecli.NewMinimalMigrationPolicyList(*policy)

				matchedPolicy := matchPolicy(policyList, vmi, &namespace)
				Expect(matchedPolicy).To(BeNil())
			})

			It("when no policies exist, MatchPolicy() should return nil", func() {
				policyList := kubecli.NewMinimalMigrationPolicyList()
				matchedPolicy := matchPolicy(policyList, vmi, &namespace)
				Expect(matchedPolicy).To(BeNil())
			})

			It("VMI labels should have precedence over namespace labels", func() {
				numberOfLabels := rand.Intn(5) + 1

				By(fmt.Sprintf("Defining two policies with %d labels, one with VMI labels and one with NS labels", numberOfLabels))
				policyWithNSLabels := preparePolicyAndVMIWithNSAndVMILabels(vmi, &namespace, 0, numberOfLabels)
				policyWithVmiLabels := preparePolicyAndVMIWithNSAndVMILabels(vmi, &namespace, numberOfLabels, 0)

				policyList := kubecli.NewMinimalMigrationPolicyList(*policyWithNSLabels, *policyWithVmiLabels)

				By("Expecting VMI labels policy to be matched")
				matchedPolicy := matchPolicy(policyList, vmi, &namespace)
				Expect(matchedPolicy.Name).To(Equal(policyWithVmiLabels.Name), "policy with VMI labels should match")
			})
		})

		DescribeTable("should override cluster-wide migration configurations when", func(defineMigrationPolicy func(*migrationsv1.MigrationPolicySpec), testResolvedConfig func(*v1.VMIMConfigurationOptions)) {
			By("Initialize VMI and migration")
			vmi = newVirtualMachine("testvmi", v1.Running)
			migration := newMigration("testmigration", vmi.Name, v1.MigrationScheduled)

			targetPod = newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
			targetPod.Spec.NodeName = "node01"
			targetPod.Status.ContainerStatuses = []k8sv1.ContainerStatus{{
				Name: "compute", State: k8sv1.ContainerState{Running: &k8sv1.ContainerStateRunning{}},
			}}

			By("Defining migration policy, matching it to vmi to posting it into the cluster")
			migrationPolicy := generatePolicyAndAlignVMI(vmi)
			defineMigrationPolicy(&migrationPolicy.Spec)

			addMigrationPolicies(*migrationPolicy)
			addMigration(migration)
			addPod(targetPod)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			By("Running the controller")
			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulHandOverPodReason)
			fields := Fields{
				"TargetNode":          Equal("node01"),
				"TargetPod":           Equal(targetPod.Name),
				"SourceNode":          Equal("tefwegwrerg"),
				"MigrationUID":        Equal(types.UID("testmigration")),
				"MigrationPolicyName": Equal(new(migrationPolicy.Name)),
			}
			expectVirtualMachineInstanceMigrationState(vmi.Namespace, vmi.Name, PointTo(MatchFields(IgnoreExtras, fields)))

			By("Validating VirtualMachineMigrationConfig")
			updatedVMI, err := virtClientset.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVMI.Status.MigrationState).ToNot(BeNil())
			Expect(updatedVMI.Status.MigrationState.VMIMConfigurationOptions).ToNot(BeNil())
			testResolvedConfig(updatedVMI.Status.MigrationState.VMIMConfigurationOptions)

			expectVirtualMachineInstanceLabels(vmi.Namespace, vmi.Name,
				HaveKeyWithValue(v1.MigrationTargetNodeNameLabel, "node01"),
				HaveKeyWithValue(fmt.Sprintf("%s-key-0", migrationPolicy.Name), fmt.Sprintf("%s-value-0", migrationPolicy.Name)),
			)
		},
			Entry("allow auto converge",
				func(p *migrationsv1.MigrationPolicySpec) { p.AllowAutoConverge = new(true) },
				func(c *v1.VMIMConfigurationOptions) {
					Expect(*c.AllowAutoConverge).To(BeTrue())
				},
			),
			Entry("deny auto converge",
				func(p *migrationsv1.MigrationPolicySpec) { p.AllowAutoConverge = new(false) },
				func(c *v1.VMIMConfigurationOptions) {
					Expect(*c.AllowAutoConverge).To(BeFalse())
				},
			),
			Entry("set bandwidth per migration",
				func(p *migrationsv1.MigrationPolicySpec) { p.BandwidthPerMigration = &stubResourceQuantity },
				func(c *v1.VMIMConfigurationOptions) {
					Expect(c.BandwidthPerMigration.Equal(stubResourceQuantity)).To(BeTrue())
				},
			),
			Entry("set completion time per GiB",
				func(p *migrationsv1.MigrationPolicySpec) { p.CompletionTimeoutPerGiB = &stubNumber },
				func(c *v1.VMIMConfigurationOptions) {
					Expect(*c.CompletionTimeoutPerGiB).To(Equal(stubNumber))
				},
			),
			Entry("set force migration completion",
				func(p *migrationsv1.MigrationPolicySpec) { p.AllowWorkloadDisruption = new(true) },
				func(c *v1.VMIMConfigurationOptions) {
					Expect(*c.AllowWorkloadDisruption).To(BeTrue())
				},
			),
			Entry("deny post copy",
				func(p *migrationsv1.MigrationPolicySpec) { p.AllowPostCopy = new(false) },
				func(c *v1.VMIMConfigurationOptions) {
					Expect(*c.AllowPostCopy).To(BeFalse())
				},
			),
			Entry("nothing is changed",
				func(p *migrationsv1.MigrationPolicySpec) {},
				func(c *v1.VMIMConfigurationOptions) {},
			),
		)

		Describe("resolveMigrationConfig merge matrix", func() {
			expectResolvedMigrationConfig := func(setup func(*v1.VirtualMachineInstance) *migrationsv1.MigrationPolicy, expectPolicyMatch bool) {
				vmi = newVirtualMachine("testvmi", v1.Running)
				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{}

				if policy := setup(vmi); policy != nil {
					addMigrationPolicies(*policy)
				}

				resolvedConfig, matchedPolicy, err := controller.resolveMigrationConfig(vmi)
				Expect(err).ToNot(HaveOccurred())

				var policySpec *migrationsv1.MigrationPolicySpec
				if expectPolicyMatch {
					Expect(matchedPolicy).ToNot(BeNil())
					policySpec = &matchedPolicy.Spec
				} else {
					Expect(matchedPolicy).To(BeNil())
				}

				expected := migrationsutil.ToVMIMConfigurationOptions(controller.clusterConfig.GetMigrationConfiguration())
				if policySpec != nil {
					expected = applyMigrationPolicySpec(expected, policySpec)
				}
				Expect(resolvedConfig).To(Equal(expected))
			}

			It("uses policy overrides when cluster defaults are unset", func() {
				expectResolvedMigrationConfig(func(vmi *v1.VirtualMachineInstance) *migrationsv1.MigrationPolicy {
					migrationPolicy := generatePolicyAndAlignVMI(vmi)
					migrationPolicy.Spec.CompletionTimeoutPerGiB = new(int64(600))
					migrationPolicy.Spec.AllowPostCopy = new(true)
					return migrationPolicy
				}, true)
			})

			It("uses cluster defaults when no policy matches", func() {
				setConfig(&v1.KubeVirtConfiguration{
					MigrationConfiguration: &v1.MigrationConfiguration{
						AllowAutoConverge: new(true),
						ProgressTimeout:   new(int64(200)),
					},
				})
				expectResolvedMigrationConfig(func(*v1.VirtualMachineInstance) *migrationsv1.MigrationPolicy { return nil }, false)
			})

			It("uses implicit cluster defaults when neither side sets overrides", func() {
				expectResolvedMigrationConfig(func(*v1.VirtualMachineInstance) *migrationsv1.MigrationPolicy { return nil }, false)
			})

			It("merges cluster defaults with policy overrides", func() {
				setConfig(&v1.KubeVirtConfiguration{
					MigrationConfiguration: &v1.MigrationConfiguration{
						AllowAutoConverge: new(false),
						ProgressTimeout:   new(int64(300)),
					},
				})
				expectResolvedMigrationConfig(func(vmi *v1.VirtualMachineInstance) *migrationsv1.MigrationPolicy {
					migrationPolicy := generatePolicyAndAlignVMI(vmi)
					migrationPolicy.Spec.AllowAutoConverge = new(true)
					return migrationPolicy
				}, true)
			})
		})
	})

	Context("Migration of host-model VMI", func() {
		It("should trigger alert when no node supports host-model", func() {
			const nodeName = "testNode"

			By("Defining node (that does not support host model)")
			node := newNode(nodeName)

			By("Defining VMI")
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, nodeName)
			vmi.Spec.Domain.CPU = &v1.CPU{Model: v1.CPUModeHostModel}

			By("Defining migration")
			migration := newMigration("testmigration", vmi.Name, v1.MigrationScheduling)
			migration.Annotations[v1.MigrationUnschedulablePodTimeoutSecondsAnnotation] = "1"

			By("Defining target pod")
			targetPod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)
			if targetPod.Spec.NodeSelector == nil {
				targetPod.Spec.NodeSelector = make(map[string]string)
			}
			targetPod.Spec.NodeSelector[v1.HostModelCPULabel+"fake-model"] = "true"
			if node.Labels == nil {
				node.Labels = make(map[string]string)
			}
			node.Labels[v1.HostModelCPULabel+"other-fake-model"] = "true"
			targetPod.CreationTimestamp = metav1.NewTime(new(metav1.Now()).Time.Add(time.Duration(-defaultUnschedulablePendingTimeoutSeconds) * time.Second))
			targetPod.Status.Conditions = append(targetPod.Status.Conditions, k8sv1.PodCondition{
				Type:   k8sv1.PodScheduled,
				Status: k8sv1.ConditionFalse,
				Reason: k8sv1.PodReasonUnschedulable,
			})

			By("Adding objects to mocked cluster")
			addNode(node)
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addPod(targetPod)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.NoSuitableNodesForHostModelMigration)
			testutils.ExpectEvent(recorder, virtcontroller.MigrationTargetPodUnschedulable)
			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulDeletePodReason)
			expectPodDoesNotExist(vmi.Namespace, string(vmi.UID), string(migration.UID))
		})
	})

	Context("CPU vendor label constraints", func() {
		const nodeName = "testNode"
		const intelVendorLabel = v1.CPUModelVendorLabel + "Intel"
		const amdVendorLabel = v1.CPUModelVendorLabel + "AMD"

		DescribeTable("should add CPU vendor label from source node", func(vendorLabel string) {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, nodeName)
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			node := newNode(nodeName)
			if vendorLabel != "" {
				node.Labels = map[string]string{vendorLabel: "true"}
			}

			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addNode(node)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulCreatePodReason)
			targetPod, err := getTargetPod(kubeClient, vmi.Namespace, vmi.UID, migration.UID)
			Expect(err).ToNot(HaveOccurred())
			Expect(targetPod).ToNot(BeNil())

			if vendorLabel != "" {
				Expect(targetPod.Spec.NodeSelector).To(HaveKeyWithValue(vendorLabel, "true"))
			} else {
				Expect(targetPod.Spec.NodeSelector).NotTo(HaveKey(HavePrefix(v1.CPUModelVendorLabel)))
			}
		},
			Entry("Intel vendor", intelVendorLabel),
			Entry("AMD vendor", amdVendorLabel),
			Entry("no vendor label", ""),
		)

		It("should add CPU vendor label from source node for decentralized migration", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, nodeName)
			migration := newDecentralizedReceiverMigration("testmigration", vmi.Name, v1.MigrationPending)

			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				SourceNode: nodeName,
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					Node:           nodeName,
					SelinuxContext: "none",
					NodeSelectors: map[string]string{
						intelVendorLabel: "true",
					},
				},
			}

			addMigration(migration)
			addVirtualMachineInstance(vmi)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulCreatePodReason)
			pods, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{
				LabelSelector: fmt.Sprintf("%s=%s,%s=%s", v1.MigrationJobLabel, string(migration.UID), v1.CreatedByLabel, string(vmi.UID)),
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(pods.Items).To(HaveLen(1))
			Expect(pods.Items[0].Spec.NodeSelector).To(HaveKeyWithValue(intelVendorLabel, "true"))
		})
	})

	Context("virt-handler version-skew migration guard", func() {
		const nodeName = "testNode"
		const currentHandlerImage = "registry.example.com/kubevirt/virt-handler@sha256:currentcurrentcurrentcurrentcurrentcurrentcurr"
		const outdatedHandlerImage = "registry.example.com/kubevirt/virt-handler@sha256:outdatedoutdatedoutdatedoutdatedoutdatedoutda"
		currentHandlerHash := util.ImageHashLabelValue(currentHandlerImage)
		outdatedHandlerHash := util.ImageHashLabelValue(outdatedHandlerImage)

		// sets Status.TargetDeploymentConfig to report image as desired
		setTargetVirtHandlerImage := func(image string) {
			deploymentConfig, err := json.Marshal(operatorutil.KubeVirtDeploymentConfig{
				VirtHandlerImage: image,
			})
			Expect(err).ToNot(HaveOccurred())
			kv := &v1.KubeVirt{
				Name: "kubevirt", Namespace: "kubevirt",
				Status: v1.KubeVirtStatus{
					TargetDeploymentConfig: string(deploymentConfig),
				},
			}
			config, _, _ := testutils.NewFakeClusterConfigUsingKV(kv)
			controller.clusterConfig = config
		}

		requiredNodeAffinityValues := func(pod *k8sv1.Pod, key string) []string {
			if pod.Spec.Affinity == nil || pod.Spec.Affinity.NodeAffinity == nil ||
				pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
				return nil
			}
			for _, term := range pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
				for _, req := range term.MatchExpressions {
					if req.Key == key && req.Operator == k8sv1.NodeSelectorOpIn {
						return req.Values
					}
				}
			}
			return nil
		}

		DescribeTable("target pod version-skew affinity constraint",
			func(nodeLabelHash string, desiredImageKnown bool, matchAffinityValues gomegaTypes.GomegaMatcher) {
				vmi := newVirtualMachine("testvmi", v1.Running)
				addNodeNameToVMI(vmi, nodeName)
				migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

				node := newNode(nodeName)
				if nodeLabelHash != "" {
					node.Labels = map[string]string{v1.VirtHandlerImageHashLabel: nodeLabelHash}
				}

				if desiredImageKnown {
					setTargetVirtHandlerImage(currentHandlerImage)
				}
				addMigration(migration)
				addVirtualMachineInstance(vmi)
				addPod(newSourcePodForVirtualMachine(vmi))
				addNode(node)

				sanityExecute()

				testutils.ExpectEvent(recorder, virtcontroller.SuccessfulCreatePodReason)
				targetPod, err := getTargetPod(kubeClient, vmi.Namespace, vmi.UID, migration.UID)
				Expect(err).ToNot(HaveOccurred())
				Expect(targetPod).ToNot(BeNil())
				Expect(requiredNodeAffinityValues(targetPod, v1.VirtHandlerImageHashLabel)).To(matchAffinityValues,
					"the version-skew guard's required node affinity values did not match expectations")
			},
			Entry("requires the target to match when the source already runs the desired virt-handler image",
				currentHandlerHash, true, ConsistOf([]string{currentHandlerHash})),
			Entry("does not constrain the target when the source has not yet been updated",
				outdatedHandlerHash, true, BeEmpty()),
			Entry("does not constrain the target when the source node was never labeled (older virt-handler)",
				"", true, BeEmpty()),
			Entry("does not constrain the target when the desired virt-handler image isn't known yet",
				currentHandlerHash, false, BeEmpty()),
		)

		It("should not constrain a decentralized migration target", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			addNodeNameToVMI(vmi, nodeName)
			migration := newDecentralizedReceiverMigration("testmigration", vmi.Name, v1.MigrationPending)

			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				SourceNode: nodeName,
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					Node:           nodeName,
					SelinuxContext: "none",
					NodeSelectors: map[string]string{
						v1.VirtHandlerImageHashLabel: currentHandlerHash,
					},
				},
			}

			setTargetVirtHandlerImage(currentHandlerImage)
			addMigration(migration)
			addVirtualMachineInstance(vmi)

			sanityExecute()

			testutils.ExpectEvent(recorder, virtcontroller.SuccessfulCreatePodReason)
			pods, err := kubeClient.CoreV1().Pods(vmi.Namespace).List(context.Background(), metav1.ListOptions{
				LabelSelector: fmt.Sprintf("%s=%s,%s=%s", v1.MigrationJobLabel, string(migration.UID), v1.CreatedByLabel, string(vmi.UID)),
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(pods.Items).To(HaveLen(1))
			Expect(requiredNodeAffinityValues(&pods.Items[0], v1.VirtHandlerImageHashLabel)).To(BeEmpty())
		})

		It("should return an error if the target deployment config can't be unmarshaled", func() {
			kv := &v1.KubeVirt{
				Name: "kubevirt", Namespace: "kubevirt",
				Status: v1.KubeVirtStatus{
					TargetDeploymentConfig: "{not valid json",
				},
			}
			config, _, _ := testutils.NewFakeClusterConfigUsingKV(kv)
			controller.clusterConfig = config

			_, err := controller.desiredVirtHandlerImageHash()
			Expect(err).To(HaveOccurred())
		})

		It("should AND the requirement onto every existing node-selector term", func() {
			eastTerm := k8sv1.NodeSelectorRequirement{Key: "zone", Operator: k8sv1.NodeSelectorOpIn, Values: []string{"east"}}
			westTerm := k8sv1.NodeSelectorRequirement{Key: "zone", Operator: k8sv1.NodeSelectorOpIn, Values: []string{"west"}}
			pod := &k8sv1.Pod{
				Spec: k8sv1.PodSpec{
					Affinity: &k8sv1.Affinity{
						NodeAffinity: &k8sv1.NodeAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: &k8sv1.NodeSelector{
								NodeSelectorTerms: []k8sv1.NodeSelectorTerm{
									{MatchExpressions: []k8sv1.NodeSelectorRequirement{eastTerm}},
									{MatchExpressions: []k8sv1.NodeSelectorRequirement{westTerm}},
								},
							},
						},
					},
				},
			}
			req := k8sv1.NodeSelectorRequirement{Key: v1.VirtHandlerImageHashLabel, Operator: k8sv1.NodeSelectorOpIn, Values: []string{currentHandlerHash}}

			addRequiredNodeAffinityTerm(pod, req)

			terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			Expect(terms).To(HaveLen(2), "existing terms must not be dropped or merged")
			Expect(terms[0].MatchExpressions).To(ConsistOf(eastTerm, req))
			Expect(terms[1].MatchExpressions).To(ConsistOf(westTerm, req))
		})
	})

	Context("Migration abortion before hand-off to virt-handler", func() {
		var vmi *v1.VirtualMachineInstance
		var migration *v1.VirtualMachineInstanceMigration

		BeforeEach(func() {
			vmi = newVirtualMachine("testvmi", v1.Running)
			migration = newMigration("testmigration", vmi.Name, v1.MigrationPending)
			migration.DeletionTimestamp = new(metav1.Now())

			Expect(controller.isMigrationHandedOff(migration, vmi)).To(BeFalse(), "this test assumes migration was not handed off yet")
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
		})

		It("expect abort condition", func() {
			sanityExecute()
			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			expectMigrationCondition(migration.Namespace, migration.Name, v1.VirtualMachineInstanceMigrationAbortRequested)
		})

		It("expect failure phase", func() {
			sanityExecute()
			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			expectMigrationFailedState(migration.Namespace, migration.Name)
		})

		It("waits for the target PVC creation to be observed before aborting", func() {
			key := virtcontroller.MigrationKey(migration)
			controller.pvcExpectations.ExpectCreations(key, 1)
			sanityExecute()
			expectMigrationPendingState(migration.Namespace, migration.Name)

			controller.pvcExpectations.CreationObserved(key)
			controller.enqueueMigration(migration)
			sanityExecute()
			testutils.ExpectEvent(recorder, virtcontroller.FailedMigrationReason)
			expectMigrationFailedState(migration.Namespace, migration.Name)
		})
	})

	Context("Migration backoff", func() {
		var vmi *v1.VirtualMachineInstance

		DescribeTable("should be applied after an evacuation migration fails", func(ann string) {
			vmi = newVirtualMachine("testvmi", v1.Running)
			failedMigration := newMigration("testmigration", vmi.Name, v1.MigrationFailed)
			pendingMigration := newMigration("testmigration2", vmi.Name, v1.MigrationPending)
			setAnnotation(ann, failedMigration, pendingMigration)

			failedMigration.Status.PhaseTransitionTimestamps = []v1.VirtualMachineInstanceMigrationPhaseTransitionTimestamp{
				{
					Phase:                    v1.MigrationFailed,
					PhaseTransitionTimestamp: failedMigration.CreationTimestamp,
				},
			}
			pendingMigration.CreationTimestamp = metav1.NewTime(failedMigration.CreationTimestamp.Add(time.Second * 1))

			addMigration(pendingMigration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addMigration(failedMigration)

			sanityExecute()

			testutils.ExpectEvent(recorder, "MigrationBackoff")
			expectMigrationPendingState(pendingMigration.Namespace, pendingMigration.Name)
		},
			Entry("with evacuation annotation", v1.EvacuationMigrationAnnotation),
			Entry("with workload update annotation", v1.WorkloadUpdateMigrationAnnotation),
		)

		DescribeTable("should not be applied if it is not an evacuation", func(ann string) {
			vmi = newVirtualMachine("testvmi", v1.Running)
			failedMigration := newMigration("testmigration", vmi.Name, v1.MigrationFailed)
			pendingMigration := newMigration("testmigration2", vmi.Name, v1.MigrationPending)
			setAnnotation(ann, failedMigration)

			failedMigration.Status.PhaseTransitionTimestamps = []v1.VirtualMachineInstanceMigrationPhaseTransitionTimestamp{
				{
					Phase:                    v1.MigrationFailed,
					PhaseTransitionTimestamp: failedMigration.CreationTimestamp,
				},
			}
			pendingMigration.CreationTimestamp = metav1.NewTime(failedMigration.CreationTimestamp.Add(time.Second * 1))

			addNode(newNode(vmi.Status.NodeName))
			addMigration(pendingMigration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addMigration(failedMigration)

			sanityExecute()

			testutils.ExpectEvents(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectPodCreation(vmi.Namespace, vmi.UID, pendingMigration.UID, 1, 0, 0)
		},
			Entry("with evacuation annotation", v1.EvacuationMigrationAnnotation),
			Entry("with workload update annotation", v1.WorkloadUpdateMigrationAnnotation),
		)

		DescribeTable("should be cleared when a migration succeeds", func(ann string) {
			vmi = newVirtualMachine("testvmi", v1.Running)
			failedMigration := newMigration("testmigration", vmi.Name, v1.MigrationFailed)
			successfulMigration := newMigration("testmigration2", vmi.Name, v1.MigrationSucceeded)
			pendingMigration := newMigration("testmigration3", vmi.Name, v1.MigrationPending)
			setAnnotation(ann, failedMigration, pendingMigration, successfulMigration)

			failedMigration.Status.PhaseTransitionTimestamps = []v1.VirtualMachineInstanceMigrationPhaseTransitionTimestamp{
				{
					Phase:                    v1.MigrationFailed,
					PhaseTransitionTimestamp: failedMigration.CreationTimestamp,
				},
			}
			successfulMigration.CreationTimestamp = metav1.NewTime(failedMigration.CreationTimestamp.Add(time.Second * 1))
			pendingMigration.CreationTimestamp = metav1.NewTime(successfulMigration.CreationTimestamp.Add(time.Second * 1))

			addNode(newNode(vmi.Status.NodeName))
			addMigration(pendingMigration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))
			addMigration(failedMigration)
			addMigration(successfulMigration)

			sanityExecute()

			testutils.ExpectEvents(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectPodCreation(vmi.Namespace, vmi.UID, pendingMigration.UID, 1, 0, 0)
		},
			Entry("with evacuation annotation", v1.EvacuationMigrationAnnotation),
			Entry("with workload update annotation", v1.WorkloadUpdateMigrationAnnotation),
		)
	})

	Context("Migration target SELinux level", func() {
		expectTargetPodWithSELinuxLevel := func(namespace string, uid types.UID, migrationUid types.UID, level string) {
			pods, err := kubeClient.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{
				LabelSelector: fmt.Sprintf("%s=%s,%s=%s", v1.MigrationJobLabel, string(migrationUid), v1.CreatedByLabel, string(uid)),
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(pods.Items).To(HaveLen(1))
			Expect(pods.Items[0].Spec.Affinity).ToNot(BeNil())

			if level != "" {
				Expect(pods.Items[0].Spec.SecurityContext.SELinuxOptions.Level).To(Equal(level))
			} else {
				if pods.Items[0].Spec.SecurityContext != nil && pods.Items[0].Spec.SecurityContext.SELinuxOptions != nil {
					Expect(pods.Items[0].Spec.SecurityContext.SELinuxOptions.Level).To(BeEmpty())
				}
			}
		}

		It("should be forced to the SELinux level of the source by default", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Status.SelinuxContext = "system_u:system_r:container_file_t:s0:c1,c2"
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			addNode(newNode(vmi.Status.NodeName))
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			testutils.ExpectEvents(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectPodCreation(vmi.Namespace, vmi.UID, migration.UID, 1, 0, 0)
			expectTargetPodWithSELinuxLevel(vmi.Namespace, vmi.UID, migration.UID, "s0:c1,c2")
		})

		It("should not be forced to the SELinux level of the source if the CR option is set to false", func() {
			setConfig(&v1.KubeVirtConfiguration{
				MigrationConfiguration: &v1.MigrationConfiguration{
					MatchSELinuxLevelOnMigration: new(false),
				},
			})
			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Status.SelinuxContext = "system_u:system_r:container_file_t:s0:c1,c2"
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			addNode(newNode(vmi.Status.NodeName))
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			sanityExecute()

			testutils.ExpectEvents(recorder, virtcontroller.SuccessfulCreatePodReason)
			expectPodCreation(vmi.Namespace, vmi.UID, migration.UID, 1, 0, 0)
			expectTargetPodWithSELinuxLevel(vmi.Namespace, vmi.UID, migration.UID, "")
		})
	})

	Context("Priority queue", func() {
		It("new items should have a priority strictly lower than active and higher than default", func() {
			controller.Queue.Add("default/testmigrationpending")
			item, priority, shutdown := controller.Queue.GetWithPriority()
			Expect(item).To(Equal("default/testmigrationpending"))
			Expect(priority).To(BeNumerically("<", migrationsutil.QueuePriorityRunning))
			Expect(priority).To(BeNumerically(">=", migrationsutil.QueuePriorityDefault))
			Expect(shutdown).To(BeFalse())
		})

		It("should properly re-enqueue pending migrations with the defined priority when no new migration can start", func() {
			By("Creating 1 pending migration. It will be picked up by the call to Execute()")
			vmi := newVirtualMachine("testvmipending", v1.Running)
			migration := newMigration("testmigrationpending", vmi.Name, v1.MigrationPending)
			migration.Spec.Priority = new(v1.PrioritySystemCritical)
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			const migrationNamePrefix = "testmigration%d"
			By("Creating 5 running system maintenance migrations")
			for i := range 5 {
				vmi := newVirtualMachine(fmt.Sprintf("testvmi%d", i), v1.Running)
				migration := newMigration(fmt.Sprintf(migrationNamePrefix, i), vmi.Name, v1.MigrationRunning)
				migration.Spec.Priority = new(v1.PrioritySystemMaintenance)
				pod := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodRunning)
				addMigration(migration)
				addVirtualMachineInstance(vmi)
				addPod(pod)
			}

			By("Executing the controller and expecting the pending migration to have the defined priority")
			controller.Execute()
			runningMigrationsFromQueue := make([]string, 0, 5)
			for range 5 {
				item, priority, shutdown := controller.Queue.GetWithPriority()
				runningMigrationsFromQueue = append(runningMigrationsFromQueue, item)
				Expect(priority).To(Equal(0))
				Expect(shutdown).To(BeFalse())
			}
			Expect(runningMigrationsFromQueue).To(
				ConsistOf(
					fmt.Sprintf("default/"+migrationNamePrefix, 0),
					fmt.Sprintf("default/"+migrationNamePrefix, 1),
					fmt.Sprintf("default/"+migrationNamePrefix, 2),
					fmt.Sprintf("default/"+migrationNamePrefix, 3),
					fmt.Sprintf("default/"+migrationNamePrefix, 4),
				),
			)
			item, priority, shutdown := controller.Queue.GetWithPriority()
			Expect(item).To(Equal("default/testmigrationpending"))
			Expect(priority).To(Equal(migrationsutil.QueuePrioritySystemCritical))
			Expect(shutdown).To(BeFalse())
		})

		It("should re-enqueue with migration priority when pending pod creations exist", func() {
			vmi := newVirtualMachine("testvmipending", v1.Running)
			migration := newMigration("testmigrationpending", vmi.Name, v1.MigrationPending)
			migration.Spec.Priority = new(v1.PriorityUserTriggered)
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			By("Setting up pending pod creation expectations so AllPendingCreations() > 0")
			controller.podExpectations.ExpectCreations("some-other-key", 1)

			controller.Execute()

			item, priority, shutdown := controller.Queue.GetWithPriority()
			Expect(item).To(Equal("default/testmigrationpending"))
			Expect(priority).To(Equal(migrationsutil.QueuePriorityUserTriggered))
			Expect(shutdown).To(BeFalse())
		})

		It("should re-enqueue with migration priority when multiple active pods exist for VMI", func() {
			vmi := newVirtualMachine("testvmipending", v1.Running)
			migration := newMigration("testmigrationpending", vmi.Name, v1.MigrationPending)
			migration.Spec.Priority = new(v1.PrioritySystemMaintenance)

			pod1 := newTargetPodForVirtualMachine(vmi, migration, k8sv1.PodPending)
			pod1.Labels[v1.MigrationJobLabel] = "some-other-job"
			addPod(pod1)
			addMigration(migration)
			addVirtualMachineInstance(vmi)
			addPod(newSourcePodForVirtualMachine(vmi))

			controller.Execute()

			item, priority, shutdown := controller.Queue.GetWithPriority()
			Expect(item).To(Equal("default/testmigrationpending"))
			Expect(priority).To(Equal(migrationsutil.QueuePrioritySystemMaintenance))
			Expect(shutdown).To(BeFalse())
		})

		It("should get items in order based on priority", func() {

			const (
				runningMigNamePrefix       = "testmigration%d"
				userTriggeredMigNamePrefix = "test-user-migration-%d"
				criticalMigNamePrefix      = "test-crit-migration-%d"
				defaultMigNamePrefix       = "test-noprio-migration-%d"
				maintenanceMigNamePrefix   = "test-maint-migration-%d"
			)

			By("Creating 5 running system critical migrations")
			for i := range 5 {
				vmi := newVirtualMachine(fmt.Sprintf("testvmi%d", i), v1.Running)
				migration := newMigration(fmt.Sprintf(runningMigNamePrefix, i), vmi.Name, v1.MigrationRunning)
				migration.Spec.Priority = new(v1.PrioritySystemCritical)
				controller.enqueueMigration(migration)
			}

			By("Creating 5 critical, 5 maintenance, 5 user triggered and 5 non-defined priority migrations")
			for i := range 5 {
				vmi := newVirtualMachine(fmt.Sprintf("testvmi-user-%d", i), v1.Running)
				migration := newMigration(fmt.Sprintf(userTriggeredMigNamePrefix, i), vmi.Name, v1.MigrationPending)
				migration.Spec.Priority = new(v1.PriorityUserTriggered)
				controller.enqueueMigration(migration)

				vmi = newVirtualMachine(fmt.Sprintf("testvmi-crit-%d", i), v1.Running)
				migration = newMigration(fmt.Sprintf(criticalMigNamePrefix, i), vmi.Name, v1.MigrationPending)
				migration.Spec.Priority = new(v1.PrioritySystemCritical)
				controller.enqueueMigration(migration)

				vmi = newVirtualMachine(fmt.Sprintf("testvmi-noprio-%d", i), v1.Running)
				migration = newMigration(fmt.Sprintf(defaultMigNamePrefix, i), vmi.Name, v1.MigrationPending)
				controller.enqueueMigration(migration)

				vmi = newVirtualMachine(fmt.Sprintf("testvmi-maint-%d", i), v1.Running)
				migration = newMigration(fmt.Sprintf(maintenanceMigNamePrefix, i), vmi.Name, v1.MigrationPending)
				migration.Spec.Priority = new(v1.PrioritySystemMaintenance)
				controller.enqueueMigration(migration)
			}

			Eventually(func() int {
				return controller.Queue.Len()
			}, 2*time.Second, 20*time.Millisecond).Should(Equal(25))
			runningMigrationsFromQueue := make([]string, 0, 5)
			for range 5 {
				item, priority, shutdown := controller.Queue.GetWithPriority()
				runningMigrationsFromQueue = append(runningMigrationsFromQueue, item)
				Expect(priority).To(Equal(migrationsutil.QueuePriorityRunning))
				Expect(shutdown).To(BeFalse())
			}
			Expect(runningMigrationsFromQueue).To(
				ConsistOf(
					fmt.Sprintf("default/"+runningMigNamePrefix, 0),
					fmt.Sprintf("default/"+runningMigNamePrefix, 1),
					fmt.Sprintf("default/"+runningMigNamePrefix, 2),
					fmt.Sprintf("default/"+runningMigNamePrefix, 3),
					fmt.Sprintf("default/"+runningMigNamePrefix, 4),
				),
			)

			criticalMigrationsFromQueue := make([]string, 0, 5)
			for range 5 {
				item, priority, shutdown := controller.Queue.GetWithPriority()
				criticalMigrationsFromQueue = append(criticalMigrationsFromQueue, item)
				Expect(priority).To(Equal(migrationsutil.QueuePrioritySystemCritical))
				Expect(shutdown).To(BeFalse())
			}
			Expect(criticalMigrationsFromQueue).To(
				ConsistOf(
					fmt.Sprintf("default/"+criticalMigNamePrefix, 0),
					fmt.Sprintf("default/"+criticalMigNamePrefix, 1),
					fmt.Sprintf("default/"+criticalMigNamePrefix, 2),
					fmt.Sprintf("default/"+criticalMigNamePrefix, 3),
					fmt.Sprintf("default/"+criticalMigNamePrefix, 4),
				),
			)

			userMigrationsFromQueue := make([]string, 0, 5)
			for range 5 {
				item, priority, shutdown := controller.Queue.GetWithPriority()
				userMigrationsFromQueue = append(userMigrationsFromQueue, item)
				Expect(priority).To(Equal(migrationsutil.QueuePriorityUserTriggered))
				Expect(shutdown).To(BeFalse())
			}
			Expect(userMigrationsFromQueue).To(
				ConsistOf(
					fmt.Sprintf("default/"+userTriggeredMigNamePrefix, 0),
					fmt.Sprintf("default/"+userTriggeredMigNamePrefix, 1),
					fmt.Sprintf("default/"+userTriggeredMigNamePrefix, 2),
					fmt.Sprintf("default/"+userTriggeredMigNamePrefix, 3),
					fmt.Sprintf("default/"+userTriggeredMigNamePrefix, 4),
				),
			)

			maintenanceMigrationsFromQueue := make([]string, 0, 5)
			for range 5 {
				item, priority, shutdown := controller.Queue.GetWithPriority()
				maintenanceMigrationsFromQueue = append(maintenanceMigrationsFromQueue, item)
				Expect(priority).To(Equal(migrationsutil.QueuePrioritySystemMaintenance))
				Expect(shutdown).To(BeFalse())
			}
			Expect(maintenanceMigrationsFromQueue).To(
				ConsistOf(
					fmt.Sprintf("default/"+maintenanceMigNamePrefix, 0),
					fmt.Sprintf("default/"+maintenanceMigNamePrefix, 1),
					fmt.Sprintf("default/"+maintenanceMigNamePrefix, 2),
					fmt.Sprintf("default/"+maintenanceMigNamePrefix, 3),
					fmt.Sprintf("default/"+maintenanceMigNamePrefix, 4),
				),
			)

			defaultMigrationsFromQueue := make([]string, 0, 5)
			for range 5 {
				item, priority, shutdown := controller.Queue.GetWithPriority()
				defaultMigrationsFromQueue = append(defaultMigrationsFromQueue, item)
				Expect(priority).To(Equal(migrationsutil.QueuePriorityDefault))
				Expect(shutdown).To(BeFalse())
			}
			Expect(defaultMigrationsFromQueue).To(
				ConsistOf(
					fmt.Sprintf("default/"+defaultMigNamePrefix, 0),
					fmt.Sprintf("default/"+defaultMigNamePrefix, 1),
					fmt.Sprintf("default/"+defaultMigNamePrefix, 2),
					fmt.Sprintf("default/"+defaultMigNamePrefix, 3),
					fmt.Sprintf("default/"+defaultMigNamePrefix, 4),
				),
			)
		})
	})

	Context("handleBackendStorage decentralized migrations", func() {
		setupVMStateStorageClass := func() {
			sc := &storagev1.StorageClass{
				Name: "testsc123",
			}
			sp := &cdiv1.StorageProfile{
				Name: sc.Name,
				Spec: cdiv1.StorageProfileSpec{
					ClaimPropertySets: []cdiv1.ClaimPropertySet{
						{AccessModes: []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteOnce}, VolumeMode: new(k8sv1.PersistentVolumeFilesystem)},
					},
				},
				Status: cdiv1.StorageProfileStatus{
					StorageClass: new(sc.Name),
					ClaimPropertySets: []cdiv1.ClaimPropertySet{
						{AccessModes: []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteOnce}, VolumeMode: new(k8sv1.PersistentVolumeFilesystem)},
					},
				},
			}
			Expect(controller.storageClassStore.Add(sc)).To(Succeed())
			Expect(controller.storageProfileStore.Add(sp)).To(Succeed())
			setConfig(&v1.KubeVirtConfiguration{
				VMStateStorageClass: "testsc123",
			})
		}

		It("should not require source backend PVC on decentralized target VMI waiting for sync", func() {
			setupVMStateStorageClass()
			vmi := newReceiverVirtualMachine("testvmi", v1.WaitingForSync, "testmigration")
			vmi.Spec.Domain.Devices.TPM = &v1.TPMDevice{Persistent: new(true)}
			vmi.Spec.Domain.Firmware = &v1.Firmware{
				Bootloader: &v1.Bootloader{
					EFI: &v1.EFI{Persistent: new(true)},
				},
			}
			migration := newDecentralizedReceiverMigration("testmigration", vmi.Name, v1.MigrationPending)

			err := controller.handleBackendStorage(migration, vmi)
			Expect(err).ToNot(HaveOccurred())
			Expect(migration.Status.MigrationState.SourcePersistentStatePVCName).To(BeEmpty())

			pvcs, listErr := kubeClient.CoreV1().PersistentVolumeClaims(vmi.Namespace).List(context.Background(), metav1.ListOptions{})
			Expect(listErr).ToNot(HaveOccurred())
			Expect(pvcs.Items).ToNot(BeEmpty())
		})

		It("should require source backend PVC for local migration", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Spec.Domain.Devices.TPM = &v1.TPMDevice{Persistent: new(true)}
			migration := newMigration("testmigration", vmi.Name, v1.MigrationPending)

			err := controller.handleBackendStorage(migration, vmi)
			Expect(err).To(MatchError(ContainSubstring("no backend-storage PVC found")))
		})

		It("should require source backend PVC for decentralized source migration", func() {
			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Spec.Domain.Devices.TPM = &v1.TPMDevice{Persistent: new(true)}
			migration := newDecentralizedSenderMigration("testmigration", vmi.Name, v1.MigrationPending)

			err := controller.handleBackendStorage(migration, vmi)
			Expect(err).To(MatchError(ContainSubstring("no backend-storage PVC found")))
			Expect(migration.Status.MigrationState.SourcePersistentStatePVCName).To(BeEmpty())
		})

		It("should set SourcePersistentStatePVCName for decentralized source migration when source PVC exists", func() {
			const sourcePVCName = "source-backend-pvc"
			vmi := newVirtualMachine("testvmi", v1.Running)
			vmi.Spec.Domain.Devices.TPM = &v1.TPMDevice{Persistent: new(true)}
			setBackendStorageVolumeStatus(vmi, sourcePVCName)
			migration := newDecentralizedSenderMigration("testmigration", vmi.Name, v1.MigrationPending)
			migration.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetPersistentStatePVCName: "existing-target-pvc",
			}

			err := controller.handleBackendStorage(migration, vmi)
			Expect(err).ToNot(HaveOccurred())
			Expect(migration.Status.MigrationState.SourcePersistentStatePVCName).To(Equal(sourcePVCName))
		})

		It("should set SourcePersistentStatePVCName on decentralized target when previous migration completed", func() {
			const sourcePVCName = "handoff-backend-pvc"
			vmi := newReceiverVirtualMachine("testvmi", v1.Running, "testmigration")
			vmi.Spec.Domain.Devices.TPM = &v1.TPMDevice{Persistent: new(true)}
			setBackendStorageVolumeStatus(vmi, sourcePVCName)
			vmi.Status.MigrationState.Completed = true
			migration := newDecentralizedReceiverMigration("testmigration", vmi.Name, v1.MigrationPending)
			migration.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetPersistentStatePVCName: "existing-target-pvc",
			}

			err := controller.handleBackendStorage(migration, vmi)
			Expect(err).ToNot(HaveOccurred())
			Expect(migration.Status.MigrationState.SourcePersistentStatePVCName).To(Equal(sourcePVCName))
		})
	})

	Context("Decentralized migration condition", func() {
		var (
			conditionManager *virtcontroller.VirtualMachineInstanceMigrationConditionManager
			vmi              *v1.VirtualMachineInstance
			migration        *v1.VirtualMachineInstanceMigration
		)

		BeforeEach(func() {
			conditionManager = virtcontroller.NewVirtualMachineInstanceMigrationConditionManager()
			vmi = newVirtualMachine("testvmi", v1.Running)
			migration = newMigration("testmigration", vmi.Name, v1.MigrationPending)
		})
		It("should set, update, and remove VirtualMachineInstanceDecentralizedMigrationBlocked condition on migration when VMI condition is added and removed", func() {
			// Set the condition on VMI
			vmi.Status.Conditions = append(vmi.Status.Conditions,
				v1.VirtualMachineInstanceCondition{
					Type:          v1.VirtualMachineInstanceDecentralizedLiveMigrationFailure,
					Status:        k8sv1.ConditionTrue,
					Reason:        "TestReason",
					Message:       "Test message",
					LastProbeTime: metav1.Now(),
				})

			updateDecentralizedMigrationCondition(vmi, migration, conditionManager)

			// Verify the condition is set on the migration
			conditionManager := virtcontroller.NewVirtualMachineInstanceMigrationConditionManager()
			foundCondition := conditionManager.GetCondition(migration, v1.VirtualMachineInstanceDecentralizedMigrationBlocked)
			// Verify the condition details match
			Expect(foundCondition).ToNot(BeNil())
			Expect(foundCondition.Reason).To(Equal("TestReason"))
			Expect(foundCondition.Message).To(Equal("Test message"))
			Expect(foundCondition.Status).To(Equal(k8sv1.ConditionTrue))

			// Update the VMI condition with different reason and message
			vmiConditionManager := virtcontroller.NewVirtualMachineInstanceConditionManager()
			vmiConditionManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
				Type:          v1.VirtualMachineInstanceDecentralizedLiveMigrationFailure,
				Status:        k8sv1.ConditionTrue,
				Reason:        "UpdatedReason",
				Message:       "Updated message",
				LastProbeTime: metav1.Now(),
			})
			updateDecentralizedMigrationCondition(vmi, migration, conditionManager)
			// Verify the condition is set on the migration
			conditionManager = virtcontroller.NewVirtualMachineInstanceMigrationConditionManager()
			foundCondition = conditionManager.GetCondition(migration, v1.VirtualMachineInstanceDecentralizedMigrationBlocked)
			// Verify the condition details match
			Expect(foundCondition).ToNot(BeNil())
			Expect(foundCondition.Reason).To(Equal("UpdatedReason"))
			Expect(foundCondition.Message).To(Equal("Updated message"))
			Expect(foundCondition.Status).To(Equal(k8sv1.ConditionTrue))

			// Remove the VMI condition
			vmiConditionManager = virtcontroller.NewVirtualMachineInstanceConditionManager()
			vmiConditionManager.RemoveCondition(vmi, v1.VirtualMachineInstanceDecentralizedLiveMigrationFailure)
			updateDecentralizedMigrationCondition(vmi, migration, conditionManager)

			// Verify the condition is removed from the migration
			Expect(conditionManager.HasCondition(migration, v1.VirtualMachineInstanceDecentralizedMigrationBlocked)).To(BeFalse(), "Condition should be removed when VMI condition is removed")
		})

		It("should not set VirtualMachineInstanceDecentralizedMigrationBlocked condition on migration when VMI does not have the condition", func() {
			updateDecentralizedMigrationCondition(vmi, migration, conditionManager)

			// Verify the condition is not set on the migration
			conditionManager := virtcontroller.NewVirtualMachineInstanceMigrationConditionManager()
			Expect(conditionManager.HasCondition(migration, v1.VirtualMachineInstanceDecentralizedMigrationBlocked)).To(BeFalse(), "Condition should not be set when VMI does not have the condition")
		})
	})
})

func newMigration(name string, vmiName string, phase v1.VirtualMachineInstanceMigrationPhase) *v1.VirtualMachineInstanceMigration {

	migration := &v1.VirtualMachineInstanceMigration{
		Name:      name,
		Namespace: k8sv1.NamespaceDefault,
		Annotations: map[string]string{
			v1.ControllerAPILatestVersionObservedAnnotation:  v1.ApiLatestVersion,
			v1.ControllerAPIStorageVersionObservedAnnotation: v1.ApiStorageVersion,
		},
		CreationTimestamp: metav1.Now(),
		Spec: v1.VirtualMachineInstanceMigrationSpec{
			VMIName: vmiName,
		},
	}
	migration.TypeMeta = metav1.TypeMeta{
		APIVersion: v1.GroupVersion.String(),
		Kind:       "VirtualMachineInstanceMigration",
	}
	migration.UID = types.UID(name)
	migration.Status.Phase = phase
	return migration
}

func newDecentralizedReceiverMigration(name string, vmiName string, phase v1.VirtualMachineInstanceMigrationPhase) *v1.VirtualMachineInstanceMigration {
	migration := newMigration(name, vmiName, phase)
	migration.Spec.Receive = &v1.VirtualMachineInstanceMigrationTarget{
		MigrationID: vmiName,
	}
	return migration
}

func newDecentralizedSenderMigration(name string, vmiName string, phase v1.VirtualMachineInstanceMigrationPhase) *v1.VirtualMachineInstanceMigration {
	migration := newMigration(name, vmiName, phase)
	migration.Spec.SendTo = &v1.VirtualMachineInstanceMigrationSource{
		MigrationID: "remote-migration-id",
		ConnectURL:  "10.0.0.1:9185",
	}
	return migration
}

func setBackendStorageVolumeStatus(vmi *v1.VirtualMachineInstance, claimName string) {
	vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, v1.VolumeStatus{
		Name: backendstorage.VolumeName,
		PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
			ClaimName: claimName,
		},
	})
}

func newMigrationWithAddedNodeSelector(name string, vmiName string, phase v1.VirtualMachineInstanceMigrationPhase, addedNodeSelector map[string]string) *v1.VirtualMachineInstanceMigration {
	migration := newMigration(name, vmiName, phase)
	migration.Spec.AddedNodeSelector = addedNodeSelector
	return migration
}

func newVirtualMachine(name string, phase v1.VirtualMachineInstancePhase) *v1.VirtualMachineInstance {
	vmi := api.NewMinimalVMI(name)
	vmi.UID = types.UID(name)
	vmi.Status.Phase = phase
	vmi.Status.NodeName = "tefwegwrerg"
	vmi.Status.SelinuxContext = "system_u:object_r:container_file_t:s0:c1,c2"
	vmi.ObjectMeta.Labels = make(map[string]string)
	// This would be set by mutation webhook
	vmi.Status.RuntimeUser = 107
	vmi.ObjectMeta.Annotations = map[string]string{
		v1.DeprecatedNonRootVMIAnnotation: "true",
	}
	return vmi
}

func newReceiverVirtualMachine(name string, phase v1.VirtualMachineInstancePhase, migrationUID string) *v1.VirtualMachineInstance {
	vmi := newVirtualMachine(name, phase)
	vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
		TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
			MigrationUID: types.UID(migrationUID),
		},
		SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
			Node:           "testnode",
			SelinuxContext: "none",
		},
	}
	return vmi
}

func addNodeNameToVMI(vmi *v1.VirtualMachineInstance, nodeName string) {
	vmi.Status.NodeName = nodeName
	vmi.Labels[v1.NodeNameLabel] = nodeName
}

func newVirtualMachineWithHotplugVolume(name string, phase v1.VirtualMachineInstancePhase) *v1.VirtualMachineInstance {
	vmi := newVirtualMachine(name, phase)
	vmi.Status.VolumeStatus = []v1.VolumeStatus{
		{
			HotplugVolume: &v1.HotplugVolumeStatus{},
		},
	}
	return vmi
}

func newSourcePodForVirtualMachine(vmi *v1.VirtualMachineInstance) *k8sv1.Pod {
	return &k8sv1.Pod{
		Name:      rand.String(10),
		Namespace: vmi.Namespace,
		Labels: map[string]string{
			v1.AppLabel:       "virt-launcher",
			v1.CreatedByLabel: string(vmi.UID),
		},
		Annotations: map[string]string{
			v1.DomainAnnotation: vmi.Name,
		},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(vmi, v1.VirtualMachineInstanceGroupVersionKind)},
		Status: k8sv1.PodStatus{
			Phase: k8sv1.PodRunning,
			ContainerStatuses: []k8sv1.ContainerStatus{
				{Ready: true, Name: "test"},
			},
		},
		Spec: k8sv1.PodSpec{
			NodeName: vmi.Status.NodeName,
			Volumes:  []k8sv1.Volume{},
		},
	}
}

func newTargetPodForVirtualMachine(vmi *v1.VirtualMachineInstance, migration *v1.VirtualMachineInstanceMigration, phase k8sv1.PodPhase) *k8sv1.Pod {
	return &k8sv1.Pod{
		Name:      rand.String(10),
		Namespace: vmi.Namespace,
		Labels: map[string]string{
			v1.AppLabel:          "virt-launcher",
			v1.CreatedByLabel:    string(vmi.UID),
			v1.MigrationJobLabel: string(migration.UID),
		},
		Annotations: map[string]string{
			v1.DomainAnnotation:           vmi.Name,
			v1.MigrationJobNameAnnotation: migration.Name,
		},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(vmi, v1.VirtualMachineInstanceGroupVersionKind)},
		Status: k8sv1.PodStatus{
			Phase: phase,
			ContainerStatuses: []k8sv1.ContainerStatus{
				{Ready: true, Name: "test"},
			},
		},
	}
}

func newAttachmentPodForVirtualMachine(ownerPod *k8sv1.Pod, migration *v1.VirtualMachineInstanceMigration, phase k8sv1.PodPhase) *k8sv1.Pod {
	return &k8sv1.Pod{
		Name:      rand.String(10),
		Namespace: ownerPod.Namespace,
		UID:       "test-uid",
		Labels: map[string]string{
			v1.AppLabel:          "hotplug-disk",
			v1.MigrationJobLabel: string(migration.UID),
		},
		Annotations: map[string]string{
			v1.MigrationJobNameAnnotation: migration.Name,
		},
		OwnerReferences: []metav1.OwnerReference{
			*metav1.NewControllerRef(ownerPod, schema.GroupVersionKind{
				Group:   k8sv1.SchemeGroupVersion.Group,
				Version: k8sv1.SchemeGroupVersion.Version,
				Kind:    "Pod",
			}),
		},
		Status: k8sv1.PodStatus{
			Phase: phase,
			ContainerStatuses: []k8sv1.ContainerStatus{
				{Ready: true, Name: "test"},
			},
		},
	}
}

func newNode(name string) *k8sv1.Node {
	node := &k8sv1.Node{
		Name:       name,
		Kind:       "Node",
		APIVersion: v1.GroupVersion.String(),
	}

	node.Status.Phase = k8sv1.NodeRunning

	return node
}

func preparePolicyAndVMIWithNSAndVMILabels(vmi *v1.VirtualMachineInstance, namespace *k8sv1.Namespace, matchingVmiLabels, matchingNSLabels int) *migrationsv1.MigrationPolicy {
	ExpectWithOffset(1, vmi).ToNot(BeNil())
	if matchingNSLabels > 0 {
		ExpectWithOffset(1, namespace).ToNot(BeNil())
	}

	policyName := fmt.Sprintf("testpolicy-%s", rand.String(5))
	policy := kubecli.NewMinimalMigrationPolicy(policyName)

	if policy.Labels == nil {
		policy.Labels = map[string]string{}
	}

	var namespaceLabels map[string]string
	if namespace != nil {
		if namespace.Labels == nil {
			namespace.Labels = make(map[string]string)
		}

		namespaceLabels = namespace.Labels
	}

	if vmi.Labels == nil {
		vmi.Labels = make(map[string]string)
	}

	if policy.Spec.Selectors == nil {
		policy.Spec.Selectors = &migrationsv1.Selectors{
			VirtualMachineInstanceSelector: migrationsv1.LabelSelector{},
			NamespaceSelector:              migrationsv1.LabelSelector{},
		}
	} else if policy.Spec.Selectors.VirtualMachineInstanceSelector == nil {
		policy.Spec.Selectors.VirtualMachineInstanceSelector = migrationsv1.LabelSelector{}
	} else if policy.Spec.Selectors.NamespaceSelector == nil {
		policy.Spec.Selectors.NamespaceSelector = migrationsv1.LabelSelector{}
	}

	labelKeyPattern := policyName + "-key-%d"
	labelValuePattern := policyName + "-value-%d"

	applyLabels := func(policyLabels, vmiOrNSLabels map[string]string, labelCount int) {
		for i := range labelCount {
			labelKey := fmt.Sprintf(labelKeyPattern, i)
			labelValue := fmt.Sprintf(labelValuePattern, i)

			vmiOrNSLabels[labelKey] = labelValue
			policyLabels[labelKey] = labelValue
		}
	}

	applyLabels(policy.Spec.Selectors.VirtualMachineInstanceSelector, vmi.Labels, matchingVmiLabels)

	if namespace != nil {
		applyLabels(policy.Spec.Selectors.NamespaceSelector, namespaceLabels, matchingNSLabels)
		namespace.Labels = namespaceLabels
	}

	return policy
}

func generatePolicyAndAlignVMI(vmi *v1.VirtualMachineInstance) *migrationsv1.MigrationPolicy {
	return preparePolicyAndVMIWithNSAndVMILabels(vmi, nil, 1, 0)
}

func setAnnotation(annotation string, migrations ...*v1.VirtualMachineInstanceMigration) {
	for _, m := range migrations {
		var key string
		if annotation == v1.EvacuationMigrationAnnotation {
			key = m.Name
		}
		if m.Annotations == nil {
			m.Annotations = map[string]string{
				annotation: key,
			}
		} else {
			m.Annotations[annotation] = key
		}
	}
}

func getTargetPod(c *fake.Clientset, namespace string, uid types.UID, migrationUid types.UID) (*k8sv1.Pod, error) {
	pods, err := c.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s,%s=%s", v1.MigrationJobLabel, string(migrationUid), v1.CreatedByLabel, string(uid)),
	})
	if err != nil {
		return nil, err
	}
	if len(pods.Items) == 1 {
		return &pods.Items[0], nil
	}
	return nil, errors.New("failed identifying target pod")
}

type stubNetworkAnnotationsGenerator struct {
	annotations map[string]string
}

func (s stubNetworkAnnotationsGenerator) GenerateFromActivePod(_ *v1.VirtualMachineInstance, _ *k8sv1.Pod) map[string]string {
	return s.annotations
}
