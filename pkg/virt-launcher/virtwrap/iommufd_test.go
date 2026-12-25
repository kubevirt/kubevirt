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

package virtwrap_test

import (
	"io"
	"net"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sys/unix"

	virtwrap "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap"
)

var _ = Describe("ReceiveIOMMUFD", func() {

	var (
		listener   *net.UnixListener
		socketPath string
	)

	BeforeEach(func() {
		tempDir := GinkgoT().TempDir()
		socketPath = filepath.Join(tempDir, "iommufd.sock")

		var err error
		listener, err = net.ListenUnix("unix", &net.UnixAddr{
			Name: socketPath,
			Net:  "unix",
		})
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		if listener != nil {
			Expect(listener.Close()).To(Succeed())
		}
	})

	It("should return an error when the socket does not exist", func() {
		fd, err := virtwrap.ReceiveIOMMUFD(
			filepath.Join(GinkgoT().TempDir(), "nonexistent.sock"),
		)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to connect"))
		Expect(fd).To(Equal(-1))
	})

	It("should return an error when reading from the socket fails", func() {
		serverDone := make(chan error, 1)

		go func() {
			conn, err := listener.AcceptUnix()
			if err != nil {
				serverDone <- err
				return
			}
			conn.Close()
			serverDone <- nil
		}()

		fd, err := virtwrap.ReceiveIOMMUFD(socketPath)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to read from IOMMUFD socket"))
		Expect(fd).To(Equal(-1))
		Expect(<-serverDone).To(Succeed())
	})

	It("should return an error when no out-of-band data is received", func() {
		serverDone := make(chan error, 1)

		go func() {
			conn, err := listener.AcceptUnix()
			if err != nil {
				serverDone <- err
				return
			}
			defer conn.Close()

			_, err = conn.Write([]byte("hello"))
			serverDone <- err
		}()

		fd, err := virtwrap.ReceiveIOMMUFD(socketPath)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no out-of-band data received"))
		Expect(fd).To(Equal(-1))
		Expect(<-serverDone).To(Succeed())
	})

	It("should return an error when OOB data contains no SCM_RIGHTS", func() {
		serverDone := make(chan error, 1)

		go func() {
			conn, err := listener.AcceptUnix()
			if err != nil {
				serverDone <- err
				return
			}
			defer conn.Close()

			credentials := unix.UnixCredentials(&unix.Ucred{
				Pid: int32(os.Getpid()),
				Uid: uint32(os.Getuid()),
				Gid: uint32(os.Getgid()),
			})

			_, _, err = conn.WriteMsgUnix([]byte("hello"), credentials, nil)
			serverDone <- err
		}()

		fd, err := virtwrap.ReceiveIOMMUFD(socketPath)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no SCM_RIGHTS found"))
		Expect(fd).To(Equal(-1))
		Expect(<-serverDone).To(Succeed())
	})

	It("should successfully receive a file descriptor and send an ACK", func() {
		file, err := os.CreateTemp(GinkgoT().TempDir(), "iommufd-test")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(file.Close)

		_, err = file.WriteString("test-iommufd")
		Expect(err).NotTo(HaveOccurred())

		_, err = file.Seek(0, io.SeekStart)
		Expect(err).NotTo(HaveOccurred())

		serverDone := make(chan error, 1)

		go func() {
			conn, err := listener.AcceptUnix()
			if err != nil {
				serverDone <- err
				return
			}
			defer conn.Close()

			_, _, err = conn.WriteMsgUnix(
				[]byte("fd"),
				unix.UnixRights(int(file.Fd())),
				nil,
			)
			if err != nil {
				serverDone <- err
				return
			}

			ack := make([]byte, 1)
			n, err := conn.Read(ack)
			if err == nil && (n != 1 || ack[0] != 0) {
				err = io.ErrUnexpectedEOF
			}

			serverDone <- err
		}()

		fd, err := virtwrap.ReceiveIOMMUFD(socketPath)

		Expect(err).NotTo(HaveOccurred())
		Expect(fd).To(BeNumerically(">=", 0))

		receivedFile := os.NewFile(uintptr(fd), "received-iommufd")
		Expect(receivedFile).NotTo(BeNil())
		DeferCleanup(receivedFile.Close)

		contents, err := io.ReadAll(receivedFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(contents)).To(Equal("test-iommufd"))

		Expect(<-serverDone).To(Succeed())
	})

	It("should return the first file descriptor when multiple descriptors are received", func() {
		firstFile, err := os.CreateTemp(GinkgoT().TempDir(), "first-fd")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(firstFile.Close)

		_, err = firstFile.WriteString("first-descriptor")
		Expect(err).NotTo(HaveOccurred())
		_, err = firstFile.Seek(0, io.SeekStart)
		Expect(err).NotTo(HaveOccurred())

		secondFile, err := os.CreateTemp(GinkgoT().TempDir(), "second-fd")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(secondFile.Close)

		_, err = secondFile.WriteString("second-descriptor")
		Expect(err).NotTo(HaveOccurred())
		_, err = secondFile.Seek(0, io.SeekStart)
		Expect(err).NotTo(HaveOccurred())

		serverDone := make(chan error, 1)

		go func() {
			conn, err := listener.AcceptUnix()
			if err != nil {
				serverDone <- err
				return
			}
			defer conn.Close()

			_, _, err = conn.WriteMsgUnix(
				[]byte("fd"),
				unix.UnixRights(
					int(firstFile.Fd()),
					int(secondFile.Fd()),
				),
				nil,
			)
			if err != nil {
				serverDone <- err
				return
			}

			ack := make([]byte, 1)
			_, err = conn.Read(ack)
			serverDone <- err
		}()

		fd, err := virtwrap.ReceiveIOMMUFD(socketPath)

		Expect(err).NotTo(HaveOccurred())
		Expect(fd).To(BeNumerically(">=", 0))

		receivedFile := os.NewFile(uintptr(fd), "received-iommufd")
		Expect(receivedFile).NotTo(BeNil())
		DeferCleanup(receivedFile.Close)

		contents, err := io.ReadAll(receivedFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(contents)).To(Equal("first-descriptor"))

		Expect(<-serverDone).To(Succeed())
	})
})
