package dra_test

/*
These unit tests verify the behaviour of CreateDRAGPUHostDevices,
which converts the DRA-related information stored in KEP-5304 metadata files
into libvirt HostDevice definitions that virt-launcher will add to the
libvirt domain.
*/

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/device/hostdevice/dra"
)

var _ = Describe("CreateDRAGPUHostDevices", func() {
	// vgpuVMI builds a VMI with a single vGPU bound to claim1/req1. A nil display
	// leaves VirtualGPUOptions unset; otherwise the given display options are used.
	vgpuVMI := func(display *v1.VGPUDisplayOptions) *v1.VirtualMachineInstance {
		gpu := v1.GPU{
			Name:         "vgpu1",
			ClaimRequest: &v1.ClaimRequest{ClaimName: "claim1", RequestName: "req1"},
		}
		if display != nil {
			gpu.VirtualGPUOptions = &v1.VGPUOptions{Display: display}
		}
		return &v1.VirtualMachineInstance{
			Name: "testvmi", Namespace: "default",
			Spec: v1.VirtualMachineInstanceSpec{
				ResourceClaims: []v1.VirtualMachineInstanceResourceClaim{{
					Name:              "claim1",
					ResourceClaimName: new("claim1"),
				}},
				Domain: v1.DomainSpec{
					Devices: v1.Devices{GPUs: []v1.GPU{gpu}},
				},
			},
		}
	}

	Context("when the VMI has no GPUs with DRA", func() {
		It("should return an empty slice without error", func() {
			vmi := &v1.VirtualMachineInstance{
				Name:      "testvmi",
				Namespace: "default",
				Spec: v1.VirtualMachineInstanceSpec{
					Domain: v1.DomainSpec{},
				},
			}

			hostDevices, err := dra.CreateDRAGPUHostDevices(vmi, fakeMetadataReader{})
			Expect(err).ToNot(HaveOccurred())
			Expect(hostDevices).To(BeEmpty())
		})
	})

	Context("when the VMI has a physical GPU (PCI) allocated through DRA", func() {
		It("should create exactly one PCI host device", func() {
			pciAddr := "0000:02:00.0"
			reader := fakeMetadataReader{"claim1/req1": pciDevice(pciAddr)}

			vmi := &v1.VirtualMachineInstance{
				Name:      "testvmi",
				Namespace: "default",
				Spec: v1.VirtualMachineInstanceSpec{
					ResourceClaims: []v1.VirtualMachineInstanceResourceClaim{{
						Name:              "claim1",
						ResourceClaimName: new("claim1"),
					}},
					Domain: v1.DomainSpec{
						Devices: v1.Devices{
							GPUs: []v1.GPU{{
								Name: "gpu1",
								ClaimRequest: &v1.ClaimRequest{
									ClaimName:   "claim1",
									RequestName: "req1",
								},
							}},
						},
					},
				},
			}

			hostDevices, err := dra.CreateDRAGPUHostDevices(vmi, reader)
			Expect(err).ToNot(HaveOccurred())
			Expect(hostDevices).To(HaveLen(1))

			dev := hostDevices[0]
			Expect(dev.Type).To(Equal(api.HostDevicePCI))
			Expect(dev.Managed).To(Equal("no"))
			Expect(dev.Mode).To(Equal("subsystem"))
			Expect(dev.Alias).ToNot(BeNil())
			Expect(dev.Alias.GetName()).To(Equal(dra.AliasPrefix + "gpu1"))
			Expect(dev.Source.Address).ToNot(BeNil())
			Expect(dev.Source.Address.Type).To(Equal(api.AddressPCI))
		})
	})

	Context("when the VMI has a virtual GPU (mdev) allocated through DRA", func() {
		It("should create exactly one mdev host device with display enabled", func() {
			uuid := "123e4567-e89b-12d3-a456-426614174000"
			reader := fakeMetadataReader{"claim1/req1": mdevDevice(uuid)}

			vmi := vgpuVMI(nil)

			hostDevices, err := dra.CreateDRAGPUHostDevices(vmi, reader)
			Expect(err).ToNot(HaveOccurred())
			Expect(hostDevices).To(HaveLen(1))

			dev := hostDevices[0]
			Expect(dev.Type).To(Equal(api.HostDeviceMDev))
			Expect(dev.Display).To(Equal("on"))
			Expect(dev.RamFB).To(Equal("on"))
			Expect(dev.Alias.GetName()).To(Equal(dra.AliasPrefix + "vgpu1"))
			Expect(dev.Source.Address).ToNot(BeNil())
			Expect(dev.Source.Address.UUID).To(Equal(uuid))
		})

		It("should not panic and should keep ramfb on when RamFB is present with Enabled unset", func() {
			reader := fakeMetadataReader{"claim1/req1": mdevDevice("223e4567-e89b-12d3-a456-426614174000")}

			vmi := vgpuVMI(&v1.VGPUDisplayOptions{
				Enabled: new(true),
				RamFB:   &v1.FeatureState{Enabled: nil}, // present but unset: used to panic
			})

			hostDevices, err := dra.CreateDRAGPUHostDevices(vmi, reader)
			Expect(err).ToNot(HaveOccurred())
			Expect(hostDevices).To(HaveLen(1))
			Expect(hostDevices[0].Display).To(Equal("on"))
			Expect(hostDevices[0].RamFB).To(Equal("on"))
		})

		It("should keep ramfb off when RamFB.Enabled is false and display is enabled", func() {
			reader := fakeMetadataReader{"claim1/req1": mdevDevice("323e4567-e89b-12d3-a456-426614174000")}

			vmi := vgpuVMI(&v1.VGPUDisplayOptions{
				Enabled: new(true),
				RamFB:   &v1.FeatureState{Enabled: new(false)},
			})

			hostDevices, err := dra.CreateDRAGPUHostDevices(vmi, reader)
			Expect(err).ToNot(HaveOccurred())
			Expect(hostDevices).To(HaveLen(1))
			Expect(hostDevices[0].Display).To(Equal("on"))
			Expect(hostDevices[0].RamFB).To(BeEmpty())
		})

		It("should default display and ramfb to on when both Enabled fields are unset", func() {
			reader := fakeMetadataReader{"claim1/req1": mdevDevice("423e4567-e89b-12d3-a456-426614174000")}

			vmi := vgpuVMI(&v1.VGPUDisplayOptions{
				// Enabled unset (nil)
				RamFB: &v1.FeatureState{}, // Enabled unset (nil)
			})

			hostDevices, err := dra.CreateDRAGPUHostDevices(vmi, reader)
			Expect(err).ToNot(HaveOccurred())
			Expect(hostDevices).To(HaveLen(1))
			Expect(hostDevices[0].Display).To(Equal("on"))
			Expect(hostDevices[0].RamFB).To(Equal("on"))
		})
	})

	Context("when the device has both pciBusID and mdevUUID", func() {
		It("should prefer mdevUUID and create an mdev host device", func() {
			pciAddr := "0000:01:01.0"
			mdevUUID := "abcd1234-e89b-12d3-a456-426614174000"
			reader := fakeMetadataReader{"claim1/req1": mdevDeviceWithParent(mdevUUID, pciAddr)}

			vmi := &v1.VirtualMachineInstance{
				Name:      "testvmi",
				Namespace: "default",
				Spec: v1.VirtualMachineInstanceSpec{
					ResourceClaims: []v1.VirtualMachineInstanceResourceClaim{{
						Name:              "claim1",
						ResourceClaimName: new("claim1"),
					}},
					Domain: v1.DomainSpec{
						Devices: v1.Devices{
							GPUs: []v1.GPU{{
								Name: "vgpu1",
								ClaimRequest: &v1.ClaimRequest{
									ClaimName:   "claim1",
									RequestName: "req1",
								},
							}},
						},
					},
				},
			}

			hostDevices, err := dra.CreateDRAGPUHostDevices(vmi, reader)
			Expect(err).ToNot(HaveOccurred())
			Expect(hostDevices).To(HaveLen(1))

			dev := hostDevices[0]
			Expect(dev.Type).To(Equal(api.HostDeviceMDev), "device with both pciBusID and mdevUUID should be treated as mdev")
			Expect(dev.Source.Address.UUID).To(Equal(mdevUUID))
			Expect(dev.Alias.GetName()).To(Equal(dra.AliasPrefix + "vgpu1"))
			Expect(dev.Display).To(Equal("on"))
			Expect(dev.RamFB).To(Equal("on"))
		})
	})

	Context("when VMI has both a pGPU and a vGPU", func() {
		It("should create one PCI and one mdev host device", func() {
			pciAddr := "0000:00:01.0"
			vgpuPCIAddr := "0000:01:01.0"
			mdevUUID := "deadbeef-e89b-12d3-a456-426614174000"
			reader := fakeMetadataReader{
				"pgpu-claim/gpu":  pciDevice(pciAddr),
				"vgpu-claim/vgpu": mdevDeviceWithParent(mdevUUID, vgpuPCIAddr),
			}

			vmi := &v1.VirtualMachineInstance{
				Name:      "testvmi",
				Namespace: "default",
				Spec: v1.VirtualMachineInstanceSpec{
					ResourceClaims: []v1.VirtualMachineInstanceResourceClaim{
						{Name: "pgpu", ResourceClaimName: new("pgpu-claim")},
						{Name: "vgpu", ResourceClaimName: new("vgpu-claim")},
					},
					Domain: v1.DomainSpec{
						Devices: v1.Devices{
							GPUs: []v1.GPU{
								{
									Name: "pgpu0",
									ClaimRequest: &v1.ClaimRequest{
										ClaimName:   "pgpu",
										RequestName: "gpu",
									},
								},
								{
									Name: "vgpu0",
									ClaimRequest: &v1.ClaimRequest{
										ClaimName:   "vgpu",
										RequestName: "vgpu",
									},
								},
							},
						},
					},
				},
			}

			hostDevices, err := dra.CreateDRAGPUHostDevices(vmi, reader)
			Expect(err).ToNot(HaveOccurred())
			Expect(hostDevices).To(HaveLen(2))

			var pciDev, mdevDev *api.HostDevice
			for i := range hostDevices {
				switch hostDevices[i].Type {
				case api.HostDevicePCI:
					pciDev = &hostDevices[i]
				case api.HostDeviceMDev:
					mdevDev = &hostDevices[i]
				}
			}

			Expect(pciDev).ToNot(BeNil(), "expected a PCI host device for the pGPU")
			Expect(pciDev.Alias.GetName()).To(Equal(dra.AliasPrefix + "pgpu0"))
			Expect(pciDev.Managed).To(Equal("no"))
			Expect(pciDev.Mode).To(Equal("subsystem"))

			Expect(mdevDev).ToNot(BeNil(), "expected an mdev host device for the vGPU")
			Expect(mdevDev.Alias.GetName()).To(Equal(dra.AliasPrefix + "vgpu0"))
			Expect(mdevDev.Source.Address.UUID).To(Equal(mdevUUID))
			Expect(mdevDev.Mode).To(Equal("subsystem"))
		})
	})

	Context("validation errors", func() {
		It("should return an error when metadata is missing for a DRA GPU", func() {
			pciAddr := "0000:02:00.0"
			reader := fakeMetadataReader{"claim1/req1": pciDevice(pciAddr)}

			vmi := &v1.VirtualMachineInstance{
				Name:      "testvmi",
				Namespace: "default",
				Spec: v1.VirtualMachineInstanceSpec{
					ResourceClaims: []v1.VirtualMachineInstanceResourceClaim{
						{Name: "claim1", ResourceClaimName: new("claim1")},
						{Name: "claim2", ResourceClaimName: new("claim2")},
					},
					Domain: v1.DomainSpec{
						Devices: v1.Devices{
							GPUs: []v1.GPU{
								{
									Name: "gpu1",
									ClaimRequest: &v1.ClaimRequest{
										ClaimName:   "claim1",
										RequestName: "req1",
									},
								},
								{
									Name: "gpu2",
									ClaimRequest: &v1.ClaimRequest{
										ClaimName:   "claim2",
										RequestName: "req2",
									},
								},
							},
						},
					},
				},
			}

			hostDevices, err := dra.CreateDRAGPUHostDevices(vmi, reader)
			Expect(err).To(HaveOccurred())
			Expect(hostDevices).To(BeNil())
		})
	})
})
