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

package portforward_test

import (
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"k8s.io/client-go/tools/clientcmd"

	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/virtctl/portforward"
)

var _ = Describe("Port forward proxy flags", func() {
	var (
		vmiInterface *kubecli.MockVirtualMachineInstanceInterface
		clientConfig clientcmd.ClientConfig
	)

	BeforeEach(func() {
		ctrl := gomock.NewController(GinkgoT())
		kubecli.MockKubevirtClientInstance = kubecli.NewMockKubevirtClient(ctrl)
		vmiInterface = kubecli.NewMockVirtualMachineInstanceInterface(ctrl)
		origGetClient := kubecli.GetKubevirtClientFromClientConfig
		kubecli.GetKubevirtClientFromClientConfig = func(cfg clientcmd.ClientConfig) (kubecli.KubevirtClient, error) {
			clientConfig = cfg
			return kubecli.MockKubevirtClientInstance, nil
		}
		DeferCleanup(func() { kubecli.GetKubevirtClientFromClientConfig = origGetClient })
	})

	expectUnset := func() {
		_, present := os.LookupEnv(portforward.ProxyFlagsEnv)
		Expect(present).To(BeFalse())
	}

	It("should apply flags before loading the client config", func() {
		GinkgoT().Setenv(portforward.ProxyFlagsEnv, `{"server":["https://transported.example"],"namespace":["transported"],`+
			`"token":["example"],"as":["test-user"],"as-group":["one,two","three"]}`)
		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachineInstance("transported").Return(vmiInterface)
		vmiInterface.EXPECT().VSOCK("testvmi", gomock.Any()).Return(&fakeVsockStreamer{}, nil)

		Expect(vsockPortForwardCommand("vmi/testvmi", "22")()).To(Succeed())
		expectUnset()

		restConfig, err := clientConfig.ClientConfig()
		Expect(err).ToNot(HaveOccurred())
		Expect(restConfig.Host).To(Equal("https://transported.example"))
		Expect(restConfig.BearerToken).To(Equal("example"))
		Expect(restConfig.Impersonate.UserName).To(Equal("test-user"))
		Expect(restConfig.Impersonate.Groups).To(HaveExactElements("one,two", "three"))
	})

	It("should not override explicitly set flags", func() {
		GinkgoT().Setenv(portforward.ProxyFlagsEnv, `{"namespace":["transported"],"as":["test-user"]}`)
		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachineInstance("explicit").Return(vmiInterface)
		vmiInterface.EXPECT().VSOCK("testvmi", gomock.Any()).Return(&fakeVsockStreamer{}, nil)

		Expect(vsockPortForwardCommand("vmi/testvmi", "22", "--namespace=explicit")()).To(Succeed())
		expectUnset()

		restConfig, err := clientConfig.ClientConfig()
		Expect(err).ToNot(HaveOccurred())
		Expect(restConfig.Impersonate.UserName).To(Equal("test-user"))
	})

	It("should not expose values in errors", func() {
		const value = "dummy-sensitive-value"
		GinkgoT().Setenv(portforward.ProxyFlagsEnv, `{"insecure-skip-tls-verify":["`+value+`"]}`)
		err := vsockPortForwardCommand("vmi/testvmi", "22")()
		Expect(err).To(MatchError(ContainSubstring("invalid value for --insecure-skip-tls-verify")))
		Expect(err).ToNot(MatchError(ContainSubstring(value)))
		expectUnset()
	})

	DescribeTable("should reject and unset invalid payloads", func(raw string) {
		GinkgoT().Setenv(portforward.ProxyFlagsEnv, raw)
		Expect(vsockPortForwardCommand("vmi/testvmi", "22")()).To(MatchError(ContainSubstring(portforward.ProxyFlagsEnv)))
		expectUnset()
	},
		Entry("empty", ``),
		Entry("array", `["--context=x"]`),
		Entry("non-string value", `{"context":[1]}`),
	)

	It("should reject unknown flags", func() {
		GinkgoT().Setenv(portforward.ProxyFlagsEnv, `{"unknown":["x"]}`)
		Expect(vsockPortForwardCommand("vmi/testvmi", "22")()).To(MatchError(ContainSubstring("unknown flag --unknown")))
		expectUnset()
	})
})
