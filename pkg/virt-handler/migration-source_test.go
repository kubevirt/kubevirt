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
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.uber.org/mock/gomock"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8sv1 "k8s.io/api/core/v1"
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
	virtcontroller "kubevirt.io/kubevirt/pkg/controller"
	controllertesting "kubevirt.io/kubevirt/pkg/controller/testing"
	diskutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	"kubevirt.io/kubevirt/pkg/libvmi"
	libvmistatus "kubevirt.io/kubevirt/pkg/libvmi/status"
	"kubevirt.io/kubevirt/pkg/safepath"
	"kubevirt.io/kubevirt/pkg/testutils"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	virtcache "kubevirt.io/kubevirt/pkg/virt-handler/cache"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
	launcherclients "kubevirt.io/kubevirt/pkg/virt-handler/launcher-clients"
	migrationproxy "kubevirt.io/kubevirt/pkg/virt-handler/migration-proxy"
	notifyserver "kubevirt.io/kubevirt/pkg/virt-handler/notify-server"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
)

var _ = Describe("VirtualMachineInstance migration target", func() {
	var (
		client         *cmdclient.MockLauncherClient
		virtClient     *kubecli.MockKubevirtClient
		virtfakeClient *kubevirtfake.Clientset
		controller     *MigrationSourceController
		arbiter        *Arbiter
		mockQueue      *testutils.MockWorkQueue[string]

		vmiTestUUID types.UID
		podTestUUID types.UID

		sockFile                          string
		stop                              chan struct{}
		wg                                *sync.WaitGroup
		eventChan                         chan watch.Event
		recorder                          *record.FakeRecorder
		migrationSourcePasstRepairHandler *stubSourcePasstRepairHandler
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

	sanityExecute := func() {
		controllertesting.SanityExecute(arbiter, []cache.Store{
			controller.domainStore, controller.vmiStore,
		}, Default)
	}

	BeforeEach(func() {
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

		_ = virtcache.InitializeGhostRecordCache(virtcache.NewIterableCheckpointManager(ghostCacheDir, GinkgoT().TempDir()))

		Expect(os.MkdirAll(filepath.Join(vmiShareDir, "var", "run", "kubevirt"), 0755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vmiShareDir, "run", "kubevirt"), 0755)).To(Succeed())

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

		migrationProxy := migrationproxy.NewMigrationProxyManager(tlsConfig, tlsConfig, config)
		launcherClientManager := &launcherclients.MockLauncherClientManager{
			Initialized: true,
		}
		migrationSourcePasstRepairHandler = &stubSourcePasstRepairHandler{isHandleMigrationSourceCalled: false}

		controller, _ = NewMigrationSourceController(
			recorder,
			virtClient,
			host,
			workqueue.NewTypedRateLimitingQueueWithConfig(
				workqueue.DefaultTypedControllerRateLimiter[string](),
				workqueue.TypedRateLimitingQueueConfig[string]{Name: "virt-handler-source"},
			),
			virtcontroller.NewUIDTrackingControllerExpectations(virtcontroller.NewControllerExpectations()),
			launcherClientManager,
			vmiInformer,
			domainInformer,
			config,
			mockIsolationDetector,
			migrationProxy,
			"/tmp/%d",
			&netStatStub{},
			migrationSourcePasstRepairHandler,
			nil,
			nil,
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
		arbiter = newTestArbiter(controller.BaseController, map[role]vmiController{roleSource: controller})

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
		var events []string
		// Ensure that we add checks for expected events to every test
		for len(recorder.Events) > 0 {
			events = append(events, <-recorder.Events)
		}
		Expect(events).To(BeEmpty(), "unexpected events: %+v", events)
	})

	Context("During upgrades, virt-handler", func() {
		It("should be able to read migrationConfiguration from older controller and start the migration", func() {
			// NOTE! When a new field in the migration configuration is added,
			// it is great to run this test without any change in the MigrationConfiguration below,
			// but adjusting the expected cmdclient.MigrationOptions.
			// This ensures that during upgrades, the migrationConfigurations that
			// are set by the older migration controller can be read by the updated virt-handler, without
			// panic.
			var migrationConfiguration = &v1.VMIMConfigurationOptions{
				BandwidthPerMigration:   new(resource.MustParse("0Mi")),
				ProgressTimeout:         new(int64(150)),
				AllowAutoConverge:       new(false),
				CompletionTimeoutPerGiB: new(int64(50)),
				UnsafeMigrationOverride: new(false),
				AllowPostCopy:           new(true),
			}
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi.Labels = make(map[string]string)
			vmi.Status.NodeName = host
			vmi.Labels[v1.MigrationTargetNodeNameLabel] = "othernode"
			vmi.Status.Interfaces = make([]v1.VirtualMachineInstanceNetworkInterface, 0)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode:                     "othernode",
				TargetNodeAddress:              "127.0.0.1:12345",
				SourceNode:                     host,
				MigrationUID:                   "123",
				TargetDirectMigrationNodePorts: map[string]int{"49152": 12132},
				VMIMConfigurationOptions:       migrationConfiguration,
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
			addVMI(vmi, domain)
			expectedOptions := &cmdclient.MigrationOptions{
				Bandwidth:                resource.MustParse("0Mi"),
				ProgressTimeout:          150,
				CompletionTimeoutPerGiB:  50,
				MaxDowntimeMs:            virtconfig.DefaultMigrationMaxDowntimeMs,
				UnsafeMigration:          false,
				AllowPostCopy:            true,
				AllowWorkloadDisruption:  true,
				AllowAutoConverge:        false,
				StallDetectorOptions:     nil,
				ParallelMigrationThreads: new(parallelMultifdMigrationThreads),
			}
			client.EXPECT().MigrateVirtualMachine(vmi, expectedOptions)
			sanityExecute()
			testutils.ExpectEvent(recorder, VMIMigrating)
		})
	})
	Context("setMigrationProgressStatus", func() {
		newDomainMigrationKubevirtMetadata := func(miguid types.UID, end *metav1.Time, failed bool, mode v1.MigrationMode) *api.Domain {
			d := api.NewMinimalDomainWithUUID("test", "1234")
			d.Spec.Metadata.KubeVirt.Migration = &api.MigrationMetadata{
				UID:          miguid,
				EndTimestamp: end,
				Failed:       failed,
				Mode:         mode,
			}
			return d
		}
		DescribeTable("should leave the VMI untouched", func(vmi *v1.VirtualMachineInstance, domain *api.Domain) {

			vmiCopy := vmi.DeepCopy()
			controller.setMigrationProgressStatus(vmi, domain)
			Expect(vmi).To(Equal(vmiCopy))
		},
			Entry("with empty domain", libvmi.New(), nil),
			Entry("without any migration metadata", libvmi.New(libvmistatus.WithStatus(libvmistatus.New(
				libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{}),
			))), api.NewMinimalDomain("test")),
			Entry("without any migration state", libvmi.New(libvmistatus.WithStatus(libvmistatus.New())),
				newDomainMigrationKubevirtMetadata("1234", nil, false, v1.MigrationPreCopy)),
			Entry("when the source of the migration is running on the other node", libvmi.New(libvmistatus.WithStatus(libvmistatus.New(libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
				MigrationUID:      "1234",
				SourceNode:        "othernode",
				TargetNodeAddress: host,
				Completed:         false,
			})))), newDomainMigrationKubevirtMetadata("1234", nil, false, v1.MigrationPreCopy)),
			Entry("when the migration UID in the metadata doesn't correspond to the one in the status", libvmi.New(libvmistatus.WithStatus(libvmistatus.New(libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
				MigrationUID:      "4321",
				SourceNode:        host,
				TargetNodeAddress: host,
				Completed:         false,
			})))), newDomainMigrationKubevirtMetadata("1234", nil, false, v1.MigrationPreCopy)),
			Entry("when the migration is marked as completed in the VMI", libvmi.New(libvmistatus.WithStatus(libvmistatus.New(libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
				MigrationUID:      "1234",
				SourceNode:        host,
				TargetNodeAddress: "othernode",
				Completed:         true,
			})))), newDomainMigrationKubevirtMetadata("1234", new(metav1.Now()), false, v1.MigrationPreCopy)),
		)

		It("should set the vmi migration state to the same state as the metadata", func() {
			d := newDomainMigrationKubevirtMetadata("1234", new(metav1.NewTime(time.Now())),
				false, v1.MigrationPreCopy)
			vmi := libvmi.New(libvmistatus.WithStatus(libvmistatus.New(
				libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
					MigrationUID:      "1234",
					SourceNode:        host,
					TargetNodeAddress: "othernode",
					Completed:         false,
				}))))
			controller.setMigrationProgressStatus(vmi, d)
			Expect(vmi.Status.MigrationState.StartTimestamp).To(Equal(d.Spec.Metadata.KubeVirt.Migration.StartTimestamp))
			Expect(vmi.Status.MigrationState.Failed).To(Equal(d.Spec.Metadata.KubeVirt.Migration.Failed))
			Expect(vmi.Status.MigrationState.AbortStatus).To(Equal(v1.MigrationAbortStatus(
				d.Spec.Metadata.KubeVirt.Migration.AbortStatus)))
		})

		It("should send an event if the migration failed", func() {
			d := newDomainMigrationKubevirtMetadata("1234", new(metav1.NewTime(time.Now())),
				true, v1.MigrationPreCopy)
			vmi := libvmi.New(libvmistatus.WithStatus(libvmistatus.New(
				libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
					MigrationUID:      "1234",
					SourceNode:        host,
					TargetNodeAddress: "othernode",
					Completed:         false,
				}), libvmistatus.WithNodeName(host)),
			))
			d.Spec.Metadata.KubeVirt.Migration.FailureReason = "some failure happened"

			controller.setMigrationProgressStatus(vmi, d)

			Expect(vmi.Status.MigrationState.StartTimestamp).To(Equal(d.Spec.Metadata.KubeVirt.Migration.StartTimestamp))
			Expect(vmi.Status.MigrationState.EndTimestamp).To(Equal(d.Spec.Metadata.KubeVirt.Migration.EndTimestamp))
			Expect(vmi.Status.MigrationState.Failed).To(Equal(d.Spec.Metadata.KubeVirt.Migration.Failed))
			Expect(vmi.Status.MigrationState.AbortStatus).To(Equal(v1.MigrationAbortStatus(
				d.Spec.Metadata.KubeVirt.Migration.AbortStatus)))
			Expect(vmi.Status.MigrationState.FailureReason).To(Equal(d.Spec.Metadata.KubeVirt.Migration.FailureReason))
			testutils.ExpectEvent(recorder, v1.Migrated.String())
		})
	})

	Context("failPostMigration", func() {
		DescribeTable("should mark the VMI as failed",
			func(migrationState *v1.VirtualMachineInstanceMigrationState, expectMigrationStateUpdated bool) {
				vmi := libvmi.New(libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithPhase(v1.Running),
				)))
				vmi.Status.MigrationState = migrationState

				Expect(func() { controller.failPostMigration(vmi) }).ToNot(Panic())
				Expect(vmi.Status.Phase).To(Equal(v1.Failed))

				if !expectMigrationStateUpdated {
					Expect(vmi.Status.MigrationState).To(BeNil())
					return
				}

				Expect(vmi.Status.MigrationState).ToNot(BeNil())
				Expect(vmi.Status.MigrationState.Completed).To(BeTrue())
				Expect(vmi.Status.MigrationState.Failed).To(BeTrue())
				Expect(vmi.Status.MigrationState.EndTimestamp).ToNot(BeNil())
			},
			Entry("when MigrationState is nil", nil, false),
			Entry("when MigrationState is present", &v1.VirtualMachineInstanceMigrationState{}, true),
		)

		It("should preserve an existing EndTimestamp", func() {
			existingEnd := metav1.NewTime(time.Now().Add(-time.Minute))
			vmi := libvmi.New(libvmistatus.WithStatus(libvmistatus.New(
				libvmistatus.WithPhase(v1.Running),
				libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
					EndTimestamp: &existingEnd,
				}),
			)))

			controller.failPostMigration(vmi)

			Expect(vmi.Status.MigrationState.EndTimestamp).To(Equal(&existingEnd))
			Expect(vmi.Status.MigrationState.Completed).To(BeTrue())
			Expect(vmi.Status.MigrationState.Failed).To(BeTrue())
		})
	})

	Context("updateStatus after domain migration", func() {
		migratedDomain := func() *api.Domain {
			d := api.NewMinimalDomain("testvmi")
			d.Status.Status = api.Shutoff
			d.Status.Reason = api.ReasonMigrated
			return d
		}

		It("should not finalize handoff while the domain is still running", func() {
			vmi := libvmi.New(libvmistatus.WithStatus(libvmistatus.New(
				libvmistatus.WithPhase(v1.Running),
				libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
					SourceNode: host,
				}),
			)))
			originalStatus := vmi.Status.DeepCopy()

			runningDomain := api.NewMinimalDomain("testvmi")
			runningDomain.Status.Status = api.Running

			Expect(controller.updateStatus(vmi, runningDomain)).To(Succeed())
			Expect(vmi.Status).To(Equal(*originalStatus))
		})

		It("should not panic and should fail the VMI when MigrationState is nil", func() {
			vmi := libvmi.New(libvmistatus.WithStatus(libvmistatus.New(
				libvmistatus.WithPhase(v1.Running),
			)))

			Expect(func() {
				Expect(controller.updateStatus(vmi, migratedDomain())).To(Succeed())
			}).ToNot(Panic())

			Expect(vmi.Status.Phase).To(Equal(v1.Failed))
			Expect(vmi.Status.MigrationState).To(BeNil())
			testutils.ExpectEvent(recorder, v1.Migrated.String())
		})

		It("should fail the VMI when TargetNode is empty", func() {
			vmi := libvmi.New(libvmistatus.WithStatus(libvmistatus.New(
				libvmistatus.WithPhase(v1.Running),
				libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{}),
			)))

			Expect(controller.updateStatus(vmi, migratedDomain())).To(Succeed())

			Expect(vmi.Status.Phase).To(Equal(v1.Failed))
			Expect(vmi.Status.MigrationState.Completed).To(BeTrue())
			Expect(vmi.Status.MigrationState.Failed).To(BeTrue())
			Expect(vmi.Status.MigrationState.EndTimestamp).ToNot(BeNil())
			testutils.ExpectEvent(recorder, v1.Migrated.String())
		})

		It("should fail the VMI when the target never detects the domain within the timeout", func() {
			oldEnd := metav1.NewTime(time.Now().Add(-2 * time.Minute))
			vmi := libvmi.New(libvmistatus.WithStatus(libvmistatus.New(
				libvmistatus.WithPhase(v1.Running),
				libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
					TargetNode:   "othernode",
					EndTimestamp: &oldEnd,
				}),
			)))

			Expect(controller.updateStatus(vmi, migratedDomain())).To(Succeed())

			Expect(vmi.Status.Phase).To(Equal(v1.Failed))
			Expect(vmi.Status.MigrationState.Completed).To(BeTrue())
			Expect(vmi.Status.MigrationState.Failed).To(BeTrue())
			Expect(vmi.Status.MigrationState.EndTimestamp).To(Equal(&oldEnd))
			testutils.ExpectEvent(recorder, v1.Migrated.String())
		})

		It("should not fail the VMI when the target has detected the domain", func() {
			now := metav1.Now()
			vmi := libvmi.New(libvmistatus.WithStatus(libvmistatus.New(
				libvmistatus.WithPhase(v1.Running),
				libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
					TargetNode:   "othernode",
					EndTimestamp: &now,
					TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
						DomainDetected:       true,
						DomainReadyTimestamp: &now,
					},
				}),
			)))

			Expect(controller.updateStatus(vmi, migratedDomain())).To(Succeed())

			Expect(vmi.Status.Phase).To(Equal(v1.Running))
			Expect(vmi.Status.MigrationState.Failed).To(BeFalse())
			Expect(vmi.Status.MigrationState.Completed).To(BeFalse())
		})
	})

	Context("handleMigrationAbort", func() {
		DescribeTable("should abort the migration with an abort request", func(vmi *v1.VirtualMachineInstance, domain *api.Domain) {
			client.EXPECT().CancelVirtualMachineMigration(vmi)
			Expect(controller.handleMigrationAbort(vmi, domain, client)).To(Succeed())
			testutils.ExpectEvent(recorder, VMIAbortingMigration)
		},
			Entry("when the previous abort attempt failed", libvmi.New(libvmi.WithUID(vmiTestUUID),
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
						AbortRequested: true,
						AbortStatus:    v1.MigrationAbortFailed,
					})))),
				nil,
			),
			Entry("when the abort status isn't set", libvmi.New(libvmi.WithUID(vmiTestUUID),
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
						AbortRequested: true,
					})))),
				nil,
			),
			Entry("when abort status is empty in both VMI and domain metadata", libvmi.New(libvmi.WithUID(vmiTestUUID),
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
						AbortRequested: true,
					})))),
				&api.Domain{Spec: api.DomainSpec{Metadata: api.Metadata{KubeVirt: api.KubeVirtMetadata{
					Migration: &api.MigrationMetadata{AbortStatus: ""},
				}}}},
			),
		)
		DescribeTable("should do nothing", func(vmi *v1.VirtualMachineInstance, domain *api.Domain) {
			Expect(controller.handleMigrationAbort(vmi, domain, client)).To(Succeed())
		},
			Entry("when VMI abort status is InProgress", libvmi.New(libvmi.WithUID(vmiTestUUID),
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
						AbortRequested: true,
						AbortStatus:    v1.MigrationAbortInProgress,
					})))),
				nil,
			),
			Entry("when VMI abort status is Succeeded", libvmi.New(libvmi.WithUID(vmiTestUUID),
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
						AbortRequested: true,
						AbortStatus:    v1.MigrationAbortSucceeded,
					})))),
				nil,
			),
			Entry("when domain metadata has AbortInProgress", libvmi.New(libvmi.WithUID(vmiTestUUID),
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
						AbortRequested: true,
					})))),
				&api.Domain{Spec: api.DomainSpec{Metadata: api.Metadata{KubeVirt: api.KubeVirtMetadata{
					Migration: &api.MigrationMetadata{AbortStatus: string(v1.MigrationAbortInProgress)},
				}}}},
			),
			Entry("when domain metadata has AbortSucceeded", libvmi.New(libvmi.WithUID(vmiTestUUID),
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
						AbortRequested: true,
					})))),
				&api.Domain{Spec: api.DomainSpec{Metadata: api.Metadata{KubeVirt: api.KubeVirtMetadata{
					Migration: &api.MigrationMetadata{AbortStatus: string(v1.MigrationAbortSucceeded)},
				}}}},
			),
		)

		It("should return an error if the migration cancellation failed", func() {
			const errMsg = "some error"
			vmi := libvmi.New(libvmi.WithUID(vmiTestUUID),
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithMigrationState(v1.VirtualMachineInstanceMigrationState{
						AbortRequested: true,
					}))))
			client.EXPECT().CancelVirtualMachineMigration(vmi).Return(fmt.Errorf(errMsg))
			Expect(controller.handleMigrationAbort(vmi, nil, client)).To(MatchError(errMsg))
		})

		It("should abort vmi migration vmi when migration object indicates deletion", func() {
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi.Labels = make(map[string]string)
			vmi.Status.NodeName = host
			vmi.Labels[v1.MigrationTargetNodeNameLabel] = "othernode"
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				AbortRequested:                 true,
				TargetNode:                     "othernode",
				TargetNodeAddress:              "127.0.0.1:12345",
				SourceNode:                     host,
				MigrationUID:                   "123",
				TargetDirectMigrationNodePorts: map[string]int{"49152": 12132},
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
			now := metav1.Time{Time: time.Unix(time.Now().UTC().Unix(), 0)}
			domain.Spec.Metadata.KubeVirt.Migration = &api.MigrationMetadata{
				UID:            "123",
				StartTimestamp: &now,
			}

			addVMI(vmi, domain)

			client.EXPECT().CancelVirtualMachineMigration(vmi)
			sanityExecute()
			testutils.ExpectEvent(recorder, VMIAbortingMigration)
		})
	})

	Context("Migration options", func() {
		Context("multi-threaded qemu migrations", func() {

			var (
				vmi    *v1.VirtualMachineInstance
				domain *api.Domain
			)

			BeforeEach(func() {
				vmi = api2.NewMinimalVMI("testvmi")
				vmi.UID = vmiTestUUID
				vmi.Status.Phase = v1.Running
				vmi.Status.NodeName = host
				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
					TargetNode:                     "othernode",
					TargetNodeAddress:              "127.0.0.1:12345",
					SourceNode:                     host,
					MigrationUID:                   "123",
					TargetDirectMigrationNodePorts: map[string]int{"49152": 12132},
				}
				vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{
					{
						Type:   v1.VirtualMachineInstanceIsMigratable,
						Status: k8sv1.ConditionTrue,
					},
				}
				vmi.Spec.Domain.Resources.Limits = k8sv1.ResourceList{}
				vmi = addActivePods(vmi, podTestUUID, host)

				domain = api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
				domain.Status.Status = api.Running
				addVMI(vmi, domain)
			})

			DescribeTable("should configure 8 threads when CPU is not limited", func(cpuQuantity *resource.Quantity) {
				if cpuQuantity == nil {
					vmi.Spec.Domain.Resources.Limits = nil
				} else {
					vmi.Spec.Domain.Resources.Limits[k8sv1.ResourceCPU] = *cpuQuantity
				}

				client.EXPECT().MigrateVirtualMachine(gomock.Any(), gomock.Any()).Do(func(_ *v1.VirtualMachineInstance, options *cmdclient.MigrationOptions) {
					Expect(options).ToNot(BeNil())
					Expect(options.ParallelMigrationThreads).ToNot(BeNil())
					Expect(*options.ParallelMigrationThreads).To(Equal(parallelMultifdMigrationThreads))
				}).Times(1).Return(nil)

				arbiter.Execute()
				testutils.ExpectEvent(recorder, VMIMigrating)
			},
				Entry("with a nil CPU quantity", nil),
				Entry("with a zero CPU quantity", new(resource.MustParse("0"))),
			)

			DescribeTable("should not configure multiple threads", func(vmiLimits k8sv1.ResourceList, cpu *v1.CPU) {
				vmi.Spec.Domain.Resources.Limits = vmiLimits
				vmi.Spec.Domain.CPU = cpu

				client.EXPECT().MigrateVirtualMachine(gomock.Any(), gomock.Any()).Do(func(_ *v1.VirtualMachineInstance, options *cmdclient.MigrationOptions) {
					Expect(options.ParallelMigrationThreads).To(BeNil())
				}).Times(1).Return(nil)

				arbiter.Execute()
				testutils.ExpectEvent(recorder, VMIMigrating)
			},
				Entry("if CPU is limited", k8sv1.ResourceList{k8sv1.ResourceCPU: resource.MustParse("4")}, nil),
				Entry("if CPU is dedicated", nil, &v1.CPU{DedicatedCPUPlacement: true, Cores: 2, Sockets: 1, Threads: 1}),
			)
		})
	})

	It("should put StallDetectorOptions on the wire when MigrationStallDetection feature gate is enabled", func() {
		kv := &v1.KubeVirtConfiguration{
			DeveloperConfiguration: &v1.DeveloperConfiguration{
				FeatureGates: []string{featuregate.PasstBinding, featuregate.MigrationStallDetection},
			},
		}
		controller.clusterConfig, _, _ = testutils.NewFakeClusterConfigUsingKVConfig(kv)

		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = "othernode"
		vmi.Status.Interfaces = make([]v1.VirtualMachineInstanceNetworkInterface, 0)
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:                     "othernode",
			TargetNodeAddress:              "127.0.0.1:12345",
			SourceNode:                     host,
			MigrationUID:                   "123",
			TargetDirectMigrationNodePorts: map[string]int{"49152": 12132},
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
		const testIfaceName = "eth0"
		domain.Status.Interfaces = []api.InterfaceStatus{
			{InterfaceName: testIfaceName},
		}
		addVMI(vmi, domain)
		client.EXPECT().MigrateVirtualMachine(gomock.Any(), gomock.Any()).Do(func(_ *v1.VirtualMachineInstance, options *cmdclient.MigrationOptions) {
			Expect(options.StallDetectorOptions).ToNot(BeNil())
			Expect(options.StallDetectorOptions).To(Equal(&cmdclient.StallDetectorOptions{
				StallMargin:               virtconfig.DefaultStallMargin,
				StallProgressTimeout:      virtconfig.DefaultStallProgressTimeout,
				SwitchoverTimeout:         virtconfig.DefaultSwitchoverTimeout,
				EwmaAlpha:                 resource.MustParse(virtconfig.DefaultEwmaAlpha),
				PrecopyPossibleFactor:     resource.MustParse(virtconfig.DefaultPrecopyPossibleFactor),
				PatienceWindowDecayFactor: resource.MustParse(virtconfig.DefaultPatienceWindowDecayFactor),
				SearchLocalMinima:         virtconfig.DefaultSearchLocalMinima,
				CompletionTimeoutFactor:   resource.MustParse(virtconfig.DefaultCompletionTimeoutFactor),
			}))
		}).Times(1).Return(nil)

		sanityExecute()
		testutils.ExpectEvent(recorder, VMIMigrating)
	})

	DescribeTable("should gate DowntimeTuning on MigrationDowntimeTuning feature gate", func(enableGate bool) {
		kv := &v1.KubeVirtConfiguration{
			DeveloperConfiguration: &v1.DeveloperConfiguration{},
		}
		if enableGate {
			kv.DeveloperConfiguration.FeatureGates = []string{featuregate.MigrationDowntimeTuning}
		}
		controller.clusterConfig, _, _ = testutils.NewFakeClusterConfigUsingKVConfig(kv)

		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = map[string]string{v1.MigrationTargetNodeNameLabel: "othernode"}
		vmi.Status.NodeName = host
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:                     "othernode",
			TargetNodeAddress:              "127.0.0.1:12345",
			SourceNode:                     host,
			MigrationUID:                   "123",
			TargetDirectMigrationNodePorts: map[string]int{"49152": 12132},
			VMIMConfigurationOptions: &v1.VMIMConfigurationOptions{
				BandwidthPerMigration:   new(resource.MustParse("0Mi")),
				ProgressTimeout:         new(int64(150)),
				CompletionTimeoutPerGiB: new(int64(150)),
				UnsafeMigrationOverride: new(false),
				AllowAutoConverge:       new(false),
				AllowPostCopy:           new(false),
				ExperimentalMigrationOptions: &v1.ExperimentalMigrationOptions{
					DowntimeTuning: &v1.DowntimeTuningOptions{
						InitialMs: new(int64(10)),
						Steps:     new(int32(5)),
					},
				},
			},
		}
		vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{
			{Type: v1.VirtualMachineInstanceIsMigratable, Status: k8sv1.ConditionTrue},
		}
		vmi = addActivePods(vmi, podTestUUID, host)

		domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
		domain.Status.Status = api.Running
		addVMI(vmi, domain)

		client.EXPECT().MigrateVirtualMachine(gomock.Any(), gomock.Any()).Do(func(_ *v1.VirtualMachineInstance, options *cmdclient.MigrationOptions) {
			if enableGate {
				Expect(options.DowntimeTuning).ToNot(BeNil())
				Expect(options.DowntimeTuning.InitialMs).To(HaveValue(BeEquivalentTo(10)))
			} else {
				Expect(options.DowntimeTuning).To(BeNil())
			}
		}).Times(1).Return(nil)

		sanityExecute()
		testutils.ExpectEvent(recorder, VMIMigrating)
	},
		Entry("passes DowntimeTuning when gate is enabled", true),
		Entry("drops DowntimeTuning when gate is disabled", false),
	)

	It("should migrate vmi once target address is known", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.UID = vmiTestUUID
		vmi.ObjectMeta.ResourceVersion = "1"
		vmi.Status.Phase = v1.Running
		vmi.Labels = make(map[string]string)
		vmi.Status.NodeName = host
		vmi.Labels[v1.MigrationTargetNodeNameLabel] = "othernode"
		vmi.Status.Interfaces = make([]v1.VirtualMachineInstanceNetworkInterface, 0)
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetNode:                     "othernode",
			TargetNodeAddress:              "127.0.0.1:12345",
			SourceNode:                     host,
			MigrationUID:                   "123",
			TargetDirectMigrationNodePorts: map[string]int{"49152": 12132},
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
		const testIfaceName = "eth0"
		domain.Status.Interfaces = []api.InterfaceStatus{
			{InterfaceName: testIfaceName},
		}
		addVMI(vmi, domain)
		options := &cmdclient.MigrationOptions{
			Bandwidth:                resource.MustParse("0Mi"),
			ProgressTimeout:          virtconfig.MigrationProgressTimeout,
			CompletionTimeoutPerGiB:  virtconfig.MigrationCompletionTimeoutPerGiB,
			MaxDowntimeMs:            virtconfig.DefaultMigrationMaxDowntimeMs,
			UnsafeMigration:          virtconfig.DefaultUnsafeMigrationOverride,
			AllowPostCopy:            virtconfig.MigrationAllowPostCopy,
			ParallelMigrationThreads: new(parallelMultifdMigrationThreads),
		}
		client.EXPECT().MigrateVirtualMachine(vmi, options)
		sanityExecute()
		testutils.ExpectEvent(recorder, VMIMigrating)
		Expect(migrationSourcePasstRepairHandler.isHandleMigrationSourceCalled).Should(BeTrue())
		updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedVMI.Status.Interfaces[0].InterfaceName).To(Equal(testIfaceName))
	})

	Context("decentralized migration completion", func() {
		It("marks the source VMI Succeeded when both SyncAddresses are set after domain migration", func() {
			syncAddress := "10.0.0.1:9185"
			now := metav1.Now()
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Running
			vmi.Status.NodeName = host
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode:   "othernode",
				SourceNode:   host,
				Completed:    true,
				EndTimestamp: &now,
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         host,
						SyncAddress:  &syncAddress,
						MigrationUID: "source-migration-uid",
					},
				},
				TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         "othernode",
						SyncAddress:  &syncAddress,
						MigrationUID: "target-migration-uid",
					},
					DomainDetected:       true,
					DomainReadyTimestamp: &now,
				},
			}

			Expect(vmi.IsDecentralizedMigration()).To(BeTrue(),
				"fully synced decentralized migrations must still be recognized when both SyncAddresses are set")

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Shutoff
			domain.Status.Reason = api.ReasonMigrated

			Expect(controller.updateStatus(vmi, domain)).To(Succeed())
			Expect(vmi.Status.Phase).To(Equal(v1.Succeeded))
		})

		It("sets Completed and Succeeded when EndTimestamp arrives without Completed", func() {
			// Target ackMigrationCompletion publishes EndTimestamp before
			// finalizeMigration sets Completed; sync can deliver that partial
			// state to the source.
			syncAddress := "10.0.0.1:9185"
			now := metav1.Now()
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Running
			vmi.Status.NodeName = host
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode:   "othernode",
				SourceNode:   host,
				Completed:    false,
				EndTimestamp: &now,
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         host,
						SyncAddress:  &syncAddress,
						MigrationUID: "source-migration-uid",
					},
				},
				TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         "othernode",
						SyncAddress:  &syncAddress,
						MigrationUID: "target-migration-uid",
					},
					DomainDetected:       true,
					DomainReadyTimestamp: &now,
				},
			}

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Shutoff
			domain.Status.Reason = api.ReasonMigrated

			Expect(controller.updateStatus(vmi, domain)).To(Succeed())
			Expect(vmi.Status.MigrationState.Completed).To(BeTrue())
			Expect(vmi.Status.Phase).To(Equal(v1.Succeeded))
		})

		It("does not mark Succeeded when EndTimestamp is present but Failed", func() {
			syncAddress := "10.0.0.1:9185"
			now := metav1.Now()
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Running
			vmi.Status.NodeName = host
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode:   "othernode",
				SourceNode:   host,
				Completed:    true,
				Failed:       true,
				EndTimestamp: &now,
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         host,
						SyncAddress:  &syncAddress,
						MigrationUID: "source-migration-uid",
					},
				},
				TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         "othernode",
						SyncAddress:  &syncAddress,
						MigrationUID: "target-migration-uid",
					},
					DomainDetected:       true,
					DomainReadyTimestamp: &now,
				},
			}

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Shutoff
			domain.Status.Reason = api.ReasonMigrated

			Expect(controller.updateStatus(vmi, domain)).To(Succeed())
			Expect(vmi.Status.Phase).ToNot(Equal(v1.Succeeded))
			Expect(vmi.Status.MigrationState.Failed).To(BeTrue())
			// Ownership release only: SourceState stays for the sync controller.
			Expect(vmi.Status.MigrationState.SourceState).ToNot(BeNil())
			Expect(vmi.Status.MigrationState.TargetState).ToNot(BeNil())
			Expect(vmi.Status.MigrationState.TargetState.NodeAddress).To(BeNil())
			Expect(vmi.IsMigrationSource()).To(BeFalse())
		})

		It("preserves SourceState/TargetState on the pass that first sets Failed", func() {
			syncAddress := "10.0.0.1:9185"
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Running
			vmi.Status.NodeName = host
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				// Empty TargetNode forces failPostMigration on domainMigrated.
				SourceNode: host,
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         host,
						SyncAddress:  &syncAddress,
						MigrationUID: "source-migration-uid",
					},
				},
				TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						SyncAddress:  &syncAddress,
						MigrationUID: "target-migration-uid",
					},
				},
			}

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Shutoff
			domain.Status.Reason = api.ReasonMigrated

			Expect(controller.updateStatus(vmi, domain)).To(Succeed())
			Expect(vmi.Status.MigrationState.Failed).To(BeTrue())
			Expect(vmi.Status.MigrationState.Completed).To(BeTrue())
			Expect(vmi.Status.MigrationState.EndTimestamp).ToNot(BeNil())
			Expect(vmi.Status.MigrationState.SourceState).ToNot(BeNil(),
				"first pass that sets Failed must keep SourceState so sync can still run")
			Expect(vmi.Status.MigrationState.TargetState).ToNot(BeNil())
			// failPostMigration + Failed-phase decentralized alignment each emit Migrated.
			testutils.ExpectEvent(recorder, v1.Migrated.String())
			testutils.ExpectEvent(recorder, v1.Migrated.String())
		})

		It("does not remigrate when a failed decentralized migration left the domain running", func() {
			syncAddress := "10.0.0.1:9185"
			targetNodeAddr := "10.0.0.2"
			now := metav1.Now()
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Running
			vmi.Status.NodeName = host
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode:                     "othernode",
				SourceNode:                     host,
				TargetNodeAddress:              targetNodeAddr,
				Completed:                      true,
				Failed:                         true,
				EndTimestamp:                   &now,
				TargetDirectMigrationNodePorts: map[string]int{"49152": 49152},
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         host,
						SyncAddress:  &syncAddress,
						MigrationUID: "source-migration-uid",
					},
				},
				TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         "othernode",
						SyncAddress:  &syncAddress,
						MigrationUID: "target-migration-uid",
					},
					NodeAddress: &targetNodeAddr,
				},
			}

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			domain.Status.Reason = api.ReasonUnknown

			// processVMI must return without calling MigrateVirtualMachine.
			Expect(controller.processVMI(vmi, domain)).To(Succeed())
		})

		It("clears TargetState.NodeAddress so the source leaves IsMigrationSource while keeping sync state", func() {
			syncAddress := "10.0.0.1:9185"
			targetNodeAddr := "10.0.0.2"
			now := metav1.Now()
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.ObjectMeta.ResourceVersion = "1"
			vmi.Status.Phase = v1.Running
			vmi.Status.NodeName = host
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode:                     "othernode",
				SourceNode:                     host,
				TargetNodeAddress:              targetNodeAddr,
				Completed:                      true,
				Failed:                         true,
				EndTimestamp:                   &now,
				TargetDirectMigrationNodePorts: map[string]int{"49152": 49152},
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         host,
						SyncAddress:  &syncAddress,
						MigrationUID: "source-migration-uid",
					},
				},
				TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         "othernode",
						SyncAddress:  &syncAddress,
						MigrationUID: "target-migration-uid",
					},
					NodeAddress: &targetNodeAddr,
				},
			}
			Expect(vmi.IsMigrationSource()).To(BeTrue())
			Expect(vmi.IsDecentralizedMigration()).To(BeTrue())

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			domain.Status.Reason = api.ReasonUnknown

			addVMI(vmi, domain)
			sanityExecute()

			updatedVMI, err := virtfakeClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Get(context.TODO(), vmi.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedVMI.Status.MigrationState.Failed).To(BeTrue())
			Expect(updatedVMI.Status.MigrationState.SourceState).ToNot(BeNil(), "SourceState kept for the sync controller")
			Expect(updatedVMI.Status.MigrationState.TargetState).ToNot(BeNil())
			Expect(updatedVMI.Status.MigrationState.TargetState.NodeAddress).To(BeNil())
			Expect(updatedVMI.IsMigrationSource()).To(BeFalse())
			Expect(updatedVMI.IsDecentralizedMigration()).To(BeTrue(), "SyncAddress kept for peer sync")
			Expect(updatedVMI.Status.Phase).To(Equal(v1.Running))
		})

		It("clears sticky TargetState when SourceState is already gone", func() {
			syncAddress := "10.0.0.1:9185"
			targetNodeAddr := "10.0.0.2"
			now := metav1.Now()
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.UID = vmiTestUUID
			vmi.Status.Phase = v1.Running
			vmi.Status.NodeName = host
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				TargetNode:   "othernode",
				SourceNode:   host,
				Completed:    true,
				Failed:       true,
				EndTimestamp: &now,
				// SourceState already cleared; peer restored TargetState only.
				TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						Node:         "othernode",
						SyncAddress:  &syncAddress,
						MigrationUID: "target-migration-uid",
					},
					NodeAddress: &targetNodeAddr,
				},
			}
			Expect(vmi.IsMigrationSource()).To(BeTrue())
			Expect(vmi.IsDecentralizedMigration()).To(BeFalse())

			domain := api.NewMinimalDomainWithUUID("testvmi", vmiTestUUID)
			domain.Status.Status = api.Running
			domain.Status.Reason = api.ReasonUnknown

			Expect(controller.updateStatus(vmi, domain)).To(Succeed())
			Expect(vmi.Status.MigrationState.TargetState).To(BeNil())
			Expect(vmi.IsMigrationSource()).To(BeFalse())
		})
	})
})

