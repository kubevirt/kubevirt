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

package snapshot

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/cache"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/defaults"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/virt-api/webhooks/validating-webhook/admitters"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
)

func expectAdmissible(spec *v1.VirtualMachineSpec, config *virtconfig.ClusterConfig) {
	GinkgoHelper()
	vm := spec.DeepCopy()
	Expect(defaults.SetDefaultVirtualMachineInstanceSpec(config, &vm.Template.Spec)).To(Succeed())
	Expect(admitters.ValidateVirtualMachineSpec(field.NewPath("spec"), vm, config, false)).To(BeEmpty())
}

var _ = Describe("Capturing a running VM configuration", func() {
	var source *vmSnapshotSource
	var boot *v1.VirtualMachineSpec
	var vmi *v1.VirtualMachineInstance

	BeforeEach(func() {
		configuration, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
		pods, _ := testutils.NewFakeInformerWithIndexersFor(&corev1.Pod{}, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		source = &vmSnapshotSource{vm: createVirtualMachine("default", "source"), controller: &VMSnapshotController{ClusterConfig: configuration, PodInformer: pods}}
		boot = &v1.VirtualMachineSpec{RunStrategy: new(v1.RunStrategyHalted), Template: &v1.VirtualMachineInstanceTemplateSpec{}}
		vmi = &v1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "source", UID: "vmi"}}
	})

	DescribeTable("captures the observed memory with a restorable allocation", func(observed, desired, delivered string, changing bool, liveLimit, expectedLimit string) {
		domain := &boot.Template.Spec.Domain
		domain.Memory = &v1.Memory{Guest: new(resource.MustParse("2Gi"))}
		domain.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("3Gi")}
		vmi.Spec.Domain.Memory = &v1.Memory{Guest: new(resource.MustParse(desired))}
		vmi.Spec.Domain.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(liveLimit)}
		vmi.Status.Memory = &v1.MemoryStatus{GuestAtBoot: domain.Memory.Guest, GuestCurrent: new(resource.MustParse(observed)), GuestRequested: new(resource.MustParse(delivered))}
		if changing {
			vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{{Type: v1.VirtualMachineInstanceMemoryChange, Status: corev1.ConditionTrue}}
		}
		Expect(source.captureLiveConfiguration(boot, vmi)).To(Succeed())
		Expect(domain.Memory.Guest.Equal(resource.MustParse(observed))).To(BeTrue())
		Expect(domain.Resources.Limits.Memory().Equal(resource.MustParse(expectedLimit))).To(BeTrue())
		Expect(domain.Resources.Requests).To(BeNil())
		expectAdmissible(boot, source.controller.ClusterConfig)
	},
		Entry("a newer request is pending", "4Gi", "8Gi", "4Gi", true, "9Gi", "5Gi"),
		Entry("a partial unplug has completed", "3584Mi", "3Gi", "3Gi", false, "4Gi", "4608Mi"),
		Entry("a previously hotplugged VMI has no revision history", "4Gi", "4Gi", "4Gi", false, "5Gi", "5Gi"),
	)

	It("captures an intermediate socket count and preserves explicit CPU overcommit", func() {
		domain := &boot.Template.Spec.Domain
		domain.CPU = &v1.CPU{Sockets: 1, Cores: 1, Threads: 1}
		domain.Memory = &v1.Memory{Guest: new(resource.MustParse("2Gi"))}
		domain.Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")}
		vmi.Spec.Domain.CPU = &v1.CPU{Sockets: 4, Cores: 1, Threads: 1}
		vmi.Status.CurrentCPUTopology = &v1.CPUTopology{Sockets: 2, Cores: 1, Threads: 1}
		vmi.Spec.Domain.Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}
		Expect(source.captureLiveConfiguration(boot, vmi)).To(Succeed())
		Expect(domain.CPU.Sockets).To(Equal(uint32(2)))
		Expect(domain.Resources.Requests.Cpu().Equal(resource.MustParse("300m"))).To(BeTrue())
		Expect(domain.Resources.Limits).To(BeNil())
		expectAdmissible(boot, source.controller.ClusterConfig)
	})

	It("keeps dedicated CPU requests and limits admissible after socket hotplug", func() {
		domain := &boot.Template.Spec.Domain
		domain.CPU = &v1.CPU{Sockets: 1, Cores: 1, Threads: 1, DedicatedCPUPlacement: true}
		domain.Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("2Gi")}
		domain.Resources.Limits = domain.Resources.Requests.DeepCopy()
		vmi.Spec = *boot.Template.Spec.DeepCopy()
		vmi.Spec.Domain.CPU.Sockets = 2
		vmi.Spec.Domain.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("1100m")
		vmi.Spec.Domain.Resources.Limits[corev1.ResourceCPU] = resource.MustParse("1100m")
		vmi.Status.CurrentCPUTopology = &v1.CPUTopology{Sockets: 2, Cores: 1, Threads: 1}
		Expect(source.captureLiveConfiguration(boot, vmi)).To(Succeed())
		Expect(domain.Resources.Requests.Cpu().Equal(resource.MustParse("2"))).To(BeTrue())
		Expect(domain.Resources.Limits.Cpu().Equal(resource.MustParse("2"))).To(BeTrue())
		expectAdmissible(boot, source.controller.ClusterConfig)
	})

	It("selects the attached NAD on the current migration node and waits for ambiguous status", func() {
		primary := *v1.DefaultPodNetwork()
		secondary := v1.Network{Name: "secondary", NetworkSource: v1.NetworkSource{Multus: &v1.MultusNetwork{NetworkName: "blue"}}}
		boot.Template.Spec.Networks = []v1.Network{primary, secondary}
		boot.Template.Spec.Domain.Devices.Interfaces = []v1.Interface{*v1.DefaultMasqueradeNetworkInterface(), {Name: secondary.Name}}
		vmi.Spec = *boot.Template.Spec.DeepCopy()
		vmi.Spec.Networks[1].Multus.NetworkName = "green"
		vmi.Status.Interfaces = []v1.VirtualMachineInstanceNetworkInterface{{Name: secondary.Name, InfoSource: "domain", PodInterfaceName: "net1"}}
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{StartTimestamp: new(metav1.Now())}
		for node, nad := range map[string]string{"source": "blue", "target": "green"} {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: node, Namespace: vmi.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(vmi, v1.VirtualMachineInstanceGroupVersionKind)},
				Annotations:     map[string]string{"k8s.v1.cni.cncf.io/network-status": fmt.Sprintf(`[{"name":"default/%s","interface":"net1"}]`, nad)}},
				Spec: corev1.PodSpec{NodeName: node}}
			Expect(source.controller.PodInformer.GetStore().Add(pod)).To(Succeed())
		}
		vmi.Status.NodeName = "unobserved"
		Expect(source.captureLiveConfiguration(boot.DeepCopy(), vmi)).To(MatchError(ContainSubstring(errLiveConfigurationPending.Error())))
		for _, expected := range []struct{ node, nad string }{{"source", "blue"}, {"target", "green"}} {
			vmi.Status.NodeName = expected.node
			captured := boot.DeepCopy()
			Expect(source.captureLiveConfiguration(captured, vmi)).To(Succeed())
			Expect(captured.Template.Spec.Networks[1].Multus.NetworkName).To(Equal(expected.nad))
			Expect(captured.Template.Spec.Networks[0]).To(Equal(primary))
		}
		vmi.Spec.Domain.Devices.Interfaces[1].State = v1.InterfaceStateAbsent
		attached := boot.DeepCopy()
		Expect(source.captureLiveConfiguration(attached, vmi)).To(Succeed())
		Expect(attached.Template.Spec.Domain.Devices.Interfaces[1].State).NotTo(Equal(v1.InterfaceStateAbsent))
		vmi.Status.Interfaces[0].InfoSource = "multus-status"
		Expect(source.captureLiveConfiguration(boot, vmi)).To(Succeed())
		Expect(boot.Template.Spec.Networks).To(Equal([]v1.Network{primary}))
		Expect(boot.Template.Spec.Domain.Devices.Interfaces).To(HaveLen(1))
	})

	DescribeTable("captures the observed link state of an existing secondary interface", func(requested, observed v1.InterfaceState, withLauncherStatus bool) {
		secondary := v1.Network{Name: "secondary", NetworkSource: v1.NetworkSource{Multus: &v1.MultusNetwork{NetworkName: "blue"}}}
		boot.Template.Spec.Networks = []v1.Network{secondary}
		boot.Template.Spec.Domain.Devices.Interfaces = []v1.Interface{{Name: secondary.Name}}
		vmi.Spec = *boot.Template.Spec.DeepCopy()
		vmi.Spec.Domain.Devices.Interfaces[0].State = requested
		vmi.Status.Interfaces = []v1.VirtualMachineInstanceNetworkInterface{{
			Name: secondary.Name, InfoSource: "domain", PodInterfaceName: "net1", LinkState: string(observed),
		}}
		if withLauncherStatus {
			vmi.Status.NodeName = "source-node"
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "launcher", Namespace: vmi.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(vmi, v1.VirtualMachineInstanceGroupVersionKind)},
				Annotations:     map[string]string{"k8s.v1.cni.cncf.io/network-status": `[{"name":"default/blue","interface":"net1"}]`}},
				Spec: corev1.PodSpec{NodeName: vmi.Status.NodeName}}
			Expect(source.controller.PodInformer.GetStore().Add(pod)).To(Succeed())
		}
		Expect(source.captureLiveConfiguration(boot, vmi)).To(Succeed())
		Expect(boot.Template.Spec.Networks).To(Equal([]v1.Network{secondary}))
		Expect(boot.Template.Spec.Domain.Devices.Interfaces[0].State).To(Equal(observed))
	},
		Entry("with the same NAD and no launcher status", v1.InterfaceStateLinkUp, v1.InterfaceStateLinkDown, false),
		Entry("while the interface is still attached during unplug", v1.InterfaceStateAbsent, v1.InterfaceStateLinkUp, true),
	)

	It("keeps the boot template when optional live observations are absent", func() {
		before := boot.DeepCopy()
		Expect(source.captureLiveConfiguration(boot, vmi)).To(Succeed())
		Expect(boot).To(Equal(before))
	})
})
