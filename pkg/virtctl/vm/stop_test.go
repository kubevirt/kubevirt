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

var _ = Describe("Stop command", func() {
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
		cmd := testing.NewRepeatableVirtctlCommand("stop")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("expected at least one VirtualMachine name, --selector or --all"))
	})

	It("should fail when VirtualMachine names and --selector are combined", func() {
		cmd := testing.NewRepeatableVirtctlCommand("stop", vmName, "--selector", "app=myapp")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("cannot use --selector together with VirtualMachine names"))
	})

	It("should stop multiple virtual machines", func() {
		otherName := "testvm2"

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().Stop(context.Background(), vmName, &v1.StopOptions{DryRun: nil}).Return(nil).Times(1)
		vmInterface.EXPECT().Stop(context.Background(), otherName, &v1.StopOptions{DryRun: nil}).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("stop", vmName, otherName)
		Expect(cmd()).To(Succeed())
	})

	It("should stop all virtual machines matching a label selector", func() {
		vmA := kubecli.NewMinimalVM("vm-a")
		vmB := kubecli.NewMinimalVM("vm-b")
		vmList := &v1.VirtualMachineList{Items: []v1.VirtualMachine{*vmA, *vmB}}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{LabelSelector: "app=myapp"}).Return(vmList, nil).Times(1)
		gomock.InOrder(
			vmInterface.EXPECT().Stop(context.Background(), "vm-a", &v1.StopOptions{DryRun: nil}).Return(nil).Times(1),
			vmInterface.EXPECT().Stop(context.Background(), "vm-b", &v1.StopOptions{DryRun: nil}).Return(nil).Times(1),
		)

		cmd := testing.NewRepeatableVirtctlCommand("stop", "--selector", "app=myapp")
		Expect(cmd()).To(Succeed())
	})

	It("should stop all virtual machines matching a label selector using the -l short form", func() {
		vmA := kubecli.NewMinimalVM("vm-a")
		vmList := &v1.VirtualMachineList{Items: []v1.VirtualMachine{*vmA}}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{LabelSelector: "app=myapp"}).Return(vmList, nil).Times(1)
		vmInterface.EXPECT().Stop(context.Background(), "vm-a", &v1.StopOptions{DryRun: nil}).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("stop", "-l", "app=myapp")
		Expect(cmd()).To(Succeed())
	})

	It("should fail when the label selector matches no virtual machine", func() {
		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{LabelSelector: "app=nomatch"}).Return(&v1.VirtualMachineList{}, nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("stop", "--selector", "app=nomatch")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError(fmt.Sprintf(`no VirtualMachine in namespace %q matches selector %q`, k8smetav1.NamespaceDefault, "app=nomatch")))
	})

	It("should fail when --all finds no virtual machine", func() {
		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{}).Return(&v1.VirtualMachineList{}, nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("stop", "--all")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError(fmt.Sprintf(`found no VirtualMachine in namespace %q`, k8smetav1.NamespaceDefault)))
	})

	It("should fail when --all and --selector are combined", func() {
		cmd := testing.NewRepeatableVirtctlCommand("stop", "--all", "--selector", "app=myapp")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("cannot use --all together with --selector"))
	})

	It("should fail when --all and VirtualMachine names are combined", func() {
		cmd := testing.NewRepeatableVirtctlCommand("stop", "--all", vmName)
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("cannot use --all together with VirtualMachine names"))
	})

	It("should reject an explicitly empty label selector instead of acting on every virtual machine", func() {
		cmd := testing.NewRepeatableVirtctlCommand("stop", "--selector", "")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("--selector must not be empty; use --all to act on every VirtualMachine in the namespace"))
	})

	It("should stop every virtual machine in the namespace with --all", func() {
		vmA := kubecli.NewMinimalVM("vm-a")
		vmB := kubecli.NewMinimalVM("vm-b")
		vmList := &v1.VirtualMachineList{Items: []v1.VirtualMachine{*vmA, *vmB}}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{}).Return(vmList, nil).Times(1)
		gomock.InOrder(
			vmInterface.EXPECT().Stop(context.Background(), "vm-a", &v1.StopOptions{DryRun: nil}).Return(nil).Times(1),
			vmInterface.EXPECT().Stop(context.Background(), "vm-b", &v1.StopOptions{DryRun: nil}).Return(nil).Times(1),
		)

		cmd := testing.NewRepeatableVirtctlCommand("stop", "--all")
		Expect(cmd()).To(Succeed())
	})

	It("should keep going after a failed virtual machine and report every failure", func() {
		const failing = "vm-a"
		const healthy = "vm-b"

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		gomock.InOrder(
			vmInterface.EXPECT().Stop(context.Background(), failing, &v1.StopOptions{DryRun: nil}).Return(fmt.Errorf("VM is not running")).Times(1),
			vmInterface.EXPECT().Stop(context.Background(), healthy, &v1.StopOptions{DryRun: nil}).Return(nil).Times(1),
		)

		cmd := testing.NewRepeatableVirtctlCommandWithOutAndErr("stop", failing, healthy)
		_, errOut, err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("1 of 2 VirtualMachines failed to stop"))
		Expect(string(errOut)).To(ContainSubstring("failed to stop VirtualMachine vm-a: VM is not running"))
	})

	It("with dry-run parameter should not stop VM", func() {
		vm := kubecli.NewMinimalVM(vmName)
		vm.Spec.Running = new(true)

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().Stop(context.Background(), vm.Name, &v1.StopOptions{DryRun: []string{k8smetav1.DryRunAll}}).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("stop", vmName, "--dry-run")
		Expect(cmd()).To(Succeed())
	})

	It("should force stop vm", func() {
		vm := kubecli.NewMinimalVM(vmName)

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		gracePeriod := int64(0)
		stopOptions := v1.StopOptions{
			GracePeriod: &gracePeriod,
			DryRun:      nil,
		}
		vmInterface.EXPECT().Stop(context.Background(), vm.Name, &stopOptions).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("stop", vmName, "--force", "--grace-period=0")
		Expect(cmd()).To(Succeed())
	})

	It("should mention force in the error when a force stop fails", func() {
		gracePeriod := int64(0)
		stopOptions := v1.StopOptions{
			GracePeriod: &gracePeriod,
			DryRun:      nil,
		}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().Stop(context.Background(), vmName, &stopOptions).
			Return(fmt.Errorf("boom")).Times(1)

		cmd := testing.NewRepeatableVirtctlCommandWithOutAndErr("stop", vmName, "--force", "--grace-period=0")
		_, errOut, err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("1 of 1 VirtualMachines failed to force stop"))
		Expect(string(errOut)).To(ContainSubstring("failed to force stop VirtualMachine testvm: boom"))
	})

	DescribeTable("should patch VM", func(modifyFn func(vm *v1.VirtualMachine), args ...string) {
		vm := kubecli.NewMinimalVM(vmName)
		modifyFn(vm)

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().Stop(context.Background(), vm.Name, &v1.StopOptions{DryRun: nil}).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand(args...)
		Expect(cmd()).To(Succeed())
	},
		Entry("with spec:runStrategy:always",
			func(vm *v1.VirtualMachine) {
				runStrategy := v1.RunStrategyAlways
				vm.Spec.RunStrategy = &runStrategy
			},
			"stop", vmName),
		Entry("with spec:runStrategy:halted when it's false already",
			func(vm *v1.VirtualMachine) {
				runStrategy := v1.RunStrategyHalted
				vm.Spec.RunStrategy = &runStrategy
			},
			"stop", vmName),
		Entry("with spec:running:false",
			func(vm *v1.VirtualMachine) {
				vm.Spec.Running = new(true)
			},
			"stop", vmName),
		Entry("with spec:running:false when it's false already",
			func(vm *v1.VirtualMachine) {
				vm.Spec.Running = new(false)
			},
			"stop", vmName),
	)
})
