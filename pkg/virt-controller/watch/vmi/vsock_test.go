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

package vmi

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"

	virtv1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	"kubevirt.io/kubevirt/pkg/virt-controller/services"
	vsockallocator "kubevirt.io/kubevirt/pkg/virt-controller/watch/vsock"
)

var _ = Describe("VSOCK live enablement", func() {
	withVSOCK := func(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachineInstance {
		vmi.Spec.Domain.Devices.AutoattachVSOCK = new(true)
		return vmi
	}

	runningPodOnNode := func(nodeName string, withDevice bool) *k8sv1.Pod {
		limits := k8sv1.ResourceList{}
		if withDevice {
			limits[services.VhostVsockDevice] = resource.MustParse("1")
		}
		return &k8sv1.Pod{
			Spec: k8sv1.PodSpec{
				NodeName: nodeName,
				Containers: []k8sv1.Container{
					{
						Name:      "compute",
						Resources: k8sv1.ResourceRequirements{Limits: limits},
					},
				},
			},
			Status: k8sv1.PodStatus{Phase: k8sv1.PodRunning},
		}
	}

	DescribeTable("should report a migration requirement when the VMI requests VSOCK but the Pod has no device",
		func(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod, expected bool) {
			Expect(vsockRequiresMigration(vmi, pod)).To(Equal(expected))
		},
		Entry("running VMI with VSOCK and a Pod without the device",
			withVSOCK(libvmi.New()),
			runningPodOnNode("node01", false),
			true,
		),
		Entry("running VMI with VSOCK and a Pod with the device",
			withVSOCK(libvmi.New()),
			runningPodOnNode("node01", true),
			false,
		),
		Entry("running VMI without VSOCK",
			libvmi.New(),
			runningPodOnNode("node01", false),
			false,
		),
		Entry("VMI with VSOCK and a zero device limit",
			withVSOCK(libvmi.New()),
			func() *k8sv1.Pod {
				pod := runningPodOnNode("node01", false)
				pod.Spec.Containers[0].Resources.Limits[services.VhostVsockDevice] = resource.MustParse("0")
				return pod
			}(),
			true,
		),
		Entry("VMI with VSOCK and no Pod",
			withVSOCK(libvmi.New()),
			nil,
			false,
		),
	)

	DescribeTable("should allocate the CID of a running VMI only once its Pod provides the device",
		func(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod, expected bool) {
			Expect(canAllocateRunningVSOCKCID(vmi, pod)).To(Equal(expected))
		},
		Entry("running VMI on the matching node with the device",
			withVSOCK(runningVMI("node01", nil)),
			runningPodOnNode("node01", true),
			true,
		),
		Entry("running VMI whose Pod has no device",
			withVSOCK(runningVMI("node01", nil)),
			runningPodOnNode("node01", false),
			false,
		),
		Entry("VMI with an allocated CID",
			withVSOCK(runningVMI("node01", new(uint32(42)))),
			runningPodOnNode("node01", true),
			false,
		),
		Entry("VMI without VSOCK",
			runningVMI("node01", nil),
			runningPodOnNode("node01", true),
			false,
		),
		Entry("VMI that is not running",
			withVSOCK(func() *virtv1.VirtualMachineInstance {
				vmi := libvmi.New()
				vmi.Status.Phase = virtv1.Scheduling
				return vmi
			}()),
			runningPodOnNode("node01", true),
			false,
		),
		Entry("terminating Pod",
			withVSOCK(runningVMI("node01", nil)),
			func() *k8sv1.Pod {
				now := metav1.Now()
				pod := runningPodOnNode("node01", true)
				pod.DeletionTimestamp = &now
				return pod
			}(),
			false,
		),
		Entry("Pod on another node",
			withVSOCK(runningVMI("node01", nil)),
			runningPodOnNode("node02", true),
			false,
		),
		Entry("VMI during a migration",
			withVSOCK(runningVMI("node01", nil, func(vmi *virtv1.VirtualMachineInstance) {
				vmi.Status.MigrationState = &virtv1.VirtualMachineInstanceMigrationState{
					StartTimestamp: &metav1.Time{Time: metav1.Now().Time},
				}
			})),
			runningPodOnNode("node01", true),
			false,
		),
		Entry("terminating VMI with a running Pod", withVSOCK(runningVMI("node01", nil, func(vmi *virtv1.VirtualMachineInstance) {
			vmi.DeletionTimestamp = new(metav1.Now())
		})), runningPodOnNode("node01", true), false),
	)

	It("should allocate and persist the CID of a running VMI", func() {
		vmi := withVSOCK(runningVMI("node01", nil))
		vmi.ResourceVersion = "1234"
		pod := runningPodOnNode("node01", true)
		oldVMI := vmi.DeepCopy()

		controller := &Controller{cidsMap: vsockallocator.NewCIDsMap()}
		Expect(controller.syncRunningVSOCKCID(vmi, pod)).To(Succeed())
		Expect(vmi.Status.VSOCKCID).NotTo(BeNil())

		patchSet := prepareVMIPatch(oldVMI, vmi)
		Expect(patchSet.IsEmpty()).To(BeFalse())
		payload, err := patchSet.GeneratePayload()
		Expect(err).NotTo(HaveOccurred())

		var ops []map[string]any
		Expect(json.Unmarshal(payload, &ops)).To(Succeed())
		hasResourceVersionTest := false
		hasCIDAdd := false
		for _, op := range ops {
			if op["op"] == "test" && op["path"] == "/metadata/resourceVersion" && op["value"] == "1234" {
				hasResourceVersionTest = true
			}
			if op["op"] == "add" && op["path"] == "/status/VSOCKCID" {
				hasCIDAdd = true
			}
		}
		Expect(hasResourceVersionTest).To(BeTrue(), "expected a resource version guard")
		Expect(hasCIDAdd).To(BeTrue(), "expected the CID to be added")
	})

	It("should reuse the reservation when the allocation is retried", func() {
		vmi := withVSOCK(runningVMI("node01", nil))
		pod := runningPodOnNode("node01", true)

		controller := &Controller{cidsMap: vsockallocator.NewCIDsMap()}
		Expect(controller.syncRunningVSOCKCID(vmi, pod)).To(Succeed())
		first := *vmi.Status.VSOCKCID

		vmi.Status.VSOCKCID = nil
		Expect(controller.syncRunningVSOCKCID(vmi, pod)).To(Succeed())
		Expect(*vmi.Status.VSOCKCID).To(Equal(first))
	})

	DescribeTable("should never change a published CID while patching a running VMI", func(next *uint32) {
		vmi := withVSOCK(runningVMI("node01", new(uint32(42))))
		updated := vmi.DeepCopy()
		updated.Status.VSOCKCID = next
		Expect(prepareVMIPatch(vmi, updated).IsEmpty()).To(BeTrue())
	},
		Entry("replacement", new(uint32(43))),
		Entry("removal", nil),
	)

	It("should reconcile accepted requests with both gates disabled and Stage rollout", func() {
		rollout := virtv1.VMRolloutStrategyStage
		clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&virtv1.KubeVirtConfiguration{
			VMRolloutStrategy: &rollout,
			DeveloperConfiguration: &virtv1.DeveloperConfiguration{
				DisabledFeatureGates: []string{featuregate.VSOCKGate, featuregate.VSOCKHotplugGate},
			},
		})
		vmi := withVSOCK(runningVMI("node01", nil))
		vmiController := &Controller{
			clusterConfig:         clusterConfig,
			cidsMap:               vsockallocator.NewCIDsMap(),
			netMigrationEvaluator: stubMigrationEvaluator{result: k8sv1.ConditionUnknown},
		}
		conditionManager := controller.NewVirtualMachineInstanceConditionManager()

		vmiController.syncMigrationRequiredCondition(vmi, runningPodOnNode("node01", false))
		Expect(conditionManager.HasConditionWithStatus(vmi, virtv1.VirtualMachineInstanceMigrationRequired, k8sv1.ConditionTrue)).To(BeTrue())
		Expect(vmiController.syncRunningVSOCKCID(vmi, runningPodOnNode("node01", false))).To(Succeed())
		Expect(vmi.Status.VSOCKCID).To(BeNil())

		vmi.Status.NodeName = "node02"
		pod := runningPodOnNode("node02", true)
		Expect(vmiController.syncRunningVSOCKCID(vmi, pod)).To(Succeed())
		Expect(vmi.Status.VSOCKCID).NotTo(BeNil())
		vmiController.syncMigrationRequiredCondition(vmi, pod)
		Expect(conditionManager.HasCondition(vmi, virtv1.VirtualMachineInstanceMigrationRequired)).To(BeFalse())
	})

	Describe("the combined MigrationRequired condition", func() {
		newController := func(evaluatorResult k8sv1.ConditionStatus) *Controller {
			return &Controller{
				netMigrationEvaluator: stubMigrationEvaluator{result: evaluatorResult},
				Queue:                 workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
			}
		}

		conditionOf := func(vmi *virtv1.VirtualMachineInstance) *virtv1.VirtualMachineInstanceCondition {
			return controller.NewVirtualMachineInstanceConditionManager().
				GetCondition(vmi, virtv1.VirtualMachineInstanceMigrationRequired)
		}

		DescribeTable("should combine the VSOCK requirement with the network evaluator",
			func(evaluatorResult k8sv1.ConditionStatus, vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod, expected k8sv1.ConditionStatus) {
				controller := newController(evaluatorResult)
				controller.syncMigrationRequiredCondition(vmi, pod)

				cond := conditionOf(vmi)
				Expect(cond).NotTo(BeNil())
				Expect(cond.Status).To(Equal(expected))
			},
			Entry("VSOCK requires a migration while the network does not",
				k8sv1.ConditionUnknown,
				withVSOCK(runningVMI("node01", nil)),
				runningPodOnNode("node01", false),
				k8sv1.ConditionTrue,
			),
			Entry("VSOCK overrides a pending network migration",
				k8sv1.ConditionFalse,
				withVSOCK(runningVMI("node01", nil)),
				runningPodOnNode("node01", false),
				k8sv1.ConditionTrue,
			),
			Entry("the network requirement alone sets the condition",
				k8sv1.ConditionTrue,
				runningVMI("node01", nil),
				runningPodOnNode("node01", false),
				k8sv1.ConditionTrue,
			),
		)

		It("should leave the condition unset when no requirement stands", func() {
			vmi := runningVMI("node01", nil)

			controller := newController(k8sv1.ConditionUnknown)
			controller.syncMigrationRequiredCondition(vmi, runningPodOnNode("node01", true))

			Expect(conditionOf(vmi)).To(BeNil())
		})

		It("should remove the condition when neither requirement stands", func() {
			vmi := withVSOCK(runningVMI("node01", nil))
			vmi.Status.Conditions = []virtv1.VirtualMachineInstanceCondition{
				{Type: virtv1.VirtualMachineInstanceMigrationRequired, Status: k8sv1.ConditionTrue},
			}

			controller := newController(k8sv1.ConditionUnknown)
			controller.syncMigrationRequiredCondition(vmi, runningPodOnNode("node01", true))

			Expect(conditionOf(vmi)).To(BeNil())
		})

		It("should keep the condition while the network still requires a migration", func() {
			vmi := withVSOCK(runningVMI("node01", nil))
			vmi.Status.Conditions = []virtv1.VirtualMachineInstanceCondition{
				{Type: virtv1.VirtualMachineInstanceMigrationRequired, Status: k8sv1.ConditionTrue},
			}

			controller := newController(k8sv1.ConditionTrue)
			controller.syncMigrationRequiredCondition(vmi, runningPodOnNode("node01", true))

			Expect(conditionOf(vmi)).NotTo(BeNil())
			Expect(conditionOf(vmi).Status).To(Equal(k8sv1.ConditionTrue))
		})
	})
})

func runningVMI(nodeName string, cid *uint32, opts ...func(*virtv1.VirtualMachineInstance)) *virtv1.VirtualMachineInstance {
	vmi := libvmi.New()
	vmi.Status.Phase = virtv1.Running
	vmi.Status.NodeName = nodeName
	vmi.Status.VSOCKCID = cid
	for _, opt := range opts {
		opt(vmi)
	}
	return vmi
}
