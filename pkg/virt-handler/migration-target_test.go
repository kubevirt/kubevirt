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
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"go.uber.org/mock/gomock"
	k8sv1 "k8s.io/api/core/v1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	v1 "kubevirt.io/api/core/v1"
	api2 "kubevirt.io/client-go/api"
	"kubevirt.io/client-go/kubecli"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"

	"kubevirt.io/kubevirt/pkg/certificates"
	"kubevirt.io/kubevirt/pkg/checkpoint"
	virtcontroller "kubevirt.io/kubevirt/pkg/controller"
	controllertesting "kubevirt.io/kubevirt/pkg/controller/testing"
	diskutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	"kubevirt.io/kubevirt/pkg/hypervisor"
	"kubevirt.io/kubevirt/pkg/libvmi"
	libvmistatus "kubevirt.io/kubevirt/pkg/libvmi/status"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/safepath"
	"kubevirt.io/kubevirt/pkg/storage/cbt"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	virtcache "kubevirt.io/kubevirt/pkg/virt-handler/cache"
	"kubevirt.io/kubevirt/pkg/virt-handler/cgroup"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	container_disk "kubevirt.io/kubevirt/pkg/virt-handler/container-disk"
	hotplugvolume "kubevirt.io/kubevirt/pkg/virt-handler/hotplug-disk"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
	launcherclients "kubevirt.io/kubevirt/pkg/virt-handler/launcher-clients"
	migrationproxy "kubevirt.io/kubevirt/pkg/virt-handler/migration-proxy"
	notifyserver "kubevirt.io/kubevirt/pkg/virt-handler/notify-server"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/tests/framework/matcher"
)

func decentralizedTargetAbortMigrationState(targetMigrationUID types.UID, targetNode, sourceNode string, start metav1.Time, abortRequested bool) *v1.VirtualMachineInstanceMigrationState {
	syncAddress := "10.0.0.1:9185"
	sourceVMIUID := types.UID("source-vmi-uid")
	return &v1.VirtualMachineInstanceMigrationState{
		TargetNode:     targetNode,
		SourceNode:     sourceNode,
		MigrationUID:   targetMigrationUID,
		StartTimestamp: &start,
		AbortRequested: abortRequested,
		SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
			VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
				Node:                      sourceNode,
				SyncAddress:               &syncAddress,
				VirtualMachineInstanceUID: new(sourceVMIUID),
			},
		},
		TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
			VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
				Node:         targetNode,
				MigrationUID: targetMigrationUID,
			},
		},
	}
}

