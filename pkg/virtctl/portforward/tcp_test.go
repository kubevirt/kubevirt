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

package portforward

import (
	"errors"
	"io"
	"net"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kvcorev1 "kubevirt.io/client-go/kubevirt/typed/core/v1"
)

type fakeStream struct {
	conn net.Conn
}

func (f *fakeStream) Stream(_ kvcorev1.StreamOptions) error { return nil }
func (f *fakeStream) AsConn() net.Conn                      { return f.conn }

// failOnceResource fails to open the first tunnel and returns conn for the following ones.
type failOnceResource struct {
	failed bool
	conn   net.Conn
}

func (f *failOnceResource) PortForward(_ string, _ int, _ string) (kvcorev1.StreamInterface, error) {
	if !f.failed {
		f.failed = true
		return nil, errors.New("dialing VM: connection refused")
	}
	return &fakeStream{conn: f.conn}, nil
}

var _ = Describe("TCP port forward", func() {
	const timeout = 5 * time.Second

	It("should keep accepting connections after failing to open a tunnel", func() {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).ToNot(HaveOccurred())

		tunnel, guest := net.Pipe()
		DeferCleanup(guest.Close)

		forwarder := portForwarder{
			kind:      vmi,
			namespace: "default",
			name:      "testvmi",
			resource:  &failOnceResource{conn: tunnel},
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			forwarder.waitForConnection(listener, forwardedPort{local: 8080, remote: 80, protocol: protocolTCP})
		}()
		DeferCleanup(func() {
			// Wait for the accept loop, it must not use the global logger after the test ended
			Expect(listener.Close()).To(Succeed())
			Eventually(done).WithTimeout(timeout).Should(BeClosed())
		})

		dial := func() net.Conn {
			conn, err := net.DialTimeout("tcp", listener.Addr().String(), timeout)
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(conn.Close)
			Expect(conn.SetDeadline(time.Now().Add(timeout))).To(Succeed())
			return conn
		}

		By("closing the connection whose tunnel could not be opened")
		_, err = dial().Read(make([]byte, 1))
		Expect(err).To(MatchError(io.EOF))

		By("forwarding the next connection")
		conn := dial()
		Expect(guest.SetDeadline(time.Now().Add(timeout))).To(Succeed())
		_, err = guest.Write([]byte("hello"))
		Expect(err).ToNot(HaveOccurred())

		buf := make([]byte, len("hello"))
		_, err = io.ReadFull(conn, buf)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(buf)).To(Equal("hello"))

		By("closing the connection when the guest closes the tunnel")
		Expect(guest.Close()).To(Succeed())
		_, err = conn.Read(buf)
		Expect(err).To(MatchError(io.EOF))
	})
})
