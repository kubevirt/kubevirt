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

package api

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"strings"
	"text/template"

	ginkgo "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"
)

var (
	//go:embed testdata/domain_x86_64.xml.tmpl
	exampleXML                   string
	exampleXMLwithNoneMemballoon string

	//go:embed testdata/domain_arm64.xml.tmpl
	exampleXMLarm64                   string
	exampleXMLarm64withNoneMemballoon string

	//go:embed testdata/domain_numa_topology.xml
	domainNumaTopology []byte

	//go:embed testdata/cpu_pinning.xml
	cpuPinningXML []byte
)

const (
	argNoMemBalloon     = `<memballoon model="none"></memballoon>`
	argMemBalloonVirtio = `<memballoon model="virtio">
      <stats period="10"></stats>
    </memballoon>`
)

var _ = ginkgo.Describe("Schema", func() {
	ginkgo.It("should preserve ARM64 UEFI variable storage when reading and copying domain XML", func() {
		const domainXML = `<domain><os firmware="efi">
			<type arch="aarch64" machine="virt">hvm</type>
			<loader readonly="yes" type="rom">/usr/share/edk2/aarch64/QEMU_EFI.qemuvars.fd</loader>
			<varstore path="/var/run/kubevirt-private/libvirt/qemu/nvram/testvmi_VARS.json" template="/usr/share/edk2/aarch64/vars.secboot.json"/>
		</os></domain>`
		var domain DomainSpec
		Expect(xml.Unmarshal([]byte(domainXML), &domain)).To(Succeed())
		expectedVarStore := &VarStore{
			Path:     "/var/run/kubevirt-private/libvirt/qemu/nvram/testvmi_VARS.json",
			Template: "/usr/share/edk2/aarch64/vars.secboot.json",
		}
		Expect(domain.OS.VarStore).To(Equal(expectedVarStore))

		copiedDomain := domain.DeepCopy()
		domain.OS.VarStore.Path = "/changed.json"
		Expect(copiedDomain.OS.VarStore).To(Equal(expectedVarStore))
		xmlBytes, err := xml.Marshal(copiedDomain)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(xmlBytes)).To(ContainSubstring(`<varstore path="/var/run/kubevirt-private/libvirt/qemu/nvram/testvmi_VARS.json" template="/usr/share/edk2/aarch64/vars.secboot.json"></varstore>`))
	})

	templateToString := func(templateStr, templateInput string) string {
		tmpl, err := template.New("schema").Parse(templateStr)
		Expect(err).ToNot(HaveOccurred())
		buf := bytes.Buffer{}
		err = tmpl.Execute(&buf, templateInput)
		Expect(err).ToNot(HaveOccurred())
		return strings.TrimSpace(buf.String())
	}

	exampleXMLwithNoneMemballoon = templateToString(exampleXML, argNoMemBalloon)
	exampleXML = templateToString(exampleXML, argMemBalloonVirtio)

	exampleXMLarm64withNoneMemballoon = templateToString(exampleXMLarm64, argNoMemBalloon)
	exampleXMLarm64 = templateToString(exampleXMLarm64, argMemBalloonVirtio)

	//The example domain should stay in sync to the xml above
	var exampleDomain *Domain
	var exampleDomainWithMemballonDevice *Domain

	ginkgo.BeforeEach(func() {
		exampleDomain = NewMinimalDomainWithNS("mynamespace", "testvmi")
		exampleDomain.Spec.Devices.Disks = []Disk{
			{Type: "network",
				Device: "disk",
				Driver: &DiskDriver{Name: "qemu",
					Type: "raw"},
				Source: DiskSource{Protocol: "iscsi",
					Name: "iqn.2013-07.com.example:iscsi-nopool/2",
					Host: &DiskSourceHost{Name: "example.com", Port: "3260"}},
				Target: DiskTarget{Device: "vda"},
				Alias:  NewUserDefinedAlias("mydisk"),
			},
			{Type: "file",
				Device: "disk",
				Driver: &DiskDriver{Name: "qemu",
					Type: "raw"},
				Source: DiskSource{
					File: "/var/run/libvirt/cloud-init-dir/mynamespace/testvmi/noCloud.iso",
				},
				Target: DiskTarget{Device: "vdb"},
				Alias:  NewUserDefinedAlias("mydisk1"),
			},
			{Type: "block",
				Device: "disk",
				Driver: &DiskDriver{Name: "qemu",
					Type: "raw"},
				Source: DiskSource{
					Dev: "/dev/testdev",
				},
				Target: DiskTarget{Device: "vdc"},
				Alias:  NewUserDefinedAlias("mydisk2"),
			},
		}

		exampleDomain.Spec.Devices.Inputs = []Input{
			{
				Type:  "tablet",
				Bus:   v1.VirtIO,
				Alias: NewUserDefinedAlias("tablet0"),
			},
		}

		var heads uint = 1
		var vram uint = 16384
		exampleDomain.Spec.Devices.Video = []Video{
			{Model: VideoModel{Type: "vga", Heads: &heads, VRam: &vram}},
		}
		exampleDomain.Spec.Devices.Consoles = []Console{
			{Type: "pty"},
		}
		exampleDomain.Spec.Devices.Watchdogs = []Watchdog{
			{
				Model:  "i6300esb",
				Action: "poweroff",
				Alias:  NewUserDefinedAlias("mywatchdog"),
			},
		}
		exampleDomain.Spec.Devices.Rng = &Rng{
			Model:   v1.VirtIO,
			Backend: &RngBackend{Source: "/dev/urandom", Model: "random"},
		}
		exampleDomain.Spec.Devices.Controllers = []Controller{
			{
				Type:  "raw",
				Model: "none",
				Index: "0",
			},
		}
		exampleDomain.Spec.Features = &Features{
			ACPI: &FeatureEnabled{},
			SMM:  &FeatureEnabled{},
			KVM: &FeatureKVM{
				Hidden:        &FeatureState{State: "on"},
				HintDedicated: &FeatureState{State: "on"},
			},
			PVSpinlock: &FeaturePVSpinlock{State: "off"},
			PMU:        &FeatureState{State: "off"},
			VMCoreInfo: &FeatureState{State: "on"},
		}
		exampleDomain.Spec.SysInfo = []SysInfo{
			{
				Type: "smbios",
				System: []Entry{
					{Name: "uuid", Value: "e4686d2c-6e8d-4335-b8fd-81bee22f4814"},
				},
			},
		}
		exampleDomain.Spec.CPU.Topology = &CPUTopology{
			Sockets: 1,
			Cores:   2,
			Threads: 1,
		}
		exampleDomain.Spec.VCPU = &VCPU{
			Placement: "static",
			CPUs:      2,
		}
		exampleDomain.Spec.CPU.Mode = "custom"
		exampleDomain.Spec.CPU.Model = "Conroe"
		exampleDomain.Spec.CPU.Features = []CPUFeature{
			{
				Name:   "pcid",
				Policy: "require",
			},
			{
				Name:   "monitor",
				Policy: "disable",
			},
		}
		exampleDomain.Spec.Metadata.KubeVirt.UID = "f4686d2c-6e8d-4335-b8fd-81bee22f4814"
		exampleDomain.Spec.Metadata.KubeVirt.GracePeriod = &GracePeriodMetadata{}
		exampleDomain.Spec.Metadata.KubeVirt.GracePeriod.DeletionGracePeriodSeconds = 5
		exampleDomain.Spec.IOThreads = &IOThreads{IOThreads: 2}
		exampleDomain.Spec.Devices.Ballooning = &MemBalloon{Model: v1.VirtIO, Stats: &Stats{Period: 10}}
		exampleDomainWithMemballonDevice = exampleDomain.DeepCopy()
		exampleDomainWithMemballonDevice.Spec.Devices.Ballooning = &MemBalloon{Model: "none"}
	})

	ginkgo.Context("With schema", func() {
		ginkgo.It("Generate expected libvirt xml", func() {
			domain := NewMinimalDomainSpec("mynamespace_testvmi")
			buf, err := xml.Marshal(domain)
			Expect(err).ToNot(HaveOccurred())

			newDomain := DomainSpec{}
			Expect(xml.Unmarshal(buf, &newDomain)).To(Succeed())

			domain.XMLName.Local = "domain"
			Expect(newDomain).To(Equal(*domain))
		})
	})

	ginkgo.Context("With domain JSON on the virt-launcher to virt-handler channel", func() {
		// Pre-upgrade virt-launchers encode SysInfo as a single object, and
		// notify-server drops the whole event if it fails to unmarshal.
		ginkgo.It("should not reject a sysinfo encoded by an older virt-launcher", func() {
			legacy := []byte(`{"Name":"testvmi","SysInfo":{"Type":"smbios",` +
				`"System":[{"Name":"uuid","Value":"e4686d2c-6e8d-4335-b8fd-81bee22f4814"}]}}`)

			newDomain := DomainSpec{}
			Expect(json.Unmarshal(legacy, &newDomain)).To(Succeed())
			Expect(newDomain.Name).To(Equal("testvmi"), "the rest of the domain must still be decoded")
			Expect(newDomain.SysInfo).To(BeEmpty(), "the legacy key is ignored rather than type-matched")
		})

		ginkgo.It("should round-trip the current sysinfo list", func() {
			spec := DomainSpec{
				Name: "testvmi",
				SysInfo: []SysInfo{
					{Type: "smbios", System: []Entry{{Name: "uuid", Value: "e4686d2c-6e8d-4335-b8fd-81bee22f4814"}}},
					{Type: "fwcfg", Entries: []Entry{{Name: "opt/org.seabios/pci64", Value: "no"}}},
				},
			}

			buf, err := json.Marshal(spec)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(buf)).To(ContainSubstring(`"sysinfoList"`))

			newDomain := DomainSpec{}
			Expect(json.Unmarshal(buf, &newDomain)).To(Succeed())
			Expect(newDomain.SysInfo).To(Equal(spec.SysInfo))
		})
	})

	unmarshalTest := func(arch, domainStr string, domain *Domain) {
		NewDefaulter(arch).SetObjectDefaults_Domain(domain)
		newDomain := DomainSpec{}
		Expect(xml.Unmarshal([]byte(domainStr), &newDomain)).To(Succeed())
		newDomain.XMLName.Local = ""
		newDomain.XmlNS = "http://libvirt.org/schemas/domain/qemu/1.0"

		// XMLName is applied during unmarshal but not in original domain
		for i := range newDomain.Devices.Disks {
			newDomain.Devices.Disks[i].XMLName.Local = ""
		}

		Expect(newDomain).To(Equal(domain.Spec))
	}

	marshalTest := func(arch, domainStr string, domain *Domain) {
		NewDefaulter(arch).SetObjectDefaults_Domain(domain)
		buf, err := xml.MarshalIndent(domain.Spec, "", "  ")
		Expect(err).ToNot(HaveOccurred())
		Expect(string(buf)).To(Equal(domainStr))
	}
	ginkgo.Context("With example schema", func() {
		ginkgo.DescribeTable("Unmarshal into struct", func(arch string, domainStr string) {
			unmarshalTest(arch, domainStr, exampleDomain)
		},
			ginkgo.Entry("for arm64", "arm64", exampleXMLarm64),
			ginkgo.Entry("for amd64", "amd64", exampleXML),
		)
		ginkgo.DescribeTable("Marshal into xml", func(arch string, domainStr string) {
			marshalTest(arch, domainStr, exampleDomain)
		},
			ginkgo.Entry("for arm64", "arm64", exampleXMLarm64),
			ginkgo.Entry("for amd64", "amd64", exampleXML),
		)

		ginkgo.DescribeTable("Unmarshal into struct", func(arch string, domainStr string) {
			unmarshalTest(arch, domainStr, exampleDomainWithMemballonDevice)
		},
			ginkgo.Entry("for arm64 and Memballoon device is specified", "arm64", exampleXMLarm64withNoneMemballoon),
			ginkgo.Entry("for amd64 and Memballoon device is specified", "amd64", exampleXMLwithNoneMemballoon),
		)
		ginkgo.DescribeTable("Marshal into xml", func(arch string, domainStr string) {
			marshalTest(arch, domainStr, exampleDomainWithMemballonDevice)
		},
			ginkgo.Entry("for arm64 and Memballoon device is specified", "arm64", exampleXMLarm64withNoneMemballoon),
			ginkgo.Entry("for amd64 and Memballoon device is specified", "amd64", exampleXMLwithNoneMemballoon),
		)
	})

	ginkgo.Context("With numa topology", func() {
		ginkgo.It("should marshal and unmarshal the values", func() {
			spec := &DomainSpec{}
			mem3 := uint64(3)
			expectedSpec := &DomainSpec{
				CPU: CPU{NUMA: &NUMA{Cells: []NUMACell{
					{ID: "0", CPUs: "0-1", Memory: &mem3, Unit: "GiB"},
					{ID: "1", CPUs: "2-3", Memory: &mem3, Unit: "GiB"},
				}}},
				CPUTune: &CPUTune{
					VCPUPin: []CPUTuneVCPUPin{
						{VCPU: 0, CPUSet: "1"},
						{VCPU: 1, CPUSet: "5"},
						{VCPU: 2, CPUSet: "2"},
						{VCPU: 3, CPUSet: "6"},
					},
				},
				NUMATune: &NUMATune{
					Memory: NumaTuneMemory{
						Mode:    "strict",
						NodeSet: "1-2",
					},
					MemNodes: []MemNode{
						{CellID: 0, Mode: "strict", NodeSet: "1"},
						{CellID: 2, Mode: "preferred", NodeSet: "2"},
					},
				},
			}
			Expect(xml.Unmarshal(domainNumaTopology, spec)).To(Succeed())
			Expect(spec.NUMATune).To(Equal(expectedSpec.NUMATune))
			Expect(spec.CPUTune).To(Equal(expectedSpec.CPUTune))
			Expect(spec.CPU).To(Equal(expectedSpec.CPU))
		})

	})

	ginkgo.Context("With cpu pinning", func() {
		var exampleCpuTune = CPUTune{
			VCPUPin: []CPUTuneVCPUPin{
				{
					VCPU:   0,
					CPUSet: "1",
				},
				{
					VCPU:   1,
					CPUSet: "5",
				},
			},
			IOThreadPin: []CPUTuneIOThreadPin{
				{
					IOThread: 0,
					CPUSet:   "1",
				},
				{
					IOThread: 1,
					CPUSet:   "5",
				},
			},
			EmulatorPin: &CPUEmulatorPin{
				CPUSet: "6",
			},
		}

		ginkgo.It("Unmarshal into struct", func() {
			newCpuTune := CPUTune{}
			Expect(xml.Unmarshal(cpuPinningXML, &newCpuTune)).To(Succeed())
			Expect(newCpuTune).To(Equal(exampleCpuTune))
		})
	})

	ginkgo.Context("With vsock", func() {
		ginkgo.It("Generate expected libvirt xml", func() {
			domain := NewMinimalDomainSpec("mynamespace_testvmi")
			domain.Devices.VSOCK = &VSOCK{
				Model: "virtio",
				CID: CID{
					Auto:    "no",
					Address: 3,
				},
			}
			buf, err := xml.Marshal(domain)
			Expect(err).ToNot(HaveOccurred())

			newDomain := DomainSpec{}
			err = xml.Unmarshal(buf, &newDomain)
			Expect(err).ToNot(HaveOccurred())

			domain.XMLName.Local = "domain"
			Expect(newDomain).To(Equal(*domain))
		})
	})
})

