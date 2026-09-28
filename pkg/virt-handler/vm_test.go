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

package virthandler

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	io_prometheus_client "github.com/prometheus/client_model/go"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	"go.uber.org/mock/gomock"

	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	v1 "kubevirt.io/api/core/v1"
	pluginv1alpha1 "kubevirt.io/api/plugin/v1alpha1"
	clientgoapi "kubevirt.io/client-go/api"
	"kubevirt.io/client-go/kubecli"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"

	"kubevirt.io/kubevirt/pkg/certificates"
	"kubevirt.io/kubevirt/pkg/checkpoint"
	virtcontroller "kubevirt.io/kubevirt/pkg/controller"
	controllertesting "kubevirt.io/kubevirt/pkg/controller/testing"
	diskutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	cmdv1 "kubevirt.io/kubevirt/pkg/handler-launcher-com/cmd/v1"
	"kubevirt.io/kubevirt/pkg/hypervisor"
	"kubevirt.io/kubevirt/pkg/libvmi"
	libvmistatus "kubevirt.io/kubevirt/pkg/libvmi/status"
	vhmetrics "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler"
	neterrors "kubevirt.io/kubevirt/pkg/network/errors"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/safepath"
	"kubevirt.io/kubevirt/pkg/storage/virtiofs"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/util"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	virtcache "kubevirt.io/kubevirt/pkg/virt-handler/cache"
	"kubevirt.io/kubevirt/pkg/virt-handler/cgroup"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	container_disk "kubevirt.io/kubevirt/pkg/virt-handler/container-disk"
	containerdisk "kubevirt.io/kubevirt/pkg/virt-handler/container-disk"
	hotplugvolume "kubevirt.io/kubevirt/pkg/virt-handler/hotplug-disk"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
	launcherclients "kubevirt.io/kubevirt/pkg/virt-handler/launcher-clients"
	migrationproxy "kubevirt.io/kubevirt/pkg/virt-handler/migration-proxy"
	"kubevirt.io/kubevirt/pkg/virt-handler/plugins"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/tests/framework/matcher"
)

type noopNodeHookExecutor struct{}

func (n *noopNodeHookExecutor) CallNodeHooks(_ pluginv1alpha1.NodeHookPoint, _ *v1.VirtualMachineInstance, _ string) error {
	return nil
}

var _ plugins.NodeHookExecutor = &noopNodeHookExecutor{}

