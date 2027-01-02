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

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	k8smetav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/virtctl/testing"
)

var _ = Describe("Hibernate command", func() {
	const vmName = "testvm"

	var (
		vmInterface  *kubecli.MockVirtualMachineInterface
		vmiInterface *kubecli.MockVirtualMachineInstanceInterface
	)

	BeforeEach(func() {
		ctrl := gomock.NewController(GinkgoT())
		kubecli.GetKubevirtClientFromClientConfig = kubecli.GetMockKubevirtClientFromClientConfig
		kubecli.MockKubevirtClientInstance = kubecli.NewMockKubevirtClient(ctrl)
		vmInterface = kubecli.NewMockVirtualMachineInterface(ctrl)
		vmiInterface = kubecli.NewMockVirtualMachineInstanceInterface(ctrl)
		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachine(k8smetav1.NamespaceDefault).Return(vmInterface).AnyTimes()
		kubecli.MockKubevirtClientInstance.EXPECT().VirtualMachineInstance(k8smetav1.NamespaceDefault).Return(vmiInterface).AnyTimes()
	})

	It("should request the hibernation with a storage class", func() {
		vmInterface.EXPECT().Hibernate(gomock.Any(), vmName, &v1.HibernateOptions{StorageClassName: new("fast")}).Return(nil)
		Expect(testing.NewRepeatableVirtctlCommand("hibernate", vmName, "--storage-class=fast")()).To(Succeed())
	})

	It("should discard the saved state", func() {
		vmInterface.EXPECT().DiscardSavedState(gomock.Any(), vmName).Return(nil)
		Expect(testing.NewRepeatableVirtctlCommand("discard-saved-state", vmName)()).To(Succeed())
	})

	DescribeTable("should wait for the hibernation to end", func(expectedErr string, states ...*v1.VirtualMachineSavedState) {
		vmInterface.EXPECT().Hibernate(gomock.Any(), vmName, gomock.Any()).Return(nil)
		vmInterface.EXPECT().Get(gomock.Any(), vmName, gomock.Any()).DoAndReturn(
			func(context.Context, string, k8smetav1.GetOptions) (*v1.VirtualMachine, error) {
				vm := kubecli.NewMinimalVM(vmName)
				vm.Status.SavedState = states[0]
				states = states[1:]
				return vm, nil
			},
		).Times(len(states))
		vmiInterface.EXPECT().Get(gomock.Any(), vmName, gomock.Any()).
			Return(nil, k8serrors.NewNotFound(v1.Resource("virtualmachineinstances"), vmName)).AnyTimes()

		// A wait that does not end fails with its timeout.
		err := testing.NewRepeatableVirtctlCommand("hibernate", vmName, "--wait", fmt.Sprintf("--timeout=%ds", len(states)+1))()
		if expectedErr == "" {
			Expect(err).ToNot(HaveOccurred())
			return
		}
		Expect(err).To(MatchError(ContainSubstring(expectedErr)))
	},
		Entry("once the state is saved", "",
			&v1.VirtualMachineSavedState{Phase: v1.HibernationPending}, &v1.VirtualMachineSavedState{Phase: v1.HibernationSaved}),
		Entry("when it fails", "failed: no space left", &v1.VirtualMachineSavedState{Phase: v1.HibernationFailed, Message: "no space left"}),
		Entry("when it is cancelled", "was cancelled", &v1.VirtualMachineSavedState{Phase: v1.HibernationPending}, nil),
		Entry("when the VM resumes already", "", &v1.VirtualMachineSavedState{Phase: v1.HibernationRestoring}),
		Entry("when the VM resumed already", "", &v1.VirtualMachineSavedState{Phase: v1.HibernationRestored}),
		Entry("when the VM could not resume", "", &v1.VirtualMachineSavedState{Phase: v1.HibernationRestoreFailed}),
	)
})
