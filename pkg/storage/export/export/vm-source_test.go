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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	vsv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	routev1 "github.com/openshift/api/route/v1"
	appsv1 "k8s.io/api/apps/v1"
	k8sv1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	backupv1 "kubevirt.io/api/backup/v1beta1"
	v1 "kubevirt.io/api/core/v1"
	virtv1 "kubevirt.io/api/core/v1"
	exportv1 "kubevirt.io/api/export/v1"
	instancetypev1beta1 "kubevirt.io/api/instancetype/v1beta1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
	"kubevirt.io/client-go/kubecli"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"kubevirt.io/kubevirt/pkg/certificates/bootstrap"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components"

	virtcontroller "kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/virt-controller/services"
)

const (
	testVmName = "test-vm"

	podFailureMsg          = "pod creation denied"
	statusUpdateFailureMsg = "status update denied"
)

var _ = Describe("PVC source", func() {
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
		var err error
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
			Client:                      virtClient,
			Recorder:                    recorder,
			PVCInformer:                 pvcInformer,
			PodInformer:                 podInformer,
			ConfigMapInformer:           cmInformer,
			VMExportInformer:            vmExportInformer,
			ServiceInformer:             serviceInformer,
			DataVolumeInformer:          dvInformer,
			KubevirtNamespace:           "kubevirt",
			ManifestRenderer:            services.NewTemplateService("a", 240, "b", "c", "d", "e", "f", pvcInformer.GetStore(), virtClient, config, qemuGid, "g", rqInformer.GetStore(), nsInformer.GetStore()),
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

	createExporterPod := func(name string, phase k8sv1.PodPhase) *k8sv1.Pod {
		return &k8sv1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: testNamespace,
			},
			Status: k8sv1.PodStatus{
				Phase: phase,
			},
		}
	}

	createVMWithoutVolumes := func() *virtv1.VirtualMachine {
		return &virtv1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testVmName,
				Namespace: testNamespace,
			},
			Spec: virtv1.VirtualMachineSpec{
				Template: &virtv1.VirtualMachineInstanceTemplateSpec{
					Spec: virtv1.VirtualMachineInstanceSpec{
						Volumes: []virtv1.Volume{},
					},
				},
			},
		}
	}

	createVMWithDataVolumes := func() *virtv1.VirtualMachine {
		vm := createVMWithoutVolumes()
		vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, virtv1.Volume{
			Name: "volume1",
			VolumeSource: virtv1.VolumeSource{
				DataVolume: &virtv1.DataVolumeSource{
					Name: "volume1",
				},
			},
		})
		vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, virtv1.Volume{
			Name: "volume2",
			VolumeSource: virtv1.VolumeSource{
				DataVolume: &virtv1.DataVolumeSource{
					Name: "volume2",
				},
			},
		})
		return vm
	}

	createVMWithBackendPVC := func() *virtv1.VirtualMachine {
		vm := createVMWithoutVolumes()
		vm.Spec.Template.Spec.Domain.Devices.TPM = &v1.TPMDevice{Persistent: pointer.P(true)}
		vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, virtv1.Volume{
			Name: "volume1",
			VolumeSource: virtv1.VolumeSource{
				DataVolume: &virtv1.DataVolumeSource{
					Name: "volume1",
				},
			},
		})
		return vm
	}

	createVMWithPVCs := func() *virtv1.VirtualMachine {
		vm := createVMWithoutVolumes()
		vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, virtv1.Volume{
			Name: "volume1",
			VolumeSource: virtv1.VolumeSource{
				PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
					PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "volume1",
					},
				},
			},
		})
		vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, virtv1.Volume{
			Name: "volume2",
			VolumeSource: virtv1.VolumeSource{
				PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
					PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "volume2",
					},
				},
			},
		})
		return vm
	}

	createVMWithPVCandMemoryDump := func() *virtv1.VirtualMachine {
		vm := createVMWithoutVolumes()
		vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, virtv1.Volume{
			Name: "volume1",
			VolumeSource: virtv1.VolumeSource{
				PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
					PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "volume1",
					},
				},
			},
		})
		vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, virtv1.Volume{
			Name: "volume2",
			VolumeSource: virtv1.VolumeSource{
				MemoryDump: &virtv1.MemoryDumpVolumeSource{
					PersistentVolumeClaimVolumeSource: virtv1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "volume2",
						},
					},
				},
			},
		})
		return vm
	}

	createVMIWithDataVolumes := func() *virtv1.VirtualMachineInstance {
		return &virtv1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testVmName,
				Namespace: testNamespace,
			},
			Spec: virtv1.VirtualMachineInstanceSpec{
				Volumes: []virtv1.Volume{
					{
						Name: "volume1",
						VolumeSource: virtv1.VolumeSource{
							DataVolume: &virtv1.DataVolumeSource{
								Name: "volume1",
							},
						},
					},
					{
						Name: "volume2",
						VolumeSource: virtv1.VolumeSource{
							DataVolume: &virtv1.DataVolumeSource{
								Name: "volume2",
							},
						},
					},
				},
			},
			Status: virtv1.VirtualMachineInstanceStatus{
				Phase: virtv1.Running,
			},
		}
	}

	verifyMixedInternal := func(vmExport *exportv1.VirtualMachineExport, exportName, namespace string, volumeNames ...string) {
		exportVolumeFormats := make([]exportv1.VirtualMachineExportVolumeFormat, 0)
		exportVolumeFormats = append(exportVolumeFormats, exportv1.VirtualMachineExportVolumeFormat{
			Format: exportv1.KubeVirtRaw,
			Url:    fmt.Sprintf("%s/volumes/%s/disk.img", internalExportBaseURL(exportName, namespace), volumeNames[0]),
		})
		exportVolumeFormats = append(exportVolumeFormats, exportv1.VirtualMachineExportVolumeFormat{
			Format: exportv1.KubeVirtGz,
			Url:    fmt.Sprintf("%s/volumes/%s/disk.img.gz", internalExportBaseURL(exportName, namespace), volumeNames[0]),
		})
		exportVolumeFormats = append(exportVolumeFormats, exportv1.VirtualMachineExportVolumeFormat{
			Format: exportv1.Dir,
			Url:    fmt.Sprintf("%s/volumes/%s/dir", internalExportBaseURL(exportName, namespace), volumeNames[1]),
		})
		exportVolumeFormats = append(exportVolumeFormats, exportv1.VirtualMachineExportVolumeFormat{
			Format: exportv1.ArchiveGz,
			Url:    fmt.Sprintf("%s/volumes/%s/disk.tar.gz", internalExportBaseURL(exportName, namespace), volumeNames[1]),
		})
		verifyLinksInternal(vmExport, exportVolumeFormats...)
	}

	DescribeTable("Should create VM export, when VM is stopped", func(createVMFunc func() *virtv1.VirtualMachine, contentType1, contentType2 string, verifyFunc func(vmExport *exportv1.VirtualMachineExport, exportName, namespace string, volumeNames ...string)) {
		testVMExport := createVMVMExport()
		controller.VMInformer.GetStore().Add(createVMFunc())
		controller.PVCInformer.GetStore().Add(createPVC("volume1", contentType1))
		controller.PVCInformer.GetStore().Add(createPVC("volume2", contentType2))
		expectExporterCreate(k8sClient, k8sv1.PodRunning)
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyFunc(vmExport, vmExport.Name, testNamespace, "volume1", "volume2")
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
					Expect(condition.Reason).To(Equal(podReadyReason))
				}
			}
			return true, vmExport, nil
		})
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
		testutils.ExpectEvent(recorder, serviceCreatedEvent)
	},
		Entry("DataVolumes", createVMWithDataVolumes, "kubevirt", "kubevirt", verifyKubevirtInternal),
		Entry("PVCs", createVMWithPVCs, "kubevirt", "kubevirt", verifyKubevirtInternal),
		Entry("Memorydump and pvc", createVMWithPVCandMemoryDump, "kubevirt", "archive", verifyMixedInternal),
	)

	It("Should create VM export, when VM is using backend storage", func() {
		testVMExport := createVMVMExport()
		vm := createVMWithBackendPVC()
		controller.VMInformer.GetStore().Add(vm)
		controller.PVCInformer.GetStore().Add(createPVC("volume1", "kubevirt"))
		backendPVC := createBackendPVC(vm.Name)
		controller.PVCInformer.GetStore().Add(backendPVC)
		expectExporterCreate(k8sClient, k8sv1.PodRunning)
		k8sClient.Fake.PrependReactor("list", "persistentvolumeclaims", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			return true, &k8sv1.PersistentVolumeClaimList{Items: []k8sv1.PersistentVolumeClaim{*backendPVC}}, nil
		})
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyMixedInternal(vmExport, vmExport.Name, testNamespace, "volume1", backendPVC.Name)
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
					Expect(condition.Reason).To(Equal(podReadyReason))
				}
			}
			return true, vmExport, nil
		})
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
		testutils.ExpectEvent(recorder, serviceCreatedEvent)
	})

	DescribeTable("Should create VM export, when VM is stopped, but VMI exists", func(vmiPhase virtv1.VirtualMachineInstancePhase) {
		testVMExport := createVMVMExport()
		controller.VMInformer.GetStore().Add(createVMWithDataVolumes())
		vmi := createVMIWithDataVolumes()
		vmi.Status.Phase = vmiPhase
		controller.VMIInformer.GetStore().Add(vmi)
		controller.PVCInformer.GetStore().Add(createPVC("volume1", "kubevirt"))
		controller.PVCInformer.GetStore().Add(createPVC("volume2", "kubevirt"))
		expectExporterCreate(k8sClient, k8sv1.PodRunning)
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyKubevirtInternal(vmExport, vmExport.Name, testNamespace, "volume1", "volume2")
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
					Expect(condition.Reason).To(Equal(podReadyReason))
				}
			}
			return true, vmExport, nil
		})
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
		testutils.ExpectEvent(recorder, serviceCreatedEvent)
	},
		Entry("with succeeded phase", virtv1.Succeeded),
		Entry("with failed phase", virtv1.Failed),
	)

	It("Should NOT create VM export, when VM is started", func() {
		testVMExport := createVMVMExport()
		controller.VMInformer.GetStore().Add(createVMWithDataVolumes())
		vmi := createVMIWithDataVolumes()
		controller.VMIInformer.GetStore().Add(vmi)
		controller.PVCInformer.GetStore().Add(createPVC("volume1", "kubevirt"))
		controller.PVCInformer.GetStore().Add(createPVC("volume2", "kubevirt"))
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(inUseReason))
					Expect(condition.Message).To(Equal(fmt.Sprintf("Virtual Machine %s/%s is running", vmi.Namespace, vmi.Name)))
				}
			}
			return true, vmExport, nil
		})

		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
		testutils.ExpectEvent(recorder, serviceCreatedEvent)
	})

	createPopulatingDataVolume := func(name string) *cdiv1.DataVolume {
		return &cdiv1.DataVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: testNamespace,
			},
			Status: cdiv1.DataVolumeStatus{
				Progress: "50%",
				Phase:    cdiv1.ImportInProgress,
			},
		}
	}

	It("Should NOT create VM export, when DV is not complete", func() {
		testVMExport := createVMVMExport()
		vm := createVMWithDataVolumes()
		controller.VMInformer.GetStore().Add(vm)
		dv := createPopulatingDataVolume("volume1")
		pvc1 := createPVC("volume1", "kubevirt")
		ownerRef := metav1.NewControllerRef(dv, datavolumeGVK)
		pvc1.GetObjectMeta().SetOwnerReferences([]metav1.OwnerReference{*ownerRef})
		controller.PVCInformer.GetStore().Add(pvc1)
		controller.PVCInformer.GetStore().Add(createPVC("volume2", "kubevirt"))
		controller.DataVolumeInformer.GetStore().Add(dv)
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(volumesNotPopulatedReason))
					Expect(condition.Message).To(Equal(fmt.Sprintf("Not all volumes in the Virtual Machine %s/%s are populated", vm.Namespace, vm.Name)))
				}
			}
			return true, vmExport, nil
		})

		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(requeueTime))
		testutils.ExpectEvent(recorder, serviceCreatedEvent)
	})

	It("Should stop running VM export, when VM is started", func() {
		testVMExport := createVMVMExport()
		podName := controller.getExportPodName(testVMExport)
		controller.PodInformer.GetStore().Add(createExporterPod(podName, k8sv1.PodRunning))
		controller.VMInformer.GetStore().Add(createVMWithDataVolumes())
		vmi := createVMIWithDataVolumes()
		controller.VMIInformer.GetStore().Add(vmi)
		controller.PVCInformer.GetStore().Add(createPVC("volume1", "kubevirt"))
		controller.PVCInformer.GetStore().Add(createPVC("volume2", "kubevirt"))
		expectExporterDelete(k8sClient, podName)
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(inUseReason))
					Expect(condition.Message).To(Equal(fmt.Sprintf("Virtual Machine %s/%s is running", vmi.Namespace, vmi.Name)), "%v", vmExport.Status.Conditions)
				}
			}
			return true, vmExport, nil
		})
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
		testutils.ExpectEvent(recorder, serviceCreatedEvent)
		testutils.ExpectEvent(recorder, ExportPaused)
	})

	It("Should be in skipped phase when VM has no volumes", func() {
		testVMExport := createVMVMExport()
		controller.VMInformer.GetStore().Add(createVMWithoutVolumes())
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(noVolumeVMReason))
				}
			}
			return true, vmExport, nil
		})
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
	})

	createVMWithDuplicatePVC := func() *virtv1.VirtualMachine {
		vm := createVMWithoutVolumes()
		for _, name := range []string{"volume1", "volume2"} {
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, virtv1.Volume{
				Name: name,
				VolumeSource: virtv1.VolumeSource{
					PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "shared",
						},
					},
				},
			})
		}
		return vm
	}

	DescribeTable("Should stay pending when two VM volumes reference the same PVC", func(populated bool, expectedRetry time.Duration) {
		testVMExport := createVMVMExport()
		controller.VMInformer.GetStore().Add(createVMWithDuplicatePVC())
		pvc := createPVC("shared", "kubevirt")
		if !populated {
			dv := createPopulatingDataVolume("shared")
			pvc.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(dv, datavolumeGVK)}
			controller.DataVolumeInformer.GetStore().Add(dv)
		}
		controller.PVCInformer.GetStore().Add(pvc)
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
				HaveField("Message", ContainSubstring("shared")),
			)))
			updated = true
			return true, vmExport, nil
		})
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(Equal(expectedRetry))
		Expect(updated).To(BeTrue())
	},
		Entry("with populated volumes", true, time.Duration(0)),
		Entry("while a DataVolume is still populating", false, requeueTime),
	)

	It("Should export once the duplicate PVC is removed from the VM", func() {
		testVMExport := createVMVMExport()
		controller.VMInformer.GetStore().Add(createVMWithDuplicatePVC())
		controller.PVCInformer.GetStore().Add(createPVC("shared", "kubevirt"))
		var updated *exportv1.VirtualMachineExport
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			updated = vmExport
			return true, vmExport, nil
		})
		// Keep the service informer in sync so the second reconcile finds it.
		k8sClient.Fake.PrependReactor("create", "services", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			create, ok := action.(testing.CreateAction)
			Expect(ok).To(BeTrue())
			service, ok := create.GetObject().(*k8sv1.Service)
			Expect(ok).To(BeTrue())
			controller.ServiceInformer.GetStore().Add(service)
			return true, service, nil
		})

		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
		Expect(updated).ToNot(BeNil())
		Expect(updated.Status.Phase).To(Equal(exportv1.Pending))

		// The user drops the duplicate volume, which re-enqueues the export.
		vm := createVMWithDuplicatePVC()
		vm.Spec.Template.Spec.Volumes = vm.Spec.Template.Spec.Volumes[:1]
		controller.VMInformer.GetStore().Update(vm)
		expectExporterCreate(k8sClient, k8sv1.PodRunning)

		updated = nil
		retry, err = controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
		Expect(updated).ToNot(BeNil())
		Expect(updated.Status.Phase).To(Equal(exportv1.Ready))
	})

	It("Should collect the volume name of every PVC of a VM", func() {
		vm := createVMWithPVCs()
		vm.Spec.Template.Spec.Volumes[0].Name = "rootdisk"
		controller.VMInformer.GetStore().Add(vm)
		controller.PVCInformer.GetStore().Add(createPVC("volume1", "kubevirt"))
		controller.PVCInformer.GetStore().Add(createPVC("volume2", "kubevirt"))

		volumesToExport, _, err := controller.getSourceVolumesFromVM(vm)
		Expect(err).ToNot(HaveOccurred())
		var volumeNames []string
		for _, volume := range volumesToExport {
			volumeNames = append(volumeNames, volume.volumeName)
		}
		Expect(volumeNames).To(ConsistOf("rootdisk", "volume2"))
	})

	It("Should report the status when the exporter pod cannot be managed", func() {
		testVMExport := createVMVMExport()
		controller.VMInformer.GetStore().Add(createVMWithPVCs())
		controller.PVCInformer.GetStore().Add(createPVC("volume1", "kubevirt"))
		controller.PVCInformer.GetStore().Add(createPVC("volume2", "kubevirt"))
		k8sClient.Fake.PrependReactor("create", "pods", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			return true, nil, errors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("%s", podFailureMsg))
		})
		updated := false
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			Expect(vmExport.Status.Phase).To(Equal(exportv1.Pending))
			Expect(vmExport.Status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", exportv1.ConditionReady),
				HaveField("Status", k8sv1.ConditionFalse),
				HaveField("Reason", exporterPodErrorReason),
				HaveField("Message", ContainSubstring(podFailureMsg)),
			)))
			updated = true
			return true, vmExport, nil
		})
		_, err := controller.updateVMExport(testVMExport)
		Expect(err).To(HaveOccurred())
		Expect(updated).To(BeTrue(), "status must be persisted even when the exporter pod cannot be managed")
	})

	It("Should report the status when an existing exporter pod cannot be managed", func() {
		testVMExport := createVMVMExport()
		controller.VMInformer.GetStore().Add(createVMWithPVCs())
		controller.PVCInformer.GetStore().Add(createPVC("volume1", "kubevirt"))
		controller.PVCInformer.GetStore().Add(createPVC("volume2", "kubevirt"))
		// The pod already exists, so this fails past the creation of one.
		controller.PodInformer.GetStore().Add(createExporterPod(controller.getExportPodName(testVMExport), k8sv1.PodPending))
		k8sClient.Fake.PrependReactor("create", "pods", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			Fail("no exporter pod must be created when one already exists")
			return true, nil, nil
		})
		updated := false
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			Expect(vmExport.Status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", exportv1.ConditionReady),
				HaveField("Status", k8sv1.ConditionFalse),
				HaveField("Reason", exporterPodErrorReason),
			)))
			updated = true
			return true, vmExport, nil
		})
		_, err := controller.updateVMExport(testVMExport)
		Expect(err).To(HaveOccurred())
		Expect(updated).To(BeTrue())
	})

	It("Should surface both errors when the status update fails too", func() {
		testVMExport := createVMVMExport()
		controller.VMInformer.GetStore().Add(createVMWithPVCs())
		controller.PVCInformer.GetStore().Add(createPVC("volume1", "kubevirt"))
		controller.PVCInformer.GetStore().Add(createPVC("volume2", "kubevirt"))
		k8sClient.Fake.PrependReactor("create", "pods", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			return true, nil, errors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("%s", podFailureMsg))
		})
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			return true, nil, errors.NewInternalError(fmt.Errorf("%s", statusUpdateFailureMsg))
		})
		_, err := controller.updateVMExport(testVMExport)
		Expect(err).To(SatisfyAll(
			MatchError(ContainSubstring(podFailureMsg)),
			MatchError(ContainSubstring(statusUpdateFailureMsg)),
		))
	})

	It("Should be in skipped phase when VM does not exist", func() {
		testVMExport := createVMVMExport()
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			Expect(vmExport.Status.Phase).To(Equal(exportv1.Skipped))
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(vmNotFoundReason))
					Expect(condition.Message).To(Equal(fmt.Sprintf("Virtual Machine %s/%s not found", testNamespace, testVmName)))
				}
			}
			return true, vmExport, nil
		})
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
	})

	It("Should handle failed exporter pod", func() {
		testVMExport := createVMVMExport()
		podName := controller.getExportPodName(testVMExport)
		controller.PodInformer.GetStore().Add(createExporterPod(podName, k8sv1.PodFailed))
		controller.VMInformer.GetStore().Add(createVMWithDataVolumes())
		controller.PVCInformer.GetStore().Add(createPVC("volume1", "kubevirt"))
		controller.PVCInformer.GetStore().Add(createPVC("volume2", "kubevirt"))
		vmExportClient.Fake.PrependReactor("update", "virtualmachineexports", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
			update, ok := action.(testing.UpdateAction)
			Expect(ok).To(BeTrue())
			vmExport, ok := update.GetObject().(*exportv1.VirtualMachineExport)
			Expect(ok).To(BeTrue())
			verifyLinksEmpty(vmExport)
			for _, condition := range vmExport.Status.Conditions {
				if condition.Type == exportv1.ConditionReady {
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(unknownReason))
				}
			}
			return true, vmExport, nil
		})
		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))
		testutils.ExpectEvent(recorder, serviceCreatedEvent)
		testutils.ExpectEvent(recorder, exporterPodFailedOrCompletedEvent)
	})

	It("should not include OCI manifest link when OCIExport feature gate is disabled", func() {
		testVMExport := createVMVMExport()
		controller.VMInformer.GetStore().Add(createVMWithDataVolumes())
		controller.PVCInformer.GetStore().Add(createPVC("volume1", "kubevirt"))
		controller.PVCInformer.GetStore().Add(createPVC("volume2", "kubevirt"))
		expectExporterCreate(k8sClient, k8sv1.PodRunning)
		_, err := vmExportClient.ExportV1().VirtualMachineExports(testVMExport.Namespace).Create(
			context.Background(), testVMExport, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		retry, err := controller.updateVMExport(testVMExport)
		Expect(err).ToNot(HaveOccurred())
		Expect(retry).To(BeEquivalentTo(0))

		updated, err := vmExportClient.ExportV1().VirtualMachineExports(testVMExport.Namespace).Get(
			context.Background(), testVMExport.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updated.Status.Links.Internal).ToNot(BeNil())
		Expect(updated.Status.Links.Internal.Manifests).ToNot(ContainElement(
			HaveField("Type", exportv1.OCI)))
	})

	It("Should return manifest data for a VM source", func() {
		controller.VMInformer.GetStore().Add(createVMWithDataVolumes())
		controller.PVCInformer.GetStore().Add(createPVC("volume1", "kubevirt"))
		controller.PVCInformer.GetStore().Add(createPVC("volume2", "kubevirt"))

		testVMExport := createVMVMExport()
		source := NewVMSource(&sourceVolumes{}, func() (*virtv1.VirtualMachine, []*cdiv1.DataVolume, error) {
			return controller.getVMManifestInputs(testVMExport.Namespace, testVMExport.Spec.Source.Name)
		})

		key, data, extra, err := source.ManifestData()
		Expect(err).ToNot(HaveOccurred())
		Expect(key).To(Equal(vmManifest))
		Expect(data).ToNot(BeEmpty())
		Expect(extra).ToNot(BeEmpty())
	})

	It("Should support OCI export", func() {
		Expect(NewVMSource(&sourceVolumes{}, nil).SupportsOCI()).To(BeTrue())
	})
})
