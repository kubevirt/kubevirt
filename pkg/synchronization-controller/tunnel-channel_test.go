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
 */

package synchronization

import (
	"context"
	"errors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"io"
	"net"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"kubevirt.io/client-go/log"
	syncv1 "kubevirt.io/kubevirt/pkg/synchronizer-com/synchronization/v1"
)

var _ = Describe("tunnelChannel", func() {
	DescribeTable("isExpectedProxyCloseErr",
		func(err error, expected bool) {
			Expect(isExpectedProxyCloseErr(err)).To(Equal(expected))
		},
		Entry("nil", nil, true),
		Entry("EOF", io.EOF, true),
		Entry("net.ErrClosed", net.ErrClosed, true),
		Entry("ErrClosedPipe", io.ErrClosedPipe, true),
		Entry("context.Canceled", context.Canceled, true),
		Entry("gRPC Canceled", status.Error(codes.Canceled, "canceled"), true),
		Entry("gRPC Unavailable", status.Error(codes.Unavailable, "gone"), true),
		Entry("closed connection string", errors.New("use of closed network connection"), true),
		Entry("joined expected errors", errors.Join(io.EOF, net.ErrClosed), true),
		Entry("unexpected error", errors.New("boom"), false),
		Entry("joined mixed errors", errors.Join(io.EOF, errors.New("boom")), false),
		Entry("gRPC Internal", status.Error(codes.Internal, "nope"), false),
	)

	It("closes an idle channel after the idle timeout", func() {
		By("starting a claimed channel with stale activity and a short idle timeout")
		tunnel := &migrationTunnel{
			migrationID: "mig-idle",
			stopChan:    make(chan struct{}),
			channelSem:  make(chan struct{}, 1),
			logger:      log.DefaultLogger(),
		}
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()

		stream := newMemFrameStream(4)
		ch := &tunnelChannel{
			channelID:         1,
			stream:            stream,
			conn:              server,
			stopChan:          make(chan struct{}),
			createdAt:         time.Now(),
			logger:            tunnel.logger,
			idleTimeout:       50 * time.Millisecond,
			idleCheckInterval: 20 * time.Millisecond,
		}
		ch.lastActivity.Store(time.Now().Add(-time.Hour))
		ch.sequence = 1
		tunnel.addChannel(ch)

		done := make(chan error, 1)
		go func() {
			done <- tunnel.runClaimedChannel("source", ch)
		}()

		By("waiting for idle timeout to stop the channel")
		Eventually(func() bool { return ch.stopped.Load() }, 2*time.Second, 20*time.Millisecond).Should(BeTrue())
		Eventually(done, 2*time.Second).Should(Receive(BeNil()))
	})
})

// returns its last bytes together with io.EOF, as crypto/tls does
type eofWithDataConn struct {
	net.Conn
	done bool
}

func (c *eofWithDataConn) Read(b []byte) (int, error) {
	if c.done {
		return 0, io.EOF
	}
	c.done = true
	return copy(b, "tail"), io.EOF
}

type recordingStream struct{ sent []byte }

func (s *recordingStream) Send(f *syncv1.MigrationFrame) error {
	s.sent = append(s.sent, f.Data...)
	return nil
}
func (s *recordingStream) Recv() (*syncv1.MigrationFrame, error) { return nil, io.EOF }

type slowTunnelServer struct {
	syncv1.SynchronizeServer
	got chan int
}

func (s *slowTunnelServer) MigrationTunnel(stream syncv1.Synchronize_MigrationTunnelServer) error {
	total := 0
	for {
		time.Sleep(time.Millisecond) // a receiver slightly slower than the sender
		f, err := stream.Recv()
		if err != nil || f.FrameType == syncv1.FrameType_FRAME_TYPE_CLOSE {
			s.got <- total
			return nil
		}
		total += len(f.Data)
	}
}

var _ = Describe("migration tunnel end of stream", func() {
	It("should forward bytes returned together with EOF", func() {
		s := &recordingStream{}
		ch := &tunnelChannel{stream: s, conn: &eofWithDataConn{}, stopChan: make(chan struct{}), logger: log.DefaultLogger()}
		_ = ch.proxyConnToStream("m", "source")
		Expect(string(s.sent)).To(Equal("tail"))
	})

	It("should deliver everything written before the source closes", func() {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).ToNot(HaveOccurred())
		srv := grpc.NewServer()
		rs := &slowTunnelServer{got: make(chan int, 1)}
		syncv1.RegisterSynchronizeServer(srv, rs)
		go func() { _ = srv.Serve(l) }()
		defer srv.Stop()
		cc, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		Expect(err).ToNot(HaveOccurred())
		defer cc.Close()

		ctx, cancel := context.WithCancel(context.Background())
		stream, err := syncv1.NewSynchronizeClient(cc).MigrationTunnel(ctx)
		Expect(err).ToNot(HaveOccurred())
		local, remote := net.Pipe()
		t := &migrationTunnel{stopChan: make(chan struct{}), logger: log.DefaultLogger()}
		go func() { _ = t.runChannel("source", 0, stream, cancel, local) }()

		const size = 4 << 20
		_, err = remote.Write(make([]byte, size))
		Expect(err).ToNot(HaveOccurred())
		Expect(remote.Close()).To(Succeed())
		var got int
		Eventually(rs.got, 30*time.Second).Should(Receive(&got))
		Expect(got).To(Equal(size))
	})
})
