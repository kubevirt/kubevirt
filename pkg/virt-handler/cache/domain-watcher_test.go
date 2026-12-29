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
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"

	v1 "kubevirt.io/api/core/v1"

	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	cmdserver "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cmd-server"
)

var _ = Describe("Domain Watcher", func() {
	Context("ghostRecordSocketSource", func() {
		It("should return the sockets of the ghost record cache", func() {
			const podUID = "5678"
			const socketPath = "/path/to/domainsock"

			ghostCacheDir := GinkgoT().TempDir()

			ghostRecordStore := InitializeGhostRecordCache(NewIterableCheckpointManager(ghostCacheDir, GinkgoT().TempDir()))

			err := ghostRecordStore.Add("test-ns", "test-domain", socketPath, podUID)
			Expect(err).ToNot(HaveOccurred())

			entries := ghostRecordSocketSource(ghostRecordStore)()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0].path).To(Equal(socketPath))
			Expect(entries[0].newDomain(api.DomainStatus{}).Name).To(Equal("test-domain"))
		})

		It("should return nothing for a nil store", func() {
			Expect(ghostRecordSocketSource(nil)()).To(BeNil())
		})
	})

	Context("consecutive failure panic", func() {
		It("should panic after reaching max consecutive failures", func() {
			origMax := notifyServerMaxConsecutiveFails
			origHealthy := notifyServerHealthyRunTime
			defer func() {
				notifyServerMaxConsecutiveFails = origMax
				notifyServerHealthyRunTime = origHealthy
			}()
			notifyServerMaxConsecutiveFails = 1
			notifyServerHealthyRunTime = 1 * time.Hour

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d := &domainWatcher{
				unresponsiveSockets: make(map[string]int64),
				consecutiveFails:    new(int),
				result:              make(chan watch.Event, 100),
				cancel:              cancel,
			}
			d.wg.Add(1)

			runServer := func(_ context.Context, _ chan watch.Event) error {
				return fmt.Errorf("permanent failure")
			}
			Expect(func() { d.worker(ctx, runServer, 1*time.Hour, 10) }).To(PanicWith(
				ContainSubstring("domain notify server reached max consecutive failures")))
		})
	})

	Context("send", func() {
		It("should deliver the event when the result channel is read", func() {
			d := &domainWatcher{result: make(chan watch.Event, 1)}

			Expect(d.send(context.Background(), watch.Event{Type: watch.Modified})).To(BeTrue())
			Expect(<-d.result).To(Equal(watch.Event{Type: watch.Modified}))
		})

		It("should give up instead of blocking forever once ctx is done", func() {
			d := &domainWatcher{result: make(chan watch.Event)}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			sent := make(chan bool, 1)
			go func() {
				sent <- d.send(ctx, watch.Event{Type: watch.Modified})
			}()

			Eventually(sent, 500*time.Millisecond).Should(Receive(BeFalse()))
		})
	})

	Context("Stop() idempotency", func() {
		It("should not panic when Stop is called twice", func() {
			d := newDomainWatcher(
				context.Background(),
				func(context.Context, chan watch.Event) error {
					return fmt.Errorf("injected error")
				},
				1,
				1*time.Hour,
				nil,
				new(int),
				noSockets,
			)

			Eventually(d.result).Should(BeClosed())

			Expect(func() { d.Stop() }).ShouldNot(Panic())
			Expect(func() { d.Stop() }).ShouldNot(Panic())
		})
	})

	Context("handleStaleSocketConnections", func() {
		var ghostCacheDir string
		var ghostRecordStore *GhostRecordStore

		BeforeEach(func() {
			ghostCacheDir = GinkgoT().TempDir()
			ghostRecordStore = InitializeGhostRecordCache(
				NewIterableCheckpointManager(ghostCacheDir, GinkgoT().TempDir()),
			)
		})

		It("should delete socket from unresponsiveSockets when it becomes responsive", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Create a listening socket that we can connect to
			socketDir := GinkgoT().TempDir()
			socketPath := filepath.Join(socketDir, "test.sock")

			// Create a listener on the socket
			listener, err := net.Listen("unix", socketPath)
			Expect(err).ToNot(HaveOccurred())
			defer listener.Close()

			// Add socket to ghost records
			err = ghostRecordStore.Add("test-ns", "test-domain", socketPath, "test-uid")
			Expect(err).ToNot(HaveOccurred())

			// Create domain watcher with socket already marked as unresponsive
			d := &domainWatcher{
				unresponsiveSockets: map[string]int64{socketPath: time.Now().UTC().Unix()},
				consecutiveFails:    new(int),
				result:              make(chan watch.Event, 100),
				cancel:              cancel,
				sockets:             ghostRecordSocketSource(ghostRecordStore),
			}

			// Call handleStaleSocketConnections - the socket is now responsive
			err = d.handleStaleSocketConnections(ctx, 10)
			Expect(err).ToNot(HaveOccurred())

			// Socket should be deleted from unresponsiveSockets
			_, exists := d.unresponsiveSockets[socketPath]
			Expect(exists).To(BeFalse())
		})

		It("should keep socket in unresponsiveSockets if still unresponsive and timeout not exceeded", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Use a non-existent socket path (will always fail to dial)
			socketPath := filepath.Join(GinkgoT().TempDir(), "nonexistent.sock")

			// Add socket to ghost records
			err := ghostRecordStore.Add("test-ns", "test-domain", socketPath, "test-uid")
			Expect(err).ToNot(HaveOccurred())

			// Mark socket as recently unresponsive (less than timeout)
			now := time.Now().UTC().Unix()
			d := &domainWatcher{
				unresponsiveSockets: map[string]int64{socketPath: now},
				consecutiveFails:    new(int),
				result:              make(chan watch.Event, 100),
				cancel:              cancel,
				sockets:             ghostRecordSocketSource(ghostRecordStore),
			}

			watchdogTimeout := 10
			err = d.handleStaleSocketConnections(ctx, watchdogTimeout)
			Expect(err).ToNot(HaveOccurred())

			// Socket should still be in unresponsiveSockets
			timestamp, exists := d.unresponsiveSockets[socketPath]
			Expect(exists).To(BeTrue())
			Expect(timestamp).To(Equal(now))
		})

		It("should send Modified event when socket timeout is exceeded", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Use a non-existent socket path
			socketPath := filepath.Join(GinkgoT().TempDir(), "nonexistent.sock")

			// Add socket to ghost records
			err := ghostRecordStore.Add("test-ns", "test-domain", socketPath, "test-uid")
			Expect(err).ToNot(HaveOccurred())

			// Mark socket as unresponsive for longer than timeout
			watchdogTimeout := 10
			oldTime := time.Now().UTC().Unix() - int64(watchdogTimeout) - 5
			d := &domainWatcher{
				unresponsiveSockets: map[string]int64{socketPath: oldTime},
				consecutiveFails:    new(int),
				result:              make(chan watch.Event, 100),
				cancel:              cancel,
				sockets:             ghostRecordSocketSource(ghostRecordStore),
			}

			err = d.handleStaleSocketConnections(ctx, watchdogTimeout)
			Expect(err).ToNot(HaveOccurred())

			// Should have sent an event
			Eventually(d.result).Should(Receive(HaveField("Type", watch.Modified)))
		})

		It("should add newly unresponsive socket to map", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Use a non-existent socket path (will be unresponsive)
			socketPath := filepath.Join(GinkgoT().TempDir(), "nonexistent.sock")

			// Add socket to ghost records
			err := ghostRecordStore.Add("test-ns", "test-domain", socketPath, "test-uid")
			Expect(err).ToNot(HaveOccurred())

			d := &domainWatcher{
				unresponsiveSockets: make(map[string]int64),
				consecutiveFails:    new(int),
				result:              make(chan watch.Event, 100),
				cancel:              cancel,
				sockets:             ghostRecordSocketSource(ghostRecordStore),
			}

			err = d.handleStaleSocketConnections(ctx, 10)
			Expect(err).ToNot(HaveOccurred())

			// Socket should be added to unresponsiveSockets
			_, exists := d.unresponsiveSockets[socketPath]
			Expect(exists).To(BeTrue())
		})

		It("should handle multiple sockets with different states", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			socketDir := GinkgoT().TempDir()

			// Socket 1: responsive (has listener)
			socket1Path := filepath.Join(socketDir, "responsive.sock")
			listener1, err := net.Listen("unix", socket1Path)
			Expect(err).ToNot(HaveOccurred())
			defer listener1.Close()

			// Socket 2: unresponsive (non-existent)
			socket2Path := filepath.Join(socketDir, "unresponsive.sock")

			// Socket 3: was unresponsive, now responsive
			socket3Path := filepath.Join(socketDir, "recovered.sock")
			listener3, err := net.Listen("unix", socket3Path)
			Expect(err).ToNot(HaveOccurred())
			defer listener3.Close()

			// Add sockets to ghost records
			for i, path := range []string{socket1Path, socket2Path, socket3Path} {
				err := ghostRecordStore.Add("test-ns", fmt.Sprintf("domain-%d", i), path, types.UID(fmt.Sprintf("uid-%d", i)))
				Expect(err).ToNot(HaveOccurred())
			}

			// Initialize domain watcher with socket3 already marked as unresponsive
			now := time.Now().UTC().Unix()
			d := &domainWatcher{
				unresponsiveSockets: map[string]int64{socket3Path: now},
				consecutiveFails:    new(int),
				result:              make(chan watch.Event, 100),
				cancel:              cancel,
				sockets:             ghostRecordSocketSource(ghostRecordStore),
			}

			err = d.handleStaleSocketConnections(ctx, 10)
			Expect(err).ToNot(HaveOccurred())

			// Socket 1 should not be in map (is responsive)
			_, exists := d.unresponsiveSockets[socket1Path]
			Expect(exists).To(BeFalse())

			// Socket 2 should be in map (is unresponsive)
			_, exists = d.unresponsiveSockets[socket2Path]
			Expect(exists).To(BeTrue())

			// Socket 3 should be deleted (was unresponsive, now responsive)
			_, exists = d.unresponsiveSockets[socket3Path]
			Expect(exists).To(BeFalse())
		})

		It("should set DeletionTimestamp on domain when socket exceeds timeout", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			socketPath := filepath.Join(GinkgoT().TempDir(), "unresponsive.sock")
			err := ghostRecordStore.Add("test-ns", "test-domain", socketPath, "test-uid")
			Expect(err).ToNot(HaveOccurred())

			// Mark socket as old enough to exceed timeout
			watchdogTimeout := 10
			oldTime := time.Now().UTC().Unix() - int64(watchdogTimeout) - 5
			d := &domainWatcher{
				unresponsiveSockets: map[string]int64{socketPath: oldTime},
				consecutiveFails:    new(int),
				result:              make(chan watch.Event, 100),
				cancel:              cancel,
				sockets:             ghostRecordSocketSource(ghostRecordStore),
			}

			err = d.handleStaleSocketConnections(ctx, watchdogTimeout)
			Expect(err).ToNot(HaveOccurred())

			// Verify the event contains a domain with DeletionTimestamp
			var receivedEvent watch.Event
			Eventually(d.result).Should(Receive(&receivedEvent))
			Expect(receivedEvent.Type).To(Equal(watch.Modified))

			domain, ok := receivedEvent.Object.(*api.Domain)
			Expect(ok).To(BeTrue())
			Expect(domain.ObjectMeta.DeletionTimestamp).ToNot(BeNil())
			Expect(domain.Name).To(Equal("test-domain"))
			Expect(domain.Namespace).To(Equal("test-ns"))
		})

		It("should handle ghost record not existing for unresponsive socket", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Socket path that won't be in ghost records
			socketPath := filepath.Join(GinkgoT().TempDir(), "unknown.sock")

			// Mark socket as unresponsive and exceeding timeout
			watchdogTimeout := 10
			oldTime := time.Now().UTC().Unix() - int64(watchdogTimeout) - 5
			d := &domainWatcher{
				unresponsiveSockets: map[string]int64{socketPath: oldTime},
				consecutiveFails:    new(int),
				result:              make(chan watch.Event, 100),
				cancel:              cancel,
				sockets:             ghostRecordSocketSource(ghostRecordStore),
			}

			// Should not panic or error when ghost record doesn't exist
			err := d.handleStaleSocketConnections(ctx, watchdogTimeout)
			Expect(err).ToNot(HaveOccurred())

			// No event should be sent (record doesn't exist)
			Expect(d.result).To(BeEmpty())
		})

		It("should delete multiple sockets in one call", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			socketDir := GinkgoT().TempDir()

			// Create multiple sockets that are now responsive
			socketPaths := make([]string, 3)
			listeners := make([]net.Listener, 3)
			for i := range 3 {
				socketPath := filepath.Join(socketDir, fmt.Sprintf("responsive-%d.sock", i))
				listener, err := net.Listen("unix", socketPath)
				Expect(err).ToNot(HaveOccurred())
				defer listener.Close()

				socketPaths[i] = socketPath
				listeners[i] = listener

				// Add to ghost records
				err = ghostRecordStore.Add("test-ns", fmt.Sprintf("domain-%d", i), socketPath, types.UID(fmt.Sprintf("uid-%d", i)))
				Expect(err).ToNot(HaveOccurred())
			}

			// Mark all sockets as previously unresponsive
			now := time.Now().UTC().Unix()
			unresponsiveMap := make(map[string]int64)
			for _, path := range socketPaths {
				unresponsiveMap[path] = now
			}

			d := &domainWatcher{
				unresponsiveSockets: unresponsiveMap,
				consecutiveFails:    new(int),
				result:              make(chan watch.Event, 100),
				cancel:              cancel,
				sockets:             ghostRecordSocketSource(ghostRecordStore),
			}

			// Call handleStaleSocketConnections - all sockets are now responsive
			err := d.handleStaleSocketConnections(ctx, 10)
			Expect(err).ToNot(HaveOccurred())

			// All sockets should be deleted from unresponsiveSockets
			for _, path := range socketPaths {
				_, exists := d.unresponsiveSockets[path]
				Expect(exists).To(BeFalse(), "socket %s should be deleted", path)
			}

			// Verify the map is empty
			Expect(d.unresponsiveSockets).To(BeEmpty())
		})
	})

	Context("handleResync", func() {
		It("should close each launcher connection before moving on", func() {
			ghostRecordStore := InitializeGhostRecordCache(
				NewIterableCheckpointManager(GinkgoT().TempDir(), GinkgoT().TempDir()),
			)
			ctrl := gomock.NewController(GinkgoT())

			var launchers []*connCountingListener
			for i := range 2 {
				name := fmt.Sprintf("domain-%d", i)
				domainManager := virtwrap.NewMockDomainManager(ctrl)
				domainManager.EXPECT().ListAllDomains().Return([]*api.Domain{api.NewMinimalDomain(name)}, nil)
				domainManager.EXPECT().GetGuestOSInfo().Return(nil)
				domainManager.EXPECT().InterfacesStatus().Return(nil)

				socketPath := filepath.Join(GinkgoT().TempDir(), "launcher.sock")
				launchers = append(launchers, runConnCountingCmdServer(socketPath, domainManager))
				Expect(ghostRecordStore.Add("test-ns", name, socketPath, types.UID(fmt.Sprintf("uid-%d", i)))).To(Succeed())
			}
			accepted := func() (n int32) {
				for _, l := range launchers {
					n += l.accepted.Load()
				}
				return n
			}
			open := func() (n int32) {
				for _, l := range launchers {
					n += l.open.Load()
				}
				return n
			}

			// Nobody reads the unbuffered result channel until we do, so
			// handleResync waits on every send like it does when the
			// informer is slow.
			d := &domainWatcher{result: make(chan watch.Event), sockets: ghostRecordSocketSource(ghostRecordStore)}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				d.handleResync(ctx)
			}()

			for i := range 2 {
				Eventually(accepted).Should(BeEquivalentTo(i + 1))
				Eventually(open).Should(BeZero(), "launcher connections still open while sending event %d", i+1)
				Eventually(d.result).Should(Receive())
			}
			Eventually(done).Should(BeClosed())
		})
	})

	Context("VMI-based socket discovery", func() {
		const (
			thisNode  = "this-node"
			otherNode = "other-node"
		)

		var vmiStore cache.Store

		vmiKeyFunc := func(obj any) (string, error) {
			vmi := obj.(*v1.VirtualMachineInstance)
			return vmi.Namespace + "/" + vmi.Name, nil
		}

		BeforeEach(func() {
			vmiStore = cache.NewStore(vmiKeyFunc)
			cmdclient.SetPodsBaseDir(GinkgoT().TempDir())
			// Discovery filters ActivePods by node name, so every VMI below
			// has to claim a pod on the node these tests run as.
			GinkgoT().Setenv("NODE_NAME", thisNode)
		})

		// podSocketDir prepares the directory a launcher socket lives in,
		// and returns the socket path itself without creating it.
		podSocketDir := func(podUID string) string {
			Expect(os.MkdirAll(cmdclient.SocketDirectoryOnHost(podUID), 0755)).To(Succeed())
			return cmdclient.SocketFilePathOnHost(podUID)
		}

		createSocketForPod := func(podUID string) string {
			socketPath := podSocketDir(podUID)
			f, err := os.Create(socketPath)
			Expect(err).ToNot(HaveOccurred())
			Expect(f.Close()).To(Succeed())
			return socketPath
		}

		addVMI := func(name string, activePods map[types.UID]string) {
			Expect(vmiStore.Add(&v1.VirtualMachineInstance{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID("uid-" + name)},
				Status:     v1.VirtualMachineInstanceStatus{ActivePods: activePods},
			})).To(Succeed())
		}

		It("should discover sockets for VMI with ActivePods", func() {
			const podUID = "pod-uid-1"
			createSocketForPod(podUID)
			addVMI("test-vmi", map[types.UID]string{podUID: thisNode})

			entries := vmiSocketSource(vmiStore)()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0].path).To(Equal(cmdclient.SocketFilePathOnHost(podUID)))
			Expect(entries[0].newDomain(api.DomainStatus{}).Name).To(Equal("test-vmi"))
		})

		It("should skip pods whose socket does not exist on disk", func() {
			addVMI("no-socket-vmi", map[types.UID]string{"nonexistent-pod": thisNode})

			Expect(vmiSocketSource(vmiStore)()).To(BeEmpty())
		})

		It("should discover sockets for multiple VMIs", func() {
			const pod1, pod2 = "pod-uid-a", "pod-uid-b"
			createSocketForPod(pod1)
			createSocketForPod(pod2)
			addVMI("vmi-1", map[types.UID]string{pod1: thisNode})
			addVMI("vmi-2", map[types.UID]string{pod2: thisNode})

			Expect(vmiSocketSource(vmiStore)()).To(HaveLen(2))
		})

		It("should handle VMI with no ActivePods", func() {
			addVMI("empty-vmi", nil)

			Expect(vmiSocketSource(vmiStore)()).To(BeEmpty())
		})

		It("should skip ActivePods entries for other nodes without touching the filesystem", func() {
			const localPod, remotePod = "local-pod-uid", "remote-pod-uid"
			// Both sockets exist on this filesystem. Only the node name
			// distinguishes them, so a missing node filter would find two.
			createSocketForPod(localPod)
			createSocketForPod(remotePod)
			addVMI("node-filtered-vmi", map[types.UID]string{localPod: thisNode, remotePod: otherNode})

			entries := vmiSocketSource(vmiStore)()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0].path).To(Equal(cmdclient.SocketFilePathOnHost(localPod)))
		})

		It("should report no socket for a VMI with more than one local socket", func() {
			const first, second = "first-pod-uid", "second-pod-uid"
			createSocketForPod(first)
			createSocketForPod(second)
			addVMI("ambiguous-vmi", map[types.UID]string{first: thisNode, second: thisNode})

			// Domains are keyed by namespace/name, so emitting one event per
			// socket would make the two launchers overwrite each other every
			// resync. Reporting neither is what GetLauncherClient does too.
			Expect(vmiSocketSource(vmiStore)()).To(BeEmpty())
		})

		It("should discover only the local pod during migration", func() {
			const localPod, remotePod = "local-pod", "remote-pod"
			createSocketForPod(localPod)
			// Do not create a socket for the remote pod, it is on another node
			addVMI("migrating-vmi", map[types.UID]string{localPod: thisNode, remotePod: otherNode})

			entries := vmiSocketSource(vmiStore)()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0].path).To(Equal(cmdclient.SocketFilePathOnHost(localPod)))
		})

		It("should return nil when vmiStore is nil", func() {
			Expect(vmiSocketSource(nil)()).To(BeNil())
		})

		It("should list a launcher that started while virt-handler was down", func() {
			const podUID = "restarted-pod-uid"
			runLauncher(podSocketDir(podUID), "restarted-vmi")
			addVMI("restarted-vmi", map[types.UID]string{podUID: thisNode})

			// This is the case the ghost record cache cannot serve: nothing
			// wrote a record for a launcher that came up while virt-handler
			// was not running, so its cache is empty.
			ghosts := InitializeGhostRecordCache(
				NewIterableCheckpointManager(GinkgoT().TempDir(), GinkgoT().TempDir()),
			)
			Expect(domainsFrom(ghostRecordSocketSource(ghosts))).To(BeEmpty())

			domains := domainsFrom(vmiSocketSource(vmiStore))
			Expect(domains).To(HaveLen(1))
			Expect(domains[0].Name).To(Equal("restarted-vmi"))
		})

		It("should report the ghost record half while the VMI store is still empty", func() {
			// This is why the domain informer waits for the VMI informer: an
			// early List is not empty, it is incomplete, and what is missing
			// is exactly what this gate exists to find.
			const podUID = "unsynced-pod-uid"
			socket := podSocketDir(podUID)
			runLauncher(socket, "unsynced-vmi")

			ghosts := InitializeGhostRecordCache(
				NewIterableCheckpointManager(GinkgoT().TempDir(), GinkgoT().TempDir()),
			)
			sockets := unionSocketSource(vmiSocketSource(vmiStore), ghostRecordSocketSource(ghosts))

			Expect(sockets()).To(BeEmpty())

			Expect(ghosts.Add("ns", "unsynced-vmi", socket, "uid-unsynced-vmi")).To(Succeed())
			Expect(sockets()).To(HaveLen(1))

			addVMI("unsynced-vmi", map[types.UID]string{podUID: thisNode})
			Expect(sockets()).To(HaveLen(1))
		})

		It("should report one socket for a VMI with two local sockets", func() {
			// ActivePods cannot tell which of the two to poll, so it reports
			// neither. The record names the one virt-handler adopted, and
			// one stable domain per key is the point: two would overwrite
			// each other every resync.
			const first, second = "first-pod-uid", "second-pod-uid"
			adopted := createSocketForPod(first)
			createSocketForPod(second)
			addVMI("ambiguous-vmi", map[types.UID]string{first: thisNode, second: thisNode})

			ghosts := InitializeGhostRecordCache(
				NewIterableCheckpointManager(GinkgoT().TempDir(), GinkgoT().TempDir()),
			)
			Expect(ghosts.Add("ns", "ambiguous-vmi", adopted, "uid-ambiguous-vmi")).To(Succeed())

			entries := unionSocketSource(vmiSocketSource(vmiStore), ghostRecordSocketSource(ghosts))()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0].path).To(Equal(adopted))
		})

		It("should report Unknown for a socket that exists but cannot be dialled", func() {
			const podUID = "undiallable-pod-uid"
			Expect(os.WriteFile(podSocketDir(podUID), []byte("not-a-socket"), 0644)).To(Succeed())
			addVMI("unknown-vmi", map[types.UID]string{podUID: thisNode})

			// The file exists but is not a socket, so the dial fails and the
			// domain is preserved with Unknown rather than dropped, which is
			// what sync() skips.
			domains := domainsFrom(vmiSocketSource(vmiStore))
			Expect(domains).To(HaveLen(1))
			Expect(domains[0].Status.Status).To(Equal(api.Unknown))
		})

		It("should report a socket both sources know about only once", func() {
			const podUID = "shared-pod-uid"
			socket := createSocketForPod(podUID)
			addVMI("shared-vmi", map[types.UID]string{podUID: thisNode})

			ghosts := InitializeGhostRecordCache(
				NewIterableCheckpointManager(GinkgoT().TempDir(), GinkgoT().TempDir()),
			)
			Expect(ghosts.Add("ns", "shared-vmi", socket, "uid-shared-vmi")).To(Succeed())

			entries := unionSocketSource(vmiSocketSource(vmiStore), ghostRecordSocketSource(ghosts))()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0].path).To(Equal(socket))
		})

		It("should keep reporting a launcher whose VMI has left the cluster", func() {
			// The record is the only trace left of it: ActivePods went with
			// the VMI. Without it the domain informer would never see this
			// launcher again, and nothing would shut it down or reclaim what
			// it leaves behind.
			const podUID = "orphan-pod-uid"
			socket := podSocketDir(podUID)
			runLauncher(socket, "orphan-vmi")

			ghosts := InitializeGhostRecordCache(
				NewIterableCheckpointManager(GinkgoT().TempDir(), GinkgoT().TempDir()),
			)
			Expect(ghosts.Add("ns", "orphan-vmi", socket, "uid-orphan")).To(Succeed())

			Expect(domainsFrom(vmiSocketSource(vmiStore))).To(BeEmpty())

			domains := domainsFrom(unionSocketSource(vmiSocketSource(vmiStore), ghostRecordSocketSource(ghosts)))
			Expect(domains).To(HaveLen(1))
			Expect(domains[0].Name).To(Equal("orphan-vmi"))
		})

		It("should drive handleResync from the VMI store, not ghost records", func() {
			const podUID = "resync-pod-uid"
			runLauncher(podSocketDir(podUID), "resync-vmi")
			addVMI("resync-vmi", map[types.UID]string{podUID: thisNode})

			d := &domainWatcher{
				result:  make(chan watch.Event, 1),
				sockets: vmiSocketSource(vmiStore),
			}
			d.handleResync(context.Background())

			var event watch.Event
			Expect(d.result).To(Receive(&event))
			Expect(event.Type).To(Equal(watch.Modified))
			Expect(event.Object.(*api.Domain).Name).To(Equal("resync-vmi"))
		})

		It("should detect stale sockets from the VMI store instead of ghost records", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			const podUID = "stale-pod-uid"
			socketPath := createSocketForPod(podUID)
			addVMI("stale-vmi", map[types.UID]string{podUID: thisNode})

			watchdogTimeout := 10
			oldTime := time.Now().UTC().Unix() - int64(watchdogTimeout) - 5
			d := &domainWatcher{
				sockets:             vmiSocketSource(vmiStore),
				unresponsiveSockets: map[string]int64{socketPath: oldTime},
				consecutiveFails:    new(int),
				result:              make(chan watch.Event, 100),
				cancel:              cancel,
			}

			Expect(d.handleStaleSocketConnections(ctx, watchdogTimeout)).To(Succeed())

			var receivedEvent watch.Event
			Eventually(d.result).Should(Receive(&receivedEvent))
			domain, ok := receivedEvent.Object.(*api.Domain)
			Expect(ok).To(BeTrue())
			Expect(domain.Name).To(Equal("stale-vmi"))
			Expect(domain.ObjectMeta.DeletionTimestamp).ToNot(BeNil())
		})
	})

})

