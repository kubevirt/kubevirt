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

package vm_test

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	k8smetav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/virtctl/testing"
)

var _ = Describe("Restart command", func() {
	var vmInterface *kubecli.MockVirtualMachineInterface
	var ctrl *gomock.Controller
	const vmName = "testvm"

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		kubecli.GetKubevirtClientFromClientConfig = kubecli.GetMockKubevirtClientFromClientConfig
		kubecli.MockKubevirtClientInstance = kubecli.NewMockKubevirtClient(ctrl)
		vmInterface = kubecli.NewMockVirtualMachineInterface(ctrl)
	})

	It("should fail with missing input parameters", func() {
		cmd := testing.NewRepeatableVirtctlCommand("restart")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("expected at least one VirtualMachine name, --selector or --all"))
	})

	It("should fail when VirtualMachine names and --selector are combined", func() {
		cmd := testing.NewRepeatableVirtctlCommand("restart", vmName, "--selector", "app=myapp")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("cannot use --selector together with VirtualMachine names"))
	})

	It("should restart multiple virtual machines", func() {
		otherName := "testvm2"

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().Restart(context.Background(), vmName, &v1.RestartOptions{DryRun: nil}).Return(nil).Times(1)
		vmInterface.EXPECT().Restart(context.Background(), otherName, &v1.RestartOptions{DryRun: nil}).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("restart", vmName, otherName)
		Expect(cmd()).To(Succeed())
	})

	It("should restart all virtual machines matching a label selector", func() {
		vmA := kubecli.NewMinimalVM("vm-a")
		vmB := kubecli.NewMinimalVM("vm-b")
		vmList := &v1.VirtualMachineList{Items: []v1.VirtualMachine{*vmA, *vmB}}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{LabelSelector: "app=myapp"}).Return(vmList, nil).Times(1)
		gomock.InOrder(
			vmInterface.EXPECT().Restart(context.Background(), "vm-a", &v1.RestartOptions{DryRun: nil}).Return(nil).Times(1),
			vmInterface.EXPECT().Restart(context.Background(), "vm-b", &v1.RestartOptions{DryRun: nil}).Return(nil).Times(1),
		)

		cmd := testing.NewRepeatableVirtctlCommand("restart", "--selector", "app=myapp")
		Expect(cmd()).To(Succeed())
	})

	It("should restart all virtual machines matching a label selector using the -l short form", func() {
		vmA := kubecli.NewMinimalVM("vm-a")
		vmList := &v1.VirtualMachineList{Items: []v1.VirtualMachine{*vmA}}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{LabelSelector: "app=myapp"}).Return(vmList, nil).Times(1)
		vmInterface.EXPECT().Restart(context.Background(), "vm-a", &v1.RestartOptions{DryRun: nil}).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("restart", "-l", "app=myapp")
		Expect(cmd()).To(Succeed())
	})

	It("should fail when the label selector matches no virtual machine", func() {
		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{LabelSelector: "app=nomatch"}).Return(&v1.VirtualMachineList{}, nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("restart", "--selector", "app=nomatch")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError(fmt.Sprintf(`no VirtualMachine in namespace %q matches selector %q`, k8smetav1.NamespaceDefault, "app=nomatch")))
	})

	It("should fail when --all finds no virtual machine", func() {
		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{}).Return(&v1.VirtualMachineList{}, nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("restart", "--all")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError(fmt.Sprintf(`found no VirtualMachine in namespace %q`, k8smetav1.NamespaceDefault)))
	})

	It("should fail when --all and --selector are combined", func() {
		cmd := testing.NewRepeatableVirtctlCommand("restart", "--all", "--selector", "app=myapp")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("cannot use --all together with --selector"))
	})

	It("should fail when --all and VirtualMachine names are combined", func() {
		cmd := testing.NewRepeatableVirtctlCommand("restart", "--all", vmName)
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("cannot use --all together with VirtualMachine names"))
	})

	It("should reject an explicitly empty label selector instead of acting on every virtual machine", func() {
		cmd := testing.NewRepeatableVirtctlCommand("restart", "--selector", "")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("--selector must not be empty; use --all to act on every VirtualMachine in the namespace"))
	})

	It("should restart every virtual machine in the namespace with --all", func() {
		vmA := kubecli.NewMinimalVM("vm-a")
		vmB := kubecli.NewMinimalVM("vm-b")
		vmList := &v1.VirtualMachineList{Items: []v1.VirtualMachine{*vmA, *vmB}}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{}).Return(vmList, nil).Times(1)
		gomock.InOrder(
			vmInterface.EXPECT().Restart(context.Background(), "vm-a", &v1.RestartOptions{DryRun: nil}).Return(nil).Times(1),
			vmInterface.EXPECT().Restart(context.Background(), "vm-b", &v1.RestartOptions{DryRun: nil}).Return(nil).Times(1),
		)

		cmd := testing.NewRepeatableVirtctlCommand("restart", "--all")
		Expect(cmd()).To(Succeed())
	})

	It("should restart the healthy virtual machines even when the first selected one fails", func() {
		// Replays the failing cluster case: the unusable VirtualMachine is listed
		// first, so aborting on the first error means acting on nothing.
		halted := kubecli.NewMinimalVM("d-a")
		healthy := kubecli.NewMinimalVM("d-b")
		vmList := &v1.VirtualMachineList{Items: []v1.VirtualMachine{*halted, *healthy}}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{LabelSelector: "case=d1"}).Return(vmList, nil).Times(1)
		gomock.InOrder(
			vmInterface.EXPECT().Restart(context.Background(), "d-a", &v1.RestartOptions{DryRun: nil}).
				Return(fmt.Errorf(`Operation cannot be fulfilled on virtualmachine.kubevirt.io "d-a": RunStategy Halted does not support manual restart requests`)).Times(1),
			vmInterface.EXPECT().Restart(context.Background(), "d-b", &v1.RestartOptions{DryRun: nil}).Return(nil).Times(1),
		)

		cmd := testing.NewRepeatableVirtctlCommandWithOutAndErr("restart", "--selector", "case=d1")
		_, errOut, err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("1 of 2 VirtualMachines failed to restart"))
		Expect(string(errOut)).To(ContainSubstring("failed to restart VirtualMachine d-a: Operation cannot be fulfilled"))
	})

	DescribeTable("test", func(restartOptions v1.RestartOptions, runStrategy bool, running bool, args ...string) {
		vm := kubecli.NewMinimalVM(vmName)
		runStrategyManual := v1.RunStrategyManual

		if runStrategy {
			vm.Spec.RunStrategy = &runStrategyManual
		}

		if running {
			vm.Spec.Running = &running
		}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().Restart(context.Background(), vm.Name, &restartOptions).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand(args...)
		Expect(cmd()).To(Succeed())
	},
		Entry("should restart vm", v1.RestartOptions{DryRun: nil}, false, false, "restart", vmName),
		Entry("should restart a vm with runStrategy:manual", v1.RestartOptions{DryRun: nil}, true, false, "restart", vmName),
		Entry("with dry-run parameter should not restart VM", v1.RestartOptions{DryRun: []string{k8smetav1.DryRunAll}}, false, true, "restart", vmName, "--dry-run"),
	)

	It("should force restart vm", func() {
		vm := kubecli.NewMinimalVM(vmName)

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		gracePeriod := int64(0)
		restartOptions := v1.RestartOptions{
			GracePeriodSeconds: &gracePeriod,
			DryRun:             nil,
		}
		vmInterface.EXPECT().Restart(context.Background(), vm.Name, &restartOptions).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("restart", vmName, "--force", "--grace-period=0")
		Expect(cmd()).To(Succeed())
	})

	It("should mention force in the error when a force restart fails", func() {
		gracePeriod := int64(0)
		restartOptions := v1.RestartOptions{
			GracePeriodSeconds: &gracePeriod,
			DryRun:             nil,
		}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().Restart(context.Background(), vmName, &restartOptions).
			Return(fmt.Errorf("boom")).Times(1)

		cmd := testing.NewRepeatableVirtctlCommandWithOutAndErr("restart", vmName, "--force", "--grace-period=0")
		_, errOut, err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("1 of 1 VirtualMachines failed to force restart"))
		Expect(string(errOut)).To(ContainSubstring("failed to force restart VirtualMachine testvm: boom"))
	})
})
