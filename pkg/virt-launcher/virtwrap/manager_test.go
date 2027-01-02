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

package virtwrap

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"libvirt.org/go/libvirt"

	"kubevirt.io/kubevirt/pkg/storage/volumepath"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/disksource"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/network"

	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"
	api2 "kubevirt.io/client-go/api"
	"kubevirt.io/client-go/log"

	cloudinit "kubevirt.io/kubevirt/pkg/cloud-init"
	ephemeraldiskutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	"kubevirt.io/kubevirt/pkg/ephemeral-disk/fake"
	cmdv1 "kubevirt.io/kubevirt/pkg/handler-launcher-com/cmd/v1"
	"kubevirt.io/kubevirt/pkg/libvmi"
	libvmistatus "kubevirt.io/kubevirt/pkg/libvmi/status"
	"kubevirt.io/kubevirt/pkg/liveupdate/memory"
	osdisk "kubevirt.io/kubevirt/pkg/os/disk"
	virtpointer "kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/unsafepath"
	"kubevirt.io/kubevirt/pkg/util"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	"kubevirt.io/kubevirt/pkg/virt-launcher/metadata"
	accesscredentials "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/access-credentials"
	agentpoller "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/agent-poller"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/arch"
	converterstorage "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/storage"
	convertertypes "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/types"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/vcpu"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/efi"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/stats"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/storage"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/testing"
)

const (
	testVmName    = "testvmi"
	testNamespace = "testnamespace"
)

type stubDiskDriverConfigurator struct{}

func (s *stubDiskDriverConfigurator) SetDriverCacheMode(_ *api.Disk) error { return nil }

func (s *stubDiskDriverConfigurator) SetOptimalIOMode(_ *api.Disk) {}

func expectedLatencyHistogramStatistics() *api.DiskDriverStatistics {
	bins := []api.DiskDriverLatencyHistBin{
		{Start: 0},
		{Start: 10_000_000},
		{Start: 50_000_000},
		{Start: 100_000_000},
		{Start: 500_000_000},
		{Start: 1_000_000_000},
	}

	return &api.DiskDriverStatistics{
		LatencyHistograms: []api.DiskDriverLatencyHistogram{
			{Type: "read", Bins: bins},
			{Type: "write", Bins: bins},
			{Type: "flush", Bins: bins},
		},
	}
}

var (
	clusterConfig *virtconfig.ClusterConfig

	//go:embed testdata/migration_domain.xml
	embedMigrationDomain string

	fakeCpuSetGetter = func() ([]int, error) {
		return []int{0, 1, 2, 3, 4}, nil
	}
)

var _ = BeforeSuite(func() {
	tmpDir, err := os.MkdirTemp("", "cloudinittest")
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(os.RemoveAll, tmpDir)

	Expect(cloudinit.SetLocalDirectory(tmpDir)).To(Succeed())

	ephemeraldiskutils.MockDefaultOwnershipManager()
})