var testAliasName = "alias0"
var exampleXMLnonUserDefinedAlias = `<Alias name="alias0"></Alias>`
var exampleXMLUserDefinedAlias = `<Alias name="ua-alias0"></Alias>`
var exampleJSONnonUserDefinedAlias = `{"Name":"alias0","UserDefined":false}`
var exampleJSONuserDefinedAlias = `{"Name":"alias0","UserDefined":true}`

func newLibvirtManagedAlias(aliasName string) *Alias {
	return &Alias{name: aliasName}
}

var _ = ginkgo.Describe("XML marshal of domain device", func() {
	ginkgo.It("should not add user alias prefix to the name of a non-user-defined alias", func() {
		alias := newLibvirtManagedAlias(testAliasName)
		xmlBytes, err := xml.Marshal(alias)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(xmlBytes)).To(Equal(exampleXMLnonUserDefinedAlias))
		newAlias := &Alias{}
		Expect(xml.Unmarshal(xmlBytes, newAlias)).To(Succeed())
		Expect(newAlias.GetName()).To(Equal(testAliasName))
		Expect(newAlias.IsUserDefined()).To(BeFalse())
	})
	ginkgo.It("should add user alias prefix to the name of a user-defined alias", func() {
		alias := NewUserDefinedAlias(testAliasName)
		xmlBytes, err := xml.Marshal(alias)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(xmlBytes)).To(Equal(exampleXMLUserDefinedAlias))
		newAlias := &Alias{}
		Expect(xml.Unmarshal(xmlBytes, newAlias)).To(Succeed())
		Expect(newAlias.GetName()).To(Equal(testAliasName))
		Expect(newAlias.IsUserDefined()).To(BeTrue())
	})
})

