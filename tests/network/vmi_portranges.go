/*
 * This file is part of the kubevirt project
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

package network

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	"kubevirt.io/kubevirt/tests/console"
	"kubevirt.io/kubevirt/tests/decorators"
	"kubevirt.io/kubevirt/tests/framework/kubevirt"
	"kubevirt.io/kubevirt/tests/libkubevirt/config"
	"kubevirt.io/kubevirt/tests/libnet"
	"kubevirt.io/kubevirt/tests/libnet/cloudinit"
	"kubevirt.io/kubevirt/tests/libnet/vmnetserver"
	"kubevirt.io/kubevirt/tests/libvmifact"
	"kubevirt.io/kubevirt/tests/libwait"
	"kubevirt.io/kubevirt/tests/testsuite"
)

var _ = Describe(SIG("VM with port ranges", decorators.PortRanges, Serial, func() {
	var virtClient kubecli.KubevirtClient

	const (
		connectivityTimeoutSeconds = 30
		singleRangeDeniedPort      = 9090
		twoRangesDeniedPort        = 9093
	)

	BeforeEach(func() {
		virtClient = kubevirt.Client()
		config.EnableFeatureGate(featuregate.PortRangesSpec)
	})

	masqueradeVMI := func(ports []v1.Port, ipv4NetworkCIDR string) *v1.VirtualMachineInstance {
		net := v1.DefaultPodNetwork()
		if ipv4NetworkCIDR != "" {
			net.NetworkSource.Pod.VMNetworkCIDR = ipv4NetworkCIDR
		}
		return libvmifact.NewAlpineWithTestTooling(
			libvmi.WithInterface(libvmi.NewInterface(
				v1.DefaultPodNetwork().Name,
				libvmi.WithMasqueradeBinding(),
				libvmi.WithPorts(ports...),
			)),
			libvmi.WithNetwork(net),
		)
	}

	masqueradeVMIWithForward := func(portRanges []v1.PortRange) *v1.VirtualMachineInstance {
		return libvmifact.NewAlpineWithTestTooling(
			libvmi.WithInterface(libvmi.NewInterface(
				v1.DefaultPodNetwork().Name,
				libvmi.WithMasqueradeBinding(),
				libvmi.WithPortRanges(portRanges...),
			)),
			libvmi.WithNetwork(v1.DefaultPodNetwork()),
		)
	}

	verifyPortRangesForwarding := func(
		clientVMI, serverVMI *v1.VirtualMachineInstance,
		ipFamily k8sv1.IPFamily,
		allowedPorts []int,
		deniedPort int,
	) {
		serverIP := libnet.GetVmiPrimaryIPByFamily(serverVMI, ipFamily)

		for _, allowedPort := range allowedPorts {
			By(fmt.Sprintf("Connecting to a forwarded port %d", allowedPort))
			err := console.SafeExpectBatch(clientVMI, createExpectConnectToServer(serverIP, allowedPort, true), connectivityTimeoutSeconds)
			Expect(err).ToNot(HaveOccurred())
		}

		By("Rejecting connection to a port outside the forwarded ports")
		err := console.SafeExpectBatch(clientVMI, createExpectConnectToServer(serverIP, deniedPort, false), connectivityTimeoutSeconds)
		Expect(err).ToNot(HaveOccurred())
	}

	DescribeTable("should only forward the configured port ranges - IPv4", func(
		portRanges []v1.PortRange, allowedPorts []int, deniedPort int,
	) {
		libnet.SkipWhenClusterNotSupportIpv4()

		clientVMI, err := virtClient.VirtualMachineInstance(testsuite.GetTestNamespace(nil)).Create(
			context.Background(), masqueradeVMI([]v1.Port{}, ""), metav1.CreateOptions{},
		)
		Expect(err).ToNot(HaveOccurred())

		serverVMI := masqueradeVMIWithForward(portRanges)
		serverVMI, err = virtClient.VirtualMachineInstance(testsuite.GetTestNamespace(nil)).Create(
			context.Background(), serverVMI, metav1.CreateOptions{},
		)
		Expect(err).ToNot(HaveOccurred())

		clientVMI = libwait.WaitUntilVMIReady(clientVMI, console.LoginToAlpine)
		serverVMI = libwait.WaitUntilVMIReady(serverVMI, console.LoginToAlpine)
		Expect(serverVMI.Status.Interfaces).To(HaveLen(1))
		Expect(serverVMI.Status.Interfaces[0].IPs).NotTo(BeEmpty())

		By("Starting TCP servers on forwarded and non-forwarded ports")
		for _, allowedPort := range allowedPorts {
			vmnetserver.StartTCPServer(serverVMI, allowedPort, console.LoginToAlpine)
		}
		vmnetserver.StartTCPServer(serverVMI, deniedPort, console.LoginToAlpine)

		verifyPortRangesForwarding(clientVMI, serverVMI, k8sv1.IPv4Protocol, allowedPorts, deniedPort)
	},
		Entry("with a single TCP range", []v1.PortRange{{Protocol: "TCP", Start: 8080, End: 8082}}, []int{8081}, singleRangeDeniedPort),
		Entry("with two non-overlapping TCP ranges",
			[]v1.PortRange{{Protocol: "TCP", Start: 8080, End: 8082}, {Protocol: "TCP", Start: 9090, End: 9092}},
			[]int{8081, 9091}, twoRangesDeniedPort),
	)

	It("should only forward the configured port ranges - IPv6", decorators.IPv6, func() {
		libnet.SkipWhenClusterNotSupportIpv6()

		clientVMI, err := newFedoraMasqueradeIPv6VMI(cloudinit.DefaultIPv6CIDR)
		Expect(err).ToNot(HaveOccurred())
		clientVMI, err = virtClient.VirtualMachineInstance(testsuite.GetTestNamespace(nil)).Create(
			context.Background(), clientVMI, metav1.CreateOptions{},
		)
		Expect(err).ToNot(HaveOccurred())

		serverVMI, err := newFedoraMasqueradeIPv6VMI(
			cloudinit.DefaultIPv6CIDR,
			libvmi.WithPortRanges(v1.PortRange{Protocol: "TCP", Start: 8080, End: 8082}),
		)
		Expect(err).ToNot(HaveOccurred())
		serverVMI, err = virtClient.VirtualMachineInstance(testsuite.GetTestNamespace(nil)).Create(
			context.Background(), serverVMI, metav1.CreateOptions{},
		)
		Expect(err).ToNot(HaveOccurred())

		clientVMI = libwait.WaitUntilVMIReady(clientVMI, console.LoginToFedora)
		serverVMI = libwait.WaitUntilVMIReady(serverVMI, console.LoginToFedora)
		Expect(serverVMI.Status.Interfaces).To(HaveLen(1))
		Expect(serverVMI.Status.Interfaces[0].IPs).NotTo(BeEmpty())

		allowedPorts := []int{8081}
		const deniedPort = 9091
		By("Starting HTTP servers on forwarded and non-forwarded ports")
		for _, allowedPort := range allowedPorts {
			vmnetserver.StartPythonHTTPServer(serverVMI, allowedPort)
		}
		vmnetserver.StartPythonHTTPServer(serverVMI, deniedPort)

		verifyPortRangesForwarding(clientVMI, serverVMI, k8sv1.IPv6Protocol, allowedPorts, deniedPort)
	})
}))