var _ = Describe("Manager", func() {
	var mockLibvirt *testing.Libvirt
	var ctrl *gomock.Controller
	var testVirtShareDir string
	var testEphemeralDiskDir string
	var metadataCache *metadata.Cache
	var topology *cmdv1.Topology
	testDomainName := fmt.Sprintf("%s_%s", testNamespace, testVmName)
	ephemeralDiskCreatorMock := &fake.MockEphemeralDiskImageCreator{}
	newLibvirtDomainManagerDefault := func() (DomainManager, error) {
		return NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
	}

	BeforeEach(func() {
		testVirtShareDir = fmt.Sprintf("fake-virt-share-%d", GinkgoRandomSeed())
		testEphemeralDiskDir = fmt.Sprintf("fake-ephemeral-disk-%d", GinkgoRandomSeed())
		ctrl = gomock.NewController(GinkgoT())
		mockLibvirt = testing.NewLibvirt(ctrl)
		metadataCache = metadata.NewCache("")
		mockLibvirt.DomainEXPECT().GetBlockInfo(gomock.Any(), gomock.Any()).AnyTimes().Return(&libvirt.DomainBlockInfo{Capacity: 0}, nil)
		topology = &cmdv1.Topology{
			NumaCells: []*cmdv1.Cell{
				{
					Id: uint32(0),
					Memory: &cmdv1.Memory{
						Amount: 1289144,
						Unit:   "KiB",
					},
					Pages: []*cmdv1.Pages{
						{
							Count: 314094,
							Unit:  "KiB",
							Size:  4,
						},
						{
							Count: 16,
							Unit:  "KiB",
							Size:  2048,
						},
						{
							Count: 0,
							Unit:  "KiB",
							Size:  1048576,
						},
					},
					Distances: []*cmdv1.Sibling{
						{
							Id:    0,
							Value: 10,
						},
						{
							Id:    1,
							Value: 10,
						},
						{
							Id:    2,
							Value: 10,
						},
						{
							Id:    3,
							Value: 10,
						},
					},
					Cpus: []*cmdv1.CPU{
						{
							Id:       0,
							Siblings: []uint32{0},
						},
						{
							Id:       1,
							Siblings: []uint32{1},
						},
						{
							Id:       2,
							Siblings: []uint32{2},
						},
						{
							Id:       3,
							Siblings: []uint32{3},
						},
						{
							Id:       4,
							Siblings: []uint32{4},
						},
						{
							Id:       5,
							Siblings: []uint32{5},
						},
					},
				},
				{
					Id: uint32(2),
					Memory: &cmdv1.Memory{
						Amount: 1223960,
						Unit:   "KiB",
					},
					Pages: []*cmdv1.Pages{
						{
							Count: 297798,
							Unit:  "KiB",
							Size:  4,
						},
						{
							Count: 16,
							Unit:  "KiB",
							Size:  2048,
						},
						{
							Count: 0,
							Unit:  "KiB",
							Size:  1048576,
						},
					},
					Distances: []*cmdv1.Sibling{
						{
							Id:    0,
							Value: 10,
						},
						{
							Id:    1,
							Value: 10,
						},
						{
							Id:    2,
							Value: 10,
						},
						{
							Id:    3,
							Value: 10,
						},
					},
					Cpus: []*cmdv1.CPU{
						{
							Id:       0,
							Siblings: []uint32{0},
						},
						{
							Id:       1,
							Siblings: []uint32{1},
						},
						{
							Id:       2,
							Siblings: []uint32{2},
						},
						{
							Id:       3,
							Siblings: []uint32{3},
						},
						{
							Id:       4,
							Siblings: []uint32{4},
						},
						{
							Id:       5,
							Siblings: []uint32{5},
						},
					},
				},
				{
					Id: uint32(3),
					Memory: &cmdv1.Memory{
						Amount: 1251752,
						Unit:   "KiB",
					},
					Pages: []*cmdv1.Pages{
						{
							Count: 304746,
							Unit:  "KiB",
							Size:  4,
						},
						{
							Count: 16,
							Unit:  "KiB",
							Size:  2048,
						},
						{
							Count: 0,
							Unit:  "KiB",
							Size:  1048576,
						},
					},
					Distances: []*cmdv1.Sibling{
						{
							Id:    0,
							Value: 10,
						},
						{
							Id:    1,
							Value: 10,
						},
						{
							Id:    2,
							Value: 10,
						},
						{
							Id:    3,
							Value: 10,
						},
					},
					Cpus: []*cmdv1.CPU{
						{
							Id:       0,
							Siblings: []uint32{0},
						},
						{
							Id:       1,
							Siblings: []uint32{1},
						},
						{
							Id:       2,
							Siblings: []uint32{2},
						},
						{
							Id:       3,
							Siblings: []uint32{3},
						},
						{
							Id:       4,
							Siblings: []uint32{4},
						},
						{
							Id:       5,
							Siblings: []uint32{5},
						},
					},
				},
				{
					Id: uint32(4),
					Memory: &cmdv1.Memory{
						Amount: 1289404,
						Unit:   "KiB",
					},
					Pages: []*cmdv1.Pages{
						{
							Count: 314159,
							Unit:  "KiB",
							Size:  4,
						},
						{
							Count: 16,
							Unit:  "KiB",
							Size:  2048,
						},
						{
							Count: 0,
							Unit:  "KiB",
							Size:  1048576,
						},
					},
					Distances: []*cmdv1.Sibling{
						{
							Id:    0,
							Value: 10,
						},
						{
							Id:    1,
							Value: 10,
						},
						{
							Id:    2,
							Value: 10,
						},
						{
							Id:    3,
							Value: 10,
						},
					},
					Cpus: []*cmdv1.CPU{
						{
							Id:       0,
							Siblings: []uint32{0},
						},
						{
							Id:       1,
							Siblings: []uint32{1},
						},
						{
							Id:       2,
							Siblings: []uint32{2},
						},
						{
							Id:       3,
							Siblings: []uint32{3},
						},
						{
							Id:       4,
							Siblings: []uint32{4},
						},
						{
							Id:       5,
							Siblings: []uint32{5},
						},
					},
				},
			},
		}
		clusterConfig, _, _ = testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
	})

	expectedDomainFor := func(vmi *v1.VirtualMachineInstance) *api.DomainSpec {
		domain := &api.Domain{}
		hotplugVolumes := make(map[string]v1.VolumeStatus)
		permanentVolumes := make(map[string]v1.VolumeStatus)
		for _, status := range vmi.Status.VolumeStatus {
			if status.HotplugVolume != nil {
				hotplugVolumes[status.Name] = status
			} else {
				permanentVolumes[status.Name] = status
			}
		}

		freePageReportingDisabled := clusterConfig.IsFreePageReportingDisabled()
		serialConsoleLogDisabled := clusterConfig.IsSerialConsoleLogDisabled()

		c := &convertertypes.ConverterContext{
			Architecture:      arch.NewConverter(runtime.GOARCH),
			AllowEmulation:    true,
			SMBios:            &cmdv1.SMBios{},
			HotplugVolumes:    hotplugVolumes,
			PermanentVolumes:  permanentVolumes,
			FreePageReporting: isFreePageReportingEnabled(freePageReportingDisabled, vmi),
			SerialConsoleLog:  isSerialConsoleLogEnabled(serialConsoleLogDisabled, vmi),
			CPUSet:            []int{0, 1, 2, 3, 4, 5},
			Topology:          topology,
		}
		Expect(converter.Convert_v1_VirtualMachineInstance_To_api_Domain(vmi, domain, c)).To(Succeed())
		api.NewDefaulter(runtime.GOARCH).SetObjectDefaults_Domain(domain)

		return &domain.Spec
	}

	mockDomainWithFreeExpectation := func(_ string) (cli.VirDomain, error) {
		// Make sure that we always free the domain after use
		mockLibvirt.DomainEXPECT().Free()
		return mockLibvirt.VirtDomain, nil
	}

	Context("on successful VirtualMachineInstance sync", func() {

		addPlaceHolderInterfaces := func(vmi *v1.VirtualMachineInstance, domainSpec *api.DomainSpec) *api.DomainSpec {
			placeholderCount, err := calculatePlaceholderCount(vmi)
			Expect(err).ToNot(HaveOccurred())
			return network.AppendPlaceholderInterfacesToTheDomain(vmi, domainSpec, placeholderCount)
		}

		// expectExtraControllers sets up the DomainDefineXML expectation for the
		// extra pcie-root-port controllers that are added after WithNetworkIfacesResources.
		// It modifies domainSpec in place (appending controllers) so callers can
		// marshal the updated spec for subsequent expectations if needed.
		expectExtraControllers := func(vmi *v1.VirtualMachineInstance, domainSpec *api.DomainSpec) {
			placeholderCount, err := calculatePlaceholderCount(vmi)
			Expect(err).ToNot(HaveOccurred())
			extraControllers, err := calculateExtraControllerCount(vmi, domainSpec, placeholderCount)
			Expect(err).ToNot(HaveOccurred())
			if placeholderCount == 0 {
				domainXML, err := xml.MarshalIndent(domainSpec, "", "\t")
				Expect(err).ToNot(HaveOccurred())
				mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DOMAIN_XML_INACTIVE).MaxTimes(1).Return(string(domainXML), nil)
			}
			if extraControllers > 0 {
				appendPCIeRootPortControllers(domainSpec, extraControllers)
				// The xmlns:qemu attribute is lost during the XML marshal/unmarshal
				// round-trip in SetDomainSpecStrWithHooks, so clear it to match
				// the production code behavior for subsequent defines.
				domainSpec.XmlNS = ""
				domainXMLWithExtra, err := xml.MarshalIndent(domainSpec, "", "\t")
				Expect(err).ToNot(HaveOccurred())
				mockLibvirt.ConnectionEXPECT().DomainDefineXML(string(domainXMLWithExtra)).DoAndReturn(mockDomainWithFreeExpectation)
			}
		}

		setDomainExpectations := func(vmi *v1.VirtualMachineInstance) {
			domainSpec := expectedDomainFor(vmi)
			placeholderCount, err := calculatePlaceholderCount(vmi)
			Expect(err).ToNot(HaveOccurred())
			extraControllers, err := calculateExtraControllerCount(vmi, domainSpec, placeholderCount)
			Expect(err).ToNot(HaveOccurred())
			domainSpecWithPlaceholderInterfaces := addPlaceHolderInterfaces(vmi, domainSpec)
			domainXML, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).ToNot(HaveOccurred())
			if placeholderCount > 0 {
				// WithNetworkIfacesResources defines with placeholders first,
				// then re-defines without placeholders.
				domainXMLWithInterfaces, err := xml.MarshalIndent(domainSpecWithPlaceholderInterfaces, "", "\t")
				Expect(err).ToNot(HaveOccurred())
				mockLibvirt.ConnectionEXPECT().DomainDefineXML(string(domainXMLWithInterfaces)).DoAndReturn(mockDomainWithFreeExpectation)

			}
			mockLibvirt.ConnectionEXPECT().DomainDefineXML(string(domainXML)).DoAndReturn(mockDomainWithFreeExpectation)
			if extraControllers > 0 {
				// Extra controllers are added after WithNetworkIfacesResources,
				// requiring a third DomainDefineXML call.
				appendPCIeRootPortControllers(domainSpec, extraControllers)
				// The xmlns:qemu attribute is lost during the XML marshal/unmarshal
				// round-trip in SetDomainSpecStrWithHooks, so clear it to match
				// the production code behavior for subsequent defines.
				domainSpec.XmlNS = ""
				domainXMLWithExtra, err := xml.MarshalIndent(domainSpec, "", "\t")
				Expect(err).ToNot(HaveOccurred())
				mockLibvirt.ConnectionEXPECT().DomainDefineXML(string(domainXMLWithExtra)).DoAndReturn(mockDomainWithFreeExpectation)
			}
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(domainXML), nil)
			if placeholderCount == 0 {
				mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DOMAIN_XML_INACTIVE).MaxTimes(1).Return(string(domainXML), nil)
			}
		}

		It("should define and start a new VirtualMachineInstance", func() {
			vmi := newVMI(testNamespace, testVmName)
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})

			setDomainExpectations(vmi)

			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)
			mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_NONE).Return(nil)
			manager, _ := newLibvirtDomainManagerDefault()
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})

		It("should define and start a new VirtualMachineInstance with StartStrategy paused", func() {
			vmi := newVMI(testNamespace, testVmName)
			strategy := v1.StartStrategyPaused
			vmi.Spec.StartStrategy = &strategy
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})

			setDomainExpectations(vmi)

			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)
			mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_START_PAUSED).Return(nil)
			manager, _ := newLibvirtDomainManagerDefault()
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})

		It("should leave a defined and started VirtualMachineInstance alone", func() {
			vmi := newVMI(testNamespace, testVmName)
			domainSpec := expectedDomainFor(vmi)
			xml, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).NotTo(HaveOccurred())

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(xml), nil)
			manager, _ := newLibvirtDomainManagerDefault()
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})
		DescribeTable("should try to start a VirtualMachineInstance in state",
			func(state libvirt.DomainState) {
				vmi := newVMI(testNamespace, testVmName)
				domainSpec := expectedDomainFor(vmi)
				xml, err := xml.MarshalIndent(domainSpec, "", "\t")
				Expect(err).NotTo(HaveOccurred())

				mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
				mockLibvirt.DomainEXPECT().GetState().Return(state, 1, nil)
				mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_NONE).Return(nil)
				mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(xml), nil)
				manager, _ := newLibvirtDomainManagerDefault()
				newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
				Expect(err).ToNot(HaveOccurred())
				Expect(newspec).ToNot(BeNil())
			},
			Entry("crashed", libvirt.DOMAIN_CRASHED),
			Entry("shutdown", libvirt.DOMAIN_SHUTDOWN),
			Entry("shutoff", libvirt.DOMAIN_SHUTOFF),
			Entry("unknown", libvirt.DOMAIN_NOSTATE),
		)
		It("should unpause a paused VirtualMachineInstance on SyncVMI, which was not paused by user", func() {
			vmi := newVMI(testNamespace, testVmName)
			domainSpec := expectedDomainFor(vmi)
			xml, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).NotTo(HaveOccurred())

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_PAUSED, 1, nil)
			mockLibvirt.DomainEXPECT().Resume().Return(nil)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(xml), nil)
			manager, _ := newLibvirtDomainManagerDefault()
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})
		It("should not unpause a paused VirtualMachineInstance on SyncVMI, which was paused by user", func() {
			vmi := newVMI(testNamespace, testVmName)
			domainSpec := expectedDomainFor(vmi)
			xml, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).NotTo(HaveOccurred())

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().Suspend().Return(nil)
			manager, _ := newLibvirtDomainManagerDefault()

			Expect(manager.PauseVMI(vmi)).To(Succeed())

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_PAUSED, 1, nil)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(xml), nil)
			// no expected call to unpause

			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})
		DescribeTable("should preserve the commit worker's pause", func(shutdown bool) {
			vmi := newVMI(testNamespace, testVmName)
			domainSpec := expectedDomainFor(vmi)
			domainSpec.Type = v1.KvmHypervisorName
			xml, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).NotTo(HaveOccurred())
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_PAUSED, 1, nil)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(3).Return(string(xml), nil)
			metadataCache.SnapshotOverlay.Store(api.SnapshotOverlayMetadata{Phase: api.SnapshotOverlayCommitting})
			if shutdown {
				now := metav1.Now()
				metadataCache.GracePeriod.Store(api.GracePeriodMetadata{DeletionTimestamp: &now})
			}
			manager, err := newLibvirtDomainManagerDefault()
			Expect(err).NotTo(HaveOccurred())
			_, err = manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).NotTo(HaveOccurred())
		},
			Entry("during shutdown", true),
			Entry("during a live commit", false),
		)
		It("should resume a pause the commit worker does not own, even while committing", func() {
			vmi := newVMI(testNamespace, testVmName)
			domainSpec := expectedDomainFor(vmi)
			domainSpec.Type = v1.KvmHypervisorName
			xml, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).NotTo(HaveOccurred())
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_PAUSED, int(libvirt.DOMAIN_PAUSED_IOERROR), nil)
			mockLibvirt.DomainEXPECT().Resume().Return(nil)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(3).Return(string(xml), nil)
			metadataCache.SnapshotOverlay.Store(api.SnapshotOverlayMetadata{Phase: api.SnapshotOverlayCommitting})
			manager, err := newLibvirtDomainManagerDefault()
			Expect(err).NotTo(HaveOccurred())
			_, err = manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).NotTo(HaveOccurred())
		})
		It("should pause a VirtualMachineInstance", func() {
			vmi := newVMI(testNamespace, testVmName)

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().Suspend().Return(nil)
			manager, _ := newLibvirtDomainManagerDefault()

			Expect(manager.PauseVMI(vmi)).To(Succeed())
		})
		It("should not try to pause a paused VirtualMachineInstance", func() {
			vmi := newVMI(testNamespace, testVmName)

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_PAUSED, 1, nil)
			manager, _ := newLibvirtDomainManagerDefault()
			// no call to suspend

			Expect(manager.PauseVMI(vmi)).To(Succeed())
		})
		It("should unpause a VirtualMachineInstance", func() {
			isSetTimeCalled := make(chan bool, 1)
			defer close(isSetTimeCalled)

			// Make sure that we always free the domain after use
			vmi := newVMI(testNamespace, testVmName)

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).MaxTimes(2).Return(mockLibvirt.VirtDomain, nil)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_PAUSED, 1, nil)
			mockLibvirt.DomainEXPECT().Resume().Return(nil)
			mockLibvirt.DomainEXPECT().SetTime(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Do(func(interface{}, interface{}, interface{}) {
				isSetTimeCalled <- true
			})
			mockLibvirt.DomainEXPECT().Free()
			isFreeCalled := make(chan bool, 1)
			defer close(isFreeCalled)
			mockLibvirt.DomainEXPECT().Free().Do(
				func() {
					isFreeCalled <- true
				})
			manager, _ := NewLibvirtDomainManager(mockLibvirt.VirtConnection, "fake", "fake", nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			Expect(manager.UnpauseVMI(vmi)).To(Succeed())
			Eventually(func() bool {
				select {
				case isCalled := <-isSetTimeCalled:
					return isCalled
				default:
				}
				return false
			}, 20*time.Second, 1).Should(BeTrue(), "SetTime wasn't called")
			Eventually(func() bool {
				select {
				case isCalled := <-isFreeCalled:
					return isCalled
				default:
				}
				return false
			}, 20*time.Second, 1).Should(BeTrue(), "Free wasn't called")
		})
		It("should sync guest time on every unpause, not just the first", func() {
			setTimeCalls := make(chan bool, 2)
			defer close(setTimeCalls)
			freeCalls := make(chan bool, 4)
			defer close(freeCalls)

			vmi := newVMI(testNamespace, testVmName)

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).AnyTimes().Return(mockLibvirt.VirtDomain, nil)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_PAUSED, 1, nil).Times(2)
			mockLibvirt.DomainEXPECT().Resume().Return(nil).Times(2)
			mockLibvirt.DomainEXPECT().SetTime(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Do(func(interface{}, interface{}, interface{}) {
				setTimeCalls <- true
			})
			mockLibvirt.DomainEXPECT().Free().AnyTimes().Do(func() { freeCalls <- true })

			manager, _ := NewLibvirtDomainManager(mockLibvirt.VirtConnection, "fake", "fake", nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)

			Expect(manager.UnpauseVMI(vmi)).To(Succeed())
			Eventually(setTimeCalls, 20*time.Second, 1).Should(Receive(), "SetTime wasn't called on first unpause")

			Expect(manager.UnpauseVMI(vmi)).To(Succeed())
			Eventually(setTimeCalls, 20*time.Second, 1).Should(Receive(), "SetTime wasn't called on second unpause")

			for i := 0; i < 4; i++ {
				Eventually(freeCalls, 20*time.Second, 1).Should(Receive())
			}
		})
		It("should sync guest time on unpause after migration finalization", func() {
			setTimeCalls := make(chan bool, 2)
			defer close(setTimeCalls)
			freeCalls := make(chan bool, 3)
			defer close(freeCalls)

			vmi := newVMI(testNamespace, testVmName)

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).AnyTimes().Return(mockLibvirt.VirtDomain, nil)
			mockLibvirt.DomainEXPECT().SetTime(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Do(func(interface{}, interface{}, interface{}) {
				setTimeCalls <- true
			})
			mockLibvirt.DomainEXPECT().Free().AnyTimes().Do(func() { freeCalls <- true })
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_PAUSED, 1, nil)
			mockLibvirt.DomainEXPECT().Resume().Return(nil)

			manager, _ := NewLibvirtDomainManager(mockLibvirt.VirtConnection, "fake", "fake", nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)

			Expect(manager.FinalizeVirtualMachineMigration(vmi, &cmdv1.VirtualMachineOptions{})).To(Succeed())
			Eventually(setTimeCalls, 20*time.Second, 1).Should(Receive(), "SetTime wasn't called on migration finalization")

			Expect(manager.UnpauseVMI(vmi)).To(Succeed())
			Eventually(setTimeCalls, 20*time.Second, 1).Should(Receive(), "SetTime wasn't called on unpause after migration")

			for i := 0; i < 3; i++ {
				Eventually(freeCalls, 20*time.Second, 1).Should(Receive())
			}
		})
		It("should not try to unpause a running VirtualMachineInstance", func() {
			vmi := newVMI(testNamespace, testVmName)

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			manager, _ := newLibvirtDomainManagerDefault()
			// no call to unpause
			Expect(manager.UnpauseVMI(vmi)).To(Succeed())
		})

		It("should not add discard=unmap if a disk is preallocated", func() {
			vmi := newVMI(testNamespace, testVmName)
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "permvolume1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
					Cache: "none",
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "permvolume1",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "dv1",
						},
					},
				},
			}
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name:  "permvolume1",
					Phase: v1.VolumeReady,
				},
			}
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})
			domainSpec := expectedDomainFor(vmi)
			domainSpec.Devices.Disks = []api.Disk{
				{
					Device: "disk",
					Type:   "file",
					Source: api.DiskSource{
						File: "/var/run/kubevirt-private/vmi-disks/permvolume1/disk.img",
					},
					Target: api.DiskTarget{
						Bus:    v1.DiskBusVirtio,
						Device: "vda",
					},
					Driver: &api.DiskDriver{
						Cache:       "none",
						Name:        "qemu",
						Type:        "raw",
						ErrorPolicy: "stop",
					},
					Alias: api.NewUserDefinedAlias("permvolume1"),
				},
			}
			xmlDomain, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).ToNot(HaveOccurred())
			mockLibvirt.ConnectionEXPECT().DomainDefineXML(gomock.Any()).MaxTimes(2).DoAndReturn(func(xml string) (cli.VirDomain, error) {
				By(fmt.Sprintf("%s\n", xml))
				Expect(strings.Contains(xml, "discard=\"unmap\"")).To(BeFalse())
				return mockDomainWithFreeExpectation(xml)
			})
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)
			mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_NONE).Return(nil)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(xmlDomain), nil)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DOMAIN_XML_INACTIVE).MaxTimes(1).Return(string(xmlDomain), nil)

			manager, _ := newLibvirtDomainManager(mockLibvirt.VirtConnection, "fake", "fake", nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, &stubDiskDriverConfigurator{}, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{
				VirtualMachineSMBios: &cmdv1.SMBios{},
				PreallocatedVolumes:  []string{"permvolume1"},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})
		It("should hotplug a disk if a volume was hotplugged", func() {
			vmi := newVMI(testNamespace, testVmName)
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "permvolume1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
					Cache: "none",
				},
				{
					Name: "hpvolume1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: "scsi",
						},
					},
					Cache: "none",
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "permvolume1",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "dv1",
						},
					},
				},
				{
					Name: "hpvolume1",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "dv2",
						},
					},
				},
			}
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name:  "permvolume1",
					Phase: v1.VolumeReady,
				},
				{
					Name:  "hpvolume1",
					Phase: v1.VolumeReady,
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod1",
						AttachPodUID:  "abcd",
					},
				},
			}
			isBlockDeviceVolume = func(volumeName string) (bool, error) {
				if volumeName == "dv1" {
					return true, nil
				}
				return false, nil
			}
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})
			domainSpec := expectedDomainFor(vmi)
			addPlaceHolderInterfaces(vmi, domainSpec)
			mockLibvirt.ConnectionEXPECT().DomainDefineXML(gomock.Any()).DoAndReturn(mockDomainWithFreeExpectation)
			expectExtraControllers(vmi, domainSpec)
			checkIfDiskReadyToUse = func(filename string) (bool, error) {
				Expect(filename).To(Equal(filepath.Join(v1.HotplugDiskDir, "/hpvolume1.img")))
				return true, nil
			}
			domainSpec.Devices.Disks = []api.Disk{
				{
					Device: "disk",
					Type:   "file",
					Source: api.DiskSource{
						File: "/var/run/kubevirt-private/vmi-disks/permvolume1/disk.img",
					},
					Target: api.DiskTarget{
						Bus:    v1.DiskBusVirtio,
						Device: "vda",
					},
					Driver: &api.DiskDriver{
						Cache:       "none",
						Name:        "qemu",
						Type:        "raw",
						ErrorPolicy: "stop",
					},
					Alias: api.NewUserDefinedAlias("permvolume1"),
				},
			}
			attachDisk := api.Disk{
				Device: "disk",
				Type:   "file",
				Source: api.DiskSource{
					File: filepath.Join(v1.HotplugDiskDir, "hpvolume1.img"),
				},
				Target: api.DiskTarget{
					Bus:    "scsi",
					Device: "sda",
				},
				Driver: &api.DiskDriver{
					Cache:       "none",
					Name:        "qemu",
					Type:        "raw",
					ErrorPolicy: "stop",
					Discard:     "unmap",
					Statistics:  expectedLatencyHistogramStatistics(),
				},
				Alias: api.NewUserDefinedAlias("hpvolume1"),
				Address: &api.Address{
					Type:       "drive",
					Bus:        "0",
					Controller: "0",
					Unit:       "0",
				},
			}
			xmlDomain2, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).ToNot(HaveOccurred())
			attachBytes, err := xml.Marshal(attachDisk)
			Expect(err).ToNot(HaveOccurred())
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)
			mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_NONE).Return(nil)
			mockLibvirt.DomainEXPECT().AttachDeviceFlags(strings.ToLower(string(attachBytes)), affectDeviceLiveAndConfigLibvirtFlags)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(xmlDomain2), nil)

			manager, _ := newLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, &stubDiskDriverConfigurator{}, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})

		It("should unplug a disk if a volume was unplugged", func() {
			vmi := newVMI(testNamespace, testVmName)
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "permvolume1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
					Cache: "none",
				},
				{
					Name: "hpvolume1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: "scsi",
						},
					},
					Cache: "none",
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "permvolume1",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "dv1",
						},
					},
				},
				{
					Name: "hpvolume1",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "dv2",
						},
					},
				},
			}
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name:  "permvolume1",
					Phase: v1.VolumeReady,
				},
				{
					Name:  "hpvolume1",
					Phase: v1.VolumeReady,
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod1",
						AttachPodUID:  "abcd",
					},
				},
			}
			isBlockDeviceVolume = func(volumeName string) (bool, error) {
				if volumeName == "dv1" {
					return true, nil
				}
				return false, nil
			}
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			domainSpec := expectedDomainFor(vmi)
			xmlDomain, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).ToNot(HaveOccurred())
			detachDisk := api.Disk{
				Device: "disk",
				Type:   "file",
				Source: api.DiskSource{
					File: filepath.Join(v1.HotplugDiskDir, "hpvolume1.img"),
				},
				Target: api.DiskTarget{
					Bus:    "scsi",
					Device: "sda",
				},
				Driver: &api.DiskDriver{
					Cache:       "none",
					Name:        "qemu",
					Type:        "raw",
					ErrorPolicy: "stop",
					Discard:     "unmap",
					Statistics:  expectedLatencyHistogramStatistics(),
				},
				Alias: api.NewUserDefinedAlias("hpvolume1"),
				Address: &api.Address{
					Type:       "drive",
					Bus:        "0",
					Controller: "0",
					Unit:       "0",
				},
			}
			detachBytes, err := xml.Marshal(detachDisk)
			Expect(err).ToNot(HaveOccurred())
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name:  "permvolume1",
					Phase: v1.VolumeReady,
				},
			}

			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)
			mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_NONE).Return(nil)
			mockLibvirt.DomainEXPECT().DetachDeviceFlags(strings.ToLower(string(detachBytes)), affectDeviceLiveAndConfigLibvirtFlags)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(xmlDomain), nil)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DOMAIN_XML_INACTIVE).MaxTimes(1).Return(string(xmlDomain), nil)
			manager, _ := newLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, &stubDiskDriverConfigurator{}, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})

		It("should not plug/unplug a disk if nothing changed", func() {
			vmi := newVMI(testNamespace, testVmName)
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "permvolume1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
					Cache: "none",
				},
				{
					Name: "hpvolume1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: "scsi",
						},
					},
					Cache: "none",
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "permvolume1",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "dv1",
						},
					},
				},
				{
					Name: "hpvolume1",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "dv2",
						},
					},
				},
			}
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name:  "permvolume1",
					Phase: v1.VolumeReady,
				},
				{
					Name:  "hpvolume1",
					Phase: v1.VolumeReady,
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod1",
						AttachPodUID:  "abcd",
					},
				},
			}
			isBlockDeviceVolume = func(volumeName string) (bool, error) {
				if volumeName == "dv1" {
					return true, nil
				}
				return false, nil
			}
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})
			setDomainExpectations(vmi)
			checkIfDiskReadyToUse = func(filename string) (bool, error) {
				Expect(filename).To(Equal(filepath.Join(v1.HotplugDiskDir, "hpvolume1.img")))
				return true, nil
			}
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)
			mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_NONE).Return(nil)
			manager, _ := newLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, &stubDiskDriverConfigurator{}, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})

		It("should not hotplug a disk if a volume was hotplugged, but the disk is not ready yet", func() {
			vmi := newVMI(testNamespace, testVmName)
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "permvolume1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
					Cache: "none",
				},
				{
					Name: "hpvolume1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: "scsi",
						},
					},
					Cache: "none",
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "permvolume1",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "dv1",
						},
					},
				},
				{
					Name: "hpvolume1",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "dv2",
						},
					},
				},
			}
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name:  "permvolume1",
					Phase: v1.VolumeReady,
				},
				{
					Name:  "hpvolume1",
					Phase: v1.VolumeReady,
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod1",
						AttachPodUID:  "abcd",
					},
				},
			}
			isBlockDeviceVolume = func(volumeName string) (bool, error) {
				if volumeName == "dv1" {
					return true, nil
				}
				return false, nil
			}
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})
			domainSpec := expectedDomainFor(vmi)
			addPlaceHolderInterfaces(vmi, domainSpec)
			checkIfDiskReadyToUse = func(filename string) (bool, error) {
				Expect(filename).To(Equal(filepath.Join(v1.HotplugDiskDir, "hpvolume1.img")))
				return false, nil
			}
			mockLibvirt.ConnectionEXPECT().DomainDefineXML(gomock.Any()).DoAndReturn(mockDomainWithFreeExpectation)
			expectExtraControllers(vmi, domainSpec)
			domainSpec.Devices.Disks = []api.Disk{
				{
					Device: "disk",
					Type:   "file",
					Source: api.DiskSource{
						File: "/var/run/kubevirt-private/vmi-disks/permvolume1/disk.img",
					},
					Target: api.DiskTarget{
						Bus:    v1.DiskBusVirtio,
						Device: "vda",
					},
					Driver: &api.DiskDriver{
						Cache:       "none",
						Name:        "qemu",
						Type:        "raw",
						ErrorPolicy: "stop",
					},
					Alias: api.NewUserDefinedAlias("permvolume1"),
				},
			}
			xmlDomain2, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).ToNot(HaveOccurred())
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)
			mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_NONE).Return(nil)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(xmlDomain2), nil)

			manager, _ := newLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, &stubDiskDriverConfigurator{}, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})
		It("should inject a cd-rom", func() {
			vmi := newVMI(testNamespace, testVmName)
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "permvolume1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
					Cache: "none",
				},
				{
					Name: "cdrom-volume",
					DiskDevice: v1.DiskDevice{
						CDRom: &v1.CDRomTarget{
							Bus: v1.DiskBusSATA,
						},
					},
					Cache: "none",
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "permvolume1",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "dv1",
						},
					},
				},
				{
					Name: "cdrom-volume",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name:         "dv2",
							Hotpluggable: true,
						},
					},
				},
			}
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name:  "permvolume1",
					Phase: v1.VolumeReady,
				},
				{
					Name:  "cdrom-volume",
					Phase: v1.VolumeReady,
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod1",
						AttachPodUID:  "abcd",
					},
				},
			}
			isBlockDeviceVolume = func(volumeName string) (bool, error) {
				if volumeName == "dv1" {
					return true, nil
				}
				return false, nil
			}
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})
			domainSpec := expectedDomainFor(vmi)
			addPlaceHolderInterfaces(vmi, domainSpec)
			mockLibvirt.ConnectionEXPECT().DomainDefineXML(gomock.Any()).DoAndReturn(mockDomainWithFreeExpectation)
			expectExtraControllers(vmi, domainSpec)
			checkIfDiskReadyToUse = func(filename string) (bool, error) {
				Expect(filename).To(Equal(filepath.Join(v1.HotplugDiskDir, "/cdrom-volume.img")))
				return true, nil
			}
			domainSpec.Devices.Disks = []api.Disk{
				{
					Device: "disk",
					Type:   "file",
					Source: api.DiskSource{
						File: "/var/run/kubevirt-private/vmi-disks/permvolume1/disk.img",
					},
					Target: api.DiskTarget{
						Bus:    v1.DiskBusVirtio,
						Device: "vda",
					},
					Driver: &api.DiskDriver{
						Cache:       "none",
						Name:        "qemu",
						Type:        "raw",
						ErrorPolicy: "stop",
					},
					Alias: api.NewUserDefinedAlias("permvolume1"),
				},
				{
					Device: "cdrom",
					Type:   "file",
					Target: api.DiskTarget{
						Bus:    v1.DiskBusSATA,
						Device: "sda",
					},
					Driver: &api.DiskDriver{
						Cache:       "none",
						Name:        "qemu",
						Type:        "raw",
						ErrorPolicy: "stop",
						Discard:     "unmap",
					},
					Alias: api.NewUserDefinedAlias("cdrom-volume"),
				},
			}
			updateDisk := api.Disk{
				Device: "cdrom",
				Type:   "file",
				Source: api.DiskSource{
					File: filepath.Join(v1.HotplugDiskDir, "cdrom-volume.img"),
				},
				Target: api.DiskTarget{
					Bus:    v1.DiskBusSATA,
					Device: "sda",
				},
				Driver: &api.DiskDriver{
					Cache:       "none",
					Name:        "qemu",
					Type:        "raw",
					ErrorPolicy: "stop",
					Discard:     "unmap",
				},
				Alias: api.NewUserDefinedAlias("cdrom-volume"),
			}
			xmlDomain2, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).ToNot(HaveOccurred())
			updateBytes, err := xml.Marshal(updateDisk)
			Expect(err).ToNot(HaveOccurred())
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)
			mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_NONE).Return(nil)
			mockLibvirt.DomainEXPECT().UpdateDeviceFlags(strings.ToLower(string(updateBytes)), affectDeviceLiveAndConfigLibvirtFlags)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(xmlDomain2), nil)

			manager, _ := newLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, &stubDiskDriverConfigurator{}, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})
		It("should eject a cd-rom", func() {
			vmi := newVMI(testNamespace, testVmName)
			vmi.Spec.Domain.Devices.Disks = []v1.Disk{
				{
					Name: "permvolume1",
					DiskDevice: v1.DiskDevice{
						Disk: &v1.DiskTarget{
							Bus: v1.DiskBusVirtio,
						},
					},
					Cache: "none",
				},
				{
					Name: "cdrom-volume",
					DiskDevice: v1.DiskDevice{
						CDRom: &v1.CDRomTarget{
							Bus: v1.DiskBusSATA,
						},
					},
					Cache: "none",
				},
			}
			vmi.Spec.Volumes = []v1.Volume{
				{
					Name: "permvolume1",
					VolumeSource: v1.VolumeSource{
						DataVolume: &v1.DataVolumeSource{
							Name: "dv1",
						},
					},
				},
			}
			vmi.Status.VolumeStatus = []v1.VolumeStatus{
				{
					Name:  "permvolume1",
					Phase: v1.VolumeReady,
				},
				{
					Name:  "cdrom-volume",
					Phase: v1.VolumeReady,
					HotplugVolume: &v1.HotplugVolumeStatus{
						AttachPodName: "testpod1",
						AttachPodUID:  "abcd",
					},
				},
			}
			isBlockDeviceVolume = func(volumeName string) (bool, error) {
				if volumeName == "dv1" {
					return true, nil
				}
				return false, nil
			}
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})
			domainSpec := expectedDomainFor(vmi)
			addPlaceHolderInterfaces(vmi, domainSpec)
			mockLibvirt.ConnectionEXPECT().DomainDefineXML(gomock.Any()).DoAndReturn(mockDomainWithFreeExpectation)
			expectExtraControllers(vmi, domainSpec)
			checkIfDiskReadyToUse = func(filename string) (bool, error) {
				Expect(filename).To(Equal(filepath.Join(v1.HotplugDiskDir, "/cdrom-volume.img")))
				return true, nil
			}
			domainSpec.Devices.Disks = []api.Disk{
				{
					Device: "disk",
					Type:   "file",
					Source: api.DiskSource{
						File: "/var/run/kubevirt-private/vmi-disks/permvolume1/disk.img",
					},
					Target: api.DiskTarget{
						Bus:    v1.DiskBusVirtio,
						Device: "vda",
					},
					Driver: &api.DiskDriver{
						Cache:       "none",
						Name:        "qemu",
						Type:        "raw",
						ErrorPolicy: "stop",
					},
					Alias: api.NewUserDefinedAlias("permvolume1"),
				},
				{
					Device: "cdrom",
					Type:   "file",
					Source: api.DiskSource{
						File: filepath.Join(v1.HotplugDiskDir, "cdrom-volume.img"),
					},
					Target: api.DiskTarget{
						Bus:    v1.DiskBusSATA,
						Device: "sda",
					},
					Driver: &api.DiskDriver{
						Cache:       "none",
						Name:        "qemu",
						Type:        "raw",
						ErrorPolicy: "stop",
						Discard:     "unmap",
					},
					Alias: api.NewUserDefinedAlias("cdrom-volume"),
				},
			}
			updateDisk := api.Disk{
				Device: "cdrom",
				Type:   "block",
				Target: api.DiskTarget{
					Bus:    v1.DiskBusSATA,
					Device: "sda",
				},
				Driver: &api.DiskDriver{
					Cache:       "none",
					Name:        "qemu",
					Type:        "raw",
					ErrorPolicy: "stop",
					Discard:     "unmap",
				},
				Alias: api.NewUserDefinedAlias("cdrom-volume"),
			}
			xmlDomain2, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).ToNot(HaveOccurred())
			updateBytes, err := xml.Marshal(updateDisk)
			Expect(err).ToNot(HaveOccurred())
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)
			mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_NONE).Return(nil)
			mockLibvirt.DomainEXPECT().UpdateDeviceFlags(strings.ToLower(string(updateBytes)), affectDeviceLiveAndConfigLibvirtFlags)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(xmlDomain2), nil)

			manager, _ := newLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, &stubDiskDriverConfigurator{}, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})
		DescribeTable("should set freePageReporting", func(memory *v1.Memory, clusterFreePageReportingDisabled bool, cpu *v1.CPU, annotationValue, expectedFreePageReportingValue string) {
			vmi := newVMI(testNamespace, testVmName)
			if vmi.Annotations == nil {
				vmi.Annotations = make(map[string]string)
			}

			vmi.Annotations[v1.FreePageReportingDisabledAnnotation] = annotationValue
			vmi.Spec.Domain.Memory = memory
			vmi.Spec.Domain.CPU = cpu
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})

			if clusterFreePageReportingDisabled {
				clusterConfig, _, _ = testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
					VirtualMachineOptions: &v1.VirtualMachineOptions{
						DisableFreePageReporting: &v1.DisableFreePageReporting{},
					},
				})
			}
			setDomainExpectations(vmi)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)
			mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_NONE).Return(nil)
			manager, _ := newLibvirtDomainManagerDefault()
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}, Topology: topology, ClusterConfig: &cmdv1.ClusterConfig{FreePageReportingDisabled: clusterFreePageReportingDisabled}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
			Expect(newspec.Devices.Ballooning.FreePageReporting).To(Equal(expectedFreePageReportingValue))
		},
			Entry("disabled if free page reporting is disabled at cluster level", nil, true, nil, "false", "off"),
			Entry("enabled if vmi is not requesting any high performance components", nil, false, nil, "false", "on"),
			Entry("disabled if vmi is requesting Hugepages", &v1.Memory{Hugepages: &v1.Hugepages{PageSize: "1Gi"}}, false, nil, "false", "off"),
			Entry("disabled if vmi is requesting Realtime", nil, false, &v1.CPU{Realtime: &v1.Realtime{}}, "false", "off"),
			Entry("disabled if vmi is requesting DedicatedCPU", nil, false, &v1.CPU{
				DedicatedCPUPlacement: true}, "false", "off"),
			Entry("disabled if vmi has the disable free page reporting annotation", nil, false, nil, "true", "off"),
		)

		It("should return SEV platform info", func() {
			sevNodeParameters := &api.SEVNodeParameters{
				PDH:       "AAABBBCCC",
				CertChain: "DDDEEEFFF",
			}

			mockLibvirt.ConnectionEXPECT().GetSEVInfo().Return(sevNodeParameters, nil)

			manager, _ := newLibvirtDomainManagerDefault()
			sevPlatfomrInfo, err := manager.GetSEVInfo()
			Expect(err).ToNot(HaveOccurred())
			Expect(sevPlatfomrInfo.PDH).To(Equal(sevNodeParameters.PDH))
			Expect(sevPlatfomrInfo.CertChain).To(Equal(sevNodeParameters.CertChain))
		})

		It("should return a VirtualMachineInstance launch measurement", func() {
			if runtime.GOARCH == "s390x" {
				Skip("Test is specific to amd64 architecture") //nolint:forbidigo
			}

			domainLaunchSecurityParameters := &libvirt.DomainLaunchSecurityParameters{
				SEVMeasurementSet: true,
				SEVMeasurement:    "AAABBBCCC",
			}
			loaderBytes := []byte("OVMF binary with SEV support")
			vmi := newVMI(testNamespace, testVmName)

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(mockLibvirt.VirtDomain, nil)
			// Make sure that we always free the domain after use
			mockLibvirt.DomainEXPECT().Free()
			mockLibvirt.DomainEXPECT().GetLaunchSecurityInfo(uint32(0)).Return(domainLaunchSecurityParameters, nil)

			ovmfDir, err := os.MkdirTemp("", "ovmfdir")
			Expect(err).ToNot(HaveOccurred())
			defer os.RemoveAll(ovmfDir)
			err = os.WriteFile(filepath.Join(ovmfDir, efi.EFICodeSEV), loaderBytes, 0644)
			Expect(err).ToNot(HaveOccurred())
			manager, _ := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, ovmfDir, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			sevMeasurementInfo, err := manager.GetLaunchMeasurement(vmi)
			if runtime.GOARCH == "amd64" {
				Expect(err).ToNot(HaveOccurred())
				Expect(sevMeasurementInfo.Measurement).To(Equal(domainLaunchSecurityParameters.SEVMeasurement))
				Expect(sevMeasurementInfo.LoaderSHA).To(Equal(fmt.Sprintf("%x", sha256.Sum256(loaderBytes))))
			} else {
				Expect(err).To(HaveOccurred())
			}
		})

		It("should inject a secret into a VirtualMachineInstance", func() {
			sevSecretOptions := &v1.SEVSecretOptions{
				Header: "AAABBB",
				Secret: "CCCDDD",
			}
			domainLaunchSecurityStateParameters := &libvirt.DomainLaunchSecurityStateParameters{
				SEVSecret:          sevSecretOptions.Secret,
				SEVSecretSet:       true,
				SEVSecretHeader:    sevSecretOptions.Header,
				SEVSecretHeaderSet: true,
			}
			vmi := newVMI(testNamespace, testVmName)

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(mockLibvirt.VirtDomain, nil)
			// Make sure that we always free the domain after use
			mockLibvirt.DomainEXPECT().Free()
			mockLibvirt.DomainEXPECT().SetLaunchSecurityState(domainLaunchSecurityStateParameters, uint32(0)).Return(nil)

			manager, _ := newLibvirtDomainManagerDefault()
			err := manager.InjectLaunchSecret(vmi, sevSecretOptions)
			Expect(err).ToNot(HaveOccurred())
		})

		Context("Memory hotplug", func() {
			var vmi *v1.VirtualMachineInstance
			var manager *LibvirtDomainManager
			var domainSpec *api.DomainSpec

			BeforeEach(func() {
				vmi = newVMI(testNamespace, testVmName)

				guestMemory := resource.MustParse("128Mi")
				maxGuestMemory := resource.MustParse("256Mi")
				vmi.Spec.Domain.Memory = &v1.Memory{
					Guest:    &maxGuestMemory,
					MaxGuest: &maxGuestMemory,
				}
				vmi.Status.Memory = &v1.MemoryStatus{
					GuestCurrent:   &guestMemory,
					GuestAtBoot:    &guestMemory,
					GuestRequested: &guestMemory,
				}

				manager = &LibvirtDomainManager{
					virConn:       mockLibvirt.VirtConnection,
					virtShareDir:  testVirtShareDir,
					metadataCache: metadataCache,
					cpuSetGetter:  fakeCpuSetGetter,
				}
			})

			It("should attach a virtio-mem device when memory hotplug has been requested", func() {
				mockLibvirt.ConnectionEXPECT().LookupDomainByName(api.VMINamespaceKeyFunc(vmi)).Return(mockLibvirt.VirtDomain, nil)

				domainSpec = &api.DomainSpec{Devices: api.Devices{}}
				domainSpecXML, err := xml.Marshal(domainSpec)
				Expect(err).ToNot(HaveOccurred())

				mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).Return(string(domainSpecXML), nil)

				memoryDevice, err := memory.BuildMemoryDevice(vmi)
				Expect(err).ToNot(HaveOccurred())
				memoryDeviceXML, err := xml.Marshal(memoryDevice)
				Expect(err).ToNot(HaveOccurred())

				attachFlags := libvirt.DOMAIN_DEVICE_MODIFY_LIVE | libvirt.DOMAIN_DEVICE_MODIFY_CONFIG
				mockLibvirt.DomainEXPECT().AttachDeviceFlags(strings.ToLower(string(memoryDeviceXML)), attachFlags).Return(nil)

				mockLibvirt.DomainEXPECT().Free()

				err = manager.UpdateGuestMemory(vmi)
				Expect(err).ToNot(HaveOccurred())
			})

			It("should update the virtio-mem device if it already exists", func() {
				mockLibvirt.ConnectionEXPECT().LookupDomainByName(api.VMINamespaceKeyFunc(vmi)).Return(mockLibvirt.VirtDomain, nil)

				size, err := vcpu.QuantityToByte(resource.MustParse("128Mi"))
				Expect(err).ToNot(HaveOccurred())
				requested, err := vcpu.QuantityToByte(resource.MustParse("64Mi"))
				Expect(err).ToNot(HaveOccurred())
				block, err := vcpu.QuantityToByte(resource.MustParse("2Mi"))
				Expect(err).ToNot(HaveOccurred())

				domainSpec = &api.DomainSpec{
					Devices: api.Devices{
						Memory: &api.MemoryDevice{
							Model: "virtio-mem",
							Alias: api.NewUserDefinedAlias("virtio-mem"),
							Address: &api.Address{
								Type:     "pci",
								Domain:   "0x0000",
								Bus:      "0x02",
								Slot:     "0x00",
								Function: "0x0",
							},
							Target: &api.MemoryTarget{
								Node:      "0",
								Address:   &api.MemoryAddress{Base: "0x100000000"},
								Size:      size,
								Requested: requested,
								Block:     block,
							},
						},
					},
				}
				domainSpecXML, err := xml.Marshal(domainSpec)
				Expect(err).ToNot(HaveOccurred())

				mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).Return(string(domainSpecXML), nil)

				// hotplug to MaxGuest
				vmi.Spec.Domain.Memory.Guest = virtpointer.P(resource.MustParse("256Mi"))

				memoryDevice, err := memory.BuildMemoryDevice(vmi)
				Expect(err).ToNot(HaveOccurred())

				domainSpec.Devices.Memory.Target.Requested = memoryDevice.Target.Requested

				memoryDeviceXML, err := xml.Marshal(domainSpec.Devices.Memory)
				Expect(err).ToNot(HaveOccurred())

				attachFlags := libvirt.DOMAIN_DEVICE_MODIFY_LIVE
				mockLibvirt.DomainEXPECT().UpdateDeviceFlags(strings.ToLower(string(memoryDeviceXML)), attachFlags).Return(nil)

				mockLibvirt.DomainEXPECT().Free()

				err = manager.UpdateGuestMemory(vmi)
				Expect(err).ToNot(HaveOccurred())
			})
		})

		Context("IOMMUFD", func() {
			var manager *LibvirtDomainManager
			var iommuFDFile *os.File

			expectedDomainWithIOMMUFD := func(vmi *v1.VirtualMachineInstance) *api.DomainSpec {
				domain := &api.Domain{}
				hotplugVolumes := make(map[string]v1.VolumeStatus)
				permanentVolumes := make(map[string]v1.VolumeStatus)
				for _, status := range vmi.Status.VolumeStatus {
					if status.HotplugVolume != nil {
						hotplugVolumes[status.Name] = status
					} else {
						permanentVolumes[status.Name] = status
					}
				}

				freePageReportingDisabled := clusterConfig.IsFreePageReportingDisabled()
				serialConsoleLogDisabled := clusterConfig.IsSerialConsoleLogDisabled()

				c := &convertertypes.ConverterContext{
					Architecture:      arch.NewConverter(runtime.GOARCH),
					AllowEmulation:    true,
					SMBios:            &cmdv1.SMBios{},
					HotplugVolumes:    hotplugVolumes,
					PermanentVolumes:  permanentVolumes,
					FreePageReporting: isFreePageReportingEnabled(freePageReportingDisabled, vmi),
					SerialConsoleLog:  isSerialConsoleLogEnabled(serialConsoleLogDisabled, vmi),
					CPUSet:            []int{0, 1, 2, 3, 4, 5},
					Topology:          topology,
					IOMMUFDEnabled:    true,
				}
				Expect(converter.Convert_v1_VirtualMachineInstance_To_api_Domain(vmi, domain, c)).To(Succeed())
				api.NewDefaulter(runtime.GOARCH).SetObjectDefaults_Domain(domain)
				return &domain.Spec
			}

			setDomainExpectationsWithIOMMUFD := func(vmi *v1.VirtualMachineInstance) {
				domainSpec := expectedDomainWithIOMMUFD(vmi)
				domainXML, err := xml.MarshalIndent(domainSpec, "", "\t")
				Expect(err).ToNot(HaveOccurred())
				mockLibvirt.ConnectionEXPECT().DomainDefineXML(string(domainXML)).DoAndReturn(mockDomainWithFreeExpectation)
				expectExtraControllers(vmi, domainSpec)
				mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return(string(domainXML), nil)
			}

			BeforeEach(func() {
				var err error
				iommuFDFile, err = os.CreateTemp("", "iommufd-test")
				Expect(err).ToNot(HaveOccurred())

				manager = &LibvirtDomainManager{
					virConn:                      mockLibvirt.VirtConnection,
					virtShareDir:                 testVirtShareDir,
					ephemeralDiskDir:             testEphemeralDiskDir,
					metadataCache:                metadataCache,
					cpuSetGetter:                 fakeCpuSetGetter,
					paused:                       pausedVMIs{paused: make(map[types.UID]bool)},
					disksInfo:                    map[string]*osdisk.DiskInfo{},
					domainInfoStats:              &stats.DomainJobInfo{},
					hypervisorName:               v1.KvmHypervisorName,
					iommuFD:                      int(iommuFDFile.Fd()),
					efiEnvironment:               efi.DetectEFIEnvironment(runtime.GOARCH, virtconfig.DefaultARCHOVMFPath),
					driverConfigurator:           &stubDiskDriverConfigurator{},
					ephemeralDiskCreator:         ephemeralDiskCreatorMock,
					hotplugHostDevicesInProgress: make(chan struct{}, maxConcurrentHotplugHostDevices),
				}
				manager.storageManager = storage.NewStorageManager(mockLibvirt.VirtConnection, metadataCache)
				manager.credManager = accesscredentials.NewManager(mockLibvirt.VirtConnection, &manager.domainModifyLock, metadataCache, nil)
			})

			AfterEach(func() {
				if iommuFDFile != nil {
					os.Remove(iommuFDFile.Name())
					iommuFDFile.Close()
				}
			})

			It("should call FDAssociate before CreateWithFlags when iommuFD is set", func() {
				vmi := newVMI(testNamespace, testVmName)
				mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})

				setDomainExpectationsWithIOMMUFD(vmi)

				mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)

				gomock.InOrder(
					mockLibvirt.DomainEXPECT().FDAssociate("iommu", gomock.Any(), libvirt.DomainFDAssociateFlags(0)).Return(nil),
					mockLibvirt.DomainEXPECT().CreateWithFlags(libvirt.DOMAIN_NONE).Return(nil),
				)

				newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
				Expect(err).ToNot(HaveOccurred())
				Expect(newspec).ToNot(BeNil())
			})

			It("should abort startup when FDAssociate fails", func() {
				vmi := newVMI(testNamespace, testVmName)
				mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})

				setDomainExpectationsWithIOMMUFD(vmi)

				mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_SHUTDOWN, 1, nil)
				mockLibvirt.DomainEXPECT().FDAssociate("iommu", gomock.Any(), libvirt.DomainFDAssociateFlags(0)).Return(fmt.Errorf("FDAssociate failed"))

				_, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to associate IOMMUFD FD"))
			})
		})

		It("should update grace period metadata if cached value differs", func() {
			const initialGracePeriod int64 = 30
			const updatedGracePeriod int64 = 0

			vmi := newVMI(testNamespace, testVmName)
			vmi.Spec.TerminationGracePeriodSeconds = virtpointer.P(updatedGracePeriod)

			metadataCache.GracePeriod.WithSafeBlock(func(gp *api.GracePeriodMetadata, _ bool) {
				gp.DeletionGracePeriodSeconds = initialGracePeriod
			})

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(mockLibvirt.VirtDomain, nil)
			mockLibvirt.DomainEXPECT().GetXMLDesc(gomock.Any()).MaxTimes(3).Return("<domain></domain>", nil)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_RUNNING, 0, nil)
			mockLibvirt.DomainEXPECT().Free()

			manager, _ := newLibvirtDomainManagerDefault()

			_, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{})
			Expect(err).ToNot(HaveOccurred())

			var actualGracePeriod int64
			metadataCache.GracePeriod.WithSafeBlock(func(gp *api.GracePeriodMetadata, _ bool) {
				actualGracePeriod = gp.DeletionGracePeriodSeconds
			})

			Expect(actualGracePeriod).To(Equal(updatedGracePeriod))
		})

		It("should not resize a disk with overlay using DOMAIN_BLOCK_RESIZE_CAPACITY", func() {
			localCtrl := gomock.NewController(GinkgoT())
			localMockLibvirt := testing.NewLibvirt(localCtrl)

			vmi := newVMI(testNamespace, testVmName)
			domainSpec := expectedDomainFor(vmi)
			domainSpec.Devices.Disks = append(domainSpec.Devices.Disks, api.Disk{
				Device: "disk",
				Type:   "file",
				Source: api.DiskSource{
					File: "/test/overlay.qcow2",
					DataStore: &api.DataStore{
						Type:   "block",
						Source: &api.DiskSource{Dev: "/dev/vda"},
					},
				},
				Target: api.DiskTarget{Bus: v1.DiskBusVirtio, Device: "vda"},
				Driver: &api.DiskDriver{Name: "qemu", Type: "qcow2"},
				Alias:  api.NewUserDefinedAlias("test-disk"),
			})
			xml, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).NotTo(HaveOccurred())

			localMockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				localMockLibvirt.DomainEXPECT().Free()
				return localMockLibvirt.VirtDomain, nil
			})
			localMockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			localMockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).Times(2).Return(string(xml), nil)
			localMockLibvirt.DomainEXPECT().GetBlockInfo(gomock.Any(), gomock.Any()).AnyTimes().Return(&libvirt.DomainBlockInfo{
				Capacity: 10 * 1024 * 1024 * 1024,
				Physical: 20 * 1024 * 1024 * 1024,
			}, nil)

			manager, err := NewLibvirtDomainManager(localMockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			Expect(err).ToNot(HaveOccurred())
			newspec, err := manager.SyncVMI(vmi, true, &cmdv1.VirtualMachineOptions{VirtualMachineSMBios: &cmdv1.SMBios{}})
			Expect(err).ToNot(HaveOccurred())
			Expect(newspec).ToNot(BeNil())
		})
	})

	Context("test marking graceful shutdown", func() {
		DescribeTable("should defer ACPI while launcher prepares or commits overlays", func(phase api.SnapshotOverlayPhase, graceSeconds int64, elapsed time.Duration) {
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).AnyTimes().DoAndReturn(mockDomainWithFreeExpectation)
			metadataCache.SnapshotOverlay.Store(api.SnapshotOverlayMetadata{Phase: phase})
			manager, err := newLibvirtDomainManagerDefault()
			Expect(err).NotTo(HaveOccurred())
			vmi := newVMI(testNamespace, testVmName)
			vmi.Spec.TerminationGracePeriodSeconds = &graceSeconds
			if elapsed > 0 {
				started := metav1.NewTime(time.Now().Add(-elapsed))
				metadataCache.GracePeriod.Store(api.GracePeriodMetadata{DeletionTimestamp: &started})
			}

			Expect(manager.SignalShutdownVMI(vmi)).To(Succeed())
			grace, _ := metadataCache.GracePeriod.Load()
			Expect(grace.DeletionTimestamp).NotTo(BeNil())
			Expect(manager.SignalShutdownVMI(vmi)).To(Succeed())
			retried, _ := metadataCache.GracePeriod.Load()
			Expect(retried.DeletionTimestamp).To(Equal(grace.DeletionTimestamp))

			metadataCache.SnapshotOverlay.Store(api.SnapshotOverlayMetadata{Phase: api.SnapshotOverlayCommitted})
			mockLibvirt.DomainEXPECT().ShutdownFlags(libvirt.DOMAIN_SHUTDOWN_DEFAULT).Return(nil)
			Expect(manager.SignalShutdownVMI(vmi)).To(Succeed())
		},
			Entry("preparing", api.SnapshotOverlayPreparing, int64(30), time.Duration(0)),
			Entry("committing", api.SnapshotOverlayCommitting, int64(30), time.Duration(0)),
			Entry("leaving grace expiry to virt-handler", api.SnapshotOverlayCommitting, int64(30), 26*time.Second),
			Entry("using the existing short grace period", api.SnapshotOverlayCommitting, int64(6), 2*time.Second),
		)

		DescribeTable("should proceed with ACPI when waiting cannot help", func(phase api.SnapshotOverlayPhase) {
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().ShutdownFlags(libvirt.DOMAIN_SHUTDOWN_DEFAULT).Return(nil)
			metadataCache.SnapshotOverlay.Store(api.SnapshotOverlayMetadata{Phase: phase})
			started := metav1.NewTime(time.Now().Add(-time.Second))
			metadataCache.GracePeriod.Store(api.GracePeriodMetadata{DeletionTimestamp: &started})
			manager, err := newLibvirtDomainManagerDefault()
			Expect(err).NotTo(HaveOccurred())
			vmi := newVMI(testNamespace, testVmName)

			Expect(manager.SignalShutdownVMI(vmi)).To(Succeed())
			grace, _ := metadataCache.GracePeriod.Load()
			Expect(grace.DeletionTimestamp).To(Equal(&started))
		},
			Entry("commit failed", api.SnapshotOverlayCommitFailed),
			Entry("commit cannot start without the transaction reference", api.SnapshotOverlayReady),
			Entry("commit finished", api.SnapshotOverlayCommitted),
			Entry("preparation failed safely", api.SnapshotOverlaySnapshotFailed),
		)

		It("Should set metadata when calling MarkGracefulShutdown api", func() {
			manager, _ := newLibvirtDomainManagerDefault()
			manager.MarkGracefulShutdownVMI()

			gracePeriod, _ := metadataCache.GracePeriod.Load()
			Expect(gracePeriod.MarkedForGracefulShutdown).To(Equal(virtpointer.P(true)))
		})

		It("Should signal graceful shutdown after marked for shutdown", func() {
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).AnyTimes().DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().ShutdownFlags(libvirt.DOMAIN_SHUTDOWN_DEFAULT).Return(nil)

			manager, _ := newLibvirtDomainManagerDefault()

			vmi := newVMI(testNamespace, testVmName)
			manager.SignalShutdownVMI(vmi)

			gracePeriod, _ := metadataCache.GracePeriod.Load()
			Expect(gracePeriod.DeletionTimestamp).NotTo(BeNil())
		})
	})
	Context("test migration monitor", func() {
		It("migration should be canceled if it's not progressing", func() {
			migrationDone := make(chan struct{})
			fake_jobinfo := &libvirt.DomainJobInfo{
				Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
				DataRemaining:    32479827394,
				DataRemainingSet: true,
			}

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         2,
				CompletionTimeoutPerGiB: 300,
			}

			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}

			now := metav1.Now()
			migrationMetadata, _ := metadataCache.Migration.Load()
			migrationMetadata.StartTimestamp = &now
			metadataCache.Migration.Store(migrationMetadata)

			manager := &LibvirtDomainManager{
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().Return(fake_jobinfo, nil)
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetJobInfo().Return(&libvirt.DomainJobInfo{Type: libvirt.DOMAIN_JOB_UNBOUNDED}, nil)
			mockLibvirt.DomainEXPECT().AbortJob().DoAndReturn(func() error {
				go func() {
					time.Sleep(100 * time.Millisecond)
					close(migrationDone)
				}()
				return nil
			})

			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, options.AllowPostCopy)
			monitor.startMonitor(make(chan error, 1))
		})
		It("migration abort should be retried after transient failure", func() {
			migrationDone := make(chan struct{})
			fake_jobinfo := &libvirt.DomainJobInfo{
				Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
				DataRemaining:    32479827394,
				DataRemainingSet: true,
			}

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         2,
				CompletionTimeoutPerGiB: 300,
			}

			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}

			now := metav1.Now()
			migrationMetadata, _ := metadataCache.Migration.Load()
			migrationMetadata.StartTimestamp = &now
			metadataCache.Migration.Store(migrationMetadata)

			manager := &LibvirtDomainManager{
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			abortStatus := func() string {
				m, _ := metadataCache.Migration.Load()
				return m.AbortStatus
			}

			Expect(abortStatus()).To(Equal(""))

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().Return(fake_jobinfo, nil)

			// First attempt: cancelMigration sets AbortInProgress, GetJobInfo fails → AbortFailed
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetJobInfo().DoAndReturn(func() (*libvirt.DomainJobInfo, error) {
				Expect(abortStatus()).To(Equal(string(v1.MigrationAbortInProgress)))
				return nil, fmt.Errorf("transient error")
			})

			// Reaching this point proves the monitor saw AbortFailed and retried.
			// cancelMigration has already overwritten it back to AbortInProgress.
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetJobInfo().DoAndReturn(func() (*libvirt.DomainJobInfo, error) {
				Expect(abortStatus()).To(Equal(string(v1.MigrationAbortInProgress)))
				return &libvirt.DomainJobInfo{Type: libvirt.DOMAIN_JOB_UNBOUNDED}, nil
			})
			mockLibvirt.DomainEXPECT().AbortJob().DoAndReturn(func() error {
				go func() {
					time.Sleep(100 * time.Millisecond)
					close(migrationDone)
				}()
				return nil
			})

			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, options.AllowPostCopy)
			monitor.startMonitor(make(chan error, 1))
			Eventually(abortStatus, 500*time.Millisecond, 50*time.Millisecond).Should(Equal(string(v1.MigrationAbortSucceeded)))
		})
		DescribeTable("migration should be canceled when GetJobStats does not report progress", func(stubGetJobStats func()) {
			migrationDone := make(chan struct{})

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         3,
				CompletionTimeoutPerGiB: 150,
			}

			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}

			now := metav1.Now()
			migrationMetadata, _ := metadataCache.Migration.Load()
			migrationMetadata.StartTimestamp = &now
			metadataCache.Migration.Store(migrationMetadata)

			abortStatus := func() string {
				m, _ := metadataCache.Migration.Load()
				return m.AbortStatus
			}

			manager := &LibvirtDomainManager{
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			stubGetJobStats()
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetJobInfo().Return(&libvirt.DomainJobInfo{Type: libvirt.DOMAIN_JOB_UNBOUNDED}, nil)
			mockLibvirt.DomainEXPECT().AbortJob().DoAndReturn(func() error {
				go func() {
					time.Sleep(100 * time.Millisecond)
					close(migrationDone)
				}()
				return nil
			})

			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, options.AllowPostCopy)
			monitor.startMonitor(make(chan error, 1))
			Eventually(abortStatus, 500*time.Millisecond, 50*time.Millisecond).Should(Equal(string(v1.MigrationAbortSucceeded)))
		},
			Entry("because GetJobStats keeps failing", func() {
				mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().Return(nil, fmt.Errorf("persistent stats error"))
			}),
			Entry("because GetJobStats always returns JOB_NONE", func() {
				mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().Return(
					&libvirt.DomainJobInfo{Type: libvirt.DOMAIN_JOB_NONE}, nil)
			}),
		)
		It("migration should be canceled if timeout has been reached", func() {
			migrationDone := make(chan struct{})
			var migrationData = 32479827394
			fake_jobinfo := func() *libvirt.DomainJobInfo {
				migrationData -= 125
				return &libvirt.DomainJobInfo{
					Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
					DataRemaining:    uint64(migrationData),
					DataRemainingSet: true,
				}
			}()

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         3,
				CompletionTimeoutPerGiB: 150,
			}
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}

			now := metav1.Now()
			migrationMetadata, _ := metadataCache.Migration.Load()
			migrationMetadata.StartTimestamp = &now
			metadataCache.Migration.Store(migrationMetadata)

			manager := &LibvirtDomainManager{
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().Return(fake_jobinfo, nil)
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetJobInfo().Return(&libvirt.DomainJobInfo{Type: libvirt.DOMAIN_JOB_UNBOUNDED}, nil)
			mockLibvirt.DomainEXPECT().AbortJob().DoAndReturn(func() error {
				go func() {
					time.Sleep(100 * time.Millisecond)
					close(migrationDone)
				}()
				return nil
			})

			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, options.AllowPostCopy)
			monitor.startMonitor(make(chan error, 1))
		})
		It("migration should switch to PostCopy", func() {
			migrationDone := make(chan struct{})
			var migrationData = 32479827394
			fake_jobinfo := func() *libvirt.DomainJobInfo {
				// stop decreasing data and close the channel otherwise this
				// job will run indefinitely until timeout
				if migrationData <= 32479826519 {
					close(migrationDone)
					return &libvirt.DomainJobInfo{}
				}

				migrationData -= 125
				return &libvirt.DomainJobInfo{
					Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
					DataRemaining:    uint64(migrationData),
					DataRemainingSet: true,
					MemIterationSet:  true,
					MemIteration:     2,
				}
			}

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         3,
				CompletionTimeoutPerGiB: 1,
				AllowPostCopy:           true,
				AllowWorkloadDisruption: true,
			}
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}

			manager := &LibvirtDomainManager{
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().DoAndReturn(func(flag libvirt.DomainGetJobStatsFlags) (*libvirt.DomainJobInfo, error) {
				return fake_jobinfo(), nil
			})
			mockLibvirt.DomainEXPECT().MigrateStartPostCopy(gomock.Eq(uint32(0))).Times(1).Return(nil)

			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, options.AllowPostCopy)
			monitor.startMonitor(make(chan error, 1))
		})

		It("migration should switch to PostCopy eventually", func() {
			migrationDone := make(chan struct{})
			var migrationData = 32479827394
			fake_jobinfo := func() *libvirt.DomainJobInfo {
				// stop decreasing data and close the channel otherwise this
				// job will run indefinitely until timeout
				if migrationData <= 32479826519 {
					close(migrationDone)
					return &libvirt.DomainJobInfo{}
				}

				migrationData -= 125
				return &libvirt.DomainJobInfo{
					Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
					DataRemaining:    uint64(migrationData),
					DataRemainingSet: true,
					MemIterationSet:  true,
					MemIteration:     2,
				}
			}

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         3,
				CompletionTimeoutPerGiB: 1,
				AllowPostCopy:           true,
				AllowWorkloadDisruption: true,
			}
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}

			manager := &LibvirtDomainManager{
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().DoAndReturn(func(flag libvirt.DomainGetJobStatsFlags) (*libvirt.DomainJobInfo, error) {
				return fake_jobinfo(), nil
			})

			counter := 0
			mockLibvirt.DomainEXPECT().MigrateStartPostCopy(gomock.Eq(uint32(0))).Times(2).DoAndReturn(func(flag uint32) error {
				if counter == 0 {
					counter += 1
					return libvirt.Error{

						Code:    1,
						Domain:  1,
						Message: "internal error: unable to execute QEMU command 'migrate-start-postcopy': Postcopy must be started after migration has been started",
						Level:   libvirt.ERR_ERROR,
					}
				}
				return nil
			})

			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, options.AllowPostCopy)
			monitor.startMonitor(make(chan error, 1))
		})
		It("migration should switch to Paused if AllowWorkloadDisruption is allowed and PostCopy is not", func() {
			migrationDone := make(chan struct{})
			var migrationData = 32479827394
			fake_jobinfo := func() *libvirt.DomainJobInfo {
				// stop decreasing data and close the channel otherwise this
				// job will run indefinitely until timeout
				if migrationData <= 32479826519 {
					close(migrationDone)
					return &libvirt.DomainJobInfo{}
				}

				migrationData -= 125
				return &libvirt.DomainJobInfo{
					Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
					DataRemaining:    uint64(migrationData),
					DataRemainingSet: true,
					MemIterationSet:  true,
					MemIteration:     2,
				}
			}

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         3,
				CompletionTimeoutPerGiB: 1,
				AllowPostCopy:           false,
				AllowWorkloadDisruption: true,
			}
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}

			manager := &LibvirtDomainManager{
				paused: pausedVMIs{
					paused: make(map[types.UID]bool),
				},
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().DoAndReturn(func(flag libvirt.DomainGetJobStatsFlags) (*libvirt.DomainJobInfo, error) {
				return fake_jobinfo(), nil
			})
			mockLibvirt.DomainEXPECT().Suspend().Times(1).Return(nil)

			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, options.AllowPostCopy)
			monitor.startMonitor(make(chan error, 1))
		})
		It("migration should pause rather than switch to PostCopy when a hook disabled post-copy", func() {
			migrationDone := make(chan struct{})
			var migrationData = 32479827394
			fake_jobinfo := func() *libvirt.DomainJobInfo {
				// stop decreasing data and close the channel otherwise this
				// job will run indefinitely until timeout
				if migrationData <= 32479826519 {
					close(migrationDone)
					return &libvirt.DomainJobInfo{}
				}

				migrationData -= 125
				return &libvirt.DomainJobInfo{
					Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
					DataRemaining:    uint64(migrationData),
					DataRemainingSet: true,
					MemIterationSet:  true,
					MemIteration:     2,
				}
			}

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         3,
				CompletionTimeoutPerGiB: 1,
				AllowPostCopy:           true,
				AllowWorkloadDisruption: true,
			}
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}

			manager := &LibvirtDomainManager{
				paused: pausedVMIs{
					paused: make(map[types.UID]bool),
				},
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().DoAndReturn(func(flag libvirt.DomainGetJobStatsFlags) (*libvirt.DomainJobInfo, error) {
				return fake_jobinfo(), nil
			})
			mockLibvirt.DomainEXPECT().MigrateStartPostCopy(gomock.Any()).Times(0)
			mockLibvirt.DomainEXPECT().Suspend().Times(1).Return(nil)

			// A PreMigrationSource hook removed the post-copy flag after the options were computed.
			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, false)
			monitor.startMonitor(make(chan error, 1))
		})
		It("migration should switch to PostCopy when a hook enabled post-copy", func() {
			migrationDone := make(chan struct{})
			var migrationData = 32479827394
			fake_jobinfo := func() *libvirt.DomainJobInfo {
				// stop decreasing data and close the channel otherwise this
				// job will run indefinitely until timeout
				if migrationData <= 32479826519 {
					close(migrationDone)
					return &libvirt.DomainJobInfo{}
				}

				migrationData -= 125
				return &libvirt.DomainJobInfo{
					Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
					DataRemaining:    uint64(migrationData),
					DataRemainingSet: true,
					MemIterationSet:  true,
					MemIteration:     2,
				}
			}

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         3,
				CompletionTimeoutPerGiB: 1,
				AllowPostCopy:           false,
				AllowWorkloadDisruption: true,
			}
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}

			manager := &LibvirtDomainManager{
				paused: pausedVMIs{
					paused: make(map[types.UID]bool),
				},
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().DoAndReturn(func(flag libvirt.DomainGetJobStatsFlags) (*libvirt.DomainJobInfo, error) {
				return fake_jobinfo(), nil
			})
			mockLibvirt.DomainEXPECT().MigrateStartPostCopy(gomock.Any()).Times(1).Return(nil)
			mockLibvirt.DomainEXPECT().Suspend().Times(0)

			// A PreMigrationSource hook added the post-copy flag after the options were computed.
			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, true)
			monitor.startMonitor(make(chan error, 1))
		})
		It("migration should be canceled if Paused workload didn't migrate until timeout was reached", func() {
			migrationDone := make(chan struct{})
			var migrationData = 32479827394
			fake_jobinfo := func() *libvirt.DomainJobInfo {
				migrationData -= 125
				return &libvirt.DomainJobInfo{
					Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
					DataRemaining:    uint64(migrationData),
					DataRemainingSet: true,
					MemIterationSet:  true,
					MemIteration:     2,
				}
			}

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         3,
				CompletionTimeoutPerGiB: 1,
				AllowPostCopy:           false,
				AllowWorkloadDisruption: true,
			}
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}
			now := metav1.Now()
			migrationMetadata, _ := metadataCache.Migration.Load()
			migrationMetadata.StartTimestamp = &now
			metadataCache.Migration.Store(migrationMetadata)

			manager := &LibvirtDomainManager{
				paused: pausedVMIs{
					paused: make(map[types.UID]bool),
				},
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().DoAndReturn(func(flag libvirt.DomainGetJobStatsFlags) (*libvirt.DomainJobInfo, error) {
				return fake_jobinfo(), nil
			})
			mockLibvirt.DomainEXPECT().Suspend().Times(1).Return(nil)
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetJobInfo().Return(&libvirt.DomainJobInfo{Type: libvirt.DOMAIN_JOB_UNBOUNDED}, nil)
			mockLibvirt.DomainEXPECT().AbortJob().DoAndReturn(func() error {
				go func() {
					time.Sleep(100 * time.Millisecond)
					close(migrationDone)
				}()
				return nil
			})

			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, options.AllowPostCopy)
			monitor.startMonitor(make(chan error, 1))
		})
		// This is incomplete as it is not verifying that we abort. Previously it wasn't even testing anything at all
		It("migration should be canceled when requested", func() {
			migrationUid := types.UID("111222333")

			now := metav1.Now()
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:   migrationUid,
				StartTimestamp: &now,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)

			// These lines do not test anything but needs to be here because otherwise test will panic
			mockLibvirt.DomainEXPECT().AbortJob().MaxTimes(1)
			migrationInProgress := func() *libvirt.DomainJobInfo {
				return &libvirt.DomainJobInfo{
					Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
					DataRemaining:    uint64(32479827394),
					DataRemainingSet: true,
				}
			}()
			mockLibvirt.DomainEXPECT().GetJobInfo().MaxTimes(1).Return(migrationInProgress, nil)

			manager, _ := newLibvirtDomainManagerDefault()

			migrationMetadata, _ := metadataCache.Migration.Load()
			migrationMetadata.StartTimestamp = &now
			migrationMetadata.UID = migrationUid
			metadataCache.Migration.Store(migrationMetadata)

			manager.CancelVMIMigration(vmi)

			// Allow the aync-abort (goroutine) to be processed before finishing.
			// This is required in order to allow the expected calls to occur.
			time.Sleep(2 * time.Second)

			migration, _ := metadataCache.Migration.Load()
			Expect(migration.AbortStatus).To(Equal(string(v1.MigrationAbortSucceeded)))
		})

		It("shouldn't be able to call cancel migration more than once", func() {
			now := metav1.Time{Time: time.Unix(time.Now().UTC().Unix(), 0)}
			secondBefore := metav1.Time{Time: now.Add(-time.Second)}
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID:   "111222333",
				StartTimestamp: &now,
			}

			migrationMetadata, _ := metadataCache.Migration.Load()
			migrationMetadata.UID = vmi.Status.MigrationState.MigrationUID
			migrationMetadata.AbortStatus = string(v1.MigrationAbortInProgress)
			migrationMetadata.StartTimestamp = &secondBefore
			metadataCache.Migration.Store(migrationMetadata)

			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)

			manager, _ := newLibvirtDomainManagerDefault()
			manager.CancelVMIMigration(vmi)
		})
		It("monitor should exit when migration done channel is closed", func() {
			migrationDone := make(chan struct{})

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         3,
				CompletionTimeoutPerGiB: 150,
			}
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}

			migrationMetadata, _ := metadataCache.Migration.Load()
			migrationMetadata.UID = vmi.Status.MigrationState.MigrationUID
			metadataCache.Migration.Store(migrationMetadata)

			manager := &LibvirtDomainManager{
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).DoAndReturn(
				func(flags libvirt.DomainGetJobStatsFlags) (*libvirt.DomainJobInfo, error) {
					close(migrationDone)
					return &libvirt.DomainJobInfo{
						Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
						DataRemainingSet: true,
						DataRemaining:    uint64(32479827777),
					}, nil
				},
			)

			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, options.AllowPostCopy)
			done := make(chan struct{})
			go func() {
				monitor.startMonitor(make(chan error, 1))
				close(done)
			}()
			Eventually(done, 5*time.Second).Should(BeClosed())
		})
		It("monitor should signal error on ready channel if it fails to start", func() {
			migrationDone := make(chan struct{})

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         3,
				CompletionTimeoutPerGiB: 150,
			}
			vmi := newVMI(testNamespace, testVmName)

			manager := &LibvirtDomainManager{
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, fmt.Errorf("domain not found"))

			monitor := newMigrationMonitor(vmi, manager, options, migrationDone, options.AllowPostCopy)
			ready := make(chan error, 1)
			monitor.startMonitor(ready)
			Expect(ready).To(Receive(MatchError(ContainSubstring("domain not found"))))
		})
	})

	Context("migrate() concurrency", func() {
		const minimalDomainXML = `<domain type="kvm"><name>testnamespace_testvmi</name><uuid>12345</uuid><devices></devices></domain>`

		var manager *LibvirtDomainManager
		var vmi *v1.VirtualMachineInstance

		migrationOptions := func() *cmdclient.MigrationOptions {
			return &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         150,
				CompletionTimeoutPerGiB: 150,
			}
		}

		setupMigrateHelperMocks := func() {
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).AnyTimes().Return(minimalDomainXML, nil)
			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DOMAIN_XML_MIGRATABLE).AnyTimes().Return(minimalDomainXML, nil)
		}

		BeforeEach(func() {
			vmi = newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}
			manager = &LibvirtDomainManager{
				virConn:       mockLibvirt.VirtConnection,
				virtShareDir:  testVirtShareDir,
				metadataCache: metadataCache,
				cpuSetGetter:  fakeCpuSetGetter,
			}
			manager.initializeMigrationMetadata(vmi, v1.MigrationPreCopy)
		})

		It("should set success result when MigrateToURI3 succeeds", func() {
			// Monitor: lookup domain for monitor loop
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				mockLibvirt.DomainEXPECT().Free()
				return mockLibvirt.VirtDomain, nil
			})
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().Return(&libvirt.DomainJobInfo{
				Type: libvirt.DOMAIN_JOB_NONE,
			}, nil)

			// migrateHelper: lookup domain
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				mockLibvirt.DomainEXPECT().Free()
				return mockLibvirt.VirtDomain, nil
			})
			setupMigrateHelperMocks()
			mockLibvirt.DomainEXPECT().MigrateToURI3(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			done := make(chan struct{})
			go func() {
				defer close(done)
				manager.migrate(vmi, migrationOptions())
			}()
			Eventually(done, 10*time.Second).Should(BeClosed())

			migration, _ := metadataCache.Migration.Load()
			Expect(migration.Failed).To(BeFalse())
			Expect(migration.EndTimestamp).ToNot(BeNil())
		})

		It("should set failure result when MigrateToURI3 fails without abort", func() {
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				mockLibvirt.DomainEXPECT().Free()
				return mockLibvirt.VirtDomain, nil
			})
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().Return(&libvirt.DomainJobInfo{
				Type: libvirt.DOMAIN_JOB_NONE,
			}, nil)

			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				mockLibvirt.DomainEXPECT().Free()
				return mockLibvirt.VirtDomain, nil
			})
			setupMigrateHelperMocks()
			mockLibvirt.DomainEXPECT().MigrateToURI3(gomock.Any(), gomock.Any(), gomock.Any()).Return(fmt.Errorf("connection reset"))

			done := make(chan struct{})
			go func() {
				defer close(done)
				manager.migrate(vmi, migrationOptions())
			}()
			Eventually(done, 10*time.Second).Should(BeClosed())

			migration, _ := metadataCache.Migration.Load()
			Expect(migration.Failed).To(BeTrue())
			Expect(migration.FailureReason).To(ContainSubstring("connection reset"))
			Expect(migration.EndTimestamp).ToNot(BeNil())
			Expect(migration.AbortStatus).To(Equal(""))
		})

		It("should resolve abort before setting migration result when abort succeeds during MigrateToURI3", func() {
			migrateBlocking := make(chan struct{})
			abortOrdered := make(chan struct{})

			// Monitor: lookup + job stats for the loop
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				mockLibvirt.DomainEXPECT().Free()
				return mockLibvirt.VirtDomain, nil
			})
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().Return(&libvirt.DomainJobInfo{
				Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
				DataRemaining:    32479827394,
				DataRemainingSet: true,
			}, nil)

			// migrateHelper: lookup domain
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				mockLibvirt.DomainEXPECT().Free()
				return mockLibvirt.VirtDomain, nil
			})
			setupMigrateHelperMocks()

			// MigrateToURI3 blocks until abort releases it
			mockLibvirt.DomainEXPECT().MigrateToURI3(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ string, _ *libvirt.DomainMigrateParameters, _ libvirt.DomainMigrateFlags) error {
					<-migrateBlocking
					return fmt.Errorf("operation aborted: canceled by client")
				})

			// asyncMigrationAbort: lookup domain
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				mockLibvirt.DomainEXPECT().Free()
				return mockLibvirt.VirtDomain, nil
			})
			mockLibvirt.DomainEXPECT().GetJobInfo().Return(&libvirt.DomainJobInfo{Type: libvirt.DOMAIN_JOB_UNBOUNDED}, nil)
			mockLibvirt.DomainEXPECT().AbortJob().DoAndReturn(func() error {
				close(abortOrdered)
				// Simulate libvirt abort delay: MigrateToURI3 returns after AbortJob
				go func() {
					time.Sleep(50 * time.Millisecond)
					close(migrateBlocking)
				}()
				return nil
			})

			done := make(chan struct{})
			go func() {
				defer close(done)
				manager.migrate(vmi, migrationOptions())
			}()

			// Wait for MigrateToURI3 to be blocking, then trigger abort
			time.Sleep(500 * time.Millisecond)
			manager.CancelVMIMigration(vmi)

			Eventually(abortOrdered, 5*time.Second).Should(BeClosed())
			Eventually(done, 10*time.Second).Should(BeClosed())

			migration, _ := metadataCache.Migration.Load()
			Expect(migration.AbortStatus).To(Equal(string(v1.MigrationAbortSucceeded)))
			Expect(migration.Failed).To(BeTrue())
			Expect(migration.EndTimestamp).ToNot(BeNil())
		})

		It("should resolve abort before setting migration result when abort fails during MigrateToURI3", func() {
			migrateBlocking := make(chan struct{})

			// Monitor
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				mockLibvirt.DomainEXPECT().Free()
				return mockLibvirt.VirtDomain, nil
			})
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().Return(&libvirt.DomainJobInfo{
				Type:             libvirt.DOMAIN_JOB_UNBOUNDED,
				DataRemaining:    32479827394,
				DataRemainingSet: true,
			}, nil)

			// migrateHelper
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				mockLibvirt.DomainEXPECT().Free()
				return mockLibvirt.VirtDomain, nil
			})
			setupMigrateHelperMocks()

			mockLibvirt.DomainEXPECT().MigrateToURI3(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ string, _ *libvirt.DomainMigrateParameters, _ libvirt.DomainMigrateFlags) error {
					<-migrateBlocking
					return fmt.Errorf("connection reset")
				})

			// asyncMigrationAbort: domain lookup fails
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				// Release MigrateToURI3 after abort fails
				go func() {
					time.Sleep(50 * time.Millisecond)
					close(migrateBlocking)
				}()
				return nil, fmt.Errorf("domain not found")
			})

			done := make(chan struct{})
			go func() {
				defer close(done)
				manager.migrate(vmi, migrationOptions())
			}()

			time.Sleep(500 * time.Millisecond)
			manager.CancelVMIMigration(vmi)
			Eventually(done, 10*time.Second).Should(BeClosed())

			migration, _ := metadataCache.Migration.Load()
			Expect(migration.AbortStatus).To(Equal(string(v1.MigrationAbortFailed)))
			Expect(migration.Failed).To(BeTrue())
			Expect(migration.EndTimestamp).ToNot(BeNil())
		})

		It("should handle late abort after MigrateToURI3 already returned", func() {
			// Monitor
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				mockLibvirt.DomainEXPECT().Free()
				return mockLibvirt.VirtDomain, nil
			})
			mockLibvirt.DomainEXPECT().GetState().AnyTimes().Return(libvirt.DOMAIN_RUNNING, 1, nil)
			mockLibvirt.DomainEXPECT().GetJobStats(libvirt.DomainGetJobStatsFlags(0)).AnyTimes().Return(&libvirt.DomainJobInfo{
				Type: libvirt.DOMAIN_JOB_NONE,
			}, nil)

			// migrateHelper
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(func(_ string) (cli.VirDomain, error) {
				mockLibvirt.DomainEXPECT().Free()
				return mockLibvirt.VirtDomain, nil
			})
			setupMigrateHelperMocks()
			mockLibvirt.DomainEXPECT().MigrateToURI3(gomock.Any(), gomock.Any(), gomock.Any()).Return(fmt.Errorf("connection reset"))

			done := make(chan struct{})
			go func() {
				defer close(done)
				manager.migrate(vmi, migrationOptions())
			}()
			Eventually(done, 10*time.Second).Should(BeClosed())

			// Migration already finished — EndTimestamp is set
			migration, _ := metadataCache.Migration.Load()
			Expect(migration.Failed).To(BeTrue())
			Expect(migration.EndTimestamp).ToNot(BeNil())
			endTimestamp := migration.EndTimestamp.DeepCopy()

			// Late abort: cancelMigration is a no-op because EndTimestamp is already set
			manager.CancelVMIMigration(vmi)

			// EndTimestamp should not be overwritten
			migration, _ = metadataCache.Migration.Load()
			Expect(migration.EndTimestamp).To(Equal(endTimestamp))
		})
	})

	Context("on successful VirtualMachineInstance migrate", func() {

		It("should fail without set transport", func() {
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
				TargetPod:    "fakepod",
			}

			manager, _ := newLibvirtDomainManagerDefault()
			Expect(manager.PrepareMigrationTarget(vmi, true, &cmdv1.VirtualMachineOptions{})).
				To(MatchError(ContainSubstring("unsupported migration transport")))
		})

		It("should prepare the target pod", func() {
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
				TargetPod:    "fakepod",
			}
			vmi.Status.MigrationTransport = v1.MigrationTransportUnix

			By("PrepareMigrationTarget safepath requires an absolute, existing directory")
			testVirtShareDir = GinkgoT().TempDir()

			manager, _ := newLibvirtDomainManagerDefault()
			Expect(manager.PrepareMigrationTarget(vmi, true, &cmdv1.VirtualMachineOptions{})).To(Succeed())
		})

		Context("vGPU live migration target", func() {
			const (
				vGPUResourceName = "nvidia.com/gpu_name1"
				vGPUName         = "gpu0"
				vGPUMdevUUID     = "123456789-1"
			)

			It("should add vGPUs to converter context when migration target has single vGPU and vGPU live migration is enabled", func() {
				envVar := util.ResourceNameToEnvVar(v1.MDevResourcePrefix, vGPUResourceName)
				Expect(os.Setenv(envVar, vGPUMdevUUID)).To(Succeed())
				DeferCleanup(func() { _ = os.Unsetenv(envVar) })

				vmi := newVMI(testNamespace, testVmName)
				vmi.Annotations = map[string]string{}
				vmi.Spec.Domain.Devices.GPUs = []v1.GPU{
					{DeviceName: vGPUResourceName, Name: vGPUName},
				}
				vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
					MigrationUID: "111222333",
					TargetPod:    "fakepod",
				}

				options := &cmdv1.VirtualMachineOptions{
					ClusterConfig: &cmdv1.ClusterConfig{MDevVGPULiveMigrationEnabled: true},
				}
				manager, err := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
				Expect(err).ToNot(HaveOccurred())
				libvirtManager := manager.(*LibvirtDomainManager)

				c, err := libvirtManager.generateConverterContext(vmi, false, options, true)
				Expect(err).ToNot(HaveOccurred())

				Expect(c.GPUHostDevices).To(HaveLen(1), "vGPUs (GPU host devices) should be added to the migration target context")
				Expect(c.GPUHostDevices[0].Type).To(Equal(api.HostDeviceMDev), "migration target vGPU should be an MDev host device")
				Expect(c.GPUHostDevices[0].Alias).ToNot(BeNil())
				Expect(c.GPUHostDevices[0].Alias.GetName()).To(ContainSubstring(vGPUName))
			})
		})

		It("should detect inprogress migration job", func() {
			vmi := newVMI(testNamespace, testVmName)
			vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{
				MigrationUID: "111222333",
			}

			startupMigrationMetadata, _ := metadataCache.Migration.Load()
			startupMigrationMetadata.UID = vmi.Status.MigrationState.MigrationUID
			t := metav1.Now()
			startupMigrationMetadata.StartTimestamp = &t
			metadataCache.Migration.Store(startupMigrationMetadata)
			manager, _ := newLibvirtDomainManagerDefault()

			options := &cmdclient.MigrationOptions{
				Bandwidth:               resource.MustParse("64Mi"),
				ProgressTimeout:         150,
				CompletionTimeoutPerGiB: 300,
			}
			Expect(manager.MigrateVMI(vmi, options)).To(Succeed())
			migration, _ := metadataCache.Migration.Load()
			Expect(migration).To(Equal(startupMigrationMetadata))
		})
	})

	Context("on successful VirtualMachineInstance kill", func() {
		DescribeTable("should try to undefine a VirtualMachineInstance in state",
			func(state libvirt.DomainState) {
				mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
				mockLibvirt.DomainEXPECT().UndefineFlags(libvirt.DOMAIN_UNDEFINE_KEEP_NVRAM | libvirt.DOMAIN_UNDEFINE_CHECKPOINTS_METADATA).Return(nil)
				manager, _ := NewLibvirtDomainManager(mockLibvirt.VirtConnection, "fake", "fake", nil, "/usr/share/", ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
				Expect(manager.DeleteVMI(newVMI(testNamespace, testVmName))).To(Succeed())
			},
			Entry("crashed", libvirt.DOMAIN_CRASHED),
			Entry("shutoff", libvirt.DOMAIN_SHUTOFF),
		)
		DescribeTable("should try to destroy a VirtualMachineInstance in state",
			func(state libvirt.DomainState) {
				mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
				mockLibvirt.DomainEXPECT().GetState().Return(state, 1, nil)
				mockLibvirt.DomainEXPECT().DestroyFlags(libvirt.DOMAIN_DESTROY_GRACEFUL).Return(nil)
				manager, _ := newLibvirtDomainManagerDefault()
				Expect(manager.KillVMI(newVMI(testNamespace, testVmName))).To(Succeed())
			},
			Entry("shuttingDown", libvirt.DOMAIN_SHUTDOWN),
			Entry("running", libvirt.DOMAIN_RUNNING),
			Entry("paused", libvirt.DOMAIN_PAUSED),
		)
	})
	DescribeTable("on successful list all domains",
		func(state libvirt.DomainState, kubevirtState api.LifeCycle, libvirtReason int, kubevirtReason api.StateChangeReason) {

			// Make sure that we always free the domain after use
			mockLibvirt.DomainEXPECT().Free()
			mockLibvirt.DomainEXPECT().GetState().Return(state, libvirtReason, nil).AnyTimes()
			mockLibvirt.DomainEXPECT().GetName().Return("test", nil)
			x, err := xml.MarshalIndent(api.NewMinimalDomainSpec("test"), "", "\t")
			Expect(err).ToNot(HaveOccurred())

			mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).Return(string(x), nil)
			mockLibvirt.ConnectionEXPECT().ListAllDomains(gomock.Eq(libvirt.CONNECT_LIST_DOMAINS_ACTIVE|libvirt.CONNECT_LIST_DOMAINS_INACTIVE)).Return([]cli.VirDomain{mockLibvirt.VirtDomain}, nil)

			manager, _ := newLibvirtDomainManagerDefault()
			doms, err := manager.ListAllDomains()
			Expect(err).NotTo(HaveOccurred())
			Expect(doms).To(HaveLen(1))

			domain := doms[0]
			domain.Spec.XMLName = xml.Name{}

			Expect(&domain.Spec).To(Equal(api.NewMinimalDomainSpec("test")))
			Expect(domain.Status.Status).To(Equal(kubevirtState))
			Expect(domain.Status.Reason).To(Equal(kubevirtReason))
		},
		Entry("crashed", libvirt.DOMAIN_CRASHED, api.Crashed, int(libvirt.DOMAIN_CRASHED_UNKNOWN), api.ReasonUnknown),
		Entry("shutoff", libvirt.DOMAIN_SHUTOFF, api.Shutoff, int(libvirt.DOMAIN_SHUTOFF_DESTROYED), api.ReasonDestroyed),
		Entry("shutdown", libvirt.DOMAIN_SHUTDOWN, api.Shutdown, int(libvirt.DOMAIN_SHUTDOWN_USER), api.ReasonUser),
		Entry("unknown", libvirt.DOMAIN_NOSTATE, api.NoState, int(libvirt.DOMAIN_NOSTATE_UNKNOWN), api.ReasonUnknown),
		Entry("running", libvirt.DOMAIN_RUNNING, api.Running, int(libvirt.DOMAIN_RUNNING_UNKNOWN), api.ReasonUnknown),
		Entry("paused", libvirt.DOMAIN_PAUSED, api.Paused, int(libvirt.DOMAIN_PAUSED_STARTING_UP), api.ReasonPausedStartingUp),
	)

	Context("on successful GetAllDomainStats", func() {
		It("should return content", func() {
			const (
				domainStats = libvirt.DOMAIN_STATS_BALLOON |
					libvirt.DOMAIN_STATS_CPU_TOTAL |
					libvirt.DOMAIN_STATS_VCPU |
					libvirt.DOMAIN_STATS_INTERFACE |
					libvirt.DOMAIN_STATS_BLOCK |
					libvirt.DOMAIN_STATS_DIRTYRATE
				flags = libvirt.CONNECT_GET_ALL_DOMAINS_STATS_RUNNING | libvirt.CONNECT_GET_ALL_DOMAINS_STATS_PAUSED | libvirt.CONNECT_GET_ALL_DOMAINS_STATS_NOWAIT
			)
			fakeDomainStats := []*stats.DomainStats{
				{},
			}

			mockLibvirt.ConnectionEXPECT().GetDomainStats(domainStats, gomock.Any(), flags).Return(fakeDomainStats, nil)

			manager, _ := newLibvirtDomainManagerDefault()
			domStats, err := manager.GetDomainStats()

			Expect(err).ToNot(HaveOccurred())
			Expect(domStats).ToNot(BeNil())
		})
	})

	Context("device alias injection in getDomainStats", func() {
		const (
			domainStats = libvirt.DOMAIN_STATS_BALLOON |
				libvirt.DOMAIN_STATS_CPU_TOTAL |
				libvirt.DOMAIN_STATS_VCPU |
				libvirt.DOMAIN_STATS_INTERFACE |
				libvirt.DOMAIN_STATS_BLOCK |
				libvirt.DOMAIN_STATS_DIRTYRATE
			flags = libvirt.CONNECT_GET_ALL_DOMAINS_STATS_RUNNING | libvirt.CONNECT_GET_ALL_DOMAINS_STATS_PAUSED | libvirt.CONNECT_GET_ALL_DOMAINS_STATS_NOWAIT
		)

		It("should inject aliases from cached map into net and block stats", func() {
			fakeDomainStats := []*stats.DomainStats{{
				Net: []stats.DomainStatsNet{
					{NameSet: true, Name: "vnet0"},
					{NameSet: true, Name: "vnet-unknown"},
					{NameSet: false, Name: "vnet1"},
				},
				Block: []stats.DomainStatsBlock{
					{NameSet: true, Name: "vda"},
					{NameSet: true, Name: "vdc"},
				},
			}}

			mockLibvirt.ConnectionEXPECT().GetDomainStats(domainStats, gomock.Any(), flags).Return(fakeDomainStats, nil)

			manager, _ := newLibvirtDomainManagerDefault()
			mgr := manager.(*LibvirtDomainManager)
			mgr.devAliasMap = map[string]string{
				"vnet0": "ua-net0",
				"vnet1": "ua-net1",
				"vda":   "ua-disk0",
			}

			domStats, err := mgr.getDomainStats()
			Expect(err).ToNot(HaveOccurred())
			Expect(domStats).To(HaveLen(1))

			Expect(domStats[0].Net[0].AliasSet).To(BeTrue())
			Expect(domStats[0].Net[0].Alias).To(Equal("ua-net0"))
			Expect(domStats[0].Net[1].AliasSet).To(BeFalse(), "unknown device should not get alias")
			Expect(domStats[0].Net[2].AliasSet).To(BeFalse(), "NameSet=false should skip alias lookup")

			Expect(domStats[0].Block[0].Alias).To(Equal("ua-disk0"))
			Expect(domStats[0].Block[1].Alias).To(BeEmpty(), "device not in cache should have no alias")
		})
	})

	Context("on failed GetAllDomainStats", func() {
		It("should return err if domainStats are nil", func() {
			const (
				domainStats = libvirt.DOMAIN_STATS_BALLOON |
					libvirt.DOMAIN_STATS_CPU_TOTAL |
					libvirt.DOMAIN_STATS_VCPU |
					libvirt.DOMAIN_STATS_INTERFACE |
					libvirt.DOMAIN_STATS_BLOCK |
					libvirt.DOMAIN_STATS_DIRTYRATE
				flags = libvirt.CONNECT_GET_ALL_DOMAINS_STATS_RUNNING | libvirt.CONNECT_GET_ALL_DOMAINS_STATS_PAUSED | libvirt.CONNECT_GET_ALL_DOMAINS_STATS_NOWAIT
			)
			fakeDomainStats := []*stats.DomainStats{}

			mockLibvirt.ConnectionEXPECT().GetDomainStats(domainStats, gomock.Any(), flags).Return(fakeDomainStats, nil)
			manager, _ := newLibvirtDomainManagerDefault()
			domStats, err := manager.GetDomainStats()

			Expect(domStats).To(BeNil())
			Expect(err).To(MatchError("empty DomainStats"))
		})
	})

	Context("when live migration is in progress", func() {
		It("should still collect stats using NOWAIT flag", func() {
			const (
				domainStats = libvirt.DOMAIN_STATS_BALLOON |
					libvirt.DOMAIN_STATS_CPU_TOTAL |
					libvirt.DOMAIN_STATS_VCPU |
					libvirt.DOMAIN_STATS_INTERFACE |
					libvirt.DOMAIN_STATS_BLOCK |
					libvirt.DOMAIN_STATS_DIRTYRATE
				flags = libvirt.CONNECT_GET_ALL_DOMAINS_STATS_RUNNING | libvirt.CONNECT_GET_ALL_DOMAINS_STATS_PAUSED | libvirt.CONNECT_GET_ALL_DOMAINS_STATS_NOWAIT
			)

			now := metav1.Now()
			migrationMetadata, _ := metadataCache.Migration.Load()
			migrationMetadata.StartTimestamp = &now
			metadataCache.Migration.Store(migrationMetadata)

			fakeDomainStats := []*stats.DomainStats{{}}
			mockLibvirt.ConnectionEXPECT().GetDomainStats(domainStats, gomock.Any(), flags).Return(fakeDomainStats, nil)

			manager, _ := newLibvirtDomainManagerDefault()
			domStats, err := manager.GetDomainStats()

			Expect(err).ToNot(HaveOccurred())
			Expect(domStats).ToNot(BeNil())
		})
	})

	Context("on failed GetDomainSpecWithRuntimeInfo", func() {
		It("should fall back to returning domain spec without runtime info", func() {
			manager, _ := newLibvirtDomainManagerDefault()

			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_RUNNING, 1, nil)

			vmi := newVMI(testNamespace, testVmName)

			domainSpec := expectedDomainFor(vmi)

			domainXml, err := xml.MarshalIndent(domainSpec, "", "\t")
			Expect(err).ToNot(HaveOccurred())

			gomock.InOrder(
				// First call is via GetDomainSpecWithRuntimeInfo. Force an error
				mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(0)).MaxTimes(4).Return("", libvirt.Error{Code: libvirt.ERR_NO_DOMAIN}),
				// Subsequent calls are via GetDomainSpec
				mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(libvirt.DOMAIN_XML_INACTIVE)).MaxTimes(2).Return(string(domainXml), nil),
				mockLibvirt.DomainEXPECT().GetXMLDesc(libvirt.DomainXMLFlags(libvirt.DOMAIN_XML_MIGRATABLE)).MaxTimes(2).Return(string(domainXml), nil),
			)

			// we need the non-typecast object to make the function we want to test available
			libvirtmanager := manager.(*LibvirtDomainManager)

			domSpec, err := libvirtmanager.getDomainSpec(mockLibvirt.VirtDomain)
			Expect(err).ToNot(HaveOccurred())
			Expect(domSpec).ToNot(BeNil())
		})

		Context("on call to GetGuestOSInfo", func() {
			var libvirtmanager DomainManager
			var agentStore agentpoller.AsyncAgentStore

			BeforeEach(func() {
				agentStore = agentpoller.NewAsyncAgentStore()
				libvirtmanager, _ = NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, &agentStore, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			})

			It("should report nil when no OS info exists in the cache", func() {
				Expect(libvirtmanager.GetGuestOSInfo()).To(BeNil())
			})

			It("should report OS info when it exists in the cache", func() {
				fakeInfo := api.GuestOSInfo{
					Name: "TestGuestOSName",
				}
				agentStore.Store(libvirt.DOMAIN_GUEST_INFO_OS, fakeInfo)

				osInfo := libvirtmanager.GetGuestOSInfo()
				Expect(*osInfo).To(Equal(fakeInfo))
			})
		})

		Context("on call to InterfacesStatus", func() {
			var libvirtmanager DomainManager
			var agentStore agentpoller.AsyncAgentStore

			BeforeEach(func() {
				agentStore = agentpoller.NewAsyncAgentStore()
				libvirtmanager, _ = NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, &agentStore, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)
			})

			It("should return nil when no interfaces exists in the cache", func() {
				Expect(libvirtmanager.InterfacesStatus()).To(BeNil())
			})

			It("should report interfaces info when interfaces exists", func() {
				fakeInterfaces := []api.InterfaceStatus{{
					InterfaceName: "eth1",
					Mac:           "00:00:00:00:00:01",
				}}
				agentStore.Store(libvirt.DOMAIN_GUEST_INFO_INTERFACES, fakeInterfaces)
				interfacesStatus := agentStore.GetInterfaceStatus()

				Expect(interfacesStatus).To(Equal(fakeInterfaces))
			})
		})
	})

	It("executes GetGuestInfo", func() {
		agentStore := agentpoller.NewAsyncAgentStore()
		agentStore.Store(libvirt.DOMAIN_GUEST_INFO_USERS, []api.User{
			{
				Name:      "test",
				Domain:    "test",
				LoginTime: 0,
			},
		})
		agentStore.Store(agentpoller.GetFilesystem, []api.Filesystem{
			{
				Name:       "test",
				Mountpoint: "/mnt/whatever",
				Type:       "fs",
				UsedBytes:  0,
				TotalBytes: 0,
				Disk: []api.FSDisk{
					{
						BusType: "scsi",
						Serial:  "testserial-1234",
					},
				},
			},
		})
		manager, _ := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, &agentStore, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)

		// we need the non-typecast object to make the function we want to test available
		libvirtmanager := manager.(*LibvirtDomainManager)

		guestInfo := libvirtmanager.GetGuestInfo()
		Expect(guestInfo.UserList).To(ConsistOf(v1.VirtualMachineInstanceGuestOSUser{
			UserName:  "test",
			Domain:    "test",
			LoginTime: 0,
		}))
		Expect(guestInfo.FSInfo.Filesystems).To(ConsistOf(v1.VirtualMachineInstanceFileSystem{
			DiskName:       "test",
			MountPoint:     "/mnt/whatever",
			FileSystemType: "fs",
			UsedBytes:      0,
			TotalBytes:     0,
			Disk: []v1.VirtualMachineInstanceFileSystemDisk{
				{
					BusType: "scsi",
					Serial:  "testserial-1234",
				},
			},
		}))
	})

	It("executes GetUsers", func() {
		agentStore := agentpoller.NewAsyncAgentStore()
		agentStore.Store(libvirt.DOMAIN_GUEST_INFO_USERS, []api.User{
			{
				Name:      "test",
				Domain:    "test",
				LoginTime: 0,
			},
		})

		manager, _ := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, &agentStore, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)

		// we need the non-typecast object to make the function we want to test available
		libvirtmanager := manager.(*LibvirtDomainManager)

		virtualMachineInstanceGuestAgentInfo := libvirtmanager.GetUsers()
		Expect(virtualMachineInstanceGuestAgentInfo).ToNot(BeEmpty())
	})

	It("executes GetFilesystems", func() {
		agentStore := agentpoller.NewAsyncAgentStore()
		agentStore.Store(agentpoller.GetFilesystem, []api.Filesystem{
			{
				Name:       "test",
				Mountpoint: "/mnt/whatever",
				Type:       "fs",
				UsedBytes:  0,
				TotalBytes: 0,
				Disk: []api.FSDisk{
					{
						BusType: "scsi",
						Serial:  "testserial-1234",
					},
				},
			},
		})

		manager, _ := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, &agentStore, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)

		// we need the non-typecast object to make the function we want to test available
		libvirtmanager := manager.(*LibvirtDomainManager)

		virtualMachineInstanceGuestAgentInfo := libvirtmanager.GetFilesystems()
		Expect(virtualMachineInstanceGuestAgentInfo).ToNot(BeEmpty())
	})

	It("executes generateCloudInitEmptyISO and succeeds", func() {
		agentStore := agentpoller.NewAsyncAgentStore()
		agentStore.Store(agentpoller.GetFilesystem, []api.Filesystem{
			{
				Name:       "test",
				Mountpoint: "/mnt/whatever",
				Type:       "fs",
				UsedBytes:  0,
				TotalBytes: 0,
				Disk: []api.FSDisk{
					{
						BusType: "scsi",
						Serial:  "testserial-1234",
					},
				},
			},
		})

		manager, _ := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, &agentStore, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)

		// we need the non-typecast object to make the function we want to test available
		libvirtmanager := manager.(*LibvirtDomainManager)

		vmi := newVMI(testNamespace, testVmName)
		vmi.Status.VolumeStatus = make([]v1.VolumeStatus, 1)
		vmi.Status.VolumeStatus[0] = v1.VolumeStatus{
			Name: "test1",
			Size: 42,
		}

		userData := "fake\nuser\ndata\n"
		networkData := "FakeNetwork"
		addCloudInitDisk(vmi, userData, networkData)
		libvirtmanager.cloudInitDataStore = &cloudinit.CloudInitData{
			DataSource: cloudinit.DataSourceNoCloud,
			VolumeName: "test1",
		}

		Expect(libvirtmanager.generateCloudInitEmptyISO(vmi, nil)).To(Succeed())

		isoPath := cloudinit.GetIsoFilePath(libvirtmanager.cloudInitDataStore.DataSource, vmi.Name, vmi.Namespace)
		stats, err := os.Stat(isoPath)
		Expect(err).ToNot(HaveOccurred())
		Expect(stats.Size()).To(Equal(int64(42)))
	})

	It("executes generateCloudInitEmptyISO and fails", func() {
		agentStore := agentpoller.NewAsyncAgentStore()
		agentStore.Store(agentpoller.GetFilesystem, []api.Filesystem{
			{
				Name:       "test",
				Mountpoint: "/mnt/whatever",
				Type:       "fs",
				UsedBytes:  0,
				TotalBytes: 0,
				Disk: []api.FSDisk{
					{
						BusType: "scsi",
						Serial:  "testserial-1234",
					},
				},
			},
		})

		manager, _ := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, &agentStore, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, false, false, false, nil)

		// we need the non-typecast object to make the function we want to test available
		libvirtmanager := manager.(*LibvirtDomainManager)

		vmi := newVMI(testNamespace, testVmName)
		vmi.Status.VolumeStatus = make([]v1.VolumeStatus, 1)

		userData := "fake\nuser\ndata\n"
		networkData := "FakeNetwork"
		addCloudInitDisk(vmi, userData, networkData)
		libvirtmanager.cloudInitDataStore = &cloudinit.CloudInitData{
			DataSource: cloudinit.DataSourceNoCloud,
			VolumeName: "test1",
		}

		err := libvirtmanager.generateCloudInitEmptyISO(vmi, nil)
		Expect(err).To(MatchError(ContainSubstring("failed to find the status of volume test1")))
	})

	Context("PCINUMAAwareTopology feature gate integration", func() {
		var vmi *v1.VirtualMachineInstance
		var manager DomainManager

		BeforeEach(func() {
			vmi = newVMI(testNamespace, testVmName)
			var err error
			manager, err = newLibvirtDomainManagerDefault()
			Expect(err).ToNot(HaveOccurred())
		})

		It("should set PCINUMAAwareTopologyEnabled=true when feature gate is enabled", func() {
			clusterConfig := &cmdv1.ClusterConfig{
				PCINUMAAwareTopologyEnabled: true,
			}

			options := &cmdv1.VirtualMachineOptions{
				VirtualMachineSMBios: &cmdv1.SMBios{},
				ClusterConfig:        clusterConfig,
			}

			libvirtManager := manager.(*LibvirtDomainManager)
			converterContext, err := libvirtManager.generateConverterContext(vmi, true, options, false)

			Expect(err).ToNot(HaveOccurred())
			Expect(converterContext.PCINUMAAwareTopologyEnabled).To(BeTrue())
		})

		It("should set PCINUMAAwareTopologyEnabled=false when feature gate is disabled", func() {
			clusterConfig := &cmdv1.ClusterConfig{
				PCINUMAAwareTopologyEnabled: false,
			}

			options := &cmdv1.VirtualMachineOptions{
				VirtualMachineSMBios: &cmdv1.SMBios{},
				ClusterConfig:        clusterConfig,
			}

			libvirtManager := manager.(*LibvirtDomainManager)
			converterContext, err := libvirtManager.generateConverterContext(vmi, true, options, false)

			Expect(err).ToNot(HaveOccurred())
			Expect(converterContext.PCINUMAAwareTopologyEnabled).To(BeFalse())
		})

		It("should default PCINUMAAwareTopologyEnabled=false when cluster config is nil", func() {
			options := &cmdv1.VirtualMachineOptions{
				VirtualMachineSMBios: &cmdv1.SMBios{},
				ClusterConfig:        nil,
			}

			libvirtManager := manager.(*LibvirtDomainManager)
			converterContext, err := libvirtManager.generateConverterContext(vmi, true, options, false)

			Expect(err).ToNot(HaveOccurred())
			Expect(converterContext.PCINUMAAwareTopologyEnabled).To(BeFalse())
		})

		assertGraceConversionSucceeded := func(c *convertertypes.ConverterContext, err error) {
			GinkgoHelper()
			Expect(err).ToNot(HaveOccurred())
			Expect(c).ToNot(BeNil())
			Expect(c.GraceIOVirtualizationEnabled).To(BeTrue())
			Expect(c.GraceHostDeviceAliases).To(Equal([]string{"gpu-gpu0"}))
		}
		assertGraceConversionFailedForUnsupportedArch := func(c *convertertypes.ConverterContext, err error) {
			GinkgoHelper()
			Expect(err).To(MatchError(ContainSubstring("requires PCIe placement support")))
			Expect(c).To(BeNil())
		}
		DescribeTable("should validate Grace conversion flags based on PCIe placement support",
			func(archName string, assertFn func(*convertertypes.ConverterContext, error)) {
				libvirtManager := manager.(*LibvirtDomainManager)
				vmi.Spec.Architecture = archName
				vmi.Spec.Domain.CPU = &v1.CPU{DedicatedCPUPlacement: true}
				iommuFDFile, err := os.CreateTemp(GinkgoT().TempDir(), "iommufd-test")
				Expect(err).ToNot(HaveOccurred())
				DeferCleanup(iommuFDFile.Close)
				DeferCleanup(func() {
					vmi.Spec.Architecture = ""
					libvirtManager.archConverter = nil
					libvirtManager.iommuFD = 0
				})

				options := &cmdv1.VirtualMachineOptions{
					VirtualMachineSMBios: &cmdv1.SMBios{},
					ClusterConfig: &cmdv1.ClusterConfig{
						GraceIOVirtualizationEnabled: true,
						PCINUMAAwareTopologyEnabled:  true,
					},
					GraceHostDeviceAliases: []string{"gpu-gpu0"},
				}

				libvirtManager.archConverter = arch.NewConverter(archName)
				libvirtManager.iommuFD = int(iommuFDFile.Fd())
				assertFn(libvirtManager.generateConverterContext(vmi, true, options, false))
			},
			Entry("amd64", "amd64", assertGraceConversionSucceeded),
			Entry("arm64", "arm64", assertGraceConversionSucceeded),
			Entry("s390x", "s390x", assertGraceConversionFailedForUnsupportedArch),
		)

		It("should reject Grace conversion when the IOMMUFD file descriptor is unavailable", func() {
			vmi.Spec.Domain.CPU = &v1.CPU{DedicatedCPUPlacement: true}
			options := &cmdv1.VirtualMachineOptions{
				VirtualMachineSMBios: &cmdv1.SMBios{},
				ClusterConfig: &cmdv1.ClusterConfig{
					GraceIOVirtualizationEnabled: true,
					PCINUMAAwareTopologyEnabled:  true,
				},
				GraceHostDeviceAliases: []string{"gpu-gpu0"},
			}

			libvirtManager := manager.(*LibvirtDomainManager)
			converterContext, err := libvirtManager.generateConverterContext(vmi, true, options, false)

			Expect(err).To(MatchError(ContainSubstring("requires an IOMMUFD file descriptor")))
			Expect(converterContext).To(BeNil())
		})
	})

	Context("on GuestPing", func() {
		const pingCmd = `{"execute":"guest-ping"}`

		It("should succeed when guest-ping returns successfully", func() {
			manager, _ := newLibvirtDomainManagerDefault()
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", nil)
			Expect(manager.GuestPing(testDomainName)).To(Succeed())
		})

		It("should return error when guest-ping fails and no migration is in progress", func() {
			pingErr := fmt.Errorf("guest agent not responding")
			manager, _ := newLibvirtDomainManagerDefault()
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", pingErr)
			Expect(manager.GuestPing(testDomainName)).To(MatchError(pingErr))
		})

		// GuestAgentPing is implemented as a Kubernetes exec probe running virt-probe
		// inside the compute container. Kubelet therefore executes the probe on both
		// the source and the target pods simultaneously throughout the migration.
		//
		// Pre-copy phase: source VM is still running (probe succeeds); target VM is
		// paused receiving memory pages (probe fails → must be suppressed).
		//
		// Post-copy phase: target VM is now running (probe succeeds); source VM has
		// been handed off and is in a ghost/paused state (probe fails → must be
		// suppressed).
		//
		// Suppression is gated on the error being a guest-agent-unavailable libvirt
		// error (ERR_AGENT_UNRESPONSIVE or ERR_NO_DOMAIN) so that unrelated libvirt
		// or connection errors are still surfaced even during migration.

		Context("in pre-copy migration phase", func() {
			BeforeEach(func() {
				now := metav1.Now()
				metadataCache.Migration.Store(api.MigrationMetadata{
					UID:            "test-migration-uid",
					StartTimestamp: &now,
					Mode:           v1.MigrationPreCopy,
				})
			})

			It("should not suppress a passing probe on the source pod (VM is running and reachable)", func() {
				manager, _ := newLibvirtDomainManagerDefault()
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", nil)
				Expect(manager.GuestPing(testDomainName)).To(Succeed())
			})

			It("should suppress ERR_AGENT_UNRESPONSIVE on the target pod (VM paused, receiving memory pages)", func() {
				agentErr := libvirt.Error{Code: libvirt.ERR_AGENT_UNRESPONSIVE}
				manager, _ := newLibvirtDomainManagerDefault()
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", agentErr)
				Expect(manager.GuestPing(testDomainName)).To(Succeed())
			})

			It("should suppress ERR_NO_DOMAIN on the target pod (domain not yet present)", func() {
				manager, _ := newLibvirtDomainManagerDefault()
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})
				Expect(manager.GuestPing(testDomainName)).To(Succeed())
			})

			It("should still surface unrelated libvirt errors during migration", func() {
				connErr := libvirt.Error{Code: libvirt.ERR_INTERNAL_ERROR}
				manager, _ := newLibvirtDomainManagerDefault()
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", connErr)
				Expect(manager.GuestPing(testDomainName)).To(MatchError(connErr))
			})
		})

		Context("in post-copy migration phase", func() {
			BeforeEach(func() {
				now := metav1.Now()
				metadataCache.Migration.Store(api.MigrationMetadata{
					UID:            "test-migration-uid",
					StartTimestamp: &now,
					Mode:           v1.MigrationPostCopy,
				})
			})

			It("should not suppress a passing probe on the target pod (VM is running and reachable)", func() {
				manager, _ := newLibvirtDomainManagerDefault()
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", nil)
				Expect(manager.GuestPing(testDomainName)).To(Succeed())
			})

			It("should suppress ERR_AGENT_UNRESPONSIVE on the source pod (VM handed off, no longer accessible)", func() {
				agentErr := libvirt.Error{Code: libvirt.ERR_AGENT_UNRESPONSIVE}
				manager, _ := newLibvirtDomainManagerDefault()
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", agentErr)
				Expect(manager.GuestPing(testDomainName)).To(Succeed())
			})
		})

		It("should not suppress agent errors once the migration has completed", func() {
			now := metav1.Now()
			later := metav1.NewTime(now.Add(time.Second))
			metadataCache.Migration.Store(api.MigrationMetadata{
				UID:            "test-migration-uid",
				StartTimestamp: &now,
				EndTimestamp:   &later,
			})
			agentErr := libvirt.Error{Code: libvirt.ERR_AGENT_UNRESPONSIVE}
			manager, _ := newLibvirtDomainManagerDefault()
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", agentErr)
			mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
			mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_RUNNING, int(libvirt.DOMAIN_RUNNING_UNKNOWN), nil)
			Expect(manager.GuestPing(testDomainName)).To(MatchError(agentErr))
		})

		// When no migration is in progress the probe suppression falls back to
		// isPausedButHealthy: guest agent unavailability is expected whenever the
		// domain is paused for an intentional/transient reason (user request,
		// snapshot, save, …). It must NOT be suppressed when the domain is paused
		// due to a fault (IO error, crash, postcopy failure).
		Context("when the VM is paused but in a healthy state (no migration in progress)", func() {
			var agentErr libvirt.Error

			BeforeEach(func() {
				agentErr = libvirt.Error{Code: libvirt.ERR_AGENT_UNRESPONSIVE}
			})

			DescribeTable("should suppress ERR_AGENT_UNRESPONSIVE for healthy pause reasons",
				func(pauseReason libvirt.DomainPausedReason) {
					manager, _ := newLibvirtDomainManagerDefault()
					mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", agentErr)
					mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
					mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_PAUSED, int(pauseReason), nil)
					Expect(manager.GuestPing(testDomainName)).To(Succeed())
				},
				Entry("paused by user", libvirt.DOMAIN_PAUSED_USER),
				Entry("paused for migration (pre-copy source)", libvirt.DOMAIN_PAUSED_MIGRATION),
				Entry("paused for save", libvirt.DOMAIN_PAUSED_SAVE),
				Entry("paused for dump", libvirt.DOMAIN_PAUSED_DUMP),
				Entry("paused from snapshot", libvirt.DOMAIN_PAUSED_FROM_SNAPSHOT),
				Entry("paused while shutting down", libvirt.DOMAIN_PAUSED_SHUTTING_DOWN),
				Entry("paused for snapshot", libvirt.DOMAIN_PAUSED_SNAPSHOT),
				Entry("paused while starting up", libvirt.DOMAIN_PAUSED_STARTING_UP),
				Entry("paused for postcopy migration", libvirt.DOMAIN_PAUSED_POSTCOPY),
			)

			DescribeTable("should not suppress ERR_AGENT_UNRESPONSIVE for unhealthy pause reasons",
				func(pauseReason libvirt.DomainPausedReason) {
					manager, _ := newLibvirtDomainManagerDefault()
					mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", agentErr)
					mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
					mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_PAUSED, int(pauseReason), nil)
					Expect(manager.GuestPing(testDomainName)).To(MatchError(agentErr))
				},
				Entry("paused due to IO error", libvirt.DOMAIN_PAUSED_IOERROR),
				Entry("paused due to crash", libvirt.DOMAIN_PAUSED_CRASHED),
				Entry("postcopy migration failed", libvirt.DOMAIN_PAUSED_POSTCOPY_FAILED),
				Entry("unknown pause reason", libvirt.DOMAIN_PAUSED_UNKNOWN),
			)

			It("should not suppress ERR_AGENT_UNRESPONSIVE when the domain is running (not paused)", func() {
				manager, _ := newLibvirtDomainManagerDefault()
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", agentErr)
				mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
				mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_RUNNING, 0, nil)
				Expect(manager.GuestPing(testDomainName)).To(MatchError(agentErr))
			})

			It("should suppress ERR_AGENT_UNRESPONSIVE when domain is not found (target pod before domain creation)", func() {
				manager, _ := newLibvirtDomainManagerDefault()
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", agentErr)
				mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_NO_DOMAIN})
				Expect(manager.GuestPing(testDomainName)).To(Succeed())
			})

			It("should not suppress ERR_AGENT_UNRESPONSIVE when LookupDomainByName fails with an unrelated error", func() {
				manager, _ := newLibvirtDomainManagerDefault()
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", agentErr)
				mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).Return(nil, libvirt.Error{Code: libvirt.ERR_INTERNAL_ERROR})
				Expect(manager.GuestPing(testDomainName)).To(MatchError(agentErr))
			})

			It("should suppress ERR_AGENT_UNRESPONSIVE when GetState fails (domain terminated during probe)", func() {
				manager, _ := newLibvirtDomainManagerDefault()
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", agentErr)
				mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
				mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_NOSTATE, 0, fmt.Errorf("domain gone"))
				Expect(manager.GuestPing(testDomainName)).To(Succeed())
			})
		})

		Context("when guest agent probes are paused by annotation", func() {
			It("should skip probe entirely when paused", func() {
				manager, _ := newLibvirtDomainManagerDefault()
				manager.(*LibvirtDomainManager).guestAgentProbePaused.Store(true)
				// QemuAgentCommand must not be called when the probe is paused.
				Expect(manager.GuestPing(testDomainName)).To(Succeed())
			})

			It("should resume normal probe behavior when unpaused", func() {
				agentErr := libvirt.Error{Code: libvirt.ERR_AGENT_UNRESPONSIVE}
				manager, _ := newLibvirtDomainManagerDefault()
				manager.(*LibvirtDomainManager).guestAgentProbePaused.Store(true)
				// Paused: no QemuAgentCommand call expected.
				Expect(manager.GuestPing(testDomainName)).To(Succeed())

				manager.(*LibvirtDomainManager).guestAgentProbePaused.Store(false)
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(pingCmd, testDomainName).Return("", agentErr)
				mockLibvirt.ConnectionEXPECT().LookupDomainByName(testDomainName).DoAndReturn(mockDomainWithFreeExpectation)
				mockLibvirt.DomainEXPECT().GetState().Return(libvirt.DOMAIN_RUNNING, 1, nil)
				Expect(manager.GuestPing(testDomainName)).To(MatchError(agentErr))
			})
		})
	})

	Context("on GetAgentData", func() {
		const devicesCmd = `{"execute":"guest-get-devices"}`

		const guestExecCmd = `{"execute": "guest-exec", "arguments": { "path": "cat", "arg": [ "/proc/stat" ], "capture-output":true } }`
		const guestExecStatusCmd = `{"execute": "guest-exec-status", "arguments": { "pid": 1 } }`

		var rebootCallback libvirt.DomainEventGenericCallback

		// expectGuestCatProcStat mocks the guest-exec command pair used to
		// read /proc/stat in the guest, returning the given btime value.
		expectGuestCatProcStat := func(btime int64) {
			procStat := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("cpu  100 0 0\nbtime %d\n", btime)))
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(guestExecCmd, testDomainName).Return(`{"return":{"pid":1}}`, nil).Times(1)
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(guestExecStatusCmd, testDomainName).Return(`{"return":{"exited":true,"exitcode":0,"out-data":"`+procStat+`"}}`, nil).Times(1)
		}

		newVMStatsCollectorManager := func() DomainManager {
			mockLibvirt.ConnectionEXPECT().DomainEventRebootRegister(gomock.Any()).DoAndReturn(
				func(callback libvirt.DomainEventGenericCallback) error {
					rebootCallback = callback
					return nil
				})
			manager, err := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, testDomainName, true, false, false, false, nil)
			Expect(err).ToNot(HaveOccurred())
			return manager
		}

		It("should return the agent data when the command succeeds", func() {
			const devicesData = `{"return":[{"driver-name":"vioscsi"}]}`
			manager := newVMStatsCollectorManager()
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(devicesCmd, testDomainName).Return(devicesData, nil).Times(1)

			data, err := manager.GetAgentData("guest-get-devices")
			Expect(err).ToNot(HaveOccurred())
			Expect(data).To(Equal(devicesData))
		})

		DescribeTable("should cache an empty successful result when the guest agent rejects the command", func(agentErr error) {
			manager := newVMStatsCollectorManager()
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(devicesCmd, testDomainName).Return("", agentErr).Times(1)

			data, err := manager.GetAgentData("guest-get-devices")
			Expect(err).ToNot(HaveOccurred())
			Expect(data).To(BeEmpty())

			// The empty result is cached, so the rejected command is not re-issued within the TTL.
			data, err = manager.GetAgentData("guest-get-devices")
			Expect(err).ToNot(HaveOccurred())
			Expect(data).To(BeEmpty())
		},
			Entry("agent command failed", libvirt.Error{
				Code:    libvirt.ERR_AGENT_COMMAND_FAILED,
				Message: `unable to execute QEMU agent command 'guest-get-devices': The command guest-get-devices has not been found`,
			}),
			Entry("no support", libvirt.Error{Code: libvirt.ERR_NO_SUPPORT}),
		)

		It("should return the guest boot time read from /proc/stat through guest-exec", func() {
			const btime = int64(1765102848)
			manager := newVMStatsCollectorManager()
			expectGuestCatProcStat(btime)

			// The lookup runs in the background, so the first request only
			// starts it and the result is served once it completes.
			Eventually(func(g Gomega) {
				data, err := manager.GetAgentData(stats.GuestGetBootTimeKey)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(data).To(Equal(`{"return": 1765102848}`))
			}).Should(Succeed())

			// The result is cached, so the guest is not queried again within the TTL.
			data, err := manager.GetAgentData(stats.GuestGetBootTimeKey)
			Expect(err).ToNot(HaveOccurred())
			Expect(data).To(Equal(`{"return": 1765102848}`))
		})

		It("should cache an empty successful result when the guest agent does not support guest-exec", func() {
			manager := newVMStatsCollectorManager()
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(guestExecCmd, testDomainName).Return("", libvirt.Error{Code: libvirt.ERR_NO_SUPPORT}).Times(1)

			Eventually(func(g Gomega) {
				data, err := manager.GetAgentData(stats.GuestGetBootTimeKey)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(data).To(BeEmpty())
			}).Should(Succeed())

			// The empty result is cached, so the unsupported command is not re-issued within the TTL.
			data, err := manager.GetAgentData(stats.GuestGetBootTimeKey)
			Expect(err).ToNot(HaveOccurred())
			Expect(data).To(BeEmpty())
		})

		It("should keep the boot time unavailable and retry when guest-exec is disabled in the guest agent configuration", func() {
			manager := newVMStatsCollectorManager()
			lookups := int32(0)
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(guestExecCmd, testDomainName).DoAndReturn(func(_, _ string) (string, error) {
				atomic.AddInt32(&lookups, 1)
				return "", libvirt.Error{Code: libvirt.ERR_AGENT_COMMAND_FAILED}
			}).AnyTimes()

			// The failure is transient in general, for example while the
			// guest agent restarts, so the result is not cached and the
			// command keeps being re-issued.
			Consistently(func(g Gomega) {
				data, err := manager.GetAgentData(stats.GuestGetBootTimeKey)
				g.Expect(err).To(HaveOccurred())
				g.Expect(data).To(BeEmpty())
			}).Should(Succeed())
			Expect(atomic.LoadInt32(&lookups)).To(BeNumerically(">=", 2))
		})

		It("should not block the stats collection while the boot time is being looked up", func() {
			const btime = int64(1765102848)
			manager := newVMStatsCollectorManager()
			release := make(chan struct{})
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(guestExecCmd, testDomainName).DoAndReturn(func(_, _ string) (string, error) {
				// Simulate a slow guest that stalls the lookup, longer
				// than the GetVMStats deadline on virt-handler's side.
				<-release
				return `{"return":{"pid":1}}`, nil
			}).Times(1)
			procStat := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("cpu  100 0 0\nbtime %d\n", btime)))
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(guestExecStatusCmd, testDomainName).Return(`{"return":{"exited":true,"exitcode":0,"out-data":"`+procStat+`"}}`, nil).Times(1)

			// While the lookup is stuck, the request returns immediately
			// instead of blocking until the stats deadline expires.
			done := make(chan struct{})
			var data string
			var err error
			go func() {
				data, err = manager.GetAgentData(stats.GuestGetBootTimeKey)
				close(done)
			}()
			Eventually(done, 2*time.Second).Should(BeClosed())
			Expect(err).To(MatchError(ContainSubstring("failed to get agent data for guest-get-boot-time")))
			Expect(data).To(BeEmpty())

			close(release)
			Eventually(func(g Gomega) {
				data, err := manager.GetAgentData(stats.GuestGetBootTimeKey)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(data).To(Equal(`{"return": 1765102848}`))
			}).Should(Succeed())
		})

		It("should keep the boot time unavailable and retry when guest-exec fails reading /proc/stat", func() {
			manager := newVMStatsCollectorManager()
			lookups := int32(0)
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(guestExecCmd, testDomainName).DoAndReturn(func(_, _ string) (string, error) {
				atomic.AddInt32(&lookups, 1)
				return `{"return":{"pid":1}}`, nil
			}).AnyTimes()
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(guestExecStatusCmd, testDomainName).Return(`{"return":{"exited":true,"exitcode":1,"out-data":""}}`, nil).AnyTimes()

			// The failure is only logged in the background and the result is
			// not cached, so the boot time stays unavailable and the command
			// keeps being re-issued.
			Consistently(func(g Gomega) {
				data, err := manager.GetAgentData(stats.GuestGetBootTimeKey)
				g.Expect(err).To(HaveOccurred())
				g.Expect(data).To(BeEmpty())
			}).Should(Succeed())
			Expect(atomic.LoadInt32(&lookups)).To(BeNumerically(">=", 2))
		})

		It("should keep the boot time unavailable and retry when btime is missing from /proc/stat", func() {
			manager := newVMStatsCollectorManager()
			procStat := base64.StdEncoding.EncodeToString([]byte("cpu  100 0 0\n"))
			lookups := int32(0)
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(guestExecCmd, testDomainName).DoAndReturn(func(_, _ string) (string, error) {
				atomic.AddInt32(&lookups, 1)
				return `{"return":{"pid":1}}`, nil
			}).AnyTimes()
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(guestExecStatusCmd, testDomainName).Return(`{"return":{"exited":true,"exitcode":0,"out-data":"`+procStat+`"}}`, nil).AnyTimes()

			Consistently(func(g Gomega) {
				data, err := manager.GetAgentData(stats.GuestGetBootTimeKey)
				g.Expect(err).To(HaveOccurred())
				g.Expect(data).To(BeEmpty())
			}).Should(Succeed())
			Expect(atomic.LoadInt32(&lookups)).To(BeNumerically(">=", 2))
		})

		DescribeTable("should surface libvirt errors that did not come from the guest agent", func(agentErr error) {
			manager := newVMStatsCollectorManager()
			mockLibvirt.ConnectionEXPECT().QemuAgentCommand(devicesCmd, testDomainName).Return("", agentErr)

			_, err := manager.GetAgentData("guest-get-devices")
			Expect(err).To(HaveOccurred())
		},
			Entry("internal error", libvirt.Error{Code: libvirt.ERR_INTERNAL_ERROR}),
			Entry("agent unresponsive", libvirt.Error{Code: libvirt.ERR_AGENT_UNRESPONSIVE}),
			Entry("agent command timeout", libvirt.Error{Code: libvirt.ERR_AGENT_COMMAND_TIMEOUT}),
		)

		It("should return an error for an unknown command", func() {
			manager := newVMStatsCollectorManager()
			_, err := manager.GetAgentData("guest-get-unknown")
			Expect(err).To(MatchError(ContainSubstring("cache not found")))
		})

		It("should re-issue all agent commands after a domain reboot", func() {
			const (
				before = "-before"
				after  = "-after"
			)
			manager := newVMStatsCollectorManager()

			expectAgentData := func(cmd, data string) {
				// The boot-time lookup runs in the background, so its
				// result may not be available on the first request.
				EventuallyWithOffset(1, func(g Gomega) {
					actual, err := manager.GetAgentData(cmd)
					g.Expect(err).ToNot(HaveOccurred())
					g.Expect(actual).To(Equal(data))
				}).Should(Succeed())
			}
			// Sets up the expectations for a fresh recalculation of cmd and
			// returns the data the cache should hold afterwards.
			expectFreshData := func(cmd, suffix string) string {
				if cmd == stats.GuestGetBootTimeKey {
					// The boot time is not a single agent command: it is read
					// from /proc/stat through the guest-exec command pair.
					var btime int64 = 1765102848
					if suffix == after {
						btime = 1765102999
					}
					expectGuestCatProcStat(btime)
					return fmt.Sprintf(`{"return": %d}`, btime)
				}

				data := cmd + suffix
				mockLibvirt.ConnectionEXPECT().QemuAgentCommand(`{"execute":"`+cmd+`"}`, testDomainName).Return(data, nil).Times(1)
				return data
			}

			for cmd := range agentDataCommandTTLs {
				data := expectFreshData(cmd, before)
				expectAgentData(cmd, data)
				// No new expectation, so issuing the agent command again within the TTL fails the test.
				expectAgentData(cmd, data)
			}

			Expect(rebootCallback).ToNot(BeNil())
			rebootCallback(nil, nil)

			for cmd := range agentDataCommandTTLs {
				data := expectFreshData(cmd, after)
				expectAgentData(cmd, data)
			}
		})

		It("should fail to create the manager if the reboot event callback cannot be registered", func() {
			mockLibvirt.ConnectionEXPECT().DomainEventRebootRegister(gomock.Any()).Return(fmt.Errorf("register failed"))
			_, err := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, virtconfig.DefaultARCHOVMFPath, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, testDomainName, true, false, false, false, nil)
			Expect(err).To(MatchError(ContainSubstring("failed to register reboot event callback")))
		})
	})

	DescribeTable("isAgentCommandNotSupported",
		func(err error, expected bool) {
			Expect(isAgentCommandNotSupported(err)).To(Equal(expected))
		},
		Entry("nil error", nil, false),
		Entry("unsupported argument", libvirt.Error{Code: libvirt.ERR_ARGUMENT_UNSUPPORTED}, true),
		Entry("unsupported operation", libvirt.Error{Code: libvirt.ERR_OPERATION_UNSUPPORTED}, true),
		Entry("no support", libvirt.Error{Code: libvirt.ERR_NO_SUPPORT}, true),
		Entry("wrapped no support", fmt.Errorf("agent command failed: %w", libvirt.Error{Code: libvirt.ERR_NO_SUPPORT}), true),
		Entry("agent command failed", libvirt.Error{Code: libvirt.ERR_AGENT_COMMAND_FAILED}, false),
		Entry("unrelated libvirt error", libvirt.Error{Code: libvirt.ERR_INTERNAL_ERROR}, false),
		Entry("non-libvirt error", fmt.Errorf("boom"), false),
		Entry("agent command failed", libvirt.Error{Code: libvirt.ERR_AGENT_COMMAND_FAILED}, false),
	)

	DescribeTable("isAgentCommandFailed",
		func(err error, expected bool) {
			Expect(isAgentCommandFailed(err)).To(Equal(expected))
		},
		Entry("nil error", nil, false),
		Entry("agent command failed", libvirt.Error{Code: libvirt.ERR_AGENT_COMMAND_FAILED}, true),
		Entry("agent command not found",
			libvirt.Error{
				Code:    libvirt.ERR_AGENT_COMMAND_FAILED,
				Message: `unable to execute QEMU agent command 'guest-get-devices': The command guest-get-devices has not been found`,
			}, true),
		Entry("wrapped agent command failed",
			fmt.Errorf("agent command failed: %w", libvirt.Error{Code: libvirt.ERR_AGENT_COMMAND_FAILED}), true),
		Entry("agent unresponsive", libvirt.Error{Code: libvirt.ERR_AGENT_UNRESPONSIVE}, false),
		Entry("agent command timeout", libvirt.Error{Code: libvirt.ERR_AGENT_COMMAND_TIMEOUT}, false),
		Entry("no support", libvirt.Error{Code: libvirt.ERR_NO_SUPPORT}, false),
		Entry("non-libvirt error", fmt.Errorf("boom"), false),
	)

	Context("syncGuestAgentProbePaused", func() {
		DescribeTable("should parse annotation value correctly",
			func(annotations map[string]string, expected bool) {
				manager, _ := newLibvirtDomainManagerDefault()
				ldm := manager.(*LibvirtDomainManager)
				ldm.guestAgentProbePaused.Store(!expected)
				vmi := &v1.VirtualMachineInstance{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: annotations,
					},
				}
				ldm.syncGuestAgentProbePaused(vmi)
				Expect(ldm.guestAgentProbePaused.Load()).To(Equal(expected))
			},
			Entry("annotation 'true'", map[string]string{v1.PauseGuestAgentProbesAnnotation: "true"}, true),
			Entry("annotation '1'", map[string]string{v1.PauseGuestAgentProbesAnnotation: "1"}, true),
			Entry("annotation 'TRUE'", map[string]string{v1.PauseGuestAgentProbesAnnotation: "TRUE"}, true),
			Entry("annotation 'false'", map[string]string{v1.PauseGuestAgentProbesAnnotation: "false"}, false),
			Entry("annotation '0'", map[string]string{v1.PauseGuestAgentProbesAnnotation: "0"}, false),
			Entry("annotation non-bool value", map[string]string{v1.PauseGuestAgentProbesAnnotation: "foo"}, false),
			Entry("nil annotations map", nil, false),
		)
	})

	Context("FirmwareAutoSelection feature gate integration", func() {
		var vmi *v1.VirtualMachineInstance

		BeforeEach(func() {
			vmi = newVMI(testNamespace, testVmName)
			vmi.Spec.Domain.Firmware = &v1.Firmware{
				Bootloader: &v1.Bootloader{
					EFI: &v1.EFI{
						SecureBoot: virtpointer.P(true),
					},
				},
			}
		})

		DescribeTable("should use firmware auto-selection for secure boot when the required feature gates are enabled", func(arch string, arm64SecureBoot bool) {
			vmi.Spec.Architecture = arch
			manager, err := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, "/usr/share/OVMF", ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, true, arm64SecureBoot, false, nil)
			Expect(err).ToNot(HaveOccurred())

			options := &cmdv1.VirtualMachineOptions{
				VirtualMachineSMBios: &cmdv1.SMBios{},
			}

			libvirtManager := manager.(*LibvirtDomainManager)
			converterContext, err := libvirtManager.generateConverterContext(vmi, true, options, false)

			Expect(err).ToNot(HaveOccurred())
			Expect(converterContext.EFIConfiguration).ToNot(BeNil())
			Expect(converterContext.EFIConfiguration.UsesFirmwareAutoSelection).To(BeTrue())
			Expect(converterContext.EFIConfiguration.SecureLoader).To(BeTrue())
			Expect(converterContext.EFIConfiguration.EFICode).To(BeEmpty())
			Expect(converterContext.EFIConfiguration.EFIVars).To(BeEmpty())
		},
			Entry("amd64 without the ARM64 gate", "amd64", false),
			Entry("amd64 with the ARM64 gate", "amd64", true),
			Entry("arm64 with both gates", "arm64", true),
		)

		DescribeTable("should reject ARM64 secure boot when either required feature gate is disabled", func(firmwareAutoSelection, arm64SecureBoot bool) {
			vmi.Spec.Architecture = "arm64"
			manager, err := newLibvirtDomainManagerDefault()
			Expect(err).ToNot(HaveOccurred())
			libvirtManager := manager.(*LibvirtDomainManager)
			libvirtManager.firmwareAutoSelectionEnabled = firmwareAutoSelection
			libvirtManager.arm64SecureBootEnabled = arm64SecureBoot
			libvirtManager.efiEnvironment = efi.DetectEFIEnvironment("arm64", GinkgoT().TempDir())

			_, err = libvirtManager.generateConverterContext(vmi, true, &cmdv1.VirtualMachineOptions{}, false)
			// Missing explicit firmware paths means firmware auto-selection was not used.
			Expect(err).To(MatchError(ContainSubstring("EFI OVMF roms missing")))
		},
			Entry("both gates disabled", false, false),
			Entry("FirmwareAutoSelection disabled", false, true),
			Entry("ARM64SecureBoot disabled", true, false),
		)

		DescribeTable("should use explicit EFI paths when firmware auto-selection does not apply", func(arch string, secureBoot bool, firmwareAutoSelection bool, efiCodeFile, efiVarsFile string, expectedSecureLoader bool) {
			vmi.Spec.Architecture = arch
			vmi.Spec.Domain.Firmware.Bootloader.EFI.SecureBoot = virtpointer.P(secureBoot)

			ovmfDir, err := os.MkdirTemp("", "ovmfdir")
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(os.RemoveAll, ovmfDir)
			Expect(os.WriteFile(filepath.Join(ovmfDir, efiCodeFile), []byte("code"), 0644)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(ovmfDir, efiVarsFile), []byte("vars"), 0644)).To(Succeed())

			manager, err := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, ovmfDir, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, firmwareAutoSelection, false, false, nil)
			Expect(err).ToNot(HaveOccurred())

			libvirtManager := manager.(*LibvirtDomainManager)
			libvirtManager.efiEnvironment = efi.DetectEFIEnvironment(arch, ovmfDir)

			options := &cmdv1.VirtualMachineOptions{
				VirtualMachineSMBios: &cmdv1.SMBios{},
			}

			converterContext, err := libvirtManager.generateConverterContext(vmi, true, options, false)

			Expect(err).ToNot(HaveOccurred())
			Expect(converterContext.EFIConfiguration).ToNot(BeNil())
			Expect(converterContext.EFIConfiguration.UsesFirmwareAutoSelection).To(BeFalse())
			Expect(converterContext.EFIConfiguration.SecureLoader).To(Equal(expectedSecureLoader))
			Expect(converterContext.EFIConfiguration.EFICode).To(Equal(filepath.Join(ovmfDir, efiCodeFile)))
			Expect(converterContext.EFIConfiguration.EFIVars).To(Equal(filepath.Join(ovmfDir, efiVarsFile)))
		},
			Entry("amd64 with secure boot and feature gate disabled", "amd64", true, false, efi.EFICodeSecureBoot, efi.EFIVarsSecureBoot, true),
			Entry("amd64 with secure boot disabled", "amd64", false, true, efi.EFICodeSecureBoot, efi.EFIVars, false),
			Entry("arm64 with feature gate disabled", "arm64", false, false, efi.EFICodeAARCH64, efi.EFIVarsAARCH64, false),
			Entry("arm64 with feature gate enabled and secure boot disabled", "arm64", false, true, efi.EFICodeAARCH64, efi.EFIVarsAARCH64, false),
		)

		DescribeTable("should not use firmware auto-selection for confidential computing VMs even when feature gate is enabled", func(launchSecurity *v1.LaunchSecurity, efiFiles []string) {
			vmi.Spec.Domain.Firmware.Bootloader.EFI.SecureBoot = virtpointer.P(false)
			vmi.Spec.Domain.LaunchSecurity = launchSecurity

			ovmfDir, err := os.MkdirTemp("", "ovmfdir")
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(os.RemoveAll, ovmfDir)
			for _, f := range efiFiles {
				Expect(os.WriteFile(filepath.Join(ovmfDir, f), []byte("data"), 0644)).To(Succeed())
			}

			manager, err := NewLibvirtDomainManager(mockLibvirt.VirtConnection, testVirtShareDir, testEphemeralDiskDir, nil, ovmfDir, ephemeralDiskCreatorMock, metadataCache, nil, virtconfig.DefaultDiskVerificationMemoryLimitBytes, fakeCpuSetGetter, false, nil, v1.KvmHypervisorName, "", false, true, false, false, nil)
			Expect(err).ToNot(HaveOccurred())

			libvirtManager := manager.(*LibvirtDomainManager)
			libvirtManager.efiEnvironment = efi.DetectEFIEnvironment("amd64", ovmfDir)

			options := &cmdv1.VirtualMachineOptions{
				VirtualMachineSMBios: &cmdv1.SMBios{},
			}

			converterContext, err := libvirtManager.generateConverterContext(vmi, true, options, false)

			Expect(err).ToNot(HaveOccurred())
			Expect(converterContext.EFIConfiguration).ToNot(BeNil())
			Expect(converterContext.EFIConfiguration.UsesFirmwareAutoSelection).To(BeFalse())
			Expect(converterContext.EFIConfiguration.SecureLoader).To(BeFalse())
			Expect(converterContext.EFIConfiguration.EFICode).ToNot(BeEmpty())
		},
			Entry("SEV", &v1.LaunchSecurity{SEV: &v1.SEV{}}, []string{efi.EFICodeSEV, efi.EFIVars}),
			Entry("SNP", &v1.LaunchSecurity{SNP: &v1.SEVSNP{}}, []string{efi.EFICodeSNP}),
			Entry("TDX", &v1.LaunchSecurity{TDX: &v1.TDX{}}, []string{efi.EFICodeTDX}),
		)
	})

	// TODO: test error reporting on non successful VirtualMachineInstance syncs and kill attempts
})

