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
 * Copyright 2026 - The KubeVirt Authors.
 *
 */

package console_test

import (
	"errors"
	"io"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"kubevirt.io/kubevirt/pkg/virtctl/console"
	virtctltesting "kubevirt.io/kubevirt/pkg/virtctl/testing"
)

type stdioPipes struct {
	stdinWrite  *os.File
	stdoutRead  *os.File
	stderrRead  *os.File
	stdinRead   *os.File
	stdoutWrite *os.File
	stderrWrite *os.File
}

func setupStdioPipes() *stdioPipes {
	GinkgoHelper()

	origStdin, origStdout, origStderr := os.Stdin, os.Stdout, os.Stderr

	inR, inW, err := os.Pipe()
	Expect(err).NotTo(HaveOccurred())
	outR, outW, err := os.Pipe()
	Expect(err).NotTo(HaveOccurred())
	errR, errW, err := os.Pipe()
	Expect(err).NotTo(HaveOccurred())

	os.Stdin = inR
	os.Stdout = outW
	os.Stderr = errW

	DeferCleanup(func() {
		os.Stdin = origStdin
		os.Stdout = origStdout
		os.Stderr = origStderr
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
		_ = errW.Close()
		_ = errR.Close()
	})

	return &stdioPipes{
		stdinWrite:  inW,
		stdoutRead:  outR,
		stderrRead:  errR,
		stdinRead:   inR,
		stdoutWrite: outW,
		stderrWrite: errW,
	}
}

var _ = Describe("Console", func() {
	Describe("Attach", func() {
		It("forwards stdin and stdout and exits cleanly on stdin EOF without data races", func() {
			pipes := setupStdioPipes()
			stdinReader, stdinWriter := io.Pipe()
			stdoutReader, stdoutWriter := io.Pipe()
			DeferCleanup(func() {
				_ = stdinReader.Close()
				_ = stdinWriter.Close()
				_ = stdoutReader.Close()
				_ = stdoutWriter.Close()
			})

			resChan := make(chan error, 1)
			received := make(chan string, 1)
			go func() {
				buf := make([]byte, 32)
				n, readErr := stdinReader.Read(buf)
				if readErr == nil || n > 0 {
					received <- string(buf[:n])
				}
			}()

			attachErr := make(chan error, 1)
			go func() {
				attachErr <- console.Attach(stdinReader, stdoutReader, stdinWriter, stdoutWriter, "connected\n", resChan)
			}()

			_, err := pipes.stdinWrite.WriteString("hello")
			Expect(err).NotTo(HaveOccurred())
			Eventually(received).WithTimeout(2 * time.Second).Should(Receive(Equal("hello")))

			_, err = stdoutWriter.Write([]byte("world"))
			Expect(err).NotTo(HaveOccurred())
			Expect(stdoutWriter.Close()).To(Succeed())
			Expect(pipes.stdinWrite.Close()).To(Succeed())

			outBuf := make([]byte, 32)
			n, err := pipes.stdoutRead.Read(outBuf)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(outBuf[:n])).To(Equal("world"))

			var got error
			Eventually(attachErr).WithTimeout(2 * time.Second).Should(Receive(&got))
			Expect(got).NotTo(HaveOccurred())
		})

		It("propagates non-EOF write errors when the console input pipe closes", func() {
			pipes := setupStdioPipes()
			stdinReader, stdinWriter := io.Pipe()
			stdoutReader, stdoutWriter := io.Pipe()
			DeferCleanup(func() {
				_ = stdinWriter.Close()
				_ = stdoutReader.Close()
				_ = stdoutWriter.Close()
			})

			Expect(stdinReader.Close()).To(Succeed())

			resChan := make(chan error, 1)
			attachErr := make(chan error, 1)
			go func() {
				attachErr <- console.Attach(stdinReader, stdoutReader, stdinWriter, stdoutWriter, "", resChan)
			}()

			_, err := pipes.stdinWrite.WriteString("hello")
			Expect(err).NotTo(HaveOccurred())

			var got error
			Eventually(attachErr).WithTimeout(2 * time.Second).Should(Receive(&got))
			Expect(got).To(MatchError(io.ErrClosedPipe))
		})

		It("exits cleanly when the escape sequence is received", func() {
			pipes := setupStdioPipes()
			stdinReader, stdinWriter := io.Pipe()
			stdoutReader, stdoutWriter := io.Pipe()
			DeferCleanup(func() {
				_ = stdinReader.Close()
				_ = stdinWriter.Close()
				_ = stdoutReader.Close()
				_ = stdoutWriter.Close()
			})

			const escapeSequenceByte = 29
			resChan := make(chan error, 1)
			attachErr := make(chan error, 1)
			go func() {
				attachErr <- console.Attach(stdinReader, stdoutReader, stdinWriter, stdoutWriter, "", resChan)
			}()

			_, err := pipes.stdinWrite.Write([]byte{escapeSequenceByte})
			Expect(err).NotTo(HaveOccurred())

			var got error
			Eventually(attachErr).WithTimeout(2 * time.Second).Should(Receive(&got))
			Expect(got).NotTo(HaveOccurred())
		})

		It("returns errors reported on resChan", func() {
			_ = setupStdioPipes()
			stdinReader, stdinWriter := io.Pipe()
			stdoutReader, stdoutWriter := io.Pipe()
			DeferCleanup(func() {
				_ = stdinReader.Close()
				_ = stdinWriter.Close()
				_ = stdoutReader.Close()
				_ = stdoutWriter.Close()
			})

			expectedErr := errors.New("stream disconnected")
			resChan := make(chan error, 1)
			resChan <- expectedErr

			err := console.Attach(stdinReader, stdoutReader, stdinWriter, stdoutWriter, "", resChan)
			Expect(err).To(MatchError(expectedErr))
		})
	})

	Describe("NewCommand", func() {
		DescribeTable("validates positional arguments", func(args []string) {
			cmd := virtctltesting.NewRepeatableVirtctlCommandWithOutAndErr(append([]string{"console"}, args...)...)
			_, _, err := cmd()
			Expect(err).To(HaveOccurred())
		},
			Entry("missing VMI name", []string{}),
			Entry("extra positional arg", []string{"vmi-1", "extra"}),
		)
	})
})