var _ = Describe("VirtualMachineInstance", func() {
	var client *cmdclient.MockLauncherClient
	var virtClient *kubecli.MockKubevirtClient
	var virtfakeClient *kubevirtfake.Clientset

	var controller *VirtualMachineController
	var arbiter *Arbiter
	var mockQueue *testutils.MockWorkQueue[string]
	var mockContainerDiskMounter *containerdisk.MockMounter
	var mockHotplugVolumeMounter *hotplugvolume.MockVolumeMounter
	var mockCgroupManager *cgroup.MockManager
	var ghostRecordStore *virtcache.GhostRecordStore

	var recorder *record.FakeRecorder

	var sockFile string
	var vmiShareDir string
	var vmiTestUUID types.UID
	var podTestUUID types.UID

	const migratableNetworkBindingPlugin = "mig_plug"
	const host = "master"
	const interfaceName = "interface_name"

	BeforeEach(func() {
		diskutils.MockDefaultOwnershipManager()
		vhmetrics.GetStaleVMIReconciliationsTotal().Reset()
		DeferCleanup(vhmetrics.GetStaleVMIReconciliationsTotal().Reset)

		podsDir, err := os.MkdirTemp("", "")
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(os.RemoveAll, podsDir)
		certDir := GinkgoT().TempDir()

		vmiShareDir = GinkgoT().TempDir()
		ghostCacheDir := GinkgoT().TempDir()

		ghostRecordStore = virtcache.InitializeGhostRecordCache(virtcache.NewIterableCheckpointManager(ghostCacheDir, GinkgoT().TempDir()))

		Expect(os.MkdirAll(filepath.Join(vmiShareDir, "var", "run", "kubevirt"), 0755)).To(Succeed())

		cmdclient.SetPodsBaseDir(podsDir)

		store, err := certificates.GenerateSelfSignedCert(certDir, "test", "test")

		tlsConfig := &tls.Config{
			InsecureSkipVerify: true,
			GetCertificate: func(info *tls.ClientHelloInfo) (certificate *tls.Certificate, e error) {
				return store.Current()
			},
		}
		Expect(err).ToNot(HaveOccurred())

		vmiInformer, _ := testutils.NewFakeInformerFor(&v1.VirtualMachineInstance{})
		domainInformer, _ := testutils.NewFakeInformerFor(&api.Domain{})
		recorder = record.NewFakeRecorder(100)
		recorder.IncludeObject = true

		k8sfakeClient := fake.NewSimpleClientset()
		virtfakeClient = kubevirtfake.NewSimpleClientset()
		ctrl := gomock.NewController(GinkgoT())
		virtClient = kubecli.NewMockKubevirtClient(ctrl)
		virtClient.EXPECT().GeneratedKubeVirtClient().Return(virtfakeClient).AnyTimes()
		kv := &v1.KubeVirtConfiguration{}
		kv.NetworkConfiguration = &v1.NetworkConfiguration{Binding: map[string]v1.InterfaceBindingPlugin{
			migratableNetworkBindingPlugin: {Migration: &v1.InterfaceBindingMigration{}},
		}}
		config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(kv)

		Expect(os.MkdirAll(filepath.Join(vmiShareDir, "dev"), 0755)).To(Succeed())
		f, err := os.OpenFile(filepath.Join(vmiShareDir, "dev", "kvm"), os.O_CREATE, 0755)
		Expect(err).ToNot(HaveOccurred())
		Expect(f.Close()).To(Succeed())

		mockIsolationResult := isolation.NewMockIsolationResult(ctrl)
		mockIsolationResult.EXPECT().Pid().Return(1).AnyTimes()
		rootDir, err := safepath.JoinAndResolveWithRelativeRoot(vmiShareDir)
		Expect(err).ToNot(HaveOccurred())
		mockIsolationResult.EXPECT().MountRoot().Return(rootDir, nil).AnyTimes()

		mockIsolationDetector := isolation.NewMockPodIsolationDetector(ctrl)
		mockIsolationDetector.EXPECT().Detect(gomock.Any()).Return(mockIsolationResult, nil).AnyTimes()

		mockContainerDiskMounter = containerdisk.NewMockMounter(ctrl)
		mockHotplugVolumeMounter = hotplugvolume.NewMockVolumeMounter(ctrl)
		mockCgroupManager = cgroup.NewMockManager(ctrl)

		migrationProxy := migrationproxy.NewMigrationProxyManager(tlsConfig, tlsConfig, config)
		fakeDownwardMetricsManager := newFakeManager()

		launcherClientManager := &launcherclients.MockLauncherClientManager{
			Initialized:      true,
			GhostRecordStore: ghostRecordStore,
		}
		fakeNodeInformer, _ := testutils.NewFakeInformerFor(&k8sv1.Node{})
		fakeNodeStore := fakeNodeInformer.GetStore()
		cbtHandler := NewCBTHandler()
		mockQueue = testutils.NewMockWorkQueue(testutils.NewFrozenClockRateLimitingQueue("virt-handler-vm"))
		controller, _ = NewVirtualMachineController(
			mockQueue,
			virtcontroller.NewUIDTrackingControllerExpectations(virtcontroller.NewControllerExpectations()),
			recorder,
			virtClient,
			k8sfakeClient,
			fakeNodeStore,
			host,
			util.KubeletRoot,
			launcherClientManager,
			vmiInformer,
			vmiInformer.GetStore(),
			domainInformer,
			10,
			config,
			mockIsolationDetector,
			migrationProxy,
			fakeDownwardMetricsManager,
			nil, // capabilities
			"",  // host cpu model
			&netConfStub{},
			&netStatStub{},
			cbtHandler,
			nil,
			&noopNodeHookExecutor{},
			container_disk.NewMounter(mockIsolationDetector, checkpoint.NewSimpleCheckpointManager(GinkgoT().TempDir(), GinkgoT().TempDir()), config),
			mockHotplugVolumeMounter,
		)
		controller.getCgroupManager = func(_ *v1.VirtualMachineInstance, _ string, _ hypervisor.HypervisorNodeInformation, _ bool) (cgroup.Manager, error) {
			return mockCgroupManager, nil
		}
		arbiter = newTestArbiter(controller.BaseController, map[role]vmiController{roleVM: controller})

		vmiTestUUID = uuid.NewUUID()
		podTestUUID = uuid.NewUUID()
		sockFile = cmdclient.SocketFilePathOnHost(string(podTestUUID))
		Expect(os.MkdirAll(filepath.Dir(sockFile), 0755)).To(Succeed())
		f, err = os.Create(sockFile)
		Expect(err).ToNot(HaveOccurred())
		Expect(f.Close()).To(Succeed())

		client = cmdclient.NewMockLauncherClient(ctrl)
		clientInfo := &virtcache.LauncherClientInfo{
			Client:             client,
			SocketFile:         sockFile,
			DomainPipeStopChan: make(chan struct{}),
			Ready:              true,
		}
		launcherClientManager.Client = client
		launcherClientManager.ClientInfo = clientInfo
	})

	AfterEach(func() {
		var events []string
		// Ensure that we add checks for expected events to every test
		for len(recorder.Events) > 0 {
			events = append(events, <-recorder.Events)
		}
		Expect(events).To(BeEmpty(), "unexpected events: %+v", events)
	})

	expectStaleReconciliationCounts := func(cleaned, failed float64) {
		for result, expected := range map[string]float64{
			vhmetrics.StaleVMIReconciliationCleaned: cleaned,
			vhmetrics.StaleVMIReconciliationError:   failed,
		} {
			dto := &io_prometheus_client.Metric{}
			counter, err := vhmetrics.GetStaleVMIReconciliationsTotal().GetMetricWithLabelValues(result)
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
			ExpectWithOffset(1, counter).ToNot(BeNil())
			ExpectWithOffset(1, counter.Write(dto)).To(Succeed())
			ExpectWithOffset(1, *dto.Counter.Value).To(Equal(expected),
				"unexpected stale reconciliation count for result %q", result)
		}
		registry := prometheus.NewRegistry()
		ExpectWithOffset(1, registry.Register(vhmetrics.GetStaleVMIReconciliationsTotal())).To(Succeed())
		families, err := registry.Gather()
		ExpectWithOffset(1, err).ToNot(HaveOccurred())
		ExpectWithOffset(1, families).To(HaveLen(1))
		ExpectWithOffset(1, families[0].Metric).To(HaveLen(2), "only terminal outcomes should have counter series")
	}

	addDomain := func(domain *api.Domain) {
		Expect(controller.domainStore.Add(domain)).To(Succeed())
		key, err := virtcontroller.KeyFunc(domain)
		Expect(err).ToNot(HaveOccurred())
		controller.queue.Add(key)
	}

	updateDomain := func(domain *api.Domain) {
		Expect(controller.domainStore.Update(domain)).To(Succeed())
		key, err := virtcontroller.KeyFunc(domain)
		Expect(err).ToNot(HaveOccurred())
		controller.queue.Add(key)
	}

	sanityExecute := func() {
		controllertesting.SanityExecute(arbiter, []cache.Store{
			controller.domainStore, controller.vmiStore,
		}, Default)
	}

	sanityExecuteNoDomain := func() {
		// Don't check if the domain store is the same as we know there are some
		// flows that will automatically delete an entry from the domain store.
		controllertesting.SanityExecute(arbiter, []cache.Store{
			controller.vmiStore,
		}, Default)
	}

	createVMI := func(vmi *v1.VirtualMachineInstance) {
		if vmi.Labels == nil {
			vmi.Labels = make(map[string]string)
			vmi.Labels[v1.NodeNameLabel] = host
		}
		Expect(controller.vmiStore.Add(vmi)).To(Succeed())
		_, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Create(context.TODO(), vmi, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		key, err := virtcontroller.KeyFunc(vmi)
		Expect(err).ToNot(HaveOccurred())
		controller.queue.Add(key)
	}

	addVMI := func(vmi *v1.VirtualMachineInstance, domain *api.Domain) {
		addDomain(domain)
		createVMI(vmi)
	}

	removeVMI := func(vmi *v1.VirtualMachineInstance) {
		err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Delete(context.TODO(), vmi.Name, metav1.DeleteOptions{})
		Expect(err).To(Not(HaveOccurred()))
	}

	expectEvent := func(substring string, shouldExist bool) {
		if shouldExist {
			Expect(recorder.Events).To(Receive(ContainSubstring(substring)), fmt.Sprintf("An expected event with %s substring was not received", substring))
		} else {
			Expect(recorder.Events).ToNot(Receive(ContainSubstring(substring)), fmt.Sprintf("An unexpected event with %s substring was received", substring))
		}
	}

	initGracePeriodHelper := func(gracePeriod int64, vmi *v1.VirtualMachineInstance, dom *api.Domain) {
		vmi.Spec.TerminationGracePeriodSeconds = &gracePeriod
		dom.Spec.Features = &api.Features{
			ACPI: &api.FeatureEnabled{},
		}
		dom.Spec.Metadata.KubeVirt.GracePeriod = &api.GracePeriodMetadata{}
		dom.Spec.Metadata.KubeVirt.GracePeriod.DeletionGracePeriodSeconds = gracePeriod
	}

	vmiWithResourceVersion := func(resourceVersion string) libvmi.Option {
		return func(vmi *v1.VirtualMachineInstance) {
			vmi.ObjectMeta.ResourceVersion = resourceVersion
		}
	}

	vmiWithUID := func(uid types.UID) libvmi.Option {
		return func(vmi *v1.VirtualMachineInstance) {
			vmi.UID = uid
		}
	}

	Context("VirtualMachineInstance controller gets informed about a Domain change through the Domain controller", func() {
		It("should delete non-running Domains if no cluster wide equivalent and no grace period info exists", func() {
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			addDomain(domain)

			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)
			client.EXPECT().DeleteDomain(libvmi.New(libvmi.WithName("testvmi"), libvmi.WithUID(vmiTestUUID), libvmi.WithNamespace(metav1.NamespaceDefault)))
			sanityExecuteNoDomain()
			testutils.ExpectEvent(recorder, VMISignalDeletion)
		})

		It("should delete running Domains if no cluster wide equivalent exists and no grace period info exists", func() {
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			addDomain(domain)

			client.EXPECT().KillVirtualMachine(libvmi.New(libvmi.WithName("testvmi"), libvmi.WithUID(vmiTestUUID), libvmi.WithNamespace(metav1.NamespaceDefault)))

			sanityExecute()
			testutils.ExpectEvent(recorder, VMIStopping)
		})

		It("should not attempt graceful shutdown of Domain if domain is already down.", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Running

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Crashed

			initGracePeriodHelper(1, vmi, domain)

			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)
			client.EXPECT().DeleteDomain(libvmi.New(libvmi.WithName("testvmi"), libvmi.WithUID(vmiTestUUID), libvmi.WithNamespace(metav1.NamespaceDefault)))
			addDomain(domain)

			sanityExecuteNoDomain()
			testutils.ExpectEvent(recorder, VMISignalDeletion)
		})

		DescribeTable("should not delete a Shutoff domain while the VMI is still Scheduled", func(reason api.StateChangeReason) {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled
			vmi.CreationTimestamp = metav1.Now()
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Shutoff
			domain.Status.Reason = reason

			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any())
			client.EXPECT().DeleteDomain(gomock.Any()).Times(0)
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)

			addVMI(vmi, domain)

			sanityExecute()

			Expect(mockQueue.GetAddAfterEnqueueCount()).To(BeNumerically(">", 0))
		},
			Entry("with empty reason", api.StateChangeReason("")),
			Entry("with Unknown reason", api.ReasonUnknown),
		)

		It("should delete a Shutoff domain once the Scheduled deferral window has expired", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled
			vmi.Status.PhaseTransitionTimestamps = []v1.VirtualMachineInstancePhaseTransitionTimestamp{
				{
					Phase:                    v1.Scheduled,
					PhaseTransitionTimestamp: metav1.NewTime(time.Now().Add(-10 * time.Minute)),
				},
			}
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Shutoff

			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)
			client.EXPECT().DeleteDomain(gomock.Any())
			addVMI(vmi, domain)

			sanityExecuteNoDomain()

			testutils.ExpectEvent(recorder, VMISignalDeletion)
		})

		It("should delete a Shutoff domain using CreationTimestamp fallback when PhaseTransitionTimestamps are missing", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled
			vmi.CreationTimestamp = metav1.NewTime(time.Now().Add(-10 * time.Minute))
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Shutoff

			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)
			client.EXPECT().DeleteDomain(gomock.Any())
			addVMI(vmi, domain)

			sanityExecuteNoDomain()

			testutils.ExpectEvent(recorder, VMISignalDeletion)
		})

		It("should delete a Shutoff domain with a definitive Failed reason even while the VMI is still Scheduled", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Shutoff
			domain.Status.Reason = api.ReasonFailed

			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)
			client.EXPECT().DeleteDomain(gomock.Any())
			addVMI(vmi, domain)

			sanityExecuteNoDomain()

			testutils.ExpectEvent(recorder, VMISignalDeletion)
		})

		It("should delete a Shutoff domain when the VMI was previously Running", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Running

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Shutoff

			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)
			client.EXPECT().DeleteDomain(gomock.Any())
			addVMI(vmi, domain)

			sanityExecuteNoDomain()
			testutils.ExpectEvent(recorder, VMISignalDeletion)
		})

		It("should attempt graceful shutdown of Domain if no cluster wide equivalent exists", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running

			initGracePeriodHelper(1, vmi, domain)

			client.EXPECT().ShutdownVirtualMachine(libvmi.New(libvmi.WithName("testvmi"), libvmi.WithUID(vmiTestUUID), libvmi.WithNamespace(metav1.NamespaceDefault)))
			addDomain(domain)

			sanityExecute()
			testutils.ExpectEvent(recorder, VMIGracefulShutdown)
		})

		It("should only emit one graceful shutdown event", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running

			initGracePeriodHelper(600, vmi, domain)

			client.EXPECT().ShutdownVirtualMachine(libvmi.New(libvmi.WithName("testvmi"), libvmi.WithUID(vmiTestUUID), libvmi.WithNamespace(metav1.NamespaceDefault))).Times(2)
			addDomain(domain)

			sanityExecute()
			testutils.ExpectEvent(recorder, VMIGracefulShutdown)

			// Set the DeletionTimestamp within the domain so this is treated as a graceful shutdown retry
			domain.Spec.Metadata.KubeVirt.GracePeriod.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			updateDomain(domain)

			// AfterEach will assert that no additional events are seen
			sanityExecute()
		})

		It("should attempt graceful shutdown and take the VMI grace period over the cached Domain grace", func() {
			vmi := libvmi.New(libvmi.WithName("testvmi"),
				libvmi.WithNamespace(k8sv1.NamespaceDefault),
				libvmi.WithTerminationGracePeriod(0))

			initialGrace := int64(30)
			domain := api.NewMinimalDomainWithNS(vmi.Namespace, vmi.Name)
			domain.Spec.Metadata.KubeVirt.GracePeriod = &api.GracePeriodMetadata{DeletionGracePeriodSeconds: initialGrace}

			hasExpired, timeLeft := controller.hasGracePeriodExpired(vmi.Spec.TerminationGracePeriodSeconds, domain)
			Expect(timeLeft).To(BeEquivalentTo(0))
			Expect(hasExpired).To(BeTrue())
		})

		It("should attempt graceful shutdown and and fall back to cached Domain grace period when VMI grace is unset", func() {
			vmi := libvmi.New(libvmi.WithName("testvmi"),
				libvmi.WithNamespace(k8sv1.NamespaceDefault))

			initialGrace := int64(30)
			now := metav1.Time{Time: time.Now()}
			domain := api.NewMinimalDomainWithNS(vmi.Namespace, vmi.Name)
			domain.Spec.Metadata.KubeVirt.GracePeriod = &api.GracePeriodMetadata{
				DeletionGracePeriodSeconds: initialGrace,
				DeletionTimestamp:          &now,
			}

			hasExpired, timeLeft := controller.hasGracePeriodExpired(vmi.Spec.TerminationGracePeriodSeconds, domain)
			Expect(timeLeft).To(BeEquivalentTo(initialGrace))
			Expect(hasExpired).To(BeFalse())
		})

		It("should do nothing if vmi and domain do not match", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = "other uuid"
			oldVMI := clientgoapi.NewMinimalVMI("testvmi")
			oldVMI.UID = vmiTestUUID
			domain := api.NewMinimalDomainWithUUID("testvmi", oldVMI.UID)
			domain.Status.Status = api.Running

			initGracePeriodHelper(1, vmi, domain)
			addVMI(vmi, domain)

			sanityExecute()
			Expect(mockQueue.Len()).To(Equal(0))
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))

		})

		It("should silently retry if the command socket is not yet ready", func() {
			vmi := NewScheduledVMI(vmiTestUUID, "notexisingpoduid", host)
			// the socket dir must exist, to not go immediately to failed
			sockFile = cmdclient.SocketFilePathOnHost("notexisingpoduid")
			Expect(os.MkdirAll(filepath.Dir(sockFile), 0755)).To(Succeed())

			createVMI(vmi)

			//Did not initialize yet
			controller.launcherClients = &launcherclients.MockLauncherClientManager{
				GhostRecordStore: ghostRecordStore,
				Initialized:      false,
			}
			sanityExecute()

			Expect(mockQueue.Len()).To(Equal(0))
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(BeNumerically(">", 1))
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Phase).To(Equal(v1.Scheduled))
		})

		It("should fail if the command socket is not ready after the suppress timeout of three minutes", func() {
			vmi := NewScheduledVMI(vmiTestUUID, "notexisingpoduid", host)
			// the socket dir must exist, to not go immediately to failed
			sockFile = cmdclient.SocketFilePathOnHost("notexisingpoduid")
			Expect(os.MkdirAll(filepath.Dir(sockFile), 0755)).To(Succeed())

			createVMI(vmi)

			//Did not initialize yet
			controller.launcherClients = &launcherclients.MockLauncherClientManager{
				GhostRecordStore: ghostRecordStore,
				Initialized:      true,
				UnResponsive:     true,
			}

			sanityExecute()

			testutils.ExpectEvent(recorder, VMICrashed)
			Expect(mockQueue.Len()).To(Equal(0))
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(0))
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Phase).To(Equal(v1.Failed))
		})

		Context("When a Running VMI has no domain", func() {
			It("should re-enqueue if the launcher client is not yet initialized", func() {
				vmi := NewRunningVMI(vmiTestUUID, podTestUUID, host)

				createVMI(vmi)

				controller.launcherClients = &launcherclients.MockLauncherClientManager{
					GhostRecordStore: ghostRecordStore,
					Initialized:      false,
				}

				sanityExecute()

				Expect(mockQueue.GetAddAfterEnqueueCount()).To(BeNumerically(">", 0))
				updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(updatedVMI.Status.Phase).To(Equal(v1.Running))
			})

			It("should move to Failed if the launcher client is unresponsive", func() {
				vmi := NewRunningVMI(vmiTestUUID, podTestUUID, host)

				createVMI(vmi)

				controller.launcherClients = &launcherclients.MockLauncherClientManager{
					GhostRecordStore: ghostRecordStore,
					Initialized:      true,
					UnResponsive:     true,
				}

				sanityExecute()

				testutils.ExpectEvent(recorder, VMICrashed)
				Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(0))
				updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(updatedVMI.Status.Phase).To(Equal(v1.Failed))
			})

			It("should stay Running if the launcher client is responsive", func() {
				vmi := NewRunningVMI(vmiTestUUID, podTestUUID, host)

				createVMI(vmi)

				controller.launcherClients = &launcherclients.MockLauncherClientManager{
					GhostRecordStore: ghostRecordStore,
					Initialized:      true,
					UnResponsive:     false,
				}

				sanityExecute()
				testutils.ExpectEvent(recorder, v1.SyncFailed.String())

				Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(0))
				updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(updatedVMI.Status.Phase).To(Equal(v1.Running))
			})

			It("should move to WaitingForSync if the VMI is a migration target and launcher is unresponsive", func() {
				vmi := NewRunningVMI(vmiTestUUID, podTestUUID, host)
				vmi.Annotations = map[string]string{
					v1.CreateMigrationTarget: "true",
				}

				controller.launcherClients = &launcherclients.MockLauncherClientManager{
					GhostRecordStore: ghostRecordStore,
					Initialized:      true,
					UnResponsive:     true,
				}

				phase, err := controller.calculateVmPhaseForStatusReason(nil, vmi)
				Expect(err).NotTo(HaveOccurred())
				Expect(phase).To(Equal(v1.WaitingForSync))
			})

			It("should propagate error from IsLauncherClientUnresponsive and keep the current phase", func() {
				vmi := NewRunningVMI(vmiTestUUID, podTestUUID, host)

				createVMI(vmi)

				controller.launcherClients = &launcherclients.MockLauncherClientManager{
					GhostRecordStore:  ghostRecordStore,
					UnResponsiveError: fmt.Errorf("test error"),
				}

				sanityExecute()

				updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(updatedVMI.Status.Phase).To(Equal(v1.Running))
			})
		})

		It("should cleanup if vmi is finalized and domain does not exist", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Succeeded

			createVMI(vmi)
			client.EXPECT().DeleteDomain(gomock.Any())
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)
			sanityExecute()
			testutils.ExpectEvent(recorder, VMISignalDeletion)
			Expect(mockQueue.Len()).To(Equal(0))
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))
		})

		It("should do final cleanup if vmi is being deleted and not finalized", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Scheduled
			now := metav1.Time{Time: time.Now()}
			vmi.DeletionTimestamp = &now
			vmi.Status.MigrationMethod = v1.LiveMigration
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{
				{
					Type:   v1.VirtualMachineInstanceIsMigratable,
					Status: k8sv1.ConditionTrue,
				},
				{
					Type:   v1.VirtualMachineInstanceIsStorageLiveMigratable,
					Status: k8sv1.ConditionTrue,
				},
			}

			createVMI(vmi)

			client.EXPECT().DeleteDomain(gomock.Any())
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()

			testutils.ExpectEvent(recorder, VMISignalDeletion)
			Expect(mockQueue.Len()).To(Equal(0))
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))
		})

		It("should attempt force terminate Domain if grace period expires", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			domain.Spec.Metadata.KubeVirt.SnapshotOverlay = &api.SnapshotOverlayMetadata{Phase: api.SnapshotOverlayCommitting}

			initGracePeriodHelper(1, vmi, domain)
			metav1.Now()
			now := metav1.Time{Time: time.Unix(time.Now().UTC().Unix()-3, 0)}
			domain.Spec.Metadata.KubeVirt.GracePeriod.DeletionTimestamp = &now

			client.EXPECT().KillVirtualMachine(libvmi.New(libvmi.WithName("testvmi"), libvmi.WithUID(vmiTestUUID), libvmi.WithNamespace(metav1.NamespaceDefault)))
			addDomain(domain)

			sanityExecute()
			testutils.ExpectEvent(recorder, VMIStopping)
		})

		It("should immediately kill domain with grace period of 0", func() {
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID

			initGracePeriodHelper(0, vmi, domain)

			client.EXPECT().KillVirtualMachine(libvmi.New(libvmi.WithName("testvmi"), libvmi.WithUID(vmiTestUUID), libvmi.WithNamespace(metav1.NamespaceDefault)))
			addDomain(domain)
			sanityExecute()
			testutils.ExpectEvent(recorder, VMIStopping)
		})

		Context("when VMI has DeletionTimestamp and domain has grace period", func() {
			var vmi *v1.VirtualMachineInstance
			var domain *api.Domain

			BeforeEach(func() {
				vmi = clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				now := metav1.Now()
				vmi.DeletionTimestamp = &now

				domain = api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running
			})

			It("should attempt graceful shutdown", func() {
				initGracePeriodHelper(5, vmi, domain)

				client.EXPECT().ShutdownVirtualMachine(gomock.Any())
				addVMI(vmi, domain)

				sanityExecute()
				testutils.ExpectEvent(recorder, VMIGracefulShutdown)
			})

			It("should force kill when grace period expired", func() {
				domain.Status.Status = api.Paused
				domain.Spec.Metadata.KubeVirt.SnapshotOverlay = &api.SnapshotOverlayMetadata{Phase: api.SnapshotOverlayCommitting}
				initGracePeriodHelper(1, vmi, domain)
				expired := metav1.Time{Time: time.Unix(time.Now().UTC().Unix()-3, 0)}
				domain.Spec.Metadata.KubeVirt.GracePeriod.DeletionTimestamp = &expired

				client.EXPECT().KillVirtualMachine(gomock.Any())
				addVMI(vmi, domain)

				sanityExecute()
				testutils.ExpectEvent(recorder, VMIStopping)
			})

			It("should skip shutdown signal when domain is already shutting down", func() {
				domain.Status.Status = api.Shutdown
				initGracePeriodHelper(5, vmi, domain)

				addVMI(vmi, domain)

				sanityExecute()
			})
		})

		It("should re-enqueue if the Key is unparseable", func() {
			Expect(mockQueue.Len()).Should(Equal(0))
			mockQueue.Add("a/b/c/d/e")
			sanityExecute()
			Expect(mockQueue.NumRequeues("a/b/c/d/e")).To(Equal(1))
		})

		It("should create the Domain if it sees the first time on a new VirtualMachineInstance", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{
				{
					Type:   v1.VirtualMachineInstanceIsMigratable,
					Status: k8sv1.ConditionTrue,
				},
			}
			vmi = addActivePods(vmi, podTestUUID, host)

			createVMI(vmi)
			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any()).Do(func(vmi *v1.VirtualMachineInstance, options *cmdv1.VirtualMachineOptions) {
				Expect(options.VirtualMachineSMBios.Family).To(Equal(virtconfig.SmbiosConfigDefaultFamily))
				Expect(options.VirtualMachineSMBios.Product).To(Equal(virtconfig.SmbiosConfigDefaultProduct))
				Expect(options.VirtualMachineSMBios.Manufacturer).To(Equal(virtconfig.SmbiosConfigDefaultManufacturer))
			})
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)
			sanityExecute()
			testutils.ExpectEvent(recorder, VMIDefined)
		})

		It("should update the qemu machine type on the VMI status", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi = addActivePods(vmi, podTestUUID, host)
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{
				{
					Type:   v1.VirtualMachineInstanceIsMigratable,
					Status: k8sv1.ConditionTrue,
				},
			}

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			domain.Spec.OS.Type.Machine = "q35-123"

			addVMI(vmi, domain)

			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any()).Do(func(vmi *v1.VirtualMachineInstance, options *cmdv1.VirtualMachineOptions) {
				Expect(options.VirtualMachineSMBios.Family).To(Equal(virtconfig.SmbiosConfigDefaultFamily))
				Expect(options.VirtualMachineSMBios.Product).To(Equal(virtconfig.SmbiosConfigDefaultProduct))
				Expect(options.VirtualMachineSMBios.Manufacturer).To(Equal(virtconfig.SmbiosConfigDefaultManufacturer))
			})

			mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil)
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()

			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Machine).To(Equal(&v1.Machine{Type: "q35-123"}))
		})

		It("should continue sync when hotplug mount returns ErrWaitingForHotplugMount", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running

			addVMI(vmi, domain)

			unmountCalled := false
			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any())
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(hotplugvolume.ErrWaitingForHotplugMount)
			mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Do(func(_ *v1.VirtualMachineInstance, _ cgroup.Manager) {
				unmountCalled = true
			}).Return(nil)

			sanityExecute()
			Expect(unmountCalled).To(BeTrue(), "Unmount should still be called when Mount returns ErrWaitingForHotplugMount")
		})

		It("should emit HotplugFailed event when hotplug mount returns os.ErrNotExist", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running

			addVMI(vmi, domain)

			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any())
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(os.ErrNotExist)
			mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()
			testutils.ExpectEvent(recorder, "HotplugFailed")
		})

		It("should update from Scheduled to Running, if it sees a running Domain", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running

			addVMI(vmi, domain)

			sanityExecute()

			testutils.ExpectEvent(recorder, VMIStarted)
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.PhaseTransitionTimestamps).ToNot(BeEmpty())
			Expect(updatedVMI.Status.Phase).To(Equal(v1.Running))
			Expect(updatedVMI.Status.Conditions).To(ConsistOf(
				v1.VirtualMachineInstanceCondition{
					Type:   v1.VirtualMachineInstanceIsMigratable,
					Status: k8sv1.ConditionTrue,
				},
				v1.VirtualMachineInstanceCondition{
					Type:   v1.VirtualMachineInstanceIsStorageLiveMigratable,
					Status: k8sv1.ConditionTrue,
				},
			))
			Expect(updatedVMI.Status.MigrationMethod).To(Equal(v1.LiveMigration))
			Expect(updatedVMI.Status.Interfaces).To(BeEmpty())
		})

		It("should add guest agent condition when sees the channel connected", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			domain.Spec.Devices.Channels = []api.Channel{
				{
					Type: "unix",
					Target: &api.ChannelTarget{
						Name:  "org.qemu.guest_agent.0",
						State: "connected",
					},
				},
			}

			addVMI(vmi, domain)

			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any()).Do(func(vmi *v1.VirtualMachineInstance, options *cmdv1.VirtualMachineOptions) {
				Expect(options.VirtualMachineSMBios.Family).To(Equal(virtconfig.SmbiosConfigDefaultFamily))
				Expect(options.VirtualMachineSMBios.Product).To(Equal(virtconfig.SmbiosConfigDefaultProduct))
				Expect(options.VirtualMachineSMBios.Manufacturer).To(Equal(virtconfig.SmbiosConfigDefaultManufacturer))
			})
			client.EXPECT().GetGuestInfo().Return(&v1.VirtualMachineInstanceGuestAgentInfo{}, nil)
			mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil)
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()

			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Conditions).To(ConsistOf(
				MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(v1.VirtualMachineInstanceIsMigratable),
					"Status": Equal(k8sv1.ConditionTrue)},
				),
				MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(v1.VirtualMachineInstanceAgentConnected),
					"Status": Equal(k8sv1.ConditionTrue)},
				),
				MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(v1.VirtualMachineInstanceUnsupportedAgent),
					"Status": Equal(k8sv1.ConditionTrue)},
				),
				MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(v1.VirtualMachineInstanceIsStorageLiveMigratable),
					"Status": Equal(k8sv1.ConditionTrue)},
				),
			))
		})

		It("should maintain unsupported user agent condition when it's already set", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi = addActivePods(vmi, podTestUUID, host)
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{
				{
					Type:   v1.VirtualMachineInstanceIsMigratable,
					Status: k8sv1.ConditionTrue,
				},
				{
					Type:          v1.VirtualMachineInstanceAgentConnected,
					LastProbeTime: metav1.Now(),
					Status:        k8sv1.ConditionTrue,
				},
				{
					Type:          v1.VirtualMachineInstanceUnsupportedAgent,
					LastProbeTime: metav1.Now(),
					Status:        k8sv1.ConditionTrue,
				},
			}
			vmi.Status.Interfaces = make([]v1.VirtualMachineInstanceNetworkInterface, 0)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			domain.Spec.Devices.Channels = []api.Channel{
				{
					Type: "unix",
					Target: &api.ChannelTarget{
						Name:  "org.qemu.guest_agent.0",
						State: "connected",
					},
				},
			}

			addVMI(vmi, domain)

			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any()).Do(func(vmi *v1.VirtualMachineInstance, options *cmdv1.VirtualMachineOptions) {
				Expect(options.VirtualMachineSMBios.Family).To(Equal(virtconfig.SmbiosConfigDefaultFamily))
				Expect(options.VirtualMachineSMBios.Product).To(Equal(virtconfig.SmbiosConfigDefaultProduct))
				Expect(options.VirtualMachineSMBios.Manufacturer).To(Equal(virtconfig.SmbiosConfigDefaultManufacturer))
			})
			client.EXPECT().GetGuestInfo().Return(&v1.VirtualMachineInstanceGuestAgentInfo{}, nil)
			mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil)
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()
		})

		It("should remove guest agent condition when there is no channel connected", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{
				{
					Type:          v1.VirtualMachineInstanceAgentConnected,
					LastProbeTime: metav1.Now(),
					Status:        k8sv1.ConditionTrue,
				},
				{
					Type:   v1.VirtualMachineInstanceIsMigratable,
					Status: k8sv1.ConditionTrue,
				},
			}
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			domain.Spec.Devices.Channels = []api.Channel{
				{
					Type: "unix",
					Target: &api.ChannelTarget{
						Name:  "org.qemu.guest_agent.0",
						State: "disconnected",
					},
				},
			}

			addVMI(vmi, domain)

			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any()).Do(func(vmi *v1.VirtualMachineInstance, options *cmdv1.VirtualMachineOptions) {
				Expect(options.VirtualMachineSMBios.Family).To(Equal(virtconfig.SmbiosConfigDefaultFamily))
				Expect(options.VirtualMachineSMBios.Product).To(Equal(virtconfig.SmbiosConfigDefaultProduct))
				Expect(options.VirtualMachineSMBios.Manufacturer).To(Equal(virtconfig.SmbiosConfigDefaultManufacturer))
			})
			mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil)
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()

			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Conditions).To(ConsistOf(
				MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(v1.VirtualMachineInstanceIsMigratable),
					"Status": Equal(k8sv1.ConditionTrue)},
				),
				MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(v1.VirtualMachineInstanceIsStorageLiveMigratable),
					"Status": Equal(k8sv1.ConditionTrue)},
				),
			))
		})

		Context("access credential synced condition", func() {
			var (
				vmi    *v1.VirtualMachineInstance
				domain *api.Domain
			)

			BeforeEach(func() {
				vmi = libvmi.New(
					libvmi.WithNamespace(k8sv1.NamespaceDefault),
					libvmistatus.WithStatus(libvmistatus.New(
						libvmistatus.WithPhase(v1.Running),
						libvmistatus.WithActivePod(podTestUUID, host),
					)),
				)
				vmi.UID = vmiTestUUID
				vmi.ObjectMeta.ResourceVersion = "1"

				domain = api.NewMinimalDomainWithUUID(vmi.Name, vmiTestUUID)
				domain.Status.Status = api.Running
			})

			prepare := func() {
				addVMI(vmi, domain)

				client.EXPECT().SyncVirtualMachine(vmi, gomock.Any())
				mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil)
				mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)
			}

			It("should add condition when credentials report success", func() {
				domain.Spec.Metadata.KubeVirt.AccessCredential = &api.AccessCredentialMetadata{
					Succeeded: true,
					Message:   "",
				}

				prepare()

				sanityExecute()

				expectEvent(string(v1.AccessCredentialsSyncSuccess), true)
				updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(updatedVMI).To(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAccessCredentialsSynchronized))
			})

			It("should do nothing if condition already exists", func() {
				vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{{
					Type:          v1.VirtualMachineInstanceAccessCredentialsSynchronized,
					LastProbeTime: metav1.Now(),
					Status:        k8sv1.ConditionTrue,
				}}

				domain.Spec.Metadata.KubeVirt.AccessCredential = &api.AccessCredentialMetadata{
					Succeeded: true,
					Message:   "",
				}

				prepare()

				sanityExecute()
				// should not make another event entry unless something changes
				expectEvent(string(v1.AccessCredentialsSyncSuccess), false)
			})

			It("should update condition if agent disconnects", func() {
				vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{{
					Type:          v1.VirtualMachineInstanceAccessCredentialsSynchronized,
					LastProbeTime: metav1.Now(),
					Status:        k8sv1.ConditionTrue,
				}}

				const message = "some message"
				domain.Spec.Metadata.KubeVirt.AccessCredential = &api.AccessCredentialMetadata{
					Succeeded: false,
					Message:   message,
				}

				prepare()

				sanityExecute()

				expectEvent(string(v1.AccessCredentialsSyncFailed), true)
				updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(updatedVMI).To(matcher.HaveConditionFalseWithMessage(
					v1.VirtualMachineInstanceAccessCredentialsSynchronized, message))
			})
		})

		type domainIsPausedTest struct {
			domainStateChangeReason api.StateChangeReason
			vmiMigrationState       v1.VirtualMachineInstanceMigrationState
			expectPausedCondition   bool
			expectEvents            bool
		}
		DescribeTable("when domain is paused", func(td domainIsPausedTest) {
			vmi := libvmi.New(
				libvmi.WithNamespace(k8sv1.NamespaceDefault),
				vmiWithResourceVersion("1"),
				vmiWithUID(vmiTestUUID),
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithPhase(v1.Running),
					libvmistatus.WithMigrationState(td.vmiMigrationState),
					libvmistatus.WithActivePod(podTestUUID, host),
				)),
			)

			domain := api.NewMinimalDomainWithUUID(vmi.Name, vmiTestUUID)

			By("pausing domain")
			domain = domain.DeepCopy()
			domain.Status.Status = api.Paused
			domain.Status.Reason = td.domainStateChangeReason

			addVMI(vmi, domain)

			client.EXPECT().MigrateVirtualMachine(gomock.Any(), gomock.Any()).AnyTimes()
			client.EXPECT().SyncVirtualMachine(gomock.Any(), gomock.Any()).AnyTimes()
			mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil).AnyTimes()
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil).AnyTimes()

			sanityExecute()

			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())

			if !td.expectPausedCondition {
				Expect(updatedVMI.Status.Conditions).ToNot(ContainElements(
					MatchFields(IgnoreExtras, Fields{
						"Type":   Equal(v1.VirtualMachineInstancePaused),
						"Status": Equal(k8sv1.ConditionTrue)},
					)),
				)
				return
			}

			Expect(updatedVMI.Status.Conditions).To(ContainElements(
				MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(v1.VirtualMachineInstancePaused),
					"Status": Equal(k8sv1.ConditionTrue)},
				)),
			)
			expectEvent(VMIMigrating, td.expectEvents)

			By("unpausing domain")
			domain = domain.DeepCopy()
			domain.Status.Status = api.Running
			domain.Status.Reason = td.domainStateChangeReason
			removeVMI(updatedVMI)
			addVMI(updatedVMI, domain)

			Expect(controller.domainStore.List()).To(ConsistOf(domain))
			// TODO split this test
			key, err := virtcontroller.KeyFunc(domain)
			Expect(err).To(Not(HaveOccurred()))
			controller.vmiExpectations.SetExpectations(key, 0, 0)
			sanityExecute()

			updatedVMI, err = virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Conditions).NotTo(ContainElements(
				MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(v1.VirtualMachineInstancePaused),
					"Status": Equal(k8sv1.ConditionTrue)},
				)))
			expectEvent(VMIMigrating, td.expectEvents)
		},
			Entry("by user should add and remove paused condition", domainIsPausedTest{
				domainStateChangeReason: api.ReasonPausedUser,
				expectPausedCondition:   true,
			}),
			Entry("by qemu during migration should skip paused condition", domainIsPausedTest{
				domainStateChangeReason: api.ReasonPausedMigration,
				expectPausedCondition:   false,
			}),
		)

		It("should move VirtualMachineInstance from Scheduled to Failed if watchdog file is missing", func() {
			Expect(cmdclient.MarkSocketUnresponsive(sockFile)).To(Succeed())
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Scheduled

			createVMI(vmi)
			controller.launcherClients = &launcherclients.MockLauncherClientManager{
				GhostRecordStore: ghostRecordStore,
				Initialized:      true,
				UnResponsive:     true,
			}

			sanityExecute()

			testutils.ExpectEvent(recorder, VMICrashed)
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Phase).To(Equal(v1.Failed))
		})

		It("should move VirtualMachineInstance from Running to Failed if domain does not exist in cache", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Running

			createVMI(vmi)
			controller.launcherClients = &launcherclients.MockLauncherClientManager{
				GhostRecordStore: ghostRecordStore,
				Initialized:      true,
				UnResponsive:     true,
			}

			sanityExecute()

			testutils.ExpectEvent(recorder, VMICrashed)
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Phase).To(Equal(v1.Failed))
		})

		Context("guest OS panic metric", func() {
			expectPanicMetricValue := func(namespace, name, panicType, bugcheckCode string, expectedValue float64) {
				dto := &io_prometheus_client.Metric{}
				counter, err := vhmetrics.GetGuestOSPanicTotal().GetMetricWithLabelValues(namespace, name, panicType, bugcheckCode)
				ExpectWithOffset(1, err).ToNot(HaveOccurred())
				ExpectWithOffset(1, counter).ToNot(BeNil())
				ExpectWithOffset(1, counter.Write(dto)).To(Succeed())
				ExpectWithOffset(1, *dto.Counter.Value).To(Equal(expectedValue))
			}

			newPanicVMI := func() *v1.VirtualMachineInstance {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.ObjectMeta.ResourceVersion = "1"
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				return vmi
			}

			newPanicDomain := func(panicInfo *api.GuestPanicInfo, panicCount int) *api.Domain {
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Crashed
				domain.Status.Reason = api.ReasonPanicked
				domain.Status.GuestPanicInfo = panicInfo
				domain.Status.PanicCount = panicCount
				return domain
			}

			BeforeEach(func() {
				vhmetrics.GetGuestOSPanicTotal().Reset()
				controller.lastSeenPanicCount.Range(func(key, _ any) bool {
					controller.lastSeenPanicCount.Delete(key)
					return true
				})
			})

			It("should increment counter on hyper-v panic with bugcheck code", func() {
				vmi := newPanicVMI()
				domain := newPanicDomain(&api.GuestPanicInfo{Type: "hyper-v", Arg1: 0x7e}, 1)

				controller.emitPanicMetricIfNeeded(domain, vmi)
				expectPanicMetricValue(vmi.Namespace, vmi.Name, "hyper-v", "0x7e", 1.0)
			})

			It("should not increment counter when PanicCount is zero", func() {
				vmi := newPanicVMI()

				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Crashed
				domain.Status.Reason = api.ReasonCrashed

				controller.emitPanicMetricIfNeeded(domain, vmi)
				expectPanicMetricValue(vmi.Namespace, vmi.Name, "unknown", "", 0.0)
			})

			It("should not double-increment counter when PanicCount unchanged", func() {
				vmi := newPanicVMI()
				domain := newPanicDomain(&api.GuestPanicInfo{Type: "hyper-v", Arg1: 0x7e}, 1)

				controller.emitPanicMetricIfNeeded(domain, vmi)
				expectPanicMetricValue(vmi.Namespace, vmi.Name, "hyper-v", "0x7e", 1.0)

				controller.emitPanicMetricIfNeeded(domain, vmi)
				expectPanicMetricValue(vmi.Namespace, vmi.Name, "hyper-v", "0x7e", 1.0)
			})

			It("should increment again when PanicCount increases (CRASHLOADED)", func() {
				vmi := newPanicVMI()
				domain := newPanicDomain(&api.GuestPanicInfo{Type: "hyper-v", Arg1: 0x7e}, 1)

				controller.emitPanicMetricIfNeeded(domain, vmi)
				expectPanicMetricValue(vmi.Namespace, vmi.Name, "hyper-v", "0x7e", 1.0)

				domain.Status.PanicCount = 2
				controller.emitPanicMetricIfNeeded(domain, vmi)
				expectPanicMetricValue(vmi.Namespace, vmi.Name, "hyper-v", "0x7e", 2.0)
			})

			It("should default to unknown type when GuestPanicInfo has no details", func() {
				vmi := newPanicVMI()
				domain := newPanicDomain(&api.GuestPanicInfo{}, 1)

				controller.emitPanicMetricIfNeeded(domain, vmi)
				expectPanicMetricValue(vmi.Namespace, vmi.Name, "unknown", "unknown", 1.0)
			})

			It("should preserve bugcheck code even when panic type falls back to unknown", func() {
				vmi := newPanicVMI()
				domain := newPanicDomain(&api.GuestPanicInfo{Type: "", Arg1: 0x50}, 1)

				controller.emitPanicMetricIfNeeded(domain, vmi)
				expectPanicMetricValue(vmi.Namespace, vmi.Name, "unknown", "0x50", 1.0)
			})

			It("should not increment when domain is nil", func() {
				vmi := newPanicVMI()

				controller.emitPanicMetricIfNeeded(nil, vmi)
				expectPanicMetricValue(vmi.Namespace, vmi.Name, "unknown", "unknown", 0.0)
			})
		})

		It("should move VirtualMachineInstance to Failed if configuring the networks on the virt-launcher fails with critical error", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled
			vmi.Status.ActivePods = map[types.UID]string{podTestUUID: ""}
			vmi.Spec.Networks = []v1.Network{{Name: "foo"}}
			vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{{Name: "foo"}}

			createVMI(vmi)
			controller.netConf = &netConfStub{SetupError: &neterrors.CriticalNetworkError{}}

			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)
			sanityExecute()

			testutils.ExpectEvent(recorder, "failed to configure vmi network:")
			testutils.ExpectEvent(recorder, VMICrashed)
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Phase).To(Equal(v1.Failed))
		})

		It("should remove an error condition if a synchronization run succeeds", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{
				{
					Type:   v1.VirtualMachineInstanceSynchronized,
					Status: k8sv1.ConditionFalse,
				},
			}
			vmi = addActivePods(vmi, podTestUUID, host)

			createVMI(vmi)

			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any()).Do(func(vmi *v1.VirtualMachineInstance, options *cmdv1.VirtualMachineOptions) {
				Expect(options.VirtualMachineSMBios.Family).To(Equal(virtconfig.SmbiosConfigDefaultFamily))
				Expect(options.VirtualMachineSMBios.Product).To(Equal(virtconfig.SmbiosConfigDefaultProduct))
				Expect(options.VirtualMachineSMBios.Manufacturer).To(Equal(virtconfig.SmbiosConfigDefaultManufacturer))
			})
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()

			testutils.ExpectEvent(recorder, VMIDefined)
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.MigrationMethod).To(Equal(v1.LiveMigration))
			Expect(updatedVMI.Status.Conditions).To(ContainElement(
				MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(v1.VirtualMachineInstanceIsMigratable),
					"Status": Equal(k8sv1.ConditionTrue)},
				),
			))
		})

		It("should adjust an existing migration method if live migration condition previously existed", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi.Status.MigrationMethod = v1.BlockMigration
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{
				{
					Type:   v1.VirtualMachineInstanceIsMigratable,
					Status: k8sv1.ConditionFalse,
				},
			}
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			addVMI(vmi, domain)

			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any()).Do(func(vmi *v1.VirtualMachineInstance, options *cmdv1.VirtualMachineOptions) {
				Expect(options.VirtualMachineSMBios.Family).To(Equal(virtconfig.SmbiosConfigDefaultFamily))
				Expect(options.VirtualMachineSMBios.Product).To(Equal(virtconfig.SmbiosConfigDefaultProduct))
				Expect(options.VirtualMachineSMBios.Manufacturer).To(Equal(virtconfig.SmbiosConfigDefaultManufacturer))
			})
			mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil)
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)
			sanityExecute()

			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.MigrationMethod).To(Equal(v1.LiveMigration))
			Expect(updatedVMI.Status.Conditions).To(ContainElement(
				MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(v1.VirtualMachineInstanceIsMigratable),
					"Status": Equal(k8sv1.ConditionTrue)},
				),
			))
		})

		Context("reacting to a VMI with a containerDisk", func() {
			BeforeEach(func() {
				controller.containerDiskMounter = mockContainerDiskMounter
			})
			It("should retry silently if a containerDisk is not yet ready", func() {
				vmi := NewScheduledVMIWithContainerDisk(vmiTestUUID, podTestUUID, host)

				createVMI(vmi)
				mockContainerDiskMounter.EXPECT().ContainerDisksReady(vmi, gomock.Any()).Return(false, nil)

				mockQueue.ExpectAdds(1)
				sanityExecute()
				mockQueue.Wait()
			})

			It("should retry noisy if a containerDisk is not yet ready and the suppress timeout is over", func() {
				vmi := NewScheduledVMIWithContainerDisk(vmiTestUUID, podTestUUID, host)

				createVMI(vmi)
				mockContainerDiskMounter.EXPECT().ContainerDisksReady(vmi, gomock.Any()).DoAndReturn(func(vmi *v1.VirtualMachineInstance, notReadySince time.Time) (bool, error) {
					Expect(notReadySince.Before(time.Now())).To(BeTrue())
					return false, fmt.Errorf("out of time")
				})

				sanityExecute()

				testutils.ExpectEvent(recorder, "out of time")
				Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(0))
				Expect(mockQueue.Len()).To(Equal(0))
				Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
			})

			It("should continue to mount containerDisks if the containerDisks are ready", func() {
				vmi := NewScheduledVMIWithContainerDisk(vmiTestUUID, podTestUUID, host)

				createVMI(vmi)
				mockContainerDiskMounter.EXPECT().ContainerDisksReady(vmi, gomock.Any()).DoAndReturn(func(vmi *v1.VirtualMachineInstance, notReadySince time.Time) (bool, error) {
					Expect(notReadySince.Before(time.Now())).To(BeTrue())
					return true, nil
				})
				mockContainerDiskMounter.EXPECT().MountAndVerify(gomock.Any()).Return(fmt.Errorf("aborting since we only want to reach this point"))

				sanityExecute()

				testutils.ExpectEvent(recorder, "aborting since we only want to reach this point")
				Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(0))
				Expect(mockQueue.Len()).To(Equal(0))
				Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
			})

		})

		Context("configureVirtioFS", func() {
			const fsName = "test-fs"

			var (
				isolationResult isolation.IsolationResult
				vmi             *v1.VirtualMachineInstance
			)

			BeforeEach(func() {
				vmi = libvmi.New(withFilesystemDevice(fsName))
				var err error
				isolationResult, err = controller.podIsolationDetector.Detect(vmi)
				Expect(err).ToNot(HaveOccurred())
			})

			It("returns waiting for socket error when the socket is missing within the timeout", func() {
				controller.launcherClients.(*launcherclients.MockLauncherClientManager).ClientInfo.NotInitializedSince = time.Now()

				err := controller.configureVirtioFS(vmi, isolationResult)
				Expect(err).To(MatchError(ErrWaitingForVirtioFSSocket))
			})

			It("returns a real error when the socket is still missing after timeout", func() {
				// set the initalizedSince to trigger the 1 minute timeout
				controller.launcherClients.(*launcherclients.MockLauncherClientManager).ClientInfo.NotInitializedSince = time.Now().Add(-2 * time.Minute)

				err := controller.configureVirtioFS(vmi, isolationResult)
				Expect(err).To(MatchError(ContainSubstring("still not been created after one minute")))
				Expect(err).ToNot(MatchError(ErrWaitingForVirtioFSSocket))
			})

			It("succeeds once the socket appears within the timeout", func() {
				controller.launcherClients.(*launcherclients.MockLauncherClientManager).ClientInfo.NotInitializedSince = time.Now()

				Expect(controller.configureVirtioFS(vmi, isolationResult)).To(MatchError(ErrWaitingForVirtioFSSocket))

				sockPath := filepath.Join(vmiShareDir, virtiofs.VirtioFSSocketPath(fsName))
				Expect(os.MkdirAll(filepath.Dir(sockPath), 0755)).To(Succeed())
				f, err := os.Create(sockPath)
				Expect(err).ToNot(HaveOccurred())
				Expect(f.Close()).To(Succeed())

				Expect(controller.configureVirtioFS(vmi, isolationResult)).To(Succeed())
			})
		})

		Context("reacting to a VMI with hotplug", func() {
			It("should not sync if hotplug disks not ready", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Scheduled
				vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
					Name: "test",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name:         "test",
							Hotpluggable: true,
						},
					},
				})
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, v1.VolumeStatus{
					Name:          "test",
					HotplugVolume: &v1.HotplugVolumeStatus{},
				})
				createVMI(vmi)
				mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)
				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(false, nil)

				arbiter.Execute()
			})

			It("should call mount if VMI is scheduled to run", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Scheduled
				createVMI(vmi)

				mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)
				client.EXPECT().SyncVirtualMachine(vmi, gomock.Any())

				sanityExecute()
				testutils.ExpectEvent(recorder, VMIDefined)
			})

			It("should set Synchronized=False when a disk is locked by another process", func() {
				// A VMI that is scheduled so the controller tries to start it
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Scheduled
				createVMI(vmi)

				// Mount succeeds, but start fails later inside virt-launcher
				mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)

				// SyncVirtualMachine is mocked, so return the launcher error that
				// causes virt-handler to classify this as a disk write-lock failure.
				client.EXPECT().SyncVirtualMachine(vmi, gomock.Any()).Return(
					errors.New(`Failed to get "write" lock on /var/run/kubevirt-private/vmi-disks/disk0/disk.img`),
				)

				sanityExecute()

				// sync() records this event.
				testutils.ExpectEvent(recorder, v1.SyncFailed.String())

				updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(),
					vmi.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())

				Expect(updatedVMI.Status.Conditions).To(ContainElements(
					MatchFields(IgnoreExtras, Fields{
						"Type":    Equal(v1.VirtualMachineInstanceSynchronized),
						"Status":  Equal(k8sv1.ConditionFalse),
						"Message": ContainSubstring("is locked by another process"),
					}),
				))
			})

			It("should call mount and unmount if VMI is running", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running

				addVMI(vmi, domain)

				mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil)
				mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)
				client.EXPECT().SyncVirtualMachine(vmi, gomock.Any())

				sanityExecute()
			})

			It("should call mount, fail if mount fails", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running

				addVMI(vmi, domain)

				mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(fmt.Errorf("Error"))

				sanityExecute()
				testutils.ExpectEvent(recorder, v1.SyncFailed.String())
			})

			It("should call unmountAll from processVmCleanup", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running

				addVMI(vmi, domain)

				mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)
				Expect(controller.processVmCleanup(vmi)).To(Succeed())
			})
		})

		Context("hotplug status events", func() {
			It("should have hashotplug false without hotplugged volumes", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, v1.VolumeStatus{
					Name: "test",
				})
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running
				addVMI(vmi, domain)
				hasHotplug := controller.updateVolumeStatusesFromDomain(vmi, domain)
				Expect(hasHotplug).To(BeFalse())
			})

			It("should have hashotplug true with hotplugged volumes", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, v1.VolumeStatus{
					Name:   "test",
					Target: "sda",
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod",
						AttachPodUID:  "1234",
					},
				})
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running
				domain.Spec.Devices.Disks = append(domain.Spec.Devices.Disks, api.Disk{
					Alias: api.NewUserDefinedAlias("test"),
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						File: "test",
					},
				})
				addVMI(vmi, domain)
				hasHotplug := controller.updateVolumeStatusesFromDomain(vmi, domain)
				testutils.ExpectEvent(recorder, VolumeReadyReason)
				Expect(hasHotplug).To(BeTrue())
			})

			DescribeTable("should generate a mount event, when able to move to mount", func(currentPhase v1.VolumePhase) {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
					Name: "test",
				})
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, v1.VolumeStatus{
					Name:    "test",
					Phase:   currentPhase,
					Reason:  "reason",
					Message: "message",
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod",
						AttachPodUID:  "1234",
					},
				})
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running
				addVMI(vmi, domain)
				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(true, nil)
				hasHotplug := controller.updateVolumeStatusesFromDomain(vmi, domain)
				Expect(hasHotplug).To(BeTrue())
				Expect(vmi.Status.VolumeStatus[0].Phase).To(Equal(v1.HotplugVolumeMounted))
				testutils.ExpectEvent(recorder, "Volume test has been mounted in virt-launcher pod")
				By("Calling it again with updated status, no new events are generated")
				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(true, nil)
				controller.updateVolumeStatusesFromDomain(vmi, domain)
			},
				Entry("When current phase is bound", v1.VolumeBound),
				Entry("When current phase is pending", v1.VolumePending),
				Entry("When current phase is bound for hotplug volume", v1.HotplugVolumeAttachedToNode),
			)

			DescribeTable("should generate an unmount event, when able to move to unmount", func(currentPhase v1.VolumePhase) {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, v1.VolumeStatus{
					Name:    "test",
					Phase:   currentPhase,
					Reason:  "reason",
					Message: "message",
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod",
						AttachPodUID:  "1234",
					},
				})
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running
				addVMI(vmi, domain)
				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(false, nil)
				hasHotplug := controller.updateVolumeStatusesFromDomain(vmi, domain)
				Expect(hasHotplug).To(BeTrue())
				Expect(vmi.Status.VolumeStatus[0].Phase).To(Equal(v1.HotplugVolumeUnMounted))
				testutils.ExpectEvent(recorder, "Volume test has been unmounted from virt-launcher pod")
				By("Calling it again with updated status, no new events are generated")
				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(false, nil)
				controller.updateVolumeStatusesFromDomain(vmi, domain)
			},
				Entry("When current phase is bound", v1.VolumeReady),
				Entry("When current phase is pending", v1.HotplugVolumeMounted),
				Entry("When current phase is bound for hotplug volume", v1.HotplugVolumeAttachedToNode),
			)

			DescribeTable("should not change phase when volume is mounted but not in spec", func(currentPhase v1.VolumePhase) {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				// Volume is NOT in spec (simulates RemoveVolume having been called)
				vmi.Spec.Volumes = []v1.Volume{}
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, v1.VolumeStatus{
					Name:    "test",
					Phase:   currentPhase,
					Reason:  "reason",
					Message: "message",
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod",
						AttachPodUID:  "1234",
					},
				})
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running
				addVMI(vmi, domain)
				// IsMounted returns true — block device still exists on host
				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(true, nil)
				hasHotplug := controller.updateVolumeStatusesFromDomain(vmi, domain)
				Expect(hasHotplug).To(BeTrue())
				// Phase should NOT change — we wait for Unmount() to clean up the
				// block device before advancing to avoid breaking the safety invariant
				Expect(vmi.Status.VolumeStatus[0].Phase).To(Equal(currentPhase))
			},
				Entry("When current phase is VolumeReady", v1.VolumeReady),
				Entry("When current phase is HotplugVolumeMounted", v1.HotplugVolumeMounted),
				Entry("When current phase is HotplugVolumeAttachedToNode", v1.HotplugVolumeAttachedToNode),
			)

			DescribeTable("should generate an unmount event for cdrom when appropriate", func(source string) {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, v1.VolumeStatus{
					Name:    "test",
					Phase:   v1.VolumeReady,
					Reason:  "reason",
					Message: "message",
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod",
						AttachPodUID:  "1234",
					},
				})
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running
				domain.Spec.Devices.Disks = append(domain.Spec.Devices.Disks, api.Disk{
					Alias: api.NewUserDefinedAlias("test"),
					Source: api.DiskSource{
						File: source,
					},
					Target: api.DiskTarget{
						Device: "sr0",
					},
				})
				addVMI(vmi, domain)
				expectedPhase := v1.VolumeReady
				if source == "" {
					mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(false, nil)
					expectedPhase = v1.HotplugVolumeUnMounted
				}
				hasHotplug := controller.updateVolumeStatusesFromDomain(vmi, domain)
				Expect(hasHotplug).To(BeTrue())
				Expect(vmi.Status.VolumeStatus[0].Phase).To(Equal(expectedPhase))
				if source == "" {
					testutils.ExpectEvent(recorder, "Volume test has been unmounted from virt-launcher pod")
					By("Calling it again with updated status, no new events are generated")
					mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(false, nil)
					controller.updateVolumeStatusesFromDomain(vmi, domain)
				}
			},
				Entry("When target is set", "test"),
				Entry("When target is unset", ""),
			)

			DescribeTable("should keep checking a hotplug volume until it settles", func(addVolume func(*v1.VirtualMachineInstance, *v1.VolumeStatus), phase v1.VolumePhase, mounted, expectRefresh bool) {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				volumeStatus := v1.VolumeStatus{
					Name:          "test",
					Phase:         phase,
					HotplugVolume: &v1.HotplugVolumeStatus{AttachPodName: "testpod", AttachPodUID: "1234"},
				}
				addVolume(vmi, &volumeStatus)
				specVolumes := sets.New[string]()
				for _, volume := range vmi.Spec.Volumes {
					specVolumes.Insert(volume.Name)
				}
				for _, volume := range vmi.Spec.UtilityVolumes {
					specVolumes.Insert(volume.Name)
				}
				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(mounted, nil)

				_, needsRefresh := controller.updateHotplugVolumeStatus(vmi, volumeStatus, specVolumes)
				Expect(needsRefresh).To(Equal(expectRefresh))
			},
				Entry("utility volume that is mounted", withUtilityVolume, v1.HotplugVolumeMounted, true, false),
				Entry("utility volume that is still attaching", withUtilityVolume, v1.HotplugVolumeAttachedToNode, false, true),
				Entry("memory dump volume while the dump runs", withMemoryDumpVolume, v1.MemoryDumpVolumeInProgress, true, false),
				Entry("memory dump volume once the dump completed", withMemoryDumpVolume, v1.MemoryDumpVolumeCompleted, true, false),
				Entry("memory dump volume removed from the spec", withMemoryDumpStatusOnly, v1.MemoryDumpVolumeCompleted, true, true),
				Entry("disk volume that is mounted but not attached to the domain yet", withDiskVolume, v1.HotplugVolumeMounted, true, true),
			)

			It("Should generate a ready event when target is assigned", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
					Name: "test",
				})
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, v1.VolumeStatus{
					Name:    "test",
					Phase:   v1.HotplugVolumeMounted,
					Reason:  "reason",
					Message: "message",
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod",
						AttachPodUID:  "1234",
					},
				})
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running
				domain.Spec.Devices.Disks = append(domain.Spec.Devices.Disks, api.Disk{
					Alias: api.NewUserDefinedAlias("test"),
					Source: api.DiskSource{
						File: "test",
					},
					Target: api.DiskTarget{
						Device: "vdbbb",
					},
				})
				addVMI(vmi, domain)
				hasHotplug := controller.updateVolumeStatusesFromDomain(vmi, domain)
				Expect(hasHotplug).To(BeTrue())
				Expect(vmi.Status.VolumeStatus[0].Phase).To(Equal(v1.VolumeReady))
				Expect(vmi.Status.VolumeStatus[0].Target).To(Equal("vdbbb"))
				testutils.ExpectEvent(recorder, "Successfully attach hotplugged volume test to VM")
				By("Calling it again with updated status, no new events are generated")
				controller.updateVolumeStatusesFromDomain(vmi, domain)
			})

			It("generateEventsForVolumeStatusChange should not modify arguments", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
					Name: "test",
				})
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, v1.VolumeStatus{
					Name:    "test",
					Phase:   v1.HotplugVolumeMounted,
					Reason:  "reason",
					Message: "message",
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod",
						AttachPodUID:  "1234",
					},
				})
				testStatusMap := make(map[string]v1.VolumeStatus)
				testStatusMap["test"] = vmi.Status.VolumeStatus[0]
				testStatusMap["test2"] = vmi.Status.VolumeStatus[0]
				testStatusMap["test3"] = vmi.Status.VolumeStatus[0]
				Expect(testStatusMap).To(HaveLen(3))
				controller.generateEventsForVolumeStatusChange(vmi, testStatusMap)
				testutils.ExpectEvent(recorder, "message")
				testutils.ExpectEvent(recorder, "message")
				Expect(testStatusMap).To(HaveLen(3))
			})
		})

		Context("memory dump status events", func() {
			It("Should trigger memory dump and generate InProgress event once mounted", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
					Name: "test",
				})
				volumeStatus := v1.VolumeStatus{
					Name:    "test",
					Phase:   v1.HotplugVolumeMounted,
					Reason:  "reason",
					Message: "message",
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod",
						AttachPodUID:  "1234",
					},
					MemoryDumpVolume: &v1.DomainMemoryDumpInfo{
						ClaimName: "test",
					},
				}
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, volumeStatus)
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running
				addVMI(vmi, domain)

				updatedVolumeStatus := *volumeStatus.DeepCopy()
				updatedVolumeStatus.MemoryDumpVolume.TargetFileName = dumpTargetFile(vmi.Name, volumeStatus.Name)
				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(true, nil)
				hasHotplug := controller.updateVolumeStatusesFromDomain(vmi, domain)
				Expect(hasHotplug).To(BeTrue())

				Expect(vmi.Status.VolumeStatus[0].Phase).To(Equal(v1.MemoryDumpVolumeInProgress))
				Expect(vmi.Status.VolumeStatus[0].MemoryDumpVolume.TargetFileName).To(Equal(dumpTargetFile(vmi.Name, volumeStatus.Name)))
				testutils.ExpectEvent(recorder, "Memory dump Volume test is attached, getting memory dump")
				By("Calling it again with updated status, no new events are generated as long as memory dump not completed")
				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(true, nil)
				controller.updateVolumeStatusesFromDomain(vmi, domain)
			})

			It("Should generate memory dump completed event once memory dump completed", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
					Name: "test",
				})
				volumeStatus := v1.VolumeStatus{
					Name:    "test",
					Phase:   v1.MemoryDumpVolumeInProgress,
					Reason:  "reason",
					Message: "message",
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod",
						AttachPodUID:  "1234",
					},
					MemoryDumpVolume: &v1.DomainMemoryDumpInfo{
						ClaimName:      "test",
						TargetFileName: dumpTargetFile(vmi.Name, "test"),
					},
				}
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, volumeStatus)
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				now := metav1.Now()
				domain.Spec.Metadata.KubeVirt.MemoryDump = &api.MemoryDumpMetadata{
					FileName:       dumpTargetFile(vmi.Name, "test"),
					StartTimestamp: &now,
					EndTimestamp:   &now,
					Completed:      true,
				}
				domain.Status.Status = api.Running
				addVMI(vmi, domain)

				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(true, nil)
				hasHotplug := controller.updateVolumeStatusesFromDomain(vmi, domain)
				Expect(hasHotplug).To(BeTrue())

				Expect(vmi.Status.VolumeStatus[0].Phase).To(Equal(v1.MemoryDumpVolumeCompleted))
				Expect(vmi.Status.VolumeStatus[0].MemoryDumpVolume.StartTimestamp).ToNot(BeNil())
				Expect(vmi.Status.VolumeStatus[0].MemoryDumpVolume.EndTimestamp).ToNot(BeNil())
				testutils.ExpectEvent(recorder, "Memory dump to Volume test has completed successfully")
				By("Calling it again with updated status, no new events are generated as long as memory dump not completed")
				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(true, nil)
				controller.updateVolumeStatusesFromDomain(vmi, domain)
			})

			It("Should generate memory dump failed event if memory dump failed", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
					Name: "test",
				})
				volumeStatus := v1.VolumeStatus{
					Name:    "test",
					Phase:   v1.MemoryDumpVolumeInProgress,
					Reason:  "reason",
					Message: "message",
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod",
						AttachPodUID:  "1234",
					},
					MemoryDumpVolume: &v1.DomainMemoryDumpInfo{
						ClaimName:      "test",
						TargetFileName: dumpTargetFile(vmi.Name, "test"),
					},
				}
				vmi.Status.VolumeStatus = append(vmi.Status.VolumeStatus, volumeStatus)
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running
				now := metav1.Now()
				failureReason := "memory dump failed"
				domain.Spec.Metadata.KubeVirt.MemoryDump = &api.MemoryDumpMetadata{
					FileName:       dumpTargetFile(vmi.Name, "test"),
					StartTimestamp: &now,
					EndTimestamp:   &now,
					Failed:         true,
					FailureReason:  failureReason,
				}
				addVMI(vmi, domain)

				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(true, nil)
				hasHotplug := controller.updateVolumeStatusesFromDomain(vmi, domain)
				Expect(hasHotplug).To(BeTrue())

				Expect(vmi.Status.VolumeStatus[0].Phase).To(Equal(v1.MemoryDumpVolumeFailed))
				Expect(vmi.Status.VolumeStatus[0].MemoryDumpVolume.StartTimestamp).ToNot(BeNil())
				Expect(vmi.Status.VolumeStatus[0].MemoryDumpVolume.EndTimestamp).ToNot(BeNil())
				testutils.ExpectEvent(recorder, fmt.Sprintf("Memory dump to pvc %s failed: %s", volumeStatus.Name, failureReason))
				By("Calling it again with updated status, no new events are generated as long as memory dump not completed")
				mockHotplugVolumeMounter.EXPECT().IsMounted(vmi, "test", gomock.Any()).Return(true, nil)
				controller.updateVolumeStatusesFromDomain(vmi, domain)
			})

		})

		It("should leave VirtualMachineInstance phase alone if not the current active node", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi.Status.NodeName = "othernode"
			vmi.Labels = make(map[string]string)
			vmi.Labels[v1.NodeNameLabel] = "othernode"

			// no domain would result in a failure, but the NodeName is not
			// equal to controller.host's node, so we know that this node
			// does not own the vmi right now.

			createVMI(vmi)
			sanityExecute()
		})

		It("should clean up orphaned VM for VMI that migrated to another node", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi.Status.NodeName = "othernode"
			vmi.Labels = make(map[string]string)
			vmi.Labels[v1.NodeNameLabel] = "othernode"
			now := metav1.Now()
			// the target node acked the migration completion and took over the VMI
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:   "testmigration",
				SourceNode:     host,
				TargetNode:     "othernode",
				StartTimestamp: &now,
				EndTimestamp:   &now,
				Completed:      true,
			}
			sockFile = cmdclient.SocketFilePathOnHost("notexisingpoduid")
			Expect(os.MkdirAll(filepath.Dir(sockFile), 0755)).To(Succeed())
			DeferCleanup(func() {
				Expect(os.RemoveAll(filepath.Dir(sockFile))).To(Succeed())
			})

			Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed())

			// the DeletionTimestamp makes getDomainFromCache report the domain
			// as non-existing while still exposing its cached UID, which is
			// the leftover local state the cleanup has to act on
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.ObjectMeta.DeletionTimestamp = &now

			addDomain(domain)
			createVMI(vmi)
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)
			sanityExecuteNoDomain()

			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeFalse())
			Expect(controller.domainStore.List()).To(BeEmpty())
		})

		It("should not clean up orphaned VM while a domain still exists on this node", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi.Status.NodeName = "othernode"
			vmi.Labels = make(map[string]string)
			vmi.Labels[v1.NodeNameLabel] = "othernode"
			now := metav1.Now()
			// the migration is terminated and the target node took over the
			// VMI, but this node still has a live domain (no DeletionTimestamp)
			// in its cache, so the stale-state cleanup must not fire and tear
			// it down
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:   "testmigration",
				SourceNode:     host,
				TargetNode:     "othernode",
				StartTimestamp: &now,
				EndTimestamp:   &now,
				Completed:      true,
			}
			Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed())

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)

			addDomain(domain)
			createVMI(vmi)
			sanityExecute()

			// neither the domain nor the ghost record must have been cleaned up
			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeTrue())
			Expect(controller.domainStore.List()).To(HaveLen(1))
		})

		It("should not clean up orphaned VM while the vmi is migrating to this node", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			// during the migration the vmi is still owned by the source node
			vmi.Status.NodeName = "othernode"
			vmi.Labels = make(map[string]string)
			vmi.Labels[v1.NodeNameLabel] = "othernode"
			// this node is the migration target; the source has not started
			// transferring yet, so the migration is not in progress and the
			// freshly defined incoming domain carries no migration metadata
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "testmigration",
				SourceNode:   "othernode",
				TargetNode:   host,
			}

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)

			addDomain(domain)
			createVMI(vmi)
			sanityExecute()

			// the incoming target domain must not be torn down
			Expect(controller.domainStore.List()).To(HaveLen(1))
		})

		It("should not try to migrate a vmi twice", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi.Labels = make(map[string]string)
			vmi.Status.NodeName = host
			vmi.Labels[v1.MigrationTargetNodeNameLabel] = "othernode"
			vmi.Status.Interfaces = make([]v1.VirtualMachineInstanceNetworkInterface, 0)
			startTimestamp := metav1.Now()
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode:                     "othernode",
				TargetNodeAddress:              "127.0.0.1:12345",
				SourceNode:                     host,
				MigrationUID:                   "123",
				TargetDirectMigrationNodePorts: map[string]int{"49152": 12132},
				StartTimestamp:                 &startTimestamp,
			}
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{
				{
					Type:   v1.VirtualMachineInstanceIsMigratable,
					Status: k8sv1.ConditionTrue,
				},
			}
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			domain.Spec.Metadata.KubeVirt.Migration = &api.MigrationMetadata{
				StartTimestamp: &startTimestamp,
				UID:            "123",
			}
			addVMI(vmi, domain)
			sanityExecute()
		})
	})

	Context("check if migratable", func() {

		var testBlockPvc *k8sv1.PersistentVolumeClaim

		BeforeEach(func() {
			// create a test block pvc
			mode := k8sv1.PersistentVolumeBlock
			testBlockPvc = &k8sv1.PersistentVolumeClaim{
				TypeMeta:   metav1.TypeMeta{Kind: "PersistentVolumeClaim", APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{Namespace: k8sv1.NamespaceDefault, Name: "testblock"},
				Spec: k8sv1.PersistentVolumeClaimSpec{
					VolumeMode:  &mode,
					AccessModes: []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteMany},
				},
			}

		})
		It("should block migrate non-shared disks ", func() {

			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "mydisk",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "myvolume",
					VolumeSource: v1.VolumeSource{
						Ephemeral: &v1.EphemeralVolumeSource{
							PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
								ClaimName: "testclaim",
							},
						},
					},
				},
			}

			blockMigrate, err := controller.checkVolumesForMigration(vmi)
			Expect(blockMigrate).To(BeTrue())
			Expect(err).ToNot(HaveOccurred())
		})
		It("should migrate shared disks without blockMigration flag", func() {

			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "mydisk",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "myvolume",
					VolumeSource: v1.VolumeSource{
						PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "testblock",
						}},
					},
				},
			}
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name: "myvolume",
					PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
						AccessModes: testBlockPvc.Spec.AccessModes,
						VolumeMode:  testBlockPvc.Spec.VolumeMode,
					},
				},
			}

			blockMigrate, err := controller.checkVolumesForMigration(vmi)
			Expect(blockMigrate).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
		})
		It("should fail migration for non-shared PVCs", func() {

			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "mydisk",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "myvolume",
					VolumeSource: v1.VolumeSource{
						PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "testblock",
						}},
					},
				},
			}

			testBlockPvc.Spec.AccessModes = []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteOnce}
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name: "myvolume",
					PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
						AccessModes: testBlockPvc.Spec.AccessModes,
						VolumeMode:  testBlockPvc.Spec.VolumeMode,
					},
				},
			}

			blockMigrate, err := controller.checkVolumesForMigration(vmi)
			Expect(blockMigrate).To(BeTrue())
			Expect(err).To(Equal(fmt.Errorf("cannot migrate VMI: PVC testblock is not shared, live migration requires that all PVCs must be shared (using ReadWriteMany access mode)")))
		})
		It("should fail migration for non-shared data volume PVCs", func() {

			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "mydisk",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "myvolume",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "testblock",
						},
					},
				},
			}

			testBlockPvc.Spec.AccessModes = []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteOnce}
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name: "myvolume",
					PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
						AccessModes: testBlockPvc.Spec.AccessModes,
						VolumeMode:  testBlockPvc.Spec.VolumeMode,
					},
				},
			}

			blockMigrate, err := controller.checkVolumesForMigration(vmi)
			Expect(blockMigrate).To(BeTrue())
			Expect(err).To(Equal(fmt.Errorf("cannot migrate VMI: PVC testblock is not shared, live migration requires that all PVCs must be shared (using ReadWriteMany access mode)")))
		})
		It("should be allowed to migrate a mix of shared and non-shared disks", func() {

			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "mydisk",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
				},
				{
					Name: "mydisk1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "myvolume",
					VolumeSource: v1.VolumeSource{
						PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "testblock",
						}},
					},
				},
				{
					Name: "myvolume1",
					VolumeSource: v1.VolumeSource{
						Ephemeral: &v1.EphemeralVolumeSource{
							PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
								ClaimName: "testclaim",
							},
						},
					},
				},
			}

			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name: "myvolume",
					PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
						AccessModes: testBlockPvc.Spec.AccessModes,
						VolumeMode:  testBlockPvc.Spec.VolumeMode,
					},
				},
			}
			blockMigrate, err := controller.checkVolumesForMigration(vmi)
			Expect(blockMigrate).To(BeTrue())
			Expect(err).ToNot(HaveOccurred())
		})
		It("should be allowed to migrate a mix of non-shared and shared disks", func() {

			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "mydisk",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
				},
				{
					Name: "mydisk1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "myvolume1",
					VolumeSource: v1.VolumeSource{
						Ephemeral: &v1.EphemeralVolumeSource{
							PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
								ClaimName: "testclaim",
							},
						},
					},
				},
				{
					Name: "myvolume",
					VolumeSource: v1.VolumeSource{
						PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
							ClaimName: "testblock",
						}},
					},
				},
			}
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name: "myvolume",
					PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
						AccessModes: testBlockPvc.Spec.AccessModes,
						VolumeMode:  testBlockPvc.Spec.VolumeMode,
					},
				},
			}

			blockMigrate, err := controller.checkVolumesForMigration(vmi)
			Expect(blockMigrate).To(BeTrue())
			Expect(err).ToNot(HaveOccurred())
		})
		It("should be allowed to live-migrate shared HostDisks ", func() {
			_true := true
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "myvolume",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "myvolume",
					VolumeSource: v1.VolumeSource{
						HostDisk: &v1.HostDisk{
							Path:     "/var/run/kubevirt-private/vmi-disks/volume3/disk.img",
							Type:     v1.HostDiskExistsOrCreate,
							Capacity: resource.MustParse("1Gi"),
							Shared:   &_true,
						},
					},
				},
			}

			blockMigrate, err := controller.checkVolumesForMigration(vmi)
			Expect(blockMigrate).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
		})
		It("should not be allowed to live-migrate shared and non-shared HostDisks ", func() {
			_true := true
			_false := false
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "mydisk",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
				},
				{
					Name: "mydisk1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "myvolume",
					VolumeSource: v1.VolumeSource{
						HostDisk: &v1.HostDisk{
							Path:     "/var/run/kubevirt-private/vmi-disks/volume3/disk.img",
							Type:     v1.HostDiskExistsOrCreate,
							Capacity: resource.MustParse("1Gi"),
							Shared:   &_true,
						},
					},
				},
				{
					Name: "myvolume1",
					VolumeSource: v1.VolumeSource{
						HostDisk: &v1.HostDisk{
							Path:     "/var/run/kubevirt-private/vmi-disks/volume31/disk.img",
							Type:     v1.HostDiskExistsOrCreate,
							Capacity: resource.MustParse("1Gi"),
							Shared:   &_false,
						},
					},
				},
			}

			blockMigrate, err := controller.checkVolumesForMigration(vmi)
			Expect(blockMigrate).To(BeTrue())
			Expect(err).To(Equal(fmt.Errorf("cannot migrate VMI with non-shared HostDisk")))
		})
		DescribeTable("with a filesystem", func(volume libvmi.Option, accessMode k8sv1.PersistentVolumeAccessMode, migrated, expectBlockMigrate bool, expectedErr string) {
			statusOpts := []libvmistatus.Option{
				libvmistatus.WithVolumeStatus(v1.VolumeStatus{
					Name: "disk0",
					PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
						AccessModes: []k8sv1.PersistentVolumeAccessMode{accessMode},
						VolumeMode:  new(k8sv1.PersistentVolumeFilesystem),
					},
				}),
			}
			if migrated {
				statusOpts = append(statusOpts, libvmistatus.WithMigratedVolume(v1.StorageMigratedVolumeInfo{VolumeName: "disk0"}))
			}
			vmi := libvmi.New(volume, libvmistatus.WithStatus(libvmistatus.New(statusOpts...)))

			blockMigrate, err := controller.checkVolumesForMigration(vmi)
			Expect(blockMigrate).To(Equal(expectBlockMigrate))
			if expectedErr != "" {
				Expect(err).To(MatchError(expectedErr))
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("shared PVC should migrate without block migration",
				libvmi.WithPersistentVolumeClaim("disk0", "claim"), k8sv1.ReadWriteMany, false, false, ""),
			Entry("non-shared PVC should not migrate",
				libvmi.WithPersistentVolumeClaim("disk0", "claim"), k8sv1.ReadWriteOnce, false, true,
				"cannot migrate VMI: PVC claim is not shared, live migration requires that all PVCs must be shared (using ReadWriteMany access mode)"),
			Entry("non-shared migrated PVC should block migrate",
				libvmi.WithPersistentVolumeClaim("disk0", "claim"), k8sv1.ReadWriteOnce, true, true, ""),
			Entry("shared DV should migrate without block migration",
				libvmi.WithDataVolume("disk0", "dv"), k8sv1.ReadWriteMany, false, false, ""),
			Entry("non-shared DV should not migrate",
				libvmi.WithDataVolume("disk0", "dv"), k8sv1.ReadWriteOnce, false, true,
				"cannot migrate VMI: PVC dv is not shared, live migration requires that all PVCs must be shared (using ReadWriteMany access mode)"),
			Entry("non-shared migrated DV should block migrate",
				libvmi.WithDataVolume("disk0", "dv"), k8sv1.ReadWriteOnce, true, true, ""),
		)
		DescribeTable("with host model", func(hostCpuModel string) {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.CPU = &v1.CPU{Model: v1.CPUModeHostModel}

			controller.hostCpuModel = hostCpuModel

			err := controller.isHostModelMigratable(vmi)

			if hostCpuModel == "" {
				Expect(err).Should(HaveOccurred())
			} else {
				Expect(err).ShouldNot(HaveOccurred())
			}

		},
			Entry("exist migration should succeed", "Westmere"),
			Entry("don't exist migration should fail", ""),
		)

		Context("Filesystem Devices", func() {
			const errorMsg = "cannot migrate VMI: PVC %s is not shared, live migration requires that all PVCs must be shared (using ReadWriteMany access mode)"

			It("should not be allowed to live-migrate while the disks are on snapshot overlays", func() {
				vmi := libvmi.New()
				vmi.Status.Conditions = append(vmi.Status.Conditions, v1.VirtualMachineInstanceCondition{
					Type:   v1.VirtualMachineInstanceOverlaySnapshotActive,
					Status: k8sv1.ConditionTrue,
					Reason: v1.VirtualMachineInstanceReasonOverlaysReady,
				})

				condition, _ := controller.calculateLiveMigrationCondition(vmi)
				Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
				Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
				Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonSnapshotOverlaysNotMigratable))
			})

			It("should be allowed to live-migrate if the VMI uses virtiofs", func() {
				vmi := libvmi.New(withFilesystemDevice("VIRTIOFS"))

				condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
				Expect(isBlockMigration).To(BeFalse())
				Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
				Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
			})

			DescribeTable("using virtiofs and a", func(volumeType libvmi.Option, accessMode k8sv1.PersistentVolumeAccessMode, errorMsg string) {
				vmi := libvmi.New(volumeType, libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithVolumeStatus(
						v1.VolumeStatus{
							Name: "VIRTIOFS",
							PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
								AccessModes: []k8sv1.PersistentVolumeAccessMode{accessMode},
								VolumeMode:  pointer.P(k8sv1.PersistentVolumeFilesystem),
							},
						},
					),
				)))

				condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)

				if errorMsg != "" {
					Expect(isBlockMigration).To(BeTrue())
					Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
					Expect(condition.Message).To(ContainSubstring(errorMsg))
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
				} else {
					Expect(isBlockMigration).To(BeFalse())
					Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
					Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
				}
			},

				Entry("PVC with access mode ReadWriteOne", libvmi.WithFilesystemPVC("VIRTIOFS"),
					k8sv1.ReadWriteOnce, fmt.Sprintf(errorMsg, "VIRTIOFS")),
				Entry("PVC with access mode ReadOnlyMany", libvmi.WithFilesystemPVC("VIRTIOFS"),
					k8sv1.ReadOnlyMany, fmt.Sprintf(errorMsg, "VIRTIOFS")),
				Entry("PVC with access mode ReadWriteMany", libvmi.WithFilesystemPVC("VIRTIOFS"),
					k8sv1.ReadWriteMany, ""),
				Entry("DV with access mode ReadWriteMany", libvmi.WithFilesystemDV("VIRTIOFS"),
					k8sv1.ReadWriteMany, ""),
				Entry("DV with access mode ReadOnlyMany", libvmi.WithFilesystemDV("VIRTIOFS"),
					k8sv1.ReadOnlyMany, fmt.Sprintf(errorMsg, "VIRTIOFS")),
				Entry("DV with access mode ReadWriteOnce", libvmi.WithFilesystemDV("VIRTIOFS"),
					k8sv1.ReadWriteOnce, fmt.Sprintf(errorMsg, "VIRTIOFS")),
			)

			DescribeTable("sharing with virtiofs a", func(configVolume libvmi.Option) {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				configVolume(vmi)

				condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)

				Expect(isBlockMigration).To(BeFalse())
				Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
				Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
			},
				Entry("ConfigMap", libvmi.WithConfigMapFs("configmapTest", "configMapVolume")),
				Entry("Secret", libvmi.WithSecretFs("secretTest", "secretVolume")),
				Entry("ServiceAccount", libvmi.WithServiceAccountFs("serviceAccountTest", "serviceAccountVolume")),
				Entry("DownwardAPI", libvmi.WithDownwardAPIFs("serviceAccountTest")),
			)
		})

		It("should not be allowed to live-migrate if the VMI has non-migratable interface", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")

			strategy := v1.EvictionStrategyLiveMigrate
			vmi.Spec.EvictionStrategy = &strategy

			vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{*v1.DefaultBridgeNetworkInterface()}
			vmi.Spec.Networks = []v1.Network{*v1.DefaultPodNetwork()}

			conditionManager := virtcontroller.NewVirtualMachineInstanceConditionManager()
			controller.updateLiveMigrationConditions(vmi, conditionManager)

			testutils.ExpectEvent(recorder, "cannot migrate VMI which does not use masquerade or a migratable plugin to connect to the pod network")
		})

		Context("check migration support when using Host Devices", func() {
			envName := util.ResourceNameToEnvVar(v1.PCIResourcePrefix, "dev1")

			BeforeEach(func() {
				_ = os.Setenv(envName, "0000:81:01.0")
			})

			AfterEach(func() {
				_ = os.Unsetenv(envName)
			})

			It("should not be allowed to live-migrate if the VMI uses PCI host device", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.Spec.Domain.Devices.HostDevices = []v1.HostDevice{
					{
						Name:       "name1",
						DeviceName: "dev1",
					},
				}

				condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
				Expect(isBlockMigration).To(BeFalse())
				Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
				Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
				Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonHostDeviceNotMigratable))
			})

			Context("with GPU", func() {
				BeforeEach(func() {
					envName := util.ResourceNameToEnvVar(v1.PCIResourcePrefix, "dev1")
					_ = os.Setenv(envName, "0000:81:01.0")
					envName2 := util.ResourceNameToEnvVar(v1.PCIResourcePrefix, "nvidia.com/gpu")
					_ = os.Setenv(envName2, "0000:81:02.0")
				})

				AfterEach(func() {
					envName := util.ResourceNameToEnvVar(v1.PCIResourcePrefix, "dev1")
					_ = os.Unsetenv(envName)
					envName2 := util.ResourceNameToEnvVar(v1.PCIResourcePrefix, "nvidia.com/gpu")
					_ = os.Unsetenv(envName2)
				})

				It("should respect the vgpu live migration feature gate", func() {
					vmi := clientgoapi.NewMinimalVMI("testvmi")
					vmi.Spec.Domain.Devices.GPUs = []v1.GPU{
						{
							Name:       "m10",
							DeviceName: "nvidia.com/GRID_M10-2B",
						},
					}
					permittedHostDevs := &v1.PermittedHostDevices{
						MediatedDevices: []v1.MediatedHostDevice{
							{
								MDEVNameSelector:         "GRID M10-2B",
								ResourceName:             "nvidia.com/GRID_M10-2B",
								ExternalResourceProvider: false,
							},
						},
					}

					config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
						DeveloperConfiguration: &v1.DeveloperConfiguration{
							FeatureGates: []string{},
						},
						PermittedHostDevices: permittedHostDevs,
					})
					controller.clusterConfig = config

					condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
					Expect(isBlockMigration).To(BeFalse())
					Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonHostDeviceNotMigratable))
					Expect(condition.Message).To(Equal("VMI specifies a GPU but feature gate " + featuregate.MDevVGPULiveMigration + " is not enabled"))

					config, _, _ = testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
						DeveloperConfiguration: &v1.DeveloperConfiguration{
							FeatureGates: []string{featuregate.MDevVGPULiveMigration},
						},
						PermittedHostDevices: permittedHostDevs,
					})
					controller.clusterConfig = config

					condition, isBlockMigration = controller.calculateLiveMigrationCondition(vmi)
					Expect(isBlockMigration).To(BeFalse())
					Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
					Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
				})

				It("should not be allowed to live-migrate if the VMI uses generic PCI Host Device", func() {
					vmi := clientgoapi.NewMinimalVMI("testvmi")
					vmi.Spec.Domain.Devices.HostDevices = []v1.HostDevice{
						{
							Name:       "nic1",
							DeviceName: "intel.com/e810",
						},
					}

					config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
						DeveloperConfiguration: &v1.DeveloperConfiguration{
							FeatureGates: []string{featuregate.MDevVGPULiveMigration},
						},
						PermittedHostDevices: &v1.PermittedHostDevices{
							PciHostDevices: []v1.PciHostDevice{
								{
									PCIVendorSelector:        "0000:0000",
									ResourceName:             "intel.com/e810",
									ExternalResourceProvider: false,
								},
							},
						},
					})
					controller.clusterConfig = config

					condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
					Expect(isBlockMigration).To(BeFalse())
					Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonHostDeviceNotMigratable))
					Expect(condition.Message).To(Equal("VMI specifies non-migratable generic PCI host device"))
				})

				It("should not be allowed to live-migrate if the VMI uses passthrough PCI GPU", func() {
					vmi := clientgoapi.NewMinimalVMI("testvmi")
					vmi.Spec.Domain.Devices.GPUs = []v1.GPU{
						{
							Name:       "m10",
							DeviceName: "nvidia.com/M10",
						},
					}

					config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
						DeveloperConfiguration: &v1.DeveloperConfiguration{
							FeatureGates: []string{featuregate.MDevVGPULiveMigration},
						},
						PermittedHostDevices: &v1.PermittedHostDevices{
							PciHostDevices: []v1.PciHostDevice{
								{
									PCIVendorSelector:        "10de:13bd",
									ResourceName:             "nvidia.com/M10",
									ExternalResourceProvider: false,
								},
							},
						},
					})
					controller.clusterConfig = config

					condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
					Expect(isBlockMigration).To(BeFalse())
					Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonHostDeviceNotMigratable))
					Expect(condition.Message).To(Equal("VMI specifies non-migratable GPU device"))
				})

				It("should not be allowed to live-migrate if the VMI uses multiple vGPUs", func() {
					vmi := clientgoapi.NewMinimalVMI("testvmi")
					vmi.Spec.Domain.Devices.GPUs = []v1.GPU{
						{
							Name:       "name1",
							DeviceName: "nvidia.com/gpu",
						},
						{
							Name:       "name2",
							DeviceName: "nvidia.com/gpu",
						},
					}

					config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
						DeveloperConfiguration: &v1.DeveloperConfiguration{
							FeatureGates: []string{featuregate.MDevVGPULiveMigration},
						},
					})
					controller.clusterConfig = config

					condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
					Expect(isBlockMigration).To(BeFalse())
					Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
					Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
					Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonHostDeviceNotMigratable))
					Expect(condition.Message).To(Equal("VMI specifies too many GPUs"))
				})
			})
		})

		It("should not be allowed to live-migrate if the VMI uses SEV", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.LaunchSecurity = &v1.LaunchSecurity{
				SEV: &v1.SEV{},
			}

			condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
			Expect(isBlockMigration).To(BeFalse())
			Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
			Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
			Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonSEVNotMigratable))
		})

		It("should not be allowed to live-migrate if the VMI uses Secure Execution", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.LaunchSecurity = &v1.LaunchSecurity{}
			vmi.Spec.Architecture = "s390x"

			condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
			Expect(isBlockMigration).To(BeFalse())
			Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
			Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
			Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonSecureExecutionNotMigratable))
		})

		enableCPUDRAGate := func() {
			config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
				DeveloperConfiguration: &v1.DeveloperConfiguration{
					FeatureGates: []string{featuregate.CPUsWithDRAGate},
				},
			})
			controller.clusterConfig = config
		}

		It("should not be allowed to live-migrate if the VMI takes its CPUs from DRA", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.CPU = &v1.CPU{Cores: 2, DedicatedCPUPlacement: true}
			enableCPUDRAGate()

			condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
			Expect(isBlockMigration).To(BeFalse())
			Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
			Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
			Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonCPUDRANotMigratable))

			storageCondition := controller.calculateLiveStorageMigrationCondition(vmi)
			Expect(storageCondition.Status).To(Equal(k8sv1.ConditionFalse))
			Expect(storageCondition.Message).To(ContainSubstring(cpuDRANotMigratableMessage))
		})

		It("should be allowed to live-migrate a dedicated CPU VMI while the CPU DRA gate is off", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.CPU = &v1.CPU{Cores: 2, DedicatedCPUPlacement: true}

			condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
			Expect(isBlockMigration).To(BeFalse())
			Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
			Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
			Expect(controller.calculateLiveStorageMigrationCondition(vmi).Status).To(Equal(k8sv1.ConditionTrue))
		})

		It("should be allowed to live-migrate a shared CPU VMI while the CPU DRA gate is on", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.CPU = &v1.CPU{Cores: 2}
			enableCPUDRAGate()

			condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
			Expect(isBlockMigration).To(BeFalse())
			Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
			Expect(controller.calculateLiveStorageMigrationCondition(vmi).Status).To(Equal(k8sv1.ConditionTrue))
		})

		It("should be allowed to live-migrate a NUMA passthrough VMI that predates the CPU DRA gate", func() {
			// virt-api rejects this combination while the gate is on, so it only arises for a VMI
			// created before the gate was turned on. CPUsFromDRA excludes NUMA
			// passthrough, so such a VMI keeps kubelet pinning its CPUs and CPU DRA must not block
			// its migration.
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.CPU = &v1.CPU{
				Cores:                 2,
				DedicatedCPUPlacement: true,
				NUMA:                  &v1.NUMA{GuestMappingPassthrough: &v1.NUMAGuestMappingPassthrough{}},
			}
			enableCPUDRAGate()

			condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
			Expect(isBlockMigration).To(BeFalse())
			Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
			Expect(controller.calculateLiveStorageMigrationCondition(vmi).Status).To(Equal(k8sv1.ConditionTrue))
		})

		It("should not be allowed to live-migrate if the VMI uses TDX", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.LaunchSecurity = &v1.LaunchSecurity{
				TDX: &v1.TDX{},
			}

			condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
			Expect(isBlockMigration).To(BeFalse())
			Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
			Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
			Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonTDXNotMigratable))
		})

		It("should be allowed to live-migrate if the VMI uses SCSI persistent reservation", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")

			vmi.Spec.Domain.Devices.Disks = append(vmi.Spec.Domain.Devices.Disks,
				v1.Disk{
					Name: "scsi0",
					DiskDevice: v1.DiskDevice{
						LUN: &v1.LunTarget{
							Bus:         "scsi",
							Reservation: true,
						},
					},
				})
			condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
			Expect(isBlockMigration).To(BeFalse())
			Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
			Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
		})

		It("should not be allowed to storage-migrate if the VMI uses SCSI persistent reservation", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")

			vmi.Spec.Domain.Devices.Disks = append(vmi.Spec.Domain.Devices.Disks,
				v1.Disk{
					Name: "scsi0",
					DiskDevice: v1.DiskDevice{
						LUN: &v1.LunTarget{
							Bus:         "scsi",
							Reservation: true,
						},
					},
				})
			condition := controller.calculateLiveStorageMigrationCondition(vmi)
			Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsStorageLiveMigratable))
			Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
			Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonNotMigratable))
			Expect(condition.Message).To(ContainSubstring("SCSI persistent reservation"))
		})

		Context("with a declarative VirtualMachineState", func() {
			vmiWithVMState := func(template *k8sv1.PersistentVolumeClaimTemplate, accessModes ...k8sv1.PersistentVolumeAccessMode) *v1.VirtualMachineInstance {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.Spec.VirtualMachineState = &v1.VirtualMachineStateSpec{
					Source:              &v1.VirtualMachineStateSource{Name: "vmstate-pvc"},
					VolumeClaimTemplate: template,
				}
				if len(accessModes) > 0 {
					vmi.Status.VirtualMachineStateVolume = &v1.VolumeStatus{
						PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{AccessModes: accessModes},
					}
				}
				return vmi
			}

			It("should not be allowed to live-migrate an RWO VirtualMachineState PVC referenced through source only", func() {
				vmi := vmiWithVMState(nil, k8sv1.ReadWriteOnce)

				condition, isBlockMigration := controller.calculateLiveMigrationCondition(vmi)
				Expect(isBlockMigration).To(BeFalse())
				Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
				Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
				Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonVirtualMachineStateNotMigratable))
			})

			It("should not be allowed to live-migrate while the VirtualMachineState access mode is unknown", func() {
				vmi := vmiWithVMState(nil)

				condition, _ := controller.calculateLiveMigrationCondition(vmi)
				Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
				Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
				Expect(condition.Reason).To(Equal(v1.VirtualMachineInstanceReasonVirtualMachineStateNotMigratable))
			})

			It("should be allowed to live-migrate a RWX VirtualMachineState PVC referenced through source only", func() {
				vmi := vmiWithVMState(nil, k8sv1.ReadWriteMany)

				condition, _ := controller.calculateLiveMigrationCondition(vmi)
				Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
				Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
			})

			It("should be allowed to live-migrate an RWO VirtualMachineState PVC backed by a volumeClaimTemplate", func() {
				vmi := vmiWithVMState(&k8sv1.PersistentVolumeClaimTemplate{}, k8sv1.ReadWriteOnce)

				condition, _ := controller.calculateLiveMigrationCondition(vmi)
				Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
				Expect(condition.Status).To(Equal(k8sv1.ConditionTrue))
			})

			It("should not be allowed to storage-migrate an RWO VirtualMachineState PVC referenced through source only", func() {
				vmi := vmiWithVMState(nil, k8sv1.ReadWriteOnce)

				condition := controller.calculateLiveStorageMigrationCondition(vmi)
				Expect(condition.Type).To(Equal(v1.VirtualMachineInstanceIsStorageLiveMigratable))
				Expect(condition.Status).To(Equal(k8sv1.ConditionFalse))
				Expect(condition.Message).To(ContainSubstring("VirtualMachineState"))
			})
		})

		Context("with network configuration", func() {
			It("should block migration for bridge binding assigned to the pod network", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")

				vmi.Spec.Networks = []v1.Network{
					{
						Name:          interfaceName,
						NetworkSource: v1.NetworkSource{Pod: &v1.PodNetwork{}},
					},
				}
				vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{
					{
						Name: interfaceName,
						InterfaceBindingMethod: v1.InterfaceBindingMethod{
							Bridge: &v1.InterfaceBridge{},
						},
					},
				}

				err := controller.checkNetworkInterfacesForMigration(vmi)
				Expect(err).To(HaveOccurred())
			})

			It("should not block migration for masquerade binding assigned to the pod network", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")

				vmi.Spec.Networks = []v1.Network{
					{
						Name:          interfaceName,
						NetworkSource: v1.NetworkSource{Pod: &v1.PodNetwork{}},
					},
				}
				vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{
					{
						Name: interfaceName,
						InterfaceBindingMethod: v1.InterfaceBindingMethod{
							Masquerade: &v1.InterfaceMasquerade{},
						},
					},
				}

				err := controller.checkNetworkInterfacesForMigration(vmi)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should not block migration for bridge binding assigned to a multus network", func() {
				vmi := clientgoapi.NewMinimalVMI("testvmi")
				interfaceName := "interfaceName"

				vmi.Spec.Networks = []v1.Network{
					{
						Name:          interfaceName,
						NetworkSource: v1.NetworkSource{Multus: &v1.MultusNetwork{}},
					},
				}
				vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{
					{
						Name: interfaceName,
						InterfaceBindingMethod: v1.InterfaceBindingMethod{
							Bridge: &v1.InterfaceBridge{},
						},
					},
				}

				err := controller.checkNetworkInterfacesForMigration(vmi)
				Expect(err).ToNot(HaveOccurred())
			})
		})

		Context("check right migration mode is used when using container disk volume with", func() {
			const volumeAndDiskName = "volume-disk-name"

			getCDRomDisk := func(isReadOnly *bool) v1.Disk {
				return v1.Disk{Name: volumeAndDiskName, DiskDevice: v1.DiskDevice{CDRom: &v1.CDRomTarget{ReadOnly: isReadOnly}}}
			}

			getContainerDiskVolume := func() v1.Volume {
				return v1.Volume{Name: volumeAndDiskName, VolumeSource: v1.VolumeSource{ContainerDisk: &v1.ContainerDiskSource{}}}
			}

			DescribeTable("using", func(disk v1.Disk, volume v1.Volume, migrationMethod v1.VirtualMachineInstanceMigrationMethod) {
				migrationMethodExpected := fmt.Sprintf("Migration method is expected to be %s", migrationMethod)

				vmi := clientgoapi.NewMinimalVMI("testvmi")
				vmi.Spec.Domain.Devices.Disks = []v1.Disk{disk}
				vmi.Spec.Volumes = []v1.Volume{volume}

				isBlockMigration, err := controller.checkVolumesForMigration(vmi)
				Expect(err).ShouldNot(HaveOccurred())
				switch migrationMethod {
				case v1.BlockMigration:
					Expect(isBlockMigration).To(BeTrue(), migrationMethodExpected)
				case v1.LiveMigration:
					Expect(isBlockMigration).To(BeFalse(), migrationMethodExpected)
				default:
					Expect(true).To(BeFalse(), "Shouldn't reach here - BlockMigration and LiveMigration are the only migration methods supported")
				}
			},
				Entry("CDROM", getCDRomDisk(nil), getContainerDiskVolume(), v1.LiveMigration),
				Entry("CDROM with read-only=true", getCDRomDisk(new(true)), getContainerDiskVolume(), v1.LiveMigration),
				Entry("CDROM with read-only=false", getCDRomDisk(new(false)), getContainerDiskVolume(), v1.BlockMigration),
			)
		})

		It("HyperV reenlightenment shouldn't be migratable when tsc frequency is missing", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.Features = &v1.Features{Hyperv: &v1.FeatureHyperv{Reenlightenment: &v1.FeatureState{Enabled: new(true)}}}
			vmi.Status.TopologyHints = nil

			cond, _ := controller.calculateLiveMigrationCondition(vmi)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
			Expect(cond.Status).To(Equal(k8sv1.ConditionFalse))
		})

		It("HyperV passthrough shouldn't be migratable", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.Domain.Features = &v1.Features{HypervPassthrough: &v1.HyperVPassthrough{Enabled: new(true)}}

			cond, _ := controller.calculateLiveMigrationCondition(vmi)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
			Expect(cond.Status).To(Equal(k8sv1.ConditionFalse))
			Expect(cond.Reason).To(Equal(v1.VirtualMachineInstanceReasonHypervPassthroughNotMigratable))
		})

		It("VMI with utility volumes should remain migratable", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.Spec.UtilityVolumes = []v1.UtilityVolume{
				{
					Name: "test-utility-volume",
					PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "test-pvc",
					},
				},
			}

			cond, _ := controller.calculateLiveMigrationCondition(vmi)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Type).To(Equal(v1.VirtualMachineInstanceIsMigratable))
			Expect(cond.Status).To(Equal(k8sv1.ConditionTrue))
		})

	})

	Context("VirtualMachineInstance network status", func() {
		var (
			vmi    *v1.VirtualMachineInstance
			domain *api.Domain
		)

		BeforeEach(func() {
			const vmiName = "testvmi"
			vmi = clientgoapi.NewMinimalVMI(vmiName)
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled

			vmi.Status.Interfaces = make([]v1.VirtualMachineInstanceNetworkInterface, 0)

			domain = api.NewMinimalDomainWithUUID(vmiName, vmiTestUUID)
			domain.Status.Status = api.Running

			addVMI(vmi, domain)

			domain.Status.Interfaces = append(domain.Status.Interfaces, api.InterfaceStatus{
				Mac:           "01:00:00:00:00:10",
				Ip:            "10.10.10.10",
				IPs:           []string{"10.10.10.10", "1::1/128"},
				InterfaceName: "nic0",
			})
		})

		It("should report interfaces status", func() {
			sanityExecute()

			testutils.ExpectEvent(recorder, VMIStarted)
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Interfaces).To(ConsistOf(v1.VirtualMachineInstanceNetworkInterface{
				IP:            domain.Status.Interfaces[0].Ip,
				MAC:           domain.Status.Interfaces[0].Mac,
				IPs:           domain.Status.Interfaces[0].IPs,
				InterfaceName: domain.Status.Interfaces[0].InterfaceName,
			}))
		})
	})

	Context("VirtualMachineInstance controller gets informed about changes in a Domain", func() {
		It("should update Guest OS Information in VMI status", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled

			const (
				guestOSId            = "fedora"
				guestOSName          = "Fedora Linux"
				guestOSPrettyName    = "Fedora Linux 35 (Cloud Edition)"
				guestOSVersion       = "35 (Cloud Edition)"
				guestOSVersionId     = "35"
				guestOSMachine       = "x86_64"
				guestOSKernelRelease = "5.14.10-300.fc35.x86_64"
				guestOSKernelVersion = "#1 SMP Thu Oct 7 20:48:44 UTC 2021"
			)

			vmi.Status.GuestOSInfo = v1.VirtualMachineInstanceGuestOSInfo{}

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running

			domain.Status.OSInfo = api.GuestOSInfo{
				Id:            guestOSId,
				Name:          guestOSName,
				PrettyName:    guestOSPrettyName,
				Version:       guestOSVersion,
				VersionId:     guestOSVersionId,
				Machine:       guestOSMachine,
				KernelRelease: guestOSKernelRelease,
				KernelVersion: guestOSKernelVersion,
			}

			addVMI(vmi, domain)

			sanityExecute()

			testutils.ExpectEvent(recorder, VMIStarted)
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.GuestOSInfo.ID).To(Equal(domain.Status.OSInfo.Id))
			Expect(updatedVMI.Status.GuestOSInfo.Name).To(Equal(domain.Status.OSInfo.Name))
			Expect(updatedVMI.Status.GuestOSInfo.PrettyName).To(Equal(domain.Status.OSInfo.PrettyName))
			Expect(updatedVMI.Status.GuestOSInfo.Version).To(Equal(domain.Status.OSInfo.Version))
			Expect(updatedVMI.Status.GuestOSInfo.VersionID).To(Equal(domain.Status.OSInfo.VersionId))
			Expect(updatedVMI.Status.GuestOSInfo.Machine).To(Equal(domain.Status.OSInfo.Machine))
			Expect(updatedVMI.Status.GuestOSInfo.KernelRelease).To(Equal(domain.Status.OSInfo.KernelRelease))
			Expect(updatedVMI.Status.GuestOSInfo.KernelVersion).To(Equal(domain.Status.OSInfo.KernelVersion))
		})

		It("should update Guest FSFreeze Status in VMI status if fs frozen", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled
			guestFSFreeezeStatus := "frozen"

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running

			domain.Status.FSFreezeStatus = api.FSFreeze{Status: guestFSFreeezeStatus}

			addVMI(vmi, domain)

			sanityExecute()

			testutils.ExpectEvent(recorder, VMIStarted)
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.FSFreezeStatus).To(Equal(guestFSFreeezeStatus))
		})

		It("should not show Guest FSFreeze Status in VMI status if fs not frozen", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Scheduled
			guestFSFreeezeStatus := api.FSThawed

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running

			domain.Status.FSFreezeStatus = api.FSFreeze{Status: guestFSFreeezeStatus}

			addVMI(vmi, domain)

			sanityExecute()

			testutils.ExpectEvent(recorder, VMIStarted)
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.FSFreezeStatus).To(BeEmpty())
		})

		It("should update Memory information in VMI status", func() {
			initialMemory := resource.MustParse("128Ki")
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi.Status.Memory = &v1.MemoryStatus{
				GuestAtBoot:  &initialMemory,
				GuestCurrent: &initialMemory,
			}

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			domain.Spec.CurrentMemory = &api.Memory{
				Value: 512,
				Unit:  "KiB",
			}

			addVMI(vmi, domain)

			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any())
			mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil)
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()

			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Memory.GuestCurrent).To(Equal(new(resource.MustParse("512Ki"))))
		})
	})

	Context("VirtualMachineInstance controller gets informed about disk information", func() {
		It("should update existing volume status with target", func() {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running

			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name:  "permvolume",
					Phase: v1.VolumeReady,
				},
				{
					Name:  "hpvolume",
					Phase: v1.VolumeReady,
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "pod",
						AttachPodUID:  "abcd",
					},
				},
			}

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running

			domain.Spec.Devices.Disks = []api.Disk{
				{
					Device: "disk",
					Type:   "file",
					Source: api.DiskSource{
						File: "/var/run/kubevirt-private/vmi-disks/permvolume1/disk.img",
					},
					Target: api.DiskTarget{
						Bus:    v1.DiskBusVirtio,
						Device: "vda",
					},
					Driver: &api.DiskDriver{
						Cache: "none",
						Name:  "qemu",
						Type:  "raw",
					},
					Alias: api.NewUserDefinedAlias("permvolume"),
				},
				{
					Device: "disk",
					Type:   "file",
					Source: api.DiskSource{
						File: filepath.Join(v1.HotplugDiskDir, "hpvolume1/disk.img"),
					},
					Target: api.DiskTarget{
						Bus:    v1.DiskBusSCSI,
						Device: "sda",
					},
					Driver: &api.DiskDriver{
						Cache: "none",
						Name:  "qemu",
						Type:  "raw",
					},
					Alias: api.NewUserDefinedAlias("hpvolume"),
					Address: &api.Address{
						Type:       "drive",
						Bus:        "0",
						Controller: "0",
						Unit:       "0",
					},
				},
			}

			addVMI(vmi, domain)

			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any())
			mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil)
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()

			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.VolumeStatus).To(HaveLen(2))
			Expect(updatedVMI.Status.VolumeStatus).To(ConsistOf(
				MatchFields(IgnoreExtras, Fields{
					"Name":   Equal("hpvolume"),
					"Target": Equal("sda")},
				),
				MatchFields(IgnoreExtras, Fields{
					"Name":   Equal("permvolume"),
					"Target": Equal("vda")},
				),
			))
		})
	})

	Context("on post-copy migration failure", func() {
		It("should fail the VMI", func() {
			By("Creating a migrating VMI with a domain in failed post-copy migration state")
			vmi := libvmi.New(libvmi.WithUID(vmiTestUUID), libvmi.WithNamespace("default"), libvmi.WithName("testvmi"))
			now := metav1.Time{Time: time.Unix(time.Now().UTC().Unix(), 0)}
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode:                     "abc",
				TargetNodeAddress:              "127.0.0.1:12345",
				SourceNode:                     host,
				MigrationUID:                   "123",
				TargetNodeDomainDetected:       true,
				TargetNodeDomainReadyTimestamp: &now,
			}
			vmi.Spec.Hostname = host
			vmi.Status.Phase = v1.Running
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Paused
			domain.Status.Reason = api.ReasonPausedPostcopyFailed
			addVMI(vmi, domain)

			By("Executing the controller")
			client.EXPECT().KillVirtualMachine(gomock.Any())
			sanityExecute()
			expectEvent("VirtualMachineInstance stopping", true)
			expectEvent("VMI is irrecoverable due to failed post-copy migration", true)
			expectEvent("The VirtualMachineInstance crashed", true)

			By("Ensuring the VMI is now failed")
			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.Phase).To(Equal(v1.Failed))
		})
	})

	Context("on taking a VMI back from the migration source controller", func() {
		It("should stop the source migration proxy once the migration is done", func() {
			proxy := &stubProxyCleaner{}
			controller.migrationProxy = proxy

			By("Creating a source VMI whose migration failed, so the guest keeps running here")
			vmi := libvmi.New(libvmi.WithUID(vmiTestUUID), libvmi.WithNamespace(metav1.NamespaceDefault), libvmi.WithName("testvmi"))
			vmi.Status.Phase = v1.Running
			vmi.Status.NodeName = host
			vmi.Labels = map[string]string{v1.NodeNameLabel: host}
			now := metav1.Now()
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				SourceNode:     host,
				TargetNode:     "othernode",
				MigrationUID:   "123",
				StartTimestamp: &now,
				EndTimestamp:   &now,
				Failed:         true,
				Completed:      true,
			}

			// An Unknown domain makes sync() return straight away: the hand-back is what
			// this spec is about, not what the VM controller does afterwards.
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Unknown
			addVMI(vmi, domain)

			Expect(migrationRole(vmi, true, domain, host)).To(Equal(roleVM),
				"sanity: a finished migration belongs to the vm controller again")

			sanityExecute()

			Expect(proxy.stoppedSources).To(ConsistOf(string(vmiTestUUID)),
				"nothing else stops the source proxy while the guest keeps running here")
		})
	})

	Context("on VM stop / VMI delete during migration", func() {
		It("should kill the VM", func() {
			By("Creating a migrating VMI with a domain in failed post-copy migration state")
			now := metav1.Now()
			vmi := libvmi.New(
				libvmi.WithUID(vmiTestUUID),
				libvmi.WithNamespace("default"),
				libvmi.WithName("testvmi"),
				libvmi.WithHostname(host),
				libvmistatus.WithStatus(
					libvmistatus.New(
						libvmistatus.WithPhase(v1.Running),
						libvmistatus.WithMigrationState(
							v1.VirtualMachineInstanceMigrationState{
								TargetNode:                     "abc",
								TargetNodeAddress:              "127.0.0.1:12345",
								SourceNode:                     host,
								MigrationUID:                   "123",
								TargetNodeDomainDetected:       true,
								TargetNodeDomainReadyTimestamp: &now,
								StartTimestamp:                 &now,
							},
						),
					),
				),
			)
			vmi.DeletionTimestamp = &now
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			domain.Status.Reason = api.ReasonUnknown
			addVMI(vmi, domain)

			By("Executing the controller")
			client.EXPECT().KillVirtualMachine(gomock.Any())
			sanityExecute()
			expectEvent("VirtualMachineInstance stopping", true)
		})
	})

	Context("decentralized live migration source ghost-record cleanup", func() {
		// A decentralized source stays IsMigrationSource()==true forever (TargetState is
		// never cleared), so the source ghost record must be cleaned once the VMI is final -
		// for BOTH terminal phases (Succeeded and Failed), since MigrationSourceController
		// never deletes it. Otherwise a same-name/new-UID receiver fails to register with
		// "differing UID".
		DescribeTable("cleans up the source ghost record so a same-name receiver can start", func(finalPhase v1.VirtualMachineInstancePhase) {
			const (
				vmiName  = "testvmi"
				vmiNs    = metav1.NamespaceDefault
				ghostKey = vmiNs + "/" + vmiName
			)
			sourceUID := vmiTestUUID
			receiverUID := uuid.NewUUID()
			receiverSocket := cmdclient.SocketFilePathOnHost(string(receiverUID))

			start := metav1.NewTime(time.Now().Add(-2 * time.Minute))
			targetSyncAddr := "10.0.0.2:1234"
			targetNodeAddr := "10.0.0.2"
			migrationUID := types.UID("mig-uid-1234")

			// TargetState's Sync/Node addresses keep IsMigrationSource() true forever; an
			// EndTimestamp flips the migration from "in progress" to "completed".
			// An ended migration is always a terminal one: failPostMigration and the
			// target's finalization set EndTimestamp together with Completed/Failed.
			decentralizedMigrationState := func(end *metav1.Time) *v1.VirtualMachineInstanceMigrationState {
				return &v1.VirtualMachineInstanceMigrationState{
					StartTimestamp: &start,
					EndTimestamp:   end,
					Completed:      end != nil,
					Failed:         end != nil && finalPhase == v1.Failed,
					SourceNode:     host,
					MigrationUID:   migrationUID,
					SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
						VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
							Node:         host,
							MigrationUID: migrationUID,
						},
					},
					TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
						VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
							Node:         "targetnode",
							MigrationUID: migrationUID,
							SyncAddress:  &targetSyncAddr,
						},
						NodeAddress: &targetNodeAddr,
					},
				}
			}

			// Model the record the source virt-launcher added on start (GetLauncherClient).
			By("Planting the SOURCE ghost record, as the source virt-launcher would have")
			Expect(ghostRecordStore.Add(vmiNs, vmiName, sockFile, sourceUID)).To(Succeed())
			Expect(ghostRecordStore.Exists(vmiNs, vmiName)).To(BeTrue(),
				"sanity: the source ghost record must exist before we reconcile")

			// --- STEP 1: source Running, migration in progress --------------------
			// execute() early-returns on isMigrationInProgress, so the record is untouched.
			By("Reconciling the running source while the migration is in progress")
			vmi := libvmi.New(
				libvmi.WithUID(sourceUID),
				libvmi.WithNamespace(vmiNs),
				libvmi.WithName(vmiName),
				libvmistatus.WithStatus(
					libvmistatus.New(
						libvmistatus.WithPhase(v1.Running),
						libvmistatus.WithNodeName(host),
						libvmistatus.WithMigrationState(*decentralizedMigrationState(nil)),
					),
				),
			)
			Expect(vmi.IsMigrationSource()).To(BeTrue(), "sanity: VMI must look like a decentralized migration source")

			domain := api.NewMinimalDomainWithUUID(vmiName, sourceUID)
			domain.SetState(api.Running, api.ReasonUser)
			addVMI(vmi, domain)

			sanityExecute()
			Expect(ghostRecordStore.Exists(vmiNs, vmiName)).To(BeTrue(),
				"a migration in progress must not disturb the source ghost record")

			// --- STEP 2: guest migrates away; source domain is UNDEFINED ----------
			// The domain is gone before the final VMI is reconciled, so the pre-fix domain-based cleanup branch never fires.
			By("Tearing down the source domain (UNDEFINED) after the guest migrated away")
			Expect(controller.domainStore.Delete(domain)).To(Succeed())

			By("Marking the source VMI final while it stays a decentralized source")
			end := metav1.NewTime(time.Now().Add(-1 * time.Minute))
			vmi.Status.Phase = finalPhase
			vmi.Status.MigrationState = decentralizedMigrationState(&end)
			Expect(vmi.IsFinal()).To(BeTrue(), "sanity: source VMI must be in a final phase")
			Expect(vmi.IsMigrationSource()).To(BeTrue(), "sanity: a decentralized source stays IsMigrationSource forever")
			Expect(controller.vmiStore.Update(vmi)).To(Succeed())
			_, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(vmiNs).Update(context.TODO(), vmi, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())
			key, err := virtcontroller.KeyFunc(vmi)
			Expect(err).ToNot(HaveOccurred())
			controller.queue.Add(key)

			// Expect the cleanup calls
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil).AnyTimes()
			client.EXPECT().DeleteDomain(gomock.Any()).Return(nil).AnyTimes()

			By("Reconciling the final source after its domain is gone (post-UNDEFINED)")
			sanityExecuteNoDomain()

			// --- STEP 3: the same-name / new-UID receiver tries to register -------
			leaked := ghostRecordStore.Exists(vmiNs, vmiName)
			addErr := ghostRecordStore.Add(vmiNs, vmiName, receiverSocket, receiverUID)

			Expect(addErr).ToNot(HaveOccurred(),
				"the same-name / new-UID receiver must be able to register its ghost record; "+
					"pre-fix this fails with \"differing UID\" because the source record leaked at "+ghostKey)
			Expect(leaked).To(BeFalse(),
				"the source ghost record ("+ghostKey+") must be cleaned once the migration-source VMI is final; "+
					"it survives today because execute() early-returns on vmi.IsMigrationSource() before sync()")

			// The cleanup deletion emits this event (consumed in AfterEach).
			testutils.ExpectEvent(recorder, VMISignalDeletion)
		},
			Entry("when the migration source succeeded", v1.Succeeded),
			Entry("when the migration source failed", v1.Failed),
		)
	})

	Context("orphaned ghost record with no VMI", func() {
		It("reports and counts an orphaned ghost record removed through sync", func() {
			Expect(ghostRecordStore.Add(
				metav1.NamespaceDefault, "testvmi", sockFile, vmiTestUUID)).To(Succeed())
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, GhostRecordStore: ghostRecordStore}
			controller.queue.Add(metav1.NamespaceDefault + "/testvmi")
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecuteNoDomain()

			Expect(ghostRecordStore.Exists(metav1.NamespaceDefault, "testvmi")).To(BeFalse())
			testutils.ExpectEvent(recorder, k8sv1.EventTypeNormal+" "+staleVMIIncarnationCleanedReason)
			expectStaleReconciliationCounts(1, 0)
		})

		It("reports and counts an orphaned ghost record cleanup failure", func() {
			Expect(ghostRecordStore.Add(
				metav1.NamespaceDefault, "testvmi", sockFile, vmiTestUUID)).To(Succeed())
			controller.launcherClients = &launcherclients.MockLauncherClientManager{
				Initialized:              true,
				CloseLauncherClientError: fmt.Errorf("checkpoint delete failed"),
				GhostRecordStore:         ghostRecordStore,
			}
			controller.queue.Add(metav1.NamespaceDefault + "/testvmi")
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()

			Expect(ghostRecordStore.Exists(metav1.NamespaceDefault, "testvmi")).To(BeTrue())
			testutils.ExpectEvent(recorder, k8sv1.EventTypeWarning+" "+staleVMIIncarnationCleanupFailedReason)
			testutils.ExpectEvent(recorder, v1.SyncFailed.String())
			expectStaleReconciliationCounts(0, 1)
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
		})

		DescribeTable("does not account for another UID's ghost record",
			func(reason api.StateChangeReason, removeRecord, failCleanup bool) {
				otherUID := uuid.NewUUID()
				Expect(ghostRecordStore.Add(
					metav1.NamespaceDefault, "testvmi", sockFile, otherUID)).To(Succeed())
				controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, GhostRecordStore: ghostRecordStore}
				domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.SetState(api.Shutoff, reason)
				addDomain(domain)
				mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).DoAndReturn(
					func(vmi *v1.VirtualMachineInstance, _ cgroup.Manager) error {
						if removeRecord {
							// Model the other controller removing its own record during our cleanup.
							Expect(ghostRecordStore.DeleteIfUID(
								vmi.Namespace, vmi.Name, otherUID)).To(Succeed())
						}
						if failCleanup {
							return fmt.Errorf("unmount failed")
						}
						return nil
					})

				if failCleanup {
					sanityExecute()
					Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
					if reason != api.ReasonMigrated {
						testutils.ExpectEvent(recorder, v1.SyncFailed.String())
					}
				} else {
					sanityExecuteNoDomain()
				}

				Expect(ghostRecordStore.Exists(domain.Namespace, domain.Name)).To(Equal(!removeRecord))
				expectStaleReconciliationCounts(0, 0)
				Expect(recorder.Events).To(BeEmpty())
			},
			Entry("sync succeeds while the other record remains", api.ReasonUnknown, false, false),
			Entry("sync succeeds after the other record disappears", api.ReasonUnknown, true, false),
			Entry("sync fails while the other record remains", api.ReasonUnknown, false, true),
			Entry("sync fails after the other record disappears", api.ReasonUnknown, true, true),
			Entry("migrated orphan cleanup succeeds while the other record remains", api.ReasonMigrated, false, false),
			Entry("migrated orphan cleanup succeeds after the other record disappears", api.ReasonMigrated, true, false),
			Entry("migrated orphan cleanup fails while the other record remains", api.ReasonMigrated, false, true),
			Entry("migrated orphan cleanup fails after the other record disappears", api.ReasonMigrated, true, true),
		)

		DescribeTable("counts the cleaned UID even when another UID registers during cleanup", func(reason api.StateChangeReason) {
			Expect(ghostRecordStore.Add(
				metav1.NamespaceDefault, "testvmi", sockFile, vmiTestUUID)).To(Succeed())
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, GhostRecordStore: ghostRecordStore}
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.SetState(api.Shutoff, reason)
			addDomain(domain)
			replacementUID := uuid.NewUUID()
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).DoAndReturn(
				func(vmi *v1.VirtualMachineInstance, _ cgroup.Manager) error {
					// processVmDelete has closed the old launcher before final cleanup runs.
					Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeFalse())
					Expect(ghostRecordStore.Add(
						vmi.Namespace, vmi.Name, sockFile, replacementUID)).To(Succeed())
					return nil
				})

			sanityExecuteNoDomain()

			record, exists := ghostRecordStore.Get(domain.Namespace, domain.Name)
			Expect(exists).To(BeTrue())
			Expect(record.UID).To(Equal(replacementUID))
			testutils.ExpectEvent(recorder, k8sv1.EventTypeNormal+" "+staleVMIIncarnationCleanedReason)
			expectStaleReconciliationCounts(1, 0)
		},
			Entry("through sync", api.ReasonUnknown),
			Entry("through the migrated orphan return", api.ReasonMigrated),
		)

		DescribeTable("accounts for migrated orphan cleanup only when the VMI is absent", func(vmiExists, failCleanup bool) {
			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			vmi.Status.Phase = v1.Succeeded
			if vmiExists {
				createVMI(vmi)
			}
			Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed())
			launcherManager := &launcherclients.MockLauncherClientManager{Initialized: true, GhostRecordStore: ghostRecordStore}
			if failCleanup {
				launcherManager.CloseLauncherClientError = fmt.Errorf("checkpoint delete failed")
			}
			controller.launcherClients = launcherManager
			domain := api.NewMinimalDomainWithUUID(vmi.Name, vmi.UID)
			domain.SetState(api.Shutoff, api.ReasonMigrated)
			addDomain(domain)
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			if failCleanup {
				sanityExecute()
				Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
			} else {
				sanityExecuteNoDomain()
				Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))
			}
			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(Equal(failCleanup))
			if vmiExists {
				expectStaleReconciliationCounts(0, 0)
				Expect(recorder.Events).To(BeEmpty())
			} else if failCleanup {
				testutils.ExpectEvent(recorder, k8sv1.EventTypeWarning+" "+staleVMIIncarnationCleanupFailedReason)
				expectStaleReconciliationCounts(0, 1)
			} else {
				testutils.ExpectEvent(recorder, k8sv1.EventTypeNormal+" "+staleVMIIncarnationCleanedReason)
				expectStaleReconciliationCounts(1, 0)
			}
		},
			Entry("after successful orphan cleanup", false, false),
			Entry("after failed orphan cleanup", false, true),
			Entry("after successful cleanup of a live VMI's own record", true, false),
			Entry("after failed cleanup of a live VMI's own record", true, true),
		)

		It("counts an error after record removal but cannot count the later successful retry", func() {
			Expect(ghostRecordStore.Add(
				metav1.NamespaceDefault, "testvmi", sockFile, vmiTestUUID)).To(Succeed())
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, GhostRecordStore: ghostRecordStore}
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.SetState(api.Shutoff, api.ReasonUnknown)
			addDomain(domain)
			gomock.InOrder(
				mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).
					Return(fmt.Errorf("unmount failed")),
				mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil),
			)

			sanityExecute()

			Expect(ghostRecordStore.Exists(domain.Namespace, domain.Name)).To(BeFalse())
			testutils.ExpectEvent(recorder, k8sv1.EventTypeWarning+" "+staleVMIIncarnationCleanupFailedReason)
			testutils.ExpectEvent(recorder, v1.SyncFailed.String())
			expectStaleReconciliationCounts(0, 1)

			controller.queue.Add(domain.Namespace + "/" + domain.Name)
			sanityExecuteNoDomain()

			expectStaleReconciliationCounts(0, 1)
			Expect(recorder.Events).To(BeEmpty())
		})

		It("does not count successful cleanup while the captured ghost UID still remains", func() {
			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed())

			controller.accountStaleCleanup(vmi, vmi.UID, nil, false)

			expectStaleReconciliationCounts(0, 0)
			Expect(recorder.Events).To(BeEmpty())
		})

		It("ordinary deletion without a ghost record must not change stale counters", func() {
			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			vmi.Status.Phase = v1.Succeeded
			now := metav1.Now()
			vmi.DeletionTimestamp = &now
			createVMI(vmi)
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, GhostRecordStore: ghostRecordStore}
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)
			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeFalse())

			sanityExecuteNoDomain()

			expectStaleReconciliationCounts(0, 0)
			Expect(recorder.Events).To(BeEmpty(), "ordinary deletion must not emit stale incarnation events")
		})

		It("does not count normal VMI cleanup that removes its own ghost record", func() {
			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			vmi.Status.Phase = v1.Succeeded
			createVMI(vmi)
			Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed())
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, GhostRecordStore: ghostRecordStore}
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecuteNoDomain()

			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeFalse())
			expectStaleReconciliationCounts(0, 0)
			Expect(recorder.Events).To(BeEmpty())
		})

		It("cleans up an orphaned ghost record when the cached domain is marked deleted", func() {
			Expect(os.Remove(sockFile)).To(Succeed())
			Expect(ghostRecordStore.Add(metav1.NamespaceDefault, "testvmi", sockFile, vmiTestUUID)).To(Succeed())
			// The launcher is gone, so deletion cannot obtain a client.
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, GhostRecordStore: ghostRecordStore}

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			now := metav1.Now()
			domain.DeletionTimestamp = &now
			// Mirror the stale domain published by getDomainFromRecord without
			// adding a VMI to either informer store or the fake API client.
			addDomain(domain)

			mockHotplugVolumeMounter.EXPECT().UnmountAll(
				libvmi.New(libvmi.WithName("testvmi"), libvmi.WithUID(vmiTestUUID), libvmi.WithNamespace(metav1.NamespaceDefault)),
				mockCgroupManager).Return(nil)

			sanityExecuteNoDomain()

			testutils.ExpectEvent(recorder, staleVMIIncarnationCleanedReason)
			expectStaleReconciliationCounts(1, 0)

			Expect(ghostRecordStore.Exists(domain.Namespace, domain.Name)).To(BeFalse(),
				"an orphaned ghost record must be removed when its cached domain is marked deleted")
			Expect(controller.domainStore.List()).To(BeEmpty())
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))
		})

		It("preserves an orphaned ghost record while the cached domain is running", func() {
			Expect(ghostRecordStore.Add(metav1.NamespaceDefault, "testvmi", sockFile, vmiTestUUID)).To(Succeed())
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			addDomain(domain)

			// No VMI means request shutdown, but retain the live launcher's record
			// until a later domain event establishes that it is no longer alive.
			client.EXPECT().KillVirtualMachine(libvmi.New(libvmi.WithName("testvmi"), libvmi.WithUID(vmiTestUUID), libvmi.WithNamespace(metav1.NamespaceDefault)))
			client.EXPECT().DeleteDomain(gomock.Any()).Times(0)
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), gomock.Any()).Times(0)

			sanityExecute()

			Expect(ghostRecordStore.Exists(domain.Namespace, domain.Name)).To(BeTrue(),
				"a live launcher's ghost record must not be cleaned up merely because no VMI exists")
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))
			testutils.ExpectEvent(recorder, VMIStopping)
			expectStaleReconciliationCounts(0, 0)
		})
	})

	Context("ghost record left by an older VMI incarnation", func() {
		// kubevirt#7032: the old virt-launcher vanished before cleanup, so no live
		// domain remains to trigger the stale-domain branch in execute(), while
		// the ghost record for the old UID persists and blocks the new UID.
		var staleUID types.UID
		var staleSocket string

		BeforeEach(func() {
			staleUID = uuid.NewUUID()
			staleSocket = cmdclient.SocketFilePathOnHost(string(uuid.NewUUID()))
			// Keep the fallback sync path quiet (AddAfter only), so a run without
			// the reconciliation fails on the assertions below.
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: false, GhostRecordStore: ghostRecordStore}
		})

		plantStaleRecord := func() {
			Expect(ghostRecordStore.Add(metav1.NamespaceDefault, "testvmi", staleSocket, staleUID)).To(Succeed())
		}

		createLiveStaleSocket := func() {
			Expect(os.MkdirAll(filepath.Dir(staleSocket), 0755)).To(Succeed())
			f, err := os.Create(staleSocket)
			Expect(err).ToNot(HaveOccurred())
			Expect(f.Close()).To(Succeed())
		}

		DescribeTable("cleans up a dead older incarnation so the new VMI can register", func(prepare func()) {
			plantStaleRecord()
			prepare()

			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			createVMI(vmi)
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecuteNoDomain()

			testutils.ExpectEvent(recorder, staleVMIIncarnationDetectedReason)
			testutils.ExpectEvent(recorder, staleVMIIncarnationCleanedReason)
			expectStaleReconciliationCounts(1, 0)

			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeFalse(),
				"the ghost record of the dead incarnation must be removed")
			Expect(controller.domainStore.List()).To(BeEmpty())
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(1))
			Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed(),
				"the new incarnation must be able to register its ghost record")
			_, tracked := controller.reportedIncarnationConflicts.Load("default/testvmi")
			Expect(tracked).To(BeFalse(), "a cleaned-up conflict must not stay tracked")
		},
			Entry("when the launcher socket directory is gone and no domain is cached", func() {}),
			Entry("when the launcher socket directory is gone and the cached domain is marked deleted", func() {
				domain := api.NewMinimalDomainWithUUID("testvmi", staleUID)
				now := metav1.Now()
				domain.DeletionTimestamp = &now
				addDomain(domain)
			}),
			Entry("when the domain watcher marked the launcher socket unresponsive", func() {
				createLiveStaleSocket()
				Expect(cmdclient.MarkSocketUnresponsive(staleSocket)).To(Succeed())
			}),
		)

		It("cleans up a dead older incarnation even when the new VMI is owned by another node", func() {
			plantStaleRecord()

			vmi := libvmi.New(
				libvmi.WithName("testvmi"),
				libvmi.WithNamespace(metav1.NamespaceDefault),
				libvmi.WithUID(vmiTestUUID),
				libvmi.WithMemoryRequest("8192Ki"),
				libvmi.WithLabel(v1.NodeNameLabel, "othernode"),
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithPhase(v1.Running),
					libvmistatus.WithNodeName("othernode"),
				)),
			)
			createVMI(vmi)
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecuteNoDomain()

			testutils.ExpectEvent(recorder, staleVMIIncarnationDetectedReason)
			testutils.ExpectEvent(recorder, staleVMIIncarnationCleanedReason)
			expectStaleReconciliationCounts(1, 0)

			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeFalse(),
				"a dead older incarnation's record must be removed even if this node will not run the new VMI")
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(1))
		})

		It("keeps the older incarnation's ghost record and retries when cleanup fails", func() {
			plantStaleRecord()

			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			createVMI(vmi)
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(fmt.Errorf("unmount failed"))

			sanityExecute()

			testutils.ExpectEvent(recorder, staleVMIIncarnationDetectedReason)
			testutils.ExpectEvent(recorder, staleVMIIncarnationCleanupFailedReason)
			expectStaleReconciliationCounts(0, 1)

			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeTrue(),
				"the record must survive so the next attempt still sees the stale incarnation")
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))

			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(fmt.Errorf("unmount failed"))
			controller.queue.Add("default/testvmi")
			sanityExecute()

			testutils.ExpectEvent(recorder, staleVMIIncarnationCleanupFailedReason)
			Expect(recorder.Events).ToNot(Receive())
			expectStaleReconciliationCounts(0, 2)
		})

		It("keeps the older incarnation's ghost record and retries when closing its launcher client fails", func() {
			plantStaleRecord()
			controller.launcherClients = &launcherclients.MockLauncherClientManager{
				GhostRecordStore:         ghostRecordStore,
				Initialized:              false,
				CloseLauncherClientError: fmt.Errorf("checkpoint delete failed"),
			}

			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			createVMI(vmi)
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()

			testutils.ExpectEvent(recorder, staleVMIIncarnationDetectedReason)
			testutils.ExpectEvent(recorder, staleVMIIncarnationCleanupFailedReason)
			expectStaleReconciliationCounts(0, 1)

			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeTrue(),
				"a failed close must leave the record so the next attempt still sees the stale incarnation")
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(0))
		})

		It("keeps a cached domain that belongs to the new VMI when cleaning up the older incarnation", func() {
			plantStaleRecord()

			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			domain := api.NewMinimalDomainWithUUID("testvmi", vmi.UID)
			domain.Status.Status = api.Running
			addVMI(vmi, domain)
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			// sanityExecute fails the spec if the new VMI's domain was removed from the domain store.
			sanityExecute()

			testutils.ExpectEvent(recorder, staleVMIIncarnationDetectedReason)
			testutils.ExpectEvent(recorder, staleVMIIncarnationCleanedReason)
			expectStaleReconciliationCounts(1, 0)

			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeFalse(),
				"the dead older incarnation must still be cleaned up")
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(1))
		})

		It("reports a blocked reconciliation once, without counting it as a terminal outcome", func() {
			plantStaleRecord()
			createLiveStaleSocket()
			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			vmi.Status.NodeName = host

			handled, err := controller.reconcileGhostRecordConflict(vmi)
			Expect(handled).To(BeTrue())
			Expect(err).To(HaveOccurred())
			Expect(recorder.Events).To(Receive(And(
				ContainSubstring(k8sv1.EventTypeWarning+" "+staleVMIIncarnationDetectedReason),
				ContainSubstring(string(staleUID)),
				ContainSubstring(string(vmi.UID)),
			)))
			testutils.ExpectEvent(recorder, vmiIncarnationConflictReason)

			// The retry is still blocked, but it is not a new conflict.
			handled, err = controller.reconcileGhostRecordConflict(vmi)
			Expect(handled).To(BeTrue())
			Expect(err).To(HaveOccurred())
			Expect(recorder.Events).ToNot(Receive())

			expectStaleReconciliationCounts(0, 0)
		})

		It("reports again when a different older incarnation blocks", func() {
			plantStaleRecord()
			createLiveStaleSocket()
			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			vmi.Status.NodeName = host

			_, _ = controller.reconcileGhostRecordConflict(vmi)
			testutils.ExpectEvent(recorder, staleVMIIncarnationDetectedReason)
			testutils.ExpectEvent(recorder, vmiIncarnationConflictReason)

			Expect(ghostRecordStore.DeleteIfUID(vmi.Namespace, vmi.Name, staleUID)).To(Succeed())
			otherUID := uuid.NewUUID()
			Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, staleSocket, otherUID)).To(Succeed())

			_, _ = controller.reconcileGhostRecordConflict(vmi)
			Expect(recorder.Events).To(Receive(ContainSubstring(string(otherUID))))
			testutils.ExpectEvent(recorder, vmiIncarnationConflictReason)
		})

		It("warns about the conflict once the VMI becomes owned by this node", func() {
			plantStaleRecord()
			createLiveStaleSocket()
			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			vmi.Status.NodeName = "othernode"

			handled, err := controller.reconcileGhostRecordConflict(vmi)
			Expect(handled).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
			testutils.ExpectEvent(recorder, staleVMIIncarnationDetectedReason)
			Expect(recorder.Events).ToNot(Receive())

			vmi.Status.NodeName = host
			handled, err = controller.reconcileGhostRecordConflict(vmi)
			Expect(handled).To(BeTrue())
			Expect(err).To(HaveOccurred())
			testutils.ExpectEvent(recorder, vmiIncarnationConflictReason)
			Expect(recorder.Events).ToNot(Receive())

			// Losing ownership ends the blocking episode; regaining it warns again.
			vmi.Status.NodeName = "othernode"
			_, _ = controller.reconcileGhostRecordConflict(vmi)
			vmi.Status.NodeName = host
			_, _ = controller.reconcileGhostRecordConflict(vmi)
			testutils.ExpectEvent(recorder, vmiIncarnationConflictReason)
			Expect(recorder.Events).ToNot(Receive())
		})

		It("forgets a reported conflict when execute finds no VMI", func() {
			key := "default/testvmi"
			controller.reportedIncarnationConflicts.Store(key, incarnationConflict{currentUID: vmiTestUUID, olderUID: staleUID, blocked: true})
			// With no VMI, domain or record, sync() still runs deletion cleanup, which unmounts hotplug volumes.
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			controller.queue.Add(key)
			sanityExecute()

			_, tracked := controller.reportedIncarnationConflicts.Load(key)
			Expect(tracked).To(BeFalse())
		})

		DescribeTable("leaves non-conflicting ghost records silent and uncounted", func(withRecord bool) {
			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			if withRecord {
				Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed())
			}
			controller.reportedIncarnationConflicts.Store("default/testvmi", incarnationConflict{currentUID: vmi.UID, olderUID: "older", blocked: true})

			handled, err := controller.reconcileGhostRecordConflict(vmi)

			Expect(handled).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
			expectStaleReconciliationCounts(0, 0)
			Expect(recorder.Events).To(BeEmpty())
			_, tracked := controller.reportedIncarnationConflicts.Load("default/testvmi")
			Expect(tracked).To(BeFalse(), "a cleared conflict must be reported again if it comes back")
		},
			Entry("when there is no ghost record", false),
			Entry("when the ghost record UID matches the VMI", true),
		)

		It("blocks the new VMI while the older incarnation's launcher socket is still present", func() {
			plantStaleRecord()
			createLiveStaleSocket()

			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			createVMI(vmi)

			sanityExecute()

			testutils.ExpectEvent(recorder, staleVMIIncarnationDetectedReason)
			expectStaleReconciliationCounts(0, 0)

			record, exists := ghostRecordStore.Get(vmi.Namespace, vmi.Name)
			Expect(exists).To(BeTrue())
			Expect(record.UID).To(Equal(staleUID), "a possibly-live older incarnation must keep its ghost record")
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(0))
			testutils.ExpectEvent(recorder, vmiIncarnationConflictReason)
		})

		It("does not block or report a conflict for a VMI owned by another node", func() {
			plantStaleRecord()
			createLiveStaleSocket()

			vmi := libvmi.New(
				libvmi.WithName("testvmi"),
				libvmi.WithNamespace(metav1.NamespaceDefault),
				libvmi.WithUID(vmiTestUUID),
				libvmi.WithMemoryRequest("8192Ki"),
				libvmi.WithLabel(v1.NodeNameLabel, "othernode"),
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithPhase(v1.Running),
					libvmistatus.WithNodeName("othernode"),
				)),
			)
			createVMI(vmi)

			sanityExecute()

			testutils.ExpectEvent(recorder, staleVMIIncarnationDetectedReason)
			expectStaleReconciliationCounts(0, 0)

			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeTrue())
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(0))
			// AfterEach fails the spec if a VMIIncarnationConflict event was recorded.
		})

		DescribeTable("keeps blocking a final or deleting new VMI while the older incarnation's launcher socket is still present", func(finish func(*v1.VirtualMachineInstance)) {
			plantStaleRecord()
			createLiveStaleSocket()

			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			finish(vmi)
			createVMI(vmi)

			sanityExecute()

			testutils.ExpectEvent(recorder, staleVMIIncarnationDetectedReason)
			expectStaleReconciliationCounts(0, 0)

			record, exists := ghostRecordStore.Get(vmi.Namespace, vmi.Name)
			Expect(exists).To(BeTrue())
			Expect(record.UID).To(Equal(staleUID),
				"a possibly-live older incarnation must keep its ghost record while a final or deleting new VMI is blocked")
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
			testutils.ExpectEvent(recorder, vmiIncarnationConflictReason)
		},
			Entry("when the new VMI is final", func(vmi *v1.VirtualMachineInstance) {
				vmi.Status.Phase = v1.Failed
			}),
			Entry("when the new VMI is being deleted", func(vmi *v1.VirtualMachineInstance) {
				now := metav1.Now()
				vmi.DeletionTimestamp = &now
			}),
		)
	})

	Context("stale cached domain from an older VMI incarnation", func() {
		// Without a cached launcher client, IsLauncherClientUnresponsive reports a
		// reference VMI's launcher as gone (it has no ActivePods to find the socket
		// with), for example right after a virt-handler restart. The mock models
		// that answer; the ghost record's socket file is the ground truth.
		var staleUID types.UID
		var staleSocket string

		BeforeEach(func() {
			staleUID = uuid.NewUUID()
			staleSocket = cmdclient.SocketFilePathOnHost(string(uuid.NewUUID()))
		})

		addStaleDomainAndNewVMI := func(withGhostRecord bool) *v1.VirtualMachineInstance {
			if withGhostRecord {
				Expect(ghostRecordStore.Add(metav1.NamespaceDefault, "testvmi", staleSocket, staleUID)).To(Succeed())
			}
			domain := api.NewMinimalDomainWithUUID("testvmi", staleUID)
			domain.Status.Status = api.Running
			vmi := NewScheduledVMI(vmiTestUUID, podTestUUID, host)
			addVMI(vmi, domain)
			return vmi
		}

		It("does not clean up an older incarnation whose recorded launcher socket is still present", func() {
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, UnResponsive: true, GhostRecordStore: ghostRecordStore}
			Expect(os.MkdirAll(filepath.Dir(staleSocket), 0755)).To(Succeed())
			f, err := os.Create(staleSocket)
			Expect(err).ToNot(HaveOccurred())
			Expect(f.Close()).To(Succeed())
			vmi := addStaleDomainAndNewVMI(true)

			sanityExecute()

			record, exists := ghostRecordStore.Get(vmi.Namespace, vmi.Name)
			Expect(exists).To(BeTrue())
			Expect(record.UID).To(Equal(staleUID), "a live older launcher must keep its ghost record")
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(1))
			testutils.ExpectEvent(recorder, vmiIncarnationConflictReason)
			expectStaleReconciliationCounts(0, 0)
		})

		It("warns from the stale-domain path only while the VMI is owned by this node", func() {
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, UnResponsive: true, GhostRecordStore: ghostRecordStore}
			Expect(os.MkdirAll(filepath.Dir(staleSocket), 0755)).To(Succeed())
			f, err := os.Create(staleSocket)
			Expect(err).ToNot(HaveOccurred())
			Expect(f.Close()).To(Succeed())
			vmi := addStaleDomainAndNewVMI(true)
			setOwner := func(node string) {
				updated := vmi.DeepCopy()
				updated.Labels[v1.NodeNameLabel] = node
				updated.Status.NodeName = node
				Expect(controller.vmiStore.Update(updated)).To(Succeed())
				vmi = updated
			}

			setOwner("othernode")
			sanityExecute()
			Expect(recorder.Events).ToNot(Receive(), "this node will not start the VMI, so it is not waiting on anything")

			setOwner(host)
			controller.queue.Add("default/testvmi")
			sanityExecute()
			testutils.ExpectEvent(recorder, vmiIncarnationConflictReason)
			Expect(recorder.Events).ToNot(Receive())

			// Losing ownership ends the blocking episode; regaining it warns again.
			setOwner("othernode")
			controller.queue.Add("default/testvmi")
			sanityExecute()
			setOwner(host)
			controller.queue.Add("default/testvmi")
			sanityExecute()
			testutils.ExpectEvent(recorder, vmiIncarnationConflictReason)
			Expect(recorder.Events).ToNot(Receive())
		})

		It("shares one report between the stale-domain path and the ghost-record path", func() {
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, UnResponsive: true, GhostRecordStore: ghostRecordStore}
			Expect(os.MkdirAll(filepath.Dir(staleSocket), 0755)).To(Succeed())
			f, err := os.Create(staleSocket)
			Expect(err).ToNot(HaveOccurred())
			Expect(f.Close()).To(Succeed())
			vmi := addStaleDomainAndNewVMI(true)

			sanityExecute()
			testutils.ExpectEvent(recorder, vmiIncarnationConflictReason)

			controller.queue.Add("default/testvmi")
			sanityExecute()
			Expect(recorder.Events).ToNot(Receive())

			// Same pair, still blocking, seen from the ghost-record path: no new event.
			vmi.Status.NodeName = host
			_, _ = controller.reconcileGhostRecordConflict(vmi)
			Expect(recorder.Events).ToNot(Receive())
		})

		It("cleans up an older incarnation whose recorded launcher socket is gone", func() {
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, UnResponsive: false, GhostRecordStore: ghostRecordStore}
			vmi := addStaleDomainAndNewVMI(true)
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)
			controller.reportedIncarnationConflicts.Store("default/testvmi", incarnationConflict{currentUID: vmiTestUUID, olderUID: staleUID, blocked: true})

			sanityExecuteNoDomain()

			testutils.ExpectEvent(recorder, staleVMIIncarnationCleanedReason)
			expectStaleReconciliationCounts(1, 0)

			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeFalse())
			Expect(controller.domainStore.List()).To(BeEmpty())
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(1))
			_, tracked := controller.reportedIncarnationConflicts.Load("default/testvmi")
			Expect(tracked).To(BeFalse(), "a cleaned-up conflict must not stay tracked")
		})

		It("falls back to the launcher client cache when the older incarnation has no ghost record", func() {
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: true, UnResponsive: true, GhostRecordStore: ghostRecordStore}
			addStaleDomainAndNewVMI(false)
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecuteNoDomain()

			testutils.ExpectEvent(recorder, staleVMIIncarnationCleanedReason)
			expectStaleReconciliationCounts(1, 0)

			Expect(controller.domainStore.List()).To(BeEmpty())
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(1))
		})

		It("reports and counts a stale-domain cleanup failure", func() {
			vmi := addStaleDomainAndNewVMI(true)
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(fmt.Errorf("unmount failed"))

			sanityExecute()

			testutils.ExpectEvent(recorder, k8sv1.EventTypeWarning+" "+staleVMIIncarnationCleanupFailedReason)
			expectStaleReconciliationCounts(0, 1)
			Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeTrue())
			Expect(mockQueue.GetRateLimitedEnqueueCount()).To(Equal(1))
		})

		DescribeTable("leaves undecided stale domains silent and uncounted", func(initialized bool, retries int) {
			controller.launcherClients = &launcherclients.MockLauncherClientManager{Initialized: initialized, GhostRecordStore: ghostRecordStore}
			addStaleDomainAndNewVMI(false)

			sanityExecute()

			expectStaleReconciliationCounts(0, 0)
			Expect(recorder.Events).To(BeEmpty())
			Expect(mockQueue.GetAddAfterEnqueueCount()).To(Equal(retries))
		},
			Entry("while the launcher is not initialized", false, 1),
			Entry("when a live launcher has no matching ghost record", true, 0),
		)
	})

	Context("launcher client verification in sync", func() {
		It("should set domainAlive to false when GetVerifiedLauncherClient fails", func() {
			vmi := libvmi.New(
				libvmi.WithName("testvmi"),
				libvmi.WithNamespace(metav1.NamespaceDefault),
				libvmi.WithUID(vmiTestUUID),
			)
			vmi.Status.Phase = v1.Running
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running

			// Create a new launcher client manager that returns an error
			launcherClientManager := &launcherclients.MockLauncherClientManager{
				GhostRecordStore: ghostRecordStore,
				Client:           nil, // Setting to nil will cause GetVerifiedLauncherClient to return an error
				Initialized:      true,
				IrrecoverableErr: true, // Make the error irrecoverable
			}
			controller.launcherClients = launcherClientManager

			addVMI(vmi, domain)

			// The sync function should handle the error from GetVerifiedLauncherClient
			// and set domainAlive to false, which causes the domain to be treated as non-existent
			// This should result in attempting to kill the virtual machine
			mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecuteNoDomain()

			// domainAlive was set to false, triggering deleteVM which removes the domain from the store
			Expect(controller.domainStore.List()).To(BeEmpty())
		})

		It("should proceed normally when GetVerifiedLauncherClient succeeds", func() {
			vmi := libvmi.New(
				libvmi.WithName("testvmi"),
				libvmi.WithNamespace(metav1.NamespaceDefault),
				libvmi.WithUID(vmiTestUUID),
			)
			vmi.Status.Phase = v1.Running
			vmi = addActivePods(vmi, podTestUUID, host)

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running

			// Create a launcher client manager with a valid client
			launcherClientManager := &launcherclients.MockLauncherClientManager{
				GhostRecordStore: ghostRecordStore,
				Client:           client,
				Initialized:      true,
			}
			controller.launcherClients = launcherClientManager

			addVMI(vmi, domain)

			// When the launcher client is verified successfully, normal sync should proceed
			client.EXPECT().SyncVirtualMachine(vmi, gomock.Any()).Return(nil)
			mockHotplugVolumeMounter.EXPECT().Unmount(gomock.Any(), mockCgroupManager).Return(nil)
			mockHotplugVolumeMounter.EXPECT().Mount(gomock.Any(), mockCgroupManager).Return(nil)

			sanityExecute()
		})
	})
})