var _ = Describe("getAttachedDisks", func() {
	DescribeTable("should return the correct values", func(oldDisks, newDisks, expected []api.Disk) {
		res := getAttachedDisks(oldDisks, newDisks)
		Expect(res).To(Equal(expected))
	},
		Entry("be empty with empty old and new",
			[]api.Disk{},
			[]api.Disk{},
			[]api.Disk{}),
		Entry("be empty with empty old and new being identical",
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file",
					},
				},
			},
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file",
					},
				},
			},
			[]api.Disk{}),
		Entry("contain a new disk with empty having a new disk compared to old",
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file",
					},
				},
			},
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file",
					},
				},
				{
					Target: api.DiskTarget{
						Device: "sdb",
					},
					Source: api.DiskSource{
						Name: "test2",
						File: filepath.Join(v1.HotplugDiskDir, "file2"),
					},
				},
			},
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sdb",
					},
					Source: api.DiskSource{
						Name: "test2",
						File: filepath.Join(v1.HotplugDiskDir, "file2"),
					},
				},
			}),
		Entry("be empty if non-hotplug disk is added",
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file",
					},
				},
			},
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file",
					},
				},
				{
					Target: api.DiskTarget{
						Device: "sdb",
					},
					Source: api.DiskSource{
						Name: "test2",
						File: "file2",
					},
				},
			},
			[]api.Disk{}),
	)
})

