package ssh_test

import (
	"fmt"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"

	"kubevirt.io/kubevirt/pkg/virtctl"
	"kubevirt.io/kubevirt/pkg/virtctl/portforward"
	"kubevirt.io/kubevirt/pkg/virtctl/ssh"
)

var _ = Describe("SSH", func() {
	DescribeTable("ParseTarget", func(arg, targetNamespace, targetName, targetKind, targetUsername, expectedError string) {
		kind, namespace, name, username, err := ssh.ParseTarget(arg)
		Expect(namespace).To(Equal(targetNamespace))
		Expect(name).To(Equal(targetName))
		Expect(kind).To(Equal(targetKind))
		Expect(username).To(Equal(targetUsername))
		if expectedError == "" {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(err).To(MatchError(expectedError))
		}
	},
		Entry("kind vmi with name", "vmi/testvmi", "", "testvmi", "vmi", "", ""),
		Entry("kind vmi with name and namespace", "vmi/testvmi/default", "default", "testvmi", "vmi", "", ""),
		Entry("kind vmi with name and username", "user@vmi/testvmi", "", "testvmi", "vmi", "user", ""),
		Entry("kind vmi with name and namespace and username", "user@vmi/testvmi/default", "default", "testvmi", "vmi", "user", ""),
		Entry("kind vm with name", "vm/testvm", "", "testvm", "vm", "", ""),
		Entry("kind vm with name and namespace", "vm/testvm/default", "default", "testvm", "vm", "", ""),
		Entry("kind vm with name and username", "user@vm/testvm", "", "testvm", "vm", "user", ""),
		Entry("kind vm with name and namespace and username", "user@vm/testvm/default", "default", "testvm", "vm", "user", ""),
		Entry("name with dots and namespace", "vmi/testvmi.with.dots/default", "default", "testvmi.with.dots", "vmi", "", ""),
		Entry("name with dots and namespace and username",
			"user@vmi/testvmi.with.dots/default", "default", "testvmi.with.dots", "vmi", "user", ""),
		Entry("name and namespace with dots", "vmi/testvmi/default.with.dots", "default.with.dots", "testvmi", "vmi", "", ""),
		Entry("name and namespace with dots and username",
			"user@vmi/testvmi/default.with.dots", "default.with.dots", "testvmi", "vmi", "user", ""),
		Entry("name with dots and namespace with dots",
			"vmi/testvmi.with.dots/default.with.dots", "default.with.dots", "testvmi.with.dots", "vmi", "", ""),
		Entry("name with dots and namespace with dots and username",
			"user@vmi/testvmi.with.dots/default.with.dots", "default.with.dots", "testvmi.with.dots", "vmi", "user", ""),
		Entry("kind vmi with name and username containing '@'",
			"user@example.com@vmi/testvmi", "", "testvmi", "vmi", "user@example.com", ""),
		Entry("kind vm with name and namespace and username containing '@'",
			"user@example.com@vm/testvm/default", "default", "testvm", "vm", "user@example.com", ""),
		Entry("no slash", "testvmi", "", "", "", "", "target must contain type and name separated by '/'"),
		Entry("no slash and username", "user@testvmi", "", "", "", "", "target must contain type and name separated by '/'"),
		Entry("empty namespace", "vmi/testvmi/", "", "", "", "", "namespace cannot be empty"),
		Entry("empty namespace and username", "user@vmi/testvmi/", "", "", "", "", "namespace cannot be empty"),
		Entry("more than tree slashes", "vmi/testvmi/default/something", "", "", "", "", "target is not valid with more than two '/'"),
		Entry("more than tree slashes and username",
			"user@vmi/testvmi/default/something", "", "", "", "", "target is not valid with more than two '/'"),
		Entry("invalid type with name", "invalid/testvmi", "", "", "", "", "unsupported resource type 'invalid'"),
		Entry("invalid type with name and username", "user@invalid/testvmi", "", "", "", "", "unsupported resource type 'invalid'"),
		Entry("only valid kind", "vmi/", "", "", "", "", "name cannot be empty"),
		Entry("only valid kind and username", "user@vmi/", "", "", "", "", "name cannot be empty"),
		Entry("empty target", "", "", "", "", "", "expected target after '@'"),
		Entry("only slash", "/", "", "", "", "", "unsupported resource type ''"),
		Entry("two slashes", "//", "", "", "", "", "namespace cannot be empty"),
		Entry("two slashes and username", "user@//", "", "", "", "", "namespace cannot be empty"),
		Entry("only dot", ".", "", "", "", "", "target must contain type and name separated by '/'"),
		Entry("only separators", "/.", "", "", "", "", "unsupported resource type ''"),
		Entry("only separators and at", "@/.", "", "", "", "", "expected username before '@'"),
		Entry("only username", "user@", "", "", "", "", "expected target after '@'"),
		Entry("only at", "@", "", "", "", "", "expected username before '@'"),
		Entry("only at and target", "@vmi/testvmi", "", "", "", "", "expected username before '@'"),
		// Before 1.7 these syntaxes resulted in the last part after a dot being parsed as the namespace.
		// This was changed in 1.7 to not parse as namespace anymore.
		Entry("name with dots", "vmi/testvmi.with.dots", "", "testvmi.with.dots", "vmi", "", ""),
		Entry("name with dots and username", "user@vmi/testvmi.with.dots", "", "testvmi.with.dots", "vmi", "user", ""),
		Entry("kind vmi with name with dot", "vmi/testvmi.default", "", "testvmi.default", "vmi", "", ""),
		Entry("kind vmi with name with dot and username", "user@vmi/testvmi.default", "", "testvmi.default", "vmi", "user", ""),
		Entry("kind vm with name with dot", "vm/testvm.default", "", "testvm.default", "vm", "", ""),
		Entry("kind vm with name with dot and username", "user@vm/testvm.default", "", "testvm.default", "vm", "user", ""),
	)

	DescribeTable("GlobalFlagsFromCmd", func(args []string, expected map[string][]string) {
		root := virtctl.NewVirtctlCommand()
		sshCmd, _, err := root.Find([]string{"ssh"})
		Expect(err).ToNot(HaveOccurred())
		var flags map[string][]string
		sshCmd.RunE = func(cmd *cobra.Command, _ []string) error {
			flags = ssh.GlobalFlagsFromCmd(cmd)
			return nil
		}
		root.SetArgs(append(args, "vmi/test"))
		Expect(root.Execute()).To(Succeed())
		Expect(flags).To(Equal(expected))
	},
		Entry("omits unset flags", []string{"ssh"}, map[string][]string{}),
		Entry("omits local flags", []string{"ssh", "--username=user", "--vsock"}, map[string][]string{}),
		Entry("flag before subcommand", []string{"--context=selected", "ssh"}, map[string][]string{"context": {"selected"}}),
		Entry("flag after subcommand", []string{"ssh", "--kubeconfig=config"}, map[string][]string{"kubeconfig": {"config"}}),
		Entry("impersonation", []string{"ssh", "--as=test-user"}, map[string][]string{"as": {"test-user"}}),
		Entry("empty value", []string{"ssh", "--token="}, map[string][]string{"token": {""}}),
		Entry("boolean", []string{"ssh", "--insecure-skip-tls-verify"}, map[string][]string{"insecure-skip-tls-verify": {"true"}}),
		Entry("explicit false", []string{"--insecure-skip-tls-verify=false", "ssh"}, map[string][]string{"insecure-skip-tls-verify": {"false"}}),
		Entry("string array", []string{"ssh", "--as-group=one,two", "--as-group=three"}, map[string][]string{"as-group": {"one,two", "three"}}),
	)

	Context("Wrapped SSH", func() {
		const (
			fakeKind      = "fake-kind"
			fakeNamespace = "fake-ns"
			fakeName      = "fake-name"
		)

		DescribeTable("BuildSSHTarget", func(opts ssh.SSHOptions, expected string) {
			c := ssh.NewSSH(&opts)
			sshTarget := c.BuildSSHTarget(fakeKind, fakeNamespace, fakeName)
			Expect(sshTarget[0]).To(Equal(expected))
		},
			Entry("with SSH username", ssh.SSHOptions{SSHUsername: "testuser"}, "testuser@fake-kind.fake-name.fake-ns"),
			Entry("without SSH username", ssh.SSHOptions{}, "fake-kind.fake-name.fake-ns"),
		)

		const commandSSH = "ssh"
		DescribeTable("LocalClientCmd",
			func(kind string, opts ssh.SSHOptions, expectedProxyCmd string, globalFlags map[string][]string, expectedPayload string) {
				// A stale payload inherited from the environment must always be replaced.
				GinkgoT().Setenv(portforward.ProxyFlagsEnv, `{"token":["stale"]}`)
				c := ssh.NewSSH(&opts)
				clientArgs := c.BuildSSHTarget(kind, fakeNamespace, fakeName)
				cmd := ssh.LocalClientCmd(commandSSH, ssh.LocalClientCmdOptions{
					Kind:        kind,
					Namespace:   fakeNamespace,
					Name:        fakeName,
					SSHOptions:  &opts,
					ClientArgs:  clientArgs,
					GlobalFlags: globalFlags,
				})
				Expect(cmd).ToNot(BeNil())
				Expect(cmd.Args).To(HaveExactElements(commandSSH, "-o", expectedProxyCmd, clientArgs[0]))
				var payloadEnv []string
				Expect(cmd.Env).To(ContainElement(HavePrefix(portforward.ProxyFlagsEnv+"="), &payloadEnv))
				Expect(payloadEnv).To(HaveExactElements(portforward.ProxyFlagsEnv + "=" + expectedPayload))
			},
			Entry("with global flags",
				fakeKind, ssh.SSHOptions{SSHPort: 12345},
				fmt.Sprintf("ProxyCommand=%s port-forward --stdio=true %s/%s/%s %d",
					os.Args[0], fakeKind, fakeName, fakeNamespace, 12345),
				map[string][]string{"context": {"selected"}, "as": {"test-user"}},
				`{"as":["test-user"],"context":["selected"]}`),
			Entry("without vsock",
				fakeKind, ssh.SSHOptions{SSHPort: 12345},
				fmt.Sprintf("ProxyCommand=%s port-forward --stdio=true %s/%s/%s %d",
					os.Args[0], fakeKind, fakeName, fakeNamespace, 12345), map[string][]string{}, "{}"),
			Entry("with vsock and vmi kind",
				"vmi", ssh.SSHOptions{SSHPort: 12345, UseVsock: true},
				fmt.Sprintf("ProxyCommand=%s port-forward --stdio=true --vsock --vsock-tls=false vmi/%s/%s %d",
					os.Args[0], fakeName, fakeNamespace, 12345), map[string][]string{}, "{}"),
			Entry("with vsock and vm kind",
				"vm", ssh.SSHOptions{SSHPort: 12345, UseVsock: true},
				fmt.Sprintf("ProxyCommand=%s port-forward --stdio=true --vsock --vsock-tls=false vm/%s/%s %d",
					os.Args[0], fakeName, fakeNamespace, 12345), map[string][]string{}, "{}"),
		)
	})
})
