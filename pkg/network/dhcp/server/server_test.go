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

package server_test

import (
	"net"
	"strings"

	"github.com/krolaw/dhcp4"
	"github.com/vishvananda/netlink"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/network/dhcp/server"
)

const (
	errorSearchDomainNotValid = "Search domain is not valid"
	errorSearchDomainTooLong  = "Search domains length exceeded allowable size"
	errorNTPConfiguration     = "Could not parse NTP server as IPv4 address"
)

var _ = Describe("DHCP Server", func() {
	var config server.DHCPHandlerConfig

	BeforeEach(func() {
		config = baseConfig()
	})

	Context("check routes", func() {
		It("verify should form correctly", func() {
			expected := []byte{4, 224, 0, 0, 0, 0, 24, 192, 168, 1, 192, 168, 2, 1}
			routes := []netlink.Route{
				{
					LinkIndex: 3,
					Dst: &net.IPNet{
						IP:   net.IPv4(224, 0, 0, 0),
						Mask: net.CIDRMask(4, 32),
					},
				},
				{
					LinkIndex: 12,
					Dst: &net.IPNet{
						IP:   net.IPv4(192, 168, 1, 0),
						Mask: net.CIDRMask(24, 32),
					},
					Src: nil,
					Gw:  net.IPv4(192, 168, 2, 1),
				},
			}
			config.Routes = &routes
			options := replyOptions(newHandler(config), dhcp4.Discover, config.ClientMAC)
			Expect(options[dhcp4.OptionClasslessRouteFormat]).To(Equal(expected))
		})

		It("should not panic", func() {
			options := replyOptions(newHandler(config), dhcp4.Discover, config.ClientMAC)
			_, found := options[dhcp4.OptionClasslessRouteFormat]
			Expect(found).To(BeFalse())
		})

		It("should build OpenShift routes correctly", func() {
			expected := []byte{14, 10, 128, 0, 0, 0, 0, 4, 224, 0, 0, 0, 0, 0, 10, 129, 0, 1}
			routes := []netlink.Route{
				{Gw: net.IPv4(10, 129, 0, 1)},
				{
					Dst: &net.IPNet{
						IP:   net.IPv4(10, 128, 0, 0),
						Mask: net.CIDRMask(14, 32),
					},
				},
				{
					Dst: &net.IPNet{
						IP:   net.IPv4(224, 0, 0, 0),
						Mask: net.CIDRMask(4, 32),
					},
				},
			}
			config.Routes = &routes
			options := replyOptions(newHandler(config), dhcp4.Discover, config.ClientMAC)
			Expect(options[dhcp4.OptionClasslessRouteFormat]).To(Equal(expected))
		})

		It("should build Calico routes correctly", func() {
			expected := []byte{32, 169, 254, 1, 1, 0, 0, 0, 0, 0, 169, 254, 1, 1}
			routes := []netlink.Route{
				{Gw: net.IPv4(169, 254, 1, 1)},
				{
					Dst: &net.IPNet{
						IP:   net.IPv4(169, 254, 1, 1),
						Mask: net.CIDRMask(32, 32),
					},
				},
			}
			config.Routes = &routes
			options := replyOptions(newHandler(config), dhcp4.Discover, config.ClientMAC)
			Expect(options[dhcp4.OptionClasslessRouteFormat]).To(Equal(expected))
		})
	})

	Context("function convertSearchDomainsToBytes(searchDomainStrings []string) ([]byte, error)", func() {
		It("should return RFC3397 compatible DNS search data", func() {
			config.SearchDomains = []string{"foo.com", "foo.local"}
			options := replyOptions(newHandler(config), dhcp4.Discover, config.ClientMAC)
			Expect(options[dhcp4.OptionDomainSearch]).To(Equal([]byte{
				3, 'f', 'o', 'o', 3, 'c', 'o', 'm', 0,
				3, 'f', 'o', 'o', 5, 'l', 'o', 'c', 'a', 'l', 0,
			}))
		})

		It("should reject invalid domains", func() {
			config.SearchDomains = []string{"foo,com"}
			_, err := server.NewDHCPHandler(config)
			Expect(err).To(MatchError(ContainSubstring(errorSearchDomainNotValid)))
		})

		It("should reject search domains that exceed max length", func() {
			config.SearchDomains = []string{
				"pix3ob5ymm5jbsjessf0o4e84uvij588rz23iz0o.com",
				"3wg5xngig6vzfqjww4kocnky3c9dqjpwkewzlwpf.com",
				"38rfuqbyvkjg4z1f3aogul55wtgxrd9dlwzewqo0.com",
				"yza01ojnzi0tkyjeusmlg728nqdqvz3domymifvq.com",
				"m130lhs7a8yjgpn6almqggkqc222otedms6vslcd.com",
				"t4lanpt7z4ix58nvxl4d.com",
			}
			_, err := server.NewDHCPHandler(config)
			Expect(err).To(MatchError(ContainSubstring(errorSearchDomainTooLong)))
		})
	})

	Context("function isValidSearchDomain(domain string) bool", func() {
		createBytes := func(size int) []byte {
			b := make([]byte, size)
			for i := range b {
				b[i] = 'a'
			}
			return b
		}

		DescribeTable("should *REJECT* domains", func(domainToTest string) {
			config.SearchDomains = []string{domainToTest}
			_, err := server.NewDHCPHandler(config)
			Expect(err).To(MatchError(ContainSubstring(errorSearchDomainNotValid)))
		},
			Entry("that start with '-'", "-foo.com"),
			Entry("that end with '-'", "foo.com-"),
			Entry("with full length greater than 253 chars", createDomain(maxSearchDomainLen+1)),
			Entry("that have labels longer than 63 chars", string(append(createBytes(64), []byte(".com")...))),
			Entry("with invalid characters", "foo\n.com"),
		)

		DescribeTable("should *ACCEPT* domains", func(domainToTest string) {
			config.SearchDomains = []string{domainToTest}
			_, err := server.NewDHCPHandler(config)
			Expect(err).ToNot(HaveOccurred())
		},
			Entry("that have 63 character labels", string(append(createBytes(63), []byte(".com")...))),
			Entry("with a valid domain name", "example.default.svc.cluster.local"),
			Entry("with a valid FQDN", "example.default.svc.cluster.local."),
			Entry("with a partial search domain", "local"),
			Entry("with full length of 253 chars", createDomain(maxSearchDomainLen)),
		)
	})

	Context("Options returned by prepareDHCPOptions", func() {
		It("should contain the domain name option", func() {
			config.SearchDomains = []string{
				"pix3ob5ymm5jbsjessf0o4e84uvij588rz23iz0o.com",
				"3wg5xngig6vzfqjww4kocnky3c9dqjpwkewzlwpf.com",
				"t4lanpt7z4ix58nvxl4d.com",
				"14wg5xngig6vzfqjww4kocnky3c9dqjpwkewzlwpf.com",
				"4wg5xngig6vzfqjww4kocnky3c9dqjpwkewzlwpf.com",
			}
			options := replyOptions(newHandler(config), dhcp4.Discover, config.ClientMAC)
			Expect(options[dhcp4.OptionDomainName]).To(Equal([]byte("14wg5xngig6vzfqjww4kocnky3c9dqjpwkewzlwpf.com")))
		})

		It("should contain custom options", func() {
			config.CustomDHCPOptions = &v1.DHCPOptions{
				BootFileName:   "config",
				TFTPServerName: "tftp.kubevirt.io",
				NTPServers: []string{
					"192.168.2.2", "192.168.2.3",
				},
				PrivateOptions: []v1.DHCPPrivateOptions{{Option: 240, Value: "private.options.kubevirt.io"}},
			}
			options := replyOptions(newHandler(config), dhcp4.Discover, config.ClientMAC)

			Expect(options[dhcp4.OptionBootFileName]).To(Equal([]byte("config")))
			Expect(options[dhcp4.OptionTFTPServerName]).To(Equal([]byte("tftp.kubevirt.io")))
			Expect(options[dhcp4.OptionNetworkTimeProtocolServers]).To(Equal([]byte{
				192, 168, 2, 2, 192, 168, 2, 3,
			}))
			Expect(options[240]).To(Equal([]byte("private.options.kubevirt.io")))
		})

		It("expects the gateway as an IPv4 addresses", func() {
			config.RouterIP = net.ParseIP("192.168.2.1")
			options := replyOptions(newHandler(config), dhcp4.Discover, config.ClientMAC)
			Expect(options[dhcp4.OptionRouter]).To(Equal([]byte{192, 168, 2, 1}))
		})

		It("should contain the MTU and hostname", func() {
			options := replyOptions(newHandler(config), dhcp4.Discover, config.ClientMAC)
			Expect(options[dhcp4.OptionInterfaceMTU]).To(Equal([]byte{5, 220}))
			Expect(options[dhcp4.OptionHostName]).To(Equal([]byte("myhost")))
		})

		It("should reject an invalid NTP server", func() {
			config.CustomDHCPOptions = &v1.DHCPOptions{NTPServers: []string{"not-an-ip"}}
			_, err := server.NewDHCPHandler(config)
			Expect(err).To(MatchError(ContainSubstring(errorNTPConfiguration)))
		})

		Context("Options set to invalid value", func() {
			var options dhcp4.Options

			BeforeEach(func() {
				config.ClientMask = nil
				config.RouterIP = nil
				config.Routes = nil
				config.SearchDomains = nil
				config.CustomDHCPOptions = nil
				options = replyOptions(newHandler(config), dhcp4.Discover, config.ClientMAC)
			})

			It("should omit RouterIP Option", func() {
				_, found := options[dhcp4.OptionRouter]
				Expect(found).To(BeFalse())
			})
			It("should omit Classless Static Route Option", func() {
				_, found := options[dhcp4.OptionClasslessRouteFormat]
				Expect(found).To(BeFalse())
			})
			It("should omit Subnet Mask Option", func() {
				_, found := options[dhcp4.OptionSubnetMask]
				Expect(found).To(BeFalse())
			})
		})
	})

	Context("DHCP replies", func() {
		It("offers on a discover request", func() {
			options := replyOptions(newHandler(config), dhcp4.Discover, config.ClientMAC)
			Expect(options[dhcp4.OptionDHCPMessageType]).To(Equal([]byte{byte(dhcp4.Offer)}))
		})

		It("acks on a request", func() {
			options := replyOptions(newHandler(config), dhcp4.Request, config.ClientMAC)
			Expect(options[dhcp4.OptionDHCPMessageType]).To(Equal([]byte{byte(dhcp4.ACK)}))
		})

		It("ignores a request from another client", func() {
			handler := newHandler(config)
			reply := handler.ServeDHCP(
				request(dhcp4.Discover, mustMAC("aa:bb:cc:dd:ee:ff")),
				dhcp4.Discover,
				nil,
			)
			Expect(reply).To(BeNil())
		})

		It("ignores unsupported message types", func() {
			handler := newHandler(config)
			reply := handler.ServeDHCP(request(dhcp4.Decline, config.ClientMAC), dhcp4.Decline, nil)
			Expect(reply).To(BeNil())
		})

		It("accepts any client when no client MAC is configured", func() {
			config.ClientMAC = nil
			options := replyOptions(newHandler(config), dhcp4.Discover, mustMAC("aa:bb:cc:dd:ee:ff"))
			Expect(options[dhcp4.OptionDHCPMessageType]).To(Equal([]byte{byte(dhcp4.Offer)}))
		})
	})

	Context("SingleClientDHCPServer", func() {
		It("returns configuration errors before starting the listener", func() {
			err := server.SingleClientDHCPServer(
				config.ClientMAC,
				config.ClientIP,
				config.ClientMask,
				"does-not-exist",
				config.ServerIP,
				config.RouterIP,
				nil,
				nil,
				[]string{"foo,com"},
				1500,
				nil,
			)
			Expect(err).To(MatchError(ContainSubstring(errorSearchDomainNotValid)))
		})
	})
})