var _ = Describe("isGuestAgentSupported", func() {
	var vmi *v1.VirtualMachineInstance
	var vmiWithPassword *v1.VirtualMachineInstance
	var vmiWithSSH *v1.VirtualMachineInstance
	var basicCommands []v1.GuestAgentCommandInfo
	var sshCommands []v1.GuestAgentCommandInfo
	var oldSshCommands []v1.GuestAgentCommandInfo
	var passwordCommands []v1.GuestAgentCommandInfo
	const agentSupported = "This guest agent is supported"

	BeforeEach(func() {
		vmi = &v1.VirtualMachineInstance{}
		vmiWithPassword = &v1.VirtualMachineInstance{
			Spec: v1.VirtualMachineInstanceSpec{
				AccessCredentials: []v1.AccessCredential{
					{
						UserPassword: &v1.UserPasswordAccessCredential{
							PropagationMethod: v1.UserPasswordAccessCredentialPropagationMethod{
								QemuGuestAgent: &v1.QemuGuestAgentUserPasswordAccessCredentialPropagation{},
							},
						},
					},
				},
			},
		}
		vmiWithSSH = &v1.VirtualMachineInstance{
			Spec: v1.VirtualMachineInstanceSpec{
				AccessCredentials: []v1.AccessCredential{
					{
						SSHPublicKey: &v1.SSHPublicKeyAccessCredential{
							PropagationMethod: v1.SSHPublicKeyAccessCredentialPropagationMethod{
								QemuGuestAgent: &v1.QemuGuestAgentSSHPublicKeyAccessCredentialPropagation{},
							},
						},
					},
				},
			},
		}

		basicCommands = []v1.GuestAgentCommandInfo{}
		for _, cmdName := range requiredGuestAgentCommands {
			basicCommands = append(basicCommands, v1.GuestAgentCommandInfo{
				Name:    cmdName,
				Enabled: true,
			})
		}

		sshCommands = []v1.GuestAgentCommandInfo{}
		for _, cmdName := range sshRelatedGuestAgentCommands {
			sshCommands = append(sshCommands, v1.GuestAgentCommandInfo{
				Name:    cmdName,
				Enabled: true,
			})
		}

		oldSshCommands = []v1.GuestAgentCommandInfo{}
		for _, cmdName := range oldSSHRelatedGuestAgentCommands {
			oldSshCommands = append(oldSshCommands, v1.GuestAgentCommandInfo{
				Name:    cmdName,
				Enabled: true,
			})
		}

		passwordCommands = []v1.GuestAgentCommandInfo{}
		for _, cmdName := range passwordRelatedGuestAgentCommands {
			passwordCommands = append(passwordCommands, v1.GuestAgentCommandInfo{
				Name:    cmdName,
				Enabled: true,
			})
		}
	})

	It("should succeed with empty VMI and basic commands", func() {
		result, reason := isGuestAgentSupported(vmi, basicCommands)
		Expect(result).To(BeTrue())
		Expect(reason).To(Equal(agentSupported))
	})

	It("should succeed with empty VMI and all commands", func() {
		var commands []v1.GuestAgentCommandInfo
		commands = append(commands, basicCommands...)
		commands = append(commands, sshCommands...)
		commands = append(commands, passwordCommands...)

		result, reason := isGuestAgentSupported(vmi, commands)
		Expect(result).To(BeTrue())
		Expect(reason).To(Equal(agentSupported))
	})

	It("should fail with password and basic commands", func() {
		result, reason := isGuestAgentSupported(vmiWithPassword, basicCommands)
		Expect(result).To(BeFalse())
		Expect(reason).To(Equal("This guest agent doesn't support required password commands"))
	})

	It("should succeed with password and required commands", func() {
		var commands []v1.GuestAgentCommandInfo
		commands = append(commands, basicCommands...)
		commands = append(commands, passwordCommands...)

		result, reason := isGuestAgentSupported(vmiWithPassword, commands)
		Expect(result).To(BeTrue())
		Expect(reason).To(Equal(agentSupported))
	})

	It("should fail with SSH and basic commands", func() {
		result, reason := isGuestAgentSupported(vmiWithSSH, basicCommands)
		Expect(result).To(BeFalse())
		Expect(reason).To(Equal("This guest agent doesn't support required public key commands"))
	})

	It("should succeed with SSH and required commands", func() {
		var commands []v1.GuestAgentCommandInfo
		commands = append(commands, basicCommands...)
		commands = append(commands, sshCommands...)

		result, reason := isGuestAgentSupported(vmiWithSSH, commands)
		Expect(result).To(BeTrue())
		Expect(reason).To(Equal(agentSupported))
	})

	It("should succeed with SSH and old required commands", func() {
		var commands []v1.GuestAgentCommandInfo
		commands = append(commands, basicCommands...)
		commands = append(commands, oldSshCommands...)

		result, reason := isGuestAgentSupported(vmiWithSSH, commands)
		Expect(result).To(BeTrue())
		Expect(reason).To(Equal(agentSupported))
	})
})

