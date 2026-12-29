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

package v1

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/util/rand"
)

var _ = ginkgo.Describe("Websocket", func() {

	ginkgo.Context("data proxied through our websocket proxy", func() {
		var proxy *httptest.Server
		var target *httptest.Server
		var receivedDataHash hash.Hash
		var done chan error
		ginkgo.BeforeEach(func() {
			done = make(chan error)
			receivedDataHash = sha256.New()
			target = newTargetServer(receivedDataHash, done)
			proxy = newProxyServer(target)
		})
		ginkgo.AfterEach(func() {
			proxy.Close()
			target.Close()
		})
		ginkgo.It("should transfer arbitrary sized packets which are bigger and smaller than the websocket buffer", func() {
			proxyCon := dial(proxy)
			defer proxyCon.Close()
			messages := [][]byte{
				[]byte(rand.String(WebsocketMessageBufferSize - 10)),
				[]byte(rand.String(WebsocketMessageBufferSize + 10)),
				[]byte(rand.String(10)),
				[]byte(rand.String(WebsocketMessageBufferSize*3 + 10)),
			}

			expectedDataHash := sha256.New()
			writer := binaryWriter{conn: proxyCon}
			for _, msg := range messages {
				expectedDataHash.Write(msg)
				_, err := writer.Write(msg)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
			}
			err := proxyCon.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "failed to write close message")
			err = <-done
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "target server did not receive a propler close message")
			gomega.Expect(fmt.Sprintf("%x", expectedDataHash.Sum(nil))).To(gomega.Equal(fmt.Sprintf("%x", receivedDataHash.Sum(nil))))
		})
	})

	ginkgo.DescribeTable("should echo a UDP datagram as one message", func(size int) {
		echo, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		defer echo.Close()
		go func() {
			buf := make([]byte, maxDatagramSize)
			for {
				n, addr, err := echo.ReadFromUDP(buf)
				if err != nil {
					return
				}
				_, _ = echo.WriteToUDP(buf[:n], addr)
			}
		}()

		server := newUDPForwardServer(echo.LocalAddr().String())
		defer server.Close()
		con := dial(server)
		defer con.Close()

		datagram := []byte(rand.String(size))
		_, err = (&binaryWriter{conn: con}).Write(datagram)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())

		gomega.Expect(con.SetReadDeadline(time.Now().Add(5 * time.Second))).To(gomega.Succeed())
		buf := make([]byte, maxDatagramSize)
		n, err := (&binaryReader{conn: con}).Read(buf)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		gomega.Expect(n).To(gomega.Equal(size))
		gomega.Expect(bytes.Equal(buf[:n], datagram)).To(gomega.BeTrue())
	},
		ginkgo.Entry("below the websocket buffer size", 4000),
		ginkgo.Entry("above the websocket buffer size", 20000),
		ginkgo.Entry("of the maximum size", 65507),
	)
})

// newUDPForwardServer copies between a websocket and a UDP socket, like the port-forward subresource.
func newUDPForwardServer(address string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer ginkgo.GinkgoRecover()
		src, err := NewUpgrader().Upgrade(w, r, nil)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		defer src.Close()
		dst, err := net.Dial("udp", address)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		defer dst.Close()
		go func() { _, _ = CopyTo(src, dst) }()
		_, _ = CopyFrom(dst, src)
	}))
}

func newTargetServer(writer io.Writer, done chan error) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer ginkgo.GinkgoRecover()
		upgrader := NewUpgrader()
		targetCon, err := upgrader.Upgrade(w, r, nil)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		_, err = CopyFrom(writer, targetCon)
		done <- err
	}))
}

func newProxyServer(target *httptest.Server) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer ginkgo.GinkgoRecover()
		upgrader := NewUpgrader()
		src, err := upgrader.Upgrade(w, r, nil)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		targetURL := "ws" + strings.TrimPrefix(target.URL, "http")
		dst, _, err := Dial(targetURL, nil)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		defer dst.Close()
		_, _ = Copy(dst, src)
	}))
}

func dial(proxy *httptest.Server) *websocket.Conn {
	u := "ws" + strings.TrimPrefix(proxy.URL, "http")
	proxyCon, _, err := Dial(u, nil)
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	return proxyCon
}
