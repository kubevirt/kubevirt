package portforward

import (
	"net"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("UDP proxy", func() {
	It("should forward a UDP datagram larger than 1500 bytes intact", func() {
		listener, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
		Expect(err).ToNot(HaveOccurred())
		local, remote := net.Pipe()
		proxy := udpProxy{
			listener:     listener,
			remoteDialer: func() (net.Conn, error) { return local, nil },
			clients:      map[string]*udpProxyConn{},
		}
		go proxy.Run()

		client, err := net.DialUDP("udp", nil, listener.LocalAddr().(*net.UDPAddr))
		Expect(err).ToNot(HaveOccurred())
		_, err = client.Write(make([]byte, 4000))
		Expect(err).ToNot(HaveOccurred())

		buf := make([]byte, 65535)
		Expect(remote.SetReadDeadline(time.Now().Add(5 * time.Second))).To(Succeed())
		n, err := remote.Read(buf)
		Expect(err).ToNot(HaveOccurred())
		Expect(n).To(Equal(4000))
	})
})
