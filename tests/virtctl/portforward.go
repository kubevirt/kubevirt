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
 * Copyright The KubeVirt Authors
 *
 */

package virtctl

import (
	"context"
	"fmt"
	"net"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/tests/clientcmd"
	"kubevirt.io/kubevirt/tests/console"
	"kubevirt.io/kubevirt/tests/decorators"
	"kubevirt.io/kubevirt/tests/framework/kubevirt"
	"kubevirt.io/kubevirt/tests/libnet"
	"kubevirt.io/kubevirt/tests/libvmifact"
	"kubevirt.io/kubevirt/tests/libwait"
	"kubevirt.io/kubevirt/tests/testsuite"
)

var _ = Describe(SIG("[sig-compute]port-forward", decorators.SigCompute, Ordered, decorators.OncePerOrderedCleanup, func() {
	const (
		echoPort        = 1700
		maxDatagramSize = 65535
	)
	var vmi *v1.VirtualMachineInstance

	BeforeAll(func() {
		var err error
		vmi = libvmifact.NewFedora(libnet.WithMasqueradeNetworking())
		vmi, err = kubevirt.Client().VirtualMachineInstance(testsuite.GetTestNamespace(nil)).
			Create(context.Background(), vmi, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		vmi = libwait.WaitUntilVMIReady(vmi, console.LoginToFedora)

		By("starting a UDP echo server in the VMI")
		Expect(console.RunCommand(vmi, fmt.Sprintf(`python3 -c "import socket; s = socket.socket(type=socket.SOCK_DGRAM); `+
			`s.bind(('', %d)); exec('while True: s.sendto(*s.recvfrom(%d))')" &`, echoPort, maxDatagramSize), time.Minute)).To(Succeed())
	})

	DescribeTable("should keep a UDP datagram whole in both directions", func(size int) {
		localPort := findOpenUDPPort()
		_, cmd, err := clientcmd.CreateCommandWithNS(vmi.Namespace, "virtctl",
			"port-forward", "vmi/"+vmi.Name, fmt.Sprintf("udp/%d:%d", localPort, echoPort))
		Expect(err).ToNot(HaveOccurred())
		Expect(cmd.Start()).To(Succeed())
		DeferCleanup(func() {
			Expect(cmd.Process.Kill()).To(Succeed())
			_, err := cmd.Process.Wait()
			Expect(err).ToNot(HaveOccurred())
		})

		datagram := rand.String(size)
		Eventually(func(g Gomega) {
			// Every attempt uses a new source port and therefore a new tunnel, so it never reads a late reply.
			conn, err := (&net.Dialer{}).DialContext(context.Background(), "udp", fmt.Sprintf("127.0.0.1:%d", localPort))
			g.Expect(err).ToNot(HaveOccurred())
			defer conn.Close()
			_, err = conn.Write([]byte(datagram))
			g.Expect(err).ToNot(HaveOccurred())

			g.Expect(conn.SetReadDeadline(time.Now().Add(5 * time.Second))).To(Succeed())
			reply := make([]byte, maxDatagramSize)
			n, err := conn.Read(reply)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(n).To(Equal(size))
			g.Expect(string(reply[:n]) == datagram).To(BeTrue(), "the reply should match the sent datagram")
		}, time.Minute, time.Second).Should(Succeed())
	},
		Entry("of 4 KB", 4000),
		Entry("of 20 KB", 20000),
		Entry("of the maximum size", 65507),
	)
}))

func findOpenUDPPort() int {
	conn, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	Expect(err).ToNot(HaveOccurred())
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).Port
}