var _ = Describe("getDetachedDisks", func() {
	DescribeTable("should return the correct values", func(oldDisks, newDisks, expected []api.Disk) {
		res := getDetachedDisks(oldDisks, newDisks)
		Expect(res).To(Equal(expected))
	},
		Entry("be empty with empty old and new",
			[]api.Disk{},
			[]api.Disk{},
			[]api.Disk{}),
		Entry("be empty with empty old and new being identical",
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file",
					},
				},
			},
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file",
					},
				},
			},
			[]api.Disk{}),
		Entry("contains something if new has less than old",
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file",
					},
				},
				{
					Target: api.DiskTarget{
						Device: "sdb",
					},
					Source: api.DiskSource{
						Name: "test2",
						File: filepath.Join(v1.HotplugDiskDir, "file2"),
					},
				},
			},
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file",
					},
				},
			},
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sdb",
					},
					Source: api.DiskSource{
						Name: "test2",
						File: filepath.Join(v1.HotplugDiskDir, "file2"),
					},
				},
			}),
		Entry("be empty if non-hotplug disk changed",
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file",
					},
				},
			},
			[]api.Disk{
				{
					Target: api.DiskTarget{
						Device: "sdb",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file-changed",
					},
				},
			},
			[]api.Disk{}),
	)
})

