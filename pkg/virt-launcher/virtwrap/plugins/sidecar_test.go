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

package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	pluginv1alpha1 "kubevirt.io/api/plugin/v1alpha1"
)

var _ = Describe("Sidecar hooks", func() {

	Context("validateSocketPath", func() {
		It("should reject paths that don't exist on the filesystem", func() {
			socketBaseDir := GinkgoT().TempDir()
			socketPath := filepath.Join(socketBaseDir, "my-plugin", "hook.sock")
			err := validateSocketPath(socketPath, "my-plugin", socketBaseDir)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("stat socket path"))
		})

		It("should reject symlinks", func() {
			socketBaseDir := GinkgoT().TempDir()
			pluginDir := filepath.Join(socketBaseDir, "my-plugin")
			Expect(os.MkdirAll(pluginDir, 0755)).To(Succeed())

			target := filepath.Join(pluginDir, "real.sock")
			Expect(os.WriteFile(target, nil, 0600)).To(Succeed())
			link := filepath.Join(pluginDir, "link.sock")
			Expect(os.Symlink(target, link)).To(Succeed())

			err := validateSocketPath(link, "my-plugin", socketBaseDir)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("symlink"))
		})

		DescribeTable("should reject paths outside the plugin directory",
			func(buildPath func(socketBaseDir string) string) {
				socketBaseDir := GinkgoT().TempDir()
				err := validateSocketPath(buildPath(socketBaseDir), "my-plugin", socketBaseDir)
				Expect(err).To(MatchError(ContainSubstring("outside")))
			},
			Entry("in another plugin's directory", func(base string) string {
				return filepath.Join(base, "other-plugin", "hook.sock")
			}),
			Entry("traversing out via parent segments", func(base string) string {
				return filepath.Join(base, "my-plugin", "..", "other-plugin", "hook.sock")
			}),
			Entry("in an unrelated directory", func(string) string {
				return filepath.Join(string(filepath.Separator), "tmp", "hook.sock")
			}),
		)
	})

	Context("dialSidecar", func() {
		It("fails fast without polling when the socket path is outside the plugin directory", func() {
			socketBaseDir := GinkgoT().TempDir()
			probes := 0
			hook := resolvedHook{
				pluginName: "my-plugin",
				hook: pluginv1alpha1.LauncherHook{
					Sidecar: &pluginv1alpha1.SidecarLauncherHook{
						SocketPath: filepath.Join(socketBaseDir, "other-plugin", "hook.sock"),
					},
				},
			}
			opts := sidecarCallOptions{
				socketBaseDir: socketBaseDir,
				readiness:     readinessBudget{deadline: time.Now().Add(time.Minute), total: time.Minute},
				socketReady: func(string) (bool, error) {
					probes++
					return false, nil
				},
			}

			conn, err := dialSidecar(context.Background(), hook, opts)
			Expect(conn).To(BeNil())
			Expect(err).To(MatchError(ContainSubstring("invalid socket path")))
			Expect(probes).To(Equal(0), "dialSidecar must validate socket path containment before polling readiness")
		})
	})

	Context("waitForSidecarSocket", func() {
		It("should return immediately when socket already exists", func() {
			socketBaseDir := GinkgoT().TempDir()
			socketDir := filepath.Join(socketBaseDir, "test-plugin")
			Expect(os.MkdirAll(socketDir, 0755)).To(Succeed())

			socketPath := filepath.Join(socketDir, "hook.sock")
			Expect(os.WriteFile(socketPath, nil, 0600)).To(Succeed())

			readinessTimeout := 2 * time.Second
			budget := readinessBudget{deadline: time.Now().Add(-1 * time.Second), total: readinessTimeout}
			Expect(waitForSidecarSocket(context.Background(), socketPath, budget, osStatSocketReady)).To(Succeed())
		})

		It("should return error when deadline passes and socket does not exist", func() {
			socketPath := filepath.Join(GinkgoT().TempDir(), "test-plugin", "nonexistent.sock")
			readinessTimeout := 200 * time.Millisecond
			budget := readinessBudget{deadline: time.Now().Add(-1 * time.Second), total: readinessTimeout}
			err := waitForSidecarSocket(context.Background(), socketPath, budget, osStatSocketReady)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not ready"))
			Expect(err.Error()).To(ContainSubstring(readinessTimeout.String()))
		})

		It("should report errors while checking the socket path", func() {
			socketBaseDir := GinkgoT().TempDir()
			socketDir := filepath.Join(socketBaseDir, "test-plugin")
			Expect(os.MkdirAll(socketDir, 0755)).To(Succeed())

			notDirectory := filepath.Join(socketDir, "not-a-directory")
			Expect(os.WriteFile(notDirectory, nil, 0600)).To(Succeed())

			readinessTimeout := 200 * time.Millisecond
			budget := readinessBudget{deadline: time.Now().Add(readinessTimeout), total: readinessTimeout}
			err := waitForSidecarSocket(context.Background(), filepath.Join(notDirectory, "hook.sock"), budget, osStatSocketReady)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("checking socket"))
		})

		It("should wait for socket to appear before deadline", func() {
			probes := 0
			socketReady := func(string) (bool, error) {
				probes++
				return probes > 1, nil
			}
			readinessTimeout := 2 * time.Second
			budget := readinessBudget{deadline: time.Now().Add(readinessTimeout), total: readinessTimeout}
			Expect(waitForSidecarSocket(context.Background(), "fake.sock", budget, socketReady)).To(Succeed())
			Expect(probes).To(Equal(2))
		})

		It("returns the parent context error when it is already canceled", func() {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			budget := readinessBudget{deadline: time.Now().Add(time.Minute), total: time.Minute}
			err := waitForSidecarSocket(ctx, "fake.sock", budget, func(string) (bool, error) { return false, nil })
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, context.Canceled)).To(BeTrue())
		})

		It("stops polling when the parent context is canceled mid-poll", func() {
			ctx, cancel := context.WithCancel(context.Background())
			DeferCleanup(cancel)

			probes := 0
			socketReady := func(string) (bool, error) {
				probes++
				if probes > 1 {
					cancel()
				}
				return false, nil
			}
			budget := readinessBudget{deadline: time.Now().Add(time.Minute), total: time.Minute}
			err := waitForSidecarSocket(ctx, "fake.sock", budget, socketReady)
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, context.Canceled)).To(BeTrue())
			Expect(probes).To(Equal(2), "the poll must exit via the context instead of polling to the deadline")
		})
	})

})
