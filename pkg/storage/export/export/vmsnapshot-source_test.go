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
package export

import (
	"context"
	"fmt"
	"time"

	vsv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	routev1 "github.com/openshift/api/route/v1"
	"go.uber.org/mock/gomock"

	appsv1 "k8s.io/api/apps/v1"
	k8sv1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	backupv1 "kubevirt.io/api/backup/v1beta1"
	virtv1 "kubevirt.io/api/core/v1"
	exportv1 "kubevirt.io/api/export/v1"
	instancetypev1beta1 "kubevirt.io/api/instancetype/v1beta1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
	"kubevirt.io/client-go/kubecli"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"kubevirt.io/kubevirt/pkg/certificates/bootstrap"
	virtcontroller "kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/pointer"
	backendstorage "kubevirt.io/kubevirt/pkg/storage/backend-storage"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/virt-controller/services"
	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components"
)

const (
	testVmsnapshotName     = "test-vmsnapshot"
	testVolumesnapshotName = "test-snapshot"
)

var _ = Describe("VMSnapshot source", func() {
	var (
		ctrl                        *gomock.Controller
		controller                  *VMExportController
		recorder                    *record.FakeRecorder
		pvcInformer                 cache.SharedIndexInformer
		podInformer                 cache.SharedIndexInformer
		cmInformer                  cache.SharedIndexInformer
		vmExportInformer            cache.SharedIndexInformer
		serviceInformer             cache.SharedIndexInformer
		dvInformer                  cache.SharedIndexInformer
		vmSnapshotInformer          cache.SharedIndexInformer
		vmSnapshotContentInformer   cache.SharedIndexInformer
		secretInformer              cache.SharedIndexInformer
		vmInformer                  cache.SharedIndexInformer
		vmiInformer                 cache.SharedIndexInformer
		kvInformer                  cache.SharedIndexInformer
		crdInformer                 cache.SharedIndexInformer
		instancetypeInformer        cache.SharedIndexInformer
		clusterInstancetypeInformer cache.SharedIndexInformer
		preferenceInformer          cache.SharedIndexInformer
		clusterPreferenceInformer   cache.SharedIndexInformer
		controllerRevisionInformer  cache.SharedIndexInformer
		vmBackupInformer            cache.SharedIndexInformer
		vmBackupTrackerInformer     cache.SharedIndexInformer
		rqInformer                  cache.SharedIndexInformer
		nsInformer                  cache.SharedIndexInformer
		k8sClient                   *k8sfake.Clientset
		vmExportClient              *kubevirtfake.Clientset
		fakeVolumeSnapshotProvider  *MockVolumeSnapshotProvider
		fakeCertManager             *bootstrap.MockCertificateManager
		mockVMExportQueue           *testutils.MockWorkQueue[string]
		routeCache                  cache.Store
		ingressCache                cache.Store
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		var err error
		Expect(err).ToNot(HaveOccurred())
		virtClient := kubecli.NewMockKubevirtClient(ctrl)
		pvcInformer, _ = testutils.NewFakeInformerFor(&k8sv1.PersistentVolumeClaim{})
		podInformer, _ = testutils.NewFakeInformerFor(&k8sv1.Pod{})
		cmInformer, _ = testutils.NewFakeInformerFor(&k8sv1.ConfigMap{})
		serviceInformer, _ = testutils.NewFakeInformerFor(&k8sv1.Service{})
		vmExportInformer, _ = testutils.NewFakeInformerWithIndexersFor(&exportv1.VirtualMachineExport{}, virtcontroller.GetVirtualMachineExportInformerIndexers())
		dvInformer, _ = testutils.NewFakeInformerFor(&cdiv1.DataVolume{})
		vmSnapshotInformer, _ = testutils.NewFakeInformerFor(&snapshotv1.VirtualMachineSnapshot{})
		vmSnapshotContentInformer, _ = testutils.NewFakeInformerFor(&snapshotv1.VirtualMachineSnapshotContent{})
		vmInformer, _ = testutils.NewFakeInformerFor(&virtv1.VirtualMachine{})
		vmiInformer, _ = testutils.NewFakeInformerFor(&virtv1.VirtualMachineInstance{})
		routeInformer, _ := testutils.NewFakeInformerFor(&routev1.Route{})
		routeCache = routeInformer.GetStore()
		ingressInformer, _ := testutils.NewFakeInformerFor(&networkingv1.Ingress{})
		ingressCache = ingressInformer.GetStore()
		secretInformer, _ = testutils.NewFakeInformerFor(&k8sv1.Secret{})
		kvInformer, _ = testutils.NewFakeInformerFor(&virtv1.KubeVirt{})
		crdInformer, _ = testutils.NewFakeInformerFor(&extv1.CustomResourceDefinition{})
		instancetypeInformer, _ = testutils.NewFakeInformerFor(&instancetypev1beta1.VirtualMachineInstancetype{})
		clusterInstancetypeInformer, _ = testutils.NewFakeInformerFor(&instancetypev1beta1.VirtualMachineClusterInstancetype{})
		preferenceInformer, _ = testutils.NewFakeInformerFor(&instancetypev1beta1.VirtualMachinePreference{})
		clusterPreferenceInformer, _ = testutils.NewFakeInformerFor(&instancetypev1beta1.VirtualMachineClusterPreference{})
		controllerRevisionInformer, _ = testutils.NewFakeInformerFor(&appsv1.ControllerRevision{})
		vmBackupInformer, _ = testutils.NewFakeInformerFor(&backupv1.VirtualMachineBackup{})
		vmBackupTrackerInformer, _ = testutils.NewFakeInformerFor(&backupv1.VirtualMachineBackupTracker{})
		rqInformer, _ = testutils.NewFakeInformerFor(&k8sv1.ResourceQuota{})
		nsInformer, _ = testutils.NewFakeInformerFor(&k8sv1.Namespace{})
		fakeVolumeSnapshotProvider = &MockVolumeSnapshotProvider{
			volumeSnapshots: []*vsv1.VolumeSnapshot{},
		}
		fakeCertManager, err = bootstrap.NewMockCertificateManager()
		Expect(err).ToNot(HaveOccurred())

		config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&virtv1.KubeVirtConfiguration{})
		k8sClient = k8sfake.NewSimpleClientset()
		vmExportClient = kubevirtfake.NewSimpleClientset()
		recorder = record.NewFakeRecorder(100)

		virtClient.EXPECT().CoreV1().Return(k8sClient.CoreV1()).AnyTimes()
		virtClient.EXPECT().VirtualMachineExport(testNamespace).
			Return(vmExportClient.ExportV1().VirtualMachineExports(testNamespace)).AnyTimes()

		controller = &VMExportController{
			VirtClient:                  virtClient,
			K8sClient:                   k8sClient,
			Recorder:                    recorder,
			PVCInformer:                 pvcInformer,
			PodInformer:                 podInformer,
			ConfigMapInformer:           cmInformer,
			VMExportInformer:            vmExportInformer,
			ServiceInformer:             serviceInformer,
			DataVolumeInformer:          dvInformer,
			KubevirtNamespace:           "kubevirt",
			ManifestRenderer:            services.NewTemplateService("a", 240, "b", "c", "d", "e", "f", pvcInformer.GetStore(), virtClient, k8sClient, config, qemuGid, "g", rqInformer.GetStore(), nsInformer.GetStore()),
			caCertManager:               fakeCertManager,
			RouteCache:                  routeCache,
			IngressCache:                ingressCache,
			RouteConfigMapInformer:      cmInformer,
			SecretInformer:              secretInformer,
			VMSnapshotInformer:          vmSnapshotInformer,
			VMSnapshotContentInformer:   vmSnapshotContentInformer,
			VolumeSnapshotProvider:      fakeVolumeSnapshotProvider,
			VMInformer:                  vmInformer,
			VMIInformer:                 vmiInformer,
			CRDInformer:                 crdInformer,
			KubeVirtInformer:            kvInformer,
			InstancetypeInformer:        instancetypeInformer,
			ClusterInstancetypeInformer: clusterInstancetypeInformer,
			PreferenceInformer:          preferenceInformer,
			ClusterPreferenceInformer:   clusterPreferenceInformer,
			ControllerRevisionInformer:  controllerRevisionInformer,
			VMBackupInformer:            vmBackupInformer,
			VMBackupTrackerInformer:     vmBackupTrackerInformer,
		}
		initCert = func(ctrl *VMExportController) {
			ctrl.caCertManager.Start()
			Expect(ctrl.caCertManager.Current()).ToNot(BeNil())
		}

		controller.Init()
		mockVMExportQueue = testutils.NewMockWorkQueue(controller.vmExportQueue)
		controller.vmExportQueue = mockVMExportQueue

		Expect(
			cmInformer.GetStore().Add(&k8sv1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: controller.KubevirtNamespace,
					Name:      components.KubeVirtExportCASecretName,
				},
				Data: map[string]string{
					"ca-bundle": "replace me with ca cert",
				},
			}),
		).To(Succeed())

		Expect(
			kvInformer.GetStore().Add(&virtv1.KubeVirt{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: controller.KubevirtNamespace,
					Name:      "kv",
				},
				Spec: virtv1.KubeVirtSpec{
					CertificateRotationStrategy: virtv1.KubeVirtCertificateRotateStrategy{
						SelfSigned: &virtv1.KubeVirtSelfSignConfiguration{
							CA: &virtv1.CertConfig{
								Duration:    &metav1.Duration{Duration: 24 * time.Hour},
								RenewBefore: &metav1.Duration{Duration: 3 * time.Hour},
							},
							Server: &virtv1.CertConfig{
								Duration:    &metav1.Duration{Duration: 2 * time.Hour},
								RenewBefore: &metav1.Duration{Duration: 1 * time.Hour},
							},
						},
					},
				},
				Status: virtv1.KubeVirtStatus{
					Phase: virtv1.KubeVirtPhaseDeployed,
				},
			}),
		).To(Succeed())
	})

	createTestVMSnapshot := func(ready bool) *snapshotv1.VirtualMachineSnapshot {
		return &snapshotv1.VirtualMachineSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testVmsnapshotName,
				Namespace: testNamespace,
			},
			Spec: snapshotv1.VirtualMachineSnapshotSpec{},
			Status: &snapshotv1.VirtualMachineSnapshotStatus{
				VirtualMachineSnapshotContentName: pointer.P("snapshot-content"),
				ReadyToUse:                        pointer.P(ready),
			},
		}
	}

	createTestVMSnapshotContent := func(name string) *snapshotv1.VirtualMachineSnapshotContent {
		return &snapshotv1.VirtualMachineSnapshotContent{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: testNamespace,
			},
			Spec: snapshotv1.VirtualMachineSnapshotContentSpec{
				VolumeBackups: []snapshotv1.VolumeBackup{
					{
						VolumeName: "test-volume",
						PersistentVolumeClaim: snapshotv1.PersistentVolumeClaim{
							ObjectMeta: metav1.ObjectMeta{
								Name: "test-snapshot",
								Labels: map[string]string{
									backendstorage.PVCPrefix:         "test-vm",
									backendstorage.VMStateOwnerLabel: "test-vm-uid",
								},
							},
							Spec: k8sv1.PersistentVolumeClaimSpec{
								Resources: k8sv1.VolumeResourceRequirements{
									Requests: k8sv1.ResourceList{},
								},
							},
						},
						VolumeSnapshotName: pointer.P(testVolumesnapshotName),
					},
				},
				Source: snapshotv1.SourceSpec{
					VirtualMachine: &snapshotv1.VirtualMachine{
						Spec: virtv1.VirtualMachineSpec{
							Template: &virtv1.VirtualMachineInstanceTemplateSpec{
								Spec: virtv1.VirtualMachineInstanceSpec{
									Volumes: []virtv1.Volume{
										{
											Name: "test-volume",
											VolumeSource: virtv1.VolumeSource{
												DataVolume: &virtv1.DataVolumeSource{},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			Status: &snapshotv1.VirtualMachineSnapshotContentStatus{
				VolumeSnapshotStatus: []snapshotv1.VolumeSnapshotStatus{
					{
						VolumeSnapshotName: testVolumesnapshotName,
						ReadyToUse:         pointer.P(true),
					},
				},
			},
		}
	}

	createTestVMSnapshotContentNoVolumes := func(name string) *snapshotv1.VirtualMachineSnapshotContent {
		return &snapshotv1.VirtualMachineSnapshotContent{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: testNamespace,
			},
			Spec: snapshotv1.VirtualMachineSnapshotContentSpec{
				VolumeBackups: []snapshotv1.VolumeBackup{},
				Source: snapshotv1.SourceSpec{
					VirtualMachine: &snapshotv1.VirtualMachine{
						Spec: virtv1.VirtualMachineSpec{
							Template: &virtv1.VirtualMachineInstanceTemplateSpec{
								Spec: virtv1.VirtualMachineInstanceSpec{
									Volumes: []virtv1.Volume{
										{
											Name: "test-volume",
											VolumeSource: virtv1.VolumeSource{
												DataVolume: &virtv1.DataVolumeSource{},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			Status: &snapshotv1.VirtualMachineSnapshotContentStatus{
				VolumeSnapshotStatus: []snapshotv1.VolumeSnapshotStatus{},
			},
		}
	}

	createTestVolumeSnapshot := func(name string) *vsv1.VolumeSnapshot {
		size := resource.MustParse("1Gi")
		return &vsv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: testNamespace,
			},
			Spec: vsv1.VolumeSnapshotSpec{},
			Status: &vsv1.VolumeSnapshotStatus{
				RestoreSize: &size,
			},
		}
	}

	createRestoredPVC := func(name string) *k8sv1.PersistentVolumeClaim {
		return &k8sv1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: testNamespace,
			},
			Spec: k8sv1.PersistentVolumeClaimSpec{
				Resources: k8sv1.VolumeResourceRequirements{
					Requests: k8sv1.ResourceList{
						k8sv1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
				DataSource: &k8sv1.TypedLocalObjectReference{
					APIGroup: pointer.P(vsv1.GroupName),
					Kind:     "VolumeSnapshot",
					Name:     testVolumesnapshotName,
				},
			},
			Status: k8sv1.PersistentVolumeClaimStatus{
				Phase: k8sv1.ClaimBound,
			},
		}
	}

	It("Should properly update VMExport status with a valid token and no VMSnapshot", func() {
		testVMExport := createSnapshotVMExport()
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			volumeCreateConditionSet := false
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(VMSnapshotNotFoundReason))
					Expect(condition.Message).To(Equal(fmt.Sprintf("VirtualMachineSnapshot %s/%s not found", vmExport.Namespace, vmExport.Spec.Source.Name)))
				}
				if condition.Type == exportv1.ConditionVolumesCreated {
					volumeCreateConditionSet = true
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(noVolumeSnapshotReason))
					Expect(condition.Message).To(Equal(fmt.Sprintf("VirtualMachineSnapshot %s/%s does not contain any volume snapshots", vmExport.Namespace, vmExport.Spec.Source.Name)))
				}
			}
			Expect(volumeCreateConditionSet).To(BeTrue())
			Expect(vmExport.Status.Phase).To(Equal(exportv1.Skipped))
			return true, vmExport, nil
		})

		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
		service, err := k8sClient.CoreV1().Services(testNamespace).Get(context.Background(), fmt.Sprintf("%s-%s", exportPrefix, testVMExport.Name), metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(service.Name).To(Equal(fmt.Sprintf("%s-%s", exportPrefix, testVMExport.Name)))
	})

	It("Should properly update VMExport status with a valid token with VMSnapshot without volumes", func() {
		testVMExport := createSnapshotVMExport()
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			volumeCreateConditionSet := false
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(initializingReason))
					Expect(condition.Message).To(Equal(""))
				}
				if condition.Type == exportv1.ConditionVolumesCreated {
					volumeCreateConditionSet = true
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(noVolumeSnapshotReason))
					Expect(condition.Message).To(Equal(fmt.Sprintf("VirtualMachineSnapshot %s/%s does not contain any volume snapshots", vmExport.Namespace, vmExport.Spec.Source.Name)))
				}
			}
			Expect(volumeCreateConditionSet).To(BeTrue())
			Expect(vmExport.Status.Phase).To(Equal(exportv1.Skipped))
			return true, vmExport, nil
		})
		vmSnapshotInformer.GetStore().Add(createTestVMSnapshot(true))
		vmSnapshotContentInformer.GetStore().Add(createTestVMSnapshotContentNoVolumes("snapshot-content"))
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
		service, err := k8sClient.CoreV1().Services(testNamespace).Get(context.Background(), fmt.Sprintf("%s-%s", exportPrefix, testVMExport.Name), metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(service.Name).To(Equal(fmt.Sprintf("%s-%s", exportPrefix, testVMExport.Name)))
	})

	It("Should create restored PVCs from VMSnapshot", func() {
		testVMExport := createSnapshotVMExport()
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			volumeCreateConditionSet := false
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(podPendingReason))
					Expect(condition.Message).To(Equal(""))
				}
				if condition.Type == exportv1.ConditionVolumesCreated {
					volumeCreateConditionSet = true
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(notAllPVCsReady))
					Expect(condition.Message).To(Equal("Not all PVCs are ready"))
				}
			}
			Expect(volumeCreateConditionSet).To(BeTrue())
			Expect(vmExport.Status.Phase).To(Equal(exportv1.Pending))
			return true, vmExport, nil
		})

		k8sClient.Fake.PrependReactor("create", "persistentvolumeclaims", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			create, ok := action.(testing.CreateAction)
			Expect(ok).To(BeTrue())
			pvc, ok := create.GetObject().(*k8sv1.PersistentVolumeClaim)
			Expect(ok).To(BeTrue())
			Expect(pvc.Name).To(Equal("test-test-snapshot"))
			Expect(pvc.Spec.DataSource).ToNot(BeNil())
			Expect(pvc.Spec.Resources.Requests).ToNot(BeEmpty())
			Expect(pvc.Spec.Resources.Requests[k8sv1.ResourceStorage]).To(Equal(resource.MustParse("1Gi")))
			Expect(pvc.Spec.DataSource).To(Equal(&k8sv1.TypedLocalObjectReference{
				APIGroup: pointer.P(vsv1.GroupName),
				Kind:     "VolumeSnapshot",
				Name:     testVolumesnapshotName,
			}))
			Expect(pvc.Labels).NotTo(HaveKey(backendstorage.PVCPrefix))
			Expect(pvc.Labels).NotTo(HaveKey(backendstorage.VMStateOwnerLabel))
			By("Ensuring the PVC is owned by the vmExport")
			Expect(pvc.OwnerReferences).To(HaveLen(1))
			Expect(pvc.OwnerReferences[0]).To(Equal(metav1.OwnerReference{
				APIVersion:         exportGVK.GroupVersion().String(),
				Kind:               "VirtualMachineExport",
				Name:               testVMExport.Name,
				UID:                testVMExport.UID,
				Controller:         pointer.P(true),
				BlockOwnerDeletion: pointer.P(true),
			}))
			return true, pvc, nil
		})
		expectExporterCreate(k8sClient, k8sv1.PodPending)

		vmSnapshotInformer.GetStore().Add(createTestVMSnapshot(true))
		vmSnapshotContentInformer.GetStore().Add(createTestVMSnapshotContent("snapshot-content"))
		fakeVolumeSnapshotProvider.Add(createTestVolumeSnapshot(testVolumesnapshotName))
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
	})

	It("Should not re-create restored PVCs from VMSnapshot if pvc already exists", func() {
		testVMExport := createSnapshotVMExport()
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			volumeCreateConditionSet := false
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(podPendingReason))
					Expect(condition.Message).To(Equal(""))
				}
				if condition.Type == exportv1.ConditionVolumesCreated {
					volumeCreateConditionSet = true
					Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
					Expect(condition.Reason).To(Equal(allPVCsReady))
					Expect(condition.Message).To(Equal(""))
				}
			}
			Expect(volumeCreateConditionSet).To(BeTrue())
			Expect(vmExport.Status.Phase).To(Equal(exportv1.Pending))
			return true, vmExport, nil
		})

		k8sClient.Fake.PrependReactor("create", "persistentvolumeclaims", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			_, ok := action.(testing.CreateAction)
			Expect(ok).To(BeTrue())
			Fail("unexpected create persistentvolumeclaims called")
			return true, nil, nil
		})
		expectExporterCreate(k8sClient, k8sv1.PodPending)
		pvcInformer.GetStore().Add(createRestoredPVC("test-test-snapshot"))
		vmSnapshotInformer.GetStore().Add(createTestVMSnapshot(true))
		vmSnapshotContentInformer.GetStore().Add(createTestVMSnapshotContent("snapshot-content"))
		fakeVolumeSnapshotProvider.Add(createTestVolumeSnapshot(testVolumesnapshotName))
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
	})

	It("Should collect the volume name of every restored PVC", func() {
		pvcInformer.GetStore().Add(createRestoredPVC("test-test-snapshot"))
		vmSnapshotContentInformer.GetStore().Add(createTestVMSnapshotContent("snapshot-content"))

		volumesToExport, _, err := controller.restoreSourceVolumesFromVMSnapshot(createSnapshotVMExport(), createTestVMSnapshot(true))
		Expect(err).ToNot(HaveOccurred())
		Expect(volumesToExport).To(HaveLen(1))
		// The restored PVC matches no claim of the VM, only the volume backup
		// knows the name of the volume.
		Expect(volumesToExport[0].pvc.Name).To(Equal("test-test-snapshot"))
		Expect(volumesToExport[0].volumeName).To(Equal("test-volume"))
	})

	It("Should stay pending when two volume backups restore to the same PVC", func() {
		testVMExport := createSnapshotVMExport()
		// Restore PVCs are named <export>-<pvc>, so both backups collapse onto one.
		const secondVolumesnapshotName = "test-snapshot-2"
		content := createTestVMSnapshotContent("snapshot-content")
		second := content.Spec.VolumeBackups[0]
		second.VolumeName = "test-volume-2"
		second.VolumeSnapshotName = pointer.P(secondVolumesnapshotName)
		content.Spec.VolumeBackups = append(content.Spec.VolumeBackups, second)
		content.Status.VolumeSnapshotStatus = append(content.Status.VolumeSnapshotStatus,
			snapshotv1.VolumeSnapshotStatus{
				VolumeSnapshotName: secondVolumesnapshotName,
				ReadyToUse:         pointer.P(true),
			})

		k8sClient.Fake.PrependReactor("create", "pods", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			Fail("no exporter pod must be created for a source with duplicate PVCs")
			return true, nil, nil
		})
		updated := false
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			Expect(vmExport.Status.Phase).To(Equal(exportv1.Pending))
			Expect(vmExport.Status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", exportv1.ConditionReady),
				HaveField("Status", k8sv1.ConditionFalse),
				HaveField("Reason", duplicatePVCReason),
				HaveField("Message", ContainSubstring("test-test-snapshot")),
			)))
			updated = true
			return true, vmExport, nil
		})

		pvcInformer.GetStore().Add(createRestoredPVC("test-test-snapshot"))
		vmSnapshotInformer.GetStore().Add(createTestVMSnapshot(true))
		vmSnapshotContentInformer.GetStore().Add(content)
		fakeVolumeSnapshotProvider.Add(createTestVolumeSnapshot(testVolumesnapshotName))
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
		Expect(updated).To(BeTrue())
	})

	It("Should update status with correct links from snapshot with kubevirt content type", func() {
		testVMExport := createSnapshotVMExport()
		restoreName := fmt.Sprintf("%s-%s", testVMExport.Name, testVolumesnapshotName)
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyKubevirtInternal(vmExport, vmExport.Name, testNamespace, restoreName)
			verifyKubevirtExternal(vmExport, vmExport.Name, testNamespace, restoreName)
			return true, vmExport, nil
		})

		k8sClient.Fake.PrependReactor("create", "persistentvolumeclaims", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			create, ok := action.(testing.CreateAction)
			Expect(ok).To(BeTrue())
			pvc, ok := create.GetObject().(*k8sv1.PersistentVolumeClaim)
			Expect(ok).To(BeTrue())
			Expect(pvc.Name).To(Equal("test-test-snapshot"))
			Expect(pvc.Spec.DataSource).ToNot(BeNil())
			Expect(pvc.Spec.Resources.Requests).ToNot(BeEmpty())
			Expect(pvc.Spec.Resources.Requests[k8sv1.ResourceStorage]).To(Equal(resource.MustParse("1Gi")))
			Expect(pvc.Spec.DataSource).To(Equal(&k8sv1.TypedLocalObjectReference{
				APIGroup: pointer.P(vsv1.GroupName),
				Kind:     "VolumeSnapshot",
				Name:     testVolumesnapshotName,
			}))
			By("Ensuring the PVC is owned by the vmExport")
			Expect(pvc.OwnerReferences).To(HaveLen(1))
			Expect(pvc.OwnerReferences[0]).To(Equal(metav1.OwnerReference{
				APIVersion:         exportGVK.GroupVersion().String(),
				Kind:               "VirtualMachineExport",
				Name:               testVMExport.Name,
				UID:                testVMExport.UID,
				Controller:         pointer.P(true),
				BlockOwnerDeletion: pointer.P(true),
			}))
			Expect(pvc.GetAnnotations()).ToNot(BeEmpty())
			Expect(pvc.GetAnnotations()[annContentType]).To(BeEquivalentTo(cdiv1.DataVolumeKubeVirt))
			return true, pvc, nil
		})
		expectExporterCreate(k8sClient, k8sv1.PodRunning)
		controller.RouteCache.Add(routeToHostAndService(components.VirtExportProxyServiceName))
		vmSnapshotInformer.GetStore().Add(createTestVMSnapshot(true))
		vmSnapshotContentInformer.GetStore().Add(createTestVMSnapshotContent("snapshot-content"))
		fakeVolumeSnapshotProvider.Add(createTestVolumeSnapshot(testVolumesnapshotName))
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
	})

	It("Should update status with correct links from snapshot with other content type", func() {
		testVMExport := createSnapshotVMExport()
		restoreName := fmt.Sprintf("%s-%s", testVMExport.Name, testVolumesnapshotName)
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyArchiveInternal(vmExport, vmExport.Name, testNamespace, restoreName)
			verifyArchiveExternal(vmExport, vmExport.Name, testNamespace, restoreName)
			return true, vmExport, nil
		})

		k8sClient.Fake.PrependReactor("create", "persistentvolumeclaims", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			create, ok := action.(testing.CreateAction)
			Expect(ok).To(BeTrue())
			pvc, ok := create.GetObject().(*k8sv1.PersistentVolumeClaim)
			Expect(ok).To(BeTrue())
			Expect(pvc.Name).To(Equal("test-test-snapshot"))
			Expect(pvc.Spec.DataSource).ToNot(BeNil())
			Expect(pvc.Spec.Resources.Requests).ToNot(BeEmpty())
			Expect(pvc.Spec.Resources.Requests[k8sv1.ResourceStorage]).To(Equal(resource.MustParse("1Gi")))
			Expect(pvc.Spec.DataSource).To(Equal(&k8sv1.TypedLocalObjectReference{
				APIGroup: pointer.P(vsv1.GroupName),
				Kind:     "VolumeSnapshot",
				Name:     testVolumesnapshotName,
			}))
			By("Ensuring the PVC is owned by the vmExport")
			Expect(pvc.OwnerReferences).To(HaveLen(1))
			Expect(pvc.OwnerReferences[0]).To(Equal(metav1.OwnerReference{
				APIVersion:         exportGVK.GroupVersion().String(),
				Kind:               "VirtualMachineExport",
				Name:               testVMExport.Name,
				UID:                testVMExport.UID,
				Controller:         pointer.P(true),
				BlockOwnerDeletion: pointer.P(true),
			}))
			Expect(pvc.GetAnnotations()[annContentType]).To(BeEmpty())
			return true, pvc, nil
		})
		expectExporterCreate(k8sClient, k8sv1.PodRunning)
		controller.RouteCache.Add(routeToHostAndService(components.VirtExportProxyServiceName))
		vmSnapshotInformer.GetStore().Add(createTestVMSnapshot(true))
		content := createTestVMSnapshotContent("snapshot-content")
		content.Spec.Source.VirtualMachine.Spec.Template.Spec.Volumes[0].DataVolume = nil
		content.Spec.Source.VirtualMachine.Spec.Template.Spec.Volumes[0].MemoryDump = &virtv1.MemoryDumpVolumeSource{}
		vmSnapshotContentInformer.GetStore().Add(content)
		fakeVolumeSnapshotProvider.Add(createTestVolumeSnapshot(testVolumesnapshotName))
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
	})

	It("Should update status with no links and not ready if snapshot is not ready", func() {
		testVMExport := createSnapshotVMExport()
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			volumeCreateConditionSet := false
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(notAllPVCsCreatedReason))
					Expect(condition.Message).To(Equal(fmt.Sprintf("VirtualMachineSnapshot %s/%s is not ready to use", vmExport.Namespace, vmExport.Spec.Source.Name)))
				}
				if condition.Type == exportv1.ConditionVolumesCreated {
					volumeCreateConditionSet = true
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(notAllPVCsCreatedReason))
					Expect(condition.Message).To(Equal(fmt.Sprintf("VirtualMachineSnapshot %s/%s is not ready to use", vmExport.Namespace, vmExport.Spec.Source.Name)))
				}
			}
			Expect(volumeCreateConditionSet).To(BeTrue())
			Expect(vmExport.Status.Phase).To(Equal(exportv1.Pending))
			return true, vmExport, nil
		})

		k8sClient.Fake.PrependReactor("create", "persistentvolumeclaims", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			_, ok := action.(testing.CreateAction)
			Expect(ok).To(BeTrue())
			Fail("Should not create PVCs")
			return true, nil, nil
		})
		vmSnapshotInformer.GetStore().Add(createTestVMSnapshot(false))
		content := createTestVMSnapshotContent("snapshot-content")
		vmSnapshotContentInformer.GetStore().Add(content)
		fakeVolumeSnapshotProvider.Add(createTestVolumeSnapshot(testVolumesnapshotName))
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
	})

	It("Should return manifest data for a VMSnapshot source", func() {
		controller.VMInformer.GetStore().Add(&virtv1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: testVmName, Namespace: testNamespace},
			Spec: virtv1.VirtualMachineSpec{
				Template: &virtv1.VirtualMachineInstanceTemplateSpec{
					Spec: virtv1.VirtualMachineInstanceSpec{Volumes: []virtv1.Volume{}},
				},
			},
		})

		testVMExport := createSnapshotVMExport()
		source := NewVMSnapshotSource(&sourceVolumes{}, testVmName, func() (*virtv1.VirtualMachine, []*cdiv1.DataVolume, error) {
			return controller.getVMManifestInputs(testVMExport.Namespace, testVmName)
		})

		key, data, extra, err := source.ManifestData()
		Expect(err).ToNot(HaveOccurred())
		Expect(key).To(Equal(vmManifest))
		Expect(data).ToNot(BeEmpty())
		Expect(extra).To(BeEmpty())
	})

	It("Should support OCI export", func() {
		Expect(NewVMSnapshotSource(&sourceVolumes{}, "test-vm", nil).SupportsOCI()).To(BeTrue())
	})

})