var _ = Describe("CurrentMemory in Libvirt Domain", func() {
	DescribeTable("should be correctly parsed", func(inputMemory *api.Memory, outputQuantity resource.Quantity) {
		result := parseLibvirtQuantity(int64(inputMemory.Value), inputMemory.Unit)
		Expect(result.Equal(outputQuantity)).To(BeTrue())
	},
		Entry("bytes", &api.Memory{Value: 512, Unit: "bytes"}, *resource.NewQuantity(512, resource.BinarySI)),
		Entry("b (bytes)", &api.Memory{Value: 512, Unit: "bytes"}, *resource.NewQuantity(512, resource.BinarySI)),
		Entry("KB", &api.Memory{Value: 512, Unit: "KB"}, resource.MustParse("512k")),
		Entry("MB", &api.Memory{Value: 512, Unit: "MB"}, resource.MustParse("512M")),
		Entry("GB", &api.Memory{Value: 512, Unit: "GB"}, resource.MustParse("512G")),
		Entry("TB", &api.Memory{Value: 512, Unit: "TB"}, resource.MustParse("512T")),
		Entry("Ki", &api.Memory{Value: 512, Unit: "KiB"}, resource.MustParse("512Ki")),
		Entry("Mi", &api.Memory{Value: 512, Unit: "MiB"}, resource.MustParse("512Mi")),
		Entry("Gi", &api.Memory{Value: 512, Unit: "GiB"}, resource.MustParse("512Gi")),
		Entry("Ti", &api.Memory{Value: 512, Unit: "TiB"}, resource.MustParse("512Ti")),
		Entry("Ki (k)", &api.Memory{Value: 512, Unit: "k"}, resource.MustParse("512Ki")),
		Entry("Mi (M)", &api.Memory{Value: 512, Unit: "M"}, resource.MustParse("512Mi")),
		Entry("Gi (G)", &api.Memory{Value: 512, Unit: "G"}, resource.MustParse("512Gi")),
		Entry("Ti (T)", &api.Memory{Value: 512, Unit: "T"}, resource.MustParse("512Ti")),
	)
})

