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
	"maps"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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

	DescribeTable("Reconcile", func(desired, current, expected map[string]string) {
		currentCopy := maps.Clone(current)

		Expect(metadata.Reconcile(desired, current, inPlace)).To(Equal(expected))
		Expect(current).To(Equal(currentCopy), "the current map must not be modified")
		Expect(metadata.Differs(desired, current, inPlace)).To(Equal(!maps.Equal(expected, current)))
	},
		Entry("adds a key",
			map[string]string{"team": "a"}, map[string]string{},
			map[string]string{"team": "a"},
		),
		Entry("updates a key",
			map[string]string{"team": "b"}, map[string]string{"team": "a"},
			map[string]string{"team": "b"},
		),
		Entry("removes a key that is not desired, whoever added it",
			map[string]string{}, map[string]string{"team": "a", "added.example.com/by": "someone"},
			map[string]string{},
		),
		Entry("keeps keys outside the scope",
			map[string]string{v1.CustomLibvirtLogFiltersAnnotation: "1:*"},
			map[string]string{v1.VirtualMachineGenerationAnnotation: "1", "k8s.ovn.org/pod-networks": "{}"},
			map[string]string{v1.VirtualMachineGenerationAnnotation: "1", "k8s.ovn.org/pod-networks": "{}"},
		),
		Entry("does nothing when the scope matches",
			map[string]string{"team": "a"}, map[string]string{"team": "a", "kubevirt.io/nodeName": "node01"},
			map[string]string{"team": "a", "kubevirt.io/nodeName": "node01"},
		),
		Entry("returns an empty map for nil input",
			nil, nil,
			map[string]string{},
		),
	)

	DescribeTable("ChangedSinceStart", func(desired, started, current map[string]string, expected bool) {
		Expect(metadata.ChangedSinceStart(desired, started, current, inPlace)).To(Equal(expected))
	},
		Entry("when a value changed since start and differs from the current value",
			map[string]string{"team": "b"}, map[string]string{"team": "a"}, map[string]string{"team": "a"}, true),
		Entry("when a key was added since start",
			map[string]string{"team": "a"}, nil, nil, true),
		Entry("when a key was removed since start",
			nil, map[string]string{"team": "a"}, map[string]string{"team": "a"}, true),
		Entry("not when the current value is already desired",
			map[string]string{"team": "b"}, map[string]string{"team": "a"}, map[string]string{"team": "b"}, false),
		Entry("not when the desired value did not change since start",
			map[string]string{"team": "a"}, map[string]string{"team": "a"}, map[string]string{"team": "b"}, false),
		Entry("not for a key that was only added to the current metadata",
			nil, nil, map[string]string{"added.example.com/by": "someone"}, false),
		Entry("not for a key outside the scope",
			map[string]string{v1.CustomLibvirtLogFiltersAnnotation: "b"}, nil, nil, false),
	)

	Context("rendered inputs", func() {
		const (
			appliedFilters = "3:remote 1:*"
			desiredFilters = "3:util.json 1:*"
		)

		newPod := func(labels, annotations map[string]string) *k8sv1.Pod {
			return &k8sv1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations}}
		}

		It("RenderedInputsOf returns only the render-affecting keys", func() {
			vmi := libvmi.New(
				libvmi.WithLabel("example.com/team", "a"),
				libvmi.WithLabel(metadata.LogVerbosityLabel, "6"),
				libvmi.WithAnnotation(v1.CustomLibvirtLogFiltersAnnotation, appliedFilters),
				libvmi.WithAnnotation(v1.DisablePCIHole64, "true"),
				libvmi.WithAnnotation("example.com/owner", "b"),
			)
			Expect(metadata.RenderedInputsOf(vmi)).To(Equal(metadata.RenderedInputs{
				Labels:      map[string]string{metadata.LogVerbosityLabel: "6"},
				Annotations: map[string]string{v1.CustomLibvirtLogFiltersAnnotation: appliedFilters},
			}))
		})

		It("encodes inputs so that they can be read back from the pod", func() {
			inputs := metadata.RenderedInputs{
				Labels:      map[string]string{metadata.DebugLogsLabel: "true"},
				Annotations: map[string]string{v1.CustomLibvirtLogFiltersAnnotation: appliedFilters},
			}
			decoded, listed, err := metadata.PodRenderedInputs(newPod(nil, map[string]string{
				metadata.RenderAffectingMetadataAnnotation: inputs.Encode(),
			}))
			Expect(err).ToNot(HaveOccurred())
			Expect(listed).To(BeTrue())
			Expect(decoded).To(Equal(inputs))
		})

		It("encodes empty inputs", func() {
			Expect(metadata.RenderedInputs{}.Encode()).To(Equal("{}"))
		})

		It("reports an undecodable value", func() {
			_, listed, err := metadata.PodRenderedInputs(newPod(nil, map[string]string{
				metadata.RenderAffectingMetadataAnnotation: "not-json",
			}))
			Expect(listed).To(BeTrue())
			Expect(err).To(HaveOccurred())
		})

		DescribeTable("RenderedInputsChanged with a pod that lists its inputs", func(vmiAnnotations, rendered map[string]string, expected bool) {
			vmi := libvmi.New()
			vmi.Annotations = vmiAnnotations
			pod := newPod(nil, map[string]string{
				metadata.RenderAffectingMetadataAnnotation: metadata.RenderedInputs{Annotations: rendered}.Encode(),
			})
			Expect(metadata.RenderedInputsChanged(vmi, pod)).To(Equal(expected))
		},
			Entry("not when the inputs match",
				map[string]string{v1.CustomLibvirtLogFiltersAnnotation: appliedFilters, "example.com/owner": "b"},
				map[string]string{v1.CustomLibvirtLogFiltersAnnotation: appliedFilters},
				false,
			),
			Entry("when a value changed",
				map[string]string{v1.CustomLibvirtLogFiltersAnnotation: desiredFilters},
				map[string]string{v1.CustomLibvirtLogFiltersAnnotation: appliedFilters},
				true,
			),
			Entry("when a key was added",
				map[string]string{v1.CustomLibvirtLogFiltersAnnotation: desiredFilters},
				nil,
				true,
			),
			Entry("when a key was removed",
				nil,
				map[string]string{v1.CustomLibvirtLogFiltersAnnotation: appliedFilters},
				true,
			),
			Entry("when an Istio key changed",
				map[string]string{istio.InjectSidecarAnnotation: "true"},
				nil,
				true,
			),
		)

		DescribeTable("RenderedInputsChanged for labels", func(vmiLabels, renderedLabels, podLabels map[string]string, listed, expected bool) {
			vmi := libvmi.New()
			vmi.Labels = vmiLabels
			pod := newPod(podLabels, nil)
			if listed {
				pod.Annotations = map[string]string{
					metadata.RenderAffectingMetadataAnnotation: metadata.RenderedInputs{Labels: renderedLabels}.Encode(),
				}
			}
			Expect(metadata.RenderedInputsChanged(vmi, pod)).To(Equal(expected))
		},
			Entry("when a listed label changed",
				map[string]string{metadata.DebugLogsLabel: "true"}, nil, nil, true, true),
			Entry("not when a listed label matches",
				map[string]string{metadata.DebugLogsLabel: "true", "team": "a"},
				map[string]string{metadata.DebugLogsLabel: "true"}, nil, true, false),
			Entry("when a label of a pod rendered by an earlier version differs",
				map[string]string{metadata.LogVerbosityLabel: "6"}, nil,
				map[string]string{metadata.LogVerbosityLabel: "2"}, false, true),
			Entry("not when a label of a pod rendered by an earlier version matches",
				map[string]string{metadata.LogVerbosityLabel: "6"}, nil,
				map[string]string{metadata.LogVerbosityLabel: "6", "kubevirt.io": "virt-launcher"}, false, false),
		)

		DescribeTable("RenderedInputsChanged with a pod rendered by an earlier version", func(
			vmiAnnotations, podAnnotations map[string]string, expected bool,
		) {
			vmi := libvmi.New()
			vmi.Annotations = vmiAnnotations
			Expect(metadata.RenderedInputsChanged(vmi, newPod(nil, podAnnotations))).To(Equal(expected))
		},
			Entry("not when the pod carries the same keys",
				map[string]string{v1.CustomLibvirtLogFiltersAnnotation: appliedFilters},
				map[string]string{v1.CustomLibvirtLogFiltersAnnotation: appliedFilters, "kubevirt.io/domain": "testvmi"},
				false,
			),
			Entry("when a value differs",
				map[string]string{v1.CustomLibvirtLogFiltersAnnotation: desiredFilters},
				map[string]string{v1.CustomLibvirtLogFiltersAnnotation: appliedFilters},
				true,
			),
			Entry("when the pod has a key the VMI does not have",
				nil,
				map[string]string{v1.CustomLibvirtLogFiltersAnnotation: appliedFilters},
				true,
			),
			Entry("not for keys that the Istio sidecar injector may change",
				map[string]string{istio.InjectSidecarAnnotation: "true", "prometheus.io/scrape": "true"},
				map[string]string{istio.InjectSidecarAnnotation: "true", "prometheus.io/scrape": "false", istio.NativeSidecarAnnotation: "true"},
				false,
			),
		)
	})

	It("MirrorKeys copies and removes only the listed keys", func() {
		target := map[string]string{"a": "old", "b": "keep", "c": "drop"}
		metadata.MirrorKeys([]string{"a", "c", "d"}, map[string]string{"a": "new", "d": "added"}, target)
		Expect(target).To(Equal(map[string]string{"a": "new", "b": "keep", "d": "added"}))
	})
})

func newVMIWithPodInterface(binding libvmi.InterfaceOption) *v1.VirtualMachineInstance {
	return libvmi.New(
		libvmi.WithInterface(libvmi.NewInterface(v1.DefaultPodNetwork().Name, binding)),
		libvmi.WithNetwork(v1.DefaultPodNetwork()),
	)
}