var _ = Describe("getUpdatedDisks", func() {
	It("should retain latency histograms when media is inserted into an initially empty CD-ROM", func() {
		vmi := libvmi.New(libvmi.WithEmptyCDRom(v1.DiskBusSATA, "cdrom"))
		configurator := converterstorage.NewDiskConfigurator(
			converterstorage.DiskWithArchitecture("amd64"),
		)

		var oldDomain api.Domain
		Expect(configurator.Configure(vmi, &oldDomain)).To(Succeed())
		Expect(oldDomain.Spec.Devices.Disks).To(HaveLen(1))
		Expect(oldDomain.Spec.Devices.Disks[0].Driver.Statistics).To(
			Equal(expectedLatencyHistogramStatistics()),
		)

		vmi.Spec.Volumes = []v1.Volume{{
			Name: "cdrom",
			VolumeSource: v1.VolumeSource{
				PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
					PersistentVolumeClaimVolumeSource: k8sv1.PersistentVolumeClaimVolumeSource{
						ClaimName: "cdrom-claim",
					},
					Hotpluggable: true,
				},
			},
		}}

		configurator = converterstorage.NewDiskConfigurator(
			converterstorage.DiskWithArchitecture("amd64"),
			converterstorage.DiskWithHotplugVolumes(
				map[string]v1.VolumeStatus{
					"cdrom": {Phase: v1.VolumeReady},
				},
			),
		)

		var newDomain api.Domain
		Expect(configurator.Configure(vmi, &newDomain)).To(Succeed())

		updated := getUpdatedDisks(
			oldDomain.Spec.Devices.Disks,
			newDomain.Spec.Devices.Disks,
		)

		Expect(updated).To(HaveLen(1))
		Expect(updated[0].Source).To(Equal(newDomain.Spec.Devices.Disks[0].Source))
		Expect(updated[0].Driver.Statistics).To(
			Equal(expectedLatencyHistogramStatistics()),
		)
		Expect(oldDomain.Spec.Devices.Disks[0].Source).To(Equal(api.DiskSource{}))
	})

	DescribeTable("should return the correct values", func(oldDisks, newDisks, expected []api.Disk) {
		res := getUpdatedDisks(oldDisks, newDisks)
		Expect(res).To(Equal(expected))
	},
		Entry("be empty with empty old and new",
			[]api.Disk{},
			[]api.Disk{},
			nil),
		Entry("be empty with empty old and new being identical",
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
			},
			nil),
		Entry("be empty with new disk being added",
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sdb",
					},
					Source: api.DiskSource{
						Name: "test2",
						File: filepath.Join(v1.HotplugDiskDir, "file2"),
					},
				},
			},
			nil),
		Entry("be ejected if disk removed",
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sdb",
					},
					Source: api.DiskSource{
						Name: "test2",
						File: filepath.Join(v1.HotplugDiskDir, "file2"),
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Type:   "block",
					Target: api.DiskTarget{
						Device: "sdb",
					},
					Driver: &api.DiskDriver{
						Type: "raw",
					},
				},
			},
		),
		Entry("be empty not cd-roms",
			[]api.Disk{
				{
					Device: "disk",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
			},
			[]api.Disk{
				{
					Device: "disk",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test2",
						File: filepath.Join(v1.HotplugDiskDir, "file2"),
					},
				},
			},
			nil),
		Entry("be empty if not hotplug",
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test",
						File: "file1",
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test2",
						File: "file2",
					},
				},
			},
			nil),
		Entry("cd-rom inject",
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test1",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Type:   "file",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Driver: &api.DiskDriver{
						Type: "raw",
					},
					Source: api.DiskSource{
						Name: "test1",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
			}),
		Entry("cd-rom eject",
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test1",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Type:   "block",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Driver: &api.DiskDriver{
						Type: "raw",
					},
				},
			}),
		Entry("cd-rom swap",
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test1",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test2",
						File: filepath.Join(v1.HotplugDiskDir, "file2"),
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Type:   "file",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Driver: &api.DiskDriver{
						Type: "raw",
					},
					Source: api.DiskSource{
						Name: "test2",
						File: filepath.Join(v1.HotplugDiskDir, "file2"),
					},
				},
			}),
		Entry("cd-rom swap block",
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test1",
						File: filepath.Join(v1.HotplugDiskDir, "file1"),
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Source: api.DiskSource{
						Name: "test2",
						Dev:  filepath.Join(v1.HotplugDiskDir, "file2"),
					},
				},
			},
			[]api.Disk{
				{
					Device: "cdrom",
					Type:   "block",
					Target: api.DiskTarget{
						Device: "sda",
					},
					Driver: &api.DiskDriver{
						Type: "raw",
					},
					Source: api.DiskSource{
						Name: "test2",
						Dev:  filepath.Join(v1.HotplugDiskDir, "file2"),
					},
				},
			}),
	)
})