var _ = Describe("VirtualMachineInstance migration target", func() {
	var (
		client         *cmdclient.MockLauncherClient
		virtClient     *kubecli.MockKubevirtClient
		virtfakeClient *kubevirtfake.Clientset
		controller     *MigrationTargetController
		mockQueue      *testutils.MockWorkQueue[string]

		vmiTestUUID types.UID
		podTestUUID types.UID

		sockFile                 string
		stop                     chan struct{}
		wg                       *sync.WaitGroup
		eventChan                chan watch.Event
		recorder                 *record.FakeRecorder
		mockHotplugVolumeMounter *hotplugvolume.MockVolumeMounter

		networkBindingPluginMemoryCalculator *stubMemoryOverheadCalculator
		migrationTargetPasstRepairHandler    *stubTargetPasstRepairHandler

		ghostRecordStore *virtcache.GhostRecordStore
	)

	const host = "master"

	addDomain := func(domain *api.Domain) {
		Expect(controller.domainStore.Add(domain)).To(Succeed())
		key, err := virtcontroller.KeyFunc(domain)
		Expect(err).ToNot(HaveOccurred())
		controller.queue.Add(key)
	}

	createVMI := func(vmi *v1.VirtualMachineInstance) {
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

	// Built per call: a few specs override controller.host after construction.
	arbiter := func() *Arbiter {
		return newTestArbiter(controller.BaseController, map[role]vmiController{roleTarget: controller})
	}

	sanityExecute := func() {
		controllertesting.SanityExecute(arbiter(), []cache.Store{
			controller.domainStore, controller.vmiStore,
		}, Default)
	}

	BeforeEach(func() {
		networkBindingPluginMemoryCalculator = &stubMemoryOverheadCalculator{}
		diskutils.MockDefaultOwnershipManager()

		wg = &sync.WaitGroup{}
		stop = make(chan struct{})
		eventChan = make(chan watch.Event, 100)
		shareDir := GinkgoT().TempDir()
		podsDir, err := os.MkdirTemp("", "")
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(os.RemoveAll, podsDir)
		certDir := GinkgoT().TempDir()

		vmiShareDir := GinkgoT().TempDir()
		ghostCacheDir := GinkgoT().TempDir()

		ghostRecordStore = virtcache.InitializeGhostRecordCache(virtcache.NewIterableCheckpointManager(ghostCacheDir, GinkgoT().TempDir()))

		Expect(os.MkdirAll(filepath.Join(vmiShareDir, "var", "run", "kubevirt"), 0755)).To(Succeed())

		cmdclient.SetPodsBaseDir(podsDir)

		store, err := certificates.GenerateSelfSignedCert(certDir, "test", "test")
		Expect(err).ToNot(HaveOccurred())

		tlsConfig := &tls.Config{
			InsecureSkipVerify: true,
			GetCertificate: func(info *tls.ClientHelloInfo) (certificate *tls.Certificate, e error) {
				return store.Current()
			},
		}

		vmiInformer, _ := testutils.NewFakeInformerFor(&v1.VirtualMachineInstance{})
		domainInformer, _ := testutils.NewFakeInformerFor(&api.Domain{})
		recorder = record.NewFakeRecorder(100)
		recorder.IncludeObject = true

		virtfakeClient = kubevirtfake.NewSimpleClientset()
		ctrl := gomock.NewController(GinkgoT())
		virtClient = kubecli.NewMockKubevirtClient(ctrl)
		virtClient.EXPECT().GeneratedKubeVirtClient().Return(virtfakeClient).AnyTimes()
		kv := &v1.KubeVirtConfiguration{
			DeveloperConfiguration: &v1.DeveloperConfiguration{
				FeatureGates: []string{featuregate.PasstBinding},
			},
		}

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

		mockHotplugVolumeMounter = hotplugvolume.NewMockVolumeMounter(ctrl)

		migrationProxy := migrationproxy.NewMigrationProxyManager(tlsConfig, tlsConfig, config)
		launcherClientManager := &launcherclients.MockLauncherClientManager{
			Initialized:      true,
			GhostRecordStore: ghostRecordStore,
		}
		migrationTargetPasstRepairHandler = &stubTargetPasstRepairHandler{isHandleMigrationTargetCalled: false}

		controller, _ = NewMigrationTargetController(
			recorder,
			virtClient,
			host,
			"127.1.1.1", // migration ip address
			workqueue.NewTypedRateLimitingQueueWithConfig(
				workqueue.DefaultTypedControllerRateLimiter[string](),
				workqueue.TypedRateLimitingQueueConfig[string]{Name: "virt-handler-target"},
			),
			virtcontroller.NewUIDTrackingControllerExpectations(virtcontroller.NewControllerExpectations()),
			launcherClientManager,
			vmiInformer,
			domainInformer,
			config,
			mockIsolationDetector,
			migrationProxy,
			"/tmp/%d",
			nil, // capabilities
			&netConfStub{},
			&netStatStub{},
			migrationTargetPasstRepairHandler,
			nil,
			nil,
			container_disk.NewMounter(mockIsolationDetector, checkpoint.NewSimpleCheckpointManager(GinkgoT().TempDir(), GinkgoT().TempDir()), config),
			mockHotplugVolumeMounter,
			networkBindingPluginMemoryCalculator,
		)

		vmiTestUUID = uuid.NewUUID()
		podTestUUID = uuid.NewUUID()
		sockFile = cmdclient.SocketFilePathOnHost(string(podTestUUID))
		Expect(os.MkdirAll(filepath.Dir(sockFile), 0755)).To(Succeed())
		f, err = os.Create(sockFile)
		Expect(err).ToNot(HaveOccurred())
		Expect(f.Close()).To(Succeed())

		mockQueue = testutils.NewMockWorkQueue(controller.queue)
		controller.queue = mockQueue

		wg.Add(1)

		go func() {
			err = notifyserver.RunServer(shareDir, stop, eventChan, nil, nil)
			wg.Done()
			Expect(err).ToNot(HaveOccurred())
		}()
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
		close(stop)
		wg.Wait()
	})

	It("should prepare migration target", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = "othernode"
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:   host,
			SourceNode:   "othernode",
			MigrationUID: "123",
		}
		vmi = addActivePods(vmi, podTestUUID, host)

		// something has to be listening to the cmd socket
		// for the proxy to work.
		Expect(os.MkdirAll(cmdclient.SocketDirectoryOnHost(string(podTestUUID)), os.ModePerm)).To(Succeed())

		socketFile := cmdclient.SocketFilePathOnHost(string(podTestUUID))
		Expect(os.RemoveAll(socketFile)).To(Succeed())
		socket, err := net.Listen("unix", socketFile)
		Expect(err).NotTo(HaveOccurred())
		defer socket.Close()

		client.EXPECT().SyncMigrationTarget(vmi, gomock.Any())
		createVMI(vmi)
		sanityExecute()
		testutils.ExpectEvent(recorder, VMIMigrationTargetPrepared)
		testutils.ExpectEvent(recorder, "Migration Target is listening")
		Expect(migrationTargetPasstRepairHandler.isHandleMigrationTargetCalled).Should(BeTrue())
	})

	It("should abort target prep if VMI is deleted", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = "othernode"
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:   host,
			SourceNode:   "othernode",
			MigrationUID: "123",
		}
		now := metav1.Time{Time: time.Now()}
		vmi.DeletionTimestamp = &now
		vmi = addActivePods(vmi, podTestUUID, host)

		createVMI(vmi)

		// something has to be listening to the cmd socket
		// for the proxy to work.
		Expect(os.MkdirAll(cmdclient.SocketDirectoryOnHost(string(podTestUUID)), os.ModePerm)).To(Succeed())

		socketFile := cmdclient.SocketFilePathOnHost(string(podTestUUID))
		Expect(os.RemoveAll(socketFile)).To(Succeed())
		socket, err := net.Listen("unix", socketFile)
		Expect(err).NotTo(HaveOccurred())
		defer socket.Close()

		// since a random port is generated, we have to create the proxy
		// here in order to know what port will be in the update.
		err = controller.handleTargetMigrationProxy(vmi)
		Expect(err).NotTo(HaveOccurred())

		destSrcPorts := controller.migrationProxy.GetTargetListenerPorts(string(vmi.UID))
		updatedVmi := vmi.DeepCopy()
		updatedVmi.Status.MigrationState.TargetNodeAddress = controller.migrationIpAddress
		updatedVmi.Status.MigrationState.TargetDirectMigrationNodePorts = destSrcPorts

		sanityExecute()
	})

	It("should hotplug memory in post-migration when target pod has the required conditions", func() {
		conditionManager := virtcontroller.NewVirtualMachineInstanceConditionManager()

		initialMemory := resource.MustParse("512Mi")
		requestedMemory := resource.MustParse("1Gi")

		vmi := api2.NewMinimalVMI("testvmi")
		vmi.Spec.Domain.Memory = &v1.Memory{
			Guest: &requestedMemory,
		}
		vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = requestedMemory
		vmi.Status.Memory = &v1.MemoryStatus{
			GuestAtBoot:    &initialMemory,
			GuestCurrent:   &initialMemory,
			GuestRequested: &initialMemory,
		}

		targetPodMemory := hypervisor.NewLauncherHypervisorResources(v1.KvmHypervisorName).GetMemoryOverhead(vmi, runtime.GOARCH, nil)
		targetPodMemory.Add(requestedMemory)
		vmi.Labels = map[string]string{
			v1.VirtualMachinePodMemoryRequestsLabel: targetPodMemory.String(),
		}

		condition := &v1.VirtualMachineInstanceCondition{
			Type:   v1.VirtualMachineInstanceMemoryChange,
			Status: k8sv1.ConditionTrue,
		}
		conditionManager.UpdateCondition(vmi, condition)

		client.EXPECT().SyncVirtualMachineMemory(vmi, gomock.Any())

		Expect(controller.hotplugMemory(vmi, client)).To(Succeed())

		Expect(vmi).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineInstanceMemoryChange))
		Expect(v1.VirtualMachinePodMemoryRequestsLabel).ToNot(BeKeyOf(vmi.Labels))
		Expect(vmi.Status.Memory.GuestRequested).To(Equal(vmi.Spec.Domain.Memory.Guest))
		Expect(networkBindingPluginMemoryCalculator.calculatedMemoryOverhead).To(BeTrue())
	})

	It("should not hotplug memory if target pod does not have enough memory", func() {
		conditionManager := virtcontroller.NewVirtualMachineInstanceConditionManager()

		initialMemory := resource.MustParse("512Mi")
		requestedMemory := resource.MustParse("1Gi")

		vmi := api2.NewMinimalVMI("testvmi")
		vmi.Spec.Domain.Memory = &v1.Memory{
			Guest: &requestedMemory,
		}
		vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = requestedMemory

		vmi.Status.Memory = &v1.MemoryStatus{
			GuestAtBoot:    &initialMemory,
			GuestCurrent:   &initialMemory,
			GuestRequested: &initialMemory,
		}
		vmi.Labels = map[string]string{
			v1.VirtualMachinePodMemoryRequestsLabel: initialMemory.String(),
		}

		condition := &v1.VirtualMachineInstanceCondition{
			Type:   v1.VirtualMachineInstanceMemoryChange,
			Status: k8sv1.ConditionTrue,
		}
		conditionManager.UpdateCondition(vmi, condition)

		Expect(controller.hotplugMemory(vmi, client)).ToNot(Succeed())

		Expect(vmi).To(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineInstanceMemoryChange))
		Expect(v1.VirtualMachinePodMemoryRequestsLabel).ToNot(BeKeyOf(vmi.Labels))
		Expect(vmi.Status.Memory.GuestRequested).ToNot(Equal(vmi.Spec.Domain.Memory.Guest))
	})

	It("should set HotMemoryChange condition to False if memory hotplug fails", func() {
		conditionManager := virtcontroller.NewVirtualMachineInstanceConditionManager()

		initialMemory := resource.MustParse("512Mi")
		requestedMemory := resource.MustParse("1Gi")

		vmi := api2.NewMinimalVMI("testvmi")
		vmi.Spec.Domain.Memory = &v1.Memory{
			Guest: &requestedMemory,
		}
		vmi.Spec.Domain.Resources.Requests[k8sv1.ResourceMemory] = requestedMemory
		vmi.Status.Memory = &v1.MemoryStatus{
			GuestAtBoot:    &initialMemory,
			GuestCurrent:   &initialMemory,
			GuestRequested: &initialMemory,
		}
		vmi.Spec.Architecture = "amd64"

		targetPodMemory := hypervisor.NewLauncherHypervisorResources(v1.KvmHypervisorName).GetMemoryOverhead(vmi, runtime.GOARCH, nil)
		targetPodMemory.Add(requestedMemory)
		vmi.Labels = map[string]string{
			v1.VirtualMachinePodMemoryRequestsLabel: targetPodMemory.String(),
		}

		condition := &v1.VirtualMachineInstanceCondition{
			Type:   v1.VirtualMachineInstanceMemoryChange,
			Status: k8sv1.ConditionTrue,
		}
		conditionManager.UpdateCondition(vmi, condition)

		client.EXPECT().SyncVirtualMachineMemory(vmi, gomock.Any()).Return(fmt.Errorf("hotplug failure"))

		Expect(controller.hotplugMemory(vmi, client)).ToNot(Succeed())

		Expect(vmi).To(matcher.HaveConditionFalseWithReason(v1.VirtualMachineInstanceMemoryChange, "Memory Hotplug Failed"))
		Expect(v1.VirtualMachinePodMemoryRequestsLabel).ToNot(BeKeyOf(vmi.Labels))
		Expect(vmi.Status.Memory.GuestRequested).ToNot(Equal(vmi.Spec.Domain.Memory.Guest))
	})

	It("migration should be acked when successful", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = "othernode"
		controller.host = "othernode"
		nowTimeStamp := metav1.Now()
		startTimestamp := metav1.NewTime(nowTimeStamp.Add(-1 * time.Minute))
		vmi.Status.Interfaces = make([]v1.VirtualMachineInstanceNetworkInterface, 0)
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:                     "othernode",
			TargetNodeAddress:              "127.0.0.1:12345",
			SourceNode:                     host,
			MigrationUID:                   "123",
			TargetNodeDomainDetected:       true,
			TargetNodeDomainReadyTimestamp: &nowTimeStamp,
			StartTimestamp:                 &startTimestamp,
		}

		domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
		domain.Status.Status = api.Running
		domain.Status.Reason = api.ReasonMigrated

		domain.Spec.Metadata.KubeVirt.Migration = &api.MigrationMetadata{
			UID:            "123",
			StartTimestamp: &startTimestamp,
			EndTimestamp:   new(nowTimeStamp),
		}

		addVMI(vmi, domain)

		sanityExecute()

		testutils.ExpectEvent(recorder, "The VirtualMachineInstance migrated to node")
		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedVMI.Labels).To(HaveKeyWithValue(v1.NodeNameLabel, "othernode"))
		Expect(updatedVMI.Labels).ToNot(HaveKey(v1.OutdatedLauncherImageLabel))
		Expect(updatedVMI.Status.LauncherContainerImageVersion).To(BeEmpty())
		Expect(updatedVMI.Status.NodeName).To(Equal("othernode"))
		Expect(updatedVMI.Status.EvacuationNodeName).To(BeEmpty())
		Expect(updatedVMI.Status.MigrationState.Completed).To(BeFalse())
		Expect(updatedVMI.Status.Interfaces).To(BeEmpty())
	})

	It("should always remove the VirtualMachineInstanceVCPUChange condition even if hotplug CPU has failed", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.NodeNameLabel] = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host

		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:                     host,
			TargetNodeAddress:              "127.0.0.1:12345",
			SourceNode:                     "othernode",
			MigrationUID:                   "123",
			TargetNodeDomainDetected:       true,
			TargetNodeDomainReadyTimestamp: new(metav1.Now()),
			StartTimestamp:                 new(metav1.NewTime(metav1.Now().Add(-1 * time.Minute))),
			EndTimestamp:                   new(metav1.Now()),
		}

		cpuTopology := &v1.CPU{
			Sockets: 1,
			Cores:   1,
			Threads: 1,
		}
		vmi.Spec.Domain.CPU = cpuTopology
		vmi.Status.Conditions = append(vmi.Status.Conditions, v1.VirtualMachineInstanceCondition{
			Type:   v1.VirtualMachineInstanceVCPUChange,
			Status: k8sv1.ConditionTrue,
		})
		vmi.Status.CurrentCPUTopology = &v1.CPUTopology{
			Cores:   cpuTopology.Cores,
			Sockets: cpuTopology.Sockets,
			Threads: cpuTopology.Threads,
		}

		domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
		domain.Status.Status = api.Running

		domain.Spec.Metadata.KubeVirt.Migration = &api.MigrationMetadata{
			UID:            "123",
			StartTimestamp: new(metav1.NewTime(metav1.Now().Add(-1 * time.Minute))),
			EndTimestamp:   new(metav1.Now()),
		}

		addVMI(vmi, domain)

		client.EXPECT().Ping().AnyTimes()
		client.EXPECT().FinalizeVirtualMachineMigration(gomock.Any(), gomock.Any())
		client.EXPECT().SyncVirtualMachineCPUs(gomock.Any(), gomock.Any()).Return(fmt.Errorf("some error"))

		sanityExecute()

		testutils.ExpectEvent(recorder, "failed to change vCPUs")
		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedVMI.Status.CurrentCPUTopology).NotTo(BeNil())
		Expect(updatedVMI.Status.Conditions).NotTo(ContainElement(MatchFields(IgnoreExtras, Fields{
			"Type": Equal(v1.VirtualMachineInstanceVCPUChange),
		})))
	})

	It("should hotplug CPU in post-migration when target pod has the required conditions", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		pastTime := metav1.NewTime(metav1.Now().Add(time.Duration(-10) * time.Second))
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:                     host,
			TargetNodeAddress:              "127.0.0.1:12345",
			SourceNode:                     "othernode",
			MigrationUID:                   "123",
			TargetNodeDomainDetected:       true,
			TargetNodeDomainReadyTimestamp: new(metav1.Now()),
			StartTimestamp:                 &pastTime,
			EndTimestamp:                   new(metav1.Now()),
		}
		cpuTopology := &v1.CPU{
			Sockets: 1,
			Cores:   1,
			Threads: 1,
		}

		vmi.Spec.Domain.CPU = cpuTopology

		vmi.Status.Conditions = append(vmi.Status.Conditions, v1.VirtualMachineInstanceCondition{
			Type:   v1.VirtualMachineInstanceVCPUChange,
			Status: k8sv1.ConditionTrue,
		})

		domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
		domain.Status.Status = api.Running

		domain.Spec.Metadata.KubeVirt.Migration = &api.MigrationMetadata{
			UID:            "123",
			StartTimestamp: &pastTime,
			EndTimestamp:   new(metav1.Now()),
		}

		addVMI(vmi, domain)

		client.EXPECT().Ping().AnyTimes()
		client.EXPECT().FinalizeVirtualMachineMigration(gomock.Any(), gomock.Any())
		client.EXPECT().SyncVirtualMachineCPUs(gomock.Any(), gomock.Any())

		sanityExecute()

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedVMI.Status.CurrentCPUTopology).NotTo(BeNil())
		Expect(updatedVMI.Status.Conditions).NotTo(ContainElement(MatchFields(IgnoreExtras, Fields{
			"Type": Equal(v1.VirtualMachineInstanceVCPUChange),
		})))
	})

	It("migration should be marked as completed after finalization", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.Interfaces = make([]v1.VirtualMachineInstanceNetworkInterface, 0)
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:                     host,
			TargetNodeAddress:              "127.0.0.1:12345",
			SourceNode:                     "othernode",
			MigrationUID:                   "123",
			TargetNodeDomainDetected:       true,
			TargetNodeDomainReadyTimestamp: new(metav1.Now()),
			StartTimestamp:                 new(metav1.NewTime(metav1.Now().Add(-1 * time.Minute))),
			EndTimestamp:                   new(metav1.Now()),
		}

		domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
		domain.Status.Status = api.Running

		domain.Spec.Metadata.KubeVirt.Migration = &api.MigrationMetadata{
			UID:            "123",
			StartTimestamp: new(metav1.NewTime(metav1.Now().Add(-1 * time.Minute))),
			EndTimestamp:   new(metav1.Now()),
		}

		addVMI(vmi, domain)

		client.EXPECT().Ping().AnyTimes()
		client.EXPECT().FinalizeVirtualMachineMigration(gomock.Any(), gomock.Any()).Return(nil)

		sanityExecute()

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedVMI.Status.MigrationState.Completed).To(BeTrue())
	})

	It("should set CBT to Initializing after migration finalization when CBT was Enabled", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.Interfaces = make([]v1.VirtualMachineInstanceNetworkInterface, 0)
		// Set CBT to Enabled before migration
		cbt.SetCBTState(&vmi.Status.ChangedBlockTracking, v1.ChangedBlockTrackingEnabled)
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:                     host,
			TargetNodeAddress:              "127.0.0.1:12345",
			SourceNode:                     "othernode",
			MigrationUID:                   "123",
			TargetNodeDomainDetected:       true,
			TargetNodeDomainReadyTimestamp: new(metav1.Now()),
			StartTimestamp:                 new(metav1.NewTime(metav1.Now().Add(-1 * time.Minute))),
			EndTimestamp:                   new(metav1.Now()),
		}

		domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
		domain.Status.Status = api.Running

		domain.Spec.Metadata.KubeVirt.Migration = &api.MigrationMetadata{
			UID:            "123",
			StartTimestamp: new(metav1.NewTime(metav1.Now().Add(-1 * time.Minute))),
			EndTimestamp:   new(metav1.Now()),
		}

		addVMI(vmi, domain)

		client.EXPECT().Ping().AnyTimes()
		client.EXPECT().FinalizeVirtualMachineMigration(gomock.Any(), gomock.Any()).Return(nil)

		sanityExecute()

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedVMI.Status.MigrationState.Completed).To(BeTrue())
		// CBT should be set to Initializing to trigger checkpoint redefinition
		Expect(cbt.CBTState(updatedVMI.Status.ChangedBlockTracking)).To(Equal(v1.ChangedBlockTrackingInitializing))
	})

	It("should signal target pod to early exit on failed migration", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = "othernode"
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:   host,
			SourceNode:   "othernode",
			MigrationUID: "123",
			Failed:       true,
			EndTimestamp: new(metav1.Now()),
		}
		vmi = addActivePods(vmi, podTestUUID, host)

		createVMI(vmi)

		client.EXPECT().SignalTargetPodCleanup(vmi)
		sanityExecute()
	})

	It("should release the target node claim when a migration fails before its domain ran", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = "othernode"
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:   host,
			SourceNode:   "othernode",
			MigrationUID: "123",
			Failed:       true,
			Completed:    true,
			EndTimestamp: new(metav1.Now()),
		}
		vmi = addActivePods(vmi, podTestUUID, host)

		// The target domain was defined but never ran. finalCleanup still has to be
		// reached: dropping the migration target node label is how this node hands the
		// VMI back, and nothing else removes it.
		domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
		domain.Status.Status = api.Shutoff
		addVMI(vmi, domain)

		client.EXPECT().SignalTargetPodCleanup(gomock.Any())
		arbiter().Execute()

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedVMI.Labels).ToNot(HaveKey(v1.MigrationTargetNodeNameLabel))
		Expect(migrationTargetOwns(updatedVMI, host)).To(BeFalse())
	})

	It("should wait for source abort completion before marking migration failed on target", func() {
		const targetMigrationUID = types.UID("target-migration-uid")

		start := metav1.Now()
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Scheduled
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.MigrationState = decentralizedTargetAbortMigrationState(targetMigrationUID, host, "othernode", start, true)
		vmi = addActivePods(vmi, podTestUUID, host)
		createVMI(vmi)

		arbiter().Execute()

		inProgressVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(inProgressVMI.Status.MigrationState.EndTimestamp).To(BeNil())
		Expect(inProgressVMI.Status.MigrationState.Completed).To(BeFalse())

		// Simulate the sync controller copying source abort completion onto the target VMI.
		sourceEnd := metav1.Now()
		inProgressVMI.Status.MigrationState.EndTimestamp = &sourceEnd
		_, err = virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Update(context.TODO(), inProgressVMI, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(controller.vmiStore.Update(inProgressVMI)).To(Succeed())
		key, err := virtcontroller.KeyFunc(inProgressVMI)
		Expect(err).NotTo(HaveOccurred())
		// Re-enqueue the VMI as the informer would after the status patch. The first
		// Execute() returned early and only scheduled a delayed retry via AddAfter;
		// without this the queue would be empty until that timer fires.
		controller.queue.Add(key)

		client.EXPECT().SignalTargetPodCleanup(gomock.Any())
		arbiter().Execute()

		testutils.ExpectEvent(recorder, VMIAbortingMigration)

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedVMI.Status.MigrationState.Failed).To(BeTrue())
		Expect(updatedVMI.Status.MigrationState.Completed).To(BeTrue())
		Expect(updatedVMI.Status.MigrationState.EndTimestamp).NotTo(BeNil())
		Expect(updatedVMI.Status.MigrationState.AbortStatus).To(Equal(v1.MigrationAbortSucceeded))
		Expect(updatedVMI.Status.MigrationState.FailureReason).To(Equal("Live migration has been aborted"))
	})

	It("should mark migration failed from domain metadata when abort is requested on target", func() {
		const (
			targetMigrationUID  = types.UID("target-migration-uid")
			domainFailureReason = "target domain reported migration abort via libvirt"
		)

		start := metav1.Now()
		domainEnd := metav1.Now()
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Scheduled
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.MigrationState = decentralizedTargetAbortMigrationState(targetMigrationUID, host, "othernode", start, true)
		vmi = addActivePods(vmi, podTestUUID, host)

		domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
		domain.Status.Status = api.Shutoff
		domain.Spec.Metadata.KubeVirt.Migration = &api.MigrationMetadata{
			UID:            targetMigrationUID,
			StartTimestamp: &start,
			EndTimestamp:   &domainEnd,
			Failed:         true,
			AbortStatus:    string(v1.MigrationAbortSucceeded),
			FailureReason:  domainFailureReason,
		}
		addVMI(vmi, domain)

		client.EXPECT().SignalTargetPodCleanup(gomock.Any())
		arbiter().Execute()

		testutils.ExpectEvent(recorder, domainFailureReason)
		Expect(recorder.Events).NotTo(Receive(ContainSubstring(VMIAbortingMigration)))

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedVMI.Status.MigrationState.Failed).To(BeTrue())
		Expect(updatedVMI.Status.MigrationState.Completed).To(BeTrue())
		Expect(updatedVMI.Status.MigrationState.EndTimestamp).To(Equal(&domainEnd))
		Expect(updatedVMI.Status.MigrationState.AbortStatus).To(Equal(v1.MigrationAbortSucceeded))
		Expect(updatedVMI.Status.MigrationState.FailureReason).To(Equal(domainFailureReason))
	})

	It("should not mark migration failed while domain is still active on target", func() {
		const targetMigrationUID = types.UID("target-migration-uid")

		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		start := metav1.Now()
		vmi.Status.MigrationState = decentralizedTargetAbortMigrationState(targetMigrationUID, host, "othernode", start, true)
		vmi = addActivePods(vmi, podTestUUID, host)

		domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
		domain.Status.Status = api.Running
		addVMI(vmi, domain)

		arbiter().Execute()

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedVMI.Status.MigrationState.Failed).To(BeFalse())
		Expect(updatedVMI.Status.MigrationState.Completed).To(BeFalse())
		Expect(updatedVMI.Status.MigrationState.EndTimestamp).To(BeNil())
		Expect(recorder.Events).NotTo(Receive(ContainSubstring(VMIAbortingMigration)))
	})

	It("should not re-handle abort when migration is already marked failed", func() {
		const (
			targetMigrationUID  = types.UID("target-migration-uid")
			domainFailureReason = "target domain reported migration abort via libvirt"
		)

		start := metav1.Now()
		end := metav1.Now()
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Scheduled
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.MigrationState = decentralizedTargetAbortMigrationState(targetMigrationUID, host, "othernode", start, true)
		vmi.Status.MigrationState.Failed = true
		vmi.Status.MigrationState.Completed = true
		vmi.Status.MigrationState.EndTimestamp = &end
		vmi.Status.MigrationState.AbortStatus = v1.MigrationAbortSucceeded
		vmi.Status.MigrationState.FailureReason = domainFailureReason
		vmi = addActivePods(vmi, podTestUUID, host)

		domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
		domain.Status.Status = api.Shutoff
		domain.Spec.Metadata.KubeVirt.Migration = &api.MigrationMetadata{
			UID:            targetMigrationUID,
			StartTimestamp: &start,
			EndTimestamp:   &end,
			Failed:         true,
			AbortStatus:    string(v1.MigrationAbortSucceeded),
			FailureReason:  domainFailureReason,
		}
		addVMI(vmi, domain)

		stateBefore := vmi.Status.MigrationState.DeepCopy()
		Expect(controller.handleDecentralizedMigrationAbort(vmi, domain)).To(Succeed())
		Expect(vmi.Status.MigrationState).To(Equal(stateBefore))
		Expect(recorder.Events).NotTo(Receive())
	})

	Context("when decentralized target migration is cancelled while source is still migrating", func() {
		const (
			targetMigrationUID        = types.UID("target-migration-uid")
			decentralizedSourceVMIUID = types.UID("source-vmi-uid")
		)

		setupDecentralizedTargetAbortWithProxy := func() string {
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Annotations = map[string]string{v1.CreateMigrationTarget: "true"}
			vmi.Status.Phase = v1.WaitingForSync
			vmi.Labels = make(map[string]string)
			vmi.Status.NodeName = host
			vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
			vmi.Status.MigrationTransport = v1.MigrationTransportUnix

			start := metav1.Now()
			vmi.Status.MigrationState = decentralizedTargetAbortMigrationState(targetMigrationUID, host, "othernode", start, true)
			Expect(vmi.Status.MigrationState.EndTimestamp).To(BeNil())

			vmi = addActivePods(vmi, podTestUUID, host)
			createVMI(vmi)

			Expect(os.MkdirAll(cmdclient.SocketDirectoryOnHost(string(podTestUUID)), os.ModePerm)).To(Succeed())
			socketFile := cmdclient.SocketFilePathOnHost(string(podTestUUID))
			Expect(os.RemoveAll(socketFile)).To(Succeed())
			socket, err := net.Listen("unix", socketFile)
			Expect(err).NotTo(HaveOccurred())
			GinkgoT().Cleanup(func() { socket.Close() })

			Expect(controller.handleTargetMigrationProxy(vmi)).To(Succeed())
			proxyKey := string(decentralizedSourceVMIUID)
			Expect(controller.migrationProxy.GetTargetListenerPorts(proxyKey)).NotTo(BeEmpty())

			return proxyKey
		}

		// Target VMIM deleted while source migration is still running. The target must
		// not tear down the migration proxy until source abort completion is synced.
		It("does not finalize target abort until source migration has completed", func() {
			proxyKey := setupDecentralizedTargetAbortWithProxy()

			arbiter().Execute()

			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), "testvmi", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.MigrationState.EndTimestamp).To(BeNil())
			Expect(updatedVMI.Status.MigrationState.Completed).To(BeFalse())
			Expect(controller.migrationProxy.GetTargetListenerPorts(proxyKey)).NotTo(BeEmpty())

			sourceEnd := metav1.Now()
			updatedVMI.Status.MigrationState.EndTimestamp = &sourceEnd
			_, err = virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Update(context.TODO(), updatedVMI, metav1.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(controller.vmiStore.Update(updatedVMI)).To(Succeed())
			key, err := virtcontroller.KeyFunc(updatedVMI)
			Expect(err).NotTo(HaveOccurred())
			controller.queue.Add(key)

			client.EXPECT().SignalTargetPodCleanup(gomock.Any())
			sanityExecute()

			updatedVMI, err = virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), "testvmi", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.MigrationState.Failed).To(BeTrue())
			Expect(updatedVMI.Status.MigrationState.Completed).To(BeTrue())
			Expect(updatedVMI.Status.MigrationState.AbortStatus).To(Equal(v1.MigrationAbortSucceeded))
			Expect(updatedVMI.Status.MigrationState.FailureReason).To(Equal("Live migration has been aborted"))
			Expect(controller.migrationProxy.GetTargetListenerPorts(proxyKey)).To(BeEmpty())
		})

		It("should keep the migration proxy listening until the source abort has completed", func() {
			proxyKey := setupDecentralizedTargetAbortWithProxy()

			arbiter().Execute()

			Expect(controller.migrationProxy.GetTargetListenerPorts(proxyKey)).NotTo(BeEmpty())

			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), "testvmi", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.MigrationState.EndTimestamp).To(BeNil())
			Expect(updatedVMI.Status.MigrationState.Completed).To(BeFalse())
		})
	})

	Describe("processVMI when migration proxy is listening during abort", func() {
		setupTargetAbortMigrationProxy := func(vmi *v1.VirtualMachineInstance) string {
			vmi = addActivePods(vmi, podTestUUID, host)

			Expect(os.MkdirAll(cmdclient.SocketDirectoryOnHost(string(podTestUUID)), os.ModePerm)).To(Succeed())
			socketFile := cmdclient.SocketFilePathOnHost(string(podTestUUID))
			Expect(os.RemoveAll(socketFile)).To(Succeed())
			socket, err := net.Listen("unix", socketFile)
			Expect(err).NotTo(HaveOccurred())
			GinkgoT().Cleanup(func() { socket.Close() })

			Expect(controller.handleTargetMigrationProxy(vmi)).To(Succeed())
			proxyKey := migrationProxyKey(vmi)
			Expect(controller.migrationProxy.GetTargetListenerPorts(proxyKey)).NotTo(BeEmpty())
			return proxyKey
		}

		It("returns early for decentralized abort so source-abort wait stays in handleDecentralizedMigrationAbort", func() {
			const targetMigrationUID = types.UID("target-migration-uid")

			start := metav1.Now()
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Annotations = map[string]string{v1.CreateMigrationTarget: "true"}
			vmi.Status.MigrationTransport = v1.MigrationTransportUnix
			vmi.Labels = map[string]string{v1.MigrationTargetNodeNameLabel: host}
			vmi.Status.MigrationState = decentralizedTargetAbortMigrationState(targetMigrationUID, host, "othernode", start, true)
			Expect(vmi.IsDecentralizedMigration()).To(BeTrue())

			setupTargetAbortMigrationProxy(vmi)

			launcherClients := controller.launcherClients.(*launcherclients.MockLauncherClientManager)
			launcherClients.UnResponsive = true

			err, skipExpectations := controller.processVMI(vmi)
			Expect(err).NotTo(HaveOccurred())
			Expect(skipExpectations).To(BeTrue(), "decentralized abort must take the prepared-target early return")
		})

		It("falls through for centralized abort so checkLauncherClient runs", func() {
			start := metav1.Now()
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Running
			vmi.Labels = map[string]string{v1.MigrationTargetNodeNameLabel: host}
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode:     host,
				SourceNode:     "othernode",
				MigrationUID:   "centralized-migration-uid",
				StartTimestamp: &start,
				AbortRequested: true,
			}
			Expect(vmi.IsDecentralizedMigration()).To(BeFalse())

			setupTargetAbortMigrationProxy(vmi)

			launcherClients := controller.launcherClients.(*launcherclients.MockLauncherClientManager)
			launcherClients.UnResponsive = true

			err, skipExpectations := controller.processVMI(vmi)
			Expect(err).To(MatchError(ContainSubstring("unresponsive command server")))
			Expect(skipExpectations).To(BeFalse(), "centralized abort must not take the prepared-target early return")
		})
	})

	It("should not accidentally update VMI spec on cleanup", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.Spec.Volumes = []v1.Volume{
			{
				Name: "testvol",
				VolumeSource: v1.VolumeSource{
					PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{ClaimName: "testclaim"},
					},
				},
			},
		}
		vmi.Status.VolumeStatus = []v1.VolumeStatus{
			{
				Name: "testvol",
				PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
					ClaimName:  "testclaim",
					VolumeMode: new(k8sv1.PersistentVolumeFilesystem),
					Capacity: k8sv1.ResourceList{
						k8sv1.ResourceStorage: resource.MustParse("1Gi"),
					},
					Requests: k8sv1.ResourceList{
						k8sv1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
		}
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = "othernode"
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:   host,
			SourceNode:   "othernode",
			MigrationUID: "123",
			Failed:       true,
			EndTimestamp: new(metav1.Now()),
		}
		vmi = addActivePods(vmi, podTestUUID, host)

		createVMI(vmi)

		client.EXPECT().SignalTargetPodCleanup(vmi)
		originalVMI := vmi.DeepCopy()
		sanityExecute()

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		// Update occurred for labels but not spec
		Expect(updatedVMI.Spec.Volumes).To(Equal(originalVMI.Spec.Volumes))
		Expect(updatedVMI.Labels).To(Not(HaveKey(v1.MigrationTargetNodeNameLabel)))
	})

	It("should preserve CreateMigrationTarget annotation on failed migration cleanup", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Annotations = map[string]string{
			v1.CreateMigrationTarget: "true",
		}
		vmi.Status.NodeName = "othernode"
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:   host,
			SourceNode:   "othernode",
			MigrationUID: "123",
			Failed:       true,
			EndTimestamp: new(metav1.Now()),
		}
		vmi = addActivePods(vmi, podTestUUID, host)

		createVMI(vmi)

		client.EXPECT().SignalTargetPodCleanup(vmi)
		sanityExecute()

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMI.Labels).To(Not(HaveKey(v1.MigrationTargetNodeNameLabel)))
		Expect(updatedVMI.Annotations).To(HaveKey(v1.CreateMigrationTarget))
	})

	It("should preserve ghost record on successful migration cleanup", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		pastTime := metav1.NewTime(metav1.Now().Add(time.Duration(-10) * time.Second))
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:               host,
			TargetNodeAddress:        "127.0.0.1:12345",
			SourceNode:               "othernode",
			MigrationUID:             "123",
			TargetNodeDomainDetected: true,
			StartTimestamp:           &pastTime,
			EndTimestamp:             new(metav1.Now()),
			Completed:                true,
		}

		domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
		domain.Status.Status = api.Running
		domain.Spec.Metadata.KubeVirt.Migration = &api.MigrationMetadata{
			UID:            "123",
			StartTimestamp: &pastTime,
			EndTimestamp:   new(metav1.Now()),
		}

		Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed())
		addVMI(vmi, domain)

		client.EXPECT().FinalizeVirtualMachineMigration(gomock.Any(), gomock.Any()).Return(nil)
		sanityExecute()

		Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeTrue())
	})

	It("should remove ghost record on failed migration cleanup", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = "othernode"
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:   host,
			SourceNode:   "othernode",
			MigrationUID: "123",
			Failed:       true,
			Completed:    true,
			EndTimestamp: new(metav1.Now()),
		}
		vmi = addActivePods(vmi, podTestUUID, host)

		Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed())
		createVMI(vmi)

		client.EXPECT().SignalTargetPodCleanup(vmi)
		sanityExecute()

		Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeFalse())
	})

	failedMigrationTargetVMI := func() *v1.VirtualMachineInstance {
		vmi := libvmi.New(
			libvmi.WithName("testvmi"),
			libvmi.WithNamespace(metav1.NamespaceDefault),
			libvmi.WithUID(vmiTestUUID),
			libvmi.WithMemoryRequest("8192Ki"),
			libvmi.WithLabel(v1.MigrationTargetNodeNameLabel, host),
			libvmistatus.WithStatus(libvmistatus.New(
				libvmistatus.WithPhase(v1.Running),
				libvmistatus.WithNodeName("othernode"),
				libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
					TargetNode:   host,
					SourceNode:   "othernode",
					MigrationUID: "123",
					Failed:       true,
					Completed:    true,
					EndTimestamp: pointer.P(metav1.Now()),
				}),
				libvmistatus.WithActivePod(podTestUUID, host),
			)),
		)
		vmi.ResourceVersion = "1"
		return vmi
	}

	It("keeps the migration-target label and the ghost record when closing the launcher client fails", func() {
		vmi := failedMigrationTargetVMI()

		Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed())
		createVMI(vmi)

		launcherClients := controller.launcherClients.(*launcherclients.MockLauncherClientManager)
		launcherClients.CloseLauncherClientError = fmt.Errorf("checkpoint delete failed")

		client.EXPECT().SignalTargetPodCleanup(vmi)
		sanityExecute()

		Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeTrue())

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMI.Labels).To(HaveKey(v1.MigrationTargetNodeNameLabel))
	})

	It("finishes failed-migration cleanup when the target launcher is already gone", func() {
		vmi := failedMigrationTargetVMI()

		Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed())
		createVMI(vmi)

		// The target launcher exited during an earlier cleanup pass, so it can no
		// longer be reached. Only SignalTargetPodCleanup needs it, and the gomock
		// controller fails the spec if that call is attempted anyway.
		launcherClients := controller.launcherClients.(*launcherclients.MockLauncherClientManager)
		launcherClients.Client = nil

		sanityExecute()

		// Cleanup must still complete: without this, the retry after a failed close
		// can never remove the label, and the ghost record leaks permanently.
		Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeFalse())

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMI.Labels).ToNot(HaveKey(v1.MigrationTargetNodeNameLabel))
	})

	It("finishes failed-migration cleanup with hotplug volumes when the target launcher is already gone", func() {
		vmi := failedMigrationTargetVMI()
		vmi.Status.MigrationState.TargetAttachmentPodUID = "attachment-pod-uid"

		Expect(ghostRecordStore.Add(vmi.Namespace, vmi.Name, sockFile, vmi.UID)).To(Succeed())
		createVMI(vmi)

		launcherClients := controller.launcherClients.(*launcherclients.MockLauncherClientManager)
		launcherClients.Client = nil

		// Building a cgroup manager detects isolation through the launcher socket,
		// which is gone once the target pod exits. Without tolerance here the retry
		// dies in unmountVolumes instead of GetLauncherClient - the same wedge, one
		// step later.
		controller.getCgroupManager = func(_ *v1.VirtualMachineInstance, _ string, _ hypervisor.HypervisorNodeInformation, _ bool) (cgroup.Manager, error) {
			return nil, fmt.Errorf("No command socket found for vmi %s", vmi.UID)
		}

		mockHotplugVolumeMounter.EXPECT().UnmountAll(gomock.Any(), gomock.Nil()).Return(nil)

		sanityExecute()

		Expect(ghostRecordStore.Exists(vmi.Namespace, vmi.Name)).To(BeFalse())

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMI.Labels).ToNot(HaveKey(v1.MigrationTargetNodeNameLabel))
	})

	It("should remove CreateMigrationTarget annotation on successful migration cleanup", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Annotations = map[string]string{
			v1.CreateMigrationTarget: "true",
		}
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = host
		pastTime := metav1.NewTime(metav1.Now().Add(time.Duration(-10) * time.Second))
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:               host,
			TargetNodeAddress:        "127.0.0.1:12345",
			SourceNode:               "othernode",
			MigrationUID:             "123",
			TargetNodeDomainDetected: true,
			StartTimestamp:           &pastTime,
			EndTimestamp:             new(metav1.Now()),
			Completed:                true,
		}
		vmi = addActivePods(vmi, podTestUUID, host)

		createVMI(vmi)

		client.EXPECT().FinalizeVirtualMachineMigration(vmi, gomock.Any())
		sanityExecute()

		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedVMI.Labels).To(Not(HaveKey(v1.MigrationTargetNodeNameLabel)))
		Expect(updatedVMI.Annotations).To(Not(HaveKey(v1.CreateMigrationTarget)))
	})

	Context("migrationProxyKey", func() {
		It("should return the VMI UID for regular migrations", func() {
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = "local-uid"
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode: "node-1",
			}
			Expect(migrationProxyKey(vmi)).To(Equal("local-uid"))
		})

		It("should return the VMI UID when MigrationState is nil", func() {
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = "local-uid"
			Expect(migrationProxyKey(vmi)).To(Equal("local-uid"))
		})

		It("should return the source VMI UID for decentralized UNIX transport migrations", func() {
			sourceUID := types.UID("source-uid")
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = "target-uid"
			vmi.Annotations = map[string]string{v1.CreateMigrationTarget: "true"}
			vmi.Status.MigrationTransport = v1.MigrationTransportUnix
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode: "node-1",
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:                      "source-node",
						VirtualMachineInstanceUID: &sourceUID,
					},
				},
			}
			Expect(migrationProxyKey(vmi)).To(Equal("source-uid"))
		})

		It("should return the VMI UID for decentralized non-UNIX transport migrations", func() {
			sourceUID := types.UID("source-uid")
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = "target-uid"
			vmi.Annotations = map[string]string{v1.CreateMigrationTarget: "true"}
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode: "node-1",
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:                      "source-node",
						VirtualMachineInstanceUID: &sourceUID,
					},
				},
			}
			Expect(migrationProxyKey(vmi)).To(Equal("target-uid"))
		})

		It("should return the VMI UID when SourceState has no VirtualMachineInstanceUID", func() {
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = "local-uid"
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode: "node-1",
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node: "source-node",
					},
				},
			}
			Expect(migrationProxyKey(vmi)).To(Equal("local-uid"))
		})
	})
})

type stubTargetPasstRepairHandler struct {
	isHandleMigrationTargetCalled bool
}

func (s *stubTargetPasstRepairHandler) HandleMigrationTarget(*v1.VirtualMachineInstance, func(*v1.VirtualMachineInstance) (string, error)) error {
	s.isHandleMigrationTargetCalled = true
	return nil
}
