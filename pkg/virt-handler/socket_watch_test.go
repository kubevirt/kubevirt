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
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/util/workqueue"

	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
)

var _ = Describe("launcher socket watch", func() {
	const key = "default/testvmi"

	var (
		queue workqueue.TypedRateLimitingInterface[string]
		watch *launcherSocketWatch
		dir   string
	)

	BeforeEach(func() {
		queue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
		watch = newLauncherSocketWatch(queue, nil)
		dir = GinkgoT().TempDir()
	})

	AfterEach(func() {
		watch.close()
		queue.ShutDown()
	})

	It("does not watch when the socket directory is not on this node", func() {
		Expect(watch.arm(key, nil)).To(BeFalse())
		Expect(watch.watcher).To(BeNil())
	})

	It("requeues immediately when launcher-sock is already present", func() {
		socket := filepath.Join(dir, cmdclient.StandardLauncherSocketFileName)
		Expect(os.WriteFile(socket, []byte{}, 0o600)).To(Succeed())

		Expect(watch.arm(key, []string{dir})).To(BeTrue())
		Expect(queue.Len()).To(Equal(1))
	})

	It("requeues when virt-launcher renames the socket into place", func() {
		Expect(watch.arm(key, []string{dir})).To(BeTrue())
		Expect(queue.Len()).To(Equal(0))

		initSocket := filepath.Join(dir, cmdclient.StandardInitLauncherSocketFileName)
		Expect(os.WriteFile(initSocket, []byte{}, 0o600)).To(Succeed())
		Consistently(queue.Len, 200*time.Millisecond, 20*time.Millisecond).Should(Equal(0))

		socket := filepath.Join(dir, cmdclient.StandardLauncherSocketFileName)
		Expect(os.Rename(initSocket, socket)).To(Succeed())
		Eventually(queue.Len, 3*time.Second, 20*time.Millisecond).Should(Equal(1))
		item, _ := queue.Get()
		Expect(item).To(Equal(key))
	})
})