var _ = Describe("updateBackupStatus", func() {
	var vmiTestUUID types.UID

	BeforeEach(func() {
		vmiTestUUID = uuid.NewUUID()
	})

	startTime := metav1.Now()
	endTime := metav1.NewTime(startTime.Add(5 * time.Minute))

	DescribeTable("should not update when",
		func(cbtStatus *v1.ChangedBlockTrackingStatus) {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.ChangedBlockTracking = cbtStatus

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Spec.Metadata.KubeVirt.Backup = &api.BackupMetadata{
				Name:      "test-backup",
				Completed: true,
			}

			updateBackupStatus(vmi, domain)
			Expect(vmi.Status.ChangedBlockTracking).To(Equal(cbtStatus))
		},
		Entry("VMI ChangedBlockTracking is nil", nil),
		Entry("VMI BackupStatus is nil", &v1.ChangedBlockTrackingStatus{State: v1.ChangedBlockTrackingEnabled, BackupStatus: nil}),
	)

	DescribeTable("should",
		func(vmiBackupStatus *v1.VirtualMachineInstanceBackupStatus, domainBackupMetadata *api.BackupMetadata, expectUpdate bool) {
			vmi := clientgoapi.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.ChangedBlockTracking = &v1.ChangedBlockTrackingStatus{
				State: v1.ChangedBlockTrackingEnabled,
			}
			vmi.Status.ChangedBlockTracking.BackupStatus = vmiBackupStatus

			backupMsg := "backup completed successfully"
			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Spec.Metadata.KubeVirt.Backup = domainBackupMetadata

			updateBackupStatus(vmi, domain)

			if expectUpdate {
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.Completed).To(BeTrue())
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.EndTimestamp).ToNot(BeNil())
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.EndTimestamp).To(Equal(domainBackupMetadata.EndTimestamp))
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.CheckpointName).ToNot(BeNil())
				Expect(*vmi.Status.ChangedBlockTracking.BackupStatus.CheckpointName).To(Equal(domainBackupMetadata.CheckpointName))
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.BackupMsg).ToNot(BeNil())
				Expect(*vmi.Status.ChangedBlockTracking.BackupStatus.BackupMsg).To(Equal(backupMsg))
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.Volumes).To(HaveLen(2))
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.Volumes[0].VolumeName).To(Equal("rootdisk"))
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.Volumes[1].VolumeName).To(Equal("datadisk"))
				Expect(*vmi.Status.ChangedBlockTracking.BackupStatus.BackupMsg).To(Equal(domainBackupMetadata.BackupMsg))
			} else {
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.Completed).To(BeFalse())
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.EndTimestamp).To(BeNil())
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.CheckpointName).To(BeNil())
				Expect(vmi.Status.ChangedBlockTracking.BackupStatus.Volumes).To(BeNil())
			}
		},
		Entry("not update backupStatus when backupStatus name and backupMetadata name do not match (race condition)",
			&v1.VirtualMachineInstanceBackupStatus{
				BackupName:     "new-backup",
				StartTimestamp: &startTime,
			}, &api.BackupMetadata{
				Name:           "old-backup",
				StartTimestamp: &startTime,
				EndTimestamp:   &endTime,
				CheckpointName: "test-checkpoint",
				BackupMsg:      "backup completed successfully",
				Completed:      true,
				Volumes:        `[{"volumeName":"rootdisk"},{"volumeName":"datadisk"}]`,
			}, false,
		),
		Entry("not update backupStatus when backupStatus StartTimestamp and backupMetadata StartTimestamp do not match (race condition)",
			&v1.VirtualMachineInstanceBackupStatus{
				BackupName:     "test-backup",
				StartTimestamp: &startTime,
			}, &api.BackupMetadata{
				Name:           "test-backup",
				EndTimestamp:   &endTime,
				CheckpointName: "test-checkpoint",
				BackupMsg:      "backup completed successfully",
				Completed:      true,
				Volumes:        `[{"volumeName":"rootdisk"},{"volumeName":"datadisk"}]`,
			}, false,
		),
		Entry("update backupStatus when backupStatus name and backupMetadata name match",
			&v1.VirtualMachineInstanceBackupStatus{
				BackupName:     "test-backup",
				StartTimestamp: &startTime,
			}, &api.BackupMetadata{
				Name:           "test-backup",
				StartTimestamp: &startTime,
				EndTimestamp:   &endTime,
				CheckpointName: "test-checkpoint",
				BackupMsg:      "backup completed successfully",
				Completed:      true,
				Volumes:        `[{"volumeName":"rootdisk"},{"volumeName":"datadisk"}]`,
			}, true,
		),
	)
})

