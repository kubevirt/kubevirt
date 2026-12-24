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
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "kubevirt.io/api/core/v1"
	pluginv1alpha1 "kubevirt.io/api/plugin/v1alpha1"

	pluginsv1alpha1 "kubevirt.io/kubevirt/pkg/hooks/plugins/v1alpha1"
)

var _ = Describe("PreBoot hooks", func() {
	var vmi *v1.VirtualMachineInstance

	BeforeEach(func() {
		vmi = &v1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-vmi",
				Namespace: "default",
				Labels:    map[string]string{"app": "test"},
			},
		}
	})

	preBootSidecarPlugin := func(name, socketPath string, failureStrategy pluginv1alpha1.FailureStrategy) pluginv1alpha1.Plugin {
		return pluginv1alpha1.Plugin{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: pluginv1alpha1.PluginSpec{
				LauncherHooks: []pluginv1alpha1.LauncherHook{
					{
						Sidecar: &pluginv1alpha1.SidecarLauncherHook{
							SocketPath:     socketPath,
							PermittedHooks: []pluginv1alpha1.LauncherHookPoint{pluginv1alpha1.LauncherHookPreBoot},
						},
						FailureStrategy: failureStrategy,
					},
				},
			},
		}
	}

	startPreBootSidecar := func(socketBaseDir, pluginName string, handler func(context.Context, *pluginsv1alpha1.PreBootRequest) (*pluginsv1alpha1.PreBootResponse, error)) string {
		pluginDir := filepath.Join(socketBaseDir, pluginName)
		Expect(os.MkdirAll(pluginDir, 0755)).To(Succeed())
		socketPath := filepath.Join(pluginDir, "hook.sock")

		listener, err := net.Listen("unix", socketPath)
		Expect(err).NotTo(HaveOccurred())

		server := grpc.NewServer()
		pluginsv1alpha1.RegisterLauncherHookServiceServer(server, &fakeHookSidecar{preBoot: handler})
		go func() { _ = server.Serve(listener) }()
		DeferCleanup(server.Stop)

		return socketPath
	}

	testOpts := func(socketBaseDir string) sidecarCallOptions {
		return sidecarCallOptions{
			socketBaseDir: socketBaseDir,
			readiness:     readinessBudget{deadline: time.Now().Add(time.Second), total: time.Second},
			socketReady:   osStatSocketReady,
		}
	}

	Context("hook selection and short-circuiting", func() {
		DescribeTable("returns nil without resolving artifact paths when no PreBoot hook is selected",
			func(plugins []pluginv1alpha1.Plugin) {
				called := false
				artifactFn := func(*v1.VirtualMachineInstance) map[string]string {
					called = true
					return nil
				}

				Expect(ApplyPreBootHooks(plugins, vmi, artifactFn)).To(Succeed())
				Expect(called).To(BeFalse())
			},
			Entry("when plugins slice is nil", nil),
			Entry("when plugins slice is empty", []pluginv1alpha1.Plugin{}),
			Entry("when no plugins match the PreBoot hook point", []pluginv1alpha1.Plugin{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "other-hookpoint"},
					Spec: pluginv1alpha1.PluginSpec{
						LauncherHooks: []pluginv1alpha1.LauncherHook{
							{
								Sidecar: &pluginv1alpha1.SidecarLauncherHook{
									SocketPath:     "/var/run/kubevirt-plugin/unused/hook.sock",
									PermittedHooks: []pluginv1alpha1.LauncherHookPoint{pluginv1alpha1.LauncherHookGuestDefinition},
								},
							},
						},
					},
				},
			}),
			Entry("when a PreBoot hook condition evaluates to false", []pluginv1alpha1.Plugin{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "conditional-preboot"},
					Spec: pluginv1alpha1.PluginSpec{
						LauncherHooks: []pluginv1alpha1.LauncherHook{
							{
								Condition: `vmi.Labels["app"] == "other"`,
								Sidecar: &pluginv1alpha1.SidecarLauncherHook{
									SocketPath:     "/var/run/kubevirt-plugin/unused/hook.sock",
									PermittedHooks: []pluginv1alpha1.LauncherHookPoint{pluginv1alpha1.LauncherHookPreBoot},
								},
							},
						},
					},
				},
			}),
		)

		It("returns an error when a hook condition fails to compile", func() {
			plugin := pluginv1alpha1.Plugin{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-condition"},
				Spec: pluginv1alpha1.PluginSpec{
					LauncherHooks: []pluginv1alpha1.LauncherHook{
						{
							Condition: `vmi.NonExistentField == "x"`,
							Sidecar: &pluginv1alpha1.SidecarLauncherHook{
								SocketPath:     "/var/run/kubevirt-plugin/unused/hook.sock",
								PermittedHooks: []pluginv1alpha1.LauncherHookPoint{pluginv1alpha1.LauncherHookPreBoot},
							},
						},
					},
				},
			}

			err := ApplyPreBootHooks([]pluginv1alpha1.Plugin{plugin}, vmi, func(*v1.VirtualMachineInstance) map[string]string {
				return nil
			})
			Expect(err).To(MatchError(ContainSubstring("CEL compilation failed")))
		})
	})

	Context("hook execution", func() {
		It("sends VMI JSON and artifact paths to the sidecar", func() {
			socketBaseDir := GinkgoT().TempDir()
			var receivedVMI v1.VirtualMachineInstance
			var receivedPaths map[string]string

			socketPath := startPreBootSidecar(socketBaseDir, "my-plugin", func(_ context.Context, req *pluginsv1alpha1.PreBootRequest) (*pluginsv1alpha1.PreBootResponse, error) {
				Expect(json.Unmarshal(req.GetVmi(), &receivedVMI)).To(Succeed())
				receivedPaths = req.GetPreBootContext().GetArtifactPaths()
				return &pluginsv1alpha1.PreBootResponse{}, nil
			})

			plugins := []pluginv1alpha1.Plugin{preBootSidecarPlugin("my-plugin", socketPath, pluginv1alpha1.FailureStrategyFail)}
			expectedPaths := map[string]string{"domainXML": "/var/run/kubevirt/domain.xml"}

			err := applyPreBootHooks(context.Background(), plugins, vmi, func(*v1.VirtualMachineInstance) map[string]string {
				return expectedPaths
			}, testOpts(socketBaseDir))
			Expect(err).NotTo(HaveOccurred())
			Expect(receivedVMI.Name).To(Equal("test-vmi"))
			Expect(receivedPaths).To(Equal(expectedPaths))
		})

		It("aborts and skips remaining hooks when FailureStrategyFail is set and a sidecar fails", func() {
			socketBaseDir := GinkgoT().TempDir()
			secondCalled := false

			sock1 := startPreBootSidecar(socketBaseDir, "plugin-1", func(context.Context, *pluginsv1alpha1.PreBootRequest) (*pluginsv1alpha1.PreBootResponse, error) {
				return nil, status.Error(codes.Internal, "hook failed")
			})
			sock2 := startPreBootSidecar(socketBaseDir, "plugin-2", func(context.Context, *pluginsv1alpha1.PreBootRequest) (*pluginsv1alpha1.PreBootResponse, error) {
				secondCalled = true
				return &pluginsv1alpha1.PreBootResponse{}, nil
			})

			plugins := []pluginv1alpha1.Plugin{
				preBootSidecarPlugin("plugin-1", sock1, pluginv1alpha1.FailureStrategyFail),
				preBootSidecarPlugin("plugin-2", sock2, pluginv1alpha1.FailureStrategyFail),
			}

			err := applyPreBootHooks(context.Background(), plugins, vmi, func(*v1.VirtualMachineInstance) map[string]string {
				return nil
			}, testOpts(socketBaseDir))
			Expect(err).To(MatchError(ContainSubstring("plugin-1")))
			Expect(secondCalled).To(BeFalse())
		})

		It("calls all hooks in order even when a FailureStrategyIgnore hook fails", func() {
			socketBaseDir := GinkgoT().TempDir()
			var callOrder []string

			sock1 := startPreBootSidecar(socketBaseDir, "plugin-1", func(context.Context, *pluginsv1alpha1.PreBootRequest) (*pluginsv1alpha1.PreBootResponse, error) {
				callOrder = append(callOrder, "plugin-1")
				return nil, status.Error(codes.Internal, "non-fatal error")
			})
			sock2 := startPreBootSidecar(socketBaseDir, "plugin-2", func(context.Context, *pluginsv1alpha1.PreBootRequest) (*pluginsv1alpha1.PreBootResponse, error) {
				callOrder = append(callOrder, "plugin-2")
				return &pluginsv1alpha1.PreBootResponse{}, nil
			})

			plugins := []pluginv1alpha1.Plugin{
				preBootSidecarPlugin("plugin-1", sock1, pluginv1alpha1.FailureStrategyIgnore),
				preBootSidecarPlugin("plugin-2", sock2, pluginv1alpha1.FailureStrategyFail),
			}

			err := applyPreBootHooks(context.Background(), plugins, vmi, func(*v1.VirtualMachineInstance) map[string]string {
				return nil
			}, testOpts(socketBaseDir))
			Expect(err).NotTo(HaveOccurred())
			Expect(callOrder).To(Equal([]string{"plugin-1", "plugin-2"}))
		})
		It("skips hooks when plugin-level condition evaluates to false", func() {
			socketBaseDir := GinkgoT().TempDir()
			hookCalled := false
			artifactCalled := false

			sock := startPreBootSidecar(socketBaseDir, "conditional-plugin", func(context.Context, *pluginsv1alpha1.PreBootRequest) (*pluginsv1alpha1.PreBootResponse, error) {
				hookCalled = true
				return &pluginsv1alpha1.PreBootResponse{}, nil
			})

			plugin := preBootSidecarPlugin("conditional-plugin", sock, pluginv1alpha1.FailureStrategyFail)
			plugin.Spec.Condition = `vmi.Labels["app"] == "other"`

			err := applyPreBootHooks(context.Background(), []pluginv1alpha1.Plugin{plugin}, vmi, func(*v1.VirtualMachineInstance) map[string]string {
				artifactCalled = true
				return nil
			}, testOpts(socketBaseDir))
			Expect(err).NotTo(HaveOccurred())
			Expect(hookCalled).To(BeFalse())
			Expect(artifactCalled).To(BeFalse())
		})

		It("returns an error when plugin-level condition fails to compile", func() {
			socketBaseDir := GinkgoT().TempDir()
			hookCalled := false

			sock := startPreBootSidecar(socketBaseDir, "bad-plugin-cond", func(context.Context, *pluginsv1alpha1.PreBootRequest) (*pluginsv1alpha1.PreBootResponse, error) {
				hookCalled = true
				return &pluginsv1alpha1.PreBootResponse{}, nil
			})

			plugin := preBootSidecarPlugin("bad-plugin-cond", sock, pluginv1alpha1.FailureStrategyFail)
			plugin.Spec.Condition = `vmi.NonExistentField == "x"`

			err := applyPreBootHooks(context.Background(), []pluginv1alpha1.Plugin{plugin}, vmi, func(*v1.VirtualMachineInstance) map[string]string {
				return nil
			}, testOpts(socketBaseDir))
			Expect(err).To(MatchError(ContainSubstring("bad-plugin-cond")))
			Expect(hookCalled).To(BeFalse())
		})

		It("executes plugins in alphabetical order and resolves artifact paths once", func() {
			socketBaseDir := GinkgoT().TempDir()
			var callOrder []string
			artifactCalls := 0

			sockB := startPreBootSidecar(socketBaseDir, "plugin-b", func(context.Context, *pluginsv1alpha1.PreBootRequest) (*pluginsv1alpha1.PreBootResponse, error) {
				callOrder = append(callOrder, "plugin-b")
				return &pluginsv1alpha1.PreBootResponse{}, nil
			})
			sockA := startPreBootSidecar(socketBaseDir, "plugin-a", func(context.Context, *pluginsv1alpha1.PreBootRequest) (*pluginsv1alpha1.PreBootResponse, error) {
				callOrder = append(callOrder, "plugin-a")
				return &pluginsv1alpha1.PreBootResponse{}, nil
			})

			plugins := []pluginv1alpha1.Plugin{
				preBootSidecarPlugin("plugin-b", sockB, pluginv1alpha1.FailureStrategyFail),
				preBootSidecarPlugin("plugin-a", sockA, pluginv1alpha1.FailureStrategyFail),
			}

			err := applyPreBootHooks(context.Background(), plugins, vmi, func(*v1.VirtualMachineInstance) map[string]string {
				artifactCalls++
				return map[string]string{"key": "val"}
			}, testOpts(socketBaseDir))
			Expect(err).NotTo(HaveOccurred())
			Expect(callOrder).To(Equal([]string{"plugin-a", "plugin-b"}))
			Expect(artifactCalls).To(Equal(1))
		})
	})
})
