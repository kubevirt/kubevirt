package virtio_serial

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/time/rate"

	"kubevirt.io/kubevirt/pkg/downwardmetrics/vhostmd/api"
)

const (
	emptyMetricsReply = "<metrics><!-- host metrics not available --><!-- VM metrics not available --></metrics>"
	invalidReqReply   = "INVALID REQUEST"
)

func newFakeMetricsReporter() metricsReporter {
	return func() (*api.Metrics, error) {
		return nil, errors.New("fake empty metrics")
	}
}

func newServer() downwardMetricsServer {
	return downwardMetricsServer{
		rateLimiter:        rate.NewLimiter(rate.Inf, 1),
		maxConnectAttempts: 1,
		virtioSerialSocket: "dumb.sock",
		reportFn:           newFakeMetricsReporter(),
	}
}

var _ = Describe("DownwardMetrics virtio-serial server", func() {
	Context("server exit notification", func() {
		var launcherSocketPath string
		var ctx context.Context
		var cancel context.CancelFunc
		var exited chan struct{}
		var servedFor time.Duration

		BeforeEach(func() {
			launcherSocketPath = filepath.Join(GinkgoT().TempDir(), "launcher.sock")
			ctx, cancel = context.WithCancel(context.Background())
			DeferCleanup(cancel)
			exited = make(chan struct{})
			servedFor = 0
		})

		It("should notify when dialing the socket fails", func() {
			// A regular file as the parent produces ENOTDIR without connection retries.
			notADir := filepath.Join(GinkgoT().TempDir(), "not-a-dir")
			Expect(os.WriteFile(notADir, nil, 0o600)).To(Succeed())
			channelPath := filepath.Join(notADir, "channel.sock")
			RunDownwardMetricsVirtioServer(ctx, "node", channelPath, launcherSocketPath, func(d time.Duration) {
				servedFor = d
				close(exited)
			})
			Eventually(exited).Should(BeClosed())
			Expect(servedFor).To(BeZero())
		})

		DescribeTable("should notify when a connected server exits", func(cancelServer bool) {
			channelPath := filepath.Join(GinkgoT().TempDir(), "channel.sock")
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: channelPath, Net: "unix"})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(listener.Close)
			Expect(listener.SetDeadline(time.Now().Add(5 * time.Second))).To(Succeed())

			RunDownwardMetricsVirtioServer(ctx, "node", channelPath, launcherSocketPath, func(d time.Duration) {
				servedFor = d
				close(exited)
			})
			conn, err := listener.Accept()
			Expect(err).NotTo(HaveOccurred())
			if cancelServer {
				DeferCleanup(conn.Close)
				cancel()
			} else {
				Expect(conn.Close()).To(Succeed())
			}
			Eventually(exited).Should(BeClosed())
			Expect(servedFor).To(BeNumerically(">", 0))
		},
			Entry("after the peer closes the connection", false),
			Entry("after cancellation", true),
		)
	})

	DescribeTable("Parse request", func(request string, shouldFail bool) {
		err := parseRequest(request)

		if shouldFail {
			Expect(err).To(HaveOccurred())
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
	},
		Entry("Should succeed to parse a valid request", "GET /metrics/XML", false),
		Entry("Should fail to parse an unsupported method", "PUT /metrics/XML", true),
		Entry("Should fail to parse an missing method", "/metrics/XML", true),
		Entry("Should fail to parse an invalid URI with extra space", "GET  /metrics/XML", true),
		Entry("Should fail to parse an invalid URI", "GET \\metrics\\XML", true),
		Entry("Should fail to parse an unsupported path", "GET /foo/bar", true),
	)

	Context("Send a valid request and close the qemu side connection", func() {
		It("Should respond with an empty metrics and two new lines", func() {
			qemu, msrv := net.Pipe()
			reader := textproto.NewReader(bufio.NewReader(qemu))

			done := make(chan struct{})
			ctx, cancelCtx := context.WithCancel(context.Background())
			defer cancelCtx()

			By("Starting the server")
			server := newServer()
			go func() {
				defer close(done)
				server.serve(ctx, msrv)
			}()

			By("Sending the request")
			_, err := qemu.Write([]byte("GET /metrics/XML\n\n"))
			Expect(err).NotTo(HaveOccurred())

			By("Reading the first line response")
			result, err := reader.ReadLine()
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(emptyMetricsReply))

			By("Reading the empty line")
			result, err = reader.ReadLine()
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(""))

			By("Closing the qemu connection")
			err = qemu.Close()
			Expect(err).NotTo(HaveOccurred())

			By("Should stop gracefully")
			Eventually(done).WithTimeout(5 * time.Second).Should(BeClosed())
		})
	})

	Context("Send an invalid request and close the qemu side connection", func() {
		It("Should respond with an empty metrics and two new lines", func() {
			qemu, msrv := net.Pipe()
			reader := textproto.NewReader(bufio.NewReader(qemu))

			done := make(chan struct{})
			ctx, cancelCtx := context.WithCancel(context.Background())
			defer cancelCtx()

			By("Starting the server")
			server := newServer()
			go func() {
				defer close(done)
				server.serve(ctx, msrv)
			}()

			By("Sending the request")
			_, err := qemu.Write([]byte("GET /foo\n\n"))
			Expect(err).NotTo(HaveOccurred())

			By("Reading the first line response")
			result, err := reader.ReadLine()
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(invalidReqReply))

			By("Reading the empty line")
			result, err = reader.ReadLine()
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(""))

			By("Closing the qemu connection")
			err = qemu.Close()
			Expect(err).NotTo(HaveOccurred())

			By("Should stop gracefully")
			Eventually(done).WithTimeout(5 * time.Second).Should(BeClosed())
		})
	})

	Context("Send a valid request and signal the server to stop", func() {
		It("Should respond with an empty metrics and two new lines", func() {
			qemu, msrv := net.Pipe()
			reader := textproto.NewReader(bufio.NewReader(qemu))
			defer func() { _ = qemu.Close() }()

			done := make(chan struct{})
			ctx, cancelCtx := context.WithCancel(context.Background())

			By("Starting the server")
			server := newServer()
			go func() {
				defer close(done)
				server.serve(ctx, msrv)
			}()

			By("Sending the request")
			_, err := qemu.Write([]byte("GET /metrics/XML\n\n"))
			Expect(err).NotTo(HaveOccurred())

			By("Reading the first line response")
			result, err := reader.ReadLine()
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(emptyMetricsReply))

			By("Reading the empty line")
			result, err = reader.ReadLine()
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(""))

			By("Stopping the server")
			cancelCtx()
			Eventually(done).WithTimeout(5 * time.Second).Should(BeClosed())

			By("The connection should be closed")
			_, err = reader.ReadLine()
			Expect(err).To(HaveOccurred())
		})
	})
})
