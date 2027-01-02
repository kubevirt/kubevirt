package vm

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/emicklei/go-restful/v3"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"
	"go.uber.org/mock/gomock"
	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	k8sv1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	v1 "kubevirt.io/api/core/v1"
	instancetypeapi "kubevirt.io/api/instancetype"
	instancetypev1beta1 "kubevirt.io/api/instancetype/v1beta1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"
	"kubevirt.io/client-go/api"
	cdifake "kubevirt.io/client-go/containerizeddataimporter/fake"
	"kubevirt.io/client-go/kubecli"
	"kubevirt.io/client-go/kubevirt/fake"
	instancetypeclientset "kubevirt.io/client-go/kubevirt/typed/instancetype/v1beta1"
	"kubevirt.io/client-go/log"
	kvtesting "kubevirt.io/client-go/testing"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	virtcontroller "kubevirt.io/kubevirt/pkg/controller"
	controllertesting "kubevirt.io/kubevirt/pkg/controller/testing"
	"kubevirt.io/kubevirt/pkg/hibernation"
	instancetypecontroller "kubevirt.io/kubevirt/pkg/instancetype/controller/vm"
	"kubevirt.io/kubevirt/pkg/instancetype/revision"
	"kubevirt.io/kubevirt/pkg/libdv"
	"kubevirt.io/kubevirt/pkg/storage/cbt"
	"kubevirt.io/kubevirt/pkg/storage/snapshotoverlay"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/virt-api/rest"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	"kubevirt.io/kubevirt/pkg/virt-controller/watch/common"
	"kubevirt.io/kubevirt/pkg/virt-controller/watch/descheduler"
	watchtesting "kubevirt.io/kubevirt/pkg/virt-controller/watch/testing"
	watchutil "kubevirt.io/kubevirt/pkg/virt-controller/watch/util"
	"kubevirt.io/kubevirt/tests/framework/matcher"

	gomegatypes "github.com/onsi/gomega/types"

	"kubevirt.io/kubevirt/pkg/libvmi"
	libvmistatus "kubevirt.io/kubevirt/pkg/libvmi/status"
)

var (
	vmUID      types.UID = "vm-uid"
	t                    = true
	stage                = v1.VMRolloutStrategyStage
	liveUpdate           = v1.VMRolloutStrategyLiveUpdate
)