var _ = Describe("updateSoftwareEmulationCondition", func() {

	var configWithCrossPlatformFG *virtconfig.ClusterConfig

	BeforeEach(func() {
		configWithCrossPlatformFG, _, _ = testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
			DeveloperConfiguration: &v1.DeveloperConfiguration{
				FeatureGates: []string{featuregate.CrossArchitectureVirtualization},
			},
		})
	})

	It("should be a no-op when the feature gate is disabled", func() {
		configWithoutCrossPlatformFG, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
			DeveloperConfiguration: &v1.DeveloperConfiguration{
				FeatureGates: []string{},
			},
		})
		vmi := clientgoapi.NewMinimalVMI("testvmi")
		vmi.Spec.Architecture = "arm64"
		domain := &api.Domain{}
		domain.Spec.Type = "qemu"
		condManager := virtcontroller.NewVirtualMachineInstanceConditionManager()

		updateSoftwareEmulationCondition(configWithoutCrossPlatformFG, vmi, domain)
		Expect(condManager.HasCondition(vmi, v1.VirtualMachineInstanceSoftwareEmulation)).To(BeFalse())
	})

	It("should not set the condition when the guest architecture matches the host", func() {

		vmi := clientgoapi.NewMinimalVMI("testvmi")
		vmi.Spec.Architecture = runtime.GOARCH
		domain := &api.Domain{}
		domain.Spec.Type = "kvm"
		condManager := virtcontroller.NewVirtualMachineInstanceConditionManager()

		updateSoftwareEmulationCondition(configWithCrossPlatformFG, vmi, domain)
		Expect(condManager.HasCondition(vmi, v1.VirtualMachineInstanceSoftwareEmulation)).To(BeFalse())
	})

	It("should set the condition for cross-architecture emulation", func() {

		vmi := clientgoapi.NewMinimalVMI("testvmi")
		vmi.Spec.Architecture = "arm64"
		if runtime.GOARCH == "arm64" {
			vmi.Spec.Architecture = "amd64"
		}
		domain := &api.Domain{}
		domain.Spec.Type = "qemu"
		condManager := virtcontroller.NewVirtualMachineInstanceConditionManager()

		updateSoftwareEmulationCondition(configWithCrossPlatformFG, vmi, domain)
		Expect(condManager.HasCondition(vmi, v1.VirtualMachineInstanceSoftwareEmulation)).To(BeTrue())
	})

	It("should not duplicate the condition if already present", func() {
		vmi := clientgoapi.NewMinimalVMI("testvmi")
		vmi.Spec.Architecture = "arm64"
		if runtime.GOARCH == "arm64" {
			vmi.Spec.Architecture = "amd64"
		}
		domain := &api.Domain{}
		domain.Spec.Type = "qemu"

		updateSoftwareEmulationCondition(configWithCrossPlatformFG, vmi, domain)
		updateSoftwareEmulationCondition(configWithCrossPlatformFG, vmi, domain)

		count := 0
		for _, c := range vmi.Status.Conditions {
			if c.Type == v1.VirtualMachineInstanceSoftwareEmulation {
				count++
			}
		}
		Expect(count).To(Equal(1))
	})

	It("should remove the condition when no longer cross-arch", func() {
		vmi := clientgoapi.NewMinimalVMI("testvmi")
		vmi.Spec.Architecture = runtime.GOARCH
		vmi.Status.Conditions = append(vmi.Status.Conditions, v1.VirtualMachineInstanceCondition{
			Type:   v1.VirtualMachineInstanceSoftwareEmulation,
			Status: k8sv1.ConditionTrue,
		})
		domain := &api.Domain{}
		domain.Spec.Type = "kvm"
		condManager := virtcontroller.NewVirtualMachineInstanceConditionManager()

		updateSoftwareEmulationCondition(configWithCrossPlatformFG, vmi, domain)
		Expect(condManager.HasCondition(vmi, v1.VirtualMachineInstanceSoftwareEmulation)).To(BeFalse())
	})
})

