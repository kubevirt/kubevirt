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

package device_manager

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/tools/cache"

	kubev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/testutils"
)

// mdevOwnershipLabel marks the specs covering which mdevs virt-handler is
// allowed to destroy. Run them on their own with:
//
//	go test -count=1 -v ./pkg/virt-handler/device-manager/ \
//	    -ginkgo.label-filter=mdev-ownership -ginkgo.fail-on-empty
const mdevOwnershipLabel = "mdev-ownership"

var _ = Describe("Mediated Devices Types configuration", func() {

	type mdevTypesDetails struct {
		name               string
		availableInstances int
	}
	var fakeMdevBasePath string
	var fakeMdevDevicesPath string
	var configuredMdevTypesOnCards map[string]map[string]struct{}
	var fakeNodeInformer cache.SharedIndexInformer
	var fakeNodeStore cache.Store
	var mdevTypesDetailsMap = map[string]mdevTypesDetails{
		"nvidia-222": {
			name:               "GRID T4-1B",
			availableInstances: 16,
		},
		"nvidia-223": {
			name:               "GRID T4-2B",
			availableInstances: 8,
		},
		"nvidia-224": {
			name:               "GRID T4-2B4",
			availableInstances: 8,
		},
		"nvidia-228": {
			name:               "GRID T4-8A",
			availableInstances: 2,
		},
		"nvidia-229": {
			name:               "GRID T4-16A",
			availableInstances: 1,
		},
		"i915-GVTg_V5_1": {
			availableInstances: 1,
		},
		"i915-GVTg_V5_2": {
			availableInstances: 1,
		},
		"i915-GVTg_V5_4": {
			availableInstances: 1,
		},
		"i915-GVTg_V5_8": {
			availableInstances: 2,
		},
	}

	createTempMDEVSysfsStructure := func(pciMdevTypesMap map[string][]string) {
		// create an alternative mdev_supported_types dir instead of /sys/bus/mdev/devices/
		var err error
		fakeMdevDevicesPath, err = os.MkdirTemp("/tmp", "mdev")
		Expect(err).ToNot(HaveOccurred())
		mdevBasePath = fakeMdevDevicesPath
		// create an alternative mdev_supported_types dir instead of /sys/class/mdev_bus/[pciAddress]/
		fakeMdevBasePath, err = os.MkdirTemp("/tmp", "mdev_bus")
		Expect(err).ToNot(HaveOccurred())
		mdevClassBusPath = fakeMdevBasePath
		for pciAddr, mdevTypesForPciDevices := range pciMdevTypesMap {
			for _, mdevType := range mdevTypesForPciDevices {
				// create a fake path to mdev type for each card
				fakeNvidiaTypePath := filepath.Join(fakeMdevBasePath, pciAddr, "mdev_supported_types", mdevType)
				err = os.MkdirAll(fakeNvidiaTypePath, 0700)
				Expect(err).ToNot(HaveOccurred())

				// create a create file in the nvidia type directory
				_, err := os.Create(filepath.Join(fakeNvidiaTypePath, "create"))
				Expect(err).ToNot(HaveOccurred())

				if mdevNameContent := mdevTypesDetailsMap[mdevType].name; mdevNameContent != "" {
					// create a name file in the nvidia type directory
					mdevName, err := os.Create(filepath.Join(fakeNvidiaTypePath, "name"))
					Expect(err).ToNot(HaveOccurred())
					mdevNameWriter := bufio.NewWriter(mdevName)
					_, err = mdevNameWriter.WriteString(mdevNameContent + "\n")
					Expect(err).ToNot(HaveOccurred())
					mdevNameWriter.Flush()
				}

				// create available_instances
				// create a name file in the nvidia type directory
				mdevInstances, err := os.Create(filepath.Join(fakeNvidiaTypePath, "available_instances"))
				Expect(err).ToNot(HaveOccurred())
				mdevNameWriter := bufio.NewWriter(mdevInstances)
				mdevInstancesNum := mdevTypesDetailsMap[mdevType].availableInstances
				_, err = mdevNameWriter.WriteString(strconv.Itoa(mdevInstancesNum) + "\n")
				Expect(err).ToNot(HaveOccurred())
				mdevNameWriter.Flush()

			}
		}
	}

	// linkConfiguredMdev mirrors /sys/bus/mdev/devices/<uuid>, which is a symlink
	// to <parentID>/<uuid>. getAlreadyConfiguredMdevParents reads that parent.
	linkConfiguredMdev := func(mdevType, parentID string) {
		mdevUUID := string(uuid.NewUUID())
		targetDir := filepath.Join(fakeMdevBasePath, ".devices", parentID, mdevUUID)
		Expect(os.MkdirAll(targetDir, 0700)).To(Succeed())
		mdevTypeDirPath := filepath.Join(fakeMdevBasePath, parentID, "mdev_supported_types", mdevType)
		Expect(os.Symlink(mdevTypeDirPath, filepath.Join(targetDir, "mdev_type"))).To(Succeed())
		Expect(os.Symlink(targetDir, filepath.Join(fakeMdevDevicesPath, mdevUUID))).To(Succeed())
	}

	countCreatedMdevs := func(mdevType string) int {
		i := 0
		files, err := os.ReadDir(fakeMdevDevicesPath)
		Expect(err).ToNot(HaveOccurred())
		for _, file := range files {
			devicePath := filepath.Join(fakeMdevDevicesPath, file.Name())
			info, err := os.Stat(devicePath)
			if err != nil || !info.IsDir() {
				continue
			}
			linkTypePath, err := os.Readlink(filepath.Join(devicePath, "mdev_type"))
			Expect(err).ToNot(HaveOccurred())
			if filepath.Base(linkTypePath) == mdevType {
				i++
			}
		}
		return i
	}

	BeforeEach(func() {
		By("mocking MDEV functions to simulate an mdev creation and removal")
		fakeNodeInformer, _ = testutils.NewFakeInformerFor(&kubev1.Node{})
		fakeNodeStore = fakeNodeInformer.GetStore()
		mockMDEV := NewMockDeviceHandler(gomock.NewController(GinkgoT()))

		oldHandler := handler
		handler = mockMDEV
		origStateFile := managedMdevTypesStateFile
		origMdevBasePath := mdevBasePath
		origMdevClassBusPath := mdevClassBusPath
		managedMdevTypesStateFile = filepath.Join(GinkgoT().TempDir(), "managed-mdev-types")
		DeferCleanup(func() {
			handler = oldHandler
			managedMdevTypesStateFile = origStateFile
			mdevBasePath = origMdevBasePath
			mdevClassBusPath = origMdevClassBusPath
		})
		configuredMdevTypesOnCards = make(map[string]map[string]struct{})

		mockMDEV.EXPECT().CreateMDEVType(gomock.Any(), gomock.Any()).DoAndReturn(func(mdevType string, parentID string) error {
			linkConfiguredMdev(mdevType, parentID)
			parentsMap := configuredMdevTypesOnCards[mdevType]
			if parentsMap == nil {
				parentsMap = make(map[string]struct{})
			}
			parentsMap[parentID] = struct{}{}
			configuredMdevTypesOnCards[mdevType] = parentsMap
			return nil
		}).AnyTimes()

		mockMDEV.EXPECT().ReadMDEVAvailableInstances(gomock.Any(), gomock.Any()).DoAndReturn(func(mdevType string, parentID string) (int, error) {
			return mdevTypesDetailsMap[mdevType].availableInstances, nil
		}).AnyTimes()

		mockMDEV.EXPECT().RemoveMDEVType(gomock.Any()).DoAndReturn(func(mdevUUID string) error {
			// The entry is a symlink. Remove it without following into the target.
			err := os.Remove(filepath.Join(fakeMdevDevicesPath, mdevUUID))
			Expect(err).ToNot(HaveOccurred())
			return nil
		}).AnyTimes()

	})
	AfterEach(func() {
		os.RemoveAll(fakeMdevBasePath)
	})

	type scenarioValues struct {
		pciMDEVDevicesMap       map[string][]string
		desiredDevicesList      []string
		expectedConfiguredTypes []string
		nodeLabels              map[string]string
	}

	spreadTypesAccossIdenticalCard := func() *scenarioValues {
		mdevTypesForIdenticalPciDevices := []string{"nvidia-222", "nvidia-223", "nvidia-224", "nvidia-228", "nvidia-229"}
		pciMDEVDevicesMap := map[string][]string{
			"0000:65:00.0": mdevTypesForIdenticalPciDevices,
			"0000:66:00.0": mdevTypesForIdenticalPciDevices,
			"0000:67:00.0": mdevTypesForIdenticalPciDevices,
			"0000:00:02.0": {"i915-GVTg_V5_1", "i915-GVTg_V5_2", "i915-GVTg_V5_4", "i915-GVTg_V5_8"},
		}
		return &scenarioValues{
			pciMDEVDevicesMap:       pciMDEVDevicesMap,
			desiredDevicesList:      []string{"nvidia-223", "nvidia-224", "nvidia-229", "i915-GVTg_V5_4"},
			expectedConfiguredTypes: []string{"nvidia-223", "nvidia-224", "nvidia-229", "i915-GVTg_V5_4"},
		}
	}
	oneTypeManyCards := func() *scenarioValues {
		mdevTypesForIdenticalPciDevices := []string{"nvidia-222", "nvidia-223", "nvidia-224", "nvidia-228", "nvidia-229"}
		pciMDEVDevicesMap := map[string][]string{
			"0000:65:00.0": mdevTypesForIdenticalPciDevices,
			"0000:66:00.0": mdevTypesForIdenticalPciDevices,
			"0000:67:00.0": mdevTypesForIdenticalPciDevices,
		}
		return &scenarioValues{
			pciMDEVDevicesMap:       pciMDEVDevicesMap,
			desiredDevicesList:      []string{"nvidia-223"},
			expectedConfiguredTypes: []string{"nvidia-223"},
		}
	}
	multipleTypeOneCards := func() *scenarioValues {
		mdevTypesForIdenticalPciDevices := []string{"nvidia-222", "nvidia-223", "nvidia-224", "nvidia-228", "nvidia-229"}
		pciMDEVDevicesMap := map[string][]string{
			"0000:65:00.0": mdevTypesForIdenticalPciDevices,
		}
		return &scenarioValues{
			pciMDEVDevicesMap:       pciMDEVDevicesMap,
			desiredDevicesList:      []string{"nvidia-222", "nvidia-223", "nvidia-224", "nvidia-228", "nvidia-229"},
			expectedConfiguredTypes: []string{"ANY"},
		}
	}
	noCardsSupportTypes := func() *scenarioValues {
		mdevTypesForIdenticalPciDevices := []string{"nvidia-222", "nvidia-223", "nvidia-224", "nvidia-228", "nvidia-229"}
		pciMDEVDevicesMap := map[string][]string{
			"0000:65:00.0": mdevTypesForIdenticalPciDevices,
			"0000:66:00.0": mdevTypesForIdenticalPciDevices,
			"0000:67:00.0": mdevTypesForIdenticalPciDevices,
		}
		return &scenarioValues{
			pciMDEVDevicesMap:       pciMDEVDevicesMap,
			desiredDevicesList:      []string{"i915-GVTg_V5_1", "i915-GVTg_V5_2", "i915-GVTg_V5_4", "i915-GVTg_V5_8"},
			expectedConfiguredTypes: []string{},
		}
	}
	defaultTypesNotNodeSpecific := func() *scenarioValues {
		mdevTypesForIdenticalPciDevices := []string{"nvidia-222", "nvidia-223", "nvidia-224", "nvidia-228", "nvidia-229"}
		pciMDEVDevicesMap := map[string][]string{
			"0000:65:00.0": mdevTypesForIdenticalPciDevices,
			"0000:66:00.0": mdevTypesForIdenticalPciDevices,
			"0000:00:02.0": {"i915-GVTg_V5_1", "i915-GVTg_V5_2", "i915-GVTg_V5_4", "i915-GVTg_V5_8"},
		}
		return &scenarioValues{
			pciMDEVDevicesMap:       pciMDEVDevicesMap,
			desiredDevicesList:      []string{"nvidia-222", "nvidia-228", "i915-GVTg_V5_4"},
			expectedConfiguredTypes: []string{"nvidia-222", "nvidia-228", "i915-GVTg_V5_4"},
		}
	}
	matchAllNodeLabels := func() *scenarioValues {
		mdevTypesForIdenticalPciDevices := []string{"nvidia-222", "nvidia-223", "nvidia-224", "nvidia-228", "nvidia-229"}
		pciMDEVDevicesMap := map[string][]string{
			"0000:65:00.0": mdevTypesForIdenticalPciDevices,
		}
		return &scenarioValues{
			pciMDEVDevicesMap:       pciMDEVDevicesMap,
			desiredDevicesList:      []string{"nvidia-224"},
			expectedConfiguredTypes: []string{"nvidia-224"},
			nodeLabels:              map[string]string{"testLabel3": "true", "testLabel4": "true"},
		}
	}
	matchSingleNodeLabel := func() *scenarioValues {
		mdevTypesForIdenticalPciDevices := []string{"nvidia-222", "nvidia-223", "nvidia-224", "nvidia-228", "nvidia-229"}
		pciMDEVDevicesMap := map[string][]string{
			"0000:65:00.0": mdevTypesForIdenticalPciDevices,
		}
		return &scenarioValues{
			pciMDEVDevicesMap:       pciMDEVDevicesMap,
			desiredDevicesList:      []string{"nvidia-223"},
			expectedConfiguredTypes: []string{"nvidia-223"},
			nodeLabels:              map[string]string{"testLabel1": "true"},
		}
	}
	mergeAllTypesMatchedByNodeLabels := func() *scenarioValues {
		mdevTypesForIdenticalPciDevices := []string{"nvidia-222", "nvidia-223", "nvidia-224", "nvidia-228", "nvidia-229"}
		pciMDEVDevicesMap := map[string][]string{
			"0000:65:00.0": mdevTypesForIdenticalPciDevices,
			"0000:66:00.0": mdevTypesForIdenticalPciDevices,
		}
		return &scenarioValues{
			pciMDEVDevicesMap:       pciMDEVDevicesMap,
			desiredDevicesList:      []string{"nvidia-223", "nvidia-229"},
			expectedConfiguredTypes: []string{"nvidia-223", "nvidia-229"},
			nodeLabels:              map[string]string{"testLabel1": "true", "testLabel2": "true"},
		}
	}

	Context("Handle mediated devices", func() {
		AfterEach(func() {
			os.RemoveAll(fakeMdevBasePath)
		})
		DescribeTable("should create and remove relevant mdev types", func(scenario func() *scenarioValues) {
			noExternallyConfiguredMdevs := make(map[string]struct{})
			sc := scenario()
			createTempMDEVSysfsStructure(sc.pciMDEVDevicesMap)
			mdevManager := NewMDEVTypesManager()
			_, err := mdevManager.updateMDEVTypesConfiguration(sc.desiredDevicesList, noExternallyConfiguredMdevs)
			Expect(err).ToNot(HaveOccurred())

			By("creating the desired mdev types")
			desiredDevicesToConfigure := make(map[string]struct{})
			for _, dev := range sc.expectedConfiguredTypes {
				desiredDevicesToConfigure[dev] = struct{}{}
			}
			By("making sure that a correct amount of mdevs is created for each type")
			// in cases where multiple mdev types are required to be configured but the amount of cards is significantly lower
			// it will be hard to estimate which of the requested types will be created. Simply check that amount of created types matches the avaiable cards.
			if len(sc.expectedConfiguredTypes) == 1 && sc.expectedConfiguredTypes[0] == "ANY" {
				Expect(configuredMdevTypesOnCards).To(HaveLen(len(sc.pciMDEVDevicesMap)))
			} else {
				for mdevType := range mdevTypesDetailsMap {
					numberOfCreatedMDEVs := countCreatedMdevs(mdevType)
					if _, exist := desiredDevicesToConfigure[mdevType]; exist {
						numberOfCardsConfiguredWithMdevType := len(configuredMdevTypesOnCards[mdevType])
						mdevInstancesNum := mdevTypesDetailsMap[mdevType].availableInstances * numberOfCardsConfiguredWithMdevType
						msg := fmt.Sprintf("created amount of mdevs for type %s doesn't match the expected", mdevType)
						Expect(numberOfCreatedMDEVs).To(Equal(mdevInstancesNum), msg)
						delete(desiredDevicesToConfigure, mdevType)
					} else {
						msg := fmt.Sprintf("there should not be any mdevs created for type %s", mdevType)
						Expect(numberOfCreatedMDEVs).To(BeZero(), msg)
					}
				}
				Expect(desiredDevicesToConfigure).To(BeEmpty(), "add types should be created")
			}

			By("removing all created mdevs")
			_, err = mdevManager.updateMDEVTypesConfiguration([]string{}, noExternallyConfiguredMdevs)
			Expect(err).ToNot(HaveOccurred())
			files, err := os.ReadDir(fakeMdevDevicesPath)
			Expect(err).ToNot(HaveOccurred())
			Expect(files).To(BeEmpty())
		},
			Entry("spread types accoss identical cards", spreadTypesAccossIdenticalCard),
			Entry("one yype many cards", oneTypeManyCards),
			Entry("many types many cards", multipleTypeOneCards),
			Entry("no cards support requeted types", noCardsSupportTypes),
		)
		DescribeTable("should create and remove relevant mdev types matching a specific node", func(scenario func() *scenarioValues, late bool) {
			sc := scenario()
			if !late {
				By("creating the sysfs structure")
				createTempMDEVSysfsStructure(sc.pciMDEVDevicesMap)
			}

			By("creating a cluster config")
			kv := &v1.KubeVirt{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubevirt",
					Namespace: "kubevirt",
				},
				Spec: v1.KubeVirtSpec{
					Configuration: v1.KubeVirtConfiguration{},
				},
				Status: v1.KubeVirtStatus{
					Phase: v1.KubeVirtPhaseDeploying,
				},
			}
			fakeClusterConfig, _, kvStore := testutils.NewFakeClusterConfigUsingKV(kv)

			kvConfig := kv.DeepCopy()
			kvConfig.Spec.Configuration.MediatedDevicesConfiguration = &v1.MediatedDevicesConfiguration{
				MediatedDeviceTypes: []string{

					"nvidia-222",
					"nvidia-228",
					"i915-GVTg_V5_4",
				},
				NodeMediatedDeviceTypes: []v1.NodeMediatedDeviceTypesConfig{
					{
						NodeSelector: map[string]string{
							"testLabel1": "true",
						},
						MediatedDeviceTypes: []string{
							"nvidia-223",
						},
					},
					{
						NodeSelector: map[string]string{
							"testLabel2": "true",
						},
						MediatedDeviceTypes: []string{
							"nvidia-229",
						},
					},
					{
						NodeSelector: map[string]string{
							"testLabel3": "true",
							"testLabel4": "true",
						},
						MediatedDeviceTypes: []string{
							"nvidia-224",
						},
					},
				},
			}
			testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvConfig)
			node := &kubev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "master",
				},
				TypeMeta: metav1.TypeMeta{
					Kind:       "Node",
					APIVersion: v1.GroupVersion.String(),
				},
			}
			node.Status.Phase = kubev1.NodeRunning
			node.ObjectMeta.Labels = sc.nodeLabels
			fakeNodeStore.Add(node)

			By("creating an empty device controller")
			var noDevices []Device
			deviceController := NewDeviceController("master", 100, "rw", noDevices, fakeClusterConfig, fakeNodeInformer)

			if late {
				By("refreshing the mediated devices types with no sysfs structure")
				deviceController.refreshMediatedDeviceTypes()

				By("creating the sysfs structure late")
				createTempMDEVSysfsStructure(sc.pciMDEVDevicesMap)
			}

			By("refreshing the mediated devices types")
			shouldRefresh := deviceController.refreshMediatedDeviceTypes()
			Expect(shouldRefresh).To(BeTrue())
			By("creating the desired mdev types")
			desiredDevicesToConfigure := make(map[string]struct{})
			for _, dev := range sc.desiredDevicesList {
				desiredDevicesToConfigure[dev] = struct{}{}
			}
			By("making sure that a correct amount of mdevs is created for each type")
			// in cases where multiple mdev types are required to be configured but the amount of cards is significantly lower
			// it will be hard to estimate which of the requested types will be created. Simply check that amount of created types matches the avaiable cards.
			if len(sc.expectedConfiguredTypes) == 1 && sc.expectedConfiguredTypes[0] == "ANY" {
				Expect(configuredMdevTypesOnCards).To(HaveLen(len(sc.pciMDEVDevicesMap)))
			} else {
				for mdevType := range mdevTypesDetailsMap {
					numberOfCreatedMDEVs := countCreatedMdevs(mdevType)
					if _, exist := desiredDevicesToConfigure[mdevType]; exist {
						numberOfCardsConfiguredWithMdevType := len(configuredMdevTypesOnCards[mdevType])
						mdevInstancesNum := mdevTypesDetailsMap[mdevType].availableInstances * numberOfCardsConfiguredWithMdevType
						msg := fmt.Sprintf("created amount of mdevs for type %s doesn't match the expected", mdevType)
						Expect(numberOfCreatedMDEVs).To(Equal(mdevInstancesNum), msg)
						delete(desiredDevicesToConfigure, mdevType)
					} else {
						msg := fmt.Sprintf("there should not be any mdevs created for type %s", mdevType)
						Expect(numberOfCreatedMDEVs).To(BeZero(), msg)
					}
				}
				Expect(desiredDevicesToConfigure).To(BeEmpty(), "add types should be created")
			}

			By("removing all created mdevs")
			kvConfig.Spec.Configuration.MediatedDevicesConfiguration = &v1.MediatedDevicesConfiguration{}
			testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvConfig)
			deviceController.refreshMediatedDeviceTypes()
			files, err := os.ReadDir(fakeMdevDevicesPath)
			Expect(err).ToNot(HaveOccurred())
			Expect(files).To(BeEmpty())
		},
			Entry("configure default mdev types", defaultTypesNotNodeSpecific, false),
			Entry("configure default mdev types even if the hardware appears later", defaultTypesNotNodeSpecific, true),
			Entry("configure mdev types that match all node selectors", matchAllNodeLabels, false),
			Entry("configure mdev types that match a node selector", matchSingleNodeLabel, false),
			Entry("configure a merged list of mdev types when multiple selectors match node", mergeAllTypesMatchedByNodeLabels, false),
		)

		createPreexistingMdev := func(mdevType, typeName, parentID string) {
			typeDir := filepath.Join(fakeMdevBasePath, parentID, "mdev_supported_types", mdevType)
			Expect(os.MkdirAll(typeDir, 0700)).To(Succeed())
			if typeName != "" {
				Expect(os.WriteFile(filepath.Join(typeDir, "name"), []byte(typeName+"\n"), 0600)).To(Succeed())
			}
			linkConfiguredMdev(mdevType, parentID)
		}

		It("should not remove mdevs created by an external provider", Label(mdevOwnershipLabel), func() {
			noExternallyConfiguredMdevs := make(map[string]struct{})
			createTempMDEVSysfsStructure(map[string][]string{
				"0000:65:00.0": {"nvidia-223"},
			})
			createPreexistingMdev("vfio_ap-passthrough", "VFIO AP Passthrough Device", "matrix")

			mdevManager := NewMDEVTypesManager()
			_, err := mdevManager.updateMDEVTypesConfiguration([]string{}, noExternallyConfiguredMdevs)
			Expect(err).ToNot(HaveOccurred())
			Expect(countCreatedMdevs("vfio_ap-passthrough")).To(Equal(1))

			By("configuring an unrelated KubeVirt-managed type")
			_, err = mdevManager.updateMDEVTypesConfiguration([]string{"nvidia-223"}, noExternallyConfiguredMdevs)
			Expect(err).ToNot(HaveOccurred())
			Expect(countCreatedMdevs("vfio_ap-passthrough")).To(Equal(1))
			Expect(countCreatedMdevs("nvidia-223")).To(BeNumerically(">", 0))

			By("clearing KubeVirt-managed types")
			_, err = mdevManager.updateMDEVTypesConfiguration([]string{}, noExternallyConfiguredMdevs)
			Expect(err).ToNot(HaveOccurred())
			Expect(countCreatedMdevs("nvidia-223")).To(BeZero())
			Expect(countCreatedMdevs("vfio_ap-passthrough")).To(Equal(1))
		})

		It("should not remove previously existing mdevs of a type kubevirt has never configured", Label(mdevOwnershipLabel), func() {
			noExternallyConfiguredMdevs := make(map[string]struct{})
			createTempMDEVSysfsStructure(map[string][]string{
				"0000:65:00.0": {"nvidia-222", "nvidia-223"},
			})
			createPreexistingMdev("nvidia-222", "GRID T4-1B", "0000:66:00.0")

			mdevManager := NewMDEVTypesManager()
			_, err := mdevManager.updateMDEVTypesConfiguration([]string{"nvidia-223"}, noExternallyConfiguredMdevs)
			Expect(err).ToNot(HaveOccurred())
			Expect(countCreatedMdevs("nvidia-222")).To(Equal(1))
			Expect(countCreatedMdevs("nvidia-223")).To(BeNumerically(">", 0))
		})

		It("should still remove previously managed types after a manager restart", Label(mdevOwnershipLabel), func() {
			noExternallyConfiguredMdevs := make(map[string]struct{})
			createTempMDEVSysfsStructure(map[string][]string{
				"0000:65:00.0": {"nvidia-223"},
			})
			createPreexistingMdev("vfio_ap-passthrough", "VFIO AP Passthrough Device", "matrix")

			mdevManager := NewMDEVTypesManager()
			_, err := mdevManager.updateMDEVTypesConfiguration([]string{"nvidia-223"}, noExternallyConfiguredMdevs)
			Expect(err).ToNot(HaveOccurred())
			Expect(countCreatedMdevs("nvidia-223")).To(BeNumerically(">", 0))

			By("simulating a virt-handler restart")
			restartedManager := NewMDEVTypesManager()
			_, err = restartedManager.updateMDEVTypesConfiguration([]string{}, noExternallyConfiguredMdevs)
			Expect(err).ToNot(HaveOccurred())
			Expect(countCreatedMdevs("nvidia-223")).To(BeZero())
			Expect(countCreatedMdevs("vfio_ap-passthrough")).To(Equal(1))
		})

		It("should not remove previously managed types listed as externally provided", Label(mdevOwnershipLabel), func() {
			createTempMDEVSysfsStructure(map[string][]string{
				"0000:65:00.0": {"nvidia-223"},
			})
			mdevManager := NewMDEVTypesManager()
			_, err := mdevManager.updateMDEVTypesConfiguration([]string{"nvidia-223"}, map[string]struct{}{})
			Expect(err).ToNot(HaveOccurred())
			Expect(countCreatedMdevs("nvidia-223")).To(BeNumerically(">", 0))

			externallyProvided := map[string]struct{}{
				"GRID_T4-2B": {},
			}
			_, err = mdevManager.updateMDEVTypesConfiguration([]string{}, externallyProvided)
			Expect(err).ToNot(HaveOccurred())
			Expect(countCreatedMdevs("nvidia-223")).To(BeNumerically(">", 0))
		})

		It("returns false when a scan creates or removes nothing", func() {
			noExternal := map[string]struct{}{}
			createTempMDEVSysfsStructure(map[string][]string{
				"0000:65:00.0": {"nvidia-223"},
			})
			mdevManager := NewMDEVTypesManager()

			changed, err := mdevManager.updateMDEVTypesConfiguration(nil, noExternal)
			Expect(err).ToNot(HaveOccurred())
			Expect(changed).To(BeFalse())

			changed, err = mdevManager.updateMDEVTypesConfiguration([]string{"nvidia-223"}, noExternal)
			Expect(err).ToNot(HaveOccurred())
			Expect(changed).To(BeTrue())

			changed, err = mdevManager.updateMDEVTypesConfiguration([]string{"nvidia-223"}, noExternal)
			Expect(err).ToNot(HaveOccurred())
			Expect(changed).To(BeFalse())
		})
	})
})