var _ = Describe("Manager helper functions", func() {

	Context("getVMIEphemeralDisksTotalSize", func() {

		var tmpDir string
		var zeroQuantity resource.Quantity

		BeforeEach(func() {
			tmpDir = GinkgoT().TempDir()
			zeroQuantity = *resource.NewScaledQuantity(0, 0)
		})

		expectNonZeroQuantity := func(ephemeralDiskDir string) {
			By("Expecting quantity larger than zero")
			quantity := getVMIEphemeralDisksTotalSize(ephemeralDiskDir)

			Expect(quantity).ToNot(BeNil())
			Expect(quantity).ToNot(HaveValue(Equal(zeroQuantity)))
			quantityValue := quantity.Value()
			Expect(quantityValue).To(BeNumerically(">", 0))
		}

		expectZeroQuantity := func(ephemeralDiskDir string) {
			By("Expecting zero quantity")
			quantity := getVMIEphemeralDisksTotalSize(ephemeralDiskDir)

			Expect(quantity).ToNot(BeNil())
			Expect(*quantity).To(Equal(zeroQuantity))
			quantityValue := quantity.Value()
			Expect(quantityValue).To(BeNumerically("==", 0))
		}

		It("successful run with non-zero size", func() {
			By("Creating a file with non-zero size")
			Expect(os.WriteFile(filepath.Join(tmpDir, "testfile"), []byte("file contents"), 0666)).To(Succeed())

			expectNonZeroQuantity(tmpDir)
		})

		It("successful run with zero size", func() {
			By("Creating a file with non-zero size")
			Expect(os.WriteFile(filepath.Join(tmpDir, "testfile"), []byte("file contents"), 0666)).To(Succeed())

			expectNonZeroQuantity(tmpDir)
		})

		It("expect zero quantity when path does not exist", func() {
			expectZeroQuantity("path_that_doesnt_exist")
		})

		It("expect zero quantity in an empty directory", func() {
			expectZeroQuantity(tmpDir)
		})

	})

	Context("isPVCBacked", func() {
		It("should return true when volume has PersistentVolumeClaimInfo", func() {
			vmi := &v1.VirtualMachineInstance{
				Status: v1.VirtualMachineInstanceStatus{
					VolumeStatus: []v1.VolumeStatus{
						{
							Name:                      "pvc-disk",
							PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{},
						},
					},
				},
			}
			Expect(isPVCBacked("pvc-disk", vmi)).To(BeTrue())
		})

		It("should return false when volume has no PersistentVolumeClaimInfo", func() {
			vmi := &v1.VirtualMachineInstance{
				Status: v1.VirtualMachineInstanceStatus{
					VolumeStatus: []v1.VolumeStatus{
						{
							Name: "containerdisk",
						},
					},
				},
			}
			Expect(isPVCBacked("containerdisk", vmi)).To(BeFalse())
		})

		It("should return false when volume is not found", func() {
			vmi := &v1.VirtualMachineInstance{
				Status: v1.VirtualMachineInstanceStatus{
					VolumeStatus: []v1.VolumeStatus{},
				},
			}
			Expect(isPVCBacked("nonexistent", vmi)).To(BeFalse())
		})
	})

	Context("expandDiskImageOffline preallocation flag", func() {
		const (
			volumeName = "pvc-disk"
			imagePath  = "/data/disk.img"
			newSize    = 2 * 1024 * 1024
		)

		var (
			origRunQemuImgResize func([]string) ([]byte, error)
			capturedArgs         []string
		)

		BeforeEach(func() {
			origRunQemuImgResize = runQemuImgResize
			capturedArgs = nil
			runQemuImgResize = func(args []string) ([]byte, error) {
				capturedArgs = args
				return nil, nil
			}
		})

		AfterEach(func() {
			runQemuImgResize = origRunQemuImgResize
		})

		expandedPVCVMI := func(preallocated bool) *v1.VirtualMachineInstance {
			return libvmi.New(
				libvmistatus.WithStatus(libvmistatus.New(
					libvmistatus.WithVolumeStatus(v1.VolumeStatus{
						Name: volumeName,
						PersistentVolumeClaimInfo: &v1.PersistentVolumeClaimInfo{
							Preallocated: preallocated,
						},
					}),
				)),
			)
		}

		It("should request --preallocation=falloc when the PVC is preallocated", func() {
			vmi := expandedPVCVMI(true)

			Expect(expandDiskImageOffline(imagePath, newSize, isPVCPreallocated(volumeName, vmi))).To(Succeed())

			Expect(capturedArgs).To(ConsistOf("resize", "--preallocation=falloc", imagePath, strconv.FormatInt(newSize, 10)))
		})

		It("should request --preallocation=off when the PVC is not preallocated", func() {
			vmi := expandedPVCVMI(false)

			Expect(expandDiskImageOffline(imagePath, newSize, isPVCPreallocated(volumeName, vmi))).To(Succeed())

			Expect(capturedArgs).To(ConsistOf("resize", "--preallocation=off", imagePath, strconv.FormatInt(newSize, 10)))
		})
	})

	Context("possibleGuestSize", func() {

		var properDisk api.Disk
		var fakePercentFloat float64

		BeforeEach(func() {
			fakePercentFloat = 0.7648
			fakePercent := v1.Percent(fmt.Sprint(fakePercentFloat))
			fakeCapacity := int64(2345 * 3456) // We need (1-0.7648)*fakeCapacity to be > 1MiB and misaligned

			properDisk = api.Disk{
				FilesystemOverhead: &fakePercent,
				Capacity:           &fakeCapacity,
				Alias:              api.NewUserDefinedAlias("test-disk"),
			}
		})

		It("should return correct value for file backed disk", func() {
			ds := disksource.Resolve(properDisk)
			size, ok := possibleGuestSize(properDisk, ds)
			Expect(ok).To(BeTrue())

			expectedSize := int64((1 - fakePercentFloat) * float64(*properDisk.Capacity))
			expectedSize = expectedSize - expectedSize%(1024*1024)
			Expect(size).To(Equal(expectedSize))
		})

		It("should return (0, true) for a direct block device", func() {
			disk := api.Disk{Source: api.DiskSource{Dev: "/dev/vda"}}
			ds := disksource.Resolve(disk)
			size, ok := possibleGuestSize(disk, ds)
			Expect(ok).To(BeTrue())
			Expect(size).To(Equal(int64(0)))
		})

		It("should return (0, false) for a datastore backed block device with unreachable backend", func() {
			disk := api.Disk{
				Source: api.DiskSource{
					File: "/test/overlay.qcow2",
					DataStore: &api.DataStore{
						Type:   "block",
						Source: &api.DiskSource{Dev: "/dev/nonexistent"},
					},
				},
			}
			ds := disksource.Resolve(disk)
			_, ok := possibleGuestSize(disk, ds)
			Expect(ok).To(BeFalse())
		})

		It("should apply filesystem overhead for datastore backed file", func() {
			fakePercentFloat := 0.05
			fakePercent := v1.Percent(fmt.Sprint(fakePercentFloat))
			fakeCapacity := int64(100 * 1024 * 1024)
			disk := api.Disk{
				FilesystemOverhead: &fakePercent,
				Capacity:           &fakeCapacity,
				Source: api.DiskSource{
					File: "/test/overlay.qcow2",
					DataStore: &api.DataStore{
						Type:   "file",
						Source: &api.DiskSource{File: "/test/disk.img"},
					},
				},
			}
			ds := disksource.Resolve(disk)
			Expect(ds.BackendIsBlock()).To(BeFalse())
			Expect(ds.HasOverlay()).To(BeTrue())
			size, ok := possibleGuestSize(disk, ds)
			Expect(ok).To(BeTrue())
			expectedSize := int64((1 - fakePercentFloat) * float64(fakeCapacity))
			expectedSize = expectedSize - expectedSize%(1024*1024)
			Expect(size).To(Equal(expectedSize))
		})

		DescribeTable("should not be ok when", func(createDisk func() api.Disk) {
			disk := createDisk()
			ds := disksource.Resolve(disk)
			_, ok := possibleGuestSize(disk, ds)
			Expect(ok).To(BeFalse())
		},
			Entry("disk capacity is nil", func() api.Disk {
				disk := properDisk
				disk.Capacity = nil
				return disk
			}),
			Entry("filesystem overhead is nil", func() api.Disk {
				disk := properDisk
				disk.FilesystemOverhead = nil
				return disk
			}),
			Entry("filesystem overhead is invalid float", func() api.Disk {
				disk := properDisk
				badPercent := v1.Percent("3.14") // Must be between 0 and 1
				disk.FilesystemOverhead = &badPercent
				return disk
			}),
			Entry("filesystem overhead is non-float", func() api.Disk {
				disk := properDisk
				fakePercent := v1.Percent("abcdefg")
				disk.FilesystemOverhead = &fakePercent
				return disk
			}),
			Entry("dataStore backed block device with unreachable backend", func() api.Disk {
				return api.Disk{
					Source: api.DiskSource{
						File: "/test/overlay.qcow2",
						DataStore: &api.DataStore{
							Type:   "block",
							Source: &api.DiskSource{Dev: "/dev/nonexistent"},
						},
					},
				}
			}),
		)
	})
})