var _ = ginkgo.Describe("JSON marshal of the alias of a domain device", func() {
	ginkgo.It("should deal with package-private struct members for non-user-defined alias", func() {
		alias := newLibvirtManagedAlias(testAliasName)
		jsonBytes, err := json.Marshal(alias)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(jsonBytes)).To(Equal(exampleJSONnonUserDefinedAlias))
		newAlias := &Alias{}
		Expect(json.Unmarshal(jsonBytes, newAlias)).To(Succeed())
		Expect(newAlias.GetName()).To(Equal(testAliasName))
		Expect(newAlias.IsUserDefined()).To(BeFalse())
	})
	ginkgo.It("should deal with package-private struct members for user-defined alias", func() {
		alias := NewUserDefinedAlias(testAliasName)
		jsonBytes, err := json.Marshal(alias)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(jsonBytes)).To(Equal(exampleJSONuserDefinedAlias))
		newAlias := &Alias{}
		Expect(json.Unmarshal(jsonBytes, newAlias)).To(Succeed())
		Expect(newAlias.GetName()).To(Equal(testAliasName))
		Expect(newAlias.IsUserDefined()).To(BeTrue())
	})
})

var _ = ginkgo.Describe("LaunchSecurity SEV-SNP", func() {
	ginkgo.Context("LaunchSecurity round-trip", func() {
		// dhCert and session are SEV-only and quoteGenerationService is TDX-only,
		// so they are deliberately left unset here.
		ginkgo.It("should round-trip SEV-SNP launch security with every SEV-SNP field", func() {
			launchSecurity := &LaunchSecurity{
				Type:            "sev-snp",
				KernelHashes:    "yes",
				Policy:          "0x30000",
				Cbitpos:         "51",
				ReducedPhysBits: "1",
			}

			xmlBytes, err := xml.Marshal(launchSecurity)
			Expect(err).ToNot(HaveOccurred())

			// type and kernelHashes must be attributes, the rest child elements.
			expectedXML := `<LaunchSecurity type="sev-snp" kernelHashes="yes">` +
				`<cbitpos>51</cbitpos><reducedPhysBits>1</reducedPhysBits><policy>0x30000</policy>` +
				`</LaunchSecurity>`
			Expect(string(xmlBytes)).To(Equal(expectedXML))

			var unmarshalled LaunchSecurity
			err = xml.Unmarshal(xmlBytes, &unmarshalled)
			Expect(err).ToNot(HaveOccurred())

			expectedLaunchSecurity := LaunchSecurity{
				Type:            "sev-snp",
				KernelHashes:    "yes",
				Policy:          "0x30000",
				Cbitpos:         "51",
				ReducedPhysBits: "1",
			}
			Expect(unmarshalled).To(Equal(expectedLaunchSecurity))
		})

		ginkgo.It("should round-trip SEV-SNP launch security with minimal fields", func() {
			launchSecurity := &LaunchSecurity{
				Type:   "sev-snp",
				Policy: "0x30000",
			}

			xmlBytes, err := xml.Marshal(launchSecurity)
			Expect(err).ToNot(HaveOccurred())

			// Verify minimal XML format
			expectedXML := `<LaunchSecurity type="sev-snp"><policy>0x30000</policy></LaunchSecurity>`
			Expect(string(xmlBytes)).To(Equal(expectedXML))

			var unmarshalled LaunchSecurity
			err = xml.Unmarshal(xmlBytes, &unmarshalled)
			Expect(err).ToNot(HaveOccurred())

			expectedLaunchSecurity := LaunchSecurity{
				Type:   "sev-snp",
				Policy: "0x30000",
			}
			Expect(unmarshalled).To(Equal(expectedLaunchSecurity))
		})

		ginkgo.It("should round-trip SEV vs SEV-SNP configurations", func() {
			sevConfig := &LaunchSecurity{
				Type:    "sev",
				Policy:  "0x0001",
				DHCert:  "test-dh-cert",
				Session: "test-session",
			}

			snpConfig := &LaunchSecurity{
				Type:   "sev-snp",
				Policy: "0x30000",
			}

			// Test SEV round-trip
			sevXML, err := xml.Marshal(sevConfig)
			Expect(err).ToNot(HaveOccurred())
			var sevUnmarshalled LaunchSecurity
			Expect(xml.Unmarshal(sevXML, &sevUnmarshalled)).To(Succeed())
			sevExpected := LaunchSecurity{
				Type:    "sev",
				Policy:  "0x0001",
				DHCert:  "test-dh-cert",
				Session: "test-session",
			}
			Expect(sevUnmarshalled).To(Equal(sevExpected))

			// Test SEV-SNP round-trip
			snpXML, err := xml.Marshal(snpConfig)
			Expect(err).ToNot(HaveOccurred())
			var snpUnmarshalled LaunchSecurity
			Expect(xml.Unmarshal(snpXML, &snpUnmarshalled)).To(Succeed())
			snpExpected := LaunchSecurity{
				Type:   "sev-snp",
				Policy: "0x30000",
			}
			Expect(snpUnmarshalled).To(Equal(snpExpected))

			// Verify type differentiation
			Expect(string(sevXML)).To(ContainSubstring(`type="sev"`))
			Expect(string(sevXML)).ToNot(ContainSubstring(`type="sev-snp"`))
			Expect(string(snpXML)).To(ContainSubstring(`type="sev-snp"`))
			Expect(string(snpXML)).ToNot(ContainSubstring(`type="sev"`))
		})

		ginkgo.It("should handle empty structure", func() {
			launchSecurity := &LaunchSecurity{
				Type: "sev-snp",
			}

			xmlBytes, err := xml.Marshal(launchSecurity)
			Expect(err).ToNot(HaveOccurred())

			expectedXML := `<LaunchSecurity type="sev-snp"></LaunchSecurity>`
			Expect(string(xmlBytes)).To(Equal(expectedXML))
		})
	})

	ginkgo.Context("Domain integration round-trip", func() {
		ginkgo.It("should round-trip domain with SEV-SNP launch security", func() {
			domain := NewMinimalDomainSpec("test-domain")
			domain.LaunchSecurity = &LaunchSecurity{
				Type:   "sev-snp",
				Policy: "0x30000",
			}

			xmlBytes, err := xml.Marshal(domain)
			Expect(err).ToNot(HaveOccurred())

			var parsed DomainSpec
			Expect(xml.Unmarshal(xmlBytes, &parsed)).To(Succeed())

			Expect(parsed.LaunchSecurity).ToNot(BeNil())
			Expect(parsed.LaunchSecurity).To(Equal(domain.LaunchSecurity))
		})

		ginkgo.It("should omit LaunchSecurity when unset", func() {
			domain := NewMinimalDomainSpec("test-domain")

			xmlBytes, err := xml.Marshal(domain)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(xmlBytes)).ToNot(ContainSubstring("<launchSecurity"))

			var parsed DomainSpec
			Expect(xml.Unmarshal(xmlBytes, &parsed)).To(Succeed())
			Expect(parsed.LaunchSecurity).To(BeNil())
		})
	})
})

