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

var _ = Describe("Start command", func() {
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
		cmd := testing.NewRepeatableVirtctlCommand("start")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("expected at least one VirtualMachine name, --selector or --all"))
	})

	It("should fail when VirtualMachine names and --selector are combined", func() {
		cmd := testing.NewRepeatableVirtctlCommand("start", vmName, "--selector", "app=myapp")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("cannot use --selector together with VirtualMachine names"))
	})

	It("should start multiple virtual machines", func() {
		otherName := "testvm2"

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().Start(context.Background(), vmName, &v1.StartOptions{Paused: false, DryRun: nil}).Return(nil).Times(1)
		vmInterface.EXPECT().Start(context.Background(), otherName, &v1.StartOptions{Paused: false, DryRun: nil}).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("start", vmName, otherName)
		Expect(cmd()).To(Succeed())
	})

	It("should start all virtual machines matching a label selector", func() {
		vmA := kubecli.NewMinimalVM("vm-a")
		vmB := kubecli.NewMinimalVM("vm-b")
		vmList := &v1.VirtualMachineList{Items: []v1.VirtualMachine{*vmA, *vmB}}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{LabelSelector: "app=myapp"}).Return(vmList, nil).Times(1)
		gomock.InOrder(
			vmInterface.EXPECT().Start(context.Background(), "vm-a", &v1.StartOptions{Paused: false, DryRun: nil}).Return(nil).Times(1),
			vmInterface.EXPECT().Start(context.Background(), "vm-b", &v1.StartOptions{Paused: false, DryRun: nil}).Return(nil).Times(1),
		)

		cmd := testing.NewRepeatableVirtctlCommand("start", "--selector", "app=myapp")
		Expect(cmd()).To(Succeed())
	})

	It("should start all virtual machines matching a label selector using the -l short form", func() {
		vmA := kubecli.NewMinimalVM("vm-a")
		vmList := &v1.VirtualMachineList{Items: []v1.VirtualMachine{*vmA}}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{LabelSelector: "app=myapp"}).Return(vmList, nil).Times(1)
		vmInterface.EXPECT().Start(context.Background(), "vm-a", &v1.StartOptions{Paused: false, DryRun: nil}).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("start", "-l", "app=myapp")
		Expect(cmd()).To(Succeed())
	})

	It("should fail when the label selector matches no virtual machine", func() {
		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{LabelSelector: "app=nomatch"}).Return(&v1.VirtualMachineList{}, nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("start", "--selector", "app=nomatch")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError(fmt.Sprintf(`no VirtualMachine in namespace %q matches selector %q`, k8smetav1.NamespaceDefault, "app=nomatch")))
	})

	It("should fail when --all finds no virtual machine", func() {
		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{}).Return(&v1.VirtualMachineList{}, nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("start", "--all")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError(fmt.Sprintf(`found no VirtualMachine in namespace %q`, k8smetav1.NamespaceDefault)))
	})

	It("should fail when --all and --selector are combined", func() {
		cmd := testing.NewRepeatableVirtctlCommand("start", "--all", "--selector", "app=myapp")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("cannot use --all together with --selector"))
	})

	It("should fail when --all and VirtualMachine names are combined", func() {
		cmd := testing.NewRepeatableVirtctlCommand("start", "--all", vmName)
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("cannot use --all together with VirtualMachine names"))
	})

	It("should reject an explicitly empty label selector instead of acting on every virtual machine", func() {
		cmd := testing.NewRepeatableVirtctlCommand("start", "--selector", "")
		err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err).Should(MatchError("--selector must not be empty; use --all to act on every VirtualMachine in the namespace"))
	})

	It("should start every virtual machine in the namespace with --all", func() {
		vmA := kubecli.NewMinimalVM("vm-a")
		vmB := kubecli.NewMinimalVM("vm-b")
		vmList := &v1.VirtualMachineList{Items: []v1.VirtualMachine{*vmA, *vmB}}

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().List(context.Background(), k8smetav1.ListOptions{}).Return(vmList, nil).Times(1)
		gomock.InOrder(
			vmInterface.EXPECT().Start(context.Background(), "vm-a", &v1.StartOptions{Paused: false, DryRun: nil}).Return(nil).Times(1),
			vmInterface.EXPECT().Start(context.Background(), "vm-b", &v1.StartOptions{Paused: false, DryRun: nil}).Return(nil).Times(1),
		)

		cmd := testing.NewRepeatableVirtctlCommand("start", "--all")
		Expect(cmd()).To(Succeed())
	})

	It("should keep going after a failed virtual machine and report every failure", func() {
		const failing = "vm-a"
		const healthy = "vm-b"

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		gomock.InOrder(
			vmInterface.EXPECT().Start(context.Background(), failing, &v1.StartOptions{Paused: false, DryRun: nil}).Return(fmt.Errorf("VM is already running")).Times(1),
			vmInterface.EXPECT().Start(context.Background(), healthy, &v1.StartOptions{Paused: false, DryRun: nil}).Return(nil).Times(1),
		)

		cmd := testing.NewRepeatableVirtctlCommandWithOutAndErr("start", failing, healthy)
		_, errOut, err := cmd()
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("1 of 2 VirtualMachines failed to start"))
		Expect(string(errOut)).To(ContainSubstring("failed to start VirtualMachine vm-a: VM is already running"))
	})

	It("with dry-run parameter should not start VM", func() {
		vm := kubecli.NewMinimalVM(vmName)
		vm.Spec.Running = new(false)

		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
		vmInterface.EXPECT().Start(context.Background(), vm.Name, &v1.StartOptions{DryRun: []string{k8smetav1.DryRunAll}}).Return(nil).Times(1)

		cmd := testing.NewRepeatableVirtctlCommand("start", vmName, "--dry-run")
		Expect(cmd()).To(Succeed())
	})

	Context("should patch VM", func() {
		It("with spec:runStrategy:running", func() {
			vm := kubecli.NewMinimalVM(vmName)
			runStrategyHalted := v1.RunStrategyHalted

			vm.Spec.RunStrategy = &runStrategyHalted

			kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
			vmInterface.EXPECT().Start(context.Background(), vm.Name, &v1.StartOptions{Paused: false, DryRun: nil}).Return(nil).Times(1)

			cmd := testing.NewRepeatableVirtctlCommand("start", vmName)
			Expect(cmd()).To(Succeed())
		})

		It("with spec:running:true", func() {
			vm := kubecli.NewMinimalVM(vmName)
			vm.Spec.Running = new(false)

			kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
			vmInterface.EXPECT().Start(context.Background(), vm.Name, &v1.StartOptions{Paused: false, DryRun: nil}).Return(nil).Times(1)

			cmd := testing.NewRepeatableVirtctlCommand("start", vmName)
			Expect(cmd()).To(Succeed())
		})
	})

	Context("With --paused flag", func() {
		It("should start paused if --paused true", func() {
			vm := kubecli.NewMinimalVM(vmName)

			kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
			vmInterface.EXPECT().Start(context.Background(), vm.Name, &v1.StartOptions{Paused: true, DryRun: nil}).Return(nil).Times(1)

			cmd := testing.NewRepeatableVirtctlCommand("start", vmName, "--paused")
			Expect(cmd()).To(Succeed())
		})

		It("should start if --paused false", func() {
			vm := kubecli.NewMinimalVM(vmName)

			kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).Times(1)
			vmInterface.EXPECT().Start(context.Background(), vm.Name, &v1.StartOptions{Paused: false, DryRun: nil}).Return(nil).Times(1)

			cmd := testing.NewRepeatableVirtctlCommand("start", vmName, "--paused=false")
			Expect(cmd()).To(Succeed())
		})
	})

})