func addActivePods(vmi *v1.VirtualMachineInstance, podUID types.UID, hostName string) *v1.VirtualMachineInstance {

	if vmi.Status.ActivePods != nil {
		vmi.Status.ActivePods[podUID] = hostName
	} else {
		vmi.Status.ActivePods = map[types.UID]string{
			podUID: hostName,
		}
	}
	return vmi
}

func NewScheduledVMIWithContainerDisk(vmiUID types.UID, podUID types.UID, hostname string) *v1.VirtualMachineInstance {
	vmi := NewScheduledVMI(vmiUID, podUID, hostname)

	vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
		Name: "test",
		VolumeSource: v1.VolumeSource{
			ContainerDisk: testutils.NewFakeContainerDiskSource(),
		},
	})
	return vmi
}
func NewScheduledVMI(vmiUID types.UID, podUID types.UID, hostname string) *v1.VirtualMachineInstance {
	vmi := clientgoapi.NewMinimalVMI("testvmi")
	vmi.UID = vmiUID
	vmi.ObjectMeta.ResourceVersion = "1"
	vmi.Status.Phase = v1.Scheduled

	vmi = addActivePods(vmi, podUID, hostname)
	return vmi
}

func NewRunningVMI(vmiUID types.UID, podUID types.UID, hostname string) *v1.VirtualMachineInstance {
	vmi := clientgoapi.NewMinimalVMI("testvmi")
	vmi.UID = vmiUID
	vmi.ObjectMeta.ResourceVersion = "1"
	vmi.Status.Phase = v1.Running

	vmi = addActivePods(vmi, podUID, hostname)
	return vmi
}