var _ = Describe("VirtualMachine", func() {

	Context("One valid VirtualMachine controller given", func() {

		var controller *Controller
		var recorder *record.FakeRecorder
		var mockQueue *testutils.MockWorkQueue[string]
		var cdiClient *cdifake.Clientset
		var k8sClient *k8sfake.Clientset
		var virtClient *kubecli.MockKubevirtClient
		var config *virtconfig.ClusterConfig
		var kvStore cache.Store
		var virtFakeClient *fake.Clientset
		var dataVolumeInformer cache.SharedIndexInformer

		BeforeEach(func() {
			virtClient = kubecli.NewMockKubevirtClient(gomock.NewController(GinkgoT()))
			virtFakeClient = fake.NewSimpleClientset()
			// enable /status, this assumes that no other reactor will be prepend.
			// if you need to prepend reactor it need to not handle the object or use the
			// modify function
			virtFakeClient.PrependReactor("update", "virtualmachines",
				UpdateReactor(SubresourceHandle, virtFakeClient.Tracker(), ModifyStatusOnlyVM))
			virtFakeClient.PrependReactor("update", "virtualmachines",
				UpdateReactor(Handle, virtFakeClient.Tracker(), ModifyVM))

			virtFakeClient.PrependReactor("patch", "virtualmachines",
				PatchReactor(SubresourceHandle, virtFakeClient.Tracker(), ModifyStatusOnlyVM))
			virtFakeClient.PrependReactor("patch", "virtualmachines",
				PatchReactor(Handle, virtFakeClient.Tracker(), ModifyVM))

			dataVolumeInformer, _ = testutils.NewFakeInformerFor(&cdiv1.DataVolume{})
			dataSourceInformer, _ := testutils.NewFakeInformerFor(&cdiv1.DataSource{})
			kvInformer, _ := testutils.NewFakeInformerFor(&v1.KubeVirt{})
			vmiInformer, _ := testutils.NewFakeInformerWithIndexersFor(&v1.VirtualMachineInstance{}, virtcontroller.GetVMIInformerIndexers())
			vmInformer, _ := testutils.NewFakeInformerWithIndexersFor(&v1.VirtualMachine{}, virtcontroller.GetVirtualMachineInformerIndexers())
			pvcInformer, _ := testutils.NewFakeInformerFor(&k8sv1.PersistentVolumeClaim{})
			namespaceInformer, _ := testutils.NewFakeInformerFor(&k8sv1.Namespace{})

			ns1 := &k8sv1.Namespace{
				Name: "ns1",
			}
			ns2 := &k8sv1.Namespace{
				Name: "default",
			}
			Expect(namespaceInformer.GetStore().Add(ns1)).To(Succeed())
			Expect(namespaceInformer.GetStore().Add(ns2)).To(Succeed())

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

			recorder = record.NewFakeRecorder(100)
			recorder.IncludeObject = true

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
				recorder,
				virtClient,
				config,
				nil,
				instancetypecontroller.NewControllerStub(),
				[]string{},
				[]string{},
			)

			// Set up mock client
			virtClient.EXPECT().VirtualMachineInstance(metav1.NamespaceDefault).Return(
				virtFakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault),
			).AnyTimes()

			virtClient.EXPECT().VirtualMachine(metav1.NamespaceDefault).Return(
				virtFakeClient.KubevirtV1().VirtualMachines(metav1.NamespaceDefault),
			).AnyTimes()
			// TODO Remove GeneratedKubeVirtClient
			virtClient.EXPECT().GeneratedKubeVirtClient().Return(virtFakeClient).AnyTimes()

			cdiClient = cdifake.NewSimpleClientset()
			virtClient.EXPECT().CdiClient().Return(cdiClient).AnyTimes()
			cdiClient.Fake.PrependReactor("*", "*", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
				Expect(action).To(BeNil())
				return true, nil, nil
			})

			k8sClient = k8sfake.NewSimpleClientset()
			virtClient.EXPECT().AppsV1().Return(k8sClient.AppsV1()).AnyTimes()
			virtClient.EXPECT().CoreV1().Return(k8sClient.CoreV1()).AnyTimes()
			virtClient.EXPECT().AuthorizationV1().Return(k8sClient.AuthorizationV1()).AnyTimes()
		})

		// TODO: We need to make sure the action was triggered
		shouldExpectVMIFinalizerRemoval := func() {
			virtFakeClient.PrependReactor("update", "virtualmachineinstance", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
				switch action := action.(type) {
				case testing.PatchActionImpl:
					const finalizerPath = "/metadata/finalizers"
					patches, err := patch.New(
						patch.WithTest(finalizerPath, v1.VirtualMachineControllerFinalizer),
						patch.WithReplace(finalizerPath, []string{}),
					).GeneratePayload()
					Expect(err).ToNot(HaveOccurred(), "Failed to generate patch payload")
					Expect(action.Patch).To(Equal(patches))
				default:
					Fail("Expected to see patch")
				}
				return false, nil, nil
			})

		}

		shouldExpectDataVolumeCreationPriorityClass := func(uid types.UID, labels map[string]string, annotations map[string]string, priorityClassName string, idx *int) {
			allAnnotations := map[string]string{
				"cdi.kubevirt.io/allowClaimAdoption": "true",
			}
			maps.Copy(allAnnotations, annotations)
			cdiClient.Fake.PrependReactor("create", "datavolumes", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
				update, ok := action.(testing.CreateAction)
				Expect(ok).To(BeTrue())
				*idx++
				dataVolume := update.GetObject().(*cdiv1.DataVolume)
				Expect(dataVolume.ObjectMeta.OwnerReferences[0].UID).To(Equal(uid))
				Expect(dataVolume.ObjectMeta.Labels).To(Equal(labels))
				Expect(dataVolume.ObjectMeta.Annotations).To(Equal(allAnnotations))
				Expect(dataVolume.Spec.PriorityClassName).To(Equal(priorityClassName))
				return true, update.GetObject(), nil
			})
		}

		shouldExpectDataVolumeCreation := func(uid types.UID, labels map[string]string, annotations map[string]string, idx *int) {
			shouldExpectDataVolumeCreationPriorityClass(uid, labels, annotations, "", idx)
		}

		shouldFailDataVolumeCreationNoResourceFound := func() {
			cdiClient.Fake.PrependReactor("create", "datavolumes", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
				return true, nil, fmt.Errorf("the server could not find the requested resource (post datavolumes.cdi.kubevirt.io)")
			})
		}

		shouldFailDataVolumeCreationClaimAlreadyExists := func() {
			cdiClient.Fake.PrependReactor("create", "datavolumes", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
				return true, nil, fmt.Errorf("PVC already exists")
			})
		}

		shouldExpectDataVolumeDeletion := func(idx *int) {
			cdiClient.Fake.PrependReactor("delete", "datavolumes", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
				_, ok := action.(testing.DeleteAction)
				Expect(ok).To(BeTrue())

				*idx++
				return true, nil, nil
			})
		}

		expectControllerRevisionList := func(vmRevision *appsv1.ControllerRevision) {
			k8sClient.Fake.PrependReactor("list", "controllerrevisions", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
				list, _ := action.(testing.ListAction)
				if strings.Contains(list.GetListRestrictions().Labels.String(), string(vmUID)) {
					return true, &appsv1.ControllerRevisionList{Items: []appsv1.ControllerRevision{*vmRevision}}, nil
				}
				return true, &appsv1.ControllerRevisionList{}, nil
			})
		}

		expectControllerRevisionDelete := func(vmRevision *appsv1.ControllerRevision) {
			k8sClient.Fake.PrependReactor("delete", "controllerrevisions", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
				deleted, ok := action.(testing.DeleteAction)
				Expect(ok).To(BeTrue())
				Expect(deleted.GetNamespace()).To(Equal(vmRevision.Namespace))
				Expect(deleted.GetName()).To(Equal(vmRevision.Name))
				return true, nil, nil
			})
		}

		expectControllerRevisionCreation := func(vmRevision *appsv1.ControllerRevision) {
			k8sClient.Fake.PrependReactor("create", "controllerrevisions", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
				created, ok := action.(testing.CreateAction)
				Expect(ok).To(BeTrue())

				createObj := created.GetObject().(*appsv1.ControllerRevision)

				return createObj == vmRevision, created.GetObject(), nil
			})
		}

		patchVMRevision := func(vm *v1.VirtualMachine) runtime.RawExtension {
			vmBytes, err := json.Marshal(vm)
			Expect(err).ToNot(HaveOccurred())

			var raw map[string]any
			err = json.Unmarshal(vmBytes, &raw)
			Expect(err).ToNot(HaveOccurred())

			objCopy := make(map[string]any)
			spec := raw["spec"].(map[string]any)
			objCopy["spec"] = spec
			patch, err := json.Marshal(objCopy)
			Expect(err).ToNot(HaveOccurred())
			return runtime.RawExtension{Raw: patch}
		}

		createVMRevision := func(vm *v1.VirtualMachine) *appsv1.ControllerRevision {
			return &appsv1.ControllerRevision{
				Name:      getVMRevisionName(vm.UID, vm.Generation),
				Namespace: vm.Namespace,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion:         v1.VirtualMachineGroupVersionKind.GroupVersion().String(),
					Kind:               v1.VirtualMachineGroupVersionKind.Kind,
					Name:               vm.ObjectMeta.Name,
					UID:                vm.ObjectMeta.UID,
					Controller:         &t,
					BlockOwnerDeletion: &t,
				}},
				Data:     patchVMRevision(vm),
				Revision: vm.Generation,
			}
		}

		addVirtualMachine := func(vm *v1.VirtualMachine) {
			key, err := virtcontroller.KeyFunc(vm)
			Expect(err).To(Not(HaveOccurred()))
			controller.Queue.Add(key)
			Expect(controller.vmIndexer.Add(vm)).To(Succeed())
		}

		sanityExecute := func(vm *v1.VirtualMachine) {
			controllertesting.SanityExecute(controller, []cache.Store{
				controller.vmiIndexer, controller.vmIndexer, controller.dataSourceStore, controller.dataVolumeStore,
				controller.namespaceStore, controller.pvcStore, controller.crIndexer,
			}, Default)
		}

		It("should update conditions when failed creating DataVolume for virtualMachineInstance", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})
			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv1",
			})
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			shouldFailDataVolumeCreationNoResourceFound()

			sanityExecute(vm)
			testutils.ExpectEvent(recorder, FailedDataVolumeCreateReason)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())
			cond := virtcontroller.NewVirtualMachineConditionManager().GetCondition(vm, v1.VirtualMachineFailure)
			Expect(cond).To(Not(BeNil()))
			Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"Type":   Equal(v1.VirtualMachineFailure),
				"Reason": Equal("FailedCreate"),
				"Message": And(
					ContainSubstring("Error encountered while creating DataVolumes: failed to create DataVolume"),
					ContainSubstring("the server could not find the requested resource (post datavolumes.cdi.kubevirt.io)"),
				),
			}))
		})

		It("should create missing DataVolume for VirtualMachineInstance", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv2",
				},
			})

			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Labels:      map[string]string{"my": "label"},
				Annotations: map[string]string{"my": "annotation"},
				Name:        "dv1",
			})
			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv2",
			})

			vm.Status.PrintableStatus = v1.VirtualMachineStatusStopped
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			existingDataVolume, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[1], vm)
			existingDataVolume.Namespace = "default"
			controller.dataVolumeStore.Add(existingDataVolume)

			createCount := 0
			shouldExpectDataVolumeCreation(vm.UID, map[string]string{"kubevirt.io/created-by": string(vm.UID), "my": "label"}, map[string]string{"my": "annotation"}, &createCount)

			sanityExecute(vm)
			Expect(createCount).To(Equal(1))
			testutils.ExpectEvent(recorder, SuccessfulDataVolumeCreateReason)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())
			Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusProvisioning))

		})
		It("should keep the mirrored VirtualMachineStateVolume when the VMI status hasn't populated it yet", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)
			vm.Status.Created = true
			vm.Status.Ready = true
			// A previous reconcile already mirrored the state volume onto the VM status.
			vm.Status.VirtualMachineStateVolume = &v1.VolumeStatus{
				Name:                      "persistent-state-for-this-vm",
				PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{ClaimName: "state-pvc"},
			}
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			// The VMI is running but hasn't mirrored the state volume onto its status yet.
			watchtesting.MarkAsReady(vmi)
			vmi.Status.VirtualMachineStateVolume = nil
			vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())
			Expect(vm.Status.VirtualMachineStateVolume).NotTo(BeNil())
			Expect(vm.Status.VirtualMachineStateVolume.PersistentVolumeClaimInfo.ClaimName).To(Equal("state-pvc"))
		})

		Context("Disk un/hotplug", func() {
			addVolumeReactor := func(virtFakeClient *fake.Clientset) {
				virtFakeClient.PrependReactor("put", "virtualmachineinstances/addvolume", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
					switch action := action.(type) {
					case kvtesting.PutAction[*v1.AddVolumeOptions]:
						obj, err := virtFakeClient.Tracker().Get(action.GetResource(), action.GetNamespace(), action.GetName())
						Expect(err).NotTo(HaveOccurred())
						vmi := obj.(*v1.VirtualMachineInstance)
						option := action.GetOptions()
						spec := virtcontroller.ApplyVolumeRequestOnVMISpec(&vmi.Spec, &v1.VirtualMachineVolumeRequest{
							AddVolumeOptions: option,
						})

						vmi.Spec = *spec
						return true, nil, virtFakeClient.Tracker().Update(action.GetResource(), vmi, action.GetNamespace())
					default:
						Fail("unexpected action type on addvolume")
						return false, nil, nil
					}

				})
			}

			removeVolumeReactor := func(virtFakeClient *fake.Clientset) {
				virtFakeClient.PrependReactor("put", "virtualmachineinstances/removevolume", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
					switch action := action.(type) {
					case kvtesting.PutAction[*v1.RemoveVolumeOptions]:
						obj, err := virtFakeClient.Tracker().Get(action.GetResource(), action.GetNamespace(), action.GetName())
						Expect(err).NotTo(HaveOccurred())
						vmi := obj.(*v1.VirtualMachineInstance)
						option := action.GetOptions()
						spec := virtcontroller.ApplyVolumeRequestOnVMISpec(&vmi.Spec, &v1.VirtualMachineVolumeRequest{
							RemoveVolumeOptions: option,
						})

						vmi.Spec = *spec
						return true, nil, virtFakeClient.Tracker().Update(action.GetResource(), vmi, action.GetNamespace())
					default:
						Fail("unexpected action type on removevolume")
						return false, nil, nil
					}

				})
			}

			addVolumeFailureReactor := func(virtFakeClient *fake.Clientset) {
				virtFakeClient.PrependReactor("put", "virtualmachineinstances/addvolume", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
					switch action := action.(type) {
					case kvtesting.PutAction[*v1.AddVolumeOptions]:
						_, err := virtFakeClient.Tracker().Get(action.GetResource(), action.GetNamespace(), action.GetName())
						Expect(err).NotTo(HaveOccurred())
						return true, nil, fmt.Errorf("conflict")
					default:
						Fail("unexpected action type on addvolume")
						return false, nil, nil
					}
				})
			}

			removeVolumeFailureReactor := func(virtFakeClient *fake.Clientset) {
				virtFakeClient.PrependReactor("put", "virtualmachineinstances/removevolume", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
					switch action := action.(type) {
					case kvtesting.PutAction[*v1.RemoveVolumeOptions]:
						_, err := virtFakeClient.Tracker().Get(action.GetResource(), action.GetNamespace(), action.GetName())
						Expect(err).NotTo(HaveOccurred())
						return true, nil, fmt.Errorf("conflict")
					default:
						Fail("unexpected action type on removevolume")
						return false, nil, nil
					}

				})
			}

			DescribeTable("should hotplug a vm", func(isRunning bool) {

				vm, vmi := watchtesting.DefaultVirtualMachine(isRunning)
				vm.Status.Created = true
				vm.Status.Ready = true
				vm.Status.VolumeRequests = []v1.VirtualMachineVolumeRequest{
					{
						AddVolumeOptions: &v1.AddVolumeOptions{
							Name:         "vol1",
							Disk:         &v1.Disk{},
							VolumeSource: &v1.HotplugVolumeSource{},
						},
					},
				}

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				if isRunning {
					watchtesting.MarkAsReady(vmi)
					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
					controller.vmiIndexer.Add(vmi)

					addVolumeReactor(virtFakeClient)
				}

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Spec.Template.Spec.Volumes[0].Name).To(Equal("vol1"))
				Expect(vm.Status.VolumeRequests).To(BeEmpty())

				if isRunning {
					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(vmi.Spec.Volumes[0].Name).To(Equal("vol1"))
				}
			},

				Entry("that is running", true),
				Entry("that is not running", false),
			)

			Context("add volume request", func() {
				It("should not be cleared when hotplug fails on Running VM", func() {
					By("Running VM")
					vm, vmi := watchtesting.DefaultVirtualMachine(true)
					vm.Status.Created = true
					vm.Status.Ready = true
					vm.Status.VolumeRequests = []v1.VirtualMachineVolumeRequest{
						{
							AddVolumeOptions: &v1.AddVolumeOptions{
								Name:         "vol1",
								Disk:         &v1.Disk{},
								VolumeSource: &v1.HotplugVolumeSource{},
							},
						},
					}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					watchtesting.MarkAsReady(vmi)
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
					controller.vmiIndexer.Add(vmi)

					By("Simulate a failure in hotplug")
					addVolumeFailureReactor(virtFakeClient)

					By("Not expecting to see a status update")
					sanityExecute(vm)

					By("Expecting to not clear volume requests")
					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.VolumeRequests).To(HaveLen(1), "Volume request should stay, otherwise hotplug will not retry")
				})

				It("should not be cleared when VM update fails on Running VM", func() {
					By("Running VM")
					vm, vmi := watchtesting.DefaultVirtualMachine(true)
					vm.Status.Created = true
					vm.Status.Ready = true
					vm.Status.VolumeRequests = []v1.VirtualMachineVolumeRequest{
						{
							AddVolumeOptions: &v1.AddVolumeOptions{
								Name:         "vol1",
								Disk:         &v1.Disk{},
								VolumeSource: &v1.HotplugVolumeSource{},
							},
						},
					}
					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					watchtesting.MarkAsReady(vmi)
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
					controller.vmiIndexer.Add(vmi)

					By("Simulate hotplug")
					addVolumeReactor(virtFakeClient)

					By("Simulate update failure")
					failVMSpecUpdate(virtFakeClient)

					sanityExecute(vm)

					By("Expecting Volume request not to be cleared")
					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.VolumeRequests).To(HaveLen(1), "Volume request should stay, otherwise hotplug will not retry")

					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(vmi.Spec.Volumes[0].Name).To(Equal("vol1"))
				})

				It("should be cleared when hotplug on Stopped VM", func() {
					By("Stopped VM")
					vm, _ := watchtesting.DefaultVirtualMachine(false)
					vm.Status.Created = false
					vm.Status.Ready = false
					vm.Status.VolumeRequests = []v1.VirtualMachineVolumeRequest{
						{
							AddVolumeOptions: &v1.AddVolumeOptions{
								Name:         "vol1",
								Disk:         &v1.Disk{},
								VolumeSource: &v1.HotplugVolumeSource{},
							},
						},
					}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					By("Expecting Volume to be added to VM")
					Expect(vm.Spec.Template.Spec.Volumes[0].Name).To(Equal("vol1"))
					By("Expecting Volume request to be cleared")
					Expect(vm.Status.VolumeRequests).To(BeEmpty(),
						"Volume request should stay, otherwise hotplug will not retry",
					)
				})

				It("should not be cleared when hotplug fails on Stopped VM", func() {
					By("Stopped VM")
					vm, _ := watchtesting.DefaultVirtualMachine(false)
					vm.Status.Created = false
					vm.Status.Ready = false
					vm.Status.VolumeRequests = []v1.VirtualMachineVolumeRequest{
						{
							AddVolumeOptions: &v1.AddVolumeOptions{
								Name:         "vol1",
								Disk:         &v1.Disk{},
								VolumeSource: &v1.HotplugVolumeSource{},
							},
						},
					}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					By("Simulate a conflict on Update")
					failVMSpecUpdate(virtFakeClient)

					sanityExecute(vm)
					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Spec.Template.Spec.Volumes).To(BeEmpty())
					By("Expecting Volume request to not be cleared")
					Expect(vm.Status.VolumeRequests).To(HaveLen(1),
						"Volume request should stay, otherwise hotplug will not retry",
					)
				})
			})

			Context("remove volume request", func() {
				It("should not be cleared when hotplug fails on Running VM", func() {
					By("Running VM with a disk and matching volume")
					vm, vmi := watchtesting.DefaultVirtualMachine(true)
					vm.Status.Created = true
					vm.Status.Ready = true
					volume := v1.Volume{
						Name: "vol1",
						ContainerDisk: &v1.ContainerDiskSource{
							Image: "random",
						},
					}
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, volume)
					vmi.Spec.Volumes = append(vmi.Spec.Volumes, volume)

					disk := v1.Disk{
						Name: "vol1",
						Disk: &v1.DiskTarget{},
					}
					vm.Spec.Template.Spec.Domain.Devices.Disks = append(vm.Spec.Template.Spec.Domain.Devices.Disks, disk)
					vmi.Spec.Domain.Devices.Disks = append(vmi.Spec.Domain.Devices.Disks, disk)

					vm.Status.VolumeRequests = []v1.VirtualMachineVolumeRequest{
						{
							RemoveVolumeOptions: &v1.RemoveVolumeOptions{
								Name: "vol1",
							},
						},
					}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					watchtesting.MarkAsReady(vmi)
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
					controller.vmiIndexer.Add(vmi)

					By("Simulate a un-hotplug failure")
					removeVolumeFailureReactor(virtFakeClient)

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					By("Expecting Volume request to not be cleared")
					Expect(vm.Status.VolumeRequests).To(HaveLen(1),
						"Volume request should stay, otherwise hotplug will not retry",
					)
				})

				It("should be cleared when hotplug on Stopped VM", func() {
					By("Stopped VM with a disk and matching volume")
					vm, _ := watchtesting.DefaultVirtualMachine(false)
					vm.Status.Created = false
					vm.Status.Ready = false

					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes,
						v1.Volume{
							Name: "vol1",
							ContainerDisk: &v1.ContainerDiskSource{
								Image: "random",
							},
						},
					)
					vm.Spec.Template.Spec.Domain.Devices.Disks = append(vm.Spec.Template.Spec.Domain.Devices.Disks,
						v1.Disk{
							Name: "vol1",
							Disk: &v1.DiskTarget{},
						},
					)
					vm.Status.VolumeRequests = []v1.VirtualMachineVolumeRequest{
						{
							RemoveVolumeOptions: &v1.RemoveVolumeOptions{
								Name: "vol1",
							},
						},
					}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					By("Expect the volume to be cleared")
					Expect(vm.Spec.Template.Spec.Volumes).To(BeEmpty())
					By("Expecting Volume request to not be cleared")
					Expect(vm.Status.VolumeRequests).To(BeEmpty())
				})

				It("should not be cleared when hotplug fails on Stopped VM", func() {
					By("Stopped VM with a disk and matching volume")
					vm, _ := watchtesting.DefaultVirtualMachine(false)
					vm.Status.Created = false
					vm.Status.Ready = false
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes,
						v1.Volume{
							Name: "vol1",
							ContainerDisk: &v1.ContainerDiskSource{
								Image: "random",
							},
						},
					)
					vm.Spec.Template.Spec.Domain.Devices.Disks = append(vm.Spec.Template.Spec.Domain.Devices.Disks,
						v1.Disk{
							Name: "vol1",
							Disk: &v1.DiskTarget{},
						},
					)
					vm.Status.VolumeRequests = []v1.VirtualMachineVolumeRequest{
						{
							RemoveVolumeOptions: &v1.RemoveVolumeOptions{
								Name: "vol1",
							},
						},
					}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					By("Simulate a conflict on VM update")
					failVMSpecUpdate(virtFakeClient)

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					By("Expecting a Volume request to not be cleared")
					Expect(vm.Status.VolumeRequests).To(HaveLen(1),
						"Volume request should stay, otherwise hotplug will not retry",
					)
				})
			})

			DescribeTable("should unhotplug a vm", func(isRunning bool) {
				vm, vmi := watchtesting.DefaultVirtualMachine(isRunning)
				vm.Status.Created = true
				vm.Status.Ready = true
				vm.Status.VolumeRequests = []v1.VirtualMachineVolumeRequest{
					{
						RemoveVolumeOptions: &v1.RemoveVolumeOptions{
							Name: "vol1",
						},
					},
				}
				vm.Spec.Template.Spec.Domain.Devices.Disks = append(vmi.Spec.Domain.Devices.Disks, v1.Disk{
					Name: "vol1",
				})
				vm.Spec.Template.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
					Name: "vol1",
					PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
						ClaimName: "testpvcdiskclaim"},
				})

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				if isRunning {
					vmi.Spec.Volumes = vm.Spec.Template.Spec.Volumes
					vmi.Spec.Domain.Devices.Disks = vm.Spec.Template.Spec.Domain.Devices.Disks
					watchtesting.MarkAsReady(vmi)
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
					controller.vmiIndexer.Add(vmi)

					removeVolumeReactor(virtFakeClient)
				}

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.VolumeRequests).To(BeEmpty())
				Expect(vm.Spec.Template.Spec.Volumes).To(BeEmpty())
			},

				Entry("that is running", true),
				Entry("that is not running", false),
			)

			DescribeTable("should clear VolumeRequests for added volumes that are satisfied", func(isRunning bool) {
				vm, vmi := watchtesting.DefaultVirtualMachine(isRunning)
				vm.Status.Created = true
				vm.Status.Ready = true
				vm.Status.VolumeRequests = []v1.VirtualMachineVolumeRequest{
					{
						AddVolumeOptions: &v1.AddVolumeOptions{
							Name:         "vol1",
							Disk:         &v1.Disk{},
							VolumeSource: &v1.HotplugVolumeSource{},
						},
					},
				}
				vm.Spec.Template.Spec.Domain.Devices.Disks = append(vmi.Spec.Domain.Devices.Disks, v1.Disk{
					Name: "vol1",
				})
				vm.Spec.Template.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
					Name: "vol1",
					PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
						ClaimName: "testpvcdiskclaim"},
				})

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				if isRunning {
					vmi.Spec.Volumes = vm.Spec.Template.Spec.Volumes
					vmi.Spec.Domain.Devices.Disks = vm.Spec.Template.Spec.Domain.Devices.Disks
					watchtesting.MarkAsReady(vmi)
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
					controller.vmiIndexer.Add(vmi)

					virtFakeClient.PrependReactor("put", "virtualmachineinstances/addvolume", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
						Fail("add volume should not be called")
						return false, nil, nil
					})
				}

				sanityExecute(vm)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.VolumeRequests).To(BeEmpty())
			},

				Entry("that is running", true),
				Entry("that is not running", false),
			)

			DescribeTable("should clear VolumeRequests for removed volumes that are satisfied", func(isRunning bool) {
				vm, vmi := watchtesting.DefaultVirtualMachine(isRunning)
				vm.Status.Created = true
				vm.Status.Ready = true
				vm.Status.VolumeRequests = []v1.VirtualMachineVolumeRequest{
					{
						RemoveVolumeOptions: &v1.RemoveVolumeOptions{
							Name: "vol1",
						},
					},
				}
				vm.Spec.Template.Spec.Volumes = []v1.Volume{}
				vm.Spec.Template.Spec.Domain.Devices.Disks = []v1.Disk{}

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				if isRunning {
					watchtesting.MarkAsReady(vmi)
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
					controller.vmiIndexer.Add(vmi)

					virtFakeClient.PrependReactor("put", "virtualmachineinstances/removevolume", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
						Fail("remove volume should not be called")
						return false, nil, nil
					})
				}

				sanityExecute(vm)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.VolumeRequests).To(BeEmpty())
			},

				Entry("that is running", true),
				Entry("that is not running", false),
			)
		})

		It("should not delete failed DataVolume for VirtualMachineInstance", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv2",
				},
			})

			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv1",
			})
			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv2",
			})
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			existingDataVolume1, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)
			existingDataVolume1.Namespace = "default"
			existingDataVolume1.Status.Phase = cdiv1.Failed

			existingDataVolume2, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[1], vm)
			existingDataVolume2.Namespace = "default"
			existingDataVolume2.Status.Phase = cdiv1.Succeeded

			controller.dataVolumeStore.Add(existingDataVolume1)
			controller.dataVolumeStore.Add(existingDataVolume2)

			deletionCount := 0

			shouldExpectDataVolumeDeletion(&deletionCount)

			sanityExecute(vm)

			Expect(deletionCount).To(Equal(0))
			testutils.ExpectEvent(recorder, virtcontroller.FailedDataVolumeImportReason)
		})

		It("should not delete failed DataVolume for VirtualMachineInstance unless deletion timestamp expires ", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv2",
				},
			})

			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv1",
			})
			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv2",
			})
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			existingDataVolume1, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)
			existingDataVolume1.Namespace = "default"
			existingDataVolume1.Status.Phase = cdiv1.Failed

			existingDataVolume2, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[1], vm)
			existingDataVolume2.Namespace = "default"
			existingDataVolume2.Status.Phase = cdiv1.Succeeded

			controller.dataVolumeStore.Add(existingDataVolume1)
			controller.dataVolumeStore.Add(existingDataVolume2)

			sanityExecute(vm)

			testutils.ExpectEvent(recorder, virtcontroller.FailedDataVolumeImportReason)
		})

		It("should handle failed DataVolume without Annotations", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv2",
				},
			})

			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv1",
			})
			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv2",
			})
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			existingDataVolume1, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)
			existingDataVolume1.Namespace = "default"
			existingDataVolume1.Status.Phase = cdiv1.Failed
			// explicitly delete the annotations field
			existingDataVolume1.Annotations = nil

			existingDataVolume2, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[1], vm)
			existingDataVolume2.Namespace = "default"
			existingDataVolume2.Status.Phase = cdiv1.Succeeded
			existingDataVolume2.Annotations = nil

			controller.dataVolumeStore.Add(existingDataVolume1)
			controller.dataVolumeStore.Add(existingDataVolume2)

			sanityExecute(vm)

			testutils.ExpectEvent(recorder, virtcontroller.FailedDataVolumeImportReason)
		})

		DescribeTable("should start VMI once DataVolumes are complete", func(runStrategy v1.VirtualMachineRunStrategy) {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})
			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv1",
			})
			vm.Spec.Running = nil
			vm.Spec.RunStrategy = &runStrategy

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())

			shouldExpectDataVolumeCreation(vm.UID, map[string]string{"kubevirt.io/created-by": string(vm.UID)}, nil, new(0))

			addVirtualMachine(vm)
			sanityExecute(vm)
			testutils.ExpectEvent(recorder, SuccessfulDataVolumeCreateReason)

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(MatchError(ContainSubstring("not found")))

			dv, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)
			dv.Namespace = "default"
			dv.Status.Phase = cdiv1.Succeeded

			controller.dataVolumeStore.Add(dv)
			controller.addDataVolume(dv)
			sanityExecute(vm)

			Expect(virtFakeClient.Actions()).To(WithTransform(func(actions []testing.Action) []testing.Action {
				var patchActions []testing.Action
				for _, action := range actions {
					if action.GetVerb() == "update" &&
						action.GetResource().Resource == "virtualmachines" &&
						action.GetSubresource() == "status" {
						patchActions = append(patchActions, action)
					}
				}
				return patchActions
			}, Not(BeEmpty())))

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())

			Expect(vm.Status.Created).To(BeFalse())
			Expect(vm.Status.Ready).To(BeFalse())

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())

			testutils.ExpectEvent(recorder, common.SuccessfulCreateVirtualMachineReason)
		},
			Entry("with runStrategy set to Always", v1.RunStrategyAlways),
			Entry("with runStrategy set to Once", v1.RunStrategyOnce),
			Entry("with runStrategy set to RerunOnFailure", v1.RunStrategyRerunOnFailure),
		)

		It("should start VMI once DataVolumes (not templates) are complete", func() {

			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})
			dvt := v1.DataVolumeTemplateSpec{
				Name: "dv1",
			}

			existingDataVolume, _ := watchutil.CreateDataVolumeManifest(virtClient, dvt, vm)

			existingDataVolume.OwnerReferences = nil
			existingDataVolume.Namespace = "default"
			existingDataVolume.Status.Phase = cdiv1.Succeeded

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)
			controller.dataVolumeStore.Add(existingDataVolume)

			sanityExecute(vm)
			testutils.ExpectEvent(recorder, common.SuccessfulCreateVirtualMachineReason)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())
			// TODO expect update status is called
			Expect(vm.Status.Created).To(BeFalse())
			Expect(vm.Status.Ready).To(BeFalse())

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("should start VMI once DataVolumes are complete or WaitForFirstConsumer", func() {
			// WaitForFirstConsumer state can only be handled by VMI

			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})
			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv1",
			})

			existingDataVolume, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)

			existingDataVolume.Namespace = "default"
			existingDataVolume.Status.Phase = cdiv1.WaitForFirstConsumer

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			controller.dataVolumeStore.Add(existingDataVolume)

			sanityExecute(vm)
			testutils.ExpectEvent(recorder, common.SuccessfulCreateVirtualMachineReason)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())
			// TODO // expect update status is called
			Expect(vm.Status.Created).To(BeFalse())
			Expect(vm.Status.Ready).To(BeFalse())

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("should Not delete Datavolumes when VMI is stopped", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(false)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})
			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv1",
			})

			existingDataVolume, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)

			existingDataVolume.Namespace = "default"
			existingDataVolume.Status.Phase = cdiv1.Succeeded

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())

			addVirtualMachine(vm)

			controller.dataVolumeStore.Add(existingDataVolume)

			vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)
			testutils.ExpectEvent(recorder, common.SuccessfulDeleteVirtualMachineReason)

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(MatchError(ContainSubstring("not found")))
		})

		DescribeTable("should create multiple DataVolumes for VirtualMachineInstance when running", func(running bool, anno string, shouldCreate bool) {
			vm, _ := watchtesting.DefaultVirtualMachine(running)
			if anno != "" {
				if vm.Annotations == nil {
					vm.Annotations = make(map[string]string)
				}
				vm.Annotations[v1.ImmediateDataVolumeCreation] = anno
			}
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv2",
				},
			})

			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv1",
			})
			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv2",
			})

			vm.Status.PrintableStatus = v1.VirtualMachineStatusStopped
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			createCount := 0
			shouldExpectDataVolumeCreation(vm.UID, map[string]string{"kubevirt.io/created-by": string(vm.UID)}, map[string]string{}, &createCount)

			sanityExecute(vm)
			if shouldCreate {
				Expect(createCount).To(Equal(2))
				testutils.ExpectEvent(recorder, SuccessfulDataVolumeCreateReason)
			} else {
				Expect(createCount).To(Equal(0))
			}
		},
			Entry("when VM is running no annotation", true, "", true),
			Entry("when VM stopped no annotation", false, "", true),
			Entry("when VM is running annotation true", true, "true", true),
			Entry("when VM stopped annotation true", false, "true", true),
			Entry("when VM is running annotation false", true, "false", true),
			Entry("when VM stopped annotation false", false, "false", false),
		)

		DescribeTable("should properly handle PVC existing before DV created", func(annotations map[string]string, expectedCreations int, initFunc func()) {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})

			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv1",
			})

			vm.Status.PrintableStatus = v1.VirtualMachineStatusStopped
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			pvc := k8sv1.PersistentVolumeClaim{
				Name:        "dv1",
				Namespace:   vm.Namespace,
				Annotations: annotations,
				Status: k8sv1.PersistentVolumeClaimStatus{
					Phase: k8sv1.ClaimBound,
				},
			}
			Expect(controller.pvcStore.Add(&pvc)).To(Succeed())

			createCount := 0
			if expectedCreations > 0 {
				shouldExpectDataVolumeCreation(vm.UID, map[string]string{"kubevirt.io/created-by": string(vm.UID)}, map[string]string{}, &createCount)
			}

			if initFunc != nil {
				initFunc()
			}

			sanityExecute(vm)
			Expect(createCount).To(Equal(expectedCreations))
			if expectedCreations > 0 {
				testutils.ExpectEvent(recorder, SuccessfulDataVolumeCreateReason)
			}
		},
			Entry("when PVC has no annotation", map[string]string{}, 1, nil),
			Entry("when PVC has owned by annotation and CDI does not support adoption", map[string]string{}, 0, shouldFailDataVolumeCreationClaimAlreadyExists),
		)

		DescribeTable("should properly set priority class", func(dvPriorityClass, vmPriorityClass, expectedPriorityClass string) {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})

			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name: "dv1",
				Spec: cdiv1.DataVolumeSpec{
					PriorityClassName: dvPriorityClass,
				},
			})
			vm.Spec.Template.Spec.PriorityClassName = vmPriorityClass
			vm.Status.PrintableStatus = v1.VirtualMachineStatusStopped

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			createCount := 0
			shouldExpectDataVolumeCreationPriorityClass(vm.UID, map[string]string{"kubevirt.io/created-by": string(vm.UID)}, map[string]string{}, expectedPriorityClass, &createCount)

			sanityExecute(vm)
			Expect(createCount).To(Equal(1))
			testutils.ExpectEvent(recorder, SuccessfulDataVolumeCreateReason)
		},
			Entry("when dv priorityclass is not defined and VM priorityclass is defined", "", "vmpriority", "vmpriority"),
			Entry("when dv priorityclass is defined and VM priorityclass is defined", "dvpriority", "vmpriority", "dvpriority"),
			Entry("when dv priorityclass is defined and VM priorityclass is not defined", "dvpriority", "", "dvpriority"),
			Entry("when dv priorityclass is not defined and VM priorityclass is not defined", "", "", ""),
		)

		Context("crashloop backoff tests", func() {

			It("should track start failures when VMIs fail without hitting running state", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vmi.UID = "123"
				vmi.Status.Phase = v1.Failed

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				controller.vmiIndexer.Add(vmi)

				shouldExpectVMIFinalizerRemoval()

				sanityExecute(vm)

				testutils.ExpectEvent(recorder, common.SuccessfulDeleteVirtualMachineReason)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())

				Expect(vm.Status.StartFailure).ToNot(BeNil())
				Expect(vm.Status.StartFailure.RetryAfterTimestamp).ToNot(BeNil())
				Expect(vm.Status.StartFailure.LastFailedVMIUID).To(Equal(vmi.UID))
				Expect(vm.Status.StartFailure.ConsecutiveFailCount).To(Equal(1))
			})

			It("should not count a failed resume from a saved state as a start failure", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vmi.Status.Phase = v1.Failed
				vmi.Spec.SavedStateSource = &v1.SavedStateSource{ClaimName: "state", FileName: "domain-0123456789ab.save"}
				vmi.Status.SavedState = &v1.VirtualMachineInstanceSavedStateStatus{Phase: v1.SavedStateRestoreFailed}
				syncStartFailureStatus(vm, vmi)
				Expect(vm.Status.StartFailure).To(BeNil(), "a discard must boot the VM without a crash loop backoff")
			})

			It("should track a new start failures when a new VMI fails without hitting running state", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vmi.UID = "456"
				vmi.Status.Phase = v1.Failed

				oldRetry := time.Now().Add(-300 * time.Second)
				vm.Status.StartFailure = &v1.VirtualMachineStartFailure{
					LastFailedVMIUID:     "123",
					ConsecutiveFailCount: 1,
					RetryAfterTimestamp: &metav1.Time{
						Time: oldRetry,
					},
				}

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				controller.vmiIndexer.Add(vmi)

				shouldExpectVMIFinalizerRemoval()

				sanityExecute(vm)

				testutils.ExpectEvent(recorder, common.SuccessfulDeleteVirtualMachineReason)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())

				Expect(vm.Status.StartFailure).ToNot(BeNil())
				Expect(vm.Status.StartFailure.RetryAfterTimestamp).ToNot(BeNil())
				Expect(vm.Status.StartFailure.RetryAfterTimestamp.Time).ToNot(Equal(oldRetry))
				Expect(vm.Status.StartFailure.LastFailedVMIUID).To(Equal(vmi.UID))
				Expect(vm.Status.StartFailure.ConsecutiveFailCount).To(Equal(2))
			})

			It("should clear start failures when VMI hits running state", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vmi.UID = "456"
				vmi.Status.Phase = v1.Running
				vmi.Status.PhaseTransitionTimestamps = []v1.VirtualMachineInstancePhaseTransitionTimestamp{
					{
						Phase:                    v1.Running,
						PhaseTransitionTimestamp: metav1.Now(),
					},
				}

				oldRetry := time.Now().Add(-300 * time.Second)
				vm.Status.StartFailure = &v1.VirtualMachineStartFailure{
					LastFailedVMIUID:     "123",
					ConsecutiveFailCount: 1,
					RetryAfterTimestamp: &metav1.Time{
						Time: oldRetry,
					},
				}

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				controller.vmiIndexer.Add(vmi)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.StartFailure).To(BeNil())

				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
			})

			DescribeTable("should clear existing start failures when runStrategy is halted or manual", func(runStrategy v1.VirtualMachineRunStrategy) {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vmi.UID = "456"
				vmi.Status.Phase = v1.Failed
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = &runStrategy

				oldRetry := time.Now().Add(300 * time.Second)
				vm.Status.StartFailure = &v1.VirtualMachineStartFailure{
					LastFailedVMIUID:     "123",
					ConsecutiveFailCount: 1,
					RetryAfterTimestamp: &metav1.Time{
						Time: oldRetry,
					},
				}

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				controller.vmiIndexer.Add(vmi)

				shouldExpectVMIFinalizerRemoval()

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())

				if runStrategy == v1.RunStrategyHalted || runStrategy == v1.RunStrategyManual {
					Expect(vm.Status.StartFailure).To(BeNil())
				} else {
					Expect(vm.Status.StartFailure).ToNot(BeNil())
				}

				if runStrategy == v1.RunStrategyRerunOnFailure {
					Expect(vm.Status.StateChangeRequests).To(ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"Action": Equal(v1.StateChangeRequestAction("Start")),
					})))
				}

				if runStrategy != v1.RunStrategyManual && runStrategy != v1.RunStrategyOnce {
					testutils.ExpectEvent(recorder, common.SuccessfulDeleteVirtualMachineReason)
				}
			},

				Entry("runStrategyHalted", v1.RunStrategyHalted),
				Entry("always", v1.RunStrategyAlways),
				Entry("manual", v1.RunStrategyManual),
				Entry("rerunOnFailure", v1.RunStrategyRerunOnFailure),
				Entry("once", v1.RunStrategyOnce),
			)

			DescribeTable("should calculated expected backoff delay", func(failCount, minExpectedDelay int, maxExpectedDelay int) {

				for range 1000 {
					delay := calculateStartBackoffTime(failCount, defaultMaxCrashLoopBackoffDelaySeconds)

					// check that minExpectedDelay <= delay <= maxExpectedDelay
					Expect(delay).To(And(BeNumerically(">=", minExpectedDelay), BeNumerically("<=", maxExpectedDelay)))
				}
			},

				Entry("failCount 0", 0, 10, 15),
				Entry("failCount 1", 1, 10, 15),
				Entry("failCount 2", 2, 40, 60),
				Entry("failCount 3", 3, 90, 135),
				Entry("failCount 4", 4, 160, 240),
				Entry("failCount 5", 5, 250, 300),
				Entry("failCount 6", 6, 300, 300),
			)

			DescribeTable("has start failure backoff expired", func(vmFunc func() *v1.VirtualMachine, expected int64) {
				vm := vmFunc()
				seconds := startFailureBackoffTimeLeft(vm)

				// since the tests all run in parallel, it's difficult to
				// do precise timing. We use a tolerance of 2 seconds to account
				// for some delays in test execution and make sure the calculation
				// falls within the ballpark of what we expect.
				const tolerance = 2
				Expect(seconds).To(BeNumerically("~", expected, tolerance))
				Expect(seconds).To(BeNumerically(">=", 0))
			},

				Entry("no vm start failures",
					func() *v1.VirtualMachine {
						return &v1.VirtualMachine{}
					},
					int64(0)),
				Entry("vm failure waiting 300 seconds",
					func() *v1.VirtualMachine {
						return &v1.VirtualMachine{
							Status: v1.VirtualMachineStatus{
								StartFailure: &v1.VirtualMachineStartFailure{
									RetryAfterTimestamp: &metav1.Time{
										Time: time.Now().Add(300 * time.Second),
									},
								},
							},
						}
					},
					int64(300)),
				Entry("vm failure 300 seconds past retry time",
					func() *v1.VirtualMachine {
						return &v1.VirtualMachine{
							Status: v1.VirtualMachineStatus{
								StartFailure: &v1.VirtualMachineStartFailure{
									RetryAfterTimestamp: &metav1.Time{
										Time: time.Now().Add(-300 * time.Second),
									},
								},
							},
						}
					},
					int64(0)),
			)
		})

		Context("clone authorization tests", func() {
			dv1 := &v1.DataVolumeTemplateSpec{
				Name: "dv1",
				Spec: cdiv1.DataVolumeSpec{
					Source: &cdiv1.DataVolumeSource{
						PVC: &cdiv1.DataVolumeSourcePVC{
							Namespace: "ns1",
							Name:      "source-pvc",
						},
					},
				},
			}

			dv2 := &v1.DataVolumeTemplateSpec{
				Name: "dv2",
				Spec: cdiv1.DataVolumeSpec{
					Source: &cdiv1.DataVolumeSource{
						PVC: &cdiv1.DataVolumeSourcePVC{
							Name: "source-pvc",
						},
					},
				},
			}

			ds := &cdiv1.DataSource{
				Namespace: "ns2",
				Name:      "source-ref",
				Spec: cdiv1.DataSourceSpec{
					Source: cdiv1.DataSourceSource{
						PVC: &cdiv1.DataVolumeSourcePVC{
							Namespace: "ns1",
							Name:      "source-pvc",
						},
					},
				},
			}

			dv3 := &v1.DataVolumeTemplateSpec{
				Name: "dv3",
				Spec: cdiv1.DataVolumeSpec{
					SourceRef: &cdiv1.DataVolumeSourceRef{
						Kind:      "DataSource",
						Namespace: &ds.Namespace,
						Name:      ds.Name,
					},
				},
			}

			serviceAccountVol := &v1.Volume{
				Name: "sa",
				ServiceAccount: &v1.ServiceAccountVolumeSource{
					ServiceAccountName: "sa",
				},
			}

			DescribeTable("create clone DataVolume for VirtualMachineInstance", func(dv *v1.DataVolumeTemplateSpec, saVol *v1.Volume, ds *cdiv1.DataSource, fail, sourcePVC bool) {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes,
					v1.Volume{
						Name: "test1",
						DataVolume: &v1.DataVolumeSource{
							Name: dv.Name,
						},
					},
				)

				if saVol != nil {
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, *saVol)
				}

				vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, *dv)

				vm.Status.PrintableStatus = v1.VirtualMachineStatusStopped
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				createCount := 0
				shouldExpectDataVolumeCreation(vm.UID, map[string]string{"kubevirt.io/created-by": string(vm.UID)}, map[string]string{}, &createCount)

				if ds != nil {
					cdiClient.PrependReactor("get", "datasources", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
						ga := action.(testing.GetAction)
						Expect(ga.GetNamespace()).To(Equal(ds.Namespace))
						Expect(ga.GetName()).To(Equal(ds.Name))
						return true, ds, nil
					})

					cdiClient.PrependReactor("create", "datavolumes", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
						ca := action.(testing.CreateAction)
						dv := ca.GetObject().(*cdiv1.DataVolume)
						Expect(dv.Spec.SourceRef).To(BeNil())
						Expect(dv.Spec.Source).ToNot(BeNil())
						Expect(dv.Spec.Source.PVC).ToNot(BeNil())
						Expect(dv.Spec.Source.PVC.Namespace).To(Equal(ds.Spec.Source.PVC.Namespace))
						Expect(dv.Spec.Source.PVC.Name).To(Equal(ds.Spec.Source.PVC.Name))
						return false, ds, nil
					})
				}

				// Add source PVC to cache
				if sourcePVC {
					pvc := k8sv1.PersistentVolumeClaim{}
					if dv.Spec.Source != nil {
						pvc.Name = dv.Spec.Source.PVC.Name
						pvc.Namespace = dv.Spec.Source.PVC.Namespace
					} else {
						pvc.Name = ds.Spec.Source.PVC.Name
						pvc.Namespace = ds.Spec.Source.PVC.Namespace
					}
					if pvc.Namespace == "" {
						pvc.Namespace = vm.Namespace
					}
					Expect(controller.pvcStore.Add(&pvc)).To(Succeed())
				}

				controller.cloneAuthFunc = func(dv *cdiv1.DataVolume, requestNamespace, requestName string, proxy cdiv1.AuthorizationHelperProxy, saNamespace, saName string) (bool, string, error) {
					k8sClient.Fake.PrependReactor("create", "subjectaccessreviews", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
						return true, &authorizationv1.SubjectAccessReview{
							Status: authorizationv1.SubjectAccessReviewStatus{
								Allowed: true,
							},
						}, nil
					})
					response, err := dv.AuthorizeSA(requestNamespace, requestName, proxy, saNamespace, saName)
					Expect(err).ToNot(HaveOccurred())
					if dv.Spec.Source != nil {
						if dv.Spec.Source.PVC.Namespace != "" {
							Expect(response.Handler.SourceNamespace).Should(Equal(dv.Spec.Source.PVC.Namespace))
						} else {
							Expect(response.Handler.SourceNamespace).Should(Equal(vm.Namespace))
						}

						Expect(response.Handler.SourceName).Should(Equal(dv.Spec.Source.PVC.Name))
					} else {
						Expect(response.Handler.SourceNamespace).Should(Equal(ds.Spec.Source.PVC.Namespace))
						Expect(response.Handler.SourceName).Should(Equal(ds.Spec.Source.PVC.Name))
					}

					Expect(saNamespace).Should(Equal(vm.Namespace))

					if saVol != nil {
						Expect(saName).Should(Equal("sa"))
					} else {
						Expect(saName).Should(Equal("default"))
					}

					if fail {
						return false, "Authorization failed", nil
					}

					return true, "", nil
				}

				sanityExecute(vm)
				if fail {
					Expect(createCount).To(Equal(0))
					testutils.ExpectEvent(recorder, UnauthorizedDataVolumeCreateReason)
				} else {
					if !sourcePVC {
						testutils.ExpectEvent(recorder, SourcePVCNotAvailabe)
					}
					Expect(createCount).To(Equal(1))
					testutils.ExpectEvent(recorder, SuccessfulDataVolumeCreateReason)
				}
			},
				Entry("with auth, source PVC and source namespace defined", dv1, serviceAccountVol, nil, false, true),
				Entry("with auth and no source namespace defined", dv2, serviceAccountVol, nil, false, true),
				Entry("with auth and source namespace no serviceaccount defined", dv1, nil, nil, false, true),
				Entry("with no auth and source namespace defined", dv1, serviceAccountVol, nil, true, true),
				Entry("with auth, source PVC, datasource and source namespace defined", dv3, serviceAccountVol, ds, false, true),
				Entry("with auth, datasource and source namespace but no source PVC", dv3, serviceAccountVol, ds, false, false),
			)
		})

		It("should create VMI with vmRevision", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Generation = 1

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			vmRevision := createVMRevision(vm)
			expectControllerRevisionCreation(vmRevision)

			sanityExecute(vm)

			//TODO expect update status is called
			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())
			Expect(vm.Status.Created).To(BeFalse())
			Expect(vm.Status.Ready).To(BeFalse())

			testutils.ExpectEvent(recorder, common.SuccessfulCreateVirtualMachineReason)

			vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(vmi.Status.VirtualMachineRevisionName).To(Equal(vmRevision.Name))
		})

		It("should delete older vmRevision and create VMI with new one", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Generation = 1
			oldVMRevision := createVMRevision(vm)

			vm.Generation = 2
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)
			vmRevision := createVMRevision(vm)

			expectControllerRevisionList(oldVMRevision)
			expectControllerRevisionDelete(oldVMRevision)
			expectControllerRevisionCreation(vmRevision)

			sanityExecute(vm)

			//TODO expect update status is called
			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())
			Expect(vm.Status.Created).To(BeFalse())
			Expect(vm.Status.Ready).To(BeFalse())

			testutils.ExpectEvent(recorder, common.SuccessfulCreateVirtualMachineReason)

			vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(vmi.Status.VirtualMachineRevisionName).To(Equal(vmRevision.Name))
		})

		Context("VM generation tests", func() {

			DescribeTable("should add the generation annotation onto the VMI", func(startingAnnotations map[string]string, endAnnotations map[string]string) {
				_, vmi := watchtesting.DefaultVirtualMachine(true)
				vmi.ObjectMeta.Annotations = startingAnnotations

				annotations := endAnnotations
				setGenerationAnnotationOnVmi(6, vmi)
				Expect(vmi.ObjectMeta.Annotations).To(Equal(annotations))
			},
				Entry("with previous annotations", map[string]string{"test": "test"}, map[string]string{"test": "test", v1.VirtualMachineGenerationAnnotation: "6"}),
				Entry("without previous annotations", map[string]string{}, map[string]string{v1.VirtualMachineGenerationAnnotation: "6"}),
			)

			DescribeTable("should add generation annotation during VMI creation", func(runStrategy v1.VirtualMachineRunStrategy) {
				vm, _ := watchtesting.DefaultVirtualMachine(true)

				vm.Spec.Running = nil
				vm.Spec.RunStrategy = &runStrategy
				vm.Generation = 3

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())

				addVirtualMachine(vm)

				sanityExecute(vm)

				//TODO expect update status is called
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.Created).To(BeFalse())
				Expect(vm.Status.Ready).To(BeFalse())

				if runStrategy == v1.RunStrategyRerunOnFailure || runStrategy == v1.RunStrategyAlways {
					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vmi).ToNot(BeNil())
				}

				testutils.ExpectEvent(recorder, common.SuccessfulCreateVirtualMachineReason)

				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				annotations := map[string]string{v1.VirtualMachineGenerationAnnotation: "3"}
				Expect(vmi.ObjectMeta.Annotations).To(Equal(annotations))
			},

				Entry("with run strategy Always", v1.RunStrategyAlways),
				Entry("with run strategy Once", v1.RunStrategyOnce),
				Entry("with run strategy RerunOnFailure", v1.RunStrategyRerunOnFailure),
			)

			It("should patch the generation annotation onto the vmi", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vmi.ObjectMeta.Annotations = nil
				addVirtualMachine(vm)

				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				controller.vmiIndexer.Add(vmi)

				_, err = controller.patchVmGenerationAnnotationOnVmi(4, vmi)
				Expect(err).ToNot(HaveOccurred())

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi.Annotations).To(HaveKeyWithValue("kubevirt.io/vm-generation", "4"))
			})

			DescribeTable("should get the generation annotation from the vmi", func(annotations map[string]string, desiredGeneration *string, desiredErr error) {
				_, vmi := watchtesting.DefaultVirtualMachine(true)
				vmi.ObjectMeta.Annotations = annotations

				gen, err := getGenerationAnnotation(vmi)
				if desiredGeneration == nil {
					Expect(gen).To(BeNil())
				} else {
					Expect(gen).To(Equal(desiredGeneration))
				}
				if desiredErr == nil {
					Expect(err).ToNot(HaveOccurred())
				} else {
					Expect(err).To(Equal(desiredErr))
				}
			},
				Entry("with only one entry in the annotations", map[string]string{v1.VirtualMachineGenerationAnnotation: "6"}, new("6"), nil),
				Entry("with multiple entries in the annotations", map[string]string{"test": "test", v1.VirtualMachineGenerationAnnotation: "5"}, new("5"), nil),
				Entry("with no generation annotation existing", map[string]string{"test": "testing"}, nil, nil),
				Entry("with empty annotations map", map[string]string{}, nil, nil),
			)

			DescribeTable("should parse generation from vm controller revision name", func(name string, desiredGeneration *int64) {

				gen := parseGeneration(name, log.DefaultLogger())
				if desiredGeneration == nil {
					Expect(gen).To(BeNil())
				} else {
					Expect(gen).To(Equal(desiredGeneration))
				}
			},
				Entry("with standard name", getVMRevisionName("9160e5de-2540-476a-86d9-af0081aee68a", 3), new(int64(3))),
				Entry("with one dash in name", getVMRevisionName("abcdef", 5), new(int64(5))),
				Entry("with no dash in name", "12345", nil),
				Entry("with ill formatted generation", "123-456-2b3b", nil),
			)

			Context("conditionally bump generation tests", func() {
				// Needed for the default values in each Entry(..)
				vm, vmi := watchtesting.DefaultVirtualMachine(true)

				BeforeEach(func() {
					// Reset every time
					vm, vmi = watchtesting.DefaultVirtualMachine(true)
				})

				DescribeTable("should conditionally bump the generation annotation on the vmi", func(initialAnnotations map[string]string, desiredAnnotations map[string]string, revisionVmSpec v1.VirtualMachineSpec, newVMSpec v1.VirtualMachineSpec, vmGeneration int64, desiredErr error, expectPatch bool) {
					// Spec and generation for the vmRevision and 'old' objects
					vmi.ObjectMeta.Annotations = initialAnnotations
					vm.Generation = 1
					vm.Spec = revisionVmSpec

					crName, err := controller.createVMRevision(vm)
					Expect(err).ToNot(HaveOccurred())

					_, err = virtClient.AppsV1().ControllerRevisions(vm.Namespace).Get(context.Background(), crName, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())

					vmi.Status.VirtualMachineRevisionName = crName

					addVirtualMachine(vm)

					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
					controller.vmiIndexer.Add(vmi)

					// This is the 'updated' details on the vm
					vm.Generation = vmGeneration
					vm.Spec = newVMSpec

					_, err = controller.conditionallyBumpGenerationAnnotationOnVmi(vm, vmi)
					if desiredErr == nil {
						Expect(err).ToNot(HaveOccurred())
					} else {
						Expect(err).To(Equal(desiredErr))
					}

					// TODO patch should not be called if expectPatch == false
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					Expect(vmi.Annotations).To(Equal(desiredAnnotations))

				},
					Entry(
						"with generation and template staying the same",
						map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
						map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
						v1.VirtualMachineSpec{
							Running: func(b bool) *bool { return &b }(true),
							Template: &v1.VirtualMachineInstanceTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:   vm.ObjectMeta.Name,
									Labels: vm.ObjectMeta.Labels,
								},
								Spec: v1.VirtualMachineInstanceSpec{
									Domain: v1.DomainSpec{
										CPU: &v1.CPU{
											Cores: 4,
										},
									},
								},
							},
						},
						v1.VirtualMachineSpec{
							Running: func(b bool) *bool { return &b }(true),
							Template: &v1.VirtualMachineInstanceTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:   vm.ObjectMeta.Name,
									Labels: vm.ObjectMeta.Labels,
								},
								Spec: v1.VirtualMachineInstanceSpec{
									Domain: v1.DomainSpec{
										CPU: &v1.CPU{
											Cores: 4,
										},
									},
								},
							},
						},
						int64(2),
						nil,
						false, // Expect no patch
					),
					Entry(
						"with generation increasing and a change in template",
						map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
						map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
						v1.VirtualMachineSpec{
							Running: func(b bool) *bool { return &b }(true),
							Template: &v1.VirtualMachineInstanceTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:   vmi.ObjectMeta.Name,
									Labels: vmi.ObjectMeta.Labels,
								},
								Spec: v1.VirtualMachineInstanceSpec{
									Domain: v1.DomainSpec{
										CPU: &v1.CPU{
											Cores: 4,
										},
									},
								},
							},
						},
						v1.VirtualMachineSpec{
							Running: func(b bool) *bool { return &b }(true),
							Template: &v1.VirtualMachineInstanceTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:   vmi.ObjectMeta.Name,
									Labels: vmi.ObjectMeta.Labels,
								},
								Spec: v1.VirtualMachineInstanceSpec{
									Domain: v1.DomainSpec{
										CPU: &v1.CPU{
											Cores: 3,
										},
									},
								},
							},
						},
						int64(3),
						nil,
						false, // No patch because template has changed
					),
					Entry(
						"with generation increasing and no change in template",
						map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
						map[string]string{v1.VirtualMachineGenerationAnnotation: "3"},
						v1.VirtualMachineSpec{
							Running: func(b bool) *bool { return &b }(true),
							Template: &v1.VirtualMachineInstanceTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:   vmi.ObjectMeta.Name,
									Labels: vmi.ObjectMeta.Labels,
								},
								Spec: v1.VirtualMachineInstanceSpec{
									Domain: v1.DomainSpec{
										CPU: &v1.CPU{
											Cores: 4,
										},
									},
								},
							},
						},
						v1.VirtualMachineSpec{
							Running: func(b bool) *bool { return &b }(true),
							Template: &v1.VirtualMachineInstanceTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:   vmi.ObjectMeta.Name,
									Labels: vmi.ObjectMeta.Labels,
								},
								Spec: v1.VirtualMachineInstanceSpec{
									Domain: v1.DomainSpec{
										CPU: &v1.CPU{
											Cores: 4,
										},
									},
								},
							},
						},
						int64(3),
						nil,
						true, // Patch since there is no change and we can bump
					),
					Entry(
						"with generation increasing, no change in template, and run strategy changing",
						map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
						map[string]string{v1.VirtualMachineGenerationAnnotation: "7"},
						v1.VirtualMachineSpec{
							RunStrategy: func(rs v1.VirtualMachineRunStrategy) *v1.VirtualMachineRunStrategy { return &rs }(v1.RunStrategyAlways),
							Running:     func(b bool) *bool { return &b }(true),
							Template: &v1.VirtualMachineInstanceTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:   vmi.ObjectMeta.Name,
									Labels: vmi.ObjectMeta.Labels,
								},
								Spec: v1.VirtualMachineInstanceSpec{
									Domain: v1.DomainSpec{
										CPU: &v1.CPU{
											Cores: 4,
										},
									},
								},
							},
						},
						v1.VirtualMachineSpec{
							RunStrategy: func(rs v1.VirtualMachineRunStrategy) *v1.VirtualMachineRunStrategy { return &rs }(v1.RunStrategyRerunOnFailure),
							Running:     func(b bool) *bool { return &b }(true),
							Template: &v1.VirtualMachineInstanceTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:   vmi.ObjectMeta.Name,
									Labels: vmi.ObjectMeta.Labels,
								},
								Spec: v1.VirtualMachineInstanceSpec{
									Domain: v1.DomainSpec{
										CPU: &v1.CPU{
											Cores: 4,
										},
									},
								},
							},
						},
						int64(7),
						nil,
						true, // Patch since only template matters, not run strategy
					),
				)
			})

			DescribeTable("should sync the generation info", func(initialAnnotations map[string]string, desiredAnnotations map[string]string, revisionVmGeneration int64, vmGeneration int64, desiredErr error, expectPatch bool, desiredObservedGeneration int64, desiredDesiredGeneration int64) {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vmi.ObjectMeta.Annotations = initialAnnotations
				vm.Generation = revisionVmGeneration

				crName, err := controller.createVMRevision(vm)
				Expect(err).ToNot(HaveOccurred())

				vmi.Status.VirtualMachineRevisionName = crName

				addVirtualMachine(vm)

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				controller.vmiIndexer.Add(vmi)

				vm.Generation = vmGeneration

				_, err = controller.syncGenerationInfo(vm, vmi, log.DefaultLogger())
				if desiredErr == nil {
					Expect(err).ToNot(HaveOccurred())
				} else {
					Expect(err).To(Equal(desiredErr))
				}

				Expect(vm.Status.ObservedGeneration).To(Equal(desiredObservedGeneration))
				Expect(vm.Status.DesiredGeneration).To(Equal(desiredDesiredGeneration))

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi.Annotations).To(Equal(desiredAnnotations))
			},
				Entry(
					"with annotation existing - generation updates",
					map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
					map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
					int64(2),
					int64(3),
					nil,
					false,
					int64(2),
					int64(3),
				),
				Entry(
					"with annotation existing - generation does not change",
					map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
					map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
					int64(2),
					int64(2),
					nil,
					false,
					int64(2),
					int64(2),
				),
				Entry(
					// In this case the annotation should be back filled from the revision
					"with annotation existing - ill formatted generation annotation",
					map[string]string{v1.VirtualMachineGenerationAnnotation: "2b3c"},
					map[string]string{v1.VirtualMachineGenerationAnnotation: "3"},
					int64(3),
					int64(3),
					nil,
					true,
					int64(3),
					int64(3),
				),
				Entry(
					"with annotation not existing - generation updates and patches vmi",
					nil,
					map[string]string{v1.VirtualMachineGenerationAnnotation: "3"},
					int64(3),
					int64(4),
					nil,
					true,
					int64(3),
					int64(4),
				),
				Entry(
					"with annotation not existing - generation does not update and patches vmi",
					nil,
					map[string]string{v1.VirtualMachineGenerationAnnotation: "7"},
					int64(7),
					int64(7),
					nil,
					true,
					int64(7),
					int64(7),
				),
			)

			Context("generation tests with Execute()", func() {
				// Needed for the default values in each Entry(..)
				vm, vmi := watchtesting.DefaultVirtualMachine(true)

				BeforeEach(func() {
					// Reset every time
					vm, vmi = watchtesting.DefaultVirtualMachine(true)
				})

				type testCase struct {
					initialAnnotations        map[string]string
					desiredAnnotations        map[string]string
					revisionVmSpec            v1.VirtualMachineSpec
					newVMSpec                 v1.VirtualMachineSpec
					revisionVmGeneration      int64
					vmGeneration              int64
					desiredErr                error
					expectPatch               bool
					desiredObservedGeneration int64
					desiredDesiredGeneration  int64
				}

				DescribeTable("should update annotations and sync during Execute()", func(tcase testCase) {
					vmi.ObjectMeta.Annotations = tcase.initialAnnotations
					vm.Generation = tcase.revisionVmGeneration
					vm.Spec = tcase.revisionVmSpec

					crName, err := controller.createVMRevision(vm)
					Expect(err).ToNot(HaveOccurred())

					vmi.Status.VirtualMachineRevisionName = crName

					vm.Generation = tcase.vmGeneration
					vm.Spec = tcase.newVMSpec

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
					controller.vmiIndexer.Add(vmi)

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())

					Expect(vm.Status.ObservedGeneration).To(Equal(tcase.desiredObservedGeneration), "Observed annotation should be")
					Expect(vm.Status.DesiredGeneration).To(Equal(tcase.desiredDesiredGeneration))

					// TODO should not patch if expectPatch == false
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					Expect(vmi.Annotations).To(Equal(tcase.desiredAnnotations))
				},
					Entry(
						"with annotation existing, new changes in VM spec", testCase{
							initialAnnotations: map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
							// Expect no patch on vmi annotations, and vm status to be correct
							desiredAnnotations: map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
							revisionVmSpec: v1.VirtualMachineSpec{
								Running: func(b bool) *bool { return &b }(true),
								Template: &v1.VirtualMachineInstanceTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Name:   vmi.ObjectMeta.Name,
										Labels: vmi.ObjectMeta.Labels,
									},
									Spec: v1.VirtualMachineInstanceSpec{
										Domain: v1.DomainSpec{
											CPU: &v1.CPU{
												Cores: 2,
											},
										},
									},
								},
							},
							newVMSpec: v1.VirtualMachineSpec{
								Running: func(b bool) *bool { return &b }(true),
								Template: &v1.VirtualMachineInstanceTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Name:   vmi.ObjectMeta.Name,
										Labels: vmi.ObjectMeta.Labels,
									},
									Spec: v1.VirtualMachineInstanceSpec{
										Domain: v1.DomainSpec{
											CPU: &v1.CPU{
												Cores: 4, // changed
											},
										},
									},
								},
							},
							revisionVmGeneration:      2,
							vmGeneration:              3,
							desiredErr:                nil,
							expectPatch:               false,
							desiredObservedGeneration: 2,
							desiredDesiredGeneration:  3,
						},
					),
					Entry(
						// Expect a patch on vmi annotations, and vm status to be correct
						"with annotation existing, no new changes in VM spec", testCase{
							initialAnnotations: map[string]string{v1.VirtualMachineGenerationAnnotation: "2"},
							desiredAnnotations: map[string]string{v1.VirtualMachineGenerationAnnotation: "3"},
							revisionVmSpec: v1.VirtualMachineSpec{
								Running: new(true),
								Template: &v1.VirtualMachineInstanceTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Name:   vmi.ObjectMeta.Name,
										Labels: vmi.ObjectMeta.Labels,
									},
									Spec: v1.VirtualMachineInstanceSpec{
										Domain: v1.DomainSpec{
											CPU: &v1.CPU{
												Cores: 2,
											},
										},
									},
								},
							},
							newVMSpec: v1.VirtualMachineSpec{
								Running: new(true),
								Template: &v1.VirtualMachineInstanceTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Name:   vmi.ObjectMeta.Name,
										Labels: vmi.ObjectMeta.Labels,
									},
									Spec: v1.VirtualMachineInstanceSpec{
										Domain: v1.DomainSpec{
											CPU: &v1.CPU{
												Cores: 2,
											},
										},
									},
								},
							},
							revisionVmGeneration:      2,
							vmGeneration:              3,
							desiredErr:                nil,
							expectPatch:               true,
							desiredObservedGeneration: 3,
							desiredDesiredGeneration:  3,
						},
					),
				)
			})
		})

		DescribeTable("should create missing VirtualMachineInstance", func(runStrategy v1.VirtualMachineRunStrategy) {
			vm, _ := watchtesting.DefaultVirtualMachine(true)

			vm.Spec.Running = nil
			vm.Spec.RunStrategy = &runStrategy

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			//TODO expect update status is called
			Expect(vm.Status.Created).To(BeFalse())
			Expect(vm.Status.Ready).To(BeFalse())
			if runStrategy == v1.RunStrategyRerunOnFailure || runStrategy == v1.RunStrategyAlways {
				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vmi).ToNot(BeNil())
			}

			testutils.ExpectEvent(recorder, common.SuccessfulCreateVirtualMachineReason)

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
		},

			Entry("with run strategy Always", v1.RunStrategyAlways),
			Entry("with run strategy Once", v1.RunStrategyOnce),
			Entry("with run strategy RerunOnFailure", v1.RunStrategyRerunOnFailure),
		)

		It("should ignore the name of a VirtualMachineInstance templates", func() {
			vm, _ := watchtesting.DefaultVirtualMachineWithNames(true, "vmname", "vminame")

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			//TODO expect update status is called
			Expect(vm.Status.Created).To(BeFalse())
			Expect(vm.Status.Ready).To(BeFalse())

			testutils.ExpectEvent(recorder, common.SuccessfulCreateVirtualMachineReason)

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("should update status to created if the vmi exists", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)
			vmi.Status.Phase = v1.Scheduled

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			//TODO expect update status is called
			Expect(vm.Status.Created).To(BeTrue())
			Expect(vm.Status.Ready).To(BeFalse())
		})

		It("should update status to created and ready when vmi is running and running", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)
			watchtesting.MarkAsReady(vmi)

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			//TODO expect update status is called
			Expect(vm.Status.Created).To(BeTrue())
			Expect(vm.Status.Ready).To(BeTrue())
		})

		It("should honour any firmware UUID present in the template", func() {
			uid := uuid.NewString()
			vm1, _ := watchtesting.DefaultVirtualMachineWithNames(true, "testvm1", "testvmi1")
			vm1.Spec.Template.Spec.Domain.Firmware = &v1.Firmware{UUID: types.UID(uid)}

			vmi1 := SetupVMIFromVM(vm1)
			Expect(string(vmi1.Spec.Domain.Firmware.UUID)).To(Equal(uid))
		})

		It("should delete VirtualMachineInstance when stopped", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(false)

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)

			testutils.ExpectEvent(recorder, common.SuccessfulDeleteVirtualMachineReason)
			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(MatchError(ContainSubstring("not found")))
		})

		It("should add controller finalizer if VirtualMachine does not have it", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(false)
			vm.Finalizers = nil

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())

			addVirtualMachine(vm)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())
			Expect(vm.Finalizers).To(HaveExactElements(v1.VirtualMachineControllerFinalizer))
		})

		It("should add controller finalizer only once", func() {
			//watchtesting.DefaultVirtualMachine already set finalizer
			vm, _ := watchtesting.DefaultVirtualMachine(false)
			Expect(vm.Finalizers).To(HaveLen(1))
			Expect(vm.Finalizers[0]).To(BeEquivalentTo(v1.VirtualMachineControllerFinalizer))

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			//TODO Expect only update status, not Patch on vmInterface
			sanityExecute(vm)
		})

		It("should delete VirtualMachineInstance when VirtualMachine marked for deletion", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)
			vm.DeletionTimestamp = new(metav1.Now())

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)

			testutils.ExpectEvent(recorder, common.SuccessfulDeleteVirtualMachineReason)

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(MatchError(ContainSubstring("not found")))
		})

		It("should remove controller finalizer once VirtualMachineInstance is gone", func() {
			//watchtesting.DefaultVirtualMachine already set finalizer
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.DeletionTimestamp = new(metav1.Now())

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())
			Expect(vm.Finalizers).To(BeEmpty())
		})

		DescribeTable("should not delete VirtualMachineInstance when vmi failed", func(runStrategy v1.VirtualMachineRunStrategy) {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)

			vm.Spec.Running = nil
			vm.Spec.RunStrategy = &runStrategy

			vmi.Status.Phase = v1.Failed

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)
			controller.vmiIndexer.Add(vmi)

			shouldExpectVMIFinalizerRemoval()

			sanityExecute(vm)

		},

			Entry("with run strategy Once", v1.RunStrategyOnce),
			Entry("with run strategy Manual", v1.RunStrategyManual),
		)

		It("should not delete the VirtualMachineInstance again if it is already marked for deletion", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(false)
			vmi.DeletionTimestamp = new(metav1.Now())

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)
		})

		It("should ignore non-matching VMIs", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)

			nonMatchingVMI := api.NewMinimalVMI("testvmi1")
			nonMatchingVMI.ObjectMeta.Labels = map[string]string{"test": "test1"}

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			// We still expect three calls to create VMIs, since VirtualMachineInstance does not meet the requirements
			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), nonMatchingVMI, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			controller.vmiIndexer.Add(nonMatchingVMI)

			sanityExecute(vm)

			testutils.ExpectEvent(recorder, common.SuccessfulCreateVirtualMachineReason)

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("should detect that a VirtualMachineInstance already exists and adopt it", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)
			vmi.OwnerReferences = []metav1.OwnerReference{}

			addVirtualMachine(vm)
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)

			vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(vmi.OwnerReferences).NotTo(BeEmpty())
		})

		It("should detect that a DataVolume already exists and adopt it", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(false)
			vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
				Name: "test1",
				DataVolume: &v1.DataVolumeSource{
					Name: "dv1",
				},
			})

			vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
				Name:      "dv1",
				Namespace: vm.Namespace,
			})

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			dv, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)
			dv.Status.Phase = cdiv1.Succeeded

			orphanDV := dv.DeepCopy()
			orphanDV.ObjectMeta.OwnerReferences = nil
			Expect(controller.dataVolumeStore.Add(orphanDV)).To(Succeed())

			cdiClient.Fake.PrependReactor("patch", "datavolumes", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
				patch, ok := action.(testing.PatchAction)
				Expect(ok).To(BeTrue())
				Expect(patch.GetName()).To(Equal(dv.Name))
				Expect(patch.GetNamespace()).To(Equal(dv.Namespace))
				Expect(string(patch.GetPatch())).To(ContainSubstring(string(vm.UID)))
				Expect(string(patch.GetPatch())).To(ContainSubstring("ownerReferences"))
				return true, dv, nil
			})

			sanityExecute(vm)
		})

		It("should detect that it has nothing to do beside updating the status", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)
		})

		It("should add a fail condition if start up fails", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			virtFakeClient.PrependReactor("create", "virtualmachineinstances", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
				return true, &v1.VirtualMachineInstance{}, fmt.Errorf("some random failure")
			})
			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			cond := virtcontroller.NewVirtualMachineConditionManager().GetCondition(vm, v1.VirtualMachineFailure)
			Expect(cond).To(Not(BeNil()))
			Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"Type":    Equal(v1.VirtualMachineFailure),
				"Reason":  Equal("FailedCreate"),
				"Message": ContainSubstring("some random failure"),
				"Status":  Equal(k8sv1.ConditionTrue),
			}))

			testutils.ExpectEvents(recorder, common.FailedCreateVirtualMachineReason)

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(MatchError(ContainSubstring("not found")))
		})

		It("should add a fail condition if deletion fails", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(false)

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)
			controller.vmiIndexer.Add(vmi)

			virtFakeClient.PrependReactor("delete", "virtualmachineinstances", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
				return true, nil, fmt.Errorf("some random failure")
			})

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			cond := virtcontroller.NewVirtualMachineConditionManager().GetCondition(vm, v1.VirtualMachineFailure)
			Expect(cond).To(Not(BeNil()))
			Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"Type":    Equal(v1.VirtualMachineFailure),
				"Reason":  Equal("FailedDelete"),
				"Message": ContainSubstring("some random failure"),
				"Status":  Equal(k8sv1.ConditionTrue),
			}))

			testutils.ExpectEvents(recorder, common.FailedDeleteVirtualMachineReason)
		})

		unmarkReady := func(vmi *v1.VirtualMachineInstance) {
			virtcontroller.NewVirtualMachineInstanceConditionManager().RemoveCondition(vmi, v1.VirtualMachineInstanceConditionType(k8sv1.PodReady))
		}

		DescribeTable("should add ready condition when VMI exists", func(setup func(vmi *v1.VirtualMachineInstance), status k8sv1.ConditionStatus) {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)
			virtcontroller.NewVirtualMachineConditionManager().RemoveCondition(vm, v1.VirtualMachineReady)

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			setup(vmi)
			vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			cond := virtcontroller.NewVirtualMachineConditionManager().
				GetCondition(vm, v1.VirtualMachineReady)
			Expect(cond).To(Not(BeNil()))
			Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"Status": Equal(status),
			}))

		},
			Entry("VMI Ready condition is True", watchtesting.MarkAsReady, k8sv1.ConditionTrue),
			Entry("VMI Ready condition is False", watchtesting.MarkAsNonReady, k8sv1.ConditionFalse),
			Entry("VMI Ready condition doesn't exist", unmarkReady, k8sv1.ConditionFalse),
		)

		It("should sync VMI conditions", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)
			virtcontroller.NewVirtualMachineConditionManager().RemoveCondition(vm, v1.VirtualMachineReady)

			cm := virtcontroller.NewVirtualMachineInstanceConditionManager()
			cmVM := virtcontroller.NewVirtualMachineConditionManager()

			addCondList := []v1.VirtualMachineInstanceConditionType{
				v1.VirtualMachineInstanceProvisioning,
				v1.VirtualMachineInstanceSynchronized,
				v1.VirtualMachineInstancePaused,
			}

			removeCondList := []v1.VirtualMachineInstanceConditionType{
				v1.VirtualMachineInstanceAgentConnected,
				v1.VirtualMachineInstanceAccessCredentialsSynchronized,
				v1.VirtualMachineInstanceUnsupportedAgent,
			}

			updateCondList := []v1.VirtualMachineInstanceConditionType{
				v1.VirtualMachineInstanceIsMigratable,
			}

			now := metav1.Now()
			for _, condName := range addCondList {
				cm.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
					Type:               condName,
					Status:             k8sv1.ConditionTrue,
					Reason:             "fakereason",
					Message:            "fakemsg",
					LastProbeTime:      now,
					LastTransitionTime: now,
				})
			}

			for _, condName := range updateCondList {
				// Set to true on VMI
				cm.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
					Type:               condName,
					Status:             k8sv1.ConditionTrue,
					Reason:             "fakereason",
					Message:            "fakemsg",
					LastProbeTime:      now,
					LastTransitionTime: now,
				})

				// Set to false on VM, expect sync to update it to true
				cmVM.UpdateCondition(vm, &v1.VirtualMachineCondition{
					Type:               v1.VirtualMachineConditionType(condName),
					Status:             k8sv1.ConditionFalse,
					Reason:             "fakereason",
					Message:            "fakemsg",
					LastProbeTime:      now,
					LastTransitionTime: now,
				})
			}

			for _, condName := range removeCondList {
				cmVM.UpdateCondition(vm, &v1.VirtualMachineCondition{
					Type:               v1.VirtualMachineConditionType(condName),
					Status:             k8sv1.ConditionTrue,
					Reason:             "fakereason",
					Message:            "fakemsg",
					LastProbeTime:      now,
					LastTransitionTime: now,
				})
			}

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())

			addVirtualMachine(vm)

			vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			for _, condName := range addCondList {
				cond := cmVM.GetCondition(vm, v1.VirtualMachineConditionType(condName))
				Expect(cond).To(Not(BeNil()))
				Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Status": Equal(k8sv1.ConditionTrue),
				}))
			}
			// these conditions shouldn't exist anymore
			for _, condName := range removeCondList {
				cond := cmVM.GetCondition(vm, v1.VirtualMachineConditionType(condName))
				Expect(cond).To(BeNil())
			}
			// these conditsion should be updated
			for _, condName := range updateCondList {
				cond := cmVM.GetCondition(vm, v1.VirtualMachineConditionType(condName))
				Expect(cond).To(Not(BeNil()))
				Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Status": Equal(k8sv1.ConditionTrue),
				}))
			}
		})

		It("should add ready condition when VMI doesn't exists", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			virtcontroller.NewVirtualMachineConditionManager().RemoveCondition(vm, v1.VirtualMachineReady)

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())

			addVirtualMachine(vm)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			cond := virtcontroller.NewVirtualMachineConditionManager().
				GetCondition(vm, v1.VirtualMachineReady)
			Expect(cond).To(Not(BeNil()))
			Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"Status": Equal(k8sv1.ConditionFalse),
			}))

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

		})

		It("should add paused condition", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			watchtesting.MarkAsReady(vmi)
			vmi.Status.Conditions = append(vmi.Status.Conditions, v1.VirtualMachineInstanceCondition{
				Type:   v1.VirtualMachineInstancePaused,
				Status: k8sv1.ConditionTrue,
			})
			vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			cond := virtcontroller.NewVirtualMachineConditionManager().
				GetCondition(vm, v1.VirtualMachinePaused)
			Expect(cond).To(Not(BeNil()))
			Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"Status": Equal(k8sv1.ConditionTrue),
			}))

		})

		It("should remove paused condition", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)
			vm.Status.Conditions = append(vm.Status.Conditions, v1.VirtualMachineCondition{
				Type:   v1.VirtualMachinePaused,
				Status: k8sv1.ConditionTrue,
			})
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			watchtesting.MarkAsReady(vmi)
			vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			cond := virtcontroller.NewVirtualMachineConditionManager().
				GetCondition(vm, v1.VirtualMachinePaused)
			Expect(cond).To(BeNil())
		})

		It("should back off if a sync error occurs", func() {
			vm, vmi := watchtesting.DefaultVirtualMachine(false)

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			controller.vmiIndexer.Add(vmi)

			virtFakeClient.PrependReactor("delete", "virtualmachineinstances", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
				return true, nil, fmt.Errorf("some random failure")
			})
			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).To(Succeed())

			cond := virtcontroller.NewVirtualMachineConditionManager().GetCondition(vm, v1.VirtualMachineFailure)
			Expect(cond).To(Not(BeNil()))
			Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"Type":    Equal(v1.VirtualMachineFailure),
				"Reason":  Equal("FailedDelete"),
				"Message": ContainSubstring("some random failure"),
				"Status":  Equal(k8sv1.ConditionTrue),
			}))

			Expect(mockQueue.Len()).To(Equal(0))
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
			testutils.ExpectEvents(recorder, common.FailedDeleteVirtualMachineReason)
		})

		It("should copy annotations from spec.template to vmi", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.ObjectMeta.Annotations = map[string]string{"test": "test"}
			annotations := map[string]string{"test": "test", v1.VirtualMachineGenerationAnnotation: "0"}

			vm.Status.PrintableStatus = v1.VirtualMachineStatusStarting
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			sanityExecute(vm)

			vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(vmi.Annotations).To(Equal(annotations))
		})

		It("should not copy annotations from vm to vmi", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Annotations["kubevirt.io/test"] = "test"

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			sanityExecute(vm)

			vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(vmi.Annotations).ToNot(HaveKey("kubevirt.io/test"))
		})

		It("should copy kubevirt ignitiondata annotation from spec.template to vmi", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.ObjectMeta.Annotations = map[string]string{"kubevirt.io/ignitiondata": "test"}
			annotations := map[string]string{"kubevirt.io/ignitiondata": "test", v1.VirtualMachineGenerationAnnotation: "0"}

			vm.Status.PrintableStatus = v1.VirtualMachineStatusStarting
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			sanityExecute(vm)

			vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(vmi.Annotations).To(Equal(annotations))
		})

		It("should copy kubernetes annotations from spec.template to vmi", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.ObjectMeta.Annotations = map[string]string{"cluster-autoscaler.kubernetes.io/safe-to-evict": "true"}
			annotations := map[string]string{"cluster-autoscaler.kubernetes.io/safe-to-evict": "true", v1.VirtualMachineGenerationAnnotation: "0"}

			vm.Status.PrintableStatus = v1.VirtualMachineStatusStarting
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			sanityExecute(vm)

			vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(vmi.Annotations).To(Equal(annotations))
		})

		Context("dynamic annotations and labels", func() {
			const selectedAnnotationKey = descheduler.EvictPodAnnotationKeyAlphaPreferNoEviction
			const customSyncAnnotation = "custom/annotation"
			const customSyncAnnotationPrefix = "custom/annotation-prefix/"
			const customSyncLabel = "custom/label"
			const customSyncLabelPrefix = "custom/label-prefix/"
			const ignoredKey = "anotherKey"
			const intitialValue = "initialValue"
			const updatedValue = "updatedValue"
			const anotherValue = "anotherValue"

			var (
				initialAdditionalLauncherAnnotationsSync []string
				initialAdditionalLauncherLabelsSync      []string
			)

			BeforeEach(func() {
				initialAdditionalLauncherAnnotationsSync = controller.additionalLauncherAnnotationsSync
				initialAdditionalLauncherLabelsSync = controller.additionalLauncherLabelsSync
			})

			AfterEach(func() {
				controller.additionalLauncherAnnotationsSync = initialAdditionalLauncherAnnotationsSync
				controller.additionalLauncherLabelsSync = initialAdditionalLauncherLabelsSync
			})

			DescribeTable("should sync selected dynamic annotations from spec.template to vmi", func(additionalLauncherAnnotationsSync []string, existingAnnotations, updatedVMAnnotations, expectedVMIAnnotations map[string]string, numExpectedPatches int) {
				controller.additionalLauncherAnnotationsSync = additionalLauncherAnnotationsSync

				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Template.ObjectMeta.Annotations = existingAnnotations
				vmi.ObjectMeta.Annotations = existingAnnotations

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())

				vm.Spec.Template.ObjectMeta.Annotations = updatedVMAnnotations
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Update(context.Background(), vm, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)
				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

				sanityExecute(vm)

				By("Expecting to see the updated VMI with the updated annotations")
				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi.ObjectMeta.Annotations).To(Equal(expectedVMIAnnotations))

				Expect(kvtesting.FilterActions(&virtFakeClient.Fake, "patch", "virtualmachineinstances")).To(HaveLen(numExpectedPatches))

			},
				Entry("should copy selected annotations from VM.spec.template.metadata.annotations to VMI",
					[]string{},
					map[string]string{selectedAnnotationKey: intitialValue},
					map[string]string{selectedAnnotationKey: updatedValue},
					map[string]string{selectedAnnotationKey: updatedValue},
					1,
				),
				Entry("should remove selected annotations from VMI if missing in VM.spec.template.metadata.annotations",
					[]string{},
					map[string]string{selectedAnnotationKey: intitialValue, ignoredKey: anotherValue},
					map[string]string{ignoredKey: anotherValue},
					map[string]string{ignoredKey: anotherValue},
					1,
				),
				Entry("should do nothing if selected annotations are already equal",
					[]string{},
					map[string]string{selectedAnnotationKey: intitialValue, ignoredKey: anotherValue},
					map[string]string{selectedAnnotationKey: intitialValue, ignoredKey: anotherValue},
					map[string]string{selectedAnnotationKey: intitialValue, ignoredKey: anotherValue},
					0,
				),
				Entry("should update only selected annotations",
					[]string{},
					map[string]string{selectedAnnotationKey: intitialValue, ignoredKey: anotherValue},
					map[string]string{selectedAnnotationKey: updatedValue, ignoredKey: updatedValue},
					map[string]string{selectedAnnotationKey: updatedValue, ignoredKey: anotherValue},
					1,
				),
				Entry("should ignore other annotations on VM.spec.template.metadata.annotations",
					[]string{},
					map[string]string{selectedAnnotationKey: intitialValue},
					map[string]string{selectedAnnotationKey: intitialValue, ignoredKey: updatedValue},
					map[string]string{selectedAnnotationKey: intitialValue},
					0,
				),
				Entry("should copy selected custom additional annotations from VM.spec.template.metadata.annotations to VMI",
					[]string{customSyncAnnotation},
					map[string]string{selectedAnnotationKey: intitialValue},
					map[string]string{selectedAnnotationKey: intitialValue, customSyncAnnotation: customSyncAnnotation},
					map[string]string{selectedAnnotationKey: intitialValue, customSyncAnnotation: customSyncAnnotation},
					1,
				),
				Entry("should sync annotations matching wildcard prefixes",
					[]string{customSyncAnnotationPrefix + "*"},
					map[string]string{selectedAnnotationKey: intitialValue, customSyncAnnotationPrefix + "one": intitialValue},
					map[string]string{
						selectedAnnotationKey:              intitialValue,
						customSyncAnnotationPrefix + "one": updatedValue,
						customSyncAnnotationPrefix + "two": updatedValue,
						ignoredKey:                         anotherValue,
					},
					map[string]string{
						selectedAnnotationKey:              intitialValue,
						customSyncAnnotationPrefix + "one": updatedValue,
						customSyncAnnotationPrefix + "two": updatedValue,
					},
					1,
				),
				Entry("should remove annotations matching wildcard prefixes when absent in VM template",
					[]string{customSyncAnnotationPrefix + "*"},
					map[string]string{
						selectedAnnotationKey:              intitialValue,
						customSyncAnnotationPrefix + "one": intitialValue,
						customSyncAnnotationPrefix + "two": intitialValue,
					},
					map[string]string{
						selectedAnnotationKey: intitialValue,
					},
					map[string]string{
						selectedAnnotationKey: intitialValue,
					},
					1,
				),
				Entry("should ignore bare '*' pattern and not sync any annotations",
					[]string{"*"},
					map[string]string{selectedAnnotationKey: intitialValue},
					map[string]string{selectedAnnotationKey: intitialValue, ignoredKey: updatedValue},
					map[string]string{selectedAnnotationKey: intitialValue},
					0,
				),
			)

			DescribeTable("should sync selected dynamic labels from spec.template to vmi", func(additionalLauncherLabelsSync []string, existingLabels, updatedVMLabels, expectedVMILabels map[string]string, numExpectedPatches int) {
				controller.additionalLauncherLabelsSync = additionalLauncherLabelsSync

				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Template.ObjectMeta.Labels = existingLabels
				vmi.ObjectMeta.Labels = existingLabels

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())

				vm.Spec.Template.ObjectMeta.Labels = updatedVMLabels
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Update(context.Background(), vm, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)
				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

				sanityExecute(vm)

				By("Expecting to see the updated VMI with the updated labels")
				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi.ObjectMeta.Labels).To(Equal(expectedVMILabels))

				Expect(kvtesting.FilterActions(&virtFakeClient.Fake, "patch", "virtualmachineinstances")).To(HaveLen(numExpectedPatches))

			},
				Entry("should copy selected custom labels from VM.spec.template.metadata.labels to VMI",
					[]string{customSyncLabel},
					map[string]string{customSyncLabel: intitialValue},
					map[string]string{customSyncLabel: updatedValue},
					map[string]string{customSyncLabel: updatedValue},
					1,
				),
				Entry("should remove selected custom labels from VMI if missing in VM.spec.template.metadata.labels",
					[]string{customSyncLabel},
					map[string]string{customSyncLabel: intitialValue, ignoredKey: anotherValue},
					map[string]string{ignoredKey: anotherValue},
					map[string]string{ignoredKey: anotherValue},
					1,
				),
				Entry("should do nothing if selected custom labels are already equal",
					[]string{customSyncLabel},
					map[string]string{customSyncLabel: intitialValue, ignoredKey: anotherValue},
					map[string]string{customSyncLabel: intitialValue, ignoredKey: anotherValue},
					map[string]string{customSyncLabel: intitialValue, ignoredKey: anotherValue},
					0,
				),
				Entry("should update only custom selected labels",
					[]string{customSyncLabel},
					map[string]string{customSyncLabel: intitialValue, ignoredKey: anotherValue},
					map[string]string{customSyncLabel: updatedValue, ignoredKey: updatedValue},
					map[string]string{customSyncLabel: updatedValue, ignoredKey: anotherValue},
					1,
				),
				Entry("should ignore other labels on VM.spec.template.metadata.labels",
					[]string{customSyncLabel},
					map[string]string{customSyncLabel: intitialValue},
					map[string]string{customSyncLabel: intitialValue, ignoredKey: updatedValue},
					map[string]string{customSyncLabel: intitialValue},
					0,
				),
				Entry("should sync labels matching wildcard prefixes",
					[]string{customSyncLabelPrefix + "*"},
					map[string]string{
						customSyncLabelPrefix + "one": intitialValue,
					},
					map[string]string{
						customSyncLabelPrefix + "one": updatedValue,
						customSyncLabelPrefix + "two": updatedValue,
						ignoredKey:                    anotherValue,
					},
					map[string]string{
						customSyncLabelPrefix + "one": updatedValue,
						customSyncLabelPrefix + "two": updatedValue,
					},
					1,
				),
				Entry("should remove labels matching wildcard prefixes when absent in VM template",
					[]string{customSyncLabelPrefix + "*"},
					map[string]string{
						customSyncLabelPrefix + "one": intitialValue,
						customSyncLabelPrefix + "two": intitialValue,
						ignoredKey:                    anotherValue,
					},
					map[string]string{
						ignoredKey: anotherValue,
					},
					map[string]string{
						ignoredKey: anotherValue,
					},
					1,
				),
				Entry("should ignore bare '*' pattern and not sync any labels",
					[]string{"*"},
					map[string]string{customSyncLabel: intitialValue},
					map[string]string{customSyncLabel: updatedValue, ignoredKey: updatedValue},
					map[string]string{customSyncLabel: intitialValue},
					0,
				),
			)

		})

		Context("Backup in progress", func() {
			It("should not start a VM while a backup holds it", func() {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Status.BackupInProgress = new("backup")
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)

				sanityExecute(vm)

				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))
				testutils.ExpectEvent(recorder, startHeldReason)
			})
		})

		Context("Hibernation", func() {
			enableHibernation := func() {
				testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
					Spec: v1.KubeVirtSpec{Configuration: v1.KubeVirtConfiguration{
						DeveloperConfiguration: &v1.DeveloperConfiguration{
							FeatureGates: []string{featuregate.VMHibernation, featuregate.UtilityVolumesGate},
						},
					}},
				})
			}

			restoreFailedVM := func() *v1.VirtualMachine {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Status.SavedState = &v1.VirtualMachineSavedState{
					Phase: v1.HibernationRestoreFailed, ClaimName: "state", Message: "Resuming from the saved state failed",
				}
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)
				return vm
			}

			It("should not boot a VM whose resume failed until its saved state is discarded or retried", func() {
				enableHibernation()
				vm := restoreFailedVM()

				sanityExecute(vm)

				_, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))
				testutils.ExpectEvent(recorder, hibernation.ResumeFailedReason)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusResumeFailed))
			})

			It("should boot a VM whose resume failed when the feature gate is off", func() {
				vm := restoreFailedVM()

				sanityExecute(vm)

				_, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
			})

			failedRestore := func(runStrategy v1.VirtualMachineRunStrategy, change func(*v1.VirtualMachineSavedState, types.UID)) (*v1.VirtualMachine, *v1.VirtualMachineInstance) {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.RunStrategy = new(runStrategy)
				vm.Spec.Running = nil
				vmi.UID = "restore-vmi-uid"
				vmi.Status.Phase = v1.Failed
				vmi.Spec.SavedStateSource = &v1.SavedStateSource{ClaimName: "state", FileName: "domain-0123456789ab.save"}
				vmi.Status.SavedState = &v1.VirtualMachineInstanceSavedStateStatus{Phase: v1.SavedStateRestoreFailed, Message: "corrupt"}
				vm.Status.SavedState = &v1.VirtualMachineSavedState{
					Phase: v1.HibernationRestoreFailed, ClaimName: "state", FileName: "domain-0123456789ab.save", RestoreUID: vmi.UID, Message: "corrupt",
				}
				change(vm.Status.SavedState, vmi.UID)
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)
				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				controller.vmiIndexer.Add(vmi)
				return vm, vmi
			}
			retried := func(state *v1.VirtualMachineSavedState, uid types.UID) {
				state.Phase = v1.HibernationSaved
				state.RestoreUID = ""
				state.SupersededUID = uid
			}
			waiting := func(*v1.VirtualMachineSavedState, types.UID) {}
			// The update recording the creation of the restore VMI was lost.
			savedAfterLostUpdate := func(state *v1.VirtualMachineSavedState, _ types.UID) {
				state.Phase = v1.HibernationSaved
				state.RestoreUID = ""
				state.Message = ""
			}
			restoringWithoutUID := func(state *v1.VirtualMachineSavedState, _ types.UID) {
				state.Phase = v1.HibernationRestoring
				state.RestoreUID = ""
				state.Message = ""
			}

			DescribeTable("should replace the VMI that failed to resume only once a start retried the resume, whatever the run strategy",
				func(runStrategy v1.VirtualMachineRunStrategy, change func(*v1.VirtualMachineSavedState, types.UID), replaced bool) {
					enableHibernation()
					vm, vmi := failedRestore(runStrategy, change)

					sanityExecute(vm)

					current, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					if replaced {
						Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"), "the run strategy starts the restore again once it is gone")
						return
					}
					Expect(err).ToNot(HaveOccurred(), "kept until a retry or a discard")
					Expect(current.UID).To(Equal(vmi.UID))
					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					Expect(vm.Status.SavedState.Phase).To(Equal(v1.HibernationRestoreFailed), "the failure is recorded")
					Expect(vm.Status.SavedState.RestoreUID).To(Equal(vmi.UID))
				},
				Entry("Once, retried", v1.RunStrategyOnce, retried, true),
				Entry("Manual, retried", v1.RunStrategyManual, retried, true),
				Entry("Always, retried", v1.RunStrategyAlways, retried, true),
				Entry("Once, waiting for a retry or a discard", v1.RunStrategyOnce, waiting, false),
				Entry("Manual, waiting for a retry or a discard", v1.RunStrategyManual, waiting, false),
				Entry("Once, Saved after a lost update", v1.RunStrategyOnce, savedAfterLostUpdate, false),
				Entry("Always, Saved after a lost update", v1.RunStrategyAlways, savedAfterLostUpdate, false),
				Entry("RerunOnFailure, Saved after a lost update", v1.RunStrategyRerunOnFailure, savedAfterLostUpdate, false),
				Entry("Manual, Saved after a lost update", v1.RunStrategyManual, savedAfterLostUpdate, false),
				Entry("Once, Restoring without the VMI UID", v1.RunStrategyOnce, restoringWithoutUID, false),
				Entry("Always, Restoring without the VMI UID", v1.RunStrategyAlways, restoringWithoutUID, false),
			)

			DescribeTable("should never retry the resume on its own while the update recording the restore VMI fails",
				func(runStrategy v1.VirtualMachineRunStrategy) {
					enableHibernation()
					stale, vmi := failedRestore(runStrategy, savedAfterLostUpdate)

					for range 3 {
						// Every update of the VM status is lost: the cache keeps the VM Saved.
						addVirtualMachine(stale.DeepCopy())
						sanityExecute(stale)

						vmis, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(stale.Namespace).List(context.TODO(), metav1.ListOptions{})
						Expect(err).ToNot(HaveOccurred())
						Expect(vmis.Items).To(HaveLen(1), "neither deleted nor recreated")
						Expect(vmis.Items[0].UID).To(Equal(vmi.UID))
					}
				},
				Entry("Once", v1.RunStrategyOnce),
				Entry("Always", v1.RunStrategyAlways),
				Entry("RerunOnFailure", v1.RunStrategyRerunOnFailure),
			)

			It("should start the restore of a VM that runs once after its failed VMI is replaced", func() {
				enableHibernation()
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.RunStrategy = new(v1.RunStrategyOnce)
				vm.Spec.Running = nil
				vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationSaved, ClaimName: "state", FileName: "domain-0123456789ab.save"}
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)

				sanityExecute(vm)

				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred(), "Once starts a VMI when there is none")
			})

			It("should stop the VMI of a VM deleted while its hibernation is pending", func() {
				enableHibernation()
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.RunStrategy = new(v1.RunStrategyHalted)
				vm.Spec.Running = nil
				vm.DeletionTimestamp = new(metav1.Now())
				watchtesting.MarkAsReady(vmi)
				vmi.Status.Phase = v1.Running
				vm.Status.SavedState = &v1.VirtualMachineSavedState{
					Phase: v1.HibernationPending, ClaimName: "state", SourceUID: vmi.UID, RunStrategy: new(v1.RunStrategyAlways),
				}
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)
				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				controller.vmiIndexer.Add(vmi)

				sanityExecute(vm)

				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(MatchError(ContainSubstring("not found")), "a deletion never waits for the hibernation")
			})

			DescribeTable("should record why a VM that reruns on failure stopped, against an API server that checks resource versions",
				func(phase v1.VirtualMachineSavedStatePhase, vmiPhase v1.VirtualMachineInstanceSavedStatePhase, expected v1.VirtualMachineSavedStatePhase) {
					enableHibernation()
					const claimName = "testvm-saved-state"
					vm, vmi := failedRestore(v1.RunStrategyRerunOnFailure, func(state *v1.VirtualMachineSavedState, uid types.UID) {
						state.Phase = phase
						if phase == v1.HibernationSaving {
							state.SourceUID, state.RestoreUID, state.ClaimName = uid, "", claimName
						}
					})
					vmi.Status.SavedState.Phase = vmiPhase
					vmi.Status.SavedState.FileName = hibernation.FileNameFor(claimName)

					version := 1
					virtFakeClient.PrependReactor("patch", "virtualmachines", func(testing.Action) (bool, runtime.Object, error) {
						version++
						return false, nil, nil
					})
					virtFakeClient.PrependReactor("update", "virtualmachines", func(action testing.Action) (bool, runtime.Object, error) {
						if sent := action.(testing.UpdateAction).GetObject().(*v1.VirtualMachine).ResourceVersion; sent != strconv.Itoa(version) {
							return true, nil, k8serrors.NewConflict(v1.Resource("virtualmachines"), vm.Name, fmt.Errorf("sent %s, current %d", sent, version))
						}
						version++
						return false, nil, nil
					})

					stored := func() *v1.VirtualMachine {
						current, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
						Expect(err).ToNot(HaveOccurred())
						return current
					}
					// The first pass may only add what every VM gets, e.g. a finalizer.
					for pass := 0; pass < 3 && stored().Status.SavedState.Phase != expected; pass++ {
						cached := stored()
						cached.ResourceVersion = strconv.Itoa(version)
						addVirtualMachine(cached)
						sanityExecute(cached)
						Expect(stored().Status.StateChangeRequests).To(BeEmpty(), "a VMI that is held is not started again")
					}
					Expect(stored().Status.SavedState.Phase).To(Equal(expected))
				},
				Entry("when its resume failed", v1.HibernationRestoring, v1.SavedStateRestoreFailed, v1.HibernationRestoreFailed),
				Entry("when it failed while its state was saved", v1.HibernationSaving, v1.SavedStateSaving, v1.HibernationFailed),
			)

			DescribeTable("should keep the scheduling constraints of a VMI resuming from a saved state until its launcher pod exists",
				func(phase v1.VirtualMachineInstancePhase, resuming, kept bool) {
					vm, vmi := watchtesting.DefaultVirtualMachine(true)
					vmi.Status.Phase = phase
					vmi.Spec.NodeSelector = map[string]string{v1.SupportedHostModelMigrationCPU + "Icelake-Server": "true"}
					vmi.Spec.Affinity = &k8sv1.Affinity{NodeAffinity: &k8sv1.NodeAffinity{}}
					if resuming {
						vmi.Spec.SavedStateSource = &v1.SavedStateSource{ClaimName: "state", FileName: "domain-0123456789ab.save"}
					}
					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.TODO(), vmi, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())

					Expect(controller.handleAffinityChangeRequest(vm, vmi)).To(Succeed())

					current, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					if kept {
						Expect(current.Spec.NodeSelector).To(Equal(vmi.Spec.NodeSelector))
						Expect(current.Spec.Affinity).To(Equal(vmi.Spec.Affinity))
						return
					}
					Expect(current.Spec.NodeSelector).To(BeEmpty())
					Expect(current.Spec.Affinity).To(BeNil())
				},
				Entry("just created", v1.VmPhaseUnset, true, true),
				Entry("Pending", v1.Pending, true, true),
				Entry("not once it is Scheduling", v1.Scheduling, true, false),
				Entry("not a VMI that boots", v1.Pending, false, false),
			)

			DescribeTable("should tell what hardware was hotplugged since the VMI started", func(change func(*v1.VirtualMachineInstanceSpec), expected string) {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Generation = 1
				spec := &vm.Spec.Template.Spec
				spec.Domain.CPU = &v1.CPU{Sockets: 1}
				spec.Domain.Memory = &v1.Memory{Guest: new(resource.MustParse("1Gi"))}
				spec.Domain.Devices.Interfaces = []v1.Interface{{Name: "default"}, {Name: "second"}, {Name: "gone", State: v1.InterfaceStateAbsent}}
				Expect(controller.crIndexer.Add(createVMRevision(vm))).To(Succeed())

				change(spec)
				Expect(controller.hotpluggedHardware(vm)).To(Equal(expected))
			},
				Entry("nothing", func(*v1.VirtualMachineInstanceSpec) {}, ""),
				Entry("CPU", func(spec *v1.VirtualMachineInstanceSpec) { spec.Domain.CPU.Sockets = 2 }, "CPU"),
				Entry("memory", func(spec *v1.VirtualMachineInstanceSpec) { spec.Domain.Memory.Guest = new(resource.MustParse("2Gi")) }, "memory"),
				Entry("an interface", func(spec *v1.VirtualMachineInstanceSpec) {
					spec.Domain.Devices.Interfaces = append(spec.Domain.Devices.Interfaces, v1.Interface{Name: "third"})
				}, "network interfaces"),
				Entry("an unplugged interface", func(spec *v1.VirtualMachineInstanceSpec) {
					spec.Domain.Devices.Interfaces[1].State = v1.InterfaceStateAbsent
				}, "network interfaces"),
				Entry("nothing when only the link state or the placement changed", func(spec *v1.VirtualMachineInstanceSpec) {
					spec.Domain.Devices.Interfaces[1].State = v1.InterfaceStateLinkDown
					spec.NodeSelector = map[string]string{"disk": "ssd"}
					spec.Affinity = &k8sv1.Affinity{}
					spec.Tolerations = []k8sv1.Toleration{{Key: "dedicated"}}
				}, ""),
			)

			It("should fail the hibernation of a VM with hotplugged hardware", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vm.Generation = 1
				vm.Spec.Template.Spec.Domain.CPU = &v1.CPU{Sockets: 1}
				Expect(controller.crIndexer.Add(createVMRevision(vm))).To(Succeed())
				vm.Spec.Template.Spec.Domain.CPU.Sockets = 2
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = new(v1.RunStrategyManual)
				watchtesting.MarkAsReady(vmi)
				vmi.Status.Phase = v1.Running
				vm.Status.SavedState = hibernation.NewSavedState(vm, vmi, nil)

				controller.hibernation.UpdateStatus(vm, vmi)

				Expect(vm.Status.SavedState.Phase).To(Equal(v1.HibernationFailed))
				Expect(vm.Status.SavedState.Message).To(ContainSubstring("hotplugged CPU"))
			})

			It("should fail the hibernation of a VM whose start revision is missing", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = new(v1.RunStrategyManual)
				vmi.Status.Phase = v1.Running
				vm.Status.SavedState = hibernation.NewSavedState(vm, vmi, nil)

				controller.hibernation.UpdateStatus(vm, vmi)

				Expect(vm.Status.SavedState.Phase).To(Equal(v1.HibernationFailed))
				Expect(vm.Status.SavedState.Message).To(ContainSubstring("the revision VirtualMachine testvmi was started with is missing"))
			})

			It("should start a VM that reruns on failure again when its failed restore is discarded before it was replaced", func() {
				enableHibernation()
				vm, vmi := failedRestore(v1.RunStrategyRerunOnFailure, func(state *v1.VirtualMachineSavedState, _ types.UID) { state.Discard = true })

				vm, syncErr := controller.syncRunStrategy(vm, vmi, v1.RunStrategyRerunOnFailure)
				Expect(syncErr).ToNot(HaveOccurred())

				Expect(vm.Status.StateChangeRequests).To(Equal([]v1.VirtualMachineStateChangeRequest{{Action: v1.StartRequest}}))
				_, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))
			})

			It("should let a stop of the user win against the start that follows a discard", func() {
				enableHibernation()
				vm, vmi := failedRestore(v1.RunStrategyRerunOnFailure, func(state *v1.VirtualMachineSavedState, _ types.UID) { state.Discard = true })
				// The stop is not in the cache yet.
				stop := []v1.VirtualMachineStateChangeRequest{{Action: v1.StopRequest, UID: new(vmi.UID)}}
				stored := vm.DeepCopy()
				stored.Status.StateChangeRequests = stop
				_, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).UpdateStatus(context.TODO(), stored, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())

				_, syncErr := controller.syncRunStrategy(vm, vmi, v1.RunStrategyRerunOnFailure)
				Expect(syncErr).To(HaveOccurred())

				current, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(current.Status.StateChangeRequests).To(Equal(stop))
				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred(), "deleted with the next try, which sees the stop")
			})

			It("should tell the hibernation about the VMI the same reconcile armed", func() {
				enableHibernation()
				vm, vmi := failedRestore(v1.RunStrategyManual, func(state *v1.VirtualMachineSavedState, uid types.UID) {
					*state = v1.VirtualMachineSavedState{
						Phase: v1.HibernationPending, ClaimName: "state", SourceUID: uid, SpecHash: "recorded", RunStrategy: new(v1.RunStrategyManual),
						RequestTimestamp: new(metav1.Now()),
					}
				})
				vmi.Spec.SavedStateSource, vmi.Status.SavedState = nil, nil
				vmi.Status.Phase = v1.Running
				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Update(context.TODO(), vmi, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(controller.vmiIndexer.Update(vmi)).To(Succeed())
				Expect(controller.pvcStore.Add(&k8sv1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
					Name: "state", Namespace: vm.Namespace, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(vm, v1.VirtualMachineGroupVersionKind)},
				}})).To(Succeed())

				_, synced, syncErr, err := controller.sync(vm.DeepCopy(), vmi, virtcontroller.VirtualMachineKey(vm))
				Expect(err).ToNot(HaveOccurred())
				Expect(syncErr).ToNot(HaveOccurred())
				Expect(synced.Spec.UtilityVolumes).To(ContainElement(HaveField("Name", hibernation.VolumeName)))
			})

			Context("a resume that ends without running the guest", func() {
				type ending func(*v1.VirtualMachineInstance)
				type expectation struct {
					phase v1.VirtualMachineSavedStatePhase
					// starts tells whether the VM starts by itself, startsDiscarded
					// whether it does when the state is discarded once the resume ended.
					starts, startsDiscarded bool
				}

				vmiResource := v1.SchemeGroupVersion.WithResource("virtualmachineinstances")

				var (
					vm   *v1.VirtualMachine
					app  *rest.SubresourceAPIApp
					key  string
					vmis int
				)

				getVM := func() *v1.VirtualMachine {
					current, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					return current
				}
				getVMI := func() *v1.VirtualMachineInstance {
					current, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					if k8serrors.IsNotFound(err) {
						return nil
					}
					Expect(err).ToNot(HaveOccurred())
					return current
				}
				updateVMI := func(change func(*v1.VirtualMachineInstance)) {
					vmi := getVMI().DeepCopy()
					change(vmi)
					_, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Update(context.TODO(), vmi, metav1.UpdateOptions{})
					Expect(err).ToNot(HaveOccurred())
				}
				claimExists := func() bool {
					_, err := k8sClient.CoreV1().PersistentVolumeClaims(vm.Namespace).Get(context.TODO(), "state", metav1.GetOptions{})
					return err == nil
				}

				// reconcile runs the controller once, with caches that are up to date.
				reconcile := func() {
					controller.expectations.DeleteExpectations(key)
					if vmi := getVMI(); vmi != nil {
						Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())
					} else if cached, exists, _ := controller.vmiIndexer.GetByKey(key); exists {
						Expect(controller.vmiIndexer.Delete(cached)).To(Succeed())
					}
					if cached, exists, _ := controller.pvcStore.GetByKey(vm.Namespace + "/state"); exists && !claimExists() {
						Expect(controller.pvcStore.Delete(cached)).To(Succeed())
					}
					current := getVM().DeepCopy()
					revisions, err := k8sClient.AppsV1().ControllerRevisions(vm.Namespace).List(context.TODO(), metav1.ListOptions{})
					Expect(err).ToNot(HaveOccurred())
					for i := range revisions.Items {
						Expect(controller.crIndexer.Add(&revisions.Items[i])).To(Succeed())
					}
					// Time passes, a start is only delayed by the backoff.
					current.Status.StartFailure = nil
					addVirtualMachine(current)
					sanityExecute(current)

					// The API server does not store empty lists.
					data, err := json.Marshal(getVM())
					Expect(err).ToNot(HaveOccurred())
					stored := &v1.VirtualMachine{}
					Expect(json.Unmarshal(data, stored)).To(Succeed())
					Expect(virtFakeClient.Tracker().Update(v1.SchemeGroupVersion.WithResource("virtualmachines"), stored, vm.Namespace)).To(Succeed())
				}

				// settle runs the controller until nothing changes anymore or another
				// VMI than first exists, and returns that one. A deleted VMI fails, as
				// its launcher is gone, and disappears once the controller saw that.
				settle := func(first types.UID) *v1.VirtualMachineInstance {
					for range 12 {
						seen := getVMI()
						if seen != nil && seen.UID != first {
							reconcile()
							return getVMI()
						}
						reconcile()
						if vmi := getVMI(); vmi != nil && vmi.DeletionTimestamp != nil {
							if !vmi.IsFinal() {
								updateVMI(func(vmi *v1.VirtualMachineInstance) { vmi.Status.Phase = v1.Failed })
							} else if seen.DeletionTimestamp != nil && seen.IsFinal() {
								Expect(virtFakeClient.Tracker().Delete(vmiResource, vm.Namespace, vm.Name)).To(Succeed())
							}
						}
					}
					return nil
				}

				expectAccepted := func(handler func(*restful.Request, *restful.Response)) {
					request := restful.NewRequest(&http.Request{})
					request.PathParameters()["name"] = vm.Name
					request.PathParameters()["namespace"] = vm.Namespace
					response := httptest.NewRecorder()
					handler(request, restful.NewResponse(response))
					ExpectWithOffset(1, response.Code).To(Equal(http.StatusAccepted), response.Body.String())
				}

				BeforeEach(func() {
					enableHibernation()
					vmis = 0
					virtFakeClient.PrependReactor("create", "virtualmachineinstances", func(action testing.Action) (bool, runtime.Object, error) {
						vmis++
						vmi := action.(testing.CreateAction).GetObject().(*v1.VirtualMachineInstance)
						vmi.UID = types.UID(fmt.Sprintf("vmi-uid-%d", vmis))
						vmi.CreationTimestamp = metav1.Now()
						return false, nil, nil
					})
					virtFakeClient.PrependReactor("delete", "virtualmachineinstances", func(testing.Action) (bool, runtime.Object, error) {
						// A finalizer holds the VMI. The client is locked while it reacts.
						obj, err := virtFakeClient.Tracker().Get(vmiResource, vm.Namespace, vm.Name)
						if err != nil {
							return true, nil, err
						}
						vmi := obj.(*v1.VirtualMachineInstance).DeepCopy()
						if vmi.DeletionTimestamp == nil {
							vmi.DeletionTimestamp = new(metav1.Now())
						}
						return true, nil, virtFakeClient.Tracker().Update(vmiResource, vmi, vm.Namespace)
					})
					app = rest.NewSubresourceAPIApp(virtClient, nil, nil, 0, nil, config)
				})

				// resuming creates a hibernated VM and starts it.
				resuming := func(runStrategy v1.VirtualMachineRunStrategy) types.UID {
					vm, _ = watchtesting.DefaultVirtualMachine(true)
					key = virtcontroller.VirtualMachineKey(vm)
					vm.Spec.Running = nil
					vm.Spec.RunStrategy = new(runStrategy)
					vm.Status.RunStrategy = runStrategy
					vm.Status.StateChangeRequests = []v1.VirtualMachineStateChangeRequest{{Action: v1.StartRequest}}
					hash, err := hibernation.SpecHash(vm)
					Expect(err).ToNot(HaveOccurred())
					vm.Status.SavedState = &v1.VirtualMachineSavedState{
						Phase: v1.HibernationSaved, ClaimName: "state", FileName: hibernation.FileNameFor("state"), SpecHash: hash, SourceUID: "source-uid",
					}
					_, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
					claim := &k8sv1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
						Name: "state", Namespace: vm.Namespace, Labels: map[string]string{v1.AppLabel: "hibernation", v1.VirtualMachineLabel: vm.Name},
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(vm, v1.VirtualMachineGroupVersionKind)},
					}}
					_, err = k8sClient.CoreV1().PersistentVolumeClaims(vm.Namespace).Create(context.TODO(), claim, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
					Expect(controller.pvcStore.Add(claim)).To(Succeed())

					first := settle("")
					Expect(first).ToNot(BeNil())
					Expect(first.Spec.SavedStateSource).ToNot(BeNil())
					updateVMI(func(vmi *v1.VirtualMachineInstance) { vmi.Status.Phase = v1.Scheduling })
					reconcile()
					Expect(getVM().Status.SavedState.Phase).To(Equal(v1.HibernationRestoring))
					Expect(getVM().Status.StateChangeRequests).To(BeEmpty(), "the start request is used up")
					return first.UID
				}

				restoreFailed := func(vmi *v1.VirtualMachineInstance) {
					vmi.Status.Phase = v1.Failed
					vmi.Status.SavedState = &v1.VirtualMachineInstanceSavedStateStatus{Phase: v1.SavedStateRestoreFailed, Message: "corrupt"}
				}
				timedOut := func(vmi *v1.VirtualMachineInstance) {
					vmi.CreationTimestamp = metav1.NewTime(time.Now().Add(-hibernation.RestoreStartTimeout - time.Minute))
				}
				launcherLost := func(vmi *v1.VirtualMachineInstance) { vmi.Status.Phase = v1.Failed }
				deleted := func(vmi *v1.VirtualMachineInstance) { vmi.DeletionTimestamp = new(metav1.Now()) }

				expectStartAccepted := func(resumes bool) {
					expectAccepted(app.StartVMRequestHandler)
					var current types.UID
					if vmi := getVMI(); vmi != nil {
						current = vmi.UID
					}
					next := settle(current)
					Expect(next).ToNot(BeNil(), "an accepted start starts the VM")
					Expect(next.Spec.SavedStateSource != nil).To(Equal(resumes))
				}

				expectBooted := func(vmi *v1.VirtualMachineInstance) {
					Expect(vmi).ToNot(BeNil(), "the VM starts by itself")
					Expect(vmi.Spec.SavedStateSource).To(BeNil())
				}

				// createFromOutdated lets the controller, whose cache shows outdated and no
				// VMI, create another VMI, and returns it. The API server refuses the
				// status update made from the outdated VM.
				createFromOutdated := func(outdated *v1.VirtualMachine) *v1.VirtualMachineInstance {
					refuse := true
					virtFakeClient.PrependReactor("update", "virtualmachines", func(action testing.Action) (bool, runtime.Object, error) {
						if !refuse || action.GetSubresource() != "status" {
							return false, nil, nil
						}
						return true, nil, k8serrors.NewConflict(v1.Resource("virtualmachines"), vm.Name, fmt.Errorf("the VM changed"))
					})
					Expect(virtFakeClient.Tracker().Delete(vmiResource, vm.Namespace, vm.Name)).To(Succeed())
					controller.expectations.DeleteExpectations(key)
					if cached, exists, _ := controller.vmiIndexer.GetByKey(key); exists {
						Expect(controller.vmiIndexer.Delete(cached)).To(Succeed())
					}
					addVirtualMachine(outdated)
					sanityExecute(outdated)
					refuse = false
					vmi := getVMI()
					Expect(vmi).ToNot(BeNil())
					Expect(vmi.Spec.SavedStateSource).ToNot(BeNil())
					return vmi
				}
				outdatedVM := func() *v1.VirtualMachine {
					outdated := getVM().DeepCopy()
					Expect(outdated.Status.SavedState.RestoreStartTimestamp).To(BeNil())
					outdated.Status.StateChangeRequests = []v1.VirtualMachineStateChangeRequest{{Action: v1.StartRequest}}
					return outdated
				}
				mayResume := func(vmi *v1.VirtualMachineInstance) bool {
					allowed, err := hibernation.MayResume(virtClient, vmi)
					Expect(err).ToNot(HaveOccurred())
					return allowed
				}

				DescribeTable("should never resume a state again that a VMI used, when the VM in the cache is outdated", func(runStrategy v1.VirtualMachineRunStrategy) {
					first := resuming(runStrategy)
					Expect(mayResume(getVMI())).To(BeTrue())
					outdated := outdatedVM()
					updateVMI(func(vmi *v1.VirtualMachineInstance) {
						vmi.Status.Phase = v1.Succeeded
						vmi.Status.SavedState = &v1.VirtualMachineInstanceSavedStateStatus{Phase: v1.SavedStateRestored, StartTimestamp: new(metav1.Now())}
						vmi.DeletionTimestamp = new(metav1.Now())
					})
					reconcile()
					Expect(getVM().Status.SavedState.Phase).To(Equal(v1.HibernationRestored))

					second := createFromOutdated(outdated)
					Expect(second.UID).ToNot(Equal(first))
					Expect(mayResume(second)).To(BeFalse(), "its volume is not attached")
					expectBooted(settle(second.UID))
				},
					Entry("Always", v1.RunStrategyAlways),
					Entry("RerunOnFailure", v1.RunStrategyRerunOnFailure),
					Entry("Manual", v1.RunStrategyManual),
					Entry("Once", v1.RunStrategyOnce),
				)

				type outcome int
				const (
					boots outcome = iota
					resumesAgain
					staysStopped
					isAdopted
				)
				recorded := func(phase v1.VirtualMachineSavedStatePhase) func(*v1.VirtualMachine) {
					return func(vm *v1.VirtualMachine) { vm.Status.SavedState.Phase = phase }
				}
				forgotten := func(vm *v1.VirtualMachine) { vm.Status.SavedState = nil }
				retried := func(vm *v1.VirtualMachine) {
					state := vm.Status.SavedState
					state.Phase, state.SupersededUID, state.RestoreUID = v1.HibernationSaved, state.RestoreUID, ""
				}
				discarded := func(vm *v1.VirtualMachine) {
					state := vm.Status.SavedState
					state.Phase, state.Discard, state.RestoreUID = v1.HibernationSaved, true, ""
				}
				unnamed := func(vm *v1.VirtualMachine) { vm.Status.SavedState.RestoreUID = "" }
				stopped := func(vm *v1.VirtualMachine) {
					vm.Status.StateChangeRequests = []v1.VirtualMachineStateChangeRequest{{
						Action: v1.StopRequest, UID: new(vm.Status.SavedState.RestoreUID),
					}}
					vm.Status.SavedState.Phase = v1.HibernationRestored
				}

				DescribeTable("should replace a VMI created from an outdated VM, unless the VM adopts it",
					func(runStrategy v1.VirtualMachineRunStrategy, change func(*v1.VirtualMachine), final bool, expected outcome) {
						resuming(runStrategy)
						outdated := outdatedVM()
						current := getVM().DeepCopy()
						change(current)
						Expect(virtFakeClient.Tracker().Update(v1.SchemeGroupVersion.WithResource("virtualmachines"), current, vm.Namespace)).To(Succeed())

						second := createFromOutdated(outdated)
						Expect(mayResume(second)).To(BeFalse(), "the VM does not record it")
						if final {
							updateVMI(launcherLost)
						}
						next := settle(second.UID)
						switch expected {
						case boots:
							expectBooted(next)
						case resumesAgain:
							Expect(next).ToNot(BeNil())
							Expect(next.Spec.SavedStateSource).ToNot(BeNil())
							Expect(mayResume(next)).To(BeTrue())
						case staysStopped:
							Expect(next).To(BeNil())
							Expect(getVMI()).To(BeNil())
							expectStartAccepted(getVM().Status.SavedState.Phase == v1.HibernationRestoreFailed)
						case isAdopted:
							Expect(next).To(BeNil())
							Expect(getVMI().UID).To(Equal(second.UID))
							Expect(getVMI().DeletionTimestamp).To(BeNil())
							Expect(mayResume(getVMI())).To(BeTrue())
						}
					},
					Entry("Always, the state is forgotten", v1.RunStrategyAlways, forgotten, false, boots),
					Entry("RerunOnFailure, the state is forgotten", v1.RunStrategyRerunOnFailure, forgotten, false, boots),
					Entry("Manual, the state is forgotten", v1.RunStrategyManual, forgotten, false, boots),
					Entry("Once, the state is forgotten, a final VMI", v1.RunStrategyOnce, forgotten, true, boots),
					Entry("Always, discarded", v1.RunStrategyAlways, recorded(v1.HibernationFailed), false, boots),
					Entry("RerunOnFailure, discarded", v1.RunStrategyRerunOnFailure, recorded(v1.HibernationFailed), false, boots),
					Entry("Manual, discarded", v1.RunStrategyManual, recorded(v1.HibernationFailed), false, boots),
					Entry("Manual, discarded, a final VMI", v1.RunStrategyManual, recorded(v1.HibernationFailed), true, boots),
					Entry("Manual, used, a final VMI", v1.RunStrategyManual, recorded(v1.HibernationRestored), true, boots),
					Entry("Once, used, a final VMI", v1.RunStrategyOnce, recorded(v1.HibernationRestored), true, boots),
					Entry("Manual, used, and stopped by the user", v1.RunStrategyManual, stopped, false, staysStopped),
					Entry("RerunOnFailure, used, and stopped by the user", v1.RunStrategyRerunOnFailure, stopped, false, staysStopped),
					Entry("RerunOnFailure, used, and stopped by the user, a final VMI", v1.RunStrategyRerunOnFailure, stopped, true, staysStopped),
					Entry("Always, the resume failed", v1.RunStrategyAlways, recorded(v1.HibernationRestoreFailed), false, staysStopped),
					Entry("Manual, the resume failed", v1.RunStrategyManual, recorded(v1.HibernationRestoreFailed), false, staysStopped),
					Entry("Always, another VMI resumes", v1.RunStrategyAlways, recorded(v1.HibernationRestoring), false, resumesAgain),
					Entry("Manual, another VMI resumes", v1.RunStrategyManual, recorded(v1.HibernationRestoring), false, resumesAgain),
					Entry("Always, retried", v1.RunStrategyAlways, retried, false, isAdopted),
					Entry("Manual, retried", v1.RunStrategyManual, retried, false, isAdopted),
					Entry("Manual, Restoring without a VMI", v1.RunStrategyManual, unnamed, false, isAdopted),
					Entry("Always, Saved and discarded", v1.RunStrategyAlways, discarded, false, boots),
					Entry("Manual, Saved and discarded", v1.RunStrategyManual, discarded, false, boots),
				)

				It("should never delete a VMI that the VM records, although the cache does not show it yet", func() {
					first := resuming(v1.RunStrategyAlways)
					outdated := getVM().DeepCopy()
					outdated.Status.SavedState.RestoreUID = "previous-uid"
					controller.expectations.DeleteExpectations(key)
					addVirtualMachine(outdated)
					sanityExecute(outdated)
					Expect(getVMI().UID).To(Equal(first))
					Expect(getVMI().DeletionTimestamp).To(BeNil())
				})

				DescribeTable("should let an accepted stop win when the resume then fails and the state is discarded", func(end ending) {
					first := resuming(v1.RunStrategyRerunOnFailure)
					expectAccepted(app.StopVMRequestHandler)
					updateVMI(end)
					Expect(settle(first)).To(BeNil())
					Expect(getVM().Status.StateChangeRequests).To(BeEmpty())

					expectAccepted(app.DiscardSavedStateVMRequestHandler)
					Expect(settle(first)).To(BeNil(), "the VM was stopped")
					expectStartAccepted(false)
				},
					Entry("the restore failed", restoreFailed),
					Entry("the launcher was lost", launcherLost),
				)

				It("should let a stop win that arrives while the failed resume is cleaned up", func() {
					first := resuming(v1.RunStrategyRerunOnFailure)
					updateVMI(restoreFailed)
					reconcile()
					Expect(getVM().Status.SavedState.Phase).To(Equal(v1.HibernationRestoreFailed))
					stop := []v1.VirtualMachineStateChangeRequest{{Action: v1.StopRequest, UID: new(first)}}
					cached := getVM().DeepCopy()
					stored := cached.DeepCopy()
					stored.Status.StateChangeRequests = stop
					Expect(virtFakeClient.Tracker().Update(v1.SchemeGroupVersion.WithResource("virtualmachines"), stored, vm.Namespace)).To(Succeed())

					// The stop is not in the cache yet.
					_, syncErr := controller.syncRunStrategy(cached, getVMI(), v1.RunStrategyRerunOnFailure)
					Expect(syncErr).To(HaveOccurred())
					Expect(getVM().Status.StateChangeRequests).To(Equal(stop))
					Expect(settle(first)).To(BeNil())
				})

				DescribeTable("should boot after an old virt-handler ran the VMI and removed the source from its spec", func(phase v1.VirtualMachineInstancePhase) {
					first := resuming(v1.RunStrategyAlways)
					updateVMI(func(vmi *v1.VirtualMachineInstance) {
						vmi.Spec.SavedStateSource = nil
						vmi.Status.Phase = phase
					})
					reconcile()
					Expect(getVM().Status.SavedState.Phase).To(Equal(v1.HibernationFailed))
					updateVMI(func(vmi *v1.VirtualMachineInstance) {
						vmi.Status.Phase = v1.Succeeded
						vmi.DeletionTimestamp = new(metav1.Now())
					})
					expectBooted(settle(first))
				},
					Entry("still running", v1.Running),
					Entry("shut down", v1.Succeeded),
				)

				for _, discard := range []string{"never", "during the resume", "once the resume ended"} {
					DescribeTable("should never leave the VM stuck, with the state discarded "+discard, func(runStrategy v1.VirtualMachineRunStrategy, end ending, expected expectation) {
						first := resuming(runStrategy)
						if discard == "during the resume" {
							expectAccepted(app.DiscardSavedStateVMRequestHandler)
							updateVMI(end)
							expectBooted(settle(first))
							settle(getVMI().UID)
							Expect(getVM().Status.SavedState).To(BeNil())
							Expect(claimExists()).To(BeFalse())
							return
						}

						updateVMI(end)
						next := settle(first)
						Expect(getVM().Status.SavedState.Phase).To(Equal(expected.phase))
						Expect(claimExists()).To(BeTrue(), "the state is kept")
						Expect(next != nil).To(Equal(expected.starts))
						if discard == "never" {
							if !expected.starts {
								expectStartAccepted(true)
							} else {
								Expect(next.Spec.SavedStateSource).ToNot(BeNil())
							}
							return
						}

						expectAccepted(app.DiscardSavedStateVMRequestHandler)
						current := first
						if next != nil {
							current = next.UID
						}
						next = settle(current)
						if expected.startsDiscarded {
							expectBooted(next)
							settle(next.UID)
						} else {
							Expect(next).To(BeNil())
							expectStartAccepted(false)
						}
						Expect(getVM().Status.SavedState).To(BeNil())
						Expect(claimExists()).To(BeFalse())
					},
						Entry("Always, the restore failed", v1.RunStrategyAlways, restoreFailed, expectation{v1.HibernationRestoreFailed, false, true}),
						Entry("Always, timed out", v1.RunStrategyAlways, timedOut, expectation{v1.HibernationRestoreFailed, false, true}),
						Entry("Always, the launcher was lost", v1.RunStrategyAlways, launcherLost, expectation{v1.HibernationRestoring, true, true}),
						Entry("Always, the VMI was deleted", v1.RunStrategyAlways, deleted, expectation{v1.HibernationRestoring, true, true}),
						Entry("RerunOnFailure, the restore failed", v1.RunStrategyRerunOnFailure, restoreFailed, expectation{v1.HibernationRestoreFailed, false, true}),
						Entry("RerunOnFailure, timed out", v1.RunStrategyRerunOnFailure, timedOut, expectation{v1.HibernationRestoreFailed, false, true}),
						Entry("RerunOnFailure, the launcher was lost", v1.RunStrategyRerunOnFailure, launcherLost, expectation{v1.HibernationRestoring, true, true}),
						Entry("RerunOnFailure, the VMI was deleted", v1.RunStrategyRerunOnFailure, deleted, expectation{v1.HibernationSaved, false, false}),
						Entry("Manual, the restore failed", v1.RunStrategyManual, restoreFailed, expectation{v1.HibernationRestoreFailed, false, false}),
						Entry("Manual, timed out", v1.RunStrategyManual, timedOut, expectation{v1.HibernationRestoreFailed, false, false}),
						Entry("Manual, the launcher was lost", v1.RunStrategyManual, launcherLost, expectation{v1.HibernationSaved, false, false}),
						Entry("Manual, the VMI was deleted", v1.RunStrategyManual, deleted, expectation{v1.HibernationSaved, false, false}),
						Entry("Once, the restore failed", v1.RunStrategyOnce, restoreFailed, expectation{v1.HibernationRestoreFailed, false, true}),
						Entry("Once, timed out", v1.RunStrategyOnce, timedOut, expectation{v1.HibernationRestoreFailed, false, true}),
						Entry("Once, the launcher was lost", v1.RunStrategyOnce, launcherLost, expectation{v1.HibernationRestoreFailed, false, true}),
						Entry("Once, the VMI was deleted", v1.RunStrategyOnce, deleted, expectation{v1.HibernationRestoring, true, true}),
					)
				}
			})

			It("should look at the VM again when a timeout of its hibernation expires", func() {
				enableHibernation()
				vm, vmi := failedRestore(v1.RunStrategyAlways, func(state *v1.VirtualMachineSavedState, _ types.UID) {
					state.Phase = v1.HibernationRestoring
				})
				vmi.Status.Phase = v1.Scheduling
				vmi.Status.SavedState = nil
				vmi.CreationTimestamp = metav1.Now()
				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Update(context.TODO(), vmi, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(controller.vmiIndexer.Update(vmi)).To(Succeed())
				before := mockQueue.GetAddAfterEnqueueCount()

				sanityExecute(vm)

				Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(before + 1))
			})

			DescribeTable("should look at the VM again when its PVC is gone", func(deleted func(*k8sv1.PersistentVolumeClaim) any, owned bool) {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				Expect(controller.vmIndexer.Add(vm)).To(Succeed())
				pvc := &k8sv1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "state", Namespace: vm.Namespace}}
				if owned {
					pvc.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(vm, v1.VirtualMachineGroupVersionKind)}
				}

				controller.deletePVC(deleted(pvc))

				if owned {
					Expect(controller.Queue.Len()).To(Equal(1))
				} else {
					Expect(controller.Queue.Len()).To(BeZero())
				}
			},
				Entry("deleted", func(pvc *k8sv1.PersistentVolumeClaim) any { return pvc }, true),
				Entry("deleted unnoticed", func(pvc *k8sv1.PersistentVolumeClaim) any {
					return cache.DeletedFinalStateUnknown{Key: "default/state", Obj: pvc}
				}, true),
				Entry("deleted unnoticed, with an unknown state", func(*k8sv1.PersistentVolumeClaim) any {
					return cache.DeletedFinalStateUnknown{Key: "default/state"}
				}, false),
				Entry("not the PVC of someone else", func(pvc *k8sv1.PersistentVolumeClaim) any { return pvc }, false),
			)

			DescribeTable("should start a halted VM paused with the run strategy it was hibernated with", func(state *v1.VirtualMachineSavedState, expected v1.VirtualMachineRunStrategy) {
				vm, _ := watchtesting.DefaultVirtualMachine(false)
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = new(v1.RunStrategyHalted)
				vm.Status.SavedState = state
				vm.Status.StateChangeRequests = []v1.VirtualMachineStateChangeRequest{{
					Action: v1.StartRequest, Data: map[string]string{v1.StartRequestDataPausedKey: v1.StartRequestDataPausedTrue},
				}}
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				_, _ = controller.syncRunStrategy(vm, nil, v1.RunStrategyHalted)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vm.Spec.RunStrategy).To(HaveValue(Equal(expected)))
			},
				Entry("Once", &v1.VirtualMachineSavedState{Phase: v1.HibernationSaved, RunStrategy: new(v1.RunStrategyOnce)}, v1.RunStrategyOnce),
				Entry("Always, once the state is discarded", &v1.VirtualMachineSavedState{Phase: v1.HibernationSaved, RunStrategy: new(v1.RunStrategyOnce), Discard: true}, v1.RunStrategyAlways),
				Entry("Always", &v1.VirtualMachineSavedState{Phase: v1.HibernationSaved, RunStrategy: new(v1.RunStrategyAlways)}, v1.RunStrategyAlways),
				Entry("Always without a saved state", nil, v1.RunStrategyAlways),
			)
		})

		Context("Changed Block Tracking", func() {
			createKubeVirtConfigWithCBT := func(enableFeatureGate bool) *v1.KubeVirt {
				labelSelector := &metav1.LabelSelector{
					MatchLabels: cbt.CBTLabel,
				}

				kv := &v1.KubeVirt{
					Spec: v1.KubeVirtSpec{
						Configuration: v1.KubeVirtConfiguration{
							ChangedBlockTrackingLabelSelectors: &v1.ChangedBlockTrackingSelectors{
								VirtualMachineLabelSelector: labelSelector,
							},
						},
					},
				}

				if !enableFeatureGate {
					kv.Spec.Configuration.DeveloperConfiguration = &v1.DeveloperConfiguration{
						DisabledFeatureGates: []string{featuregate.IncrementalBackupGate},
					}
				}

				return kv
			}

			// Helper function to create and setup VM with CBT labels
			createVMWithCBTLabels := func() (*v1.VirtualMachine, error) {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				libvmi.WithLabels(cbt.CBTLabel)(vm)

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				if err != nil {
					return nil, err
				}
				addVirtualMachine(vm)
				return vm, nil
			}

			// Helper function for common test execution and basic verification
			executeAndVerifyBasicCBT := func(vm *v1.VirtualMachine) (*v1.VirtualMachine, *v1.VirtualMachineInstance, error) {
				sanityExecute(vm)

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				if err != nil {
					return nil, nil, err
				}

				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				if err != nil {
					return vm, nil, err
				}

				return vm, vmi, nil
			}

			DescribeTable("should set correct CBT state based on feature gate",
				func(enableFeatureGate bool, expectedVMState, expectedVMIState v1.ChangedBlockTrackingState) {
					// Setup KubeVirt config
					kv := createKubeVirtConfigWithCBT(enableFeatureGate)
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)

					// Create VM with CBT labels
					vm, err := createVMWithCBTLabels()
					Expect(err).To(Succeed())

					// Execute and verify
					vm, vmi, err := executeAndVerifyBasicCBT(vm)
					Expect(err).To(Succeed())

					// Verify states
					Expect(cbt.CBTState(vm.Status.ChangedBlockTracking)).To(Equal(expectedVMState))
					Expect(cbt.CBTState(vmi.Status.ChangedBlockTracking)).To(Equal(expectedVMIState))
				},
				Entry("when IncrementalBackup FG is disabled",
					false,
					v1.ChangedBlockTrackingFGDisabled,
					v1.ChangedBlockTrackingUndefined),
				Entry("when IncrementalBackup FG is enabled",
					true,
					v1.ChangedBlockTrackingInitializing,
					v1.ChangedBlockTrackingInitializing),
			)

			Context("Event Handlers", func() {
				Describe("handleKubeVirtUpdate", func() {
					It("should enqueue all VMs when ChangedBlockTrackingLabelSelectors change", func() {
						// Create test VMs in different namespaces
						vm1, _ := watchtesting.DefaultVirtualMachine(true)
						vm1.Name = "test-vm-1"
						vm1.Namespace = "ns1"
						vm2, _ := watchtesting.DefaultVirtualMachine(true)
						vm2.Name = "test-vm-2"
						vm2.Namespace = "default"

						// Add VMs to informer
						Expect(controller.vmIndexer.Add(vm1)).To(Succeed())
						Expect(controller.vmIndexer.Add(vm2)).To(Succeed())

						// Create old and new KubeVrt objects with different CBT selectors
						oldKV := &v1.KubeVirt{
							Name: "kubevirt", Namespace: "kubevirt",
							Spec: v1.KubeVirtSpec{
								Configuration: v1.KubeVirtConfiguration{
									ChangedBlockTrackingLabelSelectors: &v1.ChangedBlockTrackingSelectors{
										NamespaceLabelSelector: &metav1.LabelSelector{
											MatchLabels: map[string]string{"old-label": "old-value"},
										},
									},
								},
							},
						}

						newKV := &v1.KubeVirt{
							Name: "kubevirt", Namespace: "kubevirt",
							Spec: v1.KubeVirtSpec{
								Configuration: v1.KubeVirtConfiguration{
									ChangedBlockTrackingLabelSelectors: &v1.ChangedBlockTrackingSelectors{
										NamespaceLabelSelector: &metav1.LabelSelector{
											MatchLabels: map[string]string{"new-label": "new-value"},
										},
									},
								},
							},
						}

						// Clear any existing items in the queue
						for mockQueue.Len() > 0 {
							item, shutdown := mockQueue.Get()
							if shutdown {
								break
							}
							mockQueue.Done(item)
						}

						// Call the handler
						controller.handleKubeVirtUpdate(oldKV, newKV)

						// Expect both VMs to be enqueued
						Expect(mockQueue.Len()).To(Equal(2))
					})

					It("should not enqueue VMs when ChangedBlockTrackingLabelSelectors don't change", func() {
						// Create test VMs
						vm1, _ := watchtesting.DefaultVirtualMachine(true)
						vm1.Name = "test-vm-1"
						vm1.Namespace = "ns1"

						// Add VM to informer
						Expect(controller.vmIndexer.Add(vm1)).To(Succeed())

						// Create old and new KubeVirt objects with same CBT selectors
						cbtSelectors := &v1.ChangedBlockTrackingSelectors{
							NamespaceLabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"same-label": "same-value"},
							},
						}

						oldKV := &v1.KubeVirt{
							Name: "kubevirt", Namespace: "kubevirt",
							Spec: v1.KubeVirtSpec{
								Configuration: v1.KubeVirtConfiguration{
									ChangedBlockTrackingLabelSelectors: cbtSelectors,
								},
							},
						}

						newKV := &v1.KubeVirt{
							Name: "kubevirt", Namespace: "kubevirt",
							Spec: v1.KubeVirtSpec{
								Configuration: v1.KubeVirtConfiguration{
									ChangedBlockTrackingLabelSelectors: cbtSelectors,
								},
							},
						}

						// Clear any existing items in the queue
						for mockQueue.Len() > 0 {
							item, shutdown := mockQueue.Get()
							if shutdown {
								break
							}
							mockQueue.Done(item)
						}

						// Call the handler
						controller.handleKubeVirtUpdate(oldKV, newKV)

						// Expect no VMs to be enqueued
						Expect(mockQueue.Len()).To(Equal(0))
					})
				})

				Describe("handleNamespaceUpdate", func() {
					BeforeEach(func() {
						// Set up cluster config with CBT selectors
						cbtConfig := &v1.ChangedBlockTrackingSelectors{
							NamespaceLabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"cbt-enabled": "true"},
							},
						}
						kvConfig := &v1.KubeVirtConfiguration{
							ChangedBlockTrackingLabelSelectors: cbtConfig,
						}
						testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
							Name:            "kubevirt",
							Namespace:       "kubevirt",
							ResourceVersion: "1",
							Spec: v1.KubeVirtSpec{
								Configuration: *kvConfig,
							},
						})
					})

					It("should enqueue VMs when namespace labels change affecting CBT selector matching", func() {
						// Create test VMs in the namespace
						vm1, _ := watchtesting.DefaultVirtualMachine(true)
						vm1.Name = "test-vm-1"
						vm1.Namespace = "test-ns"
						vm2, _ := watchtesting.DefaultVirtualMachine(true)
						vm2.Name = "test-vm-2"
						vm2.Namespace = "test-ns"

						// Add VMs to informer
						Expect(controller.vmIndexer.Add(vm1)).To(Succeed())
						Expect(controller.vmIndexer.Add(vm2)).To(Succeed())

						// Create old namespace without CBT label (doesn't match selector)
						oldNS := &k8sv1.Namespace{
							Name:   "test-ns",
							Labels: map[string]string{"other-label": "value"},
						}

						// Create new namespace with CBT label (matches selector)
						newNS := &k8sv1.Namespace{
							Name: "test-ns",
							Labels: map[string]string{
								"other-label": "value",
								"cbt-enabled": "true",
							},
						}

						// Clear any existing items in the queue
						for mockQueue.Len() > 0 {
							item, shutdown := mockQueue.Get()
							if shutdown {
								break
							}
							mockQueue.Done(item)
						}

						// Call the handler
						controller.handleNamespaceUpdate(oldNS, newNS)

						// Expect both VMs in the namespace to be enqueued
						Expect(mockQueue.Len()).To(Equal(2))
					})

					It("should not enqueue VMs when namespace labels change but don't affect CBT selector matching", func() {
						// Create test VMs in the namespace
						vm1, _ := watchtesting.DefaultVirtualMachine(true)
						vm1.Name = "test-vm-1"
						vm1.Namespace = "test-ns"

						// Add VM to informer
						Expect(controller.vmIndexer.Add(vm1)).To(Succeed())

						// Create old and new namespaces that both match the selector
						oldNS := &k8sv1.Namespace{
							Name: "test-ns",
							Labels: map[string]string{
								"cbt-enabled": "true",
								"other-label": "old-value",
							},
						}

						newNS := &k8sv1.Namespace{
							Name: "test-ns",
							Labels: map[string]string{
								"cbt-enabled": "true",
								"other-label": "new-value",
							},
						}

						// Clear any existing items in the queue
						for mockQueue.Len() > 0 {
							item, shutdown := mockQueue.Get()
							if shutdown {
								break
							}
							mockQueue.Done(item)
						}

						// Call the handler
						controller.handleNamespaceUpdate(oldNS, newNS)

						// Expect no VMs to be enqueued since matching status didn't change
						Expect(mockQueue.Len()).To(Equal(0))
					})

					It("should not enqueue VMs when no CBT selectors are configured", func() {
						// Override cluster config to have no CBT selectors
						kvConfigNoCBT := &v1.KubeVirtConfiguration{}
						testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
							Name:            "kubevirt",
							Namespace:       "kubevirt",
							ResourceVersion: "2",
							Spec: v1.KubeVirtSpec{
								Configuration: *kvConfigNoCBT,
							},
						})

						// Create test VM
						vm1, _ := watchtesting.DefaultVirtualMachine(true)
						vm1.Name = "test-vm-1"
						vm1.Namespace = "test-ns"

						// Add VM to informer
						Expect(controller.vmIndexer.Add(vm1)).To(Succeed())

						// Create namespace update
						oldNS := &k8sv1.Namespace{
							Name:   "test-ns",
							Labels: map[string]string{"old-label": "old-value"},
						}

						newNS := &k8sv1.Namespace{
							Name:   "test-ns",
							Labels: map[string]string{"new-label": "new-value"},
						}

						// Clear any existing items in the queue
						for mockQueue.Len() > 0 {
							item, shutdown := mockQueue.Get()
							if shutdown {
								break
							}
							mockQueue.Done(item)
						}

						// Call the handler
						controller.handleNamespaceUpdate(oldNS, newNS)

						// Expect no VMs to be enqueued since no CBT selectors are configured
						Expect(mockQueue.Len()).To(Equal(0))
					})

					It("should not enqueue VMs when namespace labels don't change", func() {
						// Create test VM
						vm1, _ := watchtesting.DefaultVirtualMachine(true)
						vm1.Name = "test-vm-1"
						vm1.Namespace = "test-ns"

						// Add VM to informer
						Expect(controller.vmIndexer.Add(vm1)).To(Succeed())

						// Create old and new namespaces with same labels
						labels := map[string]string{"cbt-enabled": "true"}
						oldNS := &k8sv1.Namespace{
							Name:   "test-ns",
							Labels: labels,
						}

						newNS := &k8sv1.Namespace{
							Name:   "test-ns",
							Labels: labels,
						}

						// Clear any existing items in the queue
						for mockQueue.Len() > 0 {
							item, shutdown := mockQueue.Get()
							if shutdown {
								break
							}
							mockQueue.Done(item)
						}

						// Call the handler
						controller.handleNamespaceUpdate(oldNS, newNS)

						// Expect no VMs to be enqueued since labels didn't change
						Expect(mockQueue.Len()).To(Equal(0))
					})
				})
			})
		})

		Context("VM memory dump", func() {
			const testPVCName = "testPVC"

			It("should add memory dump utility volume to vmi", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vm.Status.Created = true
				vm.Status.Ready = true
				vm.Status.MemoryDumpRequest = &v1.VirtualMachineMemoryDumpRequest{
					ClaimName: testPVCName,
					Phase:     v1.MemoryDumpAssociating,
				}

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				watchtesting.MarkAsReady(vmi)
				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				controller.vmiIndexer.Add(vmi)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Spec.Template.Spec.Volumes).To(BeEmpty())

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(vmi.Spec.UtilityVolumes).To(HaveLen(1))
				Expect(vmi.Spec.UtilityVolumes[0].Name).To(Equal(testPVCName))
			})

			It("should fail a memory dump in progress when the vm restarted", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vm.Status.Created = true
				vm.Status.Ready = true
				vm.Status.MemoryDumpRequest = &v1.VirtualMachineMemoryDumpRequest{
					ClaimName: testPVCName,
					Phase:     v1.MemoryDumpInProgress,
				}

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				watchtesting.MarkAsReady(vmi)
				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				controller.vmiIndexer.Add(vmi)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.MemoryDumpRequest.Phase).To(Equal(v1.MemoryDumpFailed))

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(vmi.Spec.UtilityVolumes).To(BeEmpty())
			})

			deprecatedMemoryDumpVolume := v1.Volume{
				Name: testPVCName,
				MemoryDump: &v1.MemoryDumpVolumeSource{
					PersistentVolumeClaimVolumeSource: v1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: testPVCName,
						},
						Hotpluggable: true,
					},
				},
			}

			It("should strip deprecated memory dump volumes from the vm template", func() {
				vm, _ := watchtesting.DefaultVirtualMachine(false)
				vm.Status.MemoryDumpRequest = &v1.VirtualMachineMemoryDumpRequest{
					ClaimName: testPVCName,
					Phase:     v1.MemoryDumpCompleted,
				}
				vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, deprecatedMemoryDumpVolume)
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Spec.Template.Spec.Volumes).To(BeEmpty())
			})

			It("should not set up a vmi with deprecated memory dump volumes", func() {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, deprecatedMemoryDumpVolume)

				vmi := SetupVMIFromVM(vm)
				Expect(vmi.Spec.Volumes).To(BeEmpty())
			})

		})

		Context("VM printableStatus", func() {

			It("Should set a Stopped status when running=false and VMI doesn't exist", func() {
				vm, _ := watchtesting.DefaultVirtualMachine(false)

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusStopped))
			})

			DescribeTable("should set a Stopped status when VMI exists but stopped", func(phase v1.VirtualMachineInstancePhase, deletionTimestamp *metav1.Time) {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)

				vmi.Status.Phase = phase
				vmi.Status.PhaseTransitionTimestamps = []v1.VirtualMachineInstancePhaseTransitionTimestamp{
					{
						Phase:                    v1.Running,
						PhaseTransitionTimestamp: metav1.Now(),
					},
				}
				vmi.ObjectMeta.DeletionTimestamp = deletionTimestamp

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				controller.vmiIndexer.Add(vmi)

				shouldExpectVMIFinalizerRemoval()

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusStopped))

				// If the VMI is not already marked to be deleted (deletion timestamp is set), it should be deleted
				if deletionTimestamp == nil {
					_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(MatchError(ContainSubstring("not found")))
				}

			},

				Entry("in Succeeded state", v1.Succeeded, nil),
				Entry("in Succeeded state with a deletionTimestamp", v1.Succeeded, &metav1.Time{Time: time.Now()}),
				Entry("in Failed state", v1.Failed, nil),
				Entry("in Failed state with a deletionTimestamp", v1.Failed, &metav1.Time{Time: time.Now()}),
			)

			It("Should set a Starting status when running=true and VMI doesn't exist", func() {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				sanityExecute(vm)

				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusStarting))
			})

			DescribeTable("Should set a Starting status when VMI is in a startup phase", func(phase v1.VirtualMachineInstancePhase) {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)

				vmi.Status.Phase = phase

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)
				controller.vmiIndexer.Add(vmi)

				sanityExecute(vm)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusStarting))
			},

				Entry("VMI has no phase set", v1.VmPhaseUnset),
				Entry("VMI is in Pending phase", v1.Pending),
				Entry("VMI is in Scheduling phase", v1.Scheduling),
				Entry("VMI is in Scheduled phase", v1.Scheduled),
			)

			DescribeTable("Should set a CrashLoop status when VMI is deleted and VM is in crash loop backoff", func(status v1.VirtualMachineStatus, runStrategy v1.VirtualMachineRunStrategy, hasVMI bool, expectCrashloop bool) {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = &runStrategy
				vm.Status = status

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)
				if hasVMI {
					vmi.Status.Phase = v1.Running
					controller.vmiIndexer.Add(vmi)
				}

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				if expectCrashloop {
					Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusCrashLoopBackOff))
				} else {
					Expect(vm.Status.PrintableStatus).ToNot(Equal(v1.VirtualMachineStatusCrashLoopBackOff))
				}
			},

				Entry("vm with runStrategy always and crash loop",
					v1.VirtualMachineStatus{
						StartFailure: &v1.VirtualMachineStartFailure{
							ConsecutiveFailCount: 1,
							RetryAfterTimestamp: &metav1.Time{
								Time: time.Now().Add(300 * time.Second),
							},
						},
					},
					v1.RunStrategyAlways,
					false,
					true),
				Entry("vm with runStrategy rerun on failure and crash loop",
					v1.VirtualMachineStatus{
						StartFailure: &v1.VirtualMachineStartFailure{
							ConsecutiveFailCount: 1,
							RetryAfterTimestamp: &metav1.Time{
								Time: time.Now().Add(300 * time.Second),
							},
						},
					},
					v1.RunStrategyRerunOnFailure,
					false,
					true),
				Entry("vm with runStrategy halt should not report crash loop",
					v1.VirtualMachineStatus{
						StartFailure: &v1.VirtualMachineStartFailure{
							ConsecutiveFailCount: 1,
							RetryAfterTimestamp: &metav1.Time{
								Time: time.Now().Add(300 * time.Second),
							},
						},
					},
					v1.RunStrategyHalted,
					false,
					false),
				Entry("vm with runStrategy manual should not report crash loop",
					v1.VirtualMachineStatus{
						StartFailure: &v1.VirtualMachineStartFailure{
							ConsecutiveFailCount: 1,
							RetryAfterTimestamp: &metav1.Time{
								Time: time.Now().Add(300 * time.Second),
							},
						},
					},
					v1.RunStrategyManual,
					false,
					false),
				Entry("vm with runStrategy once should not report crash loop",
					v1.VirtualMachineStatus{
						StartFailure: &v1.VirtualMachineStartFailure{
							ConsecutiveFailCount: 1,
							RetryAfterTimestamp: &metav1.Time{
								Time: time.Now().Add(300 * time.Second),
							},
						},
					},
					v1.RunStrategyOnce,
					true,
					false),
				Entry("vm with runStrategy always and VMI still exists should not report crash loop",
					v1.VirtualMachineStatus{
						StartFailure: &v1.VirtualMachineStartFailure{
							ConsecutiveFailCount: 1,
							RetryAfterTimestamp: &metav1.Time{
								Time: time.Now().Add(300 * time.Second),
							},
						},
					},
					v1.RunStrategyAlways,
					true,
					false),
			)
			Context("VM with DataVolumes", func() {
				var vm *v1.VirtualMachine
				var vmi *v1.VirtualMachineInstance

				BeforeEach(func() {
					vm, vmi = watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
						Name: "test1",
						DataVolume: &v1.DataVolumeSource{
							Name: "dv1",
						},
					})

					vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
						Name:      "dv1",
						Namespace: vm.Namespace,
					})
				})

				DescribeTable("Should set a appropriate status when DataVolume exists but not bound", func(running bool, phase cdiv1.DataVolumePhase, status v1.VirtualMachinePrintableStatus) {
					if running {
						vm.Spec.RunStrategy = new(v1.RunStrategyAlways)
					} else {
						vm.Spec.RunStrategy = new(v1.RunStrategyHalted)
					}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					dv, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)
					dv.Status.Phase = phase
					controller.dataVolumeStore.Add(dv)

					pvc := k8sv1.PersistentVolumeClaim{
						Name:      dv.Name,
						Namespace: dv.Namespace,
						Status: k8sv1.PersistentVolumeClaimStatus{
							Phase: k8sv1.ClaimPending,
						},
					}
					Expect(controller.pvcStore.Add(&pvc)).To(Succeed())

					sanityExecute(vm)

					if running {
						_, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
						Expect(err).NotTo(HaveOccurred())
					}

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PrintableStatus).To(Equal(status))
				},
					Entry("Started VM PendingPopulation", true, cdiv1.PendingPopulation, v1.VirtualMachineStatusWaitingForVolumeBinding),
					Entry("Started VM WFFC", true, cdiv1.WaitForFirstConsumer, v1.VirtualMachineStatusWaitingForVolumeBinding),
					Entry("Stopped VM PendingPopulation", false, cdiv1.PendingPopulation, v1.VirtualMachineStatusStopped),
					Entry("Stopped VM", false, cdiv1.WaitForFirstConsumer, v1.VirtualMachineStatusStopped),
				)

				DescribeTable("Should set a Provisioning status when DataVolume bound but not ready",
					func(dvPhase cdiv1.DataVolumePhase) {
						vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
						Expect(err).To(Succeed())
						addVirtualMachine(vm)

						dv, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)
						dv.Status.Phase = dvPhase
						dv.Status.Conditions = append(dv.Status.Conditions, cdiv1.DataVolumeCondition{
							Type:   cdiv1.DataVolumeBound,
							Status: k8sv1.ConditionTrue,
						})
						controller.dataVolumeStore.Add(dv)

						sanityExecute(vm)

						_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
						matcher := MatchError(ContainSubstring("not found"))
						if dvPhase == cdiv1.WaitForFirstConsumer {
							matcher = Succeed()
						}
						Expect(err).To(matcher)

						vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
						Expect(err).To(Succeed())
						Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusProvisioning))
					},

					Entry("DataVolume is in ImportScheduled phase", cdiv1.ImportScheduled),
					Entry("DataVolume is in ImportInProgress phase", cdiv1.ImportInProgress),
					Entry("DataVolume is in WaitForFirstConsumer phase", cdiv1.WaitForFirstConsumer),
				)

				DescribeTable("Should set a DataVolumeError status when DataVolume reports an error", func(dvFunc func(*cdiv1.DataVolume)) {
					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					dv, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)
					dvFunc(dv)
					controller.dataVolumeStore.Add(dv)

					sanityExecute(vm)
					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusDataVolumeError))
				},

					Entry(
						"DataVolume is in Failed phase",
						func(dv *cdiv1.DataVolume) {
							dv.Status.Phase = cdiv1.Failed
						},
					),
					Entry(
						"DataVolume Running condition is in error",
						func(dv *cdiv1.DataVolume) {
							dv.Status.Conditions = append(dv.Status.Conditions, cdiv1.DataVolumeCondition{
								Type:   cdiv1.DataVolumeRunning,
								Status: k8sv1.ConditionFalse,
								Reason: "Error",
							})
						},
					),
				)

				It("Should clear a DataVolumeError status when the DataVolume error is gone", func() {
					vm.Status.PrintableStatus = v1.VirtualMachineStatusDataVolumeError
					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					dv, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)
					dv.Status.Phase = cdiv1.CloneInProgress
					dv.Status.Conditions = append(dv.Status.Conditions, cdiv1.DataVolumeCondition{
						Type:   cdiv1.DataVolumeBound,
						Status: k8sv1.ConditionTrue,
					})
					controller.dataVolumeStore.Add(dv)

					sanityExecute(vm)
					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusProvisioning))
				})

				It("Should set a Provisioning status when one DataVolume is ready and another isn't", func() {
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
						Name: "test2",
						DataVolume: &v1.DataVolumeSource{
							Name: "dv2",
						},
					})

					vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
						Name:      "dv2",
						Namespace: vm.Namespace,
					})

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					dv1, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)
					dv1.Status.Phase = cdiv1.Succeeded
					dv1.Status.Conditions = append(dv1.Status.Conditions, cdiv1.DataVolumeCondition{
						Type:   cdiv1.DataVolumeBound,
						Status: k8sv1.ConditionTrue,
					})
					dv2, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[1], vm)
					dv2.Status.Phase = cdiv1.ImportInProgress
					dv2.Status.Conditions = append(dv2.Status.Conditions, cdiv1.DataVolumeCondition{
						Type:   cdiv1.DataVolumeBound,
						Status: k8sv1.ConditionTrue,
					})

					controller.dataVolumeStore.Add(dv1)
					controller.dataVolumeStore.Add(dv2)

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusProvisioning))
				})

				It("should set a Provisioning status and add a Failure condition if DV PVC creation fails due to exceeded quota", func() {
					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					dv, _ := watchutil.CreateDataVolumeManifest(virtClient, vm.Spec.DataVolumeTemplates[0], vm)
					dv.Status.Phase = cdiv1.Pending
					dv.Status.Conditions = append(dv.Status.Conditions, cdiv1.DataVolumeCondition{
						Type:   cdiv1.DataVolumeBound,
						Status: k8sv1.ConditionUnknown,
						Reason: "ErrExceededQuota",
						Message: "persistentvolumeclaims \"dv1\" is forbidden: exceeded quota: storage, " +
							"requested: requests.storage=2Gi, used: requests.storage=0, limited: requests.storage=1Gi",
					})
					controller.dataVolumeStore.Add(dv)

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusProvisioning))

					cond := virtcontroller.NewVirtualMachineConditionManager().GetCondition(vm, v1.VirtualMachineFailure)
					Expect(cond).To(Not(BeNil()))
					Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"Type":   Equal(v1.VirtualMachineFailure),
						"Reason": Equal("FailedCreate"),
						"Message": And(
							ContainSubstring("Error encountered while creating DataVolumes"),
							ContainSubstring("importer is not running due to an error"),
							ContainSubstring("forbidden: exceeded quota: storage"),
						),
					}))
				})
			})

			Context("VM with PersistentVolumeClaims", func() {
				var vm *v1.VirtualMachine

				BeforeEach(func() {
					vm, _ = watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
						Name: "test1",
						PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
							ClaimName: "pvc1"},
					})

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)
				})

				DescribeTable("Should set a WaitingForVolumeBinding status when PersistentVolumeClaim exists but unbound", func(pvcPhase k8sv1.PersistentVolumeClaimPhase) {
					pvc := k8sv1.PersistentVolumeClaim{
						Name:      "pvc1",
						Namespace: vm.Namespace,
						Status: k8sv1.PersistentVolumeClaimStatus{
							Phase: pvcPhase,
						},
					}
					Expect(controller.pvcStore.Add(&pvc)).To(Succeed())

					sanityExecute(vm)

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusWaitingForVolumeBinding))

				},

					Entry("PersistentVolumeClaim is in Pending phase", k8sv1.ClaimPending),
					Entry("PersistentVolumeClaim is in Lost phase", k8sv1.ClaimLost),
				)

				It("Should NOT set WaitingForVolumeBinding when RerunOnFailure VM was stopped and PVC is unbound", func() {
					err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Delete(context.TODO(), vm.Name, metav1.DeleteOptions{})
					Expect(err).To(Succeed())

					vm, _ = watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Running = nil
					vm.Spec.RunStrategy = new(v1.RunStrategyRerunOnFailure)
					vm.Status.RunStrategy = v1.RunStrategyRerunOnFailure
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
						Name: "test1",
						PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
							ClaimName: "pvc1"},
					})

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					pvc := k8sv1.PersistentVolumeClaim{
						Name:      "pvc1",
						Namespace: vm.Namespace,
						Status: k8sv1.PersistentVolumeClaimStatus{
							Phase: k8sv1.ClaimPending,
						},
					}
					Expect(controller.pvcStore.Add(&pvc)).To(Succeed())

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusStopped))
				})

			})

			It("should set a Running status when VMI is running but not paused", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)

				vmi.Status.Phase = v1.Running
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)
				controller.vmiIndexer.Add(vmi)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusRunning))
			})

			It("should set a Paused status when VMI is running but is paused", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)

				vmi.Status.Phase = v1.Running
				vmi.Status.Conditions = append(vmi.Status.Conditions, v1.VirtualMachineInstanceCondition{
					Type:   v1.VirtualMachineInstancePaused,
					Status: k8sv1.ConditionTrue,
				})

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)
				controller.vmiIndexer.Add(vmi)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusPaused))
			})

			DescribeTable("should set a Stopping status when VMI has a deletion timestamp set", func(phase v1.VirtualMachineInstancePhase, condType v1.VirtualMachineInstanceConditionType) {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)

				vmi.ObjectMeta.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				vmi.Status.Phase = phase

				if condType != "" {
					vmi.Status.Conditions = append(vmi.Status.Conditions, v1.VirtualMachineInstanceCondition{
						Type:   condType,
						Status: k8sv1.ConditionTrue,
					})
				}

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)
				controller.vmiIndexer.Add(vmi)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusStopping))
			},

				Entry("when VMI is pending", v1.Pending, v1.VirtualMachineInstanceConditionType("")),
				Entry("when VMI is provisioning", v1.Pending, v1.VirtualMachineInstanceProvisioning),
				Entry("when VMI is scheduling", v1.Scheduling, v1.VirtualMachineInstanceConditionType("")),
				Entry("when VMI is scheduled", v1.Scheduling, v1.VirtualMachineInstanceConditionType("")),
				Entry("when VMI is running", v1.Running, v1.VirtualMachineInstanceConditionType("")),
				Entry("when VMI is paused", v1.Running, v1.VirtualMachineInstancePaused),
			)

			Context("should set a Terminating status when VM has a deletion timestamp set", func() {
				DescribeTable("when VMI exists", func(phase v1.VirtualMachineInstancePhase, condType v1.VirtualMachineInstanceConditionType) {
					vm, vmi := watchtesting.DefaultVirtualMachine(true)

					vm.ObjectMeta.DeletionTimestamp = &metav1.Time{Time: time.Now()}
					vmi.Status.Phase = phase

					if condType != "" {
						vmi.Status.Conditions = append(vmi.Status.Conditions, v1.VirtualMachineInstanceCondition{
							Type:   condType,
							Status: k8sv1.ConditionTrue,
						})
					}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
					controller.vmiIndexer.Add(vmi)

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusTerminating))

					_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
					Expect(err).To(MatchError(ContainSubstring("not found")))
				},

					Entry("when VMI is pending", v1.Pending, v1.VirtualMachineInstanceConditionType("")),
					Entry("when VMI is provisioning", v1.Pending, v1.VirtualMachineInstanceProvisioning),
					Entry("when VMI is scheduling", v1.Scheduling, v1.VirtualMachineInstanceConditionType("")),
					Entry("when VMI is scheduled", v1.Scheduling, v1.VirtualMachineInstanceConditionType("")),
					Entry("when VMI is running", v1.Running, v1.VirtualMachineInstanceConditionType("")),
					Entry("when VMI is paused", v1.Running, v1.VirtualMachineInstancePaused),
				)

				It("when VMI exists and has a deletion timestamp set", func() {
					vm, vmi := watchtesting.DefaultVirtualMachine(true)

					vm.ObjectMeta.DeletionTimestamp = &metav1.Time{Time: time.Now()}
					vmi.ObjectMeta.DeletionTimestamp = &metav1.Time{Time: time.Now()}
					vmi.Status.Phase = v1.Running

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)
					controller.vmiIndexer.Add(vmi)

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusTerminating))
				})

				DescribeTable("when VMI does not exist", func(running bool) {
					vm, _ := watchtesting.DefaultVirtualMachine(running)

					vm.ObjectMeta.DeletionTimestamp = &metav1.Time{Time: time.Now()}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Finalizers).To(BeEmpty())
					Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusTerminating))
				},

					Entry("with running: true", true),
					Entry("with running: false", false),
				)
			})

			It("should set a Migrating status when VMI is migrating", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)

				vmi.Status.Phase = v1.Running
				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
					StartTimestamp: &metav1.Time{Time: time.Now()},
				}

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)
				controller.vmiIndexer.Add(vmi)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusMigrating))
			})

			It("should set an Unknown status when VMI is in unknown phase", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)

				vmi.Status.Phase = v1.Unknown

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)
				controller.vmiIndexer.Add(vmi)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.PrintableStatus).To(Equal(v1.VirtualMachineStatusUnknown))
			})

			DescribeTable("should set a failure status in accordance to VMI condition",
				func(status v1.VirtualMachinePrintableStatus, cond v1.VirtualMachineInstanceCondition) {

					vm, vmi := watchtesting.DefaultVirtualMachine(true)
					vmi.Status.Phase = v1.Scheduling
					vmi.Status.Conditions = append(vmi.Status.Conditions, cond)

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)
					controller.vmiIndexer.Add(vmi)

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PrintableStatus).To(Equal(status))
				},

				Entry("FailedUnschedulable", v1.VirtualMachineStatusUnschedulable,
					v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceConditionType(k8sv1.PodScheduled),
						Status: k8sv1.ConditionFalse,
						Reason: k8sv1.PodReasonUnschedulable,
					},
				),
				Entry("FailedPvcNotFound", v1.VirtualMachineStatusPvcNotFound,
					v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceSynchronized,
						Status: k8sv1.ConditionFalse,
						Reason: virtcontroller.FailedPvcNotFoundReason,
					},
				),
				Entry("ErrorPvcNotFound for a missing VirtualMachineState PVC", v1.VirtualMachineStatusPvcNotFound,
					v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceSynchronized,
						Status: k8sv1.ConditionFalse,
						Reason: virtcontroller.VirtualMachineStatePVCNotFoundReason,
					},
				),
				Entry("ErrorVMStateInUse", v1.VirtualMachineStatusVMStateInUse,
					v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceSynchronized,
						Status: k8sv1.ConditionFalse,
						Reason: virtcontroller.VirtualMachineStateInUseReason,
					},
				),
			)

			DescribeTable("should set an ImagePullBackOff/ErrPullImage statuses according to VMI Synchronized condition", func(reason string, expectedStatus v1.VirtualMachinePrintableStatus) {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vmi.Status.Phase = v1.Scheduling
				vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{
					{
						Type:   v1.VirtualMachineInstanceSynchronized,
						Status: k8sv1.ConditionFalse,
						Reason: reason,
					},
				}

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)
				controller.vmiIndexer.Add(vmi)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.PrintableStatus).To(Equal(expectedStatus))
			},
				Entry("Reason: ErrImagePull", virtcontroller.ErrImagePullReason, v1.VirtualMachineStatusErrImagePull),
				Entry("Reason: ImagePullBackOff", virtcontroller.ImagePullBackOffReason, v1.VirtualMachineStatusImagePullBackOff),
				Entry("Reason: InvalidImageName", virtcontroller.InvalidImageNameReason, v1.VirtualMachineStatusErrImagePull),
			)
		})

		Context("Instancetype and Preferences", func() {

			const resourceUID types.UID = "9160e5de-2540-476a-86d9-af0081aee68a"
			const resourceGeneration int64 = 1

			var (
				vm *v1.VirtualMachine

				instancetypeObj *instancetypev1beta1.VirtualMachineInstancetype
				preference      *instancetypev1beta1.VirtualMachinePreference

				fakeInstancetypeClients       instancetypeclientset.InstancetypeV1beta1Interface
				fakeInstancetypeClient        instancetypeclientset.VirtualMachineInstancetypeInterface
				fakeClusterInstancetypeClient instancetypeclientset.VirtualMachineClusterInstancetypeInterface
				fakePreferenceClient          instancetypeclientset.VirtualMachinePreferenceInterface
				fakeClusterPreferenceClient   instancetypeclientset.VirtualMachineClusterPreferenceInterface

				instancetypeInformerStore        cache.Store
				clusterInstancetypeInformerStore cache.Store
				preferenceInformerStore          cache.Store
				clusterPreferenceInformerStore   cache.Store
				controllerrevisionInformerStore  cache.Store
			)

			BeforeEach(func() {
				vm, _ = watchtesting.DefaultVirtualMachine(true)

				// We need to clear the domainSpec here to ensure the instancetype doesn't conflict
				vm.Spec.Template.Spec.Domain = v1.DomainSpec{}

				fakeInstancetypeClients = fake.NewSimpleClientset().InstancetypeV1beta1()

				fakeInstancetypeClient = fakeInstancetypeClients.VirtualMachineInstancetypes(metav1.NamespaceDefault)
				virtClient.EXPECT().VirtualMachineInstancetype(gomock.Any()).Return(fakeInstancetypeClient).AnyTimes()

				fakeClusterInstancetypeClient = fakeInstancetypeClients.VirtualMachineClusterInstancetypes()
				virtClient.EXPECT().VirtualMachineClusterInstancetype().Return(fakeClusterInstancetypeClient).AnyTimes()

				fakePreferenceClient = fakeInstancetypeClients.VirtualMachinePreferences(metav1.NamespaceDefault)
				virtClient.EXPECT().VirtualMachinePreference(gomock.Any()).Return(fakePreferenceClient).AnyTimes()

				fakeClusterPreferenceClient = fakeInstancetypeClients.VirtualMachineClusterPreferences()
				virtClient.EXPECT().VirtualMachineClusterPreference().Return(fakeClusterPreferenceClient).AnyTimes()

				k8sClient = k8sfake.NewSimpleClientset()
				virtClient.EXPECT().AppsV1().Return(k8sClient.AppsV1()).AnyTimes()

				instancetypeInformer, _ := testutils.NewFakeInformerFor(&instancetypev1beta1.VirtualMachineInstancetype{})
				instancetypeInformerStore = instancetypeInformer.GetStore()

				clusterInstancetypeInformer, _ := testutils.NewFakeInformerFor(&instancetypev1beta1.VirtualMachineClusterInstancetype{})
				clusterInstancetypeInformerStore = clusterInstancetypeInformer.GetStore()

				preferenceInformer, _ := testutils.NewFakeInformerFor(&instancetypev1beta1.VirtualMachinePreference{})
				preferenceInformerStore = preferenceInformer.GetStore()

				clusterPreferenceInformer, _ := testutils.NewFakeInformerFor(&instancetypev1beta1.VirtualMachineClusterPreference{})
				clusterPreferenceInformerStore = clusterPreferenceInformer.GetStore()

				controllerrevisionInformer, _ := testutils.NewFakeInformerFor(&appsv1.ControllerRevision{})
				controllerrevisionInformerStore = controllerrevisionInformer.GetStore()

				controller.instancetypeController = instancetypecontroller.New(
					instancetypeInformerStore,
					clusterInstancetypeInformerStore,
					preferenceInformerStore,
					clusterPreferenceInformerStore,
					controllerrevisionInformerStore,
					virtClient,
					config,
					controller.recorder,
				)

				instancetypeObj = &instancetypev1beta1.VirtualMachineInstancetype{
					APIVersion: instancetypev1beta1.SchemeGroupVersion.String(),
					Kind:       "VirtualMachineInstancetype",
					Name:       "instancetype",
					Namespace:  vm.Namespace,
					UID:        resourceUID,
					Generation: resourceGeneration,
					Spec: instancetypev1beta1.VirtualMachineInstancetypeSpec{
						CPU: instancetypev1beta1.CPUInstancetype{
							Guest: uint32(2),
						},
						Memory: instancetypev1beta1.MemoryInstancetype{
							Guest: resource.MustParse("128M"),
						},
					},
				}
				_, err := virtClient.VirtualMachineInstancetype(vm.Namespace).Create(context.Background(), instancetypeObj, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				err = instancetypeInformerStore.Add(instancetypeObj)
				Expect(err).NotTo(HaveOccurred())

				preference = &instancetypev1beta1.VirtualMachinePreference{
					Name:       "preference",
					Namespace:  vm.Namespace,
					UID:        resourceUID,
					Generation: resourceGeneration,
					APIVersion: instancetypev1beta1.SchemeGroupVersion.String(),
					Kind:       "VirtualMachinePreference",
					Spec: instancetypev1beta1.VirtualMachinePreferenceSpec{
						Firmware: &instancetypev1beta1.FirmwarePreferences{
							DeprecatedPreferredUseEfi: new(true),
						},
						Devices: &instancetypev1beta1.DevicePreferences{
							PreferredDiskBus:        v1.DiskBusVirtio,
							PreferredInterfaceModel: "virtio",
							PreferredInputBus:       v1.InputBusUSB,
							PreferredInputType:      v1.InputTypeTablet,
						},
					},
				}
				_, err = virtClient.VirtualMachinePreference(vm.Namespace).Create(context.Background(), preference, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				err = preferenceInformerStore.Add(preference)
				Expect(err).NotTo(HaveOccurred())
			})

			It("should capture instance type and preference RevisionNames in VirtualMachine ControllerRevision", func() {
				vm.Spec.Instancetype = &v1.InstancetypeMatcher{
					Name: instancetypeObj.Name,
					Kind: instancetypeapi.SingularResourceName,
				}
				vm.Spec.Preference = &v1.PreferenceMatcher{
					Name: preference.Name,
					Kind: instancetypeapi.SingularPreferenceResourceName,
				}
				vm, err := virtClient.VirtualMachine(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				addVirtualMachine(vm)
				sanityExecute(vm)

				vm, err = virtClient.VirtualMachine(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())

				Expect(revision.HasControllerRevisionRef(vm.Status.InstancetypeRef)).To(BeTrue())
				Expect(revision.HasControllerRevisionRef(vm.Status.PreferenceRef)).To(BeTrue())

				vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi.Status.VirtualMachineRevisionName).ToNot(BeEmpty())

				vmRevision, err := virtClient.AppsV1().ControllerRevisions(vm.Namespace).Get(
					context.Background(), vmi.Status.VirtualMachineRevisionName, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmRevision).ToNot(BeNil())

				revisionData := &VirtualMachineRevisionData{}
				Expect(json.Unmarshal(vmRevision.Data.Raw, revisionData)).To(Succeed())
				Expect(revisionData.Spec.Instancetype).ToNot(BeNil())
				Expect(revisionData.Spec.Instancetype.RevisionName).To(Equal(vm.Status.InstancetypeRef.ControllerRevisionRef.Name))
				Expect(revisionData.Spec.Preference).ToNot(BeNil())
				Expect(revisionData.Spec.Preference.RevisionName).To(Equal(vm.Status.PreferenceRef.ControllerRevisionRef.Name))
			})

			It("should not capture instance type or preference ControllerRevisionRefs if matchers are nil - bug #16071", func() {
				vm.Spec.Instancetype = &v1.InstancetypeMatcher{
					Name: instancetypeObj.Name,
					Kind: instancetypeapi.SingularResourceName,
				}
				vm.Spec.Preference = &v1.PreferenceMatcher{
					Name: preference.Name,
					Kind: instancetypeapi.SingularPreferenceResourceName,
				}
				vm.Spec.RunStrategy = new(v1.RunStrategyHalted)

				var err error
				vm, err = virtClient.VirtualMachine(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				addVirtualMachine(vm)
				sanityExecute(vm)

				vm, err = virtClient.VirtualMachine(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())

				Expect(revision.HasControllerRevisionRef(vm.Status.InstancetypeRef)).To(BeTrue())
				Expect(revision.HasControllerRevisionRef(vm.Status.PreferenceRef)).To(BeTrue())

				vm.Spec.Instancetype = nil
				vm.Spec.Preference = nil
				vm.Spec.RunStrategy = new(v1.RunStrategyAlways)

				vm, err = virtClient.VirtualMachine(vm.Namespace).Update(context.TODO(), vm, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())

				addVirtualMachine(vm)
				sanityExecute(vm)

				//FIXME(lyarwood): status.{InstancetypeRef,PreferenceRef} should also be removed
				// vm, err = virtClient.VirtualMachine(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				// Expect(err).ToNot(HaveOccurred())
				//
				// Expect(revision.HasControllerRevisionRef(vm.Status.InstancetypeRef)).To(BeFalse())
				// Expect(revision.HasControllerRevisionRef(vm.Status.PreferenceRef)).To(BeFalse())

				vmi, err := virtClient.VirtualMachineInstance(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi.Status.VirtualMachineRevisionName).ToNot(BeEmpty())

				vmRevision, err := virtClient.AppsV1().ControllerRevisions(vm.Namespace).Get(
					context.Background(), vmi.Status.VirtualMachineRevisionName, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmRevision).ToNot(BeNil())

				revisionData := &VirtualMachineRevisionData{}
				Expect(json.Unmarshal(vmRevision.Data.Raw, revisionData)).To(Succeed())
				Expect(revisionData.Spec.Instancetype).To(BeNil())
				Expect(revisionData.Spec.Preference).To(BeNil())
			})

			Context("preference", func() {
				var (
					clusterPreference *instancetypev1beta1.VirtualMachineClusterPreference
				)

				BeforeEach(func() {
					clusterPreference = &instancetypev1beta1.VirtualMachineClusterPreference{
						Name:       "clusterPreference",
						UID:        resourceUID,
						Generation: resourceGeneration,
						APIVersion: instancetypev1beta1.SchemeGroupVersion.String(),
						Kind:       "VirtualMachineClusterPreference",
						Spec: instancetypev1beta1.VirtualMachinePreferenceSpec{
							Firmware: &instancetypev1beta1.FirmwarePreferences{
								DeprecatedPreferredUseEfi: new(true),
							},
							Devices: &instancetypev1beta1.DevicePreferences{
								PreferredDiskBus:        v1.DiskBusVirtio,
								PreferredInterfaceModel: "virtio",
								PreferredInputBus:       v1.InputBusUSB,
								PreferredInputType:      v1.InputTypeTablet,
							},
						},
					}
					_, err := virtClient.VirtualMachineClusterPreference().Create(context.Background(), clusterPreference, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())

					err = clusterPreferenceInformerStore.Add(clusterPreference)
					Expect(err).NotTo(HaveOccurred())
				})

				It("should apply preferences to default network interface", func() {

					vm.Spec.Preference = &v1.PreferenceMatcher{
						Name: preference.Name,
						Kind: instancetypeapi.SingularPreferenceResourceName,
					}

					vm.Spec.Template.Spec.Domain.Devices.Interfaces = []v1.Interface{}
					vm.Spec.Template.Spec.Networks = []v1.Network{}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					expectedPreferenceRevision, err := revision.CreateControllerRevision(vm, preference)
					Expect(err).ToNot(HaveOccurred())

					sanityExecute(vm)

					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(vmi.Spec.Domain.Devices.Interfaces[0].Model).To(Equal(preference.Spec.Devices.PreferredInterfaceModel))
					Expect(vmi.Spec.Networks).To(Equal([]v1.Network{*libvmi.PodNetwork("default")}))

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PreferenceRef.ControllerRevisionRef.Name).To(Equal(expectedPreferenceRevision.Name))
				})

				It("should apply preferredAutoattachPodInterface and skip adding default network interface", func() {

					autoattachPodInterfacePreference := &instancetypev1beta1.VirtualMachinePreference{
						Name:       "autoattachPodInterfacePreference",
						Namespace:  vm.Namespace,
						UID:        resourceUID,
						Generation: resourceGeneration,
						Spec: instancetypev1beta1.VirtualMachinePreferenceSpec{
							Devices: &instancetypev1beta1.DevicePreferences{
								PreferredAutoattachPodInterface: new(false),
							},
						},
					}

					_, err := virtClient.VirtualMachinePreference(vm.Namespace).Create(context.Background(), autoattachPodInterfacePreference, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())

					vm.Spec.Preference = &v1.PreferenceMatcher{
						Name: autoattachPodInterfacePreference.Name,
						Kind: instancetypeapi.SingularPreferenceResourceName,
					}

					vm.Spec.Template.Spec.Domain.Devices.Interfaces = []v1.Interface{}
					vm.Spec.Template.Spec.Networks = []v1.Network{}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					expectedPreferenceRevision, err := revision.CreateControllerRevision(vm, autoattachPodInterfacePreference)
					Expect(err).ToNot(HaveOccurred())

					sanityExecute(vm)

					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(*vmi.Spec.Domain.Devices.AutoattachPodInterface).To(BeFalse())
					Expect(vmi.Spec.Domain.Devices.Interfaces).To(BeEmpty())
					Expect(vmi.Spec.Networks).To(BeEmpty())

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PreferenceRef.ControllerRevisionRef.Name).To(Equal(expectedPreferenceRevision.Name))
				})

				It("should apply preferences to default volume disk", func() {

					vm.Spec.Preference = &v1.PreferenceMatcher{
						Name: preference.Name,
						Kind: instancetypeapi.SingularPreferenceResourceName,
					}

					presentVolumeName := "present-vol"
					missingVolumeName := "missing-vol"
					vm.Spec.Template.Spec.Domain.Devices.Disks = []v1.Disk{
						{
							Name: presentVolumeName,
							Disk: &v1.DiskTarget{
								Bus: v1.DiskBusSATA,
							},
						},
					}
					vm.Spec.Template.Spec.Volumes = []v1.Volume{
						{
							Name: presentVolumeName,
						},
						{
							Name: missingVolumeName,
						},
					}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					expectedPreferenceRevision, err := revision.CreateControllerRevision(vm, preference)
					Expect(err).ToNot(HaveOccurred())

					sanityExecute(vm)

					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(vmi.Spec.Domain.Devices.Disks).To(HaveLen(2))
					Expect(vmi.Spec.Domain.Devices.Disks[0].Name).To(Equal(presentVolumeName))
					// Assert that the preference hasn't overwritten anything defined by the user
					Expect(vmi.Spec.Domain.Devices.Disks[0].Disk.Bus).To(Equal(v1.DiskBusSATA))
					Expect(vmi.Spec.Domain.Devices.Disks[1].Name).To(Equal(missingVolumeName))
					// Assert that it has however been applied to the newly introduced disk
					Expect(vmi.Spec.Domain.Devices.Disks[1].Disk.Bus).To(Equal(preference.Spec.Devices.PreferredDiskBus))

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PreferenceRef.ControllerRevisionRef.Name).To(Equal(expectedPreferenceRevision.Name))
				})

				It("should apply preferences to AutoattachInputDevice attached input device", func() {

					vm.Spec.Preference = &v1.PreferenceMatcher{
						Name: preference.Name,
						Kind: instancetypeapi.SingularPreferenceResourceName,
					}

					vm.Spec.Template.Spec.Domain.Devices.AutoattachInputDevice = new(true)

					expectedPreferenceRevision, err := revision.CreateControllerRevision(vm, preference)
					Expect(err).ToNot(HaveOccurred())

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					sanityExecute(vm)

					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(vmi.Spec.Domain.Devices.Inputs).To(HaveLen(1))
					Expect(vmi.Spec.Domain.Devices.Inputs[0].Name).To(Equal("default-0"))
					Expect(vmi.Spec.Domain.Devices.Inputs[0].Type).To(Equal(preference.Spec.Devices.PreferredInputType))
					Expect(vmi.Spec.Domain.Devices.Inputs[0].Bus).To(Equal(preference.Spec.Devices.PreferredInputBus))

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PreferenceRef.ControllerRevisionRef.Name).To(Equal(expectedPreferenceRevision.Name))
				})

				It("should apply preferences to preferredAutoattachInputDevice attached input device", func() {

					autoattachInputDevicePreference := &instancetypev1beta1.VirtualMachinePreference{
						Name:       "autoattachInputDevicePreference",
						Namespace:  vm.Namespace,
						UID:        resourceUID,
						Generation: resourceGeneration,
						Spec: instancetypev1beta1.VirtualMachinePreferenceSpec{
							Devices: &instancetypev1beta1.DevicePreferences{
								PreferredAutoattachInputDevice: new(true),
								PreferredInputBus:              v1.InputBusVirtio,
								PreferredInputType:             v1.InputTypeTablet,
							},
						},
					}
					_, err := virtClient.VirtualMachinePreference(vm.Namespace).Create(context.Background(), autoattachInputDevicePreference, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())

					vm.Spec.Preference = &v1.PreferenceMatcher{
						Name: autoattachInputDevicePreference.Name,
						Kind: instancetypeapi.SingularPreferenceResourceName,
					}

					expectedPreferenceRevision, err := revision.CreateControllerRevision(vm, autoattachInputDevicePreference)
					Expect(err).ToNot(HaveOccurred())

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					sanityExecute(vm)

					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(vmi.Spec.Domain.Devices.Inputs).To(HaveLen(1))
					Expect(vmi.Spec.Domain.Devices.Inputs[0].Name).To(Equal("default-0"))
					Expect(vmi.Spec.Domain.Devices.Inputs[0].Type).To(Equal(autoattachInputDevicePreference.Spec.Devices.PreferredInputType))
					Expect(vmi.Spec.Domain.Devices.Inputs[0].Bus).To(Equal(autoattachInputDevicePreference.Spec.Devices.PreferredInputBus))

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PreferenceRef.ControllerRevisionRef.Name).To(Equal(expectedPreferenceRevision.Name))
				})

				It("should apply preferredAutoattachInputDevice and skip adding default input device", func() {

					autoattachInputDevicePreference := &instancetypev1beta1.VirtualMachinePreference{
						Name:       "preferredAutoattachInputDevicePreference",
						Namespace:  vm.Namespace,
						UID:        resourceUID,
						Generation: resourceGeneration,
						Spec: instancetypev1beta1.VirtualMachinePreferenceSpec{
							Devices: &instancetypev1beta1.DevicePreferences{
								PreferredAutoattachInputDevice: new(false),
							},
						},
					}

					_, err := virtClient.VirtualMachinePreference(vm.Namespace).Create(context.Background(), autoattachInputDevicePreference, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())

					vm.Spec.Preference = &v1.PreferenceMatcher{
						Name: autoattachInputDevicePreference.Name,
						Kind: instancetypeapi.SingularPreferenceResourceName,
					}

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					expectedPreferenceRevision, err := revision.CreateControllerRevision(vm, autoattachInputDevicePreference)
					Expect(err).ToNot(HaveOccurred())

					sanityExecute(vm)

					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(*vmi.Spec.Domain.Devices.AutoattachInputDevice).To(BeFalse())
					Expect(vmi.Spec.Domain.Devices.Inputs).To(BeEmpty())

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm.Status.PreferenceRef.ControllerRevisionRef.Name).To(Equal(expectedPreferenceRevision.Name))
				})
			})
		})

		DescribeTable("should add the default network interface",
			func(iface string, field gstruct.Fields) {
				vm, _ := watchtesting.DefaultVirtualMachine(true)

				testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
					Spec: v1.KubeVirtSpec{
						Configuration: v1.KubeVirtConfiguration{
							NetworkConfiguration: &v1.NetworkConfiguration{
								NetworkInterface: iface,
							},
						},
					},
				})

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				sanityExecute(vm)

				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi.Spec.Networks).To(ContainElements(*libvmi.PodNetwork("default")))
				Expect(vmi.Spec.Domain.Devices.Interfaces).To(ContainElements(gstruct.MatchFields(gstruct.IgnoreExtras,
					gstruct.Fields{
						"InterfaceBindingMethod": gstruct.MatchFields(gstruct.IgnoreExtras, field),
					},
				)))

			},
			Entry("as bridge", "bridge", gstruct.Fields{"Bridge": Not(BeNil())}),
			Entry("as masquerade", "masquerade", gstruct.Fields{"Masquerade": Not(BeNil())}),
		)

		It("should reject adding a default deprecated slirp interface", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)

			testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
				Spec: v1.KubeVirtSpec{
					Configuration: v1.KubeVirtConfiguration{
						NetworkConfiguration: &v1.NetworkConfiguration{
							NetworkInterface:               string(v1.DeprecatedSlirpInterface),
							DeprecatedPermitSlirpInterface: new(true),
						},
					},
				},
			})

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			sanityExecute(vm)

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).To(MatchError(ContainSubstring("not found")))
		})

		DescribeTable("should not add the default interfaces if", func(interfaces []v1.Interface, networks []v1.Network) {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Domain.Devices.Interfaces = append([]v1.Interface{}, interfaces...)
			vm.Spec.Template.Spec.Networks = append([]v1.Network{}, networks...)

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			sanityExecute(vm)

			vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(vmi.Spec.Networks).To(ContainElements(networks))
			Expect(vmi.Spec.Domain.Devices.Interfaces).To(ContainElements(interfaces))
		},
			Entry("interfaces and networks are non-empty", []v1.Interface{{Name: "a"}}, []v1.Network{{Name: "b"}}),
			Entry("interfaces is non-empty", []v1.Interface{{Name: "a"}}, []v1.Network{}),
			Entry("networks is non-empty", []v1.Interface{}, []v1.Network{{Name: "b"}}),
		)

		DescribeTable("call to synchronizer", func(syncer testSynchronizer, expectCond v1.VirtualMachineCondition, expectCondCount int) {
			vm, vmi := watchtesting.DefaultVirtualMachine(true)
			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			addVirtualMachine(vm)
			controller.netSynchronizer = syncer

			watchtesting.MarkAsReady(vmi)
			vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			controller.vmiIndexer.Add(vmi)

			sanityExecute(vm)

			vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())

			Expect(vm.Status.Conditions).To(ContainElement(
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Type":    Equal(expectCond.Type),
					"Status":  Equal(expectCond.Status),
					"Reason":  Equal(expectCond.Reason),
					"Message": Equal(expectCond.Message),
				}),
			))
			Expect(vm.Status.Conditions).To(HaveLen(expectCondCount))

			_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
		},
			Entry(
				"succeeds",
				testSynchronizer{},
				v1.VirtualMachineCondition{Type: v1.VirtualMachineReady, Status: k8sv1.ConditionTrue}, 1,
			),
			Entry(
				"fails with proper error",
				testSynchronizer{err: common.NewSyncError(fmt.Errorf("good error"), "good reason")},
				v1.VirtualMachineCondition{Type: v1.VirtualMachineFailure, Status: k8sv1.ConditionTrue, Reason: "good reason", Message: "good error"}, 2,
			),
			Entry(
				"fails with unsupported error",
				testSynchronizer{err: fmt.Errorf("bad error")},
				v1.VirtualMachineCondition{Type: v1.VirtualMachineFailure, Status: k8sv1.ConditionTrue, Reason: "UnsupportedSyncError", Message: "unsupported error: bad error"}, 2,
			),
		)

		It("should add a missing volume disk", func() {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			presentVolumeName := "present-vol"
			missingVolumeName := "missing-vol"
			vm.Spec.Template.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: presentVolumeName,
				},
			}
			vm.Spec.Template.Spec.Volumes = []v1.Volume{
				{
					Name: presentVolumeName,
				},
				{
					Name: missingVolumeName,
				},
			}

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			sanityExecute(vm)

			vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(vmi.Spec.Domain.Devices.Disks).To(ContainElements(
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{"Name": Equal(presentVolumeName)}),
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{"Name": Equal(missingVolumeName)}),
			))

		})

		DescribeTable("AutoattachInputDevice should ", func(autoAttach *bool, existingInputDevices []v1.Input, matcher gomegatypes.GomegaMatcher) {
			vm, _ := watchtesting.DefaultVirtualMachine(true)
			vm.Spec.Template.Spec.Domain.Devices.AutoattachInputDevice = autoAttach
			vm.Spec.Template.Spec.Domain.Devices.Inputs = existingInputDevices

			vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
			Expect(err).To(Succeed())
			addVirtualMachine(vm)

			sanityExecute(vm)

			vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(vmi.Spec.Domain.Devices.Inputs).To(matcher)

		},
			Entry("add default input device when enabled in VirtualMachine", new(true), []v1.Input{},
				ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Name": Equal("default-0"),
				}))),
			Entry("not add default input device when disabled by VirtualMachine", new(false), []v1.Input{},
				BeEmpty()),
			Entry("not add default input device by default", nil, []v1.Input{},
				BeEmpty()),
			Entry("not add default input device when devices already present in VirtualMachine", new(true), []v1.Input{{Name: "existing-0"}},
				ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Name": Equal("existing-0"),
				}))),
		)

		Context("Live update features", func() {
			const maxSocketsFromSpec uint32 = 24
			const maxSocketsFromConfig uint32 = 48
			maxGuestFromSpec := resource.MustParse("4Gi")
			maxGuestFromConfig := resource.MustParse("8Gi")

			Context("CPU", func() {
				It("should honour the maximum CPU sockets from VM spec", func() {
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Domain.CPU = &v1.CPU{MaxSockets: maxSocketsFromSpec}

					vmi := SetupVMIFromVM(vm)
					Expect(vmi.Spec.Domain.CPU.MaxSockets).To(Equal(maxSocketsFromSpec))
				})

				It("should prefer maximum CPU sockets from VM spec rather than from cluster config", func() {
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Domain.CPU = &v1.CPU{MaxSockets: maxSocketsFromSpec}
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								LiveUpdateConfiguration: &v1.LiveUpdateConfiguration{
									MaxCpuSockets: new(maxSocketsFromConfig),
								},
								VMRolloutStrategy: &liveUpdate,
							},
						},
					})

					vmi := SetupVMIFromVM(vm)
					Expect(vmi.Spec.Domain.CPU.MaxSockets).To(Equal(maxSocketsFromSpec))
				})

				DescribeTable("should patch VMI when CPU hotplug is requested", func(resources v1.ResourceRequirements) {
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Domain.Resources = resources
					vm.Spec.Template.Spec.Domain.CPU = &v1.CPU{
						Sockets: 2,
					}

					vmi := api.NewMinimalVMI(vm.Name)
					vmi.Spec.Domain.CPU = &v1.CPU{
						Sockets:    1,
						MaxSockets: 4,
					}
					vmi.Spec.Domain.Resources = resources

					vcpusDelta := int64(vm.Spec.Template.Spec.Domain.CPU.Sockets - vmi.Spec.Domain.CPU.Sockets)
					resourcesDelta := resource.NewMilliQuantity(vcpusDelta*int64(1000*(1.0/float32(config.GetCPUAllocationRatio()))), resource.DecimalSI)

					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())

					err = controller.handleCPUChangeRequest(vm, vmi)
					Expect(err).ToNot(HaveOccurred())

					updatedVMI, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(updatedVMI.Spec.Domain.CPU.Sockets).To(Equal(vm.Spec.Template.Spec.Domain.CPU.Sockets))

					if !resources.Requests.Cpu().IsZero() {
						expectedCpuReq := vmi.Spec.Domain.Resources.Requests.Cpu().DeepCopy()
						expectedCpuReq.Add(*resourcesDelta)

						Expect(updatedVMI.Spec.Domain.Resources.Requests.Cpu().String()).To(Equal(expectedCpuReq.String()))
					}

					if !resources.Limits.Cpu().IsZero() {
						expectedCpuLim := vmi.Spec.Domain.Resources.Limits.Cpu().DeepCopy()
						expectedCpuLim.Add(*resourcesDelta)

						Expect(updatedVMI.Spec.Domain.Resources.Limits.Cpu().String()).To(Equal(expectedCpuLim.String()))
					}
				},
					Entry("with no resources set", v1.ResourceRequirements{}),
					Entry("with cpu request set", v1.ResourceRequirements{
						Requests: k8sv1.ResourceList{
							k8sv1.ResourceCPU: resource.MustParse("100m"),
						},
					}),
					Entry("with cpu request and limits set", v1.ResourceRequirements{
						Requests: k8sv1.ResourceList{
							k8sv1.ResourceCPU: resource.MustParse("100m"),
						},
						Limits: k8sv1.ResourceList{
							k8sv1.ResourceCPU: resource.MustParse("400m"),
						},
					}),
				)

				It("should correctly bump requests and limits when multiple hotplugs are performed", func() {
					resources := v1.ResourceRequirements{
						Requests: k8sv1.ResourceList{
							k8sv1.ResourceCPU: resource.MustParse("100m"),
						},
						Limits: k8sv1.ResourceList{
							k8sv1.ResourceCPU: resource.MustParse("200m"),
						},
					}

					vm, _ := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Domain.Resources = resources
					vm.Spec.Template.Spec.Domain.CPU = &v1.CPU{
						Sockets: 2,
					}

					vmi := api.NewMinimalVMI(vm.Name)
					vmi.Spec.Domain.CPU = &v1.CPU{
						Sockets:    1,
						MaxSockets: 4,
					}
					vmi.Spec.Domain.Resources = resources

					originalVMI, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())

					By("first hotplug")
					err = controller.handleCPUChangeRequest(vm, vmi)
					Expect(err).ToNot(HaveOccurred())

					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(vmi.Spec.Domain.CPU.Sockets).To(Equal(vm.Spec.Template.Spec.Domain.CPU.Sockets))

					By("second hotplug")
					vm.Spec.Template.Spec.Domain.CPU.Sockets = 3
					vcpusDelta := int64(vm.Spec.Template.Spec.Domain.CPU.Sockets - originalVMI.Spec.Domain.CPU.Sockets)
					resourcesDelta := resource.NewMilliQuantity(vcpusDelta*int64(1000*(1.0/float32(config.GetCPUAllocationRatio()))), resource.DecimalSI)

					err = controller.handleCPUChangeRequest(vm, vmi)
					Expect(err).ToNot(HaveOccurred())

					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(vmi.Spec.Domain.CPU.Sockets).To(Equal(vm.Spec.Template.Spec.Domain.CPU.Sockets))

					expectedCpuReq := originalVMI.Spec.Domain.Resources.Requests.Cpu().DeepCopy()
					expectedCpuReq.Add(*resourcesDelta)
					Expect(vmi.Spec.Domain.Resources.Requests.Cpu().String()).To(Equal(expectedCpuReq.String()))

					expectedCpuLim := originalVMI.Spec.Domain.Resources.Limits.Cpu().DeepCopy()
					expectedCpuLim.Add(*resourcesDelta)
					Expect(vmi.Spec.Domain.Resources.Limits.Cpu().String()).To(Equal(expectedCpuLim.String()))
				})

				It("should raise RestartRequired condition for ARM64 VM", func() {
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Architecture = "arm64"
					vm.Spec.Template.Spec.Domain.CPU = &v1.CPU{
						Sockets:    2,
						MaxSockets: 4,
					}

					vmi := SetupVMIFromVM(vm)
					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
					controller.vmiIndexer.Add(vmi)

					vm.Spec.Template.Spec.Domain.CPU = &v1.CPU{
						Sockets: 3,
					}
					addVirtualMachine(vm)
					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.Background(), vm, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())

					sanityExecute(vm)

					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(vm).To(matcher.HaveConditionTrue(v1.VirtualMachineRestartRequired))
				})
			})

			Context("Memory", func() {
				It("should honour the max guest memory from VM spec", func() {
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					guestMemory := resource.MustParse("64Mi")
					vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{
						Guest:    &guestMemory,
						MaxGuest: &maxGuestFromSpec,
					}

					vmi := SetupVMIFromVM(vm)
					Expect(*vmi.Spec.Domain.Memory.MaxGuest).To(Equal(maxGuestFromSpec))
				})

				It("should prefer maxGuest from VM spec rather than from cluster config", func() {
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					guestMemory := resource.MustParse("64Mi")
					vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{
						Guest:    &guestMemory,
						MaxGuest: &maxGuestFromSpec,
					}
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								LiveUpdateConfiguration: &v1.LiveUpdateConfiguration{
									MaxGuest: &maxGuestFromConfig,
								},
								VMRolloutStrategy: &liveUpdate,
							},
						},
					})

					vmi := SetupVMIFromVM(vm)
					Expect(*vmi.Spec.Domain.Memory.MaxGuest).To(Equal(maxGuestFromSpec))
				})

				DescribeTable("should patch VMI when memory hotplug is requested", func(resources v1.ResourceRequirements) {
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					newMemory := resource.MustParse("2Gi")
					vm.Spec.Template.Spec.Domain.Resources = resources
					vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{Guest: &newMemory}
					vm.Spec.Template.Spec.Architecture = "amd64"

					vmi := api.NewMinimalVMI(vm.Name)
					guestMemory := resource.MustParse("1Gi")
					vmi.Spec.Domain.Memory = &v1.Memory{Guest: &guestMemory, MaxGuest: &maxGuestFromSpec}
					vmi.Spec.Domain.Resources = resources

					vmi.Status.Memory = &v1.MemoryStatus{
						GuestAtBoot:    &guestMemory,
						GuestCurrent:   &guestMemory,
						GuestRequested: &guestMemory,
					}
					vmiCondManager := virtcontroller.NewVirtualMachineInstanceConditionManager()
					vmiCondManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceIsMigratable,
						Status: k8sv1.ConditionTrue,
					})

					vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())

					Expect(controller.handleMemoryHotplugRequest(vm, vmi)).To(Succeed())

					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())

					Expect(vm).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired), "No RestartRequired condition should be set")

					Expect(vmi.Spec.Domain.Memory.Guest.Cmp(*vm.Spec.Template.Spec.Domain.Memory.Guest)).To(Equal(0), "The VMI Guest should match VM's")

					if !resources.Requests.Memory().IsZero() {
						expectedMemReq := resources.Requests.Memory().Value() + newMemory.Value() - guestMemory.Value()
						Expect(vmi.Spec.Domain.Resources.Requests.Memory().Value()).To(Equal(expectedMemReq))
					}
				},
					Entry("with memory request set", v1.ResourceRequirements{
						Requests: k8sv1.ResourceList{
							k8sv1.ResourceMemory: resource.MustParse("1Gi"),
						},
					}),
					Entry("with memory request and limits set", v1.ResourceRequirements{
						Requests: k8sv1.ResourceList{
							k8sv1.ResourceMemory: resource.MustParse("1Gi"),
						},
						Limits: k8sv1.ResourceList{
							k8sv1.ResourceMemory: resource.MustParse("4Gi"),
						},
					}),
				)

				It("should not patch VMI if memory hotplug is already in progress", func() {
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					newMemory := resource.MustParse("128Mi")
					vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{Guest: &newMemory}
					vm.Spec.Template.Spec.Architecture = "amd64"

					vmi := api.NewMinimalVMI(vm.Name)
					guestMemory := resource.MustParse("1Gi")
					vmi.Spec.Domain.Memory = &v1.Memory{Guest: &guestMemory, MaxGuest: &maxGuestFromSpec}
					vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = guestMemory
					vmi.Status.Memory = &v1.MemoryStatus{
						GuestAtBoot:    &guestMemory,
						GuestCurrent:   &guestMemory,
						GuestRequested: &guestMemory,
					}

					vmiCondManager := virtcontroller.NewVirtualMachineInstanceConditionManager()
					vmiCondManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceIsMigratable,
						Status: k8sv1.ConditionTrue,
					})

					vmiCondManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceMemoryChange,
						Status: k8sv1.ConditionTrue,
					})

					err := controller.handleMemoryHotplugRequest(vm, vmi)
					Expect(err).To(HaveOccurred())
				})

				It("should not patch VMI if a migration is in progress", func() {
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					newMemory := resource.MustParse("128Mi")
					vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{Guest: &newMemory}
					vm.Spec.Template.Spec.Architecture = "amd64"

					vmi := api.NewMinimalVMI(vm.Name)
					guestMemory := resource.MustParse("1Gi")
					vmi.Spec.Domain.Memory = &v1.Memory{Guest: &guestMemory, MaxGuest: &maxGuestFromSpec}
					vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = guestMemory
					vmi.Status.Memory = &v1.MemoryStatus{
						GuestAtBoot:  &guestMemory,
						GuestCurrent: &guestMemory,
					}
					vmi.Spec.Architecture = "amd64"
					vmiCondManager := virtcontroller.NewVirtualMachineInstanceConditionManager()
					vmiCondManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceIsMigratable,
						Status: k8sv1.ConditionTrue,
					})

					migrationStart := metav1.Now()
					vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
						StartTimestamp: &migrationStart,
					}

					err := controller.handleMemoryHotplugRequest(vm, vmi)
					Expect(err).To(HaveOccurred())
				})

				It("should not patch VMI if guest memory did not change", func() {
					guestMemory := resource.MustParse("1Gi")
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{Guest: &guestMemory}
					vm.Spec.Template.Spec.Architecture = "amd64"

					vmi := api.NewMinimalVMI(vm.Name)
					vmi.Spec.Domain.Memory = &v1.Memory{Guest: &guestMemory, MaxGuest: &maxGuestFromSpec}
					vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = guestMemory
					vmi.Status.Memory = &v1.MemoryStatus{
						GuestAtBoot:  &guestMemory,
						GuestCurrent: &guestMemory,
					}
					vmi.Spec.Architecture = "amd64"
					vmiCondManager := virtcontroller.NewVirtualMachineInstanceConditionManager()
					vmiCondManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceIsMigratable,
						Status: k8sv1.ConditionTrue,
					})

					err := controller.handleMemoryHotplugRequest(vm, vmi)
					Expect(err).ToNot(HaveOccurred())
				})

				It("should set a restartRequired condition if the memory decreased from start", func() {
					guestMemory := resource.MustParse("2Gi")
					newMemory := resource.MustParse("1Gi")
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{Guest: &newMemory}
					vm.Spec.Template.Spec.Architecture = "amd64"

					vmi := api.NewMinimalVMI(vm.Name)
					vmi.Spec.Domain.Memory = &v1.Memory{Guest: &guestMemory, MaxGuest: &maxGuestFromSpec}
					vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = guestMemory
					vmi.Status.Memory = &v1.MemoryStatus{
						GuestAtBoot:  &guestMemory,
						GuestCurrent: &guestMemory,
					}
					vmi.Spec.Architecture = "amd64"
					vmiCondManager := virtcontroller.NewVirtualMachineInstanceConditionManager()
					vmiCondManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceIsMigratable,
						Status: k8sv1.ConditionTrue,
					})

					err := controller.handleMemoryHotplugRequest(vm, vmi)
					Expect(err).ToNot(HaveOccurred())

					Expect(vm).To(matcher.HaveConditionTrue(v1.VirtualMachineRestartRequired))
				})

				It("should set a restartRequired condition if VM does not support memory hotplug", func() {
					guestMemory := resource.MustParse("2Gi")
					newMemory := resource.MustParse("4Gi")
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{Guest: &newMemory}
					vm.Spec.Template.Spec.Architecture = "risc-v"

					vmi := api.NewMinimalVMI(vm.Name)
					vmi.Spec.Domain.Memory = &v1.Memory{Guest: &guestMemory, MaxGuest: &maxGuestFromSpec}
					vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = guestMemory
					vmi.Status.Memory = &v1.MemoryStatus{
						GuestAtBoot:  &guestMemory,
						GuestCurrent: &guestMemory,
					}
					vmi.Spec.Architecture = "amd64"
					vmiCondManager := virtcontroller.NewVirtualMachineInstanceConditionManager()
					vmiCondManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceIsMigratable,
						Status: k8sv1.ConditionTrue,
					})

					err := controller.handleMemoryHotplugRequest(vm, vmi)
					Expect(err).ToNot(HaveOccurred())

					Expect(virtFakeClient.Actions()).To(WithTransform(func(actions []testing.Action) []testing.Action {
						var patchActions []testing.Action
						for _, action := range actions {
							if action.GetVerb() == "patch" && action.GetResource().Resource == "virtualmachineinstances" {
								patchActions = append(patchActions, action)
							}
						}
						return patchActions
					}, BeEmpty()))

					vmCondManager := virtcontroller.NewVirtualMachineConditionManager()
					cond := vmCondManager.GetCondition(vm, v1.VirtualMachineRestartRequired)
					Expect(cond).To(Not(BeNil()))
					Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"Type":    Equal(v1.VirtualMachineRestartRequired),
						"Message": ContainSubstring("memory hotplug not supported"),
						"Status":  Equal(k8sv1.ConditionTrue),
					}))
				})

				It("should set a restartRequired condition if memory hotplug failed", func() {
					guestMemory := resource.MustParse("1Gi")
					newMemory := resource.MustParse("2Gi")
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{Guest: &newMemory}
					vm.Spec.Template.Spec.Architecture = "amd64"

					vmi := api.NewMinimalVMI(vm.Name)
					vmi.Spec.Domain.Memory = &v1.Memory{Guest: &guestMemory, MaxGuest: &maxGuestFromSpec}
					vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = guestMemory
					vmi.Status.Memory = &v1.MemoryStatus{
						GuestAtBoot:  &guestMemory,
						GuestCurrent: &guestMemory,
					}
					vmi.Spec.Architecture = "amd64"
					vmiCondManager := virtcontroller.NewVirtualMachineInstanceConditionManager()
					vmiCondManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceIsMigratable,
						Status: k8sv1.ConditionTrue,
					})
					vmiCondManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceMemoryChange,
						Status: k8sv1.ConditionFalse,
					})

					err := controller.handleMemoryHotplugRequest(vm, vmi)
					Expect(err).ToNot(HaveOccurred())

					Expect(virtFakeClient.Actions()).To(WithTransform(func(actions []testing.Action) []testing.Action {
						var patchActions []testing.Action
						for _, action := range actions {
							if action.GetVerb() == "patch" && action.GetResource().Resource == "virtualmachineinstances" {
								patchActions = append(patchActions, action)
							}
						}
						return patchActions
					}, BeEmpty()))

					vmCondManager := virtcontroller.NewVirtualMachineConditionManager()
					cond := vmCondManager.GetCondition(vm, v1.VirtualMachineRestartRequired)
					Expect(cond).To(Not(BeNil()))
					Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"Type":    Equal(v1.VirtualMachineRestartRequired),
						"Message": ContainSubstring("memory updated in template spec. Memory-hotplug failed and is not available for this VM configuration"),
						"Status":  Equal(k8sv1.ConditionTrue),
					}))
				})

				It("should set a restartRequired condition if memory hotplug is incompatible with the VM configuration", func() {
					guestMemory := resource.MustParse("1Gi")
					newMemory := resource.MustParse("2Gi")
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{Guest: &newMemory}
					vm.Spec.Template.Spec.Architecture = "risc-v"

					vmi := api.NewMinimalVMI(vm.Name)
					vmi.Spec.Domain.Memory = &v1.Memory{Guest: &guestMemory, MaxGuest: nil}
					vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = guestMemory
					vmi.Status.Memory = &v1.MemoryStatus{
						GuestAtBoot:  &guestMemory,
						GuestCurrent: &guestMemory,
					}
					vmiCondManager := virtcontroller.NewVirtualMachineInstanceConditionManager()
					vmiCondManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceIsMigratable,
						Status: k8sv1.ConditionTrue,
					})

					err := controller.handleMemoryHotplugRequest(vm, vmi)
					Expect(err).ToNot(HaveOccurred())

					Expect(virtFakeClient.Actions()).To(WithTransform(func(actions []testing.Action) []testing.Action {
						var patchActions []testing.Action
						for _, action := range actions {
							if action.GetVerb() == "patch" && action.GetResource().Resource == "virtualmachineinstances" {
								patchActions = append(patchActions, action)
							}
						}
						return patchActions
					}, BeEmpty()))

					vmCondManager := virtcontroller.NewVirtualMachineConditionManager()
					cond := vmCondManager.GetCondition(vm, v1.VirtualMachineRestartRequired)
					Expect(cond).To(Not(BeNil()))
					Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"Type":    Equal(v1.VirtualMachineRestartRequired),
						"Message": ContainSubstring("memory updated in template spec. Memory-hotplug is not available for this VM configuration"),
						"Status":  Equal(k8sv1.ConditionTrue),
					}))
				})

				It("should set a restartRequired condition if VM is not migratable", func() {
					guestMemory := resource.MustParse("1Gi")
					newMemory := resource.MustParse("2Gi")
					vm, _ := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{Guest: &newMemory}
					vm.Spec.Template.Spec.Architecture = "amd64"

					vmi := api.NewMinimalVMI(vm.Name)
					vmi.Spec.Domain.Memory = &v1.Memory{Guest: &guestMemory, MaxGuest: nil}
					vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = guestMemory
					vmi.Status.Memory = &v1.MemoryStatus{
						GuestAtBoot:  &guestMemory,
						GuestCurrent: &guestMemory,
					}

					vmiCondManager := virtcontroller.NewVirtualMachineInstanceConditionManager()
					vmiCondManager.UpdateCondition(vmi, &v1.VirtualMachineInstanceCondition{
						Type:   v1.VirtualMachineInstanceIsMigratable,
						Status: k8sv1.ConditionFalse,
					})

					err := controller.handleMemoryHotplugRequest(vm, vmi)
					Expect(err).ToNot(HaveOccurred())

					Expect(virtFakeClient.Actions()).To(WithTransform(func(actions []testing.Action) []testing.Action {
						var patchActions []testing.Action
						for _, action := range actions {
							if action.GetVerb() == "patch" && action.GetResource().Resource == "virtualmachineinstances" {
								patchActions = append(patchActions, action)
							}
						}
						return patchActions
					}, BeEmpty()))

					vmCondManager := virtcontroller.NewVirtualMachineConditionManager()
					cond := vmCondManager.GetCondition(vm, v1.VirtualMachineRestartRequired)
					Expect(cond).To(Not(BeNil()))
					Expect(*cond).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"Type":    Equal(v1.VirtualMachineRestartRequired),
						"Message": ContainSubstring("memory updated in template spec. Memory-hotplug is only available for migratable VMs"),
						"Status":  Equal(k8sv1.ConditionTrue),
					}))
				})
			})

			Context("Tolerations", func() {
				DescribeTable("should be live-updated", func(existingTolerations, updatedTolerations []k8sv1.Toleration) {
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								VMRolloutStrategy: &liveUpdate,
							},
						},
					})

					vm, vmi := watchtesting.DefaultVirtualMachine(true)

					vm.Spec.Template.Spec.Tolerations = updatedTolerations
					vmi.Spec.Tolerations = existingTolerations

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())

					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

					addVirtualMachine(vm)

					sanityExecute(vm)

					Expect(kvtesting.FilterActions(&virtFakeClient.Fake, "patch", "virtualmachineinstances")).To(HaveLen(1))

					By("Expecting to see the updated VMI with the added tolerations")
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					Expect(vmi.Spec.Tolerations).To(Equal(updatedTolerations))
				},
					Entry("when adding a toleration from an empty set",
						nil,
						[]k8sv1.Toleration{{
							Effect:   k8sv1.TaintEffectNoExecute,
							Key:      "testTaint",
							Operator: k8sv1.TolerationOpExists,
						}},
					),
					Entry("when adding a new toleration",
						[]k8sv1.Toleration{{
							Effect:   k8sv1.TaintEffectNoExecute,
							Key:      "testTaint",
							Operator: k8sv1.TolerationOpExists,
						}},
						[]k8sv1.Toleration{
							{
								Effect:   k8sv1.TaintEffectNoExecute,
								Key:      "testTaint",
								Operator: k8sv1.TolerationOpExists,
							},

							{
								Effect:   k8sv1.TaintEffectNoExecute,
								Key:      "testTaint2",
								Operator: k8sv1.TolerationOpExists,
							},
						},
					),
					Entry("when removing a toleration",
						[]k8sv1.Toleration{
							{
								Effect:   k8sv1.TaintEffectNoExecute,
								Key:      "testTaint",
								Operator: k8sv1.TolerationOpExists,
							},

							{
								Effect:   k8sv1.TaintEffectNoExecute,
								Key:      "testTaint2",
								Operator: k8sv1.TolerationOpExists,
							},
						},
						[]k8sv1.Toleration{{
							Effect:   k8sv1.TaintEffectNoExecute,
							Key:      "testTaint",
							Operator: k8sv1.TolerationOpExists,
						}},
					),
					Entry("when removing all tolerations",
						[]k8sv1.Toleration{{
							Effect:   k8sv1.TaintEffectNoExecute,
							Key:      "testTaint",
							Operator: k8sv1.TolerationOpExists,
						}},
						nil,
					),
				)
			})

			Context("Affinity", func() {
				It("should be live-updated", func() {
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								VMRolloutStrategy: &liveUpdate,
							},
						},
					})

					vm, vmi := watchtesting.DefaultVirtualMachine(true)

					affinity := k8sv1.Affinity{
						PodAffinity: &k8sv1.PodAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: []k8sv1.PodAffinityTerm{
								{
									LabelSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"test": "nmc",
										},
									},
								},
							},
						},
					}
					vm.Spec.Template.Spec.Affinity = affinity.DeepCopy()

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())

					addVirtualMachine(vm)

					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(controller.vmiIndexer.Add(vmi)).To(Succeed())

					sanityExecute(vm)

					By("Expecting to see patch for the VMI with new affinity")
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					Expect(vmi.Spec.Affinity).To(Not(BeNil()))
					Expect(*vmi.Spec.Affinity).To(Equal(affinity))
				})

			})

			Context("Volumes", func() {
				const (
					diskName  = "disk0"
					oldDVName = "oldDV"
					newDVName = "newDV"
					ns        = metav1.NamespaceDefault
				)

				It("should set the restart condition with the Migration updateVolumeStrategy if volumes cannot be migrated", func() {
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								VMRolloutStrategy: &liveUpdate,
							},
						},
					})
					vm, vmi := watchtesting.DefaultVirtualMachine(true)
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
						Name: "vol1"})
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
						Name: "vol3",
						PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
							ClaimName: "updated-vol3"},
					})
					vm.Spec.UpdateVolumesStrategy = new(v1.UpdateVolumesStrategyMigration)
					vmi.Spec.Domain.Devices.Filesystems = append(vmi.Spec.Domain.Devices.Filesystems,
						v1.Filesystem{
							Name:     "vol3",
							Virtiofs: &v1.FilesystemVirtiofs{},
						})
					vmi.Spec.Volumes = append(vmi.Spec.Volumes,
						v1.Volume{Name: "vol2"},
						v1.Volume{
							Name: "vol3",
							PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
								ClaimName: "vol3"},
						},
					)
					controller.handleVolumeUpdateRequest(vm, vmi)
					cond := virtcontroller.NewVirtualMachineConditionManager().GetCondition(vm, v1.VirtualMachineRestartRequired)
					Expect(cond).ToNot(BeNil())
					Expect(cond.Status).To(Equal(k8sv1.ConditionTrue))
					Expect(cond.Message).To(ContainSubstring("invalid volumes to update with migration:"))
				})

				migVols := func(src, dst string) []v1.StorageMigratedVolumeInfo {
					return []v1.StorageMigratedVolumeInfo{{
						VolumeName:         diskName,
						SourcePVCInfo:      &v1.PersistentVolumeClaimInfo{ClaimName: src},
						DestinationPVCInfo: &v1.PersistentVolumeClaimInfo{ClaimName: dst},
					}}
				}
				migState := func(src, dst string) *v1.VolumeMigrationState {
					return &v1.VolumeMigrationState{MigratedVolumes: migVols(src, dst)}
				}
				volUpdateState := func(src, dst string) *v1.VolumeUpdateState {
					return &v1.VolumeUpdateState{VolumeMigrationState: migState(src, dst)}
				}

				DescribeTable("should handle migratedVolumes propagation from VMI to VM", func(
					volClaim string,
					vmiMigratedVols []v1.StorageMigratedVolumeInfo,
					vmVolumeUpdateState *v1.VolumeUpdateState,
					expectedVolumeMigrationState *v1.VolumeMigrationState,
				) {
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								VMRolloutStrategy: &liveUpdate,
							},
						},
					})

					vmi := libvmi.New(libvmi.WithNamespace(ns), libvmi.WithDataVolume(diskName, volClaim))
					vm := libvmi.NewVirtualMachine(
						libvmi.New(libvmi.WithNamespace(ns), libvmi.WithDataVolume(diskName, volClaim)),
						libvmi.WithUpdateVolumeStrategy(v1.UpdateVolumesStrategyMigration),
					)

					vmi.Status.MigratedVolumes = vmiMigratedVols
					vm.Status.VolumeUpdateState = vmVolumeUpdateState

					controller.handleVolumeUpdateRequest(vm, vmi)

					if expectedVolumeMigrationState == nil {
						if vm.Status.VolumeUpdateState == nil {
							return
						}
						Expect(vm.Status.VolumeUpdateState.VolumeMigrationState).To(BeNil())
					} else {
						Expect(vm.Status.VolumeUpdateState).ToNot(BeNil())
						Expect(vm.Status.VolumeUpdateState.VolumeMigrationState).To(Equal(expectedVolumeMigrationState))
					}
				},
					Entry("should propagate when VM status update previously failed",
						"dv1", migVols("dv0", "dv1"), nil, migState("dv0", "dv1"),
					),
					Entry("should not update when VM already has matching migratedVolumes",
						"dv1", migVols("dv0", "dv1"), volUpdateState("dv0", "dv1"), migState("dv0", "dv1"),
					),
					Entry("should not update when VMI has no migratedVolumes",
						"dv1", nil, nil, nil,
					),
					Entry("should not propagate stale migratedVolumes from cancelled migration",
						"dv0", migVols("dv0", "dv1"), nil, nil,
					),
					Entry("should overwrite with new migratedVolumes during chained migration",
						"dv2", migVols("dv1", "dv2"), volUpdateState("dv0", "dv1"), migState("dv1", "dv2"),
					),
				)

				DescribeTable("should return an error", func(setup func() (*v1.VirtualMachineInstance, *v1.VirtualMachine)) {
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								VMRolloutStrategy: &liveUpdate,
							},
						},
					})
					virtFakeClient.PrependReactor("patch", "virtualmachineinstance",
						func(action testing.Action) (handled bool, ret runtime.Object, err error) {
							a := action.(testing.PatchActionImpl)
							patch, err := jsonpatch.DecodePatch(a.Patch)
							Expect(err).ToNot(HaveOccurred())

							vmi := &v1.VirtualMachineInstance{}
							obj, err := json.Marshal(vmi)
							Expect(err).ToNot(HaveOccurred())

							obj, err = patch.Apply(obj)
							Expect(err).ToNot(HaveOccurred())

							vmi = &v1.VirtualMachineInstance{}
							Expect(json.Unmarshal(obj, vmi)).To(Succeed())
							Expect(virtcontroller.NewVirtualMachineInstanceConditionManager().GetCondition(vmi,
								v1.VirtualMachineInstanceVolumesChange)).Should(
								gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
									"Type":    Equal(v1.VirtualMachineInstanceVolumesChange),
									"Status":  Equal(k8sv1.ConditionFalse),
									"Message": ContainSubstring("One of the destination volumes doesn't exist"),
								}))
							return true, vmi, nil
						})

					vmi, vm := setup()
					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm,
						metav1.CreateOptions{})
					Expect(err).To(Succeed())
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vmi.Namespace).Create(context.TODO(),
						vmi, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					Expect(controller.handleVolumeUpdateRequest(vm, vmi)).Should(Succeed())
					Expect(virtcontroller.NewVirtualMachineConditionManager().GetCondition(vm,
						v1.VirtualMachineRestartRequired)).Should(BeNil())
				},
					Entry("when the destination DV doesn't exist", func() (*v1.VirtualMachineInstance, *v1.VirtualMachine) {
						vmi := libvmi.New(libvmi.WithNamespace(ns), libvmi.WithDataVolume(diskName, oldDVName))
						vm := libvmi.NewVirtualMachine(libvmi.New(libvmi.WithNamespace(ns),
							libvmi.WithDataVolume(diskName, newDVName)),
							libvmi.WithUpdateVolumeStrategy(v1.UpdateVolumesStrategyMigration))
						return vmi, vm
					}),
					Entry("when the destination DV exists but not the PVC", func() (*v1.VirtualMachineInstance, *v1.VirtualMachine) {
						dv := libdv.NewDataVolume(libdv.WithName(newDVName), libdv.WithNamespace(ns))
						Expect(dataVolumeInformer.GetStore().Add(dv)).To(Succeed())
						vmi := libvmi.New(libvmi.WithNamespace(ns), libvmi.WithDataVolume(diskName, oldDVName))
						vm := libvmi.NewVirtualMachine(libvmi.New(libvmi.WithNamespace(ns),
							libvmi.WithDataVolume(diskName, newDVName)),
							libvmi.WithUpdateVolumeStrategy(v1.UpdateVolumesStrategyMigration))
						return vmi, vm
					}),
					Entry("when the destination PVC doesn't exist", func() (*v1.VirtualMachineInstance, *v1.VirtualMachine) {
						vmi := libvmi.New(libvmi.WithNamespace(ns), libvmi.WithPersistentVolumeClaim(diskName, "oldPVC"))
						vm := libvmi.NewVirtualMachine(libvmi.New(libvmi.WithNamespace(ns),
							libvmi.WithPersistentVolumeClaim(diskName, "newPVC")),
							libvmi.WithUpdateVolumeStrategy(v1.UpdateVolumesStrategyMigration))
						return vmi, vm
					}),
				)
			})

			Context("Instance Types and Preferences", func() {
				const resourceUID types.UID = "9160e5de-2540-476a-86d9-af0081aee68a"
				const resourceGeneration int64 = 1

				var (
					originalVM *v1.VirtualMachine
					updatedVM  *v1.VirtualMachine
					vmi        *v1.VirtualMachineInstance

					controllerrevisionInformerStore cache.Store

					originalInstancetype *instancetypev1beta1.VirtualMachineInstancetype
				)

				BeforeEach(func() {
					originalVM, vmi = watchtesting.DefaultVirtualMachine(true)
					originalVM.Spec.Template.Spec.Domain = v1.DomainSpec{}

					controllerrevisionInformer, _ := testutils.NewFakeInformerFor(&appsv1.ControllerRevision{})
					controllerrevisionInformerStore = controllerrevisionInformer.GetStore()

					originalInstancetype = &instancetypev1beta1.VirtualMachineInstancetype{
						APIVersion: instancetypev1beta1.SchemeGroupVersion.String(),
						Kind:       "VirtualMachineInstancetype",
						Name:       "instancetype",
						Namespace:  originalVM.Namespace,
						UID:        resourceUID,
						Generation: resourceGeneration,
						Spec: instancetypev1beta1.VirtualMachineInstancetypeSpec{
							CPU: instancetypev1beta1.CPUInstancetype{
								Guest: uint32(2),
							},
							Memory: instancetypev1beta1.MemoryInstancetype{
								Guest: resource.MustParse("128M"),
							},
						},
					}

					revision, err := revision.CreateControllerRevision(originalVM, originalInstancetype)
					Expect(err).ToNot(HaveOccurred())

					err = controllerrevisionInformerStore.Add(revision)
					Expect(err).NotTo(HaveOccurred())

					originalVM.Spec.Instancetype = &v1.InstancetypeMatcher{
						Name:         originalInstancetype.Name,
						Kind:         instancetypeapi.SingularResourceName,
						RevisionName: revision.Name,
					}

					controller.instancetypeController = instancetypecontroller.New(
						nil,
						nil,
						nil,
						nil,
						controllerrevisionInformerStore,
						virtClient,
						config,
						controller.recorder,
					)

					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								VMRolloutStrategy: &liveUpdate,
							},
						},
					})
				})

				It("should not add RestartRequired condition to VM if live-updatable", func() {
					updatedInstancetype := originalInstancetype.DeepCopy()
					updatedInstancetype.Generation = originalInstancetype.Generation + 1
					updatedInstancetype.Spec.CPU.Guest = uint32(2)
					updatedInstancetype.Spec.Memory.Guest = resource.MustParse("256M")

					updatedRevision, err := revision.CreateControllerRevision(originalVM, originalInstancetype)
					Expect(err).ToNot(HaveOccurred())

					Expect(controllerrevisionInformerStore.Add(updatedRevision)).To(Succeed())

					updatedVM = originalVM.DeepCopy()
					updatedVM.Spec.Instancetype = &v1.InstancetypeMatcher{
						Name:         updatedInstancetype.Name,
						Kind:         instancetypeapi.SingularResourceName,
						RevisionName: updatedRevision.Name,
					}
					Expect(controller.syncRestartRequired(&originalVM.Spec, updatedVM, vmi)).To(BeFalse())
					Expect(updatedVM).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))
				})
				It("should add RestartRequired condition to VM if not live-updatable", func() {
					updatedInstancetype := originalInstancetype.DeepCopy()
					updatedInstancetype.Generation = originalInstancetype.Generation + 1
					updatedInstancetype.Spec.CPU.Guest = uint32(2)
					updatedInstancetype.Spec.Memory.Guest = resource.MustParse("256M")

					// Enabling DedicatedCPUPlacement is not a supported live updatable attribute and should require a reboot
					updatedInstancetype.Spec.CPU.DedicatedCPUPlacement = new(true)

					updatedRevision, err := revision.CreateControllerRevision(originalVM, updatedInstancetype)
					Expect(err).ToNot(HaveOccurred())

					Expect(controllerrevisionInformerStore.Add(updatedRevision)).To(Succeed())

					updatedVM = originalVM.DeepCopy()
					updatedVM.Spec.Instancetype = &v1.InstancetypeMatcher{
						Name:         updatedInstancetype.Name,
						Kind:         instancetypeapi.SingularResourceName,
						RevisionName: updatedRevision.Name,
					}

					Expect(controller.syncRestartRequired(&originalVM.Spec, updatedVM, vmi)).To(BeTrue())
					Expect(updatedVM).To(matcher.HaveConditionTrue(v1.VirtualMachineRestartRequired))
				})
			})
		})

		Context("The RestartRequired condition", func() {
			var vm *v1.VirtualMachine
			var vmi *v1.VirtualMachineInstance
			var kv *v1.KubeVirt

			restartRequiredMatcher := func(status k8sv1.ConditionStatus) gomegatypes.GomegaMatcher {
				return ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Type":   Equal(v1.VirtualMachineRestartRequired),
					"Status": Equal(status),
				}))
			}

			BeforeEach(func() {
				vm, vmi = watchtesting.DefaultVirtualMachine(true)
				vm.ObjectMeta.UID = types.UID(uuid.NewString())
				vmi.ObjectMeta.UID = vm.ObjectMeta.UID
				vm.Generation = 1
				vm.Spec.Template.Spec.Domain.CPU = &v1.CPU{
					Cores: 2,
				}
				guest := resource.MustParse("128Mi")
				vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{
					Guest: &guest,
				}
				kv = &v1.KubeVirt{
					Spec: v1.KubeVirtSpec{
						Configuration: v1.KubeVirtConfiguration{
							LiveUpdateConfiguration: &v1.LiveUpdateConfiguration{},
							VMRolloutStrategy:       &liveUpdate,
						},
					},
				}
			})

			It("should not call update if the condition is set", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(true)
				vm.ObjectMeta.UID = types.UID(uuid.NewString())
				vmi.ObjectMeta.UID = vm.ObjectMeta.UID
				vm.Generation = 1
				vm.Spec.Template.Spec.Domain.CPU = &v1.CPU{
					Cores: 2,
				}
				guest := resource.MustParse("128Mi")
				vm.Spec.Template.Spec.Domain.Memory = &v1.Memory{
					Guest: &guest,
				}
				kv := &v1.KubeVirt{
					Spec: v1.KubeVirtSpec{
						Configuration: v1.KubeVirtConfiguration{
							LiveUpdateConfiguration: &v1.LiveUpdateConfiguration{},
							VMRolloutStrategy:       &liveUpdate,
						},
					},
				}
				testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)

				var maxSockets uint32 = 8

				By("Setting a cluster-wide CPU maxSockets value")
				kv.Spec.Configuration.LiveUpdateConfiguration.MaxCpuSockets = new(maxSockets)
				testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)

				By("Creating a VM with CPU sockets set to the cluster maxiumum")
				vm.Spec.Template.Spec.Domain.CPU.Sockets = maxSockets
				controller.crIndexer.Add(createVMRevision(vm))

				By("Creating a VMI with cluster max")
				vmi = SetupVMIFromVM(vm)
				controller.vmiIndexer.Add(vmi)

				By("Bumping the VM sockets above the cluster maximum")
				vm.Spec.Template.Spec.Domain.CPU.Sockets = 10
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				virtFakeClient.PrependReactor("update", "virtualmachines", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
					if action.GetSubresource() != "" {
						return false, nil, nil
					}

					Fail("Update should not be called")
					return true, &v1.VirtualMachine{}, fmt.Errorf("conflict")
				})

				By("Executing the controller expecting the RestartRequired condition to appear")
				sanityExecute(vm)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.Conditions).To(restartRequiredMatcher(k8sv1.ConditionTrue))

			})

			It("should appear when changing a non-live-updatable field", func() {
				testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)

				By("Creating a VMI with hostname 'a'")
				vm.Spec.Template.Spec.Hostname = "a"
				vmi = SetupVMIFromVM(vm)
				controller.vmiIndexer.Add(vmi)

				By("Creating a Controller Revision with the hostname 'a'")
				controller.crIndexer.Add(createVMRevision(vm))

				By("Changing the hostname to 'b'")
				vm.Spec.Template.Spec.Hostname = "b"
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				By("Executing the controller expecting the RestartRequired condition to appear")
				sanityExecute(vm)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.Conditions).To(restartRequiredMatcher(k8sv1.ConditionTrue), "restart required")
			})

			It("should appear when VM doesn't specify maxSockets and sockets go above cluster-wide maxSockets", func() {
				var maxSockets uint32 = 8

				By("Creating a VM with CPU sockets set to the cluster maxiumum")
				vm.Spec.Template.Spec.Domain.CPU.Sockets = maxSockets
				vm.Spec.Template.Spec.Domain.CPU.MaxSockets = maxSockets
				controller.crIndexer.Add(createVMRevision(vm))

				By("Creating a VMI with cluster max")
				vmi = SetupVMIFromVM(vm)
				controller.vmiIndexer.Add(vmi)

				By("Bumping the VM sockets above the cluster maximum")
				vm.Spec.Template.Spec.Domain.CPU.Sockets = 10
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				By("Executing the controller expecting the RestartRequired condition to appear")
				sanityExecute(vm)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.Conditions).To(restartRequiredMatcher(k8sv1.ConditionTrue), "restart required")
			})

			It("should appear when VM doesn't specify maxGuest and guest memory goes above cluster-wide maxGuest", func() {
				var maxGuest = resource.MustParse("256Mi")

				By("Creating a VM with guest memory set to the cluster maximum")
				vm.Spec.Template.Spec.Domain.Memory.Guest = &maxGuest
				vm.Spec.Template.Spec.Domain.Memory.MaxGuest = &maxGuest
				controller.crIndexer.Add(createVMRevision(vm))

				By("Creating a VMI")
				vmi = SetupVMIFromVM(vm)
				watchtesting.MarkAsReady(vmi)
				vmi.Status.Memory = &v1.MemoryStatus{
					GuestAtBoot:  &maxGuest,
					GuestCurrent: &maxGuest,
				}
				controller.vmiIndexer.Add(vmi)

				By("Bumping the VM guest memory above the cluster maximum")
				bigGuest := resource.MustParse("257Mi")
				vm.Spec.Template.Spec.Domain.Memory.Guest = &bigGuest

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				By("Executing the controller expecting the RestartRequired condition to appear")
				sanityExecute(vm)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.Conditions).To(restartRequiredMatcher(k8sv1.ConditionTrue), "restart required")
			})

			It("should appear when VM sockets count is reduced", func() {
				By("Creating a VM with two sockets")
				vm.Spec.Template.Spec.Domain.CPU.Sockets = 2

				vmi = SetupVMIFromVM(vm)
				controller.vmiIndexer.Add(vmi)

				By("Creating a Controller Revision with two sockets")
				controller.crIndexer.Add(createVMRevision(vm))

				By("Reducing the sockets count to one")
				vm.Spec.Template.Spec.Domain.CPU.Sockets = vm.Spec.Template.Spec.Domain.CPU.Sockets - 1
				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				addVirtualMachine(vm)

				By("Executing the controller expecting the RestartRequired condition to appear")
				sanityExecute(vm)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(vm.Status.Conditions).To(restartRequiredMatcher(k8sv1.ConditionTrue), "restart required")
			})

			DescribeTable("when changing a live-updatable field", func(strat *v1.VMRolloutStrategy, matcher gomegatypes.GomegaMatcher) {
				// Add necessary stuff to reflect running VM
				// TODO: This should be done in more places
				vm.Status.Created = true
				vm.Status.Ready = true
				vm.Status.PrintableStatus = "Running"
				virtcontroller.NewVirtualMachineConditionManager().UpdateCondition(vm, &v1.VirtualMachineCondition{
					Type:   v1.VirtualMachineReady,
					Status: k8sv1.ConditionTrue,
				})
				kv.Spec.Configuration.VMRolloutStrategy = strat
				testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)

				By("Creating a VM with CPU sockets set to 2")
				vm.Spec.Template.Spec.Domain.CPU.Sockets = 2
				vm.Spec.Template.Spec.Domain.CPU.MaxSockets = 8
				controller.crIndexer.Add(createVMRevision(vm))

				By("Creating a VMI")
				vmi = SetupVMIFromVM(vm)
				watchtesting.MarkAsReady(vmi)
				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				controller.vmiIndexer.Add(vmi)

				By("Bumping the VM sockets to 4")
				vm.Spec.Template.Spec.Domain.CPU.Sockets = 4

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				By("Executing the controller expecting the RestartRequired condition to appear as needed")
				sanityExecute(vm)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())
				Expect(vm.Status.Conditions).To(matcher, "restart Required")

				if strat == &liveUpdate {
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					Expect(vmi.Spec.Domain.CPU.Sockets).To(Equal(uint32(4)))
				}
			},
				Entry("should not appear if the VM rollout strategy is not set",
					nil, Not(restartRequiredMatcher(k8sv1.ConditionTrue))),
				Entry("should appear if the VM rollout strategy is set to Stage",
					&stage, restartRequiredMatcher(k8sv1.ConditionTrue)),
				Entry("should not appear if VM rollout strategy is set to LiveUpdate",
					&liveUpdate, Not(restartRequiredMatcher(k8sv1.ConditionTrue))),
			)

			Context("for hotplugged volumes", func() {
				BeforeEach(func() {
					kv.Spec.Configuration.VMRolloutStrategy = new(stage)
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)

				})

				addVolume := func() {
					hpSource := v1.HotplugVolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name:         "hotplug-dv",
							Hotpluggable: true,
						},
					}
					disk := v1.Disk{
						Name: "hotplug",
						Disk: &v1.DiskTarget{Bus: v1.DiskBusSCSI}}
					vm.Status.VolumeRequests = append(vm.Status.VolumeRequests, v1.VirtualMachineVolumeRequest{
						AddVolumeOptions: &v1.AddVolumeOptions{
							Name:         "hotplug",
							VolumeSource: &hpSource,
							Disk:         &disk,
						},
					})
					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

				}

				It("shouldn't appear with the stage rollout strategy and when a volume is added with a hotplug volume request", func() {
					By("Creating a VM")
					vmi = SetupVMIFromVM(vm)
					controller.vmiIndexer.Add(vmi)

					By("Creating a Controller Revision")
					controller.crIndexer.Add(createVMRevision(vm))

					By("Adding an hotplugged volume to the VM")
					addVolume()

					By("Executing the controller expecting the RestartRequired not to appear")
					sanityExecute(vm)
					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())
					Expect(vm).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))
				})

				DescribeTable("should NOT appear for hotpluggable DataVolume regardless of rollout strategy", func(strategy *v1.VMRolloutStrategy) {
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								VMRolloutStrategy: strategy,
							},
						},
					})

					By("Creating a VM with VMI")
					vmi = SetupVMIFromVM(vm)
					controller.vmiIndexer.Add(vmi)
					controller.crIndexer.Add(createVMRevision(vm))

					By("Adding hotpluggable DataVolume to VM spec")
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
						Name: "hotplug-vol",
						DataVolume: &v1.DataVolumeSource{
							Name:         "hotplug-dv",
							Hotpluggable: true,
						},
					})
					vm.Spec.Template.Spec.Domain.Devices.Disks = append(vm.Spec.Template.Spec.Domain.Devices.Disks, v1.Disk{
						Name: "hotplug-vol",
						Disk: &v1.DiskTarget{Bus: v1.DiskBusSCSI},
					})

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					sanityExecute(vm)
					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())

					Expect(vm).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))
				},
					Entry("with no rollout strategy", nil),
					Entry("with Stage rollout strategy", new(v1.VMRolloutStrategyStage)),
					Entry("with LiveUpdate rollout strategy", new(v1.VMRolloutStrategyLiveUpdate)),
				)

				DescribeTable("should NOT appear for hotpluggable PVC regardless of rollout strategy", func(strategy *v1.VMRolloutStrategy) {
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								VMRolloutStrategy: strategy,
							},
						},
					})

					By("Creating a VM with VMI")
					vmi = SetupVMIFromVM(vm)
					controller.vmiIndexer.Add(vmi)
					controller.crIndexer.Add(createVMRevision(vm))

					By("Adding hotpluggable PVC volume to VM spec")
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
						Name: "hotplug-pvc",
						PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
							ClaimName:    "hotplug-claim",
							Hotpluggable: true,
						},
					})
					vm.Spec.Template.Spec.Domain.Devices.Disks = append(vm.Spec.Template.Spec.Domain.Devices.Disks, v1.Disk{
						Name: "hotplug-pvc",
						Disk: &v1.DiskTarget{Bus: v1.DiskBusSCSI},
					})

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					sanityExecute(vm)
					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())

					Expect(vm).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))
				},
					Entry("with no rollout strategy", nil),
					Entry("with Stage rollout strategy", new(v1.VMRolloutStrategyStage)),
					Entry("with LiveUpdate rollout strategy", new(v1.VMRolloutStrategyLiveUpdate)),
				)

				DescribeTable("should appear for non-hotpluggable volumes regardless of rollout strategy", func(strategy *v1.VMRolloutStrategy) {
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								VMRolloutStrategy: strategy,
							},
						},
					})

					By("Creating a VM with VMI")
					vmi = SetupVMIFromVM(vm)
					controller.vmiIndexer.Add(vmi)
					controller.crIndexer.Add(createVMRevision(vm))

					By("Adding non-hotpluggable volume to VM spec")
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
						Name: "regular-vol",
						DataVolume: &v1.DataVolumeSource{
							Name:         "regular-dv",
							Hotpluggable: false,
						},
					})
					vm.Spec.Template.Spec.Domain.Devices.Disks = append(vm.Spec.Template.Spec.Domain.Devices.Disks, v1.Disk{
						Name: "regular-vol",
						Disk: &v1.DiskTarget{Bus: v1.DiskBusVirtio},
					})

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					sanityExecute(vm)
					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())

					Expect(vm).To(matcher.HaveConditionTrue(v1.VirtualMachineRestartRequired))
				},
					Entry("with no rollout strategy", nil),
					Entry("with Stage rollout strategy", new(v1.VMRolloutStrategyStage)),
					Entry("with LiveUpdate rollout strategy", new(v1.VMRolloutStrategyLiveUpdate)),
				)

				DescribeTable("should appear when mixing hotpluggable and non-hotpluggable volumes", func(strategy *v1.VMRolloutStrategy) {
					testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
						Spec: v1.KubeVirtSpec{
							Configuration: v1.KubeVirtConfiguration{
								VMRolloutStrategy: strategy,
							},
						},
					})

					By("Creating a VM with VMI")
					vmi = SetupVMIFromVM(vm)
					controller.vmiIndexer.Add(vmi)
					controller.crIndexer.Add(createVMRevision(vm))

					By("Adding both hotpluggable and non-hotpluggable volumes")
					vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes,
						v1.Volume{
							Name: "hotplug-vol",
							DataVolume: &v1.DataVolumeSource{
								Name:         "hotplug-dv",
								Hotpluggable: true,
							},
						},
						v1.Volume{
							Name: "regular-vol",
							DataVolume: &v1.DataVolumeSource{
								Name:         "regular-dv",
								Hotpluggable: false,
							},
						},
					)
					vm.Spec.Template.Spec.Domain.Devices.Disks = append(vm.Spec.Template.Spec.Domain.Devices.Disks,
						v1.Disk{
							Name: "hotplug-vol",
							Disk: &v1.DiskTarget{Bus: v1.DiskBusSCSI},
						},
						v1.Disk{
							Name: "regular-vol",
							Disk: &v1.DiskTarget{Bus: v1.DiskBusVirtio},
						},
					)

					vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
					Expect(err).To(Succeed())
					addVirtualMachine(vm)

					sanityExecute(vm)
					vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
					Expect(err).To(Succeed())

					Expect(vm).To(matcher.HaveConditionTrue(v1.VirtualMachineRestartRequired))
				},
					Entry("with no rollout strategy", nil),
					Entry("with Stage rollout strategy", new(v1.VMRolloutStrategyStage)),
					Entry("with LiveUpdate rollout strategy", new(v1.VMRolloutStrategyLiveUpdate)),
				)
			})

			It("should clear existing RestartRequired condition when VM and VMI specs match", func() {
				By("Creating a VM with an existing RestartRequired condition")
				vm.Status.Conditions = append(vm.Status.Conditions, v1.VirtualMachineCondition{
					Type:   v1.VirtualMachineRestartRequired,
					Status: k8sv1.ConditionTrue,
				})
				controller.crIndexer.Add(createVMRevision(vm))

				By("Creating a VMI with matching spec")
				vmi = SetupVMIFromVM(vm)
				controller.vmiIndexer.Add(vmi)

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).To(Succeed())
				addVirtualMachine(vm)

				By("Executing the controller")
				sanityExecute(vm)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(Succeed())

				By("Verifying the RestartRequired condition was removed")
				Expect(vm).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineRestartRequired))
			})
		})

		clearExpectations := func(vm *v1.VirtualMachine) {
			//Clear all expectations
			key, err := virtcontroller.KeyFunc(vm)
			Expect(err).To(Not(HaveOccurred()))
			controller.expectations.SetExpectations(key, 0, 0)
		}

		Context("RunStrategy", func() {

			It("when starting a VM with RerunOnFailure the VM should get started", func() {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = new(v1.RunStrategyRerunOnFailure)

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)

				sanityExecute(vm)

				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi).ToNot(BeNil())
			})

			It("when starting a VM with Manual and DVs are not ready the start request should not get trimmed", func() {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = new(v1.RunStrategyManual)
				vm.Spec.Template.Spec.Volumes = append(vm.Spec.Template.Spec.Volumes, v1.Volume{
					Name: "test1",
					DataVolume: &v1.DataVolumeSource{
						Name: "dv1",
					},
				})
				vm.Spec.DataVolumeTemplates = append(vm.Spec.DataVolumeTemplates, v1.DataVolumeTemplateSpec{
					Name: "dv1",
				})

				shouldFailDataVolumeCreationNoResourceFound()

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)

				sanityExecute(vm)

				// update VM from the store
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())

				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))

				By("Add Start Request")
				startRequest := v1.VirtualMachineStateChangeRequest{Action: v1.StartRequest}
				vm.Status.StateChangeRequests = append(vm.Status.StateChangeRequests, startRequest)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).UpdateStatus(context.TODO(), vm, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)

				sanityExecute(vm)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vm).ToNot(BeNil())

				Expect(vm.Status.StateChangeRequests).ToNot(BeEmpty())
				Expect(vm.Status.StateChangeRequests).To(ContainElement(startRequest))
			})

			DescribeTable("The VM should get started when switching to RerunOnFailure from", func(runStrategy v1.VirtualMachineRunStrategy) {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = new(runStrategy)

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)

				sanityExecute(vm)

				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))

				By("Change RunStrategy")
				vm.Spec.RunStrategy = new(v1.RunStrategyRerunOnFailure)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Update(context.TODO(), vm, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)

				sanityExecute(vm)

				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi).ToNot(BeNil())
			},
				Entry("Halted", v1.RunStrategyHalted),
				Entry("Manual", v1.RunStrategyManual),
			)

			DescribeTable("shouldStartRerunOnFailure should", func(stateChangeRequests []v1.VirtualMachineStateChangeRequest, statusRunStrategy v1.VirtualMachineRunStrategy, expected bool) {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = new(v1.RunStrategyRerunOnFailure)
				vm.Status.StateChangeRequests = stateChangeRequests
				vm.Status.RunStrategy = statusRunStrategy

				result := virtcontroller.ShouldStartRerunOnFailure(vm, v1.RunStrategyRerunOnFailure)
				Expect(result).To(Equal(expected))
			},
				Entry("return true when VM was never started (empty status RunStrategy)",
					[]v1.VirtualMachineStateChangeRequest{},
					v1.VirtualMachineRunStrategy(""),
					true,
				),
				Entry("return false when VM was stopped and status matches spec",
					[]v1.VirtualMachineStateChangeRequest{},
					v1.RunStrategyRerunOnFailure,
					false,
				),
				Entry("return true when a StartRequest is present after VMI failure",
					[]v1.VirtualMachineStateChangeRequest{{Action: v1.StartRequest}},
					v1.RunStrategyRerunOnFailure,
					true,
				),
				Entry("return true when RunStrategy was changed from Always",
					[]v1.VirtualMachineStateChangeRequest{},
					v1.RunStrategyAlways,
					true,
				),
				Entry("return true when RunStrategy was changed from Halted",
					[]v1.VirtualMachineStateChangeRequest{},
					v1.RunStrategyHalted,
					true,
				),
				Entry("return true when StartRequest is present and RunStrategy was also changed",
					[]v1.VirtualMachineStateChangeRequest{{Action: v1.StartRequest}},
					v1.RunStrategyAlways,
					true,
				),
			)

			It("should not start a RerunOnFailure VM that was manually stopped", func() {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = new(v1.RunStrategyRerunOnFailure)
				vm.Status.RunStrategy = v1.RunStrategyRerunOnFailure

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(vm)

				sanityExecute(vm)

				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))
			})

			It("The VM should get restarted when doing RerunOnFailure -> Halted -> RerunOnFailure", func() {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = new(v1.RunStrategyRerunOnFailure)

				vm, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				addVirtualMachine(vm)
				sanityExecute(vm)
				clearExpectations(vm)

				controller.crIndexer.Add(createVMRevision(vm))

				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi).ToNot(BeNil())

				// let the controller pick up the creation
				controller.vmiIndexer.Add(vmi)
				key, err := virtcontroller.KeyFunc(vm)
				Expect(err).To(Not(HaveOccurred()))
				controller.Queue.Add(key)
				sanityExecute(vm)
				clearExpectations(vm)

				By("Change RunStrategy to Halted")
				vm.Spec.RunStrategy = new(v1.RunStrategyHalted)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Update(context.TODO(), vm, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())

				addVirtualMachine(vm)
				sanityExecute(vm)
				clearExpectations(vm)

				cr := createVMRevision(vm)
				controller.crIndexer.Delete(cr)
				err = k8sClient.AppsV1().ControllerRevisions(vm.Namespace).Delete(context.TODO(), cr.Name, metav1.DeleteOptions{})
				Expect(err).ToNot(HaveOccurred())

				// let the controller pick up the deletion
				controller.Queue.Add(key)
				controller.vmiIndexer.Delete(vmi)
				sanityExecute(vm)
				clearExpectations(vm)

				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))

				By("Change RunStrategy back to RerunOnFailure")
				vm.Spec.RunStrategy = new(v1.RunStrategyRerunOnFailure)

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Update(context.TODO(), vm, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())

				addVirtualMachine(vm)
				sanityExecute(vm)
				clearExpectations(vm)

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi).ToNot(BeNil())
			})

			It("when issuing a restart a VM with Always should get restarted", func() {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				vm.Spec.Running = nil
				vm.Spec.RunStrategy = new(v1.RunStrategyAlways)

				key, err := virtcontroller.KeyFunc(vm)
				Expect(err).To(Not(HaveOccurred()))

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				addVirtualMachine(vm)
				sanityExecute(vm)
				clearExpectations(vm)

				controller.crIndexer.Add(createVMRevision(vm))

				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())

				// let the controller pick up the creation
				controller.vmiIndexer.Add(vmi)

				controller.Queue.Add(key)
				sanityExecute(vm)
				clearExpectations(vm)

				// update VM from the store
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())

				By("Add a stop and start Request")
				vm.Status.StateChangeRequests = append(vm.Status.StateChangeRequests, v1.VirtualMachineStateChangeRequest{Action: v1.StopRequest, UID: &vmi.UID})
				vm.Status.StateChangeRequests = append(vm.Status.StateChangeRequests, v1.VirtualMachineStateChangeRequest{Action: v1.StartRequest})

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).UpdateStatus(context.TODO(), vm, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())

				By("VM should get stopped")
				addVirtualMachine(vm)
				sanityExecute(vm)
				clearExpectations(vm)

				_, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))

				By("VM should get now restarted")
				// pick up deletion
				controller.vmiIndexer.Delete(vmi)
				controller.Queue.Add(key)
				sanityExecute(vm)
				clearExpectations(vm)

				// check for VMI existence
				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmi).ToNot(BeNil())

				// update VM from Store
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())

				Expect(vm.Status.StateChangeRequests).ToNot(ContainElement(v1.VirtualMachineStateChangeRequest{Action: v1.StopRequest, UID: &vmi.UID}))
				Expect(vm.Status.StateChangeRequests).ToNot(BeEmpty())

				// let the controller pick up the creation
				controller.vmiIndexer.Add(vmi)
				controller.Queue.Add(key)
				addVirtualMachine(vm)
				sanityExecute(vm)

				// update VM from Store
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vm.Status.StateChangeRequests).To(BeEmpty())

				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(vmi).ToNot(BeNil())
				Expect(err).ToNot(HaveOccurred())
			})
		})

		Context("startVMI", func() {
			DescribeTable("should ignore an overlay annotation without controller-managed overlay state", func(reference string) {
				vm, vmi := watchtesting.DefaultVirtualMachine(false)
				vmi.Status.Phase = v1.Failed
				vmi.Annotations = map[string]string{storagetypes.OverlaySnapshotReferenceAnnotation: reference}
				pending, err := snapshotoverlay.SyncUncommittedOverlays(vm, vmi)
				Expect(err).ToNot(HaveOccurred())
				Expect(pending).To(BeFalse())
				Expect(vm).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineManualRecoveryRequired))
				Expect(virtFakeClient.Actions()).To(BeEmpty())
			},
				Entry("malformed reference", "invalid"),
				Entry("unverified reference", `{"contentUID":"content-uid","scratchPVCUID":"scratch-uid"}`),
			)
			It("should wait for the removal of a scratch volume the launcher was never asked to use", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(false)
				vmi.Status.Phase = v1.Failed
				vmi.Spec.UtilityVolumes = []v1.UtilityVolume{{Name: "scratch", Type: new(v1.SnapshotOverlay)}}
				pending, err := snapshotoverlay.SyncUncommittedOverlays(vm, vmi)
				Expect(err).ToNot(HaveOccurred())
				Expect(pending).To(BeTrue())
				Expect(vm).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineManualRecoveryRequired))
			})
			It("should not block the VM again from a final VMI it already recorded", func() {
				vm, vmi := watchtesting.DefaultVirtualMachine(false)
				vmi.Status.Phase, vmi.Finalizers = v1.Failed, nil
				vmi.Annotations = map[string]string{storagetypes.OverlaySnapshotReferenceAnnotation: `{"contentUID":"content-uid","scratchPVCUID":"scratch-uid"}`}
				vmi.Spec.UtilityVolumes = []v1.UtilityVolume{{Name: "snap-scratch-content-uid", Type: new(v1.SnapshotOverlay)}}
				vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{{Type: v1.VirtualMachineInstanceOverlaySnapshotActive, Status: k8sv1.ConditionTrue, Reason: v1.VirtualMachineInstanceReasonOverlaysReady}}
				pending, err := snapshotoverlay.SyncUncommittedOverlays(vm, vmi)
				Expect(err).ToNot(HaveOccurred())
				Expect(pending).To(BeFalse())
				Expect(vm).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineManualRecoveryRequired))
			})
			DescribeTable("should preserve interrupted snapshot writes before allowing restart", func(phase v1.VirtualMachineInstancePhase, reason string, referenced bool) {
				vm, vmi := watchtesting.DefaultVirtualMachine(false)
				vmi.UID, vmi.Status.Phase = "old-vmi", phase
				vmi.Finalizers = []string{v1.VirtualMachineControllerFinalizer}
				vmi.Annotations = map[string]string{}
				if referenced {
					vmi.Annotations[storagetypes.OverlaySnapshotReferenceAnnotation] = `{"contentUID":"content-uid","scratchPVCUID":"scratch-uid"}`
					vmi.Spec.UtilityVolumes = []v1.UtilityVolume{{Name: "snap-scratch-content-uid", Type: new(v1.SnapshotOverlay)}}
				}
				setGenerationAnnotationOnVmi(vm.Generation, vmi)
				if reason != "" {
					vmi.Status.SnapshotOverlayPVCUID = "scratch-uid"
					vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{{Type: v1.VirtualMachineInstanceOverlaySnapshotActive, Status: k8sv1.ConditionFalse, Reason: reason}}
				}
				Expect(virtFakeClient.Tracker().Add(vm)).To(Succeed())
				Expect(virtFakeClient.Tracker().Add(vmi)).To(Succeed())
				blocked := vmi.IsFinal() && referenced && reason == ""
				virtFakeClient.PrependReactor("patch", "virtualmachineinstances", func(testing.Action) (bool, runtime.Object, error) {
					if blocked {
						persisted, err := virtFakeClient.Tracker().Get(v1.SchemeGroupVersion.WithResource("virtualmachines"), vm.Namespace, vm.Name)
						Expect(err).ToNot(HaveOccurred())
						Expect(persisted.(*v1.VirtualMachine)).To(matcher.HaveConditionTrue(v1.VirtualMachineManualRecoveryRequired))
					}
					return false, nil, nil
				})
				Expect(controller.updateStatus(vm.DeepCopy(), vm, vmi, nil, log.Log)).To(Succeed())
				updated, err := virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				condition := virtcontroller.NewVirtualMachineConditionManager().GetCondition(updated, v1.VirtualMachineManualRecoveryRequired)
				if blocked {
					Expect(condition).ToNot(BeNil())
					Expect(condition.Message).To(Equal("Uncommitted writes remain on scratch PVC `snap-scratch-content-uid`. Starting the VM recovers them. If the recovery is refused, commit the overlays manually, then annotate the VM with snapshot.kubevirt.io/overlays-committed=scratch-uid, or restore a completed snapshot and accept losing writes newer than that snapshot."))
					_, err = controller.startVMI(updated)
					Expect(err).ToNot(HaveOccurred())
					for _, action := range virtFakeClient.Actions() {
						Expect(action.Matches("create", "virtualmachineinstances")).To(BeFalse())
					}
				} else {
					Expect(condition).To(BeNil())
				}
				if vmi.IsFinal() && referenced && reason != "" {
					persisted, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					Expect(persisted.Finalizers).To(ContainElement(v1.VirtualMachineControllerFinalizer))
					delete(vmi.Annotations, storagetypes.OverlaySnapshotReferenceAnnotation)
					vmi.Spec.UtilityVolumes = nil
					Expect(controller.updateStatus(updated.DeepCopy(), updated, vmi, nil, log.Log)).To(Succeed())
					persisted, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.Background(), vm.Name, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					Expect(persisted.Finalizers).To(BeEmpty())
				}
				Expect(k8sClient.Actions()).To(BeEmpty())
			},
				Entry("failed launcher", v1.Failed, "", true),
				Entry("stopped launcher", v1.Succeeded, "", true),
				Entry("running launcher", v1.Running, "", true),
				Entry("cleaned transaction", v1.Failed, "", false),
				Entry("commit awaiting cleanup", v1.Succeeded, v1.VirtualMachineInstanceReasonOverlayCommitted, true),
				Entry("preparation failed safely", v1.Failed, v1.VirtualMachineInstanceReasonOverlaySnapshotFailed, true),
			)

			It("should not start the VMI if the VM has the ManualRecoveryRequiredCondition set", func() {
				vm := libvmi.NewVirtualMachine(libvmi.New(libvmi.WithNamespace(metav1.NamespaceDefault)), libvmistatus.WithVMStatus(libvmistatus.NewVMStatus(libvmistatus.WithVMCondition(v1.VirtualMachineCondition{
					Type:   v1.VirtualMachineManualRecoveryRequired,
					Status: k8sv1.ConditionTrue,
				}))))
				vmCopy, err := controller.startVMI(vm)
				Expect(err).NotTo(HaveOccurred())
				Expect(vm).To(Equal(vmCopy))
				vmiList, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).List(context.TODO(), metav1.ListOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmiList.Items).To(BeEmpty())
			})
		})

		Context("overlay recovery", func() {
			const (
				vmUID      = types.UID("vm-uid")
				contentUID = types.UID("content-uid")
				scratchUID = types.UID("scratch-uid")
				dataUID    = types.UID("data-uid")
			)
			scratchName := storagetypes.ScratchPVCName(contentUID)

			var (
				vm      *v1.VirtualMachine
				content *snapshotv1.VirtualMachineSnapshotContent
				scratch *k8sv1.PersistentVolumeClaim
			)

			newPVC := func(name string, uid types.UID) *k8sv1.PersistentVolumeClaim {
				return &k8sv1.PersistentVolumeClaim{Name: name, Namespace: metav1.NamespaceDefault, UID: uid}
			}

			addPVC := func(pvc *k8sv1.PersistentVolumeClaim) {
				Expect(controller.pvcStore.Add(pvc)).To(Succeed())
				_, err := k8sClient.CoreV1().PersistentVolumeClaims(pvc.Namespace).Create(context.TODO(), pvc, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
			}

			recoverOverlays := func() {
				virtcontroller.NewVirtualMachineConditionManager().UpdateCondition(vm, &v1.VirtualMachineCondition{
					Type: v1.VirtualMachineManualRecoveryRequired, Status: k8sv1.ConditionTrue, Reason: storagetypes.UncommittedOverlaysReason,
				})
			}

			createdVMIs := func() []v1.VirtualMachineInstance {
				vmis, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).List(context.TODO(), metav1.ListOptions{})
				Expect(err).ToNot(HaveOccurred())
				return vmis.Items
			}

			expectRecovering := func(vmi v1.VirtualMachineInstance) {
				Expect(vmi.Annotations).To(HaveKeyWithValue(storagetypes.PendingOverlayRecoveryAnnotation, scratchName))
				reference, err := storagetypes.GetOverlaySnapshotReference(&vmi)
				Expect(err).ToNot(HaveOccurred())
				Expect(reference).To(Equal(&storagetypes.SnapshotOverlayReference{ContentUID: contentUID, ScratchPVCUID: scratchUID}))
				Expect(vmi.Spec.UtilityVolumes).To(ConsistOf(v1.UtilityVolume{
					Name: scratchName, ClaimName: scratchName, Type: new(v1.SnapshotOverlay),
				}))
				stored, err := k8sClient.CoreV1().PersistentVolumeClaims(metav1.NamespaceDefault).Get(context.TODO(), scratchName, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(stored.Annotations).To(HaveKeyWithValue(storagetypes.OverlayOwnerVMIUIDAnnotation, string(vmi.UID)))
			}

			BeforeEach(func() {
				vm = libvmi.NewVirtualMachine(libvmi.New(
					libvmi.WithNamespace(metav1.NamespaceDefault),
					libvmi.WithPersistentVolumeClaim("data", "data-pvc"),
				))
				vm.UID = vmUID

				content = &snapshotv1.VirtualMachineSnapshotContent{
					Name: "content", Namespace: metav1.NamespaceDefault, UID: contentUID,
					Spec: snapshotv1.VirtualMachineSnapshotContentSpec{
						Source: snapshotv1.SourceSpec{VirtualMachine: &snapshotv1.VirtualMachine{
							Name: vm.Name, Namespace: vm.Namespace, UID: vmUID,
							Spec: *vm.Spec.DeepCopy(),
						}},
						VolumeBackups: []snapshotv1.VolumeBackup{{
							VolumeName:            "data",
							PersistentVolumeClaim: snapshotv1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-pvc", UID: dataUID}},
						}},
					},
				}
				_, err := virtFakeClient.SnapshotV1beta1().VirtualMachineSnapshotContents(metav1.NamespaceDefault).Create(context.TODO(), content, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				virtClient.EXPECT().VirtualMachineSnapshotContent(metav1.NamespaceDefault).
					Return(virtFakeClient.SnapshotV1beta1().VirtualMachineSnapshotContents(metav1.NamespaceDefault)).AnyTimes()

				scratch = newPVC(scratchName, scratchUID)
				scratch.Finalizers = []string{storagetypes.OverlayProtectionFinalizer}
				scratch.Annotations = map[string]string{storagetypes.OverlayOwnerVMIUIDAnnotation: "crashed-vmi-uid"}
				scratch.OwnerReferences = []metav1.OwnerReference{{Kind: "VirtualMachineSnapshotContent", Name: content.Name, UID: contentUID, Controller: new(true)}}
				addPVC(newPVC("data-pvc", dataUID))

				virtFakeClient.PrependReactor("create", "virtualmachineinstances", func(action testing.Action) (bool, runtime.Object, error) {
					action.(testing.CreateAction).GetObject().(*v1.VirtualMachineInstance).UID = "replacement-vmi-uid"
					return false, nil, nil
				})
			})

			It("should not take the recovery annotations from the VM template", func() {
				vm.Spec.Template.ObjectMeta.Annotations = map[string]string{
					storagetypes.PendingOverlayRecoveryAnnotation:   scratchName,
					storagetypes.OverlaySnapshotReferenceAnnotation: `{"contentUID":"content-uid","scratchPVCUID":"scratch-uid"}`,
				}

				_, err := controller.startVMI(vm)
				Expect(err).ToNot(HaveOccurred())

				vmis := createdVMIs()
				Expect(vmis).To(HaveLen(1))
				Expect(vmis[0].Annotations).ToNot(HaveKey(storagetypes.PendingOverlayRecoveryAnnotation))
				Expect(vmis[0].Annotations).ToNot(HaveKey(storagetypes.OverlaySnapshotReferenceAnnotation))
			})

			It("should start a VMI that recovers the overlays of the interrupted snapshot", func() {
				addPVC(scratch)
				recoverOverlays()

				_, err := controller.startVMI(vm)
				Expect(err).ToNot(HaveOccurred())

				vmis := createdVMIs()
				Expect(vmis).To(HaveLen(1))
				expectRecovering(vmis[0])
			})

			// The VM cache can lag behind the VMI going away
			It("should recover the overlays before the blocking condition is observed", func() {
				addPVC(scratch)

				_, err := controller.startVMI(vm)
				Expect(err).ToNot(HaveOccurred())

				vmis := createdVMIs()
				Expect(vmis).To(HaveLen(1))
				expectRecovering(vmis[0])
			})

			// The content copies the VM template, defaulting only completes the VMI
			It("should recover a VM whose disks are left to defaulting", func() {
				vm.Spec.Template.Spec.Domain.Devices.Disks = nil
				content.Spec.Source.VirtualMachine.Spec.Template.Spec.Domain.Devices.Disks = nil
				_, err := virtFakeClient.SnapshotV1beta1().VirtualMachineSnapshotContents(metav1.NamespaceDefault).Update(context.TODO(), content, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addPVC(scratch)
				recoverOverlays()

				_, err = controller.startVMI(vm)
				Expect(err).ToNot(HaveOccurred())

				vmis := createdVMIs()
				Expect(vmis).To(HaveLen(1))
				expectRecovering(vmis[0])
			})

			It("should start normally next to the scratch volume of another VM", func() {
				content.Spec.Source.VirtualMachine.UID = "another-vm-uid"
				_, err := virtFakeClient.SnapshotV1beta1().VirtualMachineSnapshotContents(metav1.NamespaceDefault).Update(context.TODO(), content, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addPVC(scratch)

				_, err = controller.startVMI(vm)
				Expect(err).ToNot(HaveOccurred())

				vmis := createdVMIs()
				Expect(vmis).To(HaveLen(1))
				Expect(vmis[0].Annotations).ToNot(HaveKey(storagetypes.PendingOverlayRecoveryAnnotation))
				Expect(vmis[0].Spec.UtilityVolumes).To(BeEmpty())
			})

			DescribeTable("should refuse to start rather than lose the overlays", func(change func()) {
				recoverOverlays()
				change()

				_, err := controller.startVMI(vm)
				Expect(err).ToNot(HaveOccurred())
				Expect(createdVMIs()).To(BeEmpty())
			},
				Entry("when the scratch volume is gone", func() {}),
				Entry("when a volume moved to another PVC", func() {
					addPVC(scratch)
					vm.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "other-pvc"
				}),
				Entry("when a backing PVC was recreated", func() {
					addPVC(scratch)
					Expect(controller.pvcStore.Update(newPVC("data-pvc", "recreated-uid"))).To(Succeed())
				}),
				Entry("when the scratch volume is being deleted", func() {
					scratch.DeletionTimestamp = new(metav1.Now())
					addPVC(scratch)
				}),
				Entry("when two scratch volumes hold overlays of the VM", func() {
					addPVC(scratch)
					other := scratch.DeepCopy()
					other.Name, other.UID = storagetypes.ScratchPVCName("other-content-uid"), "other-scratch-uid"
					other.OwnerReferences[0].Name, other.OwnerReferences[0].UID = "other-content", "other-content-uid"
					addPVC(other)
					otherContent := content.DeepCopy()
					otherContent.Name, otherContent.UID = "other-content", "other-content-uid"
					_, err := virtFakeClient.SnapshotV1beta1().VirtualMachineSnapshotContents(metav1.NamespaceDefault).Create(context.TODO(), otherContent, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
				}),
				Entry("when recovery is required for another reason", func() {
					addPVC(scratch)
					virtcontroller.NewVirtualMachineConditionManager().UpdateCondition(vm, &v1.VirtualMachineCondition{
						Type: v1.VirtualMachineManualRecoveryRequired, Status: k8sv1.ConditionTrue, Reason: "VolumeMigration",
					})
				}),
			)

			Context("on a VMI created for the recovery", func() {
				var vmi *v1.VirtualMachineInstance

				BeforeEach(func() {
					reference, err := json.Marshal(storagetypes.SnapshotOverlayReference{ContentUID: contentUID, ScratchPVCUID: scratchUID})
					Expect(err).ToNot(HaveOccurred())
					vmi = libvmi.New(libvmi.WithNamespace(metav1.NamespaceDefault), libvmi.WithName(vm.Name))
					vmi.UID = "replacement-vmi-uid"
					vmi.Annotations = map[string]string{
						storagetypes.PendingOverlayRecoveryAnnotation:   scratchName,
						storagetypes.OverlaySnapshotReferenceAnnotation: string(reference),
					}
					vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Create(context.TODO(), vmi, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
				})

				It("should finish a recovery interrupted after the VMI was created", func() {
					addPVC(scratch)

					Expect(snapshotoverlay.HandlePendingRecovery(virtClient, controller.pvcStore, vm, vmi)).To(Succeed())
					Expect(createdVMIs()).To(HaveLen(1))
					expectRecovering(createdVMIs()[0])
				})

				It("should refuse the scratch volume of another VM", func() {
					addPVC(scratch)
					other := vm.DeepCopy()
					other.UID = "other-vm-uid"

					Expect(snapshotoverlay.HandlePendingRecovery(virtClient, controller.pvcStore, other, vmi)).To(MatchError(ContainSubstring("does not hold overlays of VM")))
					Expect(createdVMIs()[0].Spec.UtilityVolumes).To(BeEmpty())
					stored, err := k8sClient.CoreV1().PersistentVolumeClaims(metav1.NamespaceDefault).Get(context.TODO(), scratchName, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					Expect(stored.Annotations).To(HaveKeyWithValue(storagetypes.OverlayOwnerVMIUIDAnnotation, "crashed-vmi-uid"))
				})

				It("should leave a released scratch volume to the snapshot controller", func() {
					scratch.Finalizers = nil
					addPVC(scratch)

					Expect(snapshotoverlay.HandlePendingRecovery(virtClient, controller.pvcStore, vm, vmi)).To(Succeed())
					Expect(createdVMIs()[0].Spec.UtilityVolumes).To(BeEmpty())
				})
			})

			It("should not let a recovery error hold up a stop", func() {
				stopped, running := watchtesting.DefaultVirtualMachine(true)
				stopped.Spec.Running = nil
				stopped.Spec.RunStrategy = new(v1.RunStrategyHalted)
				running.Status.Phase = v1.Running
				running.Annotations = map[string]string{
					storagetypes.PendingOverlayRecoveryAnnotation:   scratchName,
					storagetypes.OverlaySnapshotReferenceAnnotation: "{}",
				}

				stopped, err := virtFakeClient.KubevirtV1().VirtualMachines(stopped.Namespace).Create(context.TODO(), stopped, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				addVirtualMachine(stopped)
				running, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(running.Namespace).Create(context.TODO(), running, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(controller.vmiIndexer.Add(running)).To(Succeed())

				sanityExecute(stopped)

				testutils.ExpectEvent(recorder, common.SuccessfulDeleteVirtualMachineReason)
			})
		})

		Context("decentralized migration", func() {
			It("should stop the VM if the VMI is reporting that the migration is succeeded and the migration reports it is succeeded", func() {
				vm, _ := watchtesting.DefaultVirtualMachine(true)
				key, err := virtcontroller.KeyFunc(vm)
				Expect(err).ToNot(HaveOccurred())

				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Create(context.TODO(), vm, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				addVirtualMachine(vm)
				sanityExecute(vm)
				clearExpectations(vm)

				vmi, err := virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				By("marking the VMI as migration completed and decentralized")
				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
					MigrationUID: "123",
					Completed:    true,
					TargetState:  &v1.VirtualMachineInstanceMigrationTargetState{},
					SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
						MigrationUID: "123",
						SyncAddress:  new("127.0.0.1:5900"),
					},
				}
				vmi.Status.Phase = v1.Succeeded
				vmi, err = virtFakeClient.KubevirtV1().VirtualMachineInstances(vm.Namespace).Update(context.TODO(), vmi, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())

				// let the controller pick up the creation
				controller.vmiIndexer.Add(vmi)

				controller.Queue.Add(key)
				sanityExecute(vm)
				vm, err = virtFakeClient.KubevirtV1().VirtualMachines(vm.Namespace).Get(context.TODO(), vm.Name, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(vm.Spec.RunStrategy).To(Equal(new(v1.RunStrategyHalted)))
			})
		})
	})
	Context("syncConditions", func() {
		var vm *v1.VirtualMachine
		var vmi *v1.VirtualMachineInstance

		BeforeEach(func() {
			vm, vmi = watchtesting.DefaultVirtualMachineWithNames(false, "test", "test")
		})

		It("should retain the VM-owned snapshot recovery condition", func() {
			vm.Status.Conditions = []v1.VirtualMachineCondition{{Type: v1.VirtualMachineManualRecoveryRequired, Status: k8sv1.ConditionTrue, Reason: "UncommittedOverlays"}}
			syncConditions(vm, vmi, nil)
			Expect(vm).To(matcher.HaveConditionTrue(v1.VirtualMachineManualRecoveryRequired))
		})

		It("should set ready to false when VMI is nil", func() {
			syncConditions(vm, nil, nil)
			Expect(vm.Status.Conditions).To(HaveLen(1))
			Expect(vm.Status.Conditions[0].Type).To(Equal(v1.VirtualMachineReady))
			Expect(vm.Status.Conditions[0].Status).To(Equal(k8sv1.ConditionFalse))
		})

		It("should set ready to false when VMI doesn't have a ready condition", func() {
			syncConditions(vm, vmi, nil)
			Expect(vm.Status.Conditions).To(HaveLen(1))
			Expect(vm.Status.Conditions[0].Type).To(Equal(v1.VirtualMachineReady))
			Expect(vm.Status.Conditions[0].Status).To(Equal(k8sv1.ConditionFalse))
		})

		It("should set ready to false when VMI has a false ready condition", func() {
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{{
				Type:   v1.VirtualMachineInstanceReady,
				Status: k8sv1.ConditionFalse,
			}}
			syncConditions(vm, vmi, nil)
			Expect(vm.Status.Conditions).To(HaveLen(1))
			Expect(vm.Status.Conditions[0].Type).To(Equal(v1.VirtualMachineReady))
			Expect(vm.Status.Conditions[0].Status).To(Equal(k8sv1.ConditionFalse))
		})

		It("should sync appropriate conditions and ignore others", func() {
			fromCondList := []v1.VirtualMachineConditionType{
				v1.VirtualMachineReady, v1.VirtualMachineFailure,
				v1.VirtualMachinePaused, v1.VirtualMachineRestartRequired,
			}
			toCondList := []v1.VirtualMachineConditionType{
				v1.VirtualMachineReady, v1.VirtualMachinePaused,
			}
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{}
			for _, cond := range fromCondList {
				vmi.Status.Conditions = append(vmi.Status.Conditions, v1.VirtualMachineInstanceCondition{
					Type:   v1.VirtualMachineInstanceConditionType(cond),
					Status: k8sv1.ConditionTrue,
				})
			}
			syncConditions(vm, vmi, nil)
			Expect(vm.Status.Conditions).To(HaveLen(len(toCondList)))
			for _, cond := range vm.Status.Conditions {
				Expect(toCondList).To(ContainElements(cond.Type))
			}
		})
	})

	Context("Live updates", func() {
		createPVCVol := func(volName, claimName string, hotpluggable bool) v1.Volume {
			return v1.Volume{
				Name: volName,
				PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
					Hotpluggable: hotpluggable,
					ClaimName:    claimName,
				}}
		}
		createDisk := func(name string) v1.Disk {
			return v1.Disk{
				Name: name,
			}
		}
		createCDRom := func(name string) v1.Disk {
			return v1.Disk{
				Name:  name,
				CDRom: &v1.CDRomTarget{},
			}
		}
		DescribeTable("should be validated for volume updates", func(oldVols, newVols []v1.Volume, expectValid bool) {
			oldVm, _ := watchtesting.DefaultVirtualMachine(true)
			newVm := oldVm.DeepCopy()
			oldVm.Spec.Template.Spec.Volumes = oldVols
			newVm.Spec.Template.Spec.Volumes = newVols

			Expect(validLiveUpdateVolumes(&oldVm.Spec, newVm)).To(Equal(expectValid))
		},
			Entry("without changes", []v1.Volume{createPVCVol("vol1", "test1", false)}, []v1.Volume{createPVCVol("vol1", "test1", false)}, true),
			Entry("for container disks", []v1.Volume{{Name: "vol1", ContainerDisk: &v1.ContainerDiskSource{Image: "test1"}}},
				[]v1.Volume{{Name: "vol1", ContainerDisk: &v1.ContainerDiskSource{Image: "test2"}}}, false),
			Entry("for a replaced pvc", []v1.Volume{createPVCVol("vol1", "test1", false)}, []v1.Volume{createPVCVol("vol1", "test2", false)}, false),
			Entry("for an added pvc", []v1.Volume{}, []v1.Volume{createPVCVol("vol1", "test1", false)}, false),
			Entry("for a removed pvc", []v1.Volume{createPVCVol("vol1", "test1", false)}, []v1.Volume{}, false),
			Entry("for an updated hotpluggable pvc", []v1.Volume{createPVCVol("vol1", "test1", true)}, []v1.Volume{createPVCVol("vol1", "test2", true)}, true),
			Entry("for an added hotpluggable pvc", []v1.Volume{}, []v1.Volume{createPVCVol("vol1", "test1", true)}, true),
			Entry("for an added hotpluggable pvc as first volume", []v1.Volume{createPVCVol("vol2", "test2", false)}, []v1.Volume{createPVCVol("vol1", "test1", true),
				createPVCVol("vol2", "test2", false)}, true),
			Entry("for a replaced hotpluggable pvc", []v1.Volume{createPVCVol("vol1", "test1", true)}, []v1.Volume{createPVCVol("vol1", "test2", true)}, true),
			Entry("for a removed hotpluggable pvc", []v1.Volume{createPVCVol("vol1", "test1", true)}, []v1.Volume{}, true),
		)
		DescribeTable("should be validated for disk updates", func(oldVols, newVols []v1.Volume, oldDisks, newDisks []v1.Disk, expectValid bool) {
			oldVm, _ := watchtesting.DefaultVirtualMachine(true)
			newVm := oldVm.DeepCopy()
			oldVm.Spec.Template.Spec.Volumes = oldVols
			newVm.Spec.Template.Spec.Volumes = newVols
			oldVm.Spec.Template.Spec.Domain.Devices.Disks = oldDisks
			newVm.Spec.Template.Spec.Domain.Devices.Disks = newDisks
			Expect(validLiveUpdateDisks(&oldVm.Spec, newVm)).To(Equal(expectValid))
		},
			Entry("without changes", []v1.Volume{createPVCVol("vol1", "test1", false)}, []v1.Volume{createPVCVol("vol1", "test1", false)}, []v1.Disk{createDisk("vol1")}, []v1.Disk{createDisk("vol1")}, true),
			Entry("for container disks", []v1.Volume{{Name: "vol1", ContainerDisk: &v1.ContainerDiskSource{Image: "test1"}}},
				[]v1.Volume{{Name: "vol1", ContainerDisk: &v1.ContainerDiskSource{Image: "test2"}}},
				[]v1.Disk{createDisk("vol1")}, []v1.Disk{createDisk("vol2")}, false),
			Entry("for a replaced pvc", []v1.Volume{createPVCVol("vol1", "test1", false)}, []v1.Volume{createPVCVol("vol2", "test2", false)},
				[]v1.Disk{createDisk("vol1")}, []v1.Disk{createDisk("vol2")}, false),
			Entry("for an added pvc", []v1.Volume{}, []v1.Volume{createPVCVol("vol1", "test1", false)},
				[]v1.Disk{}, []v1.Disk{createDisk("vol1")}, false),
			Entry("for a removed pvc", []v1.Volume{createPVCVol("vol1", "test1", false)}, []v1.Volume{}, []v1.Disk{createDisk("vol1")}, []v1.Disk{}, false),
			Entry("for a replaced hotpluggable pvc", []v1.Volume{createPVCVol("vol1", "test1", true)}, []v1.Volume{createPVCVol("vol2", "test2", true)},
				[]v1.Disk{createDisk("vol1")}, []v1.Disk{createDisk("vol2")}, true),
			Entry("for an updated hotpluggable pvc", []v1.Volume{createPVCVol("vol1", "test1", true)}, []v1.Volume{createPVCVol("vol1", "test2", true)},
				[]v1.Disk{createDisk("vol1")}, []v1.Disk{createDisk("vol1")}, true),
			Entry("for an added hotpluggable pvc", []v1.Volume{}, []v1.Volume{createPVCVol("vol1", "test1", true)},
				[]v1.Disk{}, []v1.Disk{createDisk("vol1")}, true),
			Entry("for an added hotpluggable pvc as first volume", []v1.Volume{createPVCVol("vol2", "test2", false)}, []v1.Volume{createPVCVol("vol1", "test1", true),
				createPVCVol("vol2", "test2", false)}, []v1.Disk{createDisk("vol2")}, []v1.Disk{createDisk("vol1"), createDisk("vol2")}, true),
			Entry("for a removed hotpluggable pvc", []v1.Volume{createPVCVol("vol1", "test1", true)}, []v1.Volume{},
				[]v1.Disk{createDisk("vol1")}, []v1.Disk{}, true),
			Entry("cd-rom eject", []v1.Volume{createPVCVol("vol1", "test1", false), createPVCVol("vol2", "test2", true)}, []v1.Volume{createPVCVol("vol1", "test1", false)},
				[]v1.Disk{createDisk("vol1"), createCDRom("vol2")}, []v1.Disk{createDisk("vol1"), createCDRom("vol2")}, true),
			Entry("cd-rom inject", []v1.Volume{createPVCVol("vol1", "test1", false)}, []v1.Volume{createPVCVol("vol1", "test1", false), createPVCVol("vol2", "test2", true)},
				[]v1.Disk{createDisk("vol1"), createCDRom("vol2")}, []v1.Disk{createDisk("vol1"), createCDRom("vol2")}, true),
		)
	})

	Context("syncVolumeMigration", func() {
		const (
			volName = "disk0"
		)
		withMigVols := func(volName, src, dst string) []v1.StorageMigratedVolumeInfo {
			return []v1.StorageMigratedVolumeInfo{
				{
					VolumeName:         volName,
					SourcePVCInfo:      &v1.PersistentVolumeClaimInfo{ClaimName: src},
					DestinationPVCInfo: &v1.PersistentVolumeClaimInfo{ClaimName: dst},
				}}
		}
		withVMCondVolumeMigInProgress := func(inProgress k8sv1.ConditionStatus, reason string) v1.VirtualMachineCondition {
			return v1.VirtualMachineCondition{
				Type:   v1.VirtualMachineConditionType(v1.VirtualMachineInstanceVolumesChange),
				Status: inProgress,
				Reason: reason,
			}
		}
		withVMICondVolumeMigInProgress := func(inProgress k8sv1.ConditionStatus, reason string) v1.VirtualMachineInstanceCondition {
			return v1.VirtualMachineInstanceCondition{
				Type:   v1.VirtualMachineInstanceVolumesChange,
				Status: inProgress,
				Reason: reason,
			}
		}
		DescribeTable("and UpdateVolumesStrategy set to Migration", func(vm *v1.VirtualMachine, vmi *v1.VirtualMachineInstance, expectedVolumeMigrationState *v1.VolumeMigrationState, condMatcher gomegatypes.GomegaMatcher) {
			vm.Spec.UpdateVolumesStrategy = new(v1.UpdateVolumesStrategyMigration)
			syncVolumeMigration(vm, vmi)
			Expect(vm.Status.VolumeUpdateState.VolumeMigrationState).To(Equal(expectedVolumeMigrationState))
			Expect(vm).To(condMatcher)
		},
			Entry("without any volume migration in progress", libvmi.NewVirtualMachine(libvmi.New(), libvmistatus.WithVMStatus(libvmistatus.NewVMStatus(libvmistatus.WithVMVolumeUpdateState(&v1.VolumeUpdateState{})))), libvmi.New(), nil, matcher.HaveConditionMissingOrFalse(v1.VirtualMachineManualRecoveryRequired)),
			Entry("with volume migration in progress but no vmi", libvmi.NewVirtualMachine(libvmi.New(), libvmistatus.WithVMStatus(
				libvmistatus.NewVMStatus(libvmistatus.WithVMVolumeUpdateState(&v1.VolumeUpdateState{VolumeMigrationState: &v1.VolumeMigrationState{
					MigratedVolumes: withMigVols(volName, "dv0", "dv1")}},
				), libvmistatus.WithVMCondition(withVMCondVolumeMigInProgress(k8sv1.ConditionTrue, ""))),
			)),
				nil, nil, matcher.HaveConditionMissingOrFalse(v1.VirtualMachineManualRecoveryRequired)),
			Entry("with recovered volumes", libvmi.NewVirtualMachine(libvmi.New(libvmi.WithDataVolume(volName, "dv0")), libvmistatus.WithVMStatus(
				libvmistatus.NewVMStatus(libvmistatus.WithVMVolumeUpdateState(
					&v1.VolumeUpdateState{VolumeMigrationState: &v1.VolumeMigrationState{MigratedVolumes: withMigVols(volName, "dv0", "dv1")}},
				)))),
				libvmi.New(libvmi.WithDataVolume(volName, "dv0")), nil, matcher.HaveConditionMissingOrFalse(v1.VirtualMachineManualRecoveryRequired)),
			Entry("with volumes still to be recovered", libvmi.NewVirtualMachine(libvmi.New(libvmi.WithDataVolume(volName, "dv1")), libvmistatus.WithVMStatus(
				libvmistatus.NewVMStatus(
					libvmistatus.WithVMCondition(v1.VirtualMachineCondition{
						Type:   v1.VirtualMachineManualRecoveryRequired,
						Status: k8sv1.ConditionTrue,
					}),
					libvmistatus.WithVMVolumeUpdateState(
						&v1.VolumeUpdateState{VolumeMigrationState: &v1.VolumeMigrationState{
							MigratedVolumes: withMigVols(volName, "dv0", "dv1"),
						}},
					)))),
				libvmi.New(libvmi.WithDataVolume(volName, "dv0")), &v1.VolumeMigrationState{
					MigratedVolumes: withMigVols(volName, "dv0", "dv1"),
				}, matcher.HaveConditionTrue(v1.VirtualMachineManualRecoveryRequired),
			),
			Entry("with volume change", libvmi.NewVirtualMachine(libvmi.New(libvmi.WithDataVolume(volName, "dv1")),
				libvmistatus.WithVMStatus(
					libvmistatus.NewVMStatus(libvmistatus.WithVMVolumeUpdateState(&v1.VolumeUpdateState{VolumeMigrationState: &v1.VolumeMigrationState{
						MigratedVolumes: withMigVols(volName, "dv0", "dv1"),
					}}), libvmistatus.WithVMCondition(withVMCondVolumeMigInProgress(k8sv1.ConditionTrue, "")),
					))),
				libvmi.New(libvmi.WithDataVolume(volName, "dv0"),
					libvmistatus.WithStatus(
						libvmistatus.New(libvmistatus.WithCondition(
							withVMICondVolumeMigInProgress(k8sv1.ConditionTrue, "")))),
				),
				&v1.VolumeMigrationState{MigratedVolumes: withMigVols(volName, "dv0", "dv1")}, matcher.HaveConditionMissingOrFalse(v1.VirtualMachineManualRecoveryRequired),
			),
			Entry("with volume change cancellation", libvmi.NewVirtualMachine(libvmi.New(libvmi.WithDataVolume(volName, "dv1")),
				libvmistatus.WithVMStatus(
					libvmistatus.NewVMStatus(libvmistatus.WithVMVolumeUpdateState(&v1.VolumeUpdateState{VolumeMigrationState: &v1.VolumeMigrationState{
						MigratedVolumes: withMigVols(volName, "dv0", "dv1"),
					}}), libvmistatus.WithVMCondition(withVMCondVolumeMigInProgress(k8sv1.ConditionFalse, v1.VirtualMachineInstanceReasonVolumesChangeCancellation)),
					))),
				libvmi.New(libvmi.WithDataVolume(volName, "dv0"),
					libvmistatus.WithStatus(
						libvmistatus.New(libvmistatus.WithCondition(
							withVMICondVolumeMigInProgress(k8sv1.ConditionFalse, v1.VirtualMachineInstanceReasonVolumesChangeCancellation)))),
				),
				nil, matcher.HaveConditionMissingOrFalse(v1.VirtualMachineManualRecoveryRequired),
			),
			Entry("with a failed volume migration", libvmi.NewVirtualMachine(libvmi.New(libvmi.WithDataVolume(volName, "dv1")),
				libvmistatus.WithVMStatus(
					libvmistatus.NewVMStatus(libvmistatus.WithVMVolumeUpdateState(&v1.VolumeUpdateState{VolumeMigrationState: &v1.VolumeMigrationState{
						MigratedVolumes: withMigVols(volName, "dv0", "dv1"),
					}}), libvmistatus.WithVMCondition(withVMCondVolumeMigInProgress(k8sv1.ConditionFalse, "")),
					))),
				libvmi.New(libvmi.WithDataVolume(volName, "dv0"),
					libvmistatus.WithStatus(
						libvmistatus.New(libvmistatus.WithCondition(
							withVMICondVolumeMigInProgress(k8sv1.ConditionFalse, "")))),
				), &v1.VolumeMigrationState{
					MigratedVolumes: withMigVols(volName, "dv0", "dv1"),
				}, matcher.HaveConditionMissingOrFalse(v1.VirtualMachineManualRecoveryRequired),
			),
			Entry("with volume migration in progress and vmi disappeared", libvmi.NewVirtualMachine(libvmi.New(libvmi.WithDataVolume(volName, "dv1")),
				libvmistatus.WithVMStatus(
					libvmistatus.NewVMStatus(libvmistatus.WithVMVolumeUpdateState(&v1.VolumeUpdateState{VolumeMigrationState: &v1.VolumeMigrationState{
						MigratedVolumes: withMigVols(volName, "dv0", "dv1"),
					}}), libvmistatus.WithVMCondition(withVMCondVolumeMigInProgress(k8sv1.ConditionTrue, "")),
					))),
				nil, &v1.VolumeMigrationState{
					MigratedVolumes: withMigVols(volName, "dv0", "dv1"),
				}, matcher.HaveConditionTrue(v1.VirtualMachineManualRecoveryRequired),
			),
		)
	})

	Context("isWaitAsReceiverRunStrategy", func() {
		DescribeTable("should correctly identify WaitAsReceiver run strategy", func(vm *v1.VirtualMachine, expected bool) {
			result := isWaitAsReceiverRunStrategy(vm)
			Expect(result).To(Equal(expected))
		},
			Entry("when RunStrategy is nil", &v1.VirtualMachine{
				Spec: v1.VirtualMachineSpec{
					RunStrategy: nil,
				},
			}, false),
			Entry("when RunStrategy is Always", &v1.VirtualMachine{
				Spec: v1.VirtualMachineSpec{
					RunStrategy: new(v1.RunStrategyAlways),
				},
			}, false),
			Entry("when RunStrategy is RerunOnFailure", &v1.VirtualMachine{
				Spec: v1.VirtualMachineSpec{
					RunStrategy: new(v1.RunStrategyRerunOnFailure),
				},
			}, false),
			Entry("when RunStrategy is Manual", &v1.VirtualMachine{
				Spec: v1.VirtualMachineSpec{
					RunStrategy: new(v1.RunStrategyManual),
				},
			}, false),
			Entry("when RunStrategy is Halted", &v1.VirtualMachine{
				Spec: v1.VirtualMachineSpec{
					RunStrategy: new(v1.RunStrategyHalted),
				},
			}, false),
			Entry("when RunStrategy is WaitAsReceiver", &v1.VirtualMachine{
				Spec: v1.VirtualMachineSpec{
					RunStrategy: new(v1.RunStrategyWaitAsReceiver),
				},
			}, true),
		)
	})

	Context("handleWaitAsReceiverVolumeInfo", func() {
		var (
			ctrl           *gomock.Controller
			virtClient     *kubecli.MockKubevirtClient
			fakeClientset  *fake.Clientset
			pvcStore       cache.Store
			testController *Controller
		)
		const ns = k8sv1.NamespaceDefault

		BeforeEach(func() {
			ctrl = gomock.NewController(GinkgoT())
			virtClient = kubecli.NewMockKubevirtClient(ctrl)
			fakeClientset = fake.NewSimpleClientset()
			virtClient.EXPECT().VirtualMachineInstance(ns).Return(fakeClientset.KubevirtV1().VirtualMachineInstances(ns)).AnyTimes()
			pvcInformer, _ := testutils.NewFakeInformerFor(&k8sv1.PersistentVolumeClaim{})
			pvcStore = pvcInformer.GetStore()

			// Create a minimal controller for testing
			vmiInformer, _ := testutils.NewFakeInformerWithIndexersFor(&v1.VirtualMachineInstance{}, virtcontroller.GetVMIInformerIndexers())
			vmInformer, _ := testutils.NewFakeInformerWithIndexersFor(&v1.VirtualMachine{}, virtcontroller.GetVirtualMachineInformerIndexers())
			dataVolumeInformer, _ := testutils.NewFakeInformerFor(&cdiv1.DataVolume{})
			dataSourceInformer, _ := testutils.NewFakeInformerFor(&cdiv1.DataSource{})
			kvInformer, _ := testutils.NewFakeInformerFor(&v1.KubeVirt{})
			namespaceInformer, _ := testutils.NewFakeInformerFor(&k8sv1.Namespace{})
			crInformer, _ := testutils.NewFakeInformerWithIndexersFor(&appsv1.ControllerRevision{}, cache.Indexers{})

			config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			testController, _ = NewController(
				workqueue.NewTypedRateLimitingQueueWithConfig(
					workqueue.DefaultTypedControllerRateLimiter[string](),
					workqueue.TypedRateLimitingQueueConfig[string]{Name: "virt-controller-vm"},
				),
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
				nil,
				nil,
				nil,
			)
		})

		addPVCToStore := func(name, namespace string) {
			pvcStore.Add(&k8sv1.PersistentVolumeClaim{
				Name: name, Namespace: namespace,
				Spec: k8sv1.PersistentVolumeClaimSpec{
					VolumeMode:  new(k8sv1.PersistentVolumeFilesystem),
					AccessModes: []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteOnce},
					Resources: k8sv1.VolumeResourceRequirements{
						Requests: k8sv1.ResourceList{
							k8sv1.ResourceStorage: resource.MustParse("1Gi"),
						},
					},
				},
				Status: k8sv1.PersistentVolumeClaimStatus{
					Capacity: k8sv1.ResourceList{
						k8sv1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			})
		}

		It("should return nil when VMI is nil", func() {
			vm := libvmi.NewVirtualMachine(libvmi.New(libvmi.WithNamespace(ns)))
			err := testController.handleWaitAsReceiverVolumeInfo(vm, nil)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should return nil when VMI migration is completed", func() {
			vm := libvmi.NewVirtualMachine(libvmi.New(libvmi.WithNamespace(ns)))
			vmi := libvmi.New(libvmi.WithNamespace(ns))
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				Completed: true,
			}
			err := testController.handleWaitAsReceiverVolumeInfo(vm, vmi)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should not return an error when GenerateReceiverMigratedVolumes has no matching PVC", func() {
			vm := libvmi.NewVirtualMachine(libvmi.New(
				libvmi.WithNamespace(ns),
				libvmi.WithDataVolume("disk0", "pvc-dst"),
			))
			vmi := libvmi.New(libvmi.WithNamespace(ns))
			err := testController.handleWaitAsReceiverVolumeInfo(vm, vmi)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should return error when PatchVMIStatusWithMigratedVolumes fails", func() {
			addPVCToStore("pvc-dst", ns)

			vm := libvmi.NewVirtualMachine(libvmi.New(
				libvmi.WithNamespace(ns),
				libvmi.WithDataVolume("disk0", "pvc-dst"),
			))
			vmi := libvmi.New(libvmi.WithNamespace(ns))
			vmi, err := fakeClientset.KubevirtV1().VirtualMachineInstances(ns).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			// Make the patch fail by setting up a reactor that returns an error
			fakeClientset.PrependReactor("patch", "virtualmachineinstances", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
				return true, nil, fmt.Errorf("patch failed")
			})

			err = testController.handleWaitAsReceiverVolumeInfo(vm, vmi)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("patch failed"))
		})

		It("should successfully patch VMI with migrated volumes", func() {
			addPVCToStore("pvc-dst", ns)

			vm := libvmi.NewVirtualMachine(libvmi.New(
				libvmi.WithNamespace(ns),
				libvmi.WithDataVolume("disk0", "pvc-dst"),
			))
			vmi := libvmi.New(libvmi.WithNamespace(ns))
			vmi, err := fakeClientset.KubevirtV1().VirtualMachineInstances(ns).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			err = testController.handleWaitAsReceiverVolumeInfo(vm, vmi)
			Expect(err).ToNot(HaveOccurred())

			// Verify the VMI was patched with migrated volumes
			updatedVMI, err := fakeClientset.KubevirtV1().VirtualMachineInstances(ns).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedVMI.Status.MigratedVolumes).ToNot(BeEmpty())
			Expect(updatedVMI.Status.MigratedVolumes).To(HaveLen(1))
			Expect(updatedVMI.Status.MigratedVolumes[0].VolumeName).To(Equal("disk0"))
			Expect(updatedVMI.Status.MigratedVolumes[0].DestinationPVCInfo).ToNot(BeNil())
			Expect(updatedVMI.Status.MigratedVolumes[0].DestinationPVCInfo.ClaimName).To(Equal("pvc-dst"))
		})

		It("should not patch VMI when migrated volumes already exist", func() {
			addPVCToStore("pvc-dst", ns)

			vm := libvmi.NewVirtualMachine(libvmi.New(
				libvmi.WithNamespace(ns),
				libvmi.WithDataVolume("disk0", "pvc-dst"),
			))
			vmi := libvmi.New(libvmi.WithNamespace(ns))
			// Set migrated volumes already
			vmi.Status.MigratedVolumes = []v1.StorageMigratedVolumeInfo{
				{
					VolumeName: "disk0",
					DestinationPVCInfo: &v1.PersistentVolumeClaimInfo{
						ClaimName: "pvc-dst",
					},
				},
			}
			vmi, err := fakeClientset.KubevirtV1().VirtualMachineInstances(ns).Create(context.TODO(), vmi, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			// Track patch calls
			patchCallCount := 0
			fakeClientset.PrependReactor("patch", "virtualmachineinstances", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
				patchCallCount++
				return false, nil, nil
			})

			err = testController.handleWaitAsReceiverVolumeInfo(vm, vmi)
			Expect(err).ToNot(HaveOccurred())
			// PatchVMIStatusWithMigratedVolumes should not be called when volumes already exist
			Expect(patchCallCount).To(Equal(0))
		})
	})
})

func failVMSpecUpdate(virtFakeClient *fake.Clientset) {
	virtFakeClient.PrependReactor("update", "virtualmachines", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
		switch action := action.(type) {
		case testing.UpdateActionImpl:
			if action.GetSubresource() != "" {
				return false, nil, nil
			}
		default:
			return false, nil, nil
		}
		return true, nil, fmt.Errorf("conflict")
	})
}

type testSynchronizer struct {
	err error
}

func (t testSynchronizer) Sync(vm *v1.VirtualMachine, _ *v1.VirtualMachineInstance) (*v1.VirtualMachine, error) {
	return vm, t.err
}