var _ = ginkgo.Describe("IOMMU SMMUv3 device", func() {
	ginkgo.Context("IOMMU device XML marshaling", func() {
		ginkgo.It("should marshal and unmarshal SMMUv3 IOMMU with driver attributes", func() {
			iommuDevice := &IOMMUDevice{
				Model: "smmuv3",
				Driver: &IOMMUDriver{
					PCIBus:   "1",
					Accel:    "on",
					ATS:      "on",
					RIL:      "off",
					SSIDSize: "20",
					OAS:      "48",
				},
			}

			xmlBytes, err := xml.Marshal(iommuDevice)
			Expect(err).ToNot(HaveOccurred())

			expectedXML := `<iommu model="smmuv3"><driver pciBus="1" accel="on" ats="on" ril="off" ssidsize="20" oas="48"></driver></iommu>`
			Expect(string(xmlBytes)).To(Equal(expectedXML))

			var unmarshalled IOMMUDevice
			err = xml.Unmarshal(xmlBytes, &unmarshalled)
			Expect(err).ToNot(HaveOccurred())
			iommuDevice.XMLName = xml.Name{Local: "iommu"}
			Expect(unmarshalled).To(Equal(*iommuDevice))
		})

		ginkgo.It("should omit empty driver attributes", func() {
			iommuDevice := &IOMMUDevice{
				Model: "smmuv3",
				Driver: &IOMMUDriver{
					PCIBus: "1",
				},
			}

			xmlBytes, err := xml.Marshal(iommuDevice)
			Expect(err).ToNot(HaveOccurred())

			expectedXML := `<iommu model="smmuv3"><driver pciBus="1"></driver></iommu>`
			Expect(string(xmlBytes)).To(Equal(expectedXML))

			var unmarshalled IOMMUDevice
			err = xml.Unmarshal(xmlBytes, &unmarshalled)
			Expect(err).ToNot(HaveOccurred())
			Expect(unmarshalled.Model).To(Equal("smmuv3"))
			Expect(unmarshalled.Driver.PCIBus).To(Equal("1"))
		})

		ginkgo.It("should handle IOMMU without driver", func() {
			iommuDevice := &IOMMUDevice{
				Model: "smmuv3",
			}

			xmlBytes, err := xml.Marshal(iommuDevice)
			Expect(err).ToNot(HaveOccurred())

			expectedXML := `<iommu model="smmuv3"></iommu>`
			Expect(string(xmlBytes)).To(Equal(expectedXML))

			var unmarshalled IOMMUDevice
			err = xml.Unmarshal(xmlBytes, &unmarshalled)
			Expect(err).ToNot(HaveOccurred())
			Expect(unmarshalled.Model).To(Equal("smmuv3"))
			Expect(unmarshalled.Driver).To(BeNil())
		})
	})
})