const maxSearchDomainLen = 253

func baseConfig() server.DHCPHandlerConfig {
	return server.DHCPHandlerConfig{
		ClientMAC:  mustMAC("12:34:56:78:9a:bc"),
		ClientIP:   net.ParseIP("192.168.2.2"),
		ClientMask: net.ParseIP("192.168.2.1").DefaultMask(),
		ServerIP:   net.ParseIP("192.168.2.1"),
		RouterIP:   net.ParseIP("192.168.2.1"),
		MTU:        1500,
		Hostname:   "myhost",
	}
}

func newHandler(config server.DHCPHandlerConfig) *server.DHCPHandler {
	handler, err := server.NewDHCPHandler(config)
	Expect(err).ToNot(HaveOccurred())
	return handler
}

func request(messageType dhcp4.MessageType, clientMAC net.HardwareAddr) dhcp4.Packet {
	return dhcp4.RequestPacket(messageType, clientMAC, nil, []byte{1, 2, 3, 4}, false, nil)
}

func replyOptions(handler *server.DHCPHandler, messageType dhcp4.MessageType, clientMAC net.HardwareAddr) dhcp4.Options {
	reply := handler.ServeDHCP(request(messageType, clientMAC), messageType, nil)
	Expect(reply).ToNot(BeNil())
	return reply.ParseOptions()
}

func mustMAC(value string) net.HardwareAddr {
	mac, err := net.ParseMAC(value)
	Expect(err).ToNot(HaveOccurred())
	return mac
}

// createDomain returns a domain of the given total length, built from short
// valid labels so that only the total length limit is exercised.
func createDomain(length int) string {
	const labelWithDot = "aa."
	count := (length - 2) / len(labelWithDot)
	rem := length - count*len(labelWithDot)
	return strings.Repeat(labelWithDot, count) + strings.Repeat("a", rem)
}
