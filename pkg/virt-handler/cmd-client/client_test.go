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

package cmdclient

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	gomock "go.uber.org/mock/gomock"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/types"

	"kubevirt.io/client-go/api"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/handler-launcher-com/cmd/info"
	cmdv1 "kubevirt.io/kubevirt/pkg/handler-launcher-com/cmd/v1"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/stats"
)

var _ = Describe("Virt remote commands", func() {

	var (
		shareDir      string
		podsDir       string
		vmi           *v1.VirtualMachineInstance
		podSocketFile string
	)

	host := "myhost"
	podUID := "poduid123"

	BeforeEach(func() {
		vmi = api.NewMinimalVMI("testvmi")
		vmi.UID = "1234"
		vmi.Status = v1.VirtualMachineInstanceStatus{
			ActivePods: map[types.UID]string{
				types.UID(podUID): host,
				types.UID("NA"):   host,
			},
		}

		var err error
		shareDir, err = os.MkdirTemp("", "kubevirt-share")
		Expect(err).ToNot(HaveOccurred())

		podsDir, err = os.MkdirTemp("", "pods")
		Expect(err).ToNot(HaveOccurred())

		SetBaseDir(shareDir)
		SetPodsBaseDir(podsDir)

		podSocketFile = SocketFilePathOnHost(podUID)

		// Create a new socket
		os.MkdirAll(filepath.Dir(podSocketFile), 0755)
		f, err := os.Create(podSocketFile)
		Expect(err).ToNot(HaveOccurred())
		f.Close()

	})

	AfterEach(func() {
		os.RemoveAll(shareDir)
		os.RemoveAll(podsDir)
	})

	Context("client", func() {
		It("should preserve migration gRPC status errors when the response is nil", func() {
			mockCmdClient := cmdv1.NewMockCmdClient(gomock.NewController(GinkgoT()))
			client := newV1Client(mockCmdClient, nil)
			grpcErr := status.Error(codes.InvalidArgument, "invalid migration request")
			mockCmdClient.EXPECT().MigrateVirtualMachine(gomock.Any(), gomock.Any()).Return(nil, grpcErr)

			err := client.MigrateVirtualMachine(vmi, &MigrationOptions{})

			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.InvalidArgument))
			Expect(errors.Is(err, grpcErr)).To(BeTrue())
		})

		It("socket from UID", func() {
			sock, err := FindSocket(vmi)
			Expect(err).ToNot(HaveOccurred())
			Expect(sock).To(Equal(podSocketFile))

			sock = SocketOnGuest()
			Expect(sock).To(Equal(filepath.Join(shareDir, "sockets", StandardLauncherSocketFileName)))
		})

		It("Detect unresponsive socket", func() {
			sock, err := FindSocket(vmi)
			Expect(err).ToNot(HaveOccurred())

			Expect(IsSocketUnresponsive(sock)).To(BeFalse())

			os.RemoveAll(sock)

			// unresponsive is true when no socket file exists
			Expect(IsSocketUnresponsive(sock)).To(BeTrue())

			// unresponsive is false when socket file exists
			os.Mkdir(filepath.Dir(sock), 0755)
			f, err := os.Create(sock)
			Expect(err).ToNot(HaveOccurred())
			f.Close()
			Expect(IsSocketUnresponsive(sock)).To(BeFalse())

			// unresponsive is true when marked as unresponsive
			MarkSocketUnresponsive(sock)
			Expect(IsSocketUnresponsive(sock)).To(BeTrue())

			// Next invocation should not produce error
			Expect(MarkSocketUnresponsive(sock)).To(Succeed())
		})

		It("socket dir from UID and file path provider func", func() {
			path, err := FindPodDirOnHost(vmi, SocketFilePathOnHost)
			Expect(err).ToNot(HaveOccurred())
			Expect(path).To(Equal(podSocketFile))
		})

		It("negative test socket dir not found", func() {
			_, err := FindPodDirOnHost(vmi, func(string) string { return "no-such-dir" })
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no-such-dir"))
		})

		Context("exec", func() {
			var (
				mockCmdClient *cmdv1.MockCmdClient
				client        LauncherClient
			)

			BeforeEach(func() {
				ctrl := gomock.NewController(GinkgoT())
				mockCmdClient = cmdv1.NewMockCmdClient(ctrl)
				client = newV1Client(mockCmdClient, nil)
			})

			var (
				testDomainName           = "test"
				testCommand              = "testCmd"
				testArgs                 = []string{"-v", "2"}
				testClientErr            = errors.New("client error")
				testStdOut               = "stdOut"
				testStdErr               = "stdErr"
				testTimeoutSeconds int32 = 10

				expectExec = func() *gomock.Call {
					return mockCmdClient.EXPECT().Exec(gomock.Any(), &cmdv1.ExecRequest{
						DomainName:     testDomainName,
						Command:        testCommand,
						Args:           testArgs,
						TimeoutSeconds: testTimeoutSeconds,
					})
				}
				expectGuestPing = func() *gomock.Call {
					return mockCmdClient.EXPECT().GuestPing(gomock.Any(), &cmdv1.GuestPingRequest{
						DomainName:     testDomainName,
						TimeoutSeconds: testTimeoutSeconds,
					})
				}
				expectQemuVersion = func() *gomock.Call {
					return mockCmdClient.EXPECT().GetQemuVersion(gomock.Any(), &cmdv1.EmptyRequest{})
				}
			)
			It("calls cmdclient.GetQemuVersion", func() {
				fakeQemuVersion := "7.2.0"
				expectQemuVersion().Return(&cmdv1.QemuVersionResponse{Version: fakeQemuVersion}, nil)
				qemuVersion, err := client.GetQemuVersion()
				Expect(err).ToNot(HaveOccurred())
				Expect(qemuVersion).To(Equal(fakeQemuVersion))
			})
			It("calls cmdclient.Exec", func() {
				expectExec().Times(1)
				client.Exec(testDomainName, testCommand, testArgs, testTimeoutSeconds)
			})
			It("returns exitCode, stdOut and stdErr if possible", func() {
				expectExec().Times(1).Return(&cmdv1.ExecResponse{
					ExitCode: 1,
					StdOut:   testStdOut,
					StdErr:   testStdErr,
				}, nil)
				exitCode, stdOut, stdErr, _ := client.Exec(testDomainName, testCommand, testArgs, testTimeoutSeconds)
				Expect(exitCode).To(Equal(1))
				Expect(stdOut).To(Equal(testStdOut))
				Expect(stdErr).To(Equal(testStdErr))
			})
			It("provide ctx with a shortTimeout", func() {
				expectExec().Times(1).Do(func(ctx context.Context, _ *cmdv1.ExecRequest, _ ...grpc.CallOption) (*cmdv1.ExecResponse, error) {
					_, ok := ctx.Deadline()
					Expect(ok).To(BeTrue())
					return nil, nil
				})
				client.Exec(testDomainName, testCommand, testArgs, testTimeoutSeconds)
			})
			It("calls cmdclient.GuestPing", func() {
				expectGuestPing().Times(1)
				client.GuestPing(testDomainName, testTimeoutSeconds)
			})
			It("returns client error", func() {
				expectGuestPing().Times(1).Return(&cmdv1.GuestPingResponse{}, testClientErr)
				err := client.GuestPing(testDomainName, testTimeoutSeconds)
				Expect(err).To(HaveOccurred())
			})
			It("should succeed", func() {
				expectGuestPing().Times(1).Return(&cmdv1.GuestPingResponse{Response: &cmdv1.Response{Success: true}}, nil)
				err := client.GuestPing(testDomainName, testTimeoutSeconds)
				Expect(err).ToNot(HaveOccurred())
			})

			DescribeTable("Exec should return errors and any output in the response",
				func(response *cmdv1.ExecResponse, rpcErr error, expectedCode codes.Code,
					expectedMessage string, expectedExitCode int, expectedStdOut, expectedStdErr string) {
					expectExec().Times(1).Return(response, rpcErr)
					exitCode, stdOut, stdErr, err := client.Exec(testDomainName, testCommand, testArgs, testTimeoutSeconds)
					Expect(err).To(MatchError(ContainSubstring(expectedMessage)))
					Expect(status.Code(err)).To(Equal(expectedCode))
					Expect(exitCode).To(Equal(expectedExitCode))
					Expect(stdOut).To(Equal(expectedStdOut))
					Expect(stdErr).To(Equal(expectedStdErr))
				},
				Entry("client error", &cmdv1.ExecResponse{}, testClientErr,
					codes.Unknown, "client error", 0, "", ""),
				Entry("invalid request with no response", nil, status.Error(codes.InvalidArgument, "bad exec request"),
					codes.InvalidArgument, "bad exec request", -1, "", ""),
				Entry("execution failure with no response", nil, status.Error(codes.Internal, "failed to exec command: guest agent unavailable"),
					codes.Internal, "failed to exec command: guest agent unavailable", -1, "", ""),
				Entry("legacy Response.Success error", &cmdv1.ExecResponse{
					Response: &cmdv1.Response{Success: false, Message: "legacy exec error"},
				}, nil, codes.Unknown, "legacy exec error", 0, "", ""),
				Entry("legacy error with partial output", &cmdv1.ExecResponse{
					ExitCode: 42,
					StdOut:   "partial output",
					StdErr:   "partial error",
					Response: &cmdv1.Response{Success: false, Message: "exec failed"},
				}, nil, codes.Unknown, "exec failed", 42, "partial output", "partial error"),
			)

			It("GuestPing should propagate gRPC status errors", func() {
				expectGuestPing().Times(1).Return(
					nil, status.Errorf(codes.Internal, "ping failed"),
				)
				err := client.GuestPing(testDomainName, testTimeoutSeconds)
				Expect(err).To(MatchError(ContainSubstring("Internal")))
			})

			It("GuestPing should return legacy Response.Success errors", func() {
				expectGuestPing().Times(1).Return(&cmdv1.GuestPingResponse{
					Response: &cmdv1.Response{Success: false, Message: "not available"},
				}, nil)
				err := client.GuestPing(testDomainName, testTimeoutSeconds)
				Expect(err).To(MatchError(ContainSubstring("not available")))
			})

			It("GetScreenshot should succeed", func() {
				mockCmdClient.EXPECT().GetScreenshot(gomock.Any(), gomock.Any()).Return(
					&cmdv1.ScreenshotResponse{
						Response: &cmdv1.Response{Success: true},
						Data:     []byte("data"),
					}, nil,
				)
				vmi := api.NewMinimalVMI("test")
				resp, err := client.GetScreenshot(vmi)
				Expect(err).ToNot(HaveOccurred())
				Expect(resp.Data).To(Equal([]byte("data")))
			})

			It("GetScreenshot should propagate gRPC status errors", func() {
				mockCmdClient.EXPECT().GetScreenshot(gomock.Any(), gomock.Any()).Return(
					nil, status.Errorf(codes.Internal, "screenshot failed"),
				)
				vmi := api.NewMinimalVMI("test")
				_, err := client.GetScreenshot(vmi)
				Expect(err).To(MatchError(ContainSubstring("Internal")))
			})

			It("GetScreenshot should return legacy Response.Success errors", func() {
				mockCmdClient.EXPECT().GetScreenshot(gomock.Any(), gomock.Any()).Return(
					&cmdv1.ScreenshotResponse{
						Response: &cmdv1.Response{Success: false, Message: "no display"},
					}, nil,
				)
				vmi := api.NewMinimalVMI("test")
				_, err := client.GetScreenshot(vmi)
				Expect(err).To(MatchError(ContainSubstring("no display")))
			})

			It("GetVMStats should succeed", func() {
				mockCmdClient.EXPECT().GetVMStats(gomock.Any(), gomock.Any()).Return(
					&cmdv1.VMStatsResponse{
						Response:          &cmdv1.Response{Success: true},
						GuestAgentVersion: &cmdv1.Response{Success: true, Message: "5.2"},
						GuestGetLoad:      &cmdv1.Response{Success: true, Message: "load-data"},
					}, nil,
				)
				vmStats, err := client.GetVMStats(&cmdv1.VMStatsRequest{GuestGetLoad: &cmdv1.AgentLoadRequest{}})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmStats.GuestAgentVersion).To(Equal("5.2"))
				Expect(vmStats.GuestGetLoad).To(Equal("load-data"))
				Expect(vmStats.Errors).To(BeEmpty())
			})

			It("GetVMStats should propagate gRPC status errors", func() {
				mockCmdClient.EXPECT().GetVMStats(gomock.Any(), gomock.Any()).Return(
					nil, status.Errorf(codes.Internal, "vm stats failed"),
				)
				_, err := client.GetVMStats(&cmdv1.VMStatsRequest{GuestGetLoad: &cmdv1.AgentLoadRequest{}})
				Expect(err).To(MatchError(ContainSubstring("Internal")))
			})

			It("GetVMStats should report a failed guest agent command without dropping the other data", func() {
				mockCmdClient.EXPECT().GetVMStats(gomock.Any(), gomock.Any()).Return(
					&cmdv1.VMStatsResponse{
						Response:          &cmdv1.Response{Success: false, Message: "agent data guest-get-devices: not found"},
						GuestAgentVersion: &cmdv1.Response{Success: true, Message: "5.2"},
						GuestGetLoad:      &cmdv1.Response{Success: true, Message: "load-data"},
						GuestGetDevices:   &cmdv1.Response{Success: false, Message: "guest agent command failed: not found"},
						DomainStats: &cmdv1.DomainStatsResponse{
							Response:    &cmdv1.Response{Success: true},
							DomainStats: `{"Name":"test-domain"}`,
						},
					}, nil,
				)
				vmStats, err := client.GetVMStats(&cmdv1.VMStatsRequest{
					DomainStats:     &cmdv1.DomainStatsRequest{},
					GuestGetLoad:    &cmdv1.AgentLoadRequest{},
					GuestGetDevices: &cmdv1.AgentDevicesRequest{},
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmStats.GuestAgentVersion).To(Equal("5.2"))
				Expect(vmStats.GuestGetLoad).To(Equal("load-data"))
				Expect(vmStats.DomainStats.Name).To(Equal("test-domain"))
				Expect(vmStats.GuestGetDevices).To(BeEmpty())
				Expect(vmStats.Errors).To(HaveKeyWithValue("guest-get-devices", ContainSubstring("not found")))
			})

			It("GetVMStats should report a failed domain stats collection without dropping the other data", func() {
				mockCmdClient.EXPECT().GetVMStats(gomock.Any(), gomock.Any()).Return(
					&cmdv1.VMStatsResponse{
						Response: &cmdv1.Response{Success: false, Message: "domain stats: libvirt error"},
						DomainStats: &cmdv1.DomainStatsResponse{
							Response: &cmdv1.Response{Success: false, Message: "libvirt error"},
						},
						DirtyRateStats: &cmdv1.DirtyRateStatsResponse{
							Response:     &cmdv1.Response{Success: true},
							DirtyRateMbs: 42,
						},
					}, nil,
				)
				vmStats, err := client.GetVMStats(&cmdv1.VMStatsRequest{
					DomainStats: &cmdv1.DomainStatsRequest{},
					DirtyRate:   &cmdv1.DirtyRateRequest{},
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmStats.Errors).To(HaveKeyWithValue("domain-stats", ContainSubstring("libvirt error")))
				Expect(vmStats.DirtyRateMbps).To(HaveValue(Equal(int64(42))))
			})

			It("GetVMStats should report a failed dirty rate collection without dropping the other data", func() {
				mockCmdClient.EXPECT().GetVMStats(gomock.Any(), gomock.Any()).Return(
					&cmdv1.VMStatsResponse{
						Response: &cmdv1.Response{Success: true},
						DomainStats: &cmdv1.DomainStatsResponse{
							Response:    &cmdv1.Response{Success: true},
							DomainStats: `{"Name":"test-domain"}`,
						},
						DirtyRateStats: &cmdv1.DirtyRateStatsResponse{
							Response:     &cmdv1.Response{Success: false, Message: "Dirty rate MegabytesPerSecondSet is false"},
							DirtyRateMbs: 42,
						},
						GuestGetLoad: &cmdv1.Response{Success: true, Message: "load-data"},
					}, nil,
				)

				vmStats, err := client.GetVMStats(&cmdv1.VMStatsRequest{
					DomainStats:  &cmdv1.DomainStatsRequest{},
					DirtyRate:    &cmdv1.DirtyRateRequest{},
					GuestGetLoad: &cmdv1.AgentLoadRequest{},
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmStats.DirtyRateMbps).To(BeNil())
				Expect(vmStats.Errors).To(HaveKeyWithValue("dirty-rate", ContainSubstring("MegabytesPerSecondSet is false")))
				Expect(vmStats.DomainStats.Name).To(Equal("test-domain"))
				Expect(vmStats.GuestGetLoad).To(Equal("load-data"))
			})

			It("GetVMStats should report malformed domain stats without dropping the other data", func() {
				mockCmdClient.EXPECT().GetVMStats(gomock.Any(), gomock.Any()).Return(
					&cmdv1.VMStatsResponse{
						Response: &cmdv1.Response{Success: true},
						DomainStats: &cmdv1.DomainStatsResponse{
							Response:    &cmdv1.Response{Success: true},
							DomainStats: "not-json",
						},
						GuestGetLoad: &cmdv1.Response{Success: true, Message: "load-data"},
					}, nil,
				)
				vmStats, err := client.GetVMStats(&cmdv1.VMStatsRequest{
					DomainStats:  &cmdv1.DomainStatsRequest{},
					GuestGetLoad: &cmdv1.AgentLoadRequest{},
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmStats.Errors).To(HaveKey("domain-stats"))
				Expect(vmStats.GuestGetLoad).To(Equal("load-data"))
			})

			It("GetVMStats should not keep partially decoded domain stats", func() {
				mockCmdClient.EXPECT().GetVMStats(gomock.Any(), gomock.Any()).Return(
					&cmdv1.VMStatsResponse{
						Response: &cmdv1.Response{Success: true},
						DomainStats: &cmdv1.DomainStatsResponse{
							Response:    &cmdv1.Response{Success: true},
							DomainStats: `{"Name":"test-domain","Cpu":"not-an-object"}`,
						},
						GuestGetLoad: &cmdv1.Response{Success: true, Message: "load-data"},
					}, nil,
				)
				vmStats, err := client.GetVMStats(&cmdv1.VMStatsRequest{
					DomainStats:  &cmdv1.DomainStatsRequest{},
					GuestGetLoad: &cmdv1.AgentLoadRequest{},
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(vmStats.Errors).To(HaveKey("domain-stats"))
				Expect(vmStats.DomainStats).To(Equal(stats.DomainStats{}))
				Expect(vmStats.GuestGetLoad).To(Equal("load-data"))
			})
		})
	})

	Describe("handleError", func() {
		DescribeTable("should handle errors correctly",
			func(err error, response *cmdv1.Response, expectNil bool, expectSubstring string) {
				result := handleError(err, "TestCommand", response)
				if expectNil {
					Expect(result).ToNot(HaveOccurred())
				} else {
					Expect(result).To(MatchError(ContainSubstring(expectSubstring)))
				}
			},
			Entry("nil error and nil response",
				nil, nil, true, ""),
			Entry("nil error and successful response",
				nil, &cmdv1.Response{Success: true}, true, ""),
			Entry("legacy server error via Response.Success",
				nil, &cmdv1.Response{Success: false, Message: "legacy failure"},
				false, "legacy failure"),
			Entry("response with Success false but empty Message should not error",
				nil, &cmdv1.Response{Success: false, Message: ""},
				true, ""),
			Entry("gRPC InvalidArgument error",
				status.Errorf(codes.InvalidArgument, "bad request"),
				nil, false, "InvalidArgument"),
			Entry("gRPC Internal error",
				status.Errorf(codes.Internal, "server crashed"),
				nil, false, "Internal"),
			Entry("non-gRPC error",
				errors.New("something went wrong"),
				nil, false, "something went wrong"),
		)

		It("should pass through disconnected errors unchanged", func() {
			err := handleError(io.EOF, "TestCommand", nil)
			Expect(err).To(MatchError(io.EOF))
		})

		It("should pass through gRPC Unavailable errors unchanged", func() {
			grpcErr := status.Errorf(codes.Unavailable, "error reading from server: EOF")
			err := handleError(grpcErr, "TestCommand", nil)
			Expect(err).To(Equal(grpcErr))
		})

		It("should pass through unimplemented errors unchanged", func() {
			grpcErr := status.Errorf(codes.Unimplemented, "not implemented")
			err := handleError(grpcErr, "TestCommand", nil)
			Expect(err).To(Equal(grpcErr))
		})

		It("should include the command name in error messages", func() {
			err := handleError(
				status.Errorf(codes.Internal, "internal error"), "SyncVirtualMachine", nil,
			)
			Expect(err).To(MatchError(ContainSubstring("SyncVirtualMachine")))
		})

		It("should wrap gRPC errors preserving the error chain", func() {
			grpcErr := status.Errorf(codes.InvalidArgument, "bad request")
			err := handleError(grpcErr, "TestCommand", nil)
			Expect(errors.Is(err, grpcErr)).To(BeTrue())
		})

		It("should wrap non-gRPC errors preserving the error chain", func() {
			originalErr := errors.New("custom error")
			err := handleError(originalErr, "TestCommand", nil)
			Expect(errors.Is(err, originalErr)).To(BeTrue())
		})
	})

	DescribeTable("IsDisconnected", func(err error, expected bool) {
		Expect(IsDisconnected(err)).To(Equal(expected))
	},
		Entry("nil error", nil, false),
		Entry("io.EOF", io.EOF, true),
		Entry("gRPC Canceled", status.Error(codes.Canceled, "grpc: the client connection is closing"), true),
		Entry("gRPC Unavailable after the launcher closed the connection",
			status.Error(codes.Unavailable, "error reading from server: EOF"), true),
		Entry("gRPC Unavailable when the launcher socket refuses connections",
			status.Error(codes.Unavailable, "connection error: desc = \"transport: Error while dialing: dial unix launcher-sock: connect: connection refused\""), true),
		Entry("gRPC Internal", status.Error(codes.Internal, "server crashed"), false),
		Entry("gRPC Unimplemented", status.Error(codes.Unimplemented, "not implemented"), false),
		Entry("non-gRPC error", errors.New("something went wrong"), false),
	)

	Describe("Version mismatch", func() {
		It("Should report error when server version mismatches", func() {
			infoClient := info.NewMockCmdInfoClient(gomock.NewController(GinkgoT()))

			fakeResponse := info.CmdInfoResponse{
				SupportedCmdVersions: []uint32{42},
			}
			infoClient.EXPECT().Info(gomock.Any(), gomock.Any()).Return(&fakeResponse, nil)

			By("Initializing the notifier")
			_, err := newClientWithInfoClient(infoClient, nil)
			Expect(err).To(MatchError(ContainSubstring("no compatible version found")), "Should have returned error about incompatible versions")
		})
	})
})