var _ = ginkgo.Describe("HostDevice IOMMU driver and ACPI extensions", func() {
	ginkgo.It("should marshal and unmarshal hostdev with IOMMUFD driver", func() {
		hostdev := &HostDevice{
			Type:    "pci",
			Managed: "no",
			Mode:    "subsystem",
			Source:  HostDeviceSource{Address: &Address{Type: AddressPCI, Domain: "0x0000", Bus: "0x81", Slot: "0x01", Function: "0x0"}},
			Driver:  &HostDevDriver{Iommufd: "yes"},
		}

		xmlBytes, err := xml.Marshal(hostdev)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(xmlBytes)).To(ContainSubstring(`<driver iommufd="yes"></driver>`))

		var unmarshalled HostDevice
		err = xml.Unmarshal(xmlBytes, &unmarshalled)
		Expect(err).ToNot(HaveOccurred())
		Expect(unmarshalled.Driver).ToNot(BeNil())
		Expect(unmarshalled.Driver.Iommufd).To(Equal("yes"))
	})

	ginkgo.It("should marshal and unmarshal hostdev with ACPI nodeset", func() {
		hostdev := &HostDevice{
			Type:    "pci",
			Managed: "no",
			Mode:    "subsystem",
			Source:  HostDeviceSource{Address: &Address{Type: AddressPCI, Domain: "0x0000", Bus: "0x81", Slot: "0x01", Function: "0x0"}},
			ACPI:    &ACPIHostDev{NodeSet: "2"},
		}

		xmlBytes, err := xml.Marshal(hostdev)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(xmlBytes)).To(ContainSubstring(`<acpi nodeset="2"></acpi>`))

		var unmarshalled HostDevice
		err = xml.Unmarshal(xmlBytes, &unmarshalled)
		Expect(err).ToNot(HaveOccurred())
		Expect(unmarshalled.ACPI).ToNot(BeNil())
		Expect(unmarshalled.ACPI.NodeSet).To(Equal("2"))
	})

	ginkgo.It("should marshal and unmarshal hostdev with both driver and ACPI", func() {
		hostdev := &HostDevice{
			Type:    "pci",
			Managed: "no",
			Mode:    "subsystem",
			Source:  HostDeviceSource{Address: &Address{Type: AddressPCI, Domain: "0x0000", Bus: "0x81", Slot: "0x01", Function: "0x0"}},
			Driver:  &HostDevDriver{Iommufd: "yes"},
			ACPI:    &ACPIHostDev{NodeSet: "2"},
		}

		xmlBytes, err := xml.Marshal(hostdev)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(xmlBytes)).To(ContainSubstring(`<driver iommufd="yes"></driver>`))
		Expect(string(xmlBytes)).To(ContainSubstring(`<acpi nodeset="2"></acpi>`))

		var unmarshalled HostDevice
		err = xml.Unmarshal(xmlBytes, &unmarshalled)
		Expect(err).ToNot(HaveOccurred())
		Expect(unmarshalled.Driver).ToNot(BeNil())
		Expect(unmarshalled.Driver.Iommufd).To(Equal("yes"))
		Expect(unmarshalled.ACPI).ToNot(BeNil())
		Expect(unmarshalled.ACPI.NodeSet).To(Equal("2"))
	})

	ginkgo.It("should omit driver and ACPI when nil", func() {
		hostdev := &HostDevice{
			Type:    "pci",
			Managed: "no",
			Mode:    "subsystem",
			Source:  HostDeviceSource{Address: &Address{Type: AddressPCI, Domain: "0x0000", Bus: "0x81", Slot: "0x01", Function: "0x0"}},
		}

		xmlBytes, err := xml.Marshal(hostdev)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(xmlBytes)).ToNot(ContainSubstring("<driver"))
		Expect(string(xmlBytes)).ToNot(ContainSubstring("<acpi"))
	})
})