// runLauncher serves a launcher command socket that reports one domain.
func runLauncher(socketPath, domainName string) {
	domainManager := virtwrap.NewMockDomainManager(gomock.NewController(GinkgoT()))
	domainManager.EXPECT().ListAllDomains().Return([]*api.Domain{api.NewMinimalDomain(domainName)}, nil).AnyTimes()
	domainManager.EXPECT().GetGuestOSInfo().Return(nil).AnyTimes()
	domainManager.EXPECT().InterfacesStatus().Return(nil).AnyTimes()
	runConnCountingCmdServer(socketPath, domainManager)
}

// connCountingListener counts the connections it accepted and how many of
// them are still open.
type connCountingListener struct {
	net.Listener
	accepted atomic.Int32
	open     atomic.Int32
}

func (l *connCountingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.accepted.Add(1)
	l.open.Add(1)
	return &countedConn{Conn: conn, open: &l.open}, nil
}

type countedConn struct {
	net.Conn
	open      *atomic.Int32
	closeOnce sync.Once
}

func (c *countedConn) Close() error {
	c.closeOnce.Do(func() { c.open.Add(-1) })
	return c.Conn.Close()
}

func runConnCountingCmdServer(socketPath string, domainManager virtwrap.DomainManager) *connCountingListener {
	listener, err := net.Listen("unix", socketPath)
	Expect(err).ToNot(HaveOccurred())
	counting := &connCountingListener{Listener: listener}

	server := grpc.NewServer()
	cmdserver.RegisterCmdServer(cmdserver.NewLauncher(domainManager, nil))(server)
	go func() { _ = server.Serve(counting) }()
	DeferCleanup(server.Stop)
	return counting
}