var _ = Describe("calculateHotplugPortCountV1", func() {
	It("should return 0 when PlacePCIDevicesOnRootComplex is true", func() {
		vmi := newVMI("testns", "kubevirt")
		vmi.Annotations = map[string]string{
			v1.PlacePCIDevicesOnRootComplex: "true",
		}
		vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{{Name: "default"}}

		Expect(calculateHotplugPortCountV1(vmi)).To(Equal(0))
	})

	It("should return 0 when there are no interfaces", func() {
		vmi := newVMI("testns", "kubevirt")
		vmi.Spec.Domain.Devices.Interfaces = nil

		Expect(calculateHotplugPortCountV1(vmi)).To(Equal(0))
	})

	DescribeTable("should return the correct port count based on interface count",
		func(interfaceCount, expectedResult int) {
			vmi := newVMI("testns", "kubevirt")
			for i := 0; i < interfaceCount; i++ {
				vmi.Spec.Domain.Devices.Interfaces = append(vmi.Spec.Domain.Devices.Interfaces,
					v1.Interface{Name: fmt.Sprintf("iface%d", i)})
			}
			Expect(calculateHotplugPortCountV1(vmi)).To(Equal(expectedResult))
		},
		Entry("with 1 interface", 1, 3),
		Entry("with 2 interfaces", 2, 2),
		Entry("with 3 interfaces", 3, 1),
		Entry("with 4 interfaces", 4, 0),
		Entry("with 5 interfaces", 5, 0),
	)
})

var _ = Describe("calculatePlaceholderCount", func() {
	It("should derive placeholders from frozen slot total when present", func() {
		vmi := newVMI("testns", "kubevirt")
		vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{{Name: "default"}}
		vmi.Annotations = map[string]string{
			v1.PciInterfaceSlotCountAnnotation: "11",
		}
		count, err := calculatePlaceholderCount(vmi)
		Expect(err).ToNot(HaveOccurred())
		Expect(count).To(Equal(10)) // max(0, 11-1) = 10
	})

	It("should clamp to zero when interfaces exceed slot total", func() {
		vmi := newVMI("testns", "kubevirt")
		vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{
			{Name: "iface1"}, {Name: "iface2"}, {Name: "iface3"},
		}
		vmi.Annotations = map[string]string{
			v1.PciInterfaceSlotCountAnnotation: "2",
		}
		count, err := calculatePlaceholderCount(vmi)
		Expect(err).ToNot(HaveOccurred())
		Expect(count).To(Equal(0)) // max(0, 2-3) = 0
	})

	It("should return error for invalid annotation value", func() {
		vmi := newVMI("testns", "kubevirt")
		vmi.Annotations = map[string]string{
			v1.PciInterfaceSlotCountAnnotation: "not-a-number",
		}
		_, err := calculatePlaceholderCount(vmi)
		Expect(err).To(HaveOccurred())
	})

	It("should fall back to v1 formula when annotation is absent", func() {
		vmi := newVMI("testns", "kubevirt")
		vmi.Spec.Domain.Devices.Interfaces = []v1.Interface{{Name: "default"}}
		count, err := calculatePlaceholderCount(vmi)
		Expect(err).ToNot(HaveOccurred())
		Expect(count).To(Equal(3)) // v1: max(0, 4-1) = 3
	})
})

var _ = Describe("calculateExtraControllerCount", func() {
	const gb = 1024 * 1024 * 1024

	domainWithDevices := func(num int) *api.DomainSpec {
		dom := &api.DomainSpec{}
		for i := 0; i < num; i++ {
			dom.Devices.Disks = append(dom.Devices.Disks, api.Disk{
				Target: api.DiskTarget{
					Bus: v1.DiskBusVirtio,
				},
			})
		}
		return dom
	}

	It("should return 0 when PlacePCIDevicesOnRootComplex is true", func() {
		vmi := newVMI("testns", "kubevirt")
		vmi.Annotations = map[string]string{
			v1.PlacePCIDevicesOnRootComplex: "true",
		}
		count, err := calculateExtraControllerCount(vmi, nil, 3)
		Expect(err).ToNot(HaveOccurred())
		Expect(count).To(Equal(0))
	})

	DescribeTable("should return extra controllers beyond placeholder count",
		func(mem uint64, portsInUse, placeholderCount, expectedResult int) {
			vmi := newVMI("testns", "kubevirt")
			domainSpec := domainWithDevices(portsInUse)
			domainSpec.Memory.Value = mem
			count, err := calculateExtraControllerCount(vmi, domainSpec, placeholderCount)
			Expect(err).ToNot(HaveOccurred())
			Expect(count).To(Equal(expectedResult))
		},
		// >2GB: v2 wants 16 total, 6 min free
		Entry(">2G, 4 devices, 3 placeholders", uint64(3*gb), 4, 3, 9),   // v2=12, 12-3=9
		Entry(">2G, 10 devices, 3 placeholders", uint64(3*gb), 10, 3, 3), // v2=6, 6-3=3
		Entry(">2G, 4 devices, 0 placeholders", uint64(3*gb), 4, 0, 12),  // v2=12, 12-0=12
		// <=2GB: v2 wants 8 total, 3 min free
		Entry("1G, 2 devices, 3 placeholders", uint64(1*gb), 2, 3, 3), // v2=6, 6-3=3
		Entry("1G, 5 devices, 3 placeholders", uint64(1*gb), 5, 3, 0), // v2=3, 3-3=0
		Entry("1G, 2 devices, 0 placeholders", uint64(1*gb), 2, 0, 6), // v2=6, 6-0=6
		Entry("2G, 4 devices, 2 placeholders", uint64(2*gb), 4, 2, 2), // v2=4, 4-2=2
		// Placeholder count exceeds v2 desired (shouldn't happen, but handle gracefully)
		Entry("1G, 7 devices, 3 placeholders", uint64(1*gb), 7, 3, 0), // v2=3, max(0, 3-3)=0
	)
})

var _ = Describe("appendPCIeRootPortControllers", func() {
	It("should append controllers with correct indices", func() {
		domainSpec := &api.DomainSpec{}
		domainSpec.Devices.Controllers = []api.Controller{
			{Type: "pci", Index: "0", Model: "pcie-root"},
			{Type: "pci", Index: "1", Model: "pcie-root-port"},
			{Type: "pci", Index: "2", Model: "pcie-root-port"},
			{Type: "usb", Index: "0", Model: "qemu-xhci"},
		}

		appendPCIeRootPortControllers(domainSpec, 3)

		Expect(domainSpec.Devices.Controllers).To(HaveLen(7))
		Expect(domainSpec.Devices.Controllers[4]).To(Equal(api.Controller{
			Type: "pci", Index: "3", Model: "pcie-root-port",
		}))
		Expect(domainSpec.Devices.Controllers[5]).To(Equal(api.Controller{
			Type: "pci", Index: "4", Model: "pcie-root-port",
		}))
		Expect(domainSpec.Devices.Controllers[6]).To(Equal(api.Controller{
			Type: "pci", Index: "5", Model: "pcie-root-port",
		}))
	})

	It("should handle empty controller list", func() {
		domainSpec := &api.DomainSpec{}
		appendPCIeRootPortControllers(domainSpec, 2)

		Expect(domainSpec.Devices.Controllers).To(HaveLen(2))
		Expect(domainSpec.Devices.Controllers[0].Index).To(Equal("1"))
		Expect(domainSpec.Devices.Controllers[1].Index).To(Equal("2"))
	})

	It("should cap at bus 0 slot limit", func() {
		domainSpec := &api.DomainSpec{}
		// Existing controllers up to index 29
		for i := 0; i <= 29; i++ {
			domainSpec.Devices.Controllers = append(domainSpec.Devices.Controllers, api.Controller{
				Type: "pci", Index: fmt.Sprintf("%d", i), Model: "pcie-root-port",
			})
		}
		// Request 5 more, but only 2 should fit (indices 30 and 31)
		appendPCIeRootPortControllers(domainSpec, 5)

		Expect(domainSpec.Devices.Controllers).To(HaveLen(32))
		Expect(domainSpec.Devices.Controllers[30].Index).To(Equal("30"))
		Expect(domainSpec.Devices.Controllers[31].Index).To(Equal("31"))
	})
})

var _ = Describe("maxPCIControllerIndex", func() {
	It("should return 0 when no controllers exist", func() {
		domainSpec := &api.DomainSpec{}
		Expect(maxPCIControllerIndex(domainSpec)).To(Equal(0))
	})

	It("should ignore non-PCI controllers", func() {
		domainSpec := &api.DomainSpec{}
		domainSpec.Devices.Controllers = []api.Controller{
			{Type: "usb", Index: "0"},
			{Type: "scsi", Index: "5"},
		}
		Expect(maxPCIControllerIndex(domainSpec)).To(Equal(0))
	})

	It("should find the highest PCI controller index", func() {
		domainSpec := &api.DomainSpec{}
		domainSpec.Devices.Controllers = []api.Controller{
			{Type: "pci", Index: "0", Model: "pcie-root"},
			{Type: "pci", Index: "3", Model: "pcie-root-port"},
			{Type: "usb", Index: "0"},
			{Type: "pci", Index: "7", Model: "pcie-root-port"},
			{Type: "pci", Index: "1", Model: "pcie-root-port"},
		}
		Expect(maxPCIControllerIndex(domainSpec)).To(Equal(7))
	})
})