var _ = ginkgo.Describe("NUMACell distances", func() {
	ginkgo.It("should marshal and unmarshal NUMA cell with distances", func() {
		mem := uint64(2048)
		cell := NUMACell{
			ID:     "0",
			CPUs:   "0-1",
			Memory: &mem,
			Unit:   "MiB",
			Distances: &NUMACellDistances{
				Siblings: []NUMACellSibling{
					{ID: "0", Value: 10},
					{ID: "1", Value: 20},
				},
			},
		}

		xmlBytes, err := xml.Marshal(cell)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(xmlBytes)).To(ContainSubstring(`<distances>`))
		Expect(string(xmlBytes)).To(ContainSubstring(`<sibling id="0" value="10"></sibling>`))
		Expect(string(xmlBytes)).To(ContainSubstring(`<sibling id="1" value="20"></sibling>`))

		var unmarshalled NUMACell
		err = xml.Unmarshal(xmlBytes, &unmarshalled)
		Expect(err).ToNot(HaveOccurred())
		Expect(unmarshalled.Distances).ToNot(BeNil())
		Expect(unmarshalled.Distances.Siblings).To(HaveLen(2))
		Expect(unmarshalled.Distances.Siblings[0].ID).To(Equal("0"))
		Expect(unmarshalled.Distances.Siblings[0].Value).To(Equal(uint64(10)))
		Expect(unmarshalled.Distances.Siblings[1].ID).To(Equal("1"))
		Expect(unmarshalled.Distances.Siblings[1].Value).To(Equal(uint64(20)))
	})

	ginkgo.It("should omit distances when nil", func() {
		mem := uint64(2048)
		cell := NUMACell{
			ID:     "0",
			CPUs:   "0-1",
			Memory: &mem,
			Unit:   "MiB",
		}

		xmlBytes, err := xml.Marshal(cell)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(xmlBytes)).ToNot(ContainSubstring("<distances"))
		Expect(string(xmlBytes)).ToNot(ContainSubstring("<sibling"))
	})
})
