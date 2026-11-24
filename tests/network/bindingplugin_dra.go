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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	libvmici "kubevirt.io/kubevirt/pkg/libvmi/cloudinit"
	netcloudinit "kubevirt.io/kubevirt/tests/libnet/cloudinit"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/network/vmispec"

	"kubevirt.io/kubevirt/tests/console"
	"kubevirt.io/kubevirt/tests/decorators"
	"kubevirt.io/kubevirt/tests/framework/kubevirt"
	"kubevirt.io/kubevirt/tests/framework/matcher"
	"kubevirt.io/kubevirt/tests/libkubevirt/config"
	"kubevirt.io/kubevirt/tests/libmigration"
	"kubevirt.io/kubevirt/tests/libnet"
	"kubevirt.io/kubevirt/tests/libnet/vmnetserver"
	"kubevirt.io/kubevirt/tests/libregistry"
	"kubevirt.io/kubevirt/tests/libvmifact"
	"kubevirt.io/kubevirt/tests/testsuite"
)

var _ = Describe(SIG("VM with DRA network binding plugin", decorators.NetCustomBindingPlugins, decorators.DRANetwork,
	decorators.OncePerOrderedCleanup, Serial, Ordered, func() {
		const (
			bindingName               = "dra-binding"
			draNetworkName            = "dranet"
			multusNetworkName         = "multus-br"
			bridgeNADName             = "br2-nad"
			bridgeNameOnNode          = "br2"
			staticServerIP            = "10.1.1.10"
			staticClientIP            = "10.1.1.20"
			staticIPSubnet            = "/24"
			resourceClaimTemplateName = "dra-net-claim-template"
			resourceClaimName         = "dra-net-claim"
			requestName               = "netdev"
			draPort                   = 5201
		)

		var (
			serverVM, clientVM *v1.VirtualMachine
			clientVMI          *v1.VirtualMachineInstance
			serverIP           string
		)

		newDRAVMI := func(ip string) *v1.VirtualMachineInstance {
			mac := libnet.GenerateRandomMac()
			networkData := netcloudinit.CreateNetworkDataWithStaticIPsByMac("multus", mac.String(), ip)

			return libvmifact.NewAlpineWithTestTooling(
				libvmi.WithInterface(libvmi.NewInterface(v1.DefaultPodNetwork().Name, libvmi.WithMasqueradeBinding())),
				libvmi.WithInterface(libvmi.NewInterface(multusNetworkName, libvmi.WithBridgeBinding(), libvmi.WithMac(mac.String()))),
				libvmi.WithInterface(libvmi.NewInterface(draNetworkName, libvmi.WithBindingPlugin(v1.PluginBinding{Name: bindingName}))),
				libvmi.WithNetwork(v1.DefaultPodNetwork()),
				libvmi.WithNetwork(libvmi.MultusNetwork(multusNetworkName, bridgeNADName)),
				libvmi.WithNetwork(libvmi.DRANetwork(draNetworkName, resourceClaimName, requestName)),
				libvmi.WithResourceClaim(v1.VirtualMachineInstanceResourceClaim{
					Name:                      resourceClaimName,
					ResourceClaimTemplateName: new(resourceClaimTemplateName),
				}),
				libvmi.WithCloudInitNoCloud(libvmici.WithNoCloudNetworkData(networkData)),
			)
		}

		BeforeAll(func() {
			sidecarImage := libregistry.GetUtilityImageFromRegistry("test-network-vhostuser-dra-binding")
			err := config.RegisterKubevirtConfigChange(
				config.WithNetBindingPluginIfNotPresent(bindingName, v1.InterfaceBindingPlugin{
					SidecarImage: sidecarImage,
				}),
			)
			Expect(err).NotTo(HaveOccurred())
		})

		BeforeAll(func() {
			const deviceClassName = "vhostuser.net.kubevirt.io"
			resourceClaimTemplate := newResourceClaimTemplate(resourceClaimTemplateName, requestName, deviceClassName)
			_, err := kubevirt.Client().ResourceV1().ResourceClaimTemplates(testsuite.GetTestNamespace(nil)).Create(
				context.Background(),
				&resourceClaimTemplate,
				metav1.CreateOptions{},
			)
			Expect(err).NotTo(HaveOccurred())

			netAttachDef := libnet.NewBridgeNetAttachDef(bridgeNADName, bridgeNameOnNode)
			_, err = libnet.CreateNetAttachDef(context.Background(), testsuite.GetTestNamespace(nil), netAttachDef)
			Expect(err).NotTo(HaveOccurred())
		})

		BeforeAll(func() {
			serverVMI := newDRAVMI(staticServerIP + staticIPSubnet)
			clientVMI = newDRAVMI(staticClientIP + staticIPSubnet)

			var err error
			serverVM = libvmi.NewVirtualMachine(serverVMI, libvmi.WithRunStrategy(v1.RunStrategyAlways))
			serverVM, err = kubevirt.Client().VirtualMachine(testsuite.GetTestNamespace(nil)).
				Create(context.Background(), serverVM, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			clientVM = libvmi.NewVirtualMachine(clientVMI, libvmi.WithRunStrategy(v1.RunStrategyAlways))
			clientVM, err = kubevirt.Client().VirtualMachine(testsuite.GetTestNamespace(nil)).
				Create(context.Background(), clientVM, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			By("Waiting for the guest agent to connect on both VMs")
			Eventually(matcher.ThisVM(serverVM)).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).
				Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))
			Eventually(matcher.ThisVM(clientVM)).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).
				Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceAgentConnected))

			clientVMI, err = kubevirt.Client().VirtualMachineInstance(clientVM.Namespace).
				Get(context.Background(), clientVM.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(console.LoginToAlpine(clientVMI)).To(Succeed())

			serverVMI, err = kubevirt.Client().VirtualMachineInstance(serverVM.Namespace).
				Get(context.Background(), serverVM.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(console.LoginToAlpine(serverVMI)).To(Succeed())

			for _, vmi := range []*v1.VirtualMachineInstance{clientVMI, serverVMI} {
				Eventually(acquireDHCPLease).WithArguments(vmi, draNetworkName).
					WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			}

			Eventually(func(g Gomega) {
				serverVMI, err = kubevirt.Client().VirtualMachineInstance(serverVM.Namespace).
					Get(context.Background(), serverVM.Name, metav1.GetOptions{})
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(serverVMI.Status.Interfaces).To(ConsistOf(
					SatisfyAll(
						HaveField("Name", draNetworkName),
						HaveField("IPs", Not(BeEmpty())),
						HaveField("InfoSource", And(
							ContainSubstring(vmispec.InfoSourceDomain),
							ContainSubstring(vmispec.InfoSourceGuestAgent),
							ContainSubstring(vmispec.InfoSourcePodStatus),
						)),
					),
					SatisfyAll(
						HaveField("Name", multusNetworkName),
						HaveField("InfoSource", ContainSubstring(vmispec.InfoSourceMultusStatus)),
						HaveField("IPs", ContainElement(staticServerIP)),
					),
					HaveField("Name", v1.DefaultPodNetwork().Name),
				))
			}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			serverIP = vmispec.LookupInterfaceStatusByName(serverVMI.Status.Interfaces, draNetworkName).IPs[0]

			By("Starting a TCP server on the server VM")
			vmnetserver.StartTCPServer(serverVMI, draPort, console.LoginToAlpine)
		})

		It("should communicate over TCP with another DRA based VM", func() {
			Eventually(connectClientToServer).WithArguments(clientVMI, serverIP, draPort).
				WithTimeout(30 * time.Second).WithPolling(5 * time.Second).
				Should(Succeed())
		})

		It("should communicate over the secondary multus network", func() {
			Expect(libnet.PingFromVMConsole(clientVMI, staticServerIP)).To(Succeed())
		})

		It("should retain network connectivity after client migration", func() {
			migration := libmigration.New(clientVMI.Name, clientVMI.Namespace)
			libmigration.RunMigrationAndExpectToCompleteWithDefaultTimeout(kubevirt.Client(), migration)

			Eventually(connectClientToServer).WithArguments(clientVMI, serverIP, draPort).
				WithTimeout(30 * time.Second).WithPolling(5 * time.Second).
				Should(Succeed())
		})
	}))