var _ = Describe("calculateHotplugPortCountV2", func() {
	const gb = 1024 * 1024 * 1024

	domainWithDevices := func(num int) *api.DomainSpec {
		dom := &api.DomainSpec{}
		for i := 0; i < num; i++ {
			dom.Devices.Disks = append(dom.Devices.Disks, api.Disk{
				Target: api.DiskTarget{
					Bus: v1.DiskBusVirtio,
				},
			})
		}
		return dom
	}

	It("should return 0 when PlacePCIDevicesOnRootComplex is true", func() {
		vmi := newVMI("testns", "kubevirt")
		vmi.Annotations = map[string]string{
			v1.PlacePCIDevicesOnRootComplex: "true",
		}

		count, err := calculateHotplugPortCountV2(vmi, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(count).To(Equal(0))
	})

	DescribeTable("should return the correct port count", func(mem uint64, portsInUse, expectedResult int) {
		vmi := newVMI("testns", "kubevirt")
		domainSpec := domainWithDevices(portsInUse)
		domainSpec.Memory.Value = mem
		count, err := calculateHotplugPortCountV2(vmi, domainSpec)
		Expect(err).ToNot(HaveOccurred())
		Expect(count).To(Equal(expectedResult))
	},
		Entry("with 1G memory and no ports in use", uint64(1*gb), 0, 8),
		Entry("with 1G memory and 2 ports in use", uint64(1*gb), 2, 6),
		Entry("with 1G memory and 4 ports in use", uint64(1*gb), 4, 4),
		Entry("with 1G memory and 5 ports in use", uint64(1*gb), 5, 3),
		Entry("with 1G memory and 6 ports in use", uint64(1*gb), 6, 3),
		Entry("with 1G memory and 8 ports in use", uint64(1*gb), 8, 3),
		Entry("with 2G memory and 2 ports in use", uint64(2*gb), 2, 6),
		Entry("with 2G memory and 8 ports in use", uint64(2*gb), 8, 3),
		Entry("with 2G+ memory and 2 ports in use", uint64(2*gb+1), 2, 14),
		Entry("with 2G+ memory and 8 ports in use", uint64(2*gb+1), 8, 8),
		Entry("with 3G memory and no ports in use", uint64(3*gb), 0, 16),
		Entry("with 3G memory and 4 ports in use", uint64(3*gb), 4, 12),
		Entry("with 3G memory and 8 ports in use", uint64(3*gb), 8, 8),
		Entry("with 3G memory and 10 ports in use", uint64(3*gb), 10, 6),
		Entry("with 3G memory and 12 ports in use", uint64(3*gb), 12, 6),
		Entry("with 3G memory and 16 ports in use", uint64(3*gb), 16, 6),
	)
})

var _ = Describe("shouldExpandOffline", func() {
	It("should return false for a direct block device", func() {
		disk := api.Disk{
			Source: api.DiskSource{
				Dev: "/dev/vda",
			},
		}
		Expect(shouldExpandOffline(disk)).To(BeFalse())
	})

	It("should return false for a datastore backed block device", func() {
		disk := api.Disk{
			Source: api.DiskSource{
				File: "/test/overlay.qcow2",
				DataStore: &api.DataStore{
					Type: "block",
					Format: &api.DataStoreFormat{
						Type: "raw",
					},
					Source: &api.DiskSource{
						Dev: "/dev/vda",
					},
				},
			},
		}
		Expect(shouldExpandOffline(disk)).To(BeFalse())
	})
})

func newVMI(namespace, name string) *v1.VirtualMachineInstance {
	vmi := api2.NewMinimalVMIWithNS(namespace, name)
	v1.SetObjectDefaults_VirtualMachineInstance(vmi)
	return vmi
}

func addCloudInitDisk(vmi *v1.VirtualMachineInstance, userData string, networkData string) {
	vmi.Spec.Domain.Devices.Disks = append(vmi.Spec.Domain.Devices.Disks, v1.Disk{
		Name:  "cloudinit",
		Cache: v1.CacheWriteThrough,
		IO:    v1.IONative,
		DiskDevice: v1.DiskDevice{
			Disk: &v1.DiskTarget{
				Bus: v1.DiskBusVirtio,
			},
		},
	})
	vmi.Spec.Volumes = append(vmi.Spec.Volumes, v1.Volume{
		Name: "cloudinit",
		VolumeSource: v1.VolumeSource{
			CloudInitNoCloud: &v1.CloudInitNoCloudSource{
				UserDataBase64:    base64.StdEncoding.EncodeToString([]byte(userData)),
				NetworkDataBase64: base64.StdEncoding.EncodeToString([]byte(networkData)),
			},
		},
	})
}

func getFsImagePath(name string) string {
	return volumepath.Filesystem(name)
}

func getBlockPath(name string) string {
	return filepath.Join(string(filepath.Separator), "dev", name)
}

var _ = Describe("Cross-architecture emulation helpers", func() {
	var hostEFI *efi.EFIEnvironment

	BeforeEach(func() {
		hostEFI = efi.DetectEFIEnvironment(runtime.GOARCH, virtconfig.DefaultARCHOVMFPath)
	})

	crossArch := "arm64"
	if runtime.GOARCH == "arm64" {
		crossArch = "amd64"
	}

	DescribeTable("selectEFIEnvironment",
		func(allowCrossArch bool, guestArch string, expectRedetect bool) {
			result := selectEFIEnvironment(hostEFI, virtconfig.DefaultARCHOVMFPath, allowCrossArch, guestArch)
			if expectRedetect {
				Expect(result).ToNot(BeIdenticalTo(hostEFI))
			} else {
				Expect(result).To(BeIdenticalTo(hostEFI))
			}
		},
		Entry("returns host EFI when cross-arch is disabled", false, crossArch, false),
		Entry("returns host EFI when guest arch is empty", true, "", false),
		Entry("returns host EFI when guest arch matches host", true, runtime.GOARCH, false),
		Entry("re-detects EFI for cross-arch guest", true, crossArch, true),
	)

	DescribeTable("selectConverterArch",
		func(allowCrossArch bool, guestArch, expectedArch string) {
			l := &LibvirtDomainManager{allowCrossArchEmulation: allowCrossArch}
			result := l.selectConverterArch(guestArch)
			expected := arch.NewConverter(expectedArch)
			Expect(result).To(Equal(expected))
		},
		Entry("uses host arch when cross-arch is disabled", false, crossArch, runtime.GOARCH),
		Entry("uses host arch when guest arch is empty", true, "", runtime.GOARCH),
		Entry("uses host arch when guest arch matches host", true, runtime.GOARCH, runtime.GOARCH),
		Entry("uses guest arch for cross-arch emulation", true, crossArch, crossArch),
	)
})

var _ = Describe("findDiskFileInImageVolume", func() {
	var baseDir string

	BeforeEach(func() {
		baseDir = GinkgoT().TempDir()
	})

	It("should use single file at root for ORAS-style artifacts", func() {
		Expect(os.WriteFile(filepath.Join(baseDir, "fedora.qcow2"), []byte("fake-disk"), 0644)).To(Succeed())

		result, err := findDiskFileInImageVolume(baseDir)
		Expect(err).ToNot(HaveOccurred())
		Expect(unsafepath.UnsafeAbsolute(result.Raw())).To(HaveSuffix("/fedora.qcow2"))
	})

	It("should fallback to /disk for classic container images", func() {
		diskDir := filepath.Join(baseDir, osdisk.DiskSourceFallbackPath)
		Expect(os.MkdirAll(diskDir, 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(diskDir, "disk.img"), []byte("fake-disk"), 0644)).To(Succeed())

		result, err := findDiskFileInImageVolume(baseDir)
		Expect(err).ToNot(HaveOccurred())
		Expect(unsafepath.UnsafeAbsolute(result.Raw())).To(HaveSuffix("/disk/disk.img"))
	})

	It("should use /disk fallback when root has both a file and a directory", func() {
		Expect(os.WriteFile(filepath.Join(baseDir, "image.raw"), []byte("fake-disk"), 0644)).To(Succeed())

		diskDir := filepath.Join(baseDir, osdisk.DiskSourceFallbackPath)
		Expect(os.MkdirAll(diskDir, 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(diskDir, "disk.img"), []byte("fake-disk"), 0644)).To(Succeed())

		result, err := findDiskFileInImageVolume(baseDir)
		Expect(err).ToNot(HaveOccurred())
		Expect(unsafepath.UnsafeAbsolute(result.Raw())).To(HaveSuffix("/disk/disk.img"))
	})

	It("should fail when directory is empty", func() {
		_, err := findDiskFileInImageVolume(baseDir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("could not determine disk file"))
	})

	It("should fail when multiple files at root and no /disk fallback", func() {
		Expect(os.WriteFile(filepath.Join(baseDir, "disk1.qcow2"), []byte("fake"), 0644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(baseDir, "disk2.qcow2"), []byte("fake"), 0644)).To(Succeed())

		_, err := findDiskFileInImageVolume(baseDir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("could not determine disk file"))
	})

	It("should fail when directory does not exist", func() {
		_, err := findDiskFileInImageVolume(filepath.Join(baseDir, "nonexistent"))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to read image volume directory"))
	})
})

var _ = Describe("PreBoot artifact paths", func() {
	var manager *LibvirtDomainManager
	var vmi *v1.VirtualMachineInstance

	BeforeEach(func() {
		ephemeralDir := GinkgoT().TempDir()
		manager = &LibvirtDomainManager{ephemeralDiskDir: ephemeralDir, virtShareDir: ephemeralDir}
		vmi = &v1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "test-uid"}}
	})

	It("omits a cloud-init artifact when none was generated", func() {
		paths := manager.preBootArtifactPaths(vmi)
		Expect(paths).NotTo(HaveKey("cloudInitISO"))
		Expect(paths).To(HaveKeyWithValue("ephemeralDiskDir", manager.ephemeralDiskDir))
	})

	It("includes the cloud-init artifact once its ISO exists on disk", func() {
		manager.cloudInitDataStore = &cloudinit.CloudInitData{DataSource: cloudinit.DataSourceNoCloud}
		isoPath := cloudinit.GetIsoFilePath(cloudinit.DataSourceNoCloud, vmi.Name, vmi.Namespace)
		Expect(os.MkdirAll(filepath.Dir(isoPath), 0755)).To(Succeed())
		Expect(os.WriteFile(isoPath, []byte("iso"), 0600)).To(Succeed())
		DeferCleanup(os.RemoveAll, filepath.Dir(isoPath))

		paths := manager.preBootArtifactPaths(vmi)
		Expect(paths).To(HaveKeyWithValue("cloudInitISO", isoPath))
	})
})

var _ = Describe("VMState layout normalization", func() {
	const legacyUUID = "12345678-1234-1234-1234-123456789abc"

	var root string

	BeforeEach(func() {
		root = GinkgoT().TempDir()
	})

	Context("readVMStateLayoutVersion", func() {
		It("should return 0 when the layout marker is absent", func() {
			version, err := readVMStateLayoutVersion(root)
			Expect(err).ToNot(HaveOccurred())
			Expect(version).To(Equal(0))
		})

		It("should return the recorded version for a valid marker", func() {
			metaDir := filepath.Join(root, util.VMStateDirMeta)
			Expect(os.MkdirAll(metaDir, 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(metaDir, util.VMStateFileLayout), []byte(" 7\n"), 0644)).To(Succeed())

			version, err := readVMStateLayoutVersion(root)
			Expect(err).ToNot(HaveOccurred())
			Expect(version).To(Equal(7))
		})

		It("should error on non-integer marker content", func() {
			metaDir := filepath.Join(root, util.VMStateDirMeta)
			Expect(os.MkdirAll(metaDir, 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(metaDir, util.VMStateFileLayout), []byte("not-a-number"), 0644)).To(Succeed())

			_, err := readVMStateLayoutVersion(root)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("writeVMStateLayoutVersion", func() {
		It("should create meta/ and write a version that reads back", func() {
			Expect(writeVMStateLayoutVersion(root, 3)).To(Succeed())

			version, err := readVMStateLayoutVersion(root)
			Expect(err).ToNot(HaveOccurred())
			Expect(version).To(Equal(3))
		})
	})

	Context("findLegacyTPMUUIDDirs", func() {
		It("should return nil when the swtpm directory is missing", func() {
			dirs, err := findLegacyTPMUUIDDirs(root)
			Expect(err).ToNot(HaveOccurred())
			Expect(dirs).To(BeNil())
		})

		It("should return only UUID-shaped subdirectories, ignoring others", func() {
			swtpmDir := filepath.Join(root, util.VMStateDirSwtpmLegacy)
			Expect(os.MkdirAll(filepath.Join(swtpmDir, legacyUUID), 0755)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(swtpmDir, "lost+found"), 0755)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(swtpmDir, "not-a-uuid"), 0755)).To(Succeed())

			dirs, err := findLegacyTPMUUIDDirs(root)
			Expect(err).ToNot(HaveOccurred())
			Expect(dirs).To(ConsistOf(legacyUUID))
		})
	})

	Context("findLegacyNVRAMVarsFile", func() {
		It("should return an empty string when no VARS file exists", func() {
			path, err := findLegacyNVRAMVarsFile(root)
			Expect(err).ToNot(HaveOccurred())
			Expect(path).To(BeEmpty())
		})

		It("should return the absolute path of a matching VARS file", func() {
			nvramDir := filepath.Join(root, util.VMStateDirNVRAMLegacy)
			Expect(os.MkdirAll(nvramDir, 0755)).To(Succeed())
			varsPath := filepath.Join(nvramDir, "myvm_VARS.fd")
			Expect(os.WriteFile(varsPath, []byte("vars"), 0644)).To(Succeed())

			path, err := findLegacyNVRAMVarsFile(root)
			Expect(err).ToNot(HaveOccurred())
			Expect(path).To(Equal(varsPath))
		})
	})

	Context("pathExists", func() {
		It("should report true for an existing directory", func() {
			exists, err := pathExists(root)
			Expect(err).ToNot(HaveOccurred())
			Expect(exists).To(BeTrue())
		})

		It("should report false for a missing path", func() {
			exists, err := pathExists(filepath.Join(root, "nonexistent"))
			Expect(err).ToNot(HaveOccurred())
			Expect(exists).To(BeFalse())
		})
	})

	Context("ensureVMStateSymlink", func() {
		var target string

		BeforeEach(func() {
			target = filepath.Join(root, "target")
			Expect(os.MkdirAll(target, 0755)).To(Succeed())
		})

		It("should create a symlink pointing at the target", func() {
			link := filepath.Join(root, "link")
			Expect(ensureVMStateSymlink(target, link)).To(Succeed())

			resolved, err := os.Readlink(link)
			Expect(err).ToNot(HaveOccurred())
			Expect(resolved).To(Equal(target))
		})

		It("should be idempotent when the link already exists", func() {
			link := filepath.Join(root, "link")
			Expect(ensureVMStateSymlink(target, link)).To(Succeed())
			Expect(ensureVMStateSymlink(target, link)).To(Succeed())

			resolved, err := os.Readlink(link)
			Expect(err).ToNot(HaveOccurred())
			Expect(resolved).To(Equal(target))
		})

		It("should replace an empty directory at the link path", func() {
			link := filepath.Join(root, "link")
			Expect(os.MkdirAll(link, 0755)).To(Succeed())

			Expect(ensureVMStateSymlink(target, link)).To(Succeed())

			resolved, err := os.Readlink(link)
			Expect(err).ToNot(HaveOccurred())
			Expect(resolved).To(Equal(target))
		})

		It("should refuse to replace a non-empty directory at the link path", func() {
			link := filepath.Join(root, "link")
			Expect(os.MkdirAll(link, 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(link, "keep"), []byte("data"), 0644)).To(Succeed())

			err := ensureVMStateSymlink(target, link)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("refusing to replace non-empty directory"))
		})
	})

	Context("normalizeLegacyTPM", func() {
		var logger *log.FilteredLogger

		BeforeEach(func() {
			logger = log.Log
		})

		It("should migrate a single legacy TPM directory to canonical tpm/", func() {
			legacyDir := filepath.Join(root, util.VMStateDirSwtpmLegacy, legacyUUID)
			Expect(os.MkdirAll(legacyDir, 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(legacyDir, "marker"), []byte("tpmstate"), 0644)).To(Succeed())

			Expect((&LibvirtDomainManager{}).normalizeLegacyTPM(logger, root)).To(Succeed())

			tpmDir := filepath.Join(root, util.VMStateDirTPM)
			Expect(pathExists(tpmDir)).To(BeTrue())
			data, err := os.ReadFile(filepath.Join(tpmDir, "marker"))
			Expect(err).ToNot(HaveOccurred())
			Expect(string(data)).To(Equal("tpmstate"))
			Expect(pathExists(legacyDir)).To(BeFalse())
		})

		It("should skip and leave legacy dirs untouched when tpm/ already exists", func() {
			Expect(os.MkdirAll(filepath.Join(root, util.VMStateDirTPM), 0755)).To(Succeed())
			legacyDir := filepath.Join(root, util.VMStateDirSwtpmLegacy, legacyUUID)
			Expect(os.MkdirAll(legacyDir, 0755)).To(Succeed())

			Expect((&LibvirtDomainManager{}).normalizeLegacyTPM(logger, root)).To(Succeed())

			Expect(pathExists(legacyDir)).To(BeTrue())
		})

		It("should not migrate when multiple legacy UUID directories are present", func() {
			otherUUID := "abcdef12-3456-7890-abcd-ef1234567890"
			legacyDir1 := filepath.Join(root, util.VMStateDirSwtpmLegacy, legacyUUID)
			legacyDir2 := filepath.Join(root, util.VMStateDirSwtpmLegacy, otherUUID)
			Expect(os.MkdirAll(legacyDir1, 0755)).To(Succeed())
			Expect(os.MkdirAll(legacyDir2, 0755)).To(Succeed())

			Expect((&LibvirtDomainManager{}).normalizeLegacyTPM(logger, root)).To(Succeed())

			Expect(pathExists(filepath.Join(root, util.VMStateDirTPM))).To(BeFalse())
			Expect(pathExists(legacyDir1)).To(BeTrue())
			Expect(pathExists(legacyDir2)).To(BeTrue())
		})

		It("should recover a staged tpm.migrating directory after a crash", func() {
			migrating := filepath.Join(root, util.VMStateDirTPM+".migrating")
			Expect(os.MkdirAll(migrating, 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(migrating, "marker"), []byte("staged"), 0644)).To(Succeed())

			Expect((&LibvirtDomainManager{}).normalizeLegacyTPM(logger, root)).To(Succeed())

			tpmDir := filepath.Join(root, util.VMStateDirTPM)
			data, err := os.ReadFile(filepath.Join(tpmDir, "marker"))
			Expect(err).ToNot(HaveOccurred())
			Expect(string(data)).To(Equal("staged"))
		})
	})

	Context("normalizeLegacyEFI", func() {
		var logger *log.FilteredLogger

		BeforeEach(func() {
			logger = log.Log
		})

		It("should migrate a legacy nvram VARS file to canonical efi/efi_vars.fd", func() {
			nvramDir := filepath.Join(root, util.VMStateDirNVRAMLegacy)
			Expect(os.MkdirAll(nvramDir, 0755)).To(Succeed())
			legacyVars := filepath.Join(nvramDir, "myvm_VARS.fd")
			Expect(os.WriteFile(legacyVars, []byte("efistate"), 0644)).To(Succeed())

			Expect(normalizeLegacyEFI(logger, root)).To(Succeed())

			data, err := os.ReadFile(filepath.Join(root, util.VMStateDirEFI, util.VMStateEFIVarsFile))
			Expect(err).ToNot(HaveOccurred())
			Expect(string(data)).To(Equal("efistate"))
			Expect(pathExists(legacyVars)).To(BeFalse())
		})

		It("should skip and leave the legacy file when canonical efi_vars.fd already exists", func() {
			efiDir := filepath.Join(root, util.VMStateDirEFI)
			Expect(os.MkdirAll(efiDir, 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(efiDir, util.VMStateEFIVarsFile), []byte("canonical"), 0644)).To(Succeed())
			nvramDir := filepath.Join(root, util.VMStateDirNVRAMLegacy)
			Expect(os.MkdirAll(nvramDir, 0755)).To(Succeed())
			legacyVars := filepath.Join(nvramDir, "myvm_VARS.fd")
			Expect(os.WriteFile(legacyVars, []byte("legacy"), 0644)).To(Succeed())

			Expect(normalizeLegacyEFI(logger, root)).To(Succeed())

			data, err := os.ReadFile(filepath.Join(efiDir, util.VMStateEFIVarsFile))
			Expect(err).ToNot(HaveOccurred())
			Expect(string(data)).To(Equal("canonical"))
			Expect(pathExists(legacyVars)).To(BeTrue())
		})

		It("should be a no-op when there is no legacy VARS file", func() {
			Expect(normalizeLegacyEFI(logger, root)).To(Succeed())
			Expect(pathExists(filepath.Join(root, util.VMStateDirEFI, util.VMStateEFIVarsFile))).To(BeFalse())
		})
	})

	Context("normalizeLegacyVMStateLayoutAt", func() {
		var logger *log.FilteredLogger

		BeforeEach(func() {
			logger = log.Log
		})

		It("should migrate legacy TPM and EFI state and stamp the layout version", func() {
			legacyTPM := filepath.Join(root, util.VMStateDirSwtpmLegacy, legacyUUID)
			Expect(os.MkdirAll(legacyTPM, 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(legacyTPM, "marker"), []byte("tpmstate"), 0644)).To(Succeed())
			nvramDir := filepath.Join(root, util.VMStateDirNVRAMLegacy)
			Expect(os.MkdirAll(nvramDir, 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(nvramDir, "myvm_VARS.fd"), []byte("efistate"), 0644)).To(Succeed())

			Expect((&LibvirtDomainManager{}).normalizeLegacyVMStateLayoutAt(logger, root)).To(Succeed())

			tpmMarker, err := os.ReadFile(filepath.Join(root, util.VMStateDirTPM, "marker"))
			Expect(err).ToNot(HaveOccurred())
			Expect(string(tpmMarker)).To(Equal("tpmstate"))
			efiVars, err := os.ReadFile(filepath.Join(root, util.VMStateDirEFI, util.VMStateEFIVarsFile))
			Expect(err).ToNot(HaveOccurred())
			Expect(string(efiVars)).To(Equal("efistate"))

			version, err := readVMStateLayoutVersion(root)
			Expect(err).ToNot(HaveOccurred())
			Expect(version).To(Equal(util.VMStateLayoutVersion))
		})

		It("should skip normalization when the PVC is already at the current version", func() {
			Expect(writeVMStateLayoutVersion(root, util.VMStateLayoutVersion)).To(Succeed())
			legacyTPM := filepath.Join(root, util.VMStateDirSwtpmLegacy, legacyUUID)
			Expect(os.MkdirAll(legacyTPM, 0755)).To(Succeed())

			Expect((&LibvirtDomainManager{}).normalizeLegacyVMStateLayoutAt(logger, root)).To(Succeed())

			// Legacy state is left in place because normalization was skipped.
			Expect(pathExists(filepath.Join(root, util.VMStateDirTPM))).To(BeFalse())
			Expect(pathExists(legacyTPM)).To(BeTrue())
		})
	})

	Context("vmStateOwnerUID", func() {
		It("prefers the controller owner's UID over the VMI's own", func() {
			vmi := &v1.VirtualMachineInstance{}
			vmi.UID = "vmi-uid"
			vmi.OwnerReferences = []metav1.OwnerReference{{
				Controller: virtpointer.P(true),
				UID:        "vm-uid",
				Name:       "vm",
				Kind:       "VirtualMachine",
			}}
			Expect(vmStateOwnerUID(vmi)).To(Equal("vm-uid"))
		})

		It("falls back to the VMI's own UID without a controller owner", func() {
			vmi := &v1.VirtualMachineInstance{}
			vmi.UID = "vmi-uid"
			Expect(vmStateOwnerUID(vmi)).To(Equal("vmi-uid"))
		})
	})

	Context("ensureCBTOwnership", func() {
		const (
			ownerUID      = "vm-uid"
			otherOwnerUID = "other-vm-uid"
		)

		newVMI := func(uid string) *v1.VirtualMachineInstance {
			vmi := &v1.VirtualMachineInstance{}
			vmi.UID = types.UID(uid)
			return vmi
		}

		BeforeEach(func() {
			Expect(os.MkdirAll(filepath.Join(root, util.VMStateDirCBT), 0755)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(root, util.VMStateDirMeta), 0755)).To(Succeed())
		})

		It("writes the owner marker on first use, with nothing in cbt/ to lose", func() {
			Expect(ensureCBTOwnership(root, newVMI(ownerUID))).To(Succeed())

			marker, err := os.ReadFile(filepath.Join(root, util.VMStateDirMeta, util.VMStateFileCBTOwner))
			Expect(err).ToNot(HaveOccurred())
			Expect(strings.TrimSpace(string(marker))).To(Equal(ownerUID))
		})

		It("clears cbt/ when no marker is on record, even for data left by the current VM's own prior run", func() {
			Expect(os.WriteFile(filepath.Join(root, util.VMStateDirCBT, "overlay.qcow2"), []byte("data"), 0644)).To(Succeed())

			Expect(ensureCBTOwnership(root, newVMI(ownerUID))).To(Succeed())

			entries, err := os.ReadDir(filepath.Join(root, util.VMStateDirCBT))
			Expect(err).ToNot(HaveOccurred())
			Expect(entries).To(BeEmpty())
		})

		It("leaves cbt/ untouched on a restart of the same VM", func() {
			Expect(ensureCBTOwnership(root, newVMI(ownerUID))).To(Succeed())
			Expect(os.WriteFile(filepath.Join(root, util.VMStateDirCBT, "overlay.qcow2"), []byte("data"), 0644)).To(Succeed())

			Expect(ensureCBTOwnership(root, newVMI(ownerUID))).To(Succeed())

			Expect(pathExists(filepath.Join(root, util.VMStateDirCBT, "overlay.qcow2"))).To(BeTrue())
		})

		It("clears cbt/ when a different VM adopts the PVC", func() {
			Expect(ensureCBTOwnership(root, newVMI(ownerUID))).To(Succeed())
			Expect(os.WriteFile(filepath.Join(root, util.VMStateDirCBT, "overlay.qcow2"), []byte("data"), 0644)).To(Succeed())

			Expect(ensureCBTOwnership(root, newVMI(otherOwnerUID))).To(Succeed())

			entries, err := os.ReadDir(filepath.Join(root, util.VMStateDirCBT))
			Expect(err).ToNot(HaveOccurred())
			Expect(entries).To(BeEmpty())
			marker, err := os.ReadFile(filepath.Join(root, util.VMStateDirMeta, util.VMStateFileCBTOwner))
			Expect(err).ToNot(HaveOccurred())
			Expect(strings.TrimSpace(string(marker))).To(Equal(otherOwnerUID))
		})
	})

	Context("prepareVMStateLayoutAt", func() {
		const firmwareUUID = "abcd1234-0000-0000-0000-abcdef012345"

		var (
			logger     *log.FilteredLogger
			swtpmRoot  string
			localcaDir string
			localca    string
		)

		BeforeEach(func() {
			logger = log.Log
			swtpmRoot = filepath.Join(GinkgoT().TempDir(), "swtpm")
			localcaDir = GinkgoT().TempDir()
			localca = filepath.Join(localcaDir, "swtpm-localca")
		})

		newVMI := func(persistentTPM bool) *v1.VirtualMachineInstance {
			vmi := &v1.VirtualMachineInstance{}
			vmi.Spec.VirtualMachineState = &v1.VirtualMachineStateSpec{Source: &v1.VirtualMachineStateSource{Name: "vmstate-pvc"}}
			vmi.Spec.Domain.Firmware = &v1.Firmware{UUID: types.UID(firmwareUUID)}
			if persistentTPM {
				vmi.Spec.Domain.Devices.TPM = &v1.TPMDevice{}
			}
			return vmi
		}

		It("should pin the domain UUID and symlink swtpm state and local-CA into the mount for a persistent TPM", func() {
			vmi := newVMI(true)
			domain := &api.Domain{}

			Expect((&LibvirtDomainManager{}).prepareVMStateLayoutAt(logger, vmi, domain, root, swtpmRoot, localca)).To(Succeed())

			Expect(domain.Spec.UUID).To(Equal(firmwareUUID))

			for _, dir := range []string{util.VMStateDirTPM, util.VMStateDirSwtpmLocalca, util.VMStateDirEFI, util.VMStateDirCBT, util.VMStateDirMeta} {
				Expect(pathExists(filepath.Join(root, dir))).To(BeTrue(), "expected canonical dir %q", dir)
			}

			tpmLink, err := os.Readlink(filepath.Join(swtpmRoot, firmwareUUID))
			Expect(err).ToNot(HaveOccurred())
			Expect(tpmLink).To(Equal(filepath.Join(root, util.VMStateDirTPM)))

			localcaLink, err := os.Readlink(localca)
			Expect(err).ToNot(HaveOccurred())
			Expect(localcaLink).To(Equal(filepath.Join(root, util.VMStateDirSwtpmLocalca)))
		})

		It("should be idempotent when the symlinks already point at the canonical paths", func() {
			vmi := newVMI(true)

			Expect((&LibvirtDomainManager{}).prepareVMStateLayoutAt(logger, vmi, &api.Domain{}, root, swtpmRoot, localca)).To(Succeed())
			Expect((&LibvirtDomainManager{}).prepareVMStateLayoutAt(logger, vmi, &api.Domain{}, root, swtpmRoot, localca)).To(Succeed())

			tpmLink, err := os.Readlink(filepath.Join(swtpmRoot, firmwareUUID))
			Expect(err).ToNot(HaveOccurred())
			Expect(tpmLink).To(Equal(filepath.Join(root, util.VMStateDirTPM)))
		})

		It("should create the canonical dirs without any symlink when there is no persistent TPM", func() {
			vmi := newVMI(false)
			domain := &api.Domain{}

			Expect((&LibvirtDomainManager{}).prepareVMStateLayoutAt(logger, vmi, domain, root, swtpmRoot, localca)).To(Succeed())

			Expect(pathExists(filepath.Join(root, util.VMStateDirTPM))).To(BeTrue())
			Expect(pathExists(swtpmRoot)).To(BeFalse())
			Expect(pathExists(localca)).To(BeFalse())
		})

		It("should error when a persistent TPM has no resolvable domain UUID", func() {
			vmi := newVMI(true)
			vmi.Spec.Domain.Firmware = nil

			err := (&LibvirtDomainManager{}).prepareVMStateLayoutAt(logger, vmi, &api.Domain{}, root, swtpmRoot, localca)
			Expect(err).To(HaveOccurred())
		})
	})
})
