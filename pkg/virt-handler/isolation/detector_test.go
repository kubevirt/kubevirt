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

package isolation

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"

	"kubevirt.io/client-go/api"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/unsafepath"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
)

var _ = Describe("Isolation Detector", func() {

	Context("With an existing socket", func() {

		var socket net.Listener
		var tmpDir string
		var podUID string
		var finished chan struct{} = nil

		podUID = "pid-uid-1234"
		vm := api.NewMinimalVMIWithNS("default", "testvm")
		vm.UID = "1234"
		vm.Status = v1.VirtualMachineInstanceStatus{
			ActivePods: map[types.UID]string{
				types.UID(podUID): "myhost",
			},
		}
		vm.Status.NodeName = "myhost"

		BeforeEach(func() {
			var err error
			tmpDir, err = os.MkdirTemp("", "kubevirt")
			Expect(err).ToNot(HaveOccurred())

			cmdclient.SetPodsBaseDir(tmpDir)

			socketFile := cmdclient.SocketFilePathOnHost(podUID)
			os.MkdirAll(filepath.Dir(socketFile), os.ModePerm)
			socket, err = net.Listen("unix", socketFile)
			Expect(err).ToNot(HaveOccurred())
			finished = make(chan struct{})
			go func() {
				for {
					conn, err := socket.Accept()
					if err != nil {
						close(finished)
						// closes when socket listener is closed
						return
					}
					conn.Close()
				}
			}()
		})

		AfterEach(func() {
			socket.Close()
			os.RemoveAll(tmpDir)
			if finished != nil {
				<-finished
			}
		})

		It("Should detect the PID of the test suite", func() {
			result, err := NewSocketBasedIsolationDetector().Detect(vm)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Pid()).To(Equal(os.Getpid()))
		})

		It("Should detect the PID namespace of the test suite", func() {
			result, err := NewSocketBasedIsolationDetector().Detect(vm)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.PIDNamespace()).To(Equal(fmt.Sprintf("/proc/%d/ns/pid", os.Getpid())))
		})

		It("Should detect the Parent PID of the test suite", func() {
			result, err := NewSocketBasedIsolationDetector().Detect(vm)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.PPid()).To(Equal(os.Getppid()))
		})

		It("Should detect the Mount root of the test suite", func() {
			result, err := NewSocketBasedIsolationDetector().Detect(vm)
			Expect(err).ToNot(HaveOccurred())
			root, err := result.MountRoot()
			Expect(err).ToNot(HaveOccurred())
			Expect(unsafepath.UnsafeAbsolute(root.Raw())).To(Equal(fmt.Sprintf("/proc/%d/root", os.Getpid())))
		})

		It("Should return an error when Detecting a nil VMI", func() {
			result, err := NewSocketBasedIsolationDetector().Detect(nil)
			Expect(err).To(HaveOccurred())
			Expect(result).To(BeNil())
		})

		It("Should invoke the underlying detector only once for repeated Detect calls for the same VMI", func() {
			delegate := &countingDetector{delegate: NewSocketBasedIsolationDetector()}
			detector := NewCachedPodIsolationDetector(delegate)

			result1, err := detector.Detect(vm)
			Expect(err).ToNot(HaveOccurred())
			Expect(delegate.calls.Load()).To(Equal(int32(1)))

			// Close the socket to verify subsequent Detect calls use the cached result rather than dialing
			socket.Close()
			<-finished
			finished = nil

			result2, err := detector.Detect(vm)
			Expect(err).ToNot(HaveOccurred())
			Expect(result2).To(Equal(result1))
			Expect(delegate.calls.Load()).To(Equal(int32(1)))
		})

		It("Should reuse the cached result for a DeepCopy of the same VMI", func() {
			delegate := &countingDetector{delegate: NewSocketBasedIsolationDetector()}
			detector := NewCachedPodIsolationDetector(delegate)

			result1, err := detector.Detect(vm)
			Expect(err).ToNot(HaveOccurred())
			Expect(delegate.calls.Load()).To(Equal(int32(1)))

			socket.Close()
			<-finished
			finished = nil

			result2, err := detector.Detect(vm.DeepCopy())
			Expect(err).ToNot(HaveOccurred())
			Expect(result2).To(Equal(result1))
			Expect(delegate.calls.Load()).To(Equal(int32(1)))
		})

		It("Should invoke the underlying detector again for a different VMI", func() {
			delegate := &countingDetector{delegate: NewSocketBasedIsolationDetector()}
			detector := NewCachedPodIsolationDetector(delegate)

			_, err := detector.Detect(vm)
			Expect(err).ToNot(HaveOccurred())
			Expect(delegate.calls.Load()).To(Equal(int32(1)))

			otherVM := vm.DeepCopy()
			otherVM.UID = "different-uid"
			_, err = detector.Detect(otherVM)
			Expect(err).To(HaveOccurred())
			Expect(delegate.calls.Load()).To(Equal(int32(2)))
		})

		It("Should not cache detection errors", func() {
			// Close socket so initial detect fails
			socket.Close()
			<-finished
			finished = nil

			delegate := &countingDetector{delegate: NewSocketBasedIsolationDetector()}
			detector := NewCachedPodIsolationDetector(delegate)
			_, err := detector.Detect(vm)
			Expect(err).To(HaveOccurred())
			Expect(delegate.calls.Load()).To(Equal(int32(1)))

			// Recreate the socket
			socketFile := cmdclient.SocketFilePathOnHost(podUID)
			socket, err = net.Listen("unix", socketFile)
			Expect(err).ToNot(HaveOccurred())
			finished = make(chan struct{})
			go func() {
				for {
					conn, acceptErr := socket.Accept()
					if acceptErr != nil {
						close(finished)
						return
					}
					conn.Close()
				}
			}()

			result, err := detector.Detect(vm)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.Pid()).To(Equal(os.Getpid()))
			Expect(delegate.calls.Load()).To(Equal(int32(2)))
		})

		It("Should handle nil VMI safely in cached detector", func() {
			detector := NewCachedPodIsolationDetector(NewSocketBasedIsolationDetector())
			result, err := detector.Detect(nil)
			Expect(err).To(HaveOccurred())
			Expect(result).To(BeNil())
		})

		It("Should handle concurrent Detect calls safely", func() {
			delegate := &countingDetector{delegate: NewSocketBasedIsolationDetector()}
			detector := NewCachedPodIsolationDetector(delegate)
			var wg sync.WaitGroup
			const numGoroutines = 20

			for range numGoroutines {
				wg.Add(1)
				go func() {
					defer GinkgoRecover()
					defer wg.Done()
					res, err := detector.Detect(vm)
					Expect(err).ToNot(HaveOccurred())
					Expect(res.Pid()).To(Equal(os.Getpid()))
				}()
			}
			wg.Wait()

			callsAfterConcurrent := delegate.calls.Load()
			Expect(callsAfterConcurrent).To(BeNumerically(">=", 1))

			socket.Close()
			<-finished
			finished = nil

			res, err := detector.Detect(vm)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Pid()).To(Equal(os.Getpid()))
			Expect(delegate.calls.Load()).To(Equal(callsAfterConcurrent))
		})
	})
})

type countingDetector struct {
	delegate PodIsolationDetector
	calls    atomic.Int32
}

func (c *countingDetector) Detect(vm *v1.VirtualMachineInstance) (IsolationResult, error) {
	c.calls.Add(1)
	return c.delegate.Detect(vm)
}

func (c *countingDetector) DetectForSocket(socket string) (IsolationResult, error) {
	return c.delegate.DetectForSocket(socket)
}