var _ = Describe("IsDecentralizedMigration", func() {
	DescribeTable("detects decentralized migrations for the full sync lifetime",
		func(sourceSync, targetSync *string, expected bool) {
			vmi := api2.NewMinimalVMI("testvmi")
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				SourceState: &v1.VirtualMachineInstanceMigrationSourceState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						SyncAddress: sourceSync,
					},
				},
				TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
					VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
						SyncAddress: targetSync,
					},
				},
			}
			Expect(vmi.IsDecentralizedMigration()).To(Equal(expected))
		},
		Entry("source-only SyncAddress (pre-sync source)", new("10.0.0.1:9185"), nil, true),
		Entry("target-only SyncAddress (pre-sync target)", nil, new("10.0.0.2:9185"), true),
		Entry("both SyncAddresses set (post-sync)", new("10.0.0.1:9185"), new("10.0.0.1:9185"), true),
		Entry("neither SyncAddress set", nil, nil, false),
	)

	It("is false when SourceState or TargetState is missing", func() {
		vmi := api2.NewMinimalVMI("testvmi")
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
			TargetState: &v1.VirtualMachineInstanceMigrationTargetState{
				VirtualMachineInstanceCommonMigrationState: v1.VirtualMachineInstanceCommonMigrationState{
					SyncAddress: new("10.0.0.1:9185"),
				},
			},
		}
		Expect(vmi.IsDecentralizedMigration()).To(BeFalse())
	})
})

type stubSourcePasstRepairHandler struct {
	isHandleMigrationSourceCalled bool
}

func (s *stubSourcePasstRepairHandler) HandleMigrationSource(*v1.VirtualMachineInstance, func(*v1.VirtualMachineInstance) (string, error)) error {
	s.isHandleMigrationSourceCalled = true
	return nil
}