type stubProxyCleaner struct {
	stoppedSources []string
	stoppedTargets []string
}

func (p *stubProxyCleaner) StopSourceListener(key string) {
	p.stoppedSources = append(p.stoppedSources, key)
}

func (p *stubProxyCleaner) StopTargetListener(key string) {
	p.stoppedTargets = append(p.stoppedTargets, key)
}

type netConfStub struct {
	vmiUID     types.UID
	SetupError error
}

func (nc *netConfStub) Setup(_ *v1.VirtualMachineInstance, _ []v1.Network, _ int) error {
	if nc.SetupError != nil {
		return nc.SetupError
	}
	return nil
}

func (nc *netConfStub) Teardown(_ *v1.VirtualMachineInstance) error {
	nc.vmiUID = ""
	return nil
}

type netStatStub struct{}

func (ns *netStatStub) UpdateStatus(vmi *v1.VirtualMachineInstance, domain *api.Domain) error {
	if domain == nil || vmi == nil {
		return nil
	}
	if vmi.Status.Interfaces == nil {
		vmi.Status.Interfaces = []v1.VirtualMachineInstanceNetworkInterface{}
	}
	if len(domain.Status.Interfaces) == 0 {
		return nil
	}
	ifaceStatus := v1.VirtualMachineInstanceNetworkInterface{
		IP:            domain.Status.Interfaces[0].Ip,
		MAC:           domain.Status.Interfaces[0].Mac,
		IPs:           domain.Status.Interfaces[0].IPs,
		InterfaceName: domain.Status.Interfaces[0].InterfaceName,
	}
	vmi.Status.Interfaces = append(vmi.Status.Interfaces, ifaceStatus)
	return nil
}

func (ns *netStatStub) Teardown(_ *v1.VirtualMachineInstance) {}

func newFakeManager() *fakeManager {
	return &fakeManager{}
}

type fakeManager struct{}

func (*fakeManager) Run(_ chan struct{}) {}
func (*fakeManager) StartServer(_ *v1.VirtualMachineInstance, _ int) error {
	return nil
}
func (*fakeManager) StopServer(_ *v1.VirtualMachineInstance) {}

type stubMemoryOverheadCalculator struct {
	calculatedMemoryOverhead bool
}

func (smc *stubMemoryOverheadCalculator) Calculate(_ *v1.VirtualMachineInstance) resource.Quantity {
	smc.calculatedMemoryOverhead = true

	return resource.Quantity{}
}

// withFilesystemDevice adds a generic filesystem
func withFilesystemDevice(deviceName string) libvmi.Option {
	return func(vmi *v1.VirtualMachineInstance) {
		vmi.Spec.Domain.Devices.Filesystems = append(vmi.Spec.Domain.Devices.Filesystems, v1.Filesystem{
			Name:     deviceName,
			Virtiofs: &v1.FilesystemVirtiofs{},
		})
	}
}

var _ = Describe("detectDiskWriteLockError", func() {
	const expectedSubstr = "a disk image is locked by another process"

	It("should not match an empty error", func() {
		vmi := clientgoapi.NewMinimalVMI("testvmi")
		_, ok := detectDiskWriteLockError(fmt.Errorf(""), vmi)
		Expect(ok).To(BeFalse())
	})

	It("should not match an unrelated error", func() {
		vmi := clientgoapi.NewMinimalVMI("testvmi")
		_, ok := detectDiskWriteLockError(fmt.Errorf("some other error"), vmi)
		Expect(ok).To(BeFalse())
	})

	It("should return a generic message when there is a write lock", func() {
		err := fmt.Errorf(`Failed to get "write" lock on /some/unknown/path`)
		vmi := clientgoapi.NewMinimalVMI("testvmi")
		msg, ok := detectDiskWriteLockError(err, vmi)
		Expect(ok).To(BeTrue())
		Expect(msg).To(ContainSubstring(expectedSubstr))
	})

	It("should return a generic message when another process is using the image", func() {
		err := fmt.Errorf("Is another process using the image")
		vmi := clientgoapi.NewMinimalVMI("testvmi")
		msg, ok := detectDiskWriteLockError(err, vmi)
		Expect(ok).To(BeTrue())
		Expect(msg).To(ContainSubstring(expectedSubstr))
	})
})

func withUtilityVolume(vmi *v1.VirtualMachineInstance, volumeStatus *v1.VolumeStatus) {
	vmi.Spec.UtilityVolumes = append(vmi.Spec.UtilityVolumes, v1.UtilityVolume{
		Name:                              volumeStatus.Name,
		PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: volumeStatus.Name},
	})
}

func withMemoryDumpVolume(vmi *v1.VirtualMachineInstance, volumeStatus *v1.VolumeStatus) {
	vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
		Name: volumeStatus.Name,
		VolumeSource: v1.VolumeSource{
			MemoryDump: &v1.MemoryDumpVolumeSource{
				PersistentVolumeClaimVolumeSource: v1.PersistentVolumeClaimVolumeSource{
					PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: volumeStatus.Name},
					Hotpluggable:                      true,
				},
			},
		},
	})
	withMemoryDumpStatusOnly(vmi, volumeStatus)
}

func withMemoryDumpStatusOnly(_ *v1.VirtualMachineInstance, volumeStatus *v1.VolumeStatus) {
	volumeStatus.MemoryDumpVolume = &v1.DomainMemoryDumpInfo{ClaimName: volumeStatus.Name}
}

func withDiskVolume(vmi *v1.VirtualMachineInstance, volumeStatus *v1.VolumeStatus) {
	vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
		Name: volumeStatus.Name,
		VolumeSource: v1.VolumeSource{
			PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
				PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: volumeStatus.Name},
				Hotpluggable:                      true,
			},
		},
	})
}
