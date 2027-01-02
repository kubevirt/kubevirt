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

package storage

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"libvirt.org/go/libvirt"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/virt-launcher/metadata"
	agentpoller "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/agent-poller"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
)

var _ = Describe("FSFreeze", func() {
	var (
		ctrl          *gomock.Controller
		mockConn      *cli.MockConnection
		mockDomain    *cli.MockVirDomain
		manager       *StorageManager
		metadataCache *metadata.Cache
	)

	const (
		testVmName           = "testvmi"
		testNamespace        = "testnamespace"
		expectedThawedOutput = `{"return":"thawed"}`
		expectedFrozenOutput = `{"return":"frozen"}`
	)

	var testDomainName string

	newVMI := func(namespace, name string) *v1.VirtualMachineInstance {
		return &v1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				UID:       "test-uid",
			},
		}
	}

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		mockConn = cli.NewMockConnection(ctrl)
		mockDomain = cli.NewMockVirDomain(ctrl)
		metadataCache = metadata.NewCache("")
		manager = NewStorageManager(mockConn, metadataCache)
		testDomainName = fmt.Sprintf("%s_%s", testNamespace, testVmName)
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	It("should freeze a VirtualMachineInstance", func() {
		vmi := newVMI(testNamespace, testVmName)

		mockConn.EXPECT().QemuAgentCommand(`{"execute":"`+string(agentpoller.GetFSFreezeStatus)+`"}`, testDomainName).Return(expectedThawedOutput, nil)
		mockConn.EXPECT().LookupDomainByName(testDomainName).Return(mockDomain, nil).Times(1)
		mockDomain.EXPECT().Free().Times(1)
		mockDomain.EXPECT().FSFreeze(nil, uint32(0)).Times(1)

		Expect(manager.FreezeVMI(vmi, 0)).To(Succeed())
	})

	It("should fail freeze a VirtualMachineInstance during migration", func() {
		vmi := newVMI(testNamespace, testVmName)
		now := metav1.Now()
		migrationMetadata, _ := metadataCache.Migration.Load()
		migrationMetadata.StartTimestamp = &now
		metadataCache.Migration.Store(migrationMetadata)

		Expect(manager.FreezeVMI(vmi, 0)).To(MatchError(ContainSubstring("VMI is currently during migration")))
	})

	Context("while the domain state is being saved", func() {
		const statusCommand = `{"execute":"` + string(agentpoller.GetFSFreezeStatus) + `"}`

		var vmi *v1.VirtualMachineInstance

		BeforeEach(func() {
			vmi = newVMI(testNamespace, testVmName)
			metadataCache.SavedState.Store(api.SavedStateMetadata{Operation: api.SavedStateOperationSave})
		})

		It("should refuse to freeze", func() {
			Expect(manager.FreezeVMI(vmi, 0)).To(MatchError(ContainSubstring("is being saved")))
		})

		DescribeTable("should freeze", func(savedState api.SavedStateMetadata) {
			metadataCache.SavedState.Store(savedState)
			mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return(expectedThawedOutput, nil)
			mockConn.EXPECT().LookupDomainByName(testDomainName).Return(mockDomain, nil)
			mockDomain.EXPECT().Free()
			mockDomain.EXPECT().FSFreeze(nil, uint32(0))
			Expect(manager.FreezeVMI(vmi, 0)).To(Succeed())
		},
			Entry("once the save failed", api.SavedStateMetadata{Operation: api.SavedStateOperationSave, Completed: true, Failed: true}),
			Entry("once the domain resumed", api.SavedStateMetadata{Operation: api.SavedStateOperationRestore, Completed: true}),
		)

		It("should wait until the file systems are thawed", func() {
			gomock.InOrder(
				mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return(expectedFrozenOutput, nil),
				mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return("", libvirt.Error{Code: libvirt.ERR_AGENT_COMMAND_TIMEOUT}),
				mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return(expectedThawedOutput, nil),
			)
			Expect(manager.WaitForThaw(vmi, time.Minute)).To(Succeed())
		})

		It("should give up on file systems that stay frozen", func() {
			mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return(expectedFrozenOutput, nil).MinTimes(1)
			Expect(manager.WaitForThaw(vmi, 10*time.Millisecond)).To(MatchError(ContainSubstring("were not thawed within 10ms")))
		})

		DescribeTable("should not wait for a guest without an agent to ask", func(code libvirt.ErrorNumber) {
			mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return("", libvirt.Error{Code: code})
			Expect(manager.WaitForThaw(vmi, time.Minute)).To(Succeed())
		},
			Entry("not connected", libvirt.ERR_AGENT_UNRESPONSIVE),
			Entry("not configured", libvirt.ERR_ARGUMENT_UNSUPPORTED),
			Entry("that cannot freeze", libvirt.ERR_AGENT_COMMAND_FAILED),
		)

		Context("after a freeze", func() {
			paused := libvirt.Error{Code: libvirt.ERR_OPERATION_INVALID, Message: "domain is not running"}

			freeze := func(freezeErr error) {
				metadataCache.SavedState.Store(api.SavedStateMetadata{})
				mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return(expectedThawedOutput, nil)
				mockConn.EXPECT().LookupDomainByName(testDomainName).Return(mockDomain, nil)
				mockDomain.EXPECT().Free()
				mockDomain.EXPECT().FSFreeze(nil, uint32(0)).Return(freezeErr)
				err := manager.FreezeVMI(vmi, 0)
				if freezeErr == nil {
					Expect(err).ToNot(HaveOccurred())
				} else {
					Expect(err).To(MatchError(freezeErr))
				}
				metadataCache.SavedState.Store(api.SavedStateMetadata{Operation: api.SavedStateOperationSave})
			}

			DescribeTable("should wait for the agent to report the thaw", func(freezeErr error, statusErr libvirt.Error) {
				freeze(freezeErr)
				gomock.InOrder(
					mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return("", statusErr),
					mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return(expectedThawedOutput, nil),
				)
				Expect(manager.WaitForThaw(vmi, time.Minute)).To(Succeed())
			},
				Entry("of a paused guest", nil, paused),
				Entry("of a guest whose agent is gone", nil, libvirt.Error{Code: libvirt.ERR_AGENT_UNRESPONSIVE}),
				Entry("of a guest that may be frozen although the freeze failed", libvirt.Error{Code: libvirt.ERR_AGENT_COMMAND_TIMEOUT}, paused),
			)

			It("should not save a guest that was frozen, then paused", func() {
				freeze(nil)
				mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return("", paused).MinTimes(1)
				Expect(manager.WaitForThaw(vmi, 10*time.Millisecond)).To(MatchError(ContainSubstring("were not thawed within 10ms")))
			})

			It("should not wait once the thaw succeeded", func() {
				freeze(nil)
				mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return(expectedFrozenOutput, nil)
				mockConn.EXPECT().LookupDomainByName(testDomainName).Return(mockDomain, nil)
				mockDomain.EXPECT().Free()
				mockDomain.EXPECT().FSThaw(nil, uint32(0))
				Expect(manager.UnfreezeVMI(vmi)).To(Succeed())

				mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).Return("", paused)
				Expect(manager.WaitForThaw(vmi, time.Minute)).To(Succeed())
			})
		})

		It("should not check the file systems while they are being frozen", func() {
			metadataCache.SavedState.Store(api.SavedStateMetadata{})
			freezing, saveRecorded := make(chan struct{}), make(chan struct{})
			frozen := false
			mockConn.EXPECT().QemuAgentCommand(statusCommand, testDomainName).DoAndReturn(func(string, string) (string, error) {
				if frozen {
					// Thawed by the snapshot.
					frozen = false
					return expectedFrozenOutput, nil
				}
				return expectedThawedOutput, nil
			}).Times(3)
			mockConn.EXPECT().LookupDomainByName(testDomainName).Return(mockDomain, nil)
			mockDomain.EXPECT().Free()
			mockDomain.EXPECT().FSFreeze(nil, uint32(0)).DoAndReturn(func([]string, uint32) error {
				close(freezing)
				<-saveRecorded
				// Give the save the time to cross the freeze.
				time.Sleep(50 * time.Millisecond)
				frozen = true
				return nil
			})

			freezeErr := make(chan error)
			go func() { freezeErr <- manager.FreezeVMI(vmi, 0) }()
			<-freezing
			metadataCache.SavedState.Store(api.SavedStateMetadata{Operation: api.SavedStateOperationSave})
			close(saveRecorded)
			Expect(manager.WaitForThaw(vmi, time.Minute)).To(Succeed())
			Expect(<-freezeErr).To(Succeed())
		})
	})

	It("should unfreeze a VirtualMachineInstance", func() {
		vmi := newVMI(testNamespace, testVmName)

		mockConn.EXPECT().QemuAgentCommand(`{"execute":"`+string(agentpoller.GetFSFreezeStatus)+`"}`, testDomainName).Return(expectedFrozenOutput, nil)
		mockConn.EXPECT().LookupDomainByName(testDomainName).Return(mockDomain, nil).Times(1)
		mockDomain.EXPECT().Free().Times(1)
		mockDomain.EXPECT().FSThaw(nil, uint32(0)).Times(1)

		Expect(manager.UnfreezeVMI(vmi)).To(Succeed())
	})

	It("should automatically unfreeze after a timeout a frozen VirtualMachineInstance", func() {
		vmi := newVMI(testNamespace, testVmName)

		mockConn.EXPECT().QemuAgentCommand(`{"execute":"`+string(agentpoller.GetFSFreezeStatus)+`"}`, testDomainName).Return(expectedThawedOutput, nil)
		mockConn.EXPECT().QemuAgentCommand(`{"execute":"`+string(agentpoller.GetFSFreezeStatus)+`"}`, testDomainName).Return(expectedFrozenOutput, nil)
		mockConn.EXPECT().LookupDomainByName(testDomainName).Return(mockDomain, nil).Times(2)
		mockDomain.EXPECT().Free().Times(2)
		mockDomain.EXPECT().FSFreeze(nil, uint32(0)).Times(1)
		mockDomain.EXPECT().FSThaw(nil, uint32(0)).Times(1)

		var unfreezeTimeout time.Duration = 3 * time.Second
		Expect(manager.FreezeVMI(vmi, int32(unfreezeTimeout.Seconds()))).To(Succeed())
		// wait for the unfreeze timeout
		time.Sleep(unfreezeTimeout + 2*time.Second)
	})

	It("should freeze and unfreeze a VirtualMachineInstance without a trigger to the unfreeze timeout", func() {
		vmi := newVMI(testNamespace, testVmName)

		mockConn.EXPECT().QemuAgentCommand(`{"execute":"`+string(agentpoller.GetFSFreezeStatus)+`"}`, testDomainName).Return(expectedThawedOutput, nil)
		mockConn.EXPECT().QemuAgentCommand(`{"execute":"`+string(agentpoller.GetFSFreezeStatus)+`"}`, testDomainName).Return(expectedFrozenOutput, nil)
		mockConn.EXPECT().LookupDomainByName(testDomainName).Return(mockDomain, nil).Times(2)
		mockDomain.EXPECT().Free().Times(2)
		mockDomain.EXPECT().FSFreeze(nil, uint32(0)).Times(1)
		mockDomain.EXPECT().FSThaw(nil, uint32(0)).Times(1)

		var unfreezeTimeout time.Duration = 3 * time.Second
		Expect(manager.FreezeVMI(vmi, int32(unfreezeTimeout.Seconds()))).To(Succeed())
		time.Sleep(time.Second)
		Expect(manager.UnfreezeVMI(vmi)).To(Succeed())
		// wait for the unfreeze timeout
		time.Sleep(unfreezeTimeout + 2*time.Second)
	})
})
