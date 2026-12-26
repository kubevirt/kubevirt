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

package cache

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"

	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/grpcserver"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	notifyserver "kubevirt.io/kubevirt/pkg/virt-handler/notify-server"
	"kubevirt.io/kubevirt/pkg/virt-handler/notify-server/auth"
	"kubevirt.io/kubevirt/pkg/virt-handler/notify-server/pipe"
	notifyclient "kubevirt.io/kubevirt/pkg/virt-launcher/notify-client"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	cmdserver "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cmd-server"
)

var _ = Describe("Domain informer", func() {
	var ghostCacheDir string
	var ghostRecordStore *GhostRecordStore

	BeforeEach(func() {
		var err error

		ghostCacheDir, err = os.MkdirTemp("", "")
		Expect(err).ToNot(HaveOccurred())

		ghostRecordStore = InitializeGhostRecordCache(NewIterableCheckpointManager(ghostCacheDir, GinkgoT().TempDir()))

	})

	AfterEach(func() {
		ghostRecordStore = nil
		Expect(os.RemoveAll(ghostCacheDir)).To(Succeed())
	})

	Context("with ghost record cache", func() {
		It("Should be able to retrieve uid", func() {
			err := ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")
			Expect(err).ToNot(HaveOccurred())

			uid := ghostRecordStore.LastKnownUID("test1-namespace/test1")
			Expect(string(uid)).To(Equal("1234-1"))
		})

		It("Should find ghost record by socket ", func() {
			err := ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")
			Expect(err).ToNot(HaveOccurred())

			record, exists := ghostRecordStore.findBySocket("somefile1")
			Expect(exists).To(BeTrue())
			Expect(record.Name).To(Equal("test1"))

			record, exists = ghostRecordStore.findBySocket("does-not-exist")
			Expect(exists).To(BeFalse())
		})

		It("Should initialize cache from disk", func() {
			err := ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")
			Expect(err).ToNot(HaveOccurred())
			err = ghostRecordStore.Add("test2-namespace", "test2", "somefile2", "1234-2")
			Expect(err).ToNot(HaveOccurred())

			ghostRecordStore = InitializeGhostRecordCache(NewIterableCheckpointManager(ghostCacheDir, GinkgoT().TempDir()))

			record, exists := ghostRecordStore.cache["test1-namespace/test1"]
			Expect(exists).To(BeTrue())
			Expect(string(record.UID)).To(Equal("1234-1"))
			Expect(record.SocketFile).To(Equal("somefile1"))

			record, exists = ghostRecordStore.cache["test2-namespace/test2"]
			Expect(exists).To(BeTrue())
			Expect(string(record.UID)).To(Equal("1234-2"))
			Expect(record.SocketFile).To(Equal("somefile2"))
		})

		It("Should delete ghost record from cache and disk", func() {
			err := ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")
			Expect(err).ToNot(HaveOccurred())

			_, exists := ghostRecordStore.cache["test1-namespace/test1"]
			Expect(exists).To(BeTrue())

			Expect(filepath.Join(ghostCacheDir, "1234-1")).To(BeAnExistingFile())

			err = ghostRecordStore.Delete("test1-namespace", "test1")
			Expect(err).ToNot(HaveOccurred())

			_, exists = ghostRecordStore.cache["test1-namespace/test1"]
			Expect(exists).To(BeFalse())

			Expect(filepath.Join(ghostCacheDir, "1234-1")).ToNot(BeAnExistingFile())

		})

		It("Should reject adding a ghost record with missing data", func() {
			err := ghostRecordStore.Add("", "test1", "somefile1", "1234-1")
			Expect(err).To(HaveOccurred())

			err = ghostRecordStore.Add("test1-namespace", "", "somefile1", "1234-1")
			Expect(err).To(HaveOccurred())

			err = ghostRecordStore.Add("test1-namespace", "test1", "", "1234-1")
			Expect(err).To(HaveOccurred())

			err = ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "")
			Expect(err).To(HaveOccurred())

		})
	})

	Context("with UID-safe operations", func() {
		It("Should get a copy of an existing record", func() {
			Expect(ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")).To(Succeed())

			record, exists := ghostRecordStore.Get("test1-namespace", "test1")
			Expect(exists).To(BeTrue())
			Expect(record.Namespace).To(Equal("test1-namespace"))
			Expect(record.Name).To(Equal("test1"))
			Expect(record.SocketFile).To(Equal("somefile1"))
			Expect(string(record.UID)).To(Equal("1234-1"))

			record.UID = "mutated"
			recordAgain, _ := ghostRecordStore.Get("test1-namespace", "test1")
			Expect(string(recordAgain.UID)).To(Equal("1234-1"))
		})

		It("Should report absence when getting an unknown record", func() {
			_, exists := ghostRecordStore.Get("test1-namespace", "unknown")
			Expect(exists).To(BeFalse())
		})

		It("Should treat DeleteIfUID of an absent record as success", func() {
			Expect(ghostRecordStore.DeleteIfUID("test1-namespace", "unknown", "1234-1")).To(Succeed())
		})

		It("Should delete record and checkpoint when the UID matches", func() {
			Expect(ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")).To(Succeed())

			Expect(ghostRecordStore.DeleteIfUID("test1-namespace", "test1", "1234-1")).To(Succeed())

			Expect(ghostRecordStore.Exists("test1-namespace", "test1")).To(BeFalse())

			Expect(filepath.Join(ghostCacheDir, "1234-1")).ToNot(BeAnExistingFile())
		})

		It("Should refuse to delete a record with a differing UID", func() {
			Expect(ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")).To(Succeed())

			err := ghostRecordStore.DeleteIfUID("test1-namespace", "test1", "9999-9")
			Expect(errors.Is(err, ErrGhostRecordUIDMismatch)).To(BeTrue())

			record, exists := ghostRecordStore.Get("test1-namespace", "test1")
			Expect(exists).To(BeTrue())
			Expect(string(record.UID)).To(Equal("1234-1"))
		})

		It("Should refuse an empty expected UID", func() {
			Expect(ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")).To(Succeed())

			Expect(ghostRecordStore.DeleteIfUID("test1-namespace", "test1", "")).To(HaveOccurred())
			Expect(ghostRecordStore.Exists("test1-namespace", "test1")).To(BeTrue())
		})
	})

	Context("with a missing checkpoint file", func() {
		It("Should delete the record by UID when its checkpoint file is already gone", func() {
			Expect(ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")).To(Succeed())
			Expect(os.Remove(filepath.Join(ghostCacheDir, "1234-1"))).To(Succeed())

			Expect(ghostRecordStore.DeleteIfUID("test1-namespace", "test1", "1234-1")).To(Succeed())
			Expect(ghostRecordStore.Exists("test1-namespace", "test1")).To(BeFalse())
		})

		It("Should delete the record by name when its checkpoint file is already gone", func() {
			Expect(ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")).To(Succeed())
			Expect(os.Remove(filepath.Join(ghostCacheDir, "1234-1"))).To(Succeed())

			Expect(ghostRecordStore.Delete("test1-namespace", "test1")).To(Succeed())
			Expect(ghostRecordStore.Exists("test1-namespace", "test1")).To(BeFalse())
		})

		It("Should keep the record when deleting its checkpoint fails for another reason", func() {
			Expect(ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")).To(Succeed())
			checkpointPath := filepath.Join(ghostCacheDir, "1234-1")
			Expect(os.Remove(checkpointPath)).To(Succeed())
			// A non-empty directory makes os.Remove fail with an error other than ENOENT.
			Expect(os.MkdirAll(filepath.Join(checkpointPath, "child"), 0755)).To(Succeed())

			Expect(ghostRecordStore.DeleteIfUID("test1-namespace", "test1", "1234-1")).To(HaveOccurred())
			Expect(ghostRecordStore.Exists("test1-namespace", "test1")).To(BeTrue())
		})
	})

	Context("with cmd server", func() {
		const podUID = "1234"
		const domainName = "testvmi1"
		const domainNamespace = "default"
		const resyncPeriod = 5

		var shareDir string
		var podsDir string
		var informer cache.SharedInformer
		var stopChan chan struct{}
		var wg *sync.WaitGroup
		var domainManager *virtwrap.MockDomainManager
		var socketPath string

		BeforeEach(func() {
			var err error

			stopChan = make(chan struct{})
			wg = &sync.WaitGroup{}

			shareDir, err = os.MkdirTemp("", "kubevirt-share")
			Expect(err).ToNot(HaveOccurred())

			podsDir, err = os.MkdirTemp("", "")
			Expect(err).ToNot(HaveOccurred())

			cmdclient.SetPodsBaseDir(podsDir)

			socketPath = cmdclient.SocketFilePathOnHost(podUID)
			Expect(os.MkdirAll(filepath.Dir(socketPath), 0755)).To(Succeed())
			Expect(ghostRecordStore.Add(domainNamespace, domainName, socketPath, podUID)).To(Succeed())

			informer = NewSharedInformer(shareDir, 10, nil, nil, time.Duration(resyncPeriod)*time.Second, ghostRecordStore)
			Expect(err).ToNot(HaveOccurred())

			ctrl := gomock.NewController(GinkgoT())
			domainManager = virtwrap.NewMockDomainManager(ctrl)
		})

		AfterEach(func() {
			Expect(ghostRecordStore.Delete(domainNamespace, domainName)).To(Succeed())
			close(stopChan)
			wg.Wait()

			Expect(os.RemoveAll(shareDir)).To(Succeed())
			Expect(os.RemoveAll(podsDir)).To(Succeed())
		})

		verifyObj := func(key string, domain *api.Domain, g Gomega) {
			obj, exists, err := informer.GetStore().GetByKey(key)
			g.Expect(err).ToNot(HaveOccurred())

			if domain != nil {
				g.Expect(exists).To(BeTrue())

				eventDomain := obj.(*api.Domain)
				eventDomain.Spec.XMLName = xml.Name{}
				g.Expect(equality.Semantic.DeepEqual(&domain.Spec, &eventDomain.Spec)).To(BeTrue())
			} else {
				g.Expect(exists).To(BeFalse())
			}
		}

		It("should list current domains.", func() {
			var list []*api.Domain

			list = append(list, api.NewMinimalDomain(domainName))
			domainManager.EXPECT().ListAllDomains().Return(list, nil)
			domainManager.EXPECT().GetGuestOSInfo().Return(&api.GuestOSInfo{})
			domainManager.EXPECT().InterfacesStatus().Return([]api.InterfaceStatus{})

			runCMDServer(wg, socketPath, domainManager, stopChan, nil)

			// ensure we can connect to the server first.
			client, err := cmdclient.NewClient(socketPath)
			Expect(err).ToNot(HaveOccurred())
			client.Close()

			listResults := ghostRecordStore.listAllKnownDomains()

			Expect(listResults).To(HaveLen(1))
		})

		It("should list current domains including inactive domains with ghost record", func() {
			var list []*api.Domain

			list = append(list, api.NewMinimalDomain(domainName))

			domainManager.EXPECT().ListAllDomains().Return(list, nil)
			domainManager.EXPECT().GetGuestOSInfo().Return(&api.GuestOSInfo{})
			domainManager.EXPECT().InterfacesStatus().Return([]api.InterfaceStatus{})

			err := ghostRecordStore.Add("test1-namespace", "test1", "somefile1", "1234-1")
			Expect(err).ToNot(HaveOccurred())
			runCMDServer(wg, socketPath, domainManager, stopChan, nil)

			// ensure we can connect to the server first.
			client, err := cmdclient.NewClient(socketPath)
			Expect(err).ToNot(HaveOccurred())
			client.Close()

			listResults := ghostRecordStore.listAllKnownDomains()

			// includes both the domain with an active socket and the ghost record with deleted socket
			Expect(listResults).To(HaveLen(2))
		})
		It("should detect active domains at startup.", func() {
			var list []*api.Domain

			domain := api.NewMinimalDomain(domainName)
			list = append(list, domain)

			domainManager.EXPECT().ListAllDomains().Return(list, nil)
			domainManager.EXPECT().GetGuestOSInfo().Return(&api.GuestOSInfo{})
			domainManager.EXPECT().InterfacesStatus().Return([]api.InterfaceStatus{})

			runCMDServer(wg, socketPath, domainManager, stopChan, nil)

			// ensure we can connect to the server first.
			client, err := cmdclient.NewClient(socketPath)
			Expect(err).ToNot(HaveOccurred())
			client.Close()

			runInformer(wg, stopChan, informer)
			cache.WaitForCacheSync(stopChan, informer.HasSynced)

			key := fmt.Sprintf("%s/%s", domainNamespace, domainName)
			verifyObj(key, domain, Default)
		})

		It("should resync active domains after resync period.", func() {
			domain := api.NewMinimalDomain(domainName)
			domainManager.EXPECT().ListAllDomains().Return([]*api.Domain{domain}, nil)
			domainManager.EXPECT().GetGuestOSInfo().Return(&api.GuestOSInfo{})
			domainManager.EXPECT().InterfacesStatus().Return([]api.InterfaceStatus{})
			// now prove if we make a change, like adding a label, that the resync
			// will pick that change up automatically
			newDomain := domain.DeepCopy()
			newDomain.ObjectMeta.Labels = make(map[string]string)
			newDomain.ObjectMeta.Labels["some-label"] = "some-value"
			domainManager.EXPECT().ListAllDomains().Return([]*api.Domain{newDomain}, nil)
			domainManager.EXPECT().GetGuestOSInfo().Return(nil)
			domainManager.EXPECT().InterfacesStatus().Return(nil)

			runCMDServer(wg, socketPath, domainManager, stopChan, nil)

			// ensure we can connect to the server first.
			client, err := cmdclient.NewClient(socketPath)
			Expect(err).ToNot(HaveOccurred())
			client.Close()

			runInformer(wg, stopChan, informer)
			cache.WaitForCacheSync(stopChan, informer.HasSynced)

			key := fmt.Sprintf("%s/%s", domainNamespace, domainName)
			verifyObj(key, domain, Default)

			time.Sleep(time.Duration(resyncPeriod+1) * time.Second)

			obj, exists, err := informer.GetStore().GetByKey(key)
			Expect(err).ToNot(HaveOccurred())
			Expect(exists).To(BeTrue())

			eventDomain := obj.(*api.Domain)
			val, ok := eventDomain.ObjectMeta.Labels["some-label"]

			Expect(ok).To(BeTrue())
			Expect(val).To(Equal("some-value"))
		})

		It("should detect unresponsive sockets.", func() {
			f, err := os.Create(socketPath)
			Expect(err).ToNot(HaveOccurred())
			Expect(f.Close()).To(Succeed())

			d := newDomainWatcher(
				context.Background(),
				func(ctx context.Context, c chan watch.Event) error {
					return notifyserver.RunServer(shareDir, ctx.Done(), c, nil, nil)
				},
				1,
				1*time.Hour,
				nil,
				new(int),
				ghostRecordStore,
			)
			defer d.Stop()

			timedOut := false
			// The timeout on trying to dial the socket is 5 seconds, doubling that to make sure we reach that point
			// before our own timeout.
			timeout := time.After(10 * time.Second)
			select {
			case event := <-d.result:
				Expect(event.Type).To(Equal(watch.Modified))
				Expect(event.Object.(*api.Domain).ObjectMeta.DeletionTimestamp).ToNot(BeNil())
			case <-timeout:
				timedOut = true
			}

			Expect(timedOut).To(BeFalse())
		})

		It("should detect responsive sockets and not mark for deletion.", func() {
			l, err := net.Listen("unix", socketPath)
			Expect(err).ToNot(HaveOccurred())
			defer l.Close()

			go func() {
				for {
					conn, err := l.Accept()
					if err != nil {
						// closes when socket listener is closed
						return
					}
					Expect(conn.Close()).To(Succeed())
				}
			}()

			d := newDomainWatcher(
				context.Background(),
				func(ctx context.Context, c chan watch.Event) error {
					return notifyserver.RunServer(shareDir, ctx.Done(), c, nil, nil)
				},
				1,
				1*time.Hour,
				nil,
				new(int),
				ghostRecordStore,
			)
			defer d.Stop()

			timedOut := false
			timeout := time.After(5 * time.Second)
			select {
			case _ = <-d.result:
				// fall through
			case <-timeout:
				timedOut = true
			}

			Expect(timedOut).To(BeTrue())
		})

		It("should not return errors when encountering disconnected clients at startup.", func() {
			var list []*api.Domain

			domain := api.NewMinimalDomain(domainName)
			list = append(list, domain)

			domainManager.EXPECT().ListAllDomains().Return(list, nil)
			domainManager.EXPECT().GetGuestOSInfo().Return(&api.GuestOSInfo{})
			domainManager.EXPECT().InterfacesStatus().Return([]api.InterfaceStatus{})

			runCMDServer(wg, socketPath, domainManager, stopChan, nil)
			// ensure we can connect to the server first.
			client, err := cmdclient.NewClient(socketPath)
			Expect(err).ToNot(HaveOccurred())
			client.Close()

			runInformer(wg, stopChan, informer)
			cache.WaitForCacheSync(stopChan, informer.HasSynced)

			key := fmt.Sprintf("%s/%s", domainNamespace, domainName)
			verifyObj(key, domain, Default)
		})

		It("should watch for domain events.", func() {
			domain := api.NewMinimalDomainWithUUID("test", "test-uid")
			domain.UID = domain.Spec.Metadata.KubeVirt.UID

			// mimic the pipe virt-handler creates for the VMI of the domain
			listener, err := net.Listen("unix", filepath.Join(shareDir, "domain-notify-pipe.sock"))
			Expect(err).ToNot(HaveOccurred())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			identity := auth.Identity{Namespace: domain.Namespace, Name: domain.Name, UID: domain.UID}
			pipe.Serve(ctx, log.Log, listener, pipe.NewConnectToNotifyFunc(shareDir, identity))

			runInformer(wg, stopChan, informer)
			cache.WaitForCacheSync(stopChan, informer.HasSynced)

			client := notifyclient.NewNotifier(notifyclient.NewGRPCNotifyClient(shareDir))

			// verify add
			err = client.SendDomainEvent(watch.Event{Type: watch.Added, Object: domain})
			Expect(err).ToNot(HaveOccurred())
			Eventually(func(g Gomega) { verifyObj("default/test", domain, g) }, time.Second, 200*time.Millisecond).Should(Succeed())

			// verify modify
			domain.Spec.UUID = "fakeuuid"
			err = client.SendDomainEvent(watch.Event{Type: watch.Modified, Object: domain})
			Expect(err).ToNot(HaveOccurred())
			Eventually(func(g Gomega) { verifyObj("default/test", domain, g) }, time.Second, 200*time.Millisecond).Should(Succeed())

			// verify modify
			err = client.SendDomainEvent(watch.Event{Type: watch.Deleted, Object: domain})
			Expect(err).ToNot(HaveOccurred())
			Eventually(func(g Gomega) { verifyObj("default/test", nil, g) }, time.Second, 200*time.Millisecond).Should(Succeed())
		})
	})
})

var _ = Describe("Domain watcher ListerWatcher", func() {
	Context("consecutive failure across watcher restarts", func() {
		It("should accumulate failures across Watch() calls via ListerWatcher", func() {
			origMax := notifyServerMaxConsecutiveFails
			origHealthy := notifyServerHealthyRunTime
			defer func() {
				notifyServerMaxConsecutiveFails = origMax
				notifyServerHealthyRunTime = origHealthy
			}()
			notifyServerMaxConsecutiveFails = 10
			notifyServerHealthyRunTime = 1 * time.Hour

			failCount := 3
			consecutiveFails := new(int)
			runServer := func(_ context.Context, _ chan watch.Event) error {
				return fmt.Errorf("permanent failure")
			}
			lw := &cache.ListWatch{
				WatchFuncWithContext: func(ctx context.Context, _ metav1.ListOptions) (watch.Interface, error) {
					return newDomainWatcher(ctx, runServer, 10, 1*time.Hour, nil, consecutiveFails, nil), nil
				},
			}

			// Simulate what SharedInformer does: call WatchWithContext(),
			// drain the result channel, then call it again on failure.
			// Each call creates a new domainWatcher; the counter
			// must persist across all of them.
			ctx := context.Background()
			for range failCount {
				w, err := lw.WatchWithContext(ctx, metav1.ListOptions{})
				Expect(err).ToNot(HaveOccurred())
				for range w.ResultChan() {
				}
			}

			// Retrieve the shared counter from the next watcher.
			w, err := lw.WatchWithContext(ctx, metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			dw := w.(*domainWatcher)
			// Wait for this watcher to also finish (it will fail too).
			for range dw.ResultChan() {
			}
			// The counter should reflect all failures, including the
			// last watcher. If counters are not shared, this will be 1.
			Expect(*dw.consecutiveFails).To(Equal(failCount + 1))
		})
	})
})

var _ = Describe("Iterable checkpoint manager", func() {
	It("should list all keys", func() {
		icp := NewIterableCheckpointManager(GinkgoT().TempDir(), GinkgoT().TempDir())

		Expect(icp.Store("one", "hi")).To(Succeed())
		Expect(icp.Store("two", "hey")).To(Succeed())

		keys := icp.ListKeys()
		Expect(keys).To(ContainElements("two", "one"))
	})
})

var _ = Describe("List", func() {
	var ghostCacheDir string
	var ghostRecordStore *GhostRecordStore

	BeforeEach(func() {
		ghostCacheDir = GinkgoT().TempDir()
		ghostRecordStore = InitializeGhostRecordCache(NewIterableCheckpointManager(ghostCacheDir, GinkgoT().TempDir()))
	})

	It("should return domain with Unknown status when socket exists but connection fails", func() {
		socketDir := GinkgoT().TempDir()
		socketPath := filepath.Join(socketDir, "cmd.sock")

		err := os.WriteFile(socketPath, []byte{}, 0600)
		Expect(err).ToNot(HaveOccurred())

		err = ghostRecordStore.Add("test-ns", "test-vmi", socketPath, "uid-1234")
		Expect(err).ToNot(HaveOccurred())

		list, err := ghostRecordStore.List(context.TODO(), metav1.ListOptions{})
		Expect(err).ToNot(HaveOccurred())
		domains := list.(*api.DomainList).Items
		Expect(domains).To(HaveLen(1))
		Expect(domains[0].ObjectMeta.Namespace).To(Equal("test-ns"))
		Expect(domains[0].ObjectMeta.Name).To(Equal("test-vmi"))
		Expect(domains[0].ObjectMeta.UID).To(BeEquivalentTo("uid-1234"))
		Expect(domains[0].Status.Status).To(Equal(api.Unknown))
		Expect(domains[0].ObjectMeta.DeletionTimestamp).To(BeNil())
	})

	It("should return domain with DeletionTimestamp when socket file does not exist", func() {
		socketPath := "/nonexistent/path/cmd.sock"

		err := ghostRecordStore.Add("test-ns", "test-vmi", socketPath, "uid-1234")
		Expect(err).ToNot(HaveOccurred())

		list, err := ghostRecordStore.List(context.TODO(), metav1.ListOptions{})
		Expect(err).ToNot(HaveOccurred())
		domains := list.(*api.DomainList).Items
		Expect(domains).To(HaveLen(1))
		Expect(domains[0].ObjectMeta.Namespace).To(Equal("test-ns"))
		Expect(domains[0].ObjectMeta.Name).To(Equal("test-vmi"))
		Expect(domains[0].ObjectMeta.DeletionTimestamp).ToNot(BeNil())
	})

	// TODO add the reachable socket
	It("should handle mix of reachable, unreachable, and missing sockets", func() {
		socketDir := GinkgoT().TempDir()

		unreachablePath := filepath.Join(socketDir, "unreachable.sock")
		err := os.WriteFile(unreachablePath, []byte{}, 0600)
		Expect(err).ToNot(HaveOccurred())
		err = ghostRecordStore.Add("ns1", "unreachable-vmi", unreachablePath, "uid-1")
		Expect(err).ToNot(HaveOccurred())

		missingPath := filepath.Join(socketDir, "missing.sock")
		err = ghostRecordStore.Add("ns2", "missing-vmi", missingPath, "uid-2")
		Expect(err).ToNot(HaveOccurred())

		list, err := ghostRecordStore.List(context.TODO(), metav1.ListOptions{})
		Expect(err).ToNot(HaveOccurred())
		domains := list.(*api.DomainList).Items
		Expect(domains).To(HaveLen(2))

		var unknownDomain, deletedDomain *api.Domain
		for _, d := range domains {
			if d.Status.Status == api.Unknown {
				unknownDomain = &d
			}
			if d.ObjectMeta.DeletionTimestamp != nil {
				deletedDomain = &d
			}
		}

		Expect(unknownDomain).ToNot(BeNil())
		Expect(unknownDomain.ObjectMeta.Name).To(Equal("unreachable-vmi"))

		Expect(deletedDomain).ToNot(BeNil())
		Expect(deletedDomain.ObjectMeta.Name).To(Equal("missing-vmi"))
	})

	// TODO Test with fake server

})

func runCMDServer(wg *sync.WaitGroup, socketPath string,
	domainManager virtwrap.DomainManager,
	stopChan chan struct{},
	options *cmdserver.ServerOptions) {
	wg.Add(1)

	done, err := grpcserver.RunServer(stopChan, socketPath,
		cmdserver.RegisterCmdServer(cmdserver.NewLauncher(domainManager, options)),
	)
	Expect(err).To(Not(HaveOccurred()))
	go func() {
		<-done
		wg.Done()
	}()
}

func runInformer(wg *sync.WaitGroup, stopChan chan struct{}, informer cache.SharedInformer) {
	wg.Go(func() { informer.Run(stopChan) })
}
