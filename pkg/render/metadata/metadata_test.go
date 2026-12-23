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

package metadata_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/network/istio"
	"kubevirt.io/kubevirt/pkg/render/metadata"
)

var _ = Describe("Template metadata", func() {
	DescribeTable("LabelClass", func(key string, expected metadata.Class) {
		Expect(metadata.LabelClass(key)).To(Equal(expected))
	},
		Entry("plain key", "team", metadata.InPlace),
		Entry("user domain", "example.com/tier", metadata.InPlace),
		Entry("recommended Kubernetes label", "app.kubernetes.io/name", metadata.InPlace),
		Entry("informational template label", "vm.kubevirt.io/template", metadata.InPlace),
		Entry("bare kubevirt.io label", "kubevirt.io", metadata.Protected),
		Entry("kubevirt.io prefix", "kubevirt.io/nodeName", metadata.Protected),
		Entry("virtual machine name label", "vm.kubevirt.io/name", metadata.Protected),
		Entry("vmi id label", "vmi.kubevirt.io/id", metadata.Protected),
		Entry("KubeVirt network policy label", v1.AllowAccessClusterServicesNPLabel, metadata.Protected),
		Entry("Kubernetes domain", "topology.kubernetes.io/zone", metadata.Protected),
		Entry("k8s.io domain", "node.k8s.io/x", metadata.Protected),
		Entry("Kubernetes SIG project domain", "kueue.x-k8s.io/managed", metadata.Protected),
		Entry("OpenShift domain", "security.openshift.io/x", metadata.Protected),
		Entry("launcher verbosity", "logVerbosity", metadata.LiveMigration),
		Entry("libvirt debug logs", "debugLogs", metadata.LiveMigration),
		Entry("virtiofsd debug logs", "virtiofsdDebugLogs", metadata.LiveMigration),
		Entry("Istio injection label", istio.InjectSidecarLabel, metadata.LiveMigration),
		Entry("Istio revision label", "istio.io/rev", metadata.LiveMigration),
		Entry("label written by the Istio injector", "security.istio.io/tlsMode", metadata.LiveMigration),
		Entry("canonical name written by the Istio injector", "service.istio.io/canonical-name", metadata.LiveMigration),
	)

	DescribeTable("AnnotationClassForVMI without VMI adjustments", func(key string, expected metadata.Class) {
		Expect(metadata.AnnotationClassForVMI(key, libvmi.New())).To(Equal(expected))
	},
		Entry("plain key", "owner", metadata.InPlace),
		Entry("user domain", "example.com/owner", metadata.InPlace),
		Entry("domain-like key without a slash", "istio.io", metadata.InPlace),
		Entry("domain that only ends like a protected domain", "notistio.io/key", metadata.InPlace),
		Entry("libvirt log filters", v1.CustomLibvirtLogFiltersAnnotation, metadata.LiveMigration),
		Entry("keep launcher alive after failure", v1.KeepLauncherAfterFailureAnnotation, metadata.LiveMigration),
		Entry("keep launcher alive after failure prefix", v1.KeepLauncherAfterFailureAnnotation+"-debug", metadata.LiveMigration),
		Entry("AppArmor profile", "container.apparmor.security.beta.kubernetes.io/compute", metadata.LiveMigration),
		Entry("Istio native sidecar", istio.NativeSidecarAnnotation, metadata.LiveMigration),
		Entry("Istio proxy configuration", "proxy.istio.io/config", metadata.LiveMigration),
		Entry("Istio traffic setting", "traffic.sidecar.istio.io/excludeOutboundPorts", metadata.LiveMigration),
		Entry("Istio interfaces set by KubeVirt", "traffic.sidecar.istio.io/kubevirtInterfaces", metadata.LiveMigration),
		Entry("Istio reroute set by KubeVirt", "istio.io/reroute-virtual-interfaces", metadata.LiveMigration),
		Entry("Istio injector status", "sidecar.istio.io/status", metadata.LiveMigration),
		Entry("Prometheus scrape setting without a VMI", "prometheus.io/scrape", metadata.InPlace),
		Entry("hook sidecars", "hooks.kubevirt.io/hookSidecars", metadata.BootOnly),
		Entry("hook sidecar input", "smbios.vm.kubevirt.io/baseBoardManufacturer", metadata.BootOnly),
		Entry("PCI hole", v1.DisablePCIHole64, metadata.BootOnly),
		Entry("root complex placement", v1.PlacePCIDevicesOnRootComplex, metadata.BootOnly),
		Entry("mergeable memory", v1.MergeableMemory, metadata.BootOnly),
		Entry("memfd", v1.MemfdMemoryBackend, metadata.BootOnly),
		Entry("free page reporting", v1.FreePageReportingDisabledAnnotation, metadata.BootOnly),
		Entry("ignition", v1.IgnitionAnnotation, metadata.BootOnly),
		Entry("image volume digest resolution", v1.ImageVolumeSkipDigestResolutionAnnotation, metadata.BootOnly),
		Entry("kubevirt.io key", v1.VirtualMachineGenerationAnnotation, metadata.Protected),
		Entry("non-root marker", v1.DeprecatedNonRootVMIAnnotation, metadata.Protected),
		Entry("emulator thread parity", v1.EmulatorThreadCompleteToEvenParity, metadata.Protected),
		Entry("kubectl annotation", "kubectl.kubernetes.io/last-applied-configuration", metadata.Protected),
		Entry("descheduler annotation", "descheduler.alpha.kubernetes.io/request-evict-only", metadata.Protected),
		Entry("Multus networks", "k8s.v1.cni.cncf.io/networks", metadata.Protected),
		Entry("Multus default network", "v1.multus-cni.io/default-network", metadata.Protected),
		Entry("OVN-Kubernetes pod networks", "k8s.ovn.org/pod-networks", metadata.Protected),
		Entry("Calico pod IP", "cni.projectcalico.org/podIP", metadata.Protected),
		Entry("OpenShift SCC", "openshift.io/scc", metadata.Protected),
		Entry("velero hook", "pre.hook.backup.velero.io/container", metadata.Protected),
		Entry("velero user setting", "backup.velero.io/backup-volumes", metadata.InPlace),
	)

	Context("AnnotationClassForVMI", func() {
		DescribeTable("Istio sidecar injection", func(vmi *v1.VirtualMachineInstance, expected metadata.Class) {
			Expect(metadata.AnnotationClassForVMI(istio.InjectSidecarAnnotation, vmi)).To(Equal(expected))
		},
			Entry("with masquerade", newVMIWithPodInterface(libvmi.WithMasqueradeBinding()), metadata.LiveMigration),
			Entry("with passt", newVMIWithPodInterface(libvmi.WithPasstBinding()), metadata.BootOnly),
			Entry("with a network binding plugin",
				newVMIWithPodInterface(libvmi.WithBindingPlugin(v1.PluginBinding{Name: "passt"})), metadata.BootOnly,
			),
			Entry("without a pod network", libvmi.New(), metadata.LiveMigration),
		)

		It("treats the Prometheus scrape settings as render-affecting with Istio sidecar injection", func() {
			vmi := libvmi.New(libvmi.WithAnnotation(istio.InjectSidecarAnnotation, "true"))
			Expect(metadata.AnnotationClassForVMI("prometheus.io/scrape", vmi)).To(Equal(metadata.LiveMigration))
			Expect(metadata.AnnotationClassForVMI("prometheus.io/scrape", libvmi.New())).To(Equal(metadata.InPlace))
		})

		It("keeps the class of other annotations", func() {
			Expect(metadata.AnnotationClassForVMI(v1.CustomLibvirtLogFiltersAnnotation, libvmi.New())).To(Equal(metadata.LiveMigration))
			Expect(metadata.AnnotationClassForVMI("example.com/owner", libvmi.New())).To(Equal(metadata.InPlace))
		})
	})

	DescribeTable("StartupPodAnnotationAllowed", func(key string, expected bool) {
		Expect(metadata.StartupPodAnnotationAllowed(key)).To(Equal(expected))
	},
		Entry("ordinary key", "example.com/owner", true),
		Entry("render-affecting key", v1.CustomLibvirtLogFiltersAnnotation, true),
		Entry("kubectl key", "kubectl.kubernetes.io/last-applied-configuration", false),
		Entry("latest observed api version", "kubevirt.io/latest-observed-api-version", false),
		Entry("storage observed api version", "kubevirt.io/storage-observed-api-version", false),
	)

	isInPlace := func(class metadata.Class) bool { return class == metadata.InPlace }
	inPlace := metadata.AnnotationScope(libvmi.New(), isInPlace)

	It("LabelScope and AnnotationScope accept keys by class", func() {
		Expect(metadata.LabelScope(isInPlace)("team")).To(BeTrue())
		Expect(metadata.LabelScope(isInPlace)(metadata.LogVerbosityLabel)).To(BeFalse())
		Expect(inPlace("example.com/owner")).To(BeTrue())
		Expect(inPlace(v1.CustomLibvirtLogFiltersAnnotation)).To(BeFalse())
	})

	It("Class has a readable name", func() {
		Expect(metadata.LiveMigration.String()).To(Equal("LiveMigration"))
	})
})

func newVMIWithPodInterface(binding libvmi.InterfaceOption) *v1.VirtualMachineInstance {
	return libvmi.New(
		libvmi.WithInterface(libvmi.NewInterface(v1.DefaultPodNetwork().Name, binding)),
		libvmi.WithNetwork(v1.DefaultPodNetwork()),
	)
}
