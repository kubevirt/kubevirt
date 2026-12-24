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

package migrationproxy

import (
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/certificates"
	ephemeraldiskutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	"kubevirt.io/kubevirt/pkg/safepath"
	"kubevirt.io/kubevirt/pkg/testutils"
)

var _ = Describe("MigrationProxy", func() {
	var tlsConfig *tls.Config
	var tmpDir string

	BeforeEach(func() {
		var err error
		tmpDir, err = os.MkdirTemp("", "migrationproxytest")
		Expect(err).ToNot(HaveOccurred())
		os.MkdirAll(tmpDir, 0755)
		store, err := certificates.GenerateSelfSignedCert(tmpDir, "test", "test")

		ephemeraldiskutils.MockDefaultOwnershipManager()
		tlsConfig = &tls.Config{
			InsecureSkipVerify: true,
			MinVersion:         tls.VersionTLS12,
			GetCertificate: func(info *tls.ClientHelloInfo) (certificate *tls.Certificate, e error) {
				return store.Current()
			},
		}
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		os.RemoveAll(tmpDir)
	})

	Describe("migration proxy", func() {
		Context("verify proxy connections work", func() {
			It("by verifying source proxy works", func() {
				const sourceRelativePath = "/source-sock"

				listener, err := tls.Listen("tcp", "127.0.0.1:12345", tlsConfig)
				Expect(err).ShouldNot(HaveOccurred())

				defer listener.Close()

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				sourceProxy := NewSourceProxy(mountRoot, sourceRelativePath, "127.0.0.1:12345", tlsConfig, "123")
				defer sourceProxy.Stop()

				err = sourceProxy.Start()
				Expect(err).ShouldNot(HaveOccurred())

				numBytes := make(chan int)
				go func() {
					var bytes [1024]byte
					fd, err := listener.Accept()
					Expect(err).ShouldNot(HaveOccurred())
					n, err := fd.Read(bytes[0:])
					if err != nil {
						Expect(err).ShouldNot(HaveOccurred())
					} else {
						numBytes <- n
					}
				}()

				sourceSock := filepath.Join(tmpDir, "source-sock")
				conn, err := net.Dial("unix", sourceSock)
				Expect(err).ShouldNot(HaveOccurred())

				message := "some message"
				messageBytes := []byte(message)
				sentLen, err := conn.Write(messageBytes)
				Expect(err).ShouldNot(HaveOccurred())

				Expect(sentLen).To(Equal(len(messageBytes)))

				num := <-numBytes
				Expect(num).To(Equal(sentLen))
			})

			It("by creating both ends and sending a message", func() {
				const (
					virtqemudRelativePath = "/virtqemud-sock"
					sourceRelativePath    = "/source-sock"
				)

				sourceSock := filepath.Join(tmpDir, "source-sock")
				virtqemudSock := filepath.Join(tmpDir, "virtqemud-sock")
				virtqemudListener, err := net.Listen("unix", virtqemudSock)
				Expect(err).ShouldNot(HaveOccurred())

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				defer virtqemudListener.Close()

				targetProxy := NewTargetProxy(
					"0.0.0.0",
					12345,
					tlsConfig,
					mountRoot,
					virtqemudRelativePath,
					"123")
				sourceProxy := NewSourceProxy(mountRoot, sourceRelativePath, "127.0.0.1:12345", tlsConfig, "123")
				defer targetProxy.Stop()
				defer sourceProxy.Stop()

				err = targetProxy.Start()
				Expect(err).ShouldNot(HaveOccurred())
				err = sourceProxy.Start()
				Expect(err).ShouldNot(HaveOccurred())

				numBytes := make(chan int)
				go func() {
					fd, err := virtqemudListener.Accept()
					Expect(err).ShouldNot(HaveOccurred())

					var bytes [1024]byte
					n, err := fd.Read(bytes[0:])
					Expect(err).ShouldNot(HaveOccurred())
					numBytes <- n
				}()

				conn, err := net.Dial("unix", sourceSock)
				Expect(err).ShouldNot(HaveOccurred())

				message := "some message"
				messageBytes := []byte(message)
				sentLen, err := conn.Write(messageBytes)
				Expect(err).ShouldNot(HaveOccurred())

				Expect(sentLen).To(Equal(len(messageBytes)))

				num := <-numBytes
				Expect(num).To(Equal(sentLen))
			})

			DescribeTable("by creating both ends with a manager and sending a message", func(migrationConfig *v1.MigrationConfiguration) {
				const (
					virtqemudRelativePath = "/virtqemud-sock"
					directRelativePath    = "/mykey-49152"
				)

				directMigrationPort := "49152"
				virtqemudSock := filepath.Join(tmpDir, "virtqemud-sock")
				virtqemudListener, err := net.Listen("unix", virtqemudSock)
				Expect(err).ShouldNot(HaveOccurred())
				directSock := filepath.Join(tmpDir, "mykey-"+directMigrationPort)
				directListener, err := net.Listen("unix", directSock)
				Expect(err).ShouldNot(HaveOccurred())

				Expect(os.MkdirAll(filepath.Join(tmpDir, "run/kubevirt"), 0755)).To(Succeed())

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
					MigrationConfiguration: migrationConfig,
				})
				manager := NewMigrationProxyManager(tlsConfig, tlsConfig, config)
				err = manager.StartTargetListener(
					"mykey",
					mountRoot,
					[]string{virtqemudRelativePath, directRelativePath})
				Expect(err).ShouldNot(HaveOccurred())
				destSrcPortMap := manager.GetTargetListenerPorts("mykey")
				manager.StartSourceListener("mykey", "127.0.0.1", destSrcPortMap, mountRoot)

				defer manager.StopTargetListener("myKey")
				defer manager.StopSourceListener("myKey")

				libvirtChan := make(chan int)
				directChan := make(chan int)

				msgReader := func(listener net.Listener, numBytes chan int) {
					fd, err := listener.Accept()
					Expect(err).ShouldNot(HaveOccurred())

					var bytes [1024]byte
					n, err := fd.Read(bytes[0:])
					Expect(err).ShouldNot(HaveOccurred())
					numBytes <- n
				}

				msgWriter := func(sockFile string, numBytes chan int, message string) {
					conn, err := net.Dial("unix", sockFile)
					Expect(err).ShouldNot(HaveOccurred())

					messageBytes := []byte(message)
					sentLen, err := conn.Write(messageBytes)
					Expect(err).ShouldNot(HaveOccurred())

					Expect(sentLen).To(Equal(len(messageBytes)))

					num := <-numBytes
					Expect(num).To(Equal(sentLen))
				}

				go msgReader(virtqemudListener, libvirtChan)
				go msgReader(directListener, directChan)

				for _, unixSocketPath := range manager.getSourceListenerFiles("mykey") {
					sockFile := filepath.Join(tmpDir, unixSocketPath)
					if strings.Contains(sockFile, directMigrationPort) {
						msgWriter(sockFile, directChan, "some direct message")
					} else {
						msgWriter(sockFile, libvirtChan, "some libvirt message")
					}
				}
			},
				Entry("with TLS enabled", &v1.MigrationConfiguration{DisableTLS: new(false)}),
				Entry("with TLS disabled", &v1.MigrationConfiguration{DisableTLS: new(true)}),
			)

			DescribeTable("by ensuring no new listeners can be created after shutdown", func(migrationConfig *v1.MigrationConfiguration) {
				const (
					virtqemudRelativePath = "/virtqemud-sock"
					directRelativePath    = "/key1-49152"
				)

				key1 := "key1"
				key2 := "key2"

				directMigrationPort := "49152"
				virtqemudSock := filepath.Join(tmpDir, "virtqemud-sock")
				virtqemudListener, err := net.Listen("unix", virtqemudSock)
				Expect(err).ShouldNot(HaveOccurred())
				defer virtqemudListener.Close()

				directSock := filepath.Join(tmpDir, key1+"-"+directMigrationPort)
				directListener, err := net.Listen("unix", directSock)
				Expect(err).ShouldNot(HaveOccurred())
				defer directListener.Close()

				Expect(os.MkdirAll(filepath.Join(tmpDir, "run/kubevirt"), 0755)).To(Succeed())

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
					MigrationConfiguration: migrationConfig,
				})
				manager := NewMigrationProxyManager(tlsConfig, tlsConfig, config)
				err = manager.StartTargetListener(
					key1,
					mountRoot,
					[]string{virtqemudRelativePath, directRelativePath})
				Expect(err).ShouldNot(HaveOccurred())
				destSrcPortMap := manager.GetTargetListenerPorts(key1)
				err = manager.StartSourceListener(key1, "127.0.0.1", destSrcPortMap, mountRoot)
				Expect(err).ShouldNot(HaveOccurred())

				defer manager.StopTargetListener(key1)
				defer manager.StopSourceListener(key1)

				// now mark manager for shutdown
				manager.InitiateGracefulShutdown()
				count := manager.OpenListenerCount()
				Expect(count).To(Equal(2))

				err = manager.StartTargetListener(
					key2,
					mountRoot,
					[]string{virtqemudRelativePath, directRelativePath})
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).To(Equal("unable to process new migration connections during virt-handler shutdown"))

				err = manager.StartSourceListener(key2, "127.0.0.1", destSrcPortMap, mountRoot)
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).To(Equal("unable to process new migration connections during virt-handler shutdown"))

			},
				Entry("with TLS enabled", &v1.MigrationConfiguration{DisableTLS: new(false)}),
				Entry("with TLS disabled", &v1.MigrationConfiguration{DisableTLS: new(true)}),
			)
		})

		Context("handleConnection unix target", func() {
			runHandleConnection := func(proxy *migrationProxy) (net.Conn, <-chan struct{}) {
				clientConn, serverConn := net.Pipe()
				done := make(chan struct{})
				go func() {
					proxy.handleConnection(serverConn)
					close(done)
				}()
				return clientConn, done
			}

			expectNoBackendConnection := func(listener net.Listener) {
				unixListener := listener.(*net.UnixListener)
				Expect(unixListener.SetDeadline(time.Now().Add(100 * time.Millisecond))).To(Succeed())
				_, err := listener.Accept()
				Expect(err).To(HaveOccurred())
			}

			It("dials the outbound unix socket through safepath resolution", func() {
				const virtqemudRelativePath = "/virtqemud-sock"

				virtqemudSock := filepath.Join(tmpDir, "virtqemud-sock")
				virtqemudListener, err := net.Listen("unix", virtqemudSock)
				Expect(err).ShouldNot(HaveOccurred())
				defer virtqemudListener.Close()

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				proxy := newTestUnixProxy(mountRoot, virtqemudRelativePath)
				clientConn, done := runHandleConnection(proxy)

				acceptedCh := make(chan net.Conn, 1)
				go func() {
					conn, acceptErr := virtqemudListener.Accept()
					Expect(acceptErr).ShouldNot(HaveOccurred())
					acceptedCh <- conn
				}()

				message := "safepath message"
				_, err = clientConn.Write([]byte(message))
				Expect(err).ShouldNot(HaveOccurred())

				accepted := <-acceptedCh
				buf := make([]byte, len(message))
				n, err := accepted.Read(buf)
				Expect(err).ShouldNot(HaveOccurred())
				Expect(n).To(Equal(len(message)))
				Expect(string(buf)).To(Equal(message))

				Expect(accepted.Close()).To(Succeed())
				Expect(clientConn.Close()).To(Succeed())
				Eventually(done, 5*time.Second).Should(BeClosed())
			})

			It("dials a nested unix socket path through safepath resolution", func() {
				const virtqemudRelativePath = "/run/virtqemud/socket"

				nestedDir := filepath.Join(tmpDir, "run", "virtqemud")
				Expect(os.MkdirAll(nestedDir, 0755)).To(Succeed())
				virtqemudSock := filepath.Join(nestedDir, "socket")
				virtqemudListener, err := net.Listen("unix", virtqemudSock)
				Expect(err).ShouldNot(HaveOccurred())
				defer virtqemudListener.Close()

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				proxy := newTestUnixProxy(mountRoot, virtqemudRelativePath)
				clientConn, done := runHandleConnection(proxy)

				acceptedCh := make(chan net.Conn, 1)
				go func() {
					conn, acceptErr := virtqemudListener.Accept()
					Expect(acceptErr).ShouldNot(HaveOccurred())
					acceptedCh <- conn
				}()

				message := "nested safepath message"
				_, err = clientConn.Write([]byte(message))
				Expect(err).ShouldNot(HaveOccurred())

				accepted := <-acceptedCh
				buf := make([]byte, len(message))
				n, err := accepted.Read(buf)
				Expect(err).ShouldNot(HaveOccurred())
				Expect(n).To(Equal(len(message)))
				Expect(string(buf)).To(Equal(message))

				Expect(accepted.Close()).To(Succeed())
				Expect(clientConn.Close()).To(Succeed())
				Eventually(done, 5*time.Second).Should(BeClosed())
			})

			It("returns early when mount root is unavailable", func() {
				const virtqemudRelativePath = "/virtqemud-sock"

				virtqemudSock := filepath.Join(tmpDir, "virtqemud-sock")
				virtqemudListener, err := net.Listen("unix", virtqemudSock)
				Expect(err).ShouldNot(HaveOccurred())
				defer virtqemudListener.Close()

				proxy := newTestUnixProxy(nil, virtqemudRelativePath)

				clientConn, done := runHandleConnection(proxy)
				Eventually(done, 5*time.Second).Should(BeClosed())
				Expect(clientConn.Close()).To(Succeed())
				expectNoBackendConnection(virtqemudListener)
			})

			It("returns early when the relative path does not exist", func() {
				const missingRelativePath = "/missing.sock"

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				proxy := newTestUnixProxy(mountRoot, missingRelativePath)
				clientConn, done := runHandleConnection(proxy)
				Eventually(done, 5*time.Second).Should(BeClosed())
				Expect(clientConn.Close()).To(Succeed())
			})

			It("returns early when the relative path is a symlink", func() {
				const escapeRelativePath = "/escape.sock"

				externalDir, err := os.MkdirTemp("", "migrationproxy-external")
				Expect(err).ShouldNot(HaveOccurred())
				defer os.RemoveAll(externalDir)

				externalSock := filepath.Join(externalDir, "socket")
				externalListener, err := net.Listen("unix", externalSock)
				Expect(err).ShouldNot(HaveOccurred())
				defer externalListener.Close()

				linkPath := filepath.Join(tmpDir, "escape.sock")
				Expect(os.Symlink(externalSock, linkPath)).To(Succeed())

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				proxy := newTestUnixProxy(mountRoot, escapeRelativePath)
				clientConn, done := runHandleConnection(proxy)
				Eventually(done, 5*time.Second).Should(BeClosed())
				Expect(clientConn.Close()).To(Succeed())
				expectNoBackendConnection(externalListener)
			})
		})

		Context("handleConnection unsupported protocol", func() {
			It("returns early for an unsupported target protocol", func() {
				proxy := &migrationProxy{
					targetProtocol: "udp",
					stopChan:       make(chan struct{}),
					logger:         log.Log,
				}

				clientConn, serverConn := net.Pipe()
				done := make(chan struct{})
				go func() {
					proxy.handleConnection(serverConn)
					close(done)
				}()

				Eventually(done, 5*time.Second).Should(BeClosed())
				Expect(clientConn.Close()).To(Succeed())
			})
		})

		Context("createUnixListener source safepath", func() {
			It("creates a unix listener through safepath resolution", func() {
				const sourceRelativePath = "/migrationproxy/source.sock"

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				proxy := NewSourceProxy(mountRoot, sourceRelativePath, "127.0.0.1:12345", nil, "123")
				defer proxy.Stop()

				err = proxy.Start()
				Expect(err).ShouldNot(HaveOccurred())

				socketPath := filepath.Join(tmpDir, sourceRelativePath)
				conn, err := net.Dial("unix", socketPath)
				Expect(err).ShouldNot(HaveOccurred())
				Expect(conn.Close()).To(Succeed())
			})

			It("creates a unix listener when the parent directory already exists", func() {
				const sourceRelativePath = "/run/kubevirt/migrationproxy/source.sock"

				Expect(os.MkdirAll(filepath.Join(tmpDir, "run/kubevirt"), 0755)).To(Succeed())

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				proxy := NewSourceProxy(mountRoot, sourceRelativePath, "127.0.0.1:12345", nil, "123")
				defer proxy.Stop()

				err = proxy.Start()
				Expect(err).ShouldNot(HaveOccurred())

				socketPath := filepath.Join(tmpDir, sourceRelativePath)
				conn, err := net.Dial("unix", socketPath)
				Expect(err).ShouldNot(HaveOccurred())
				Expect(conn.Close()).To(Succeed())

				dirPath := filepath.Join(tmpDir, "run/kubevirt/migrationproxy")
				stat, err := os.Stat(dirPath)
				Expect(err).ShouldNot(HaveOccurred())
				Expect(stat.IsDir()).To(BeTrue())
			})

			It("fails when mount root is unavailable", func() {
				const sourceRelativePath = "/source.sock"

				proxy := NewSourceProxy(nil, sourceRelativePath, "127.0.0.1:12345", nil, "123")
				defer proxy.Stop()

				err := proxy.Start()
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("mount root is unavailable"))
			})

			It("fails when migrationproxy directory cannot be created", func() {
				const sourceRelativePath = "/isolated-parent/migrationproxy/source.sock"

				parentDir := filepath.Join(tmpDir, "isolated-parent")
				Expect(os.MkdirAll(parentDir, 0755)).To(Succeed())

				externalDir, err := os.MkdirTemp("", "migrationproxy-external")
				Expect(err).ShouldNot(HaveOccurred())
				defer os.RemoveAll(externalDir)

				Expect(os.Symlink(externalDir, filepath.Join(parentDir, "migrationproxy"))).To(Succeed())

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				proxy := NewSourceProxy(mountRoot, sourceRelativePath, "127.0.0.1:12345", nil, "123")
				defer proxy.Stop()

				err = proxy.Start()
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("the pathname is symlink"))
			})

			It("fails when directory component is a symlink to external path", func() {
				const sourceRelativePath = "/symlinked-dir/source.sock"

				externalDir, err := os.MkdirTemp("", "migrationproxy-external")
				Expect(err).ShouldNot(HaveOccurred())
				defer os.RemoveAll(externalDir)

				linkPath := filepath.Join(tmpDir, "symlinked-dir")
				Expect(os.Symlink(externalDir, linkPath)).To(Succeed())

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				proxy := NewSourceProxy(mountRoot, sourceRelativePath, "127.0.0.1:12345", nil, "123")
				defer proxy.Stop()

				err = proxy.Start()
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("the pathname is symlink"))
			})

			It("fails when directory component is a symlink within mount root", func() {
				const sourceRelativePath = "/safe-dir/symlink-subdir/source.sock"

				realDir := filepath.Join(tmpDir, "safe-dir")
				targetDir := filepath.Join(tmpDir, "target-dir")
				Expect(os.MkdirAll(realDir, 0755)).To(Succeed())
				Expect(os.MkdirAll(targetDir, 0755)).To(Succeed())

				symlinkPath := filepath.Join(realDir, "symlink-subdir")
				Expect(os.Symlink(targetDir, symlinkPath)).To(Succeed())

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				proxy := NewSourceProxy(mountRoot, sourceRelativePath, "127.0.0.1:12345", nil, "123")
				defer proxy.Stop()

				err = proxy.Start()
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("the pathname is symlink"))
			})

			It("can accept connections after creating listener", func() {
				const sourceRelativePath = "/migrationproxy/source-accept.sock"

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				tcpListener, err := net.Listen("tcp", "127.0.0.1:0")
				Expect(err).ShouldNot(HaveOccurred())
				defer tcpListener.Close()

				tcpPort := tcpListener.Addr().(*net.TCPAddr).Port
				targetAddr := fmt.Sprintf("127.0.0.1:%d", tcpPort)

				proxy := NewSourceProxy(mountRoot, sourceRelativePath, targetAddr, nil, "123")
				defer proxy.Stop()

				err = proxy.Start()
				Expect(err).ShouldNot(HaveOccurred())

				socketPath := filepath.Join(tmpDir, sourceRelativePath)
				unixConn, err := net.Dial("unix", socketPath)
				Expect(err).ShouldNot(HaveOccurred())
				defer unixConn.Close()

				tcpConn, err := tcpListener.Accept()
				Expect(err).ShouldNot(HaveOccurred())
				defer tcpConn.Close()

				message := "test message through proxy"
				messageBytes := []byte(message)
				sentLen, err := unixConn.Write(messageBytes)
				Expect(err).ShouldNot(HaveOccurred())
				Expect(sentLen).To(Equal(len(messageBytes)))

				buf := make([]byte, 1024)
				n, err := tcpConn.Read(buf)
				Expect(err).ShouldNot(HaveOccurred())
				Expect(string(buf[:n])).To(Equal(message))
			})

			It("removes existing socket file before creating new listener", func() {
				const sourceRelativePath = "/migrationproxy/reuse.sock"

				mountRoot, err := safepath.JoinAndResolveWithRelativeRoot(tmpDir)
				Expect(err).ShouldNot(HaveOccurred())

				proxy1 := NewSourceProxy(mountRoot, sourceRelativePath, "127.0.0.1:12345", nil, "123")
				err = proxy1.Start()
				Expect(err).ShouldNot(HaveOccurred())

				socketPath := filepath.Join(tmpDir, sourceRelativePath)

				_, err = os.Stat(socketPath)
				Expect(err).ShouldNot(HaveOccurred())

				proxy1.Stop()

				proxy2 := NewSourceProxy(mountRoot, sourceRelativePath, "127.0.0.1:12346", nil, "456")
				defer proxy2.Stop()

				err = proxy2.Start()
				Expect(err).ShouldNot(HaveOccurred())

				conn, err := net.Dial("unix", socketPath)
				Expect(err).ShouldNot(HaveOccurred())
				Expect(conn.Close()).To(Succeed())
			})
		})
	})
})

func newTestUnixProxy(mountRoot *safepath.Path, targetAddress string) *migrationProxy {
	return &migrationProxy{
		targetProtocol: "unix",
		mountRoot:      mountRoot,
		targetAddress:  targetAddress,
		stopChan:       make(chan struct{}),
		logger:         log.Log,
	}
}

var _ = Describe("MigrationProxy manager", func() {
	It("should not stop a proxy twice after its replacement failed", func() {
		ephemeraldiskutils.MockDefaultOwnershipManager()
		config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
		manager := NewMigrationProxyManager(nil, nil, config)

		dir := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(dir, "run", "kubevirt"), 0o755)).To(Succeed())
		root, err := safepath.JoinAndResolveWithRelativeRoot("/", dir)
		Expect(err).ToNot(HaveOccurred())
		Expect(manager.StartSourceListener("key", "127.0.0.1", map[string]int{"1000": 0}, root)).To(Succeed())

		// the target changes and the new listener cannot be created
		Expect(manager.StartSourceListener("key", "127.0.0.2", map[string]int{"1000": 0}, nil)).ToNot(Succeed())

		Expect(func() { manager.StopSourceListener("key") }).ToNot(Panic())
	})
})
