package defaults_test

import (
	"context"
	"runtime"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	v1 "kubevirt.io/api/core/v1"
	cdifake "kubevirt.io/client-go/containerizeddataimporter/fake"
	"kubevirt.io/client-go/kubecli"
	cdiv1beta1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"kubevirt.io/kubevirt/pkg/defaults"
	"kubevirt.io/kubevirt/pkg/libdv"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/testutils"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
)

var _ = Describe("Defaults", func() {
	DescribeTable("should preserve block multi-queue settings during defaulting",
		func(setting, expected *bool) {
			clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			vmi := libvmi.New()
			vmi.Spec.Domain.Devices.BlockMultiQueue = setting

			Expect(defaults.SetDefaultVirtualMachineInstanceSpec(clusterConfig, &vmi.Spec)).To(Succeed())
			Expect(vmi.Spec.Domain.Devices.BlockMultiQueue).To(Equal(expected))
			// Defaulting a second time must preserve the resolved setting.
			Expect(defaults.SetDefaultVirtualMachineInstanceSpec(clusterConfig, &vmi.Spec)).To(Succeed())
			Expect(vmi.Spec.Domain.Devices.BlockMultiQueue).To(Equal(expected))
		},
		Entry("omitted remains unset", nil, nil),
		Entry("explicit true remains true", new(true), new(true)),
		Entry("explicit false remains false", new(false), new(false)),
	)

	Context("vmcoreinfo", func() {
		enabledConfig := func(options *v1.VirtualMachineOptions) *v1.KubeVirtConfiguration {
			return &v1.KubeVirtConfiguration{
				DeveloperConfiguration: &v1.DeveloperConfiguration{
					FeatureGates: []string{featuregate.VMCoreInfo},
				},
				VirtualMachineOptions: options,
			}
		}

		DescribeTable("should be enabled for new VMIs unless disabled by the cluster",
			func(kvConfig *v1.KubeVirtConfiguration, arch string, expected *v1.FeatureState) {
				clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(kvConfig)
				vmi := libvmi.New()
				vmi.Spec.Architecture = arch

				Expect(defaults.SetDefaultVirtualMachineInstance(clusterConfig, vmi)).To(Succeed())
				if expected == nil {
					if vmi.Spec.Domain.Features != nil {
						Expect(vmi.Spec.Domain.Features.Vmcoreinfo).To(BeNil())
					}
					return
				}
				Expect(vmi.Spec.Domain.Features).ToNot(BeNil())
				Expect(vmi.Spec.Domain.Features.Vmcoreinfo).To(Equal(expected))
			},
			Entry("by default", enabledConfig(nil), "amd64", &v1.FeatureState{Enabled: pointer.P(true)}),
			Entry("on arm64", enabledConfig(nil), "arm64", &v1.FeatureState{Enabled: pointer.P(true)}),
			Entry("when disabled cluster-wide", enabledConfig(&v1.VirtualMachineOptions{DisableVMCoreInfo: &v1.DisableVMCoreInfo{}}), "amd64", &v1.FeatureState{Enabled: pointer.P(false)}),
			Entry("on s390x", enabledConfig(nil), "s390x", nil),
			Entry("on s390x when disabled cluster-wide", enabledConfig(&v1.VirtualMachineOptions{DisableVMCoreInfo: &v1.DisableVMCoreInfo{}}), "s390x", &v1.FeatureState{Enabled: pointer.P(false)}),
			Entry("when the feature gate is disabled", &v1.KubeVirtConfiguration{}, "amd64", nil),
			Entry("when the feature gate is disabled but the cluster disables it", &v1.KubeVirtConfiguration{VirtualMachineOptions: &v1.VirtualMachineOptions{DisableVMCoreInfo: &v1.DisableVMCoreInfo{}}}, "amd64", nil),
		)

		It("should preserve an explicit VMI setting", func() {
			clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(enabledConfig(nil))
			vmi := libvmi.New()
			vmi.Spec.Domain.Features = &v1.Features{
				Vmcoreinfo: &v1.FeatureState{Enabled: pointer.P(false)},
			}

			Expect(defaults.SetDefaultVirtualMachineInstance(clusterConfig, vmi)).To(Succeed())
			Expect(vmi.Spec.Domain.Features.Vmcoreinfo).To(Equal(&v1.FeatureState{Enabled: pointer.P(false)}))
		})

		It("should disable an explicit request when the cluster disables it", func() {
			clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(
				enabledConfig(&v1.VirtualMachineOptions{DisableVMCoreInfo: &v1.DisableVMCoreInfo{}}))
			vmi := libvmi.New()
			vmi.Spec.Domain.Features = &v1.Features{
				Vmcoreinfo: &v1.FeatureState{Enabled: pointer.P(true)},
			}

			Expect(defaults.SetDefaultVirtualMachineInstance(clusterConfig, vmi)).To(Succeed())
			Expect(vmi.Spec.Domain.Features.Vmcoreinfo).To(Equal(&v1.FeatureState{Enabled: pointer.P(false)}))
		})
	})

	Context("Architecture", func() {
		Context("VirtualMachine", func() {
			var (
				clusterConfig *virtconfig.ClusterConfig
				virtClient    *kubecli.MockKubevirtClient
			)

			const (
				userProvidedArch     = "userArch"
				templateProvidedArch = "arm64"
				configProvidedArch   = "configArch"
			)

			BeforeEach(func() {
				ctrl := gomock.NewController(GinkgoT())
				virtClient = kubecli.NewMockKubevirtClient(ctrl)
				virtClient.EXPECT().CdiClient().Return(cdifake.NewSimpleClientset()).AnyTimes()

				var kvStore cache.Store
				clusterConfig, _, kvStore = testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
				testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
					Spec: v1.KubeVirtSpec{
						Configuration: v1.KubeVirtConfiguration{},
					},
					Status: v1.KubeVirtStatus{
						DefaultArchitecture: configProvidedArch,
					},
				})
			})

			createDataSource := func() *cdiv1beta1.DataSource {
				GinkgoHelper()
				ds := &cdiv1beta1.DataSource{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "ds",
						Namespace: "ds-namespace",
						Labels: map[string]string{
							"template.kubevirt.io/architecture": templateProvidedArch,
						},
					},
					Spec: cdiv1beta1.DataSourceSpec{},
				}
				ds, err := virtClient.CdiClient().CdiV1beta1().DataSources(ds.Namespace).Create(context.Background(), ds, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				return ds
			}

			It("should ignore unknown arch provided by DataSource", func() {
				ds := createDataSource()
				ds.ObjectMeta.Labels["template.kubevirt.io/architecture"] = "foobar"
				ds, err := virtClient.CdiClient().CdiV1beta1().DataSources(ds.Namespace).Update(context.Background(), ds, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())

				vm := libvmi.NewVirtualMachine(
					libvmi.New(),
					libvmi.WithDataVolumeTemplate(
						libdv.NewDataVolume(
							libdv.WithDataVolumeSourceRef("DataSource", ds.Namespace, ds.Name),
						),
					),
				)
				defaults.SetVirtualMachineDefaults(vm, clusterConfig, virtClient)
				Expect(vm.Spec.Template.Spec.Architecture).To(Equal(configProvidedArch))
			})

			DescribeTable("should default to", func(createVM func() *v1.VirtualMachine, expectedArch string) {
				vm := createVM()
				defaults.SetVirtualMachineDefaults(vm, clusterConfig, virtClient)
				Expect(vm.Spec.Template.Spec.Architecture).To(Equal(expectedArch))
			},
				Entry("user provided value when provided", func() *v1.VirtualMachine {
					ds := createDataSource()
					return libvmi.NewVirtualMachine(
						libvmi.New(
							libvmi.WithArchitecture(userProvidedArch),
						),
						libvmi.WithDataVolumeTemplate(
							libdv.NewDataVolume(
								libdv.WithDataVolumeSourceRef("DataSource", ds.Namespace, ds.Name),
							),
						),
					)
				}, userProvidedArch),
				Entry("referenced DataSource provided architecture label when not provided by user", func() *v1.VirtualMachine {
					ds := createDataSource()
					return libvmi.NewVirtualMachine(
						libvmi.New(),
						libvmi.WithDataVolumeTemplate(
							libdv.NewDataVolume(
								libdv.WithDataVolumeSourceRef("DataSource", ds.Namespace, ds.Name),
							),
						),
					)
				}, templateProvidedArch),
				Entry("referenced DataSource (without namespace) provided architecture label when not provided by user", func() *v1.VirtualMachine {
					const vmNamespace = "vm-namespace"
					ds := &cdiv1beta1.DataSource{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "ds",
							Namespace: vmNamespace,
							Labels: map[string]string{
								"template.kubevirt.io/architecture": templateProvidedArch,
							},
						},
						Spec: cdiv1beta1.DataSourceSpec{},
					}
					ds, err := virtClient.CdiClient().CdiV1beta1().DataSources(vmNamespace).Create(context.Background(), ds, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
					return libvmi.NewVirtualMachine(
						libvmi.New(
							libvmi.WithNamespace(vmNamespace),
						),
						libvmi.WithDataVolumeTemplate(
							libdv.NewDataVolume(
								libdv.WithDataVolumeSourceRef("DataSource", "", ds.Name),
							),
						),
					)
				}, templateProvidedArch),
				Entry("referenced nested DataSource provided architecture label when not provided by user", func() *v1.VirtualMachine {
					nestedDS := &cdiv1beta1.DataSource{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "nested-ds",
							Namespace: "ds-namespace",
							Labels: map[string]string{
								"template.kubevirt.io/architecture": templateProvidedArch,
							},
						},
						Spec: cdiv1beta1.DataSourceSpec{},
					}
					nestedDS, err := virtClient.CdiClient().CdiV1beta1().DataSources(nestedDS.Namespace).Create(
						context.Background(), nestedDS, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
					ds := &cdiv1beta1.DataSource{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "ds",
							Namespace: "ds-namespace",
						},
						Spec: cdiv1beta1.DataSourceSpec{
							Source: cdiv1beta1.DataSourceSource{
								DataSource: &cdiv1beta1.DataSourceRefSourceDataSource{
									Name:      nestedDS.Name,
									Namespace: nestedDS.Namespace,
								},
							},
						},
					}
					ds, err = virtClient.CdiClient().CdiV1beta1().DataSources(ds.Namespace).Create(
						context.Background(), ds, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
					return libvmi.NewVirtualMachine(
						libvmi.New(),
						libvmi.WithDataVolumeTemplate(
							libdv.NewDataVolume(
								libdv.WithDataVolumeSourceRef("DataSource", ds.Namespace, ds.Name),
							),
						),
					)
				}, templateProvidedArch),
				Entry("config arch when not provided by user", func() *v1.VirtualMachine {
					return libvmi.NewVirtualMachine(libvmi.New())
				}, configProvidedArch),
				Entry("runtime arch when not provided by user or config", func() *v1.VirtualMachine {
					clusterConfig, _, _ = testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
					return libvmi.NewVirtualMachine(libvmi.New())
				}, runtime.GOARCH),
			)

			It("should skip DataSource lookup when virtClient is nil", func() {
				ds := createDataSource()
				vm := libvmi.NewVirtualMachine(
					libvmi.New(),
					libvmi.WithDataVolumeTemplate(
						libdv.NewDataVolume(
							libdv.WithDataVolumeSourceRef("DataSource", ds.Namespace, ds.Name),
						),
					),
				)
				Expect(func() {
					defaults.SetVirtualMachineDefaults(vm, clusterConfig, nil)
				}).NotTo(Panic())
				Expect(vm.Spec.Template.Spec.Architecture).To(Equal(configProvidedArch))
			})
		})
	})

	Context("Arm64 bootloader", func() {
		DescribeTable("should correctly default SecureBoot", func(vmi *v1.VirtualMachineInstance, expectedEFI *v1.EFI) {
			defaults.SetArm64Defaults(&vmi.Spec)
			Expect(vmi.Spec.Domain.Firmware).ToNot(BeNil())
			Expect(vmi.Spec.Domain.Firmware.Bootloader).ToNot(BeNil())
			if expectedEFI == nil {
				Expect(vmi.Spec.Domain.Firmware.Bootloader.EFI).To(BeNil())
			} else {
				Expect(vmi.Spec.Domain.Firmware.Bootloader.EFI).ToNot(BeNil())
				Expect(vmi.Spec.Domain.Firmware.Bootloader.EFI.SecureBoot).To(Equal(expectedEFI.SecureBoot))
			}
		},
			Entry("to false when no bootloader is specified",
				libvmi.New(libvmi.WithArchitecture("arm64")),
				&v1.EFI{SecureBoot: pointer.P(false)},
			),
			Entry("preserving SecureBoot when explicitly enabled",
				libvmi.New(libvmi.WithArchitecture("arm64"), libvmi.WithUefi(true)),
				&v1.EFI{SecureBoot: pointer.P(true)},
			),
			Entry("preserving SecureBoot when explicitly disabled",
				libvmi.New(libvmi.WithArchitecture("arm64"), libvmi.WithUefi(false)),
				&v1.EFI{SecureBoot: pointer.P(false)},
			),
			Entry("not setting SecureBoot when bootloader is not EFI",
				func() *v1.VirtualMachineInstance {
					vmi := libvmi.New(libvmi.WithArchitecture("arm64"))
					vmi.Spec.Domain.Firmware = &v1.Firmware{Bootloader: &v1.Bootloader{}}
					return vmi
				}(),
				nil,
			),
			Entry("to false when EFI is set without SecureBoot",
				func() *v1.VirtualMachineInstance {
					vmi := libvmi.New(libvmi.WithArchitecture("arm64"))
					vmi.Spec.Domain.Firmware = &v1.Firmware{Bootloader: &v1.Bootloader{EFI: &v1.EFI{}}}
					return vmi
				}(),
				&v1.EFI{SecureBoot: pointer.P(false)},
			),
		)
	})

	Context("SupportsPCIeHotplug", func() {
		DescribeTable("should report PCIe hotplug support based on architecture and machine type",
			func(arch string, machineType *string, expected bool) {
				spec := &v1.VirtualMachineInstanceSpec{
					Architecture: arch,
				}
				if machineType != nil {
					spec.Domain.Machine = &v1.Machine{Type: *machineType}
				}
				Expect(defaults.SupportsPCIeHotplug(spec)).To(Equal(expected))
			},
			Entry("amd64 with q35", "amd64", pointer.P("pc-q35-3.0"), true),
			Entry("amd64 with no machine type", "amd64", nil, true),
			Entry("amd64 with i440fx", "amd64", pointer.P("pc-i440fx-2.12"), false),
			Entry("arm64 with virt", "arm64", pointer.P("virt"), true),
			Entry("arm64 with versioned virt", "arm64", pointer.P("virt-6.2"), true),
			Entry("arm64 with no machine type", "arm64", nil, true),
			Entry("empty arch with q35", "", pointer.P("pc-q35-3.0"), true),
			Entry("empty arch with no machine type", "", nil, true),
			Entry("s390x", "s390x", nil, false),
			Entry("ppc64le", "ppc64le", nil, false),
		)
	})
})