func newResourceClaimTemplate(templateName, requestName, deviceClassName string) resourcev1.ResourceClaimTemplate {
	return resourcev1.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name: templateName,
		},
		Spec: resourcev1.ResourceClaimTemplateSpec{
			Spec: resourcev1.ResourceClaimSpec{
				Devices: resourcev1.DeviceClaim{
					Requests: []resourcev1.DeviceRequest{{
						Name: requestName,
						Exactly: &resourcev1.ExactDeviceRequest{
							DeviceClassName: deviceClassName,
						},
					}},
				},
			},
		},
	}
}

func connectClientToServer(vmi *v1.VirtualMachineInstance, targetHost string, targetPort int) error {
	return console.RunCommand(vmi,
		fmt.Sprintf("echo test | nc %s %d -i 1 -w 1 1> /dev/null", targetHost, targetPort),
		15*time.Second)
}

func acquireDHCPLease(vmi *v1.VirtualMachineInstance, networkName string) error {
	vmi, err := kubevirt.Client().VirtualMachineInstance(vmi.Namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}

	ifaceStatus := vmispec.LookupInterfaceStatusByName(vmi.Status.Interfaces, networkName)
	if ifaceStatus == nil {
		return fmt.Errorf("interface status of network %q not found", networkName)
	}
	if ifaceStatus.InterfaceName == "" {
		return fmt.Errorf("guest interface name of network %q not reported yet", networkName)
	}

	ifaceName := ifaceStatus.InterfaceName
	return console.RunCommand(vmi,
		fmt.Sprintf("ip link set %s up && udhcpc -i %s -n -q >/dev/null 2>&1", ifaceName, ifaceName),
		30*time.Second)
}
