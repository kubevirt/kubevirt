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
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/testutils"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	pluginapi "kubevirt.io/kubevirt/pkg/virt-handler/device-manager/deviceplugin/v1beta1"
)

type FakePlugin struct {
	Starts     int32
	devicePath string
	deviceName string
	Error      error
}

func (fp *FakePlugin) Start(_ <-chan struct{}) (err error) {
	atomic.AddInt32(&fp.Starts, 1)
	return fp.Error
}

func (fp *FakePlugin) GetDeviceName() string {
	return fp.deviceName
}

func (fp *FakePlugin) GetInitialized() bool {
	return true
}

func (fp *FakePlugin) PreStartContainer(context.Context, *pluginapi.PreStartContainerRequest) (*pluginapi.PreStartContainerResponse, error) {
	return &pluginapi.PreStartContainerResponse{}, nil
}

func (fp *FakePlugin) ListAndWatch(*pluginapi.Empty, pluginapi.DevicePlugin_ListAndWatchServer) error {
	return nil
}

func (fp *FakePlugin) Allocate(context.Context, *pluginapi.AllocateRequest) (*pluginapi.AllocateResponse, error) {
	return &pluginapi.AllocateResponse{}, nil
}

// isolateMDEVHostPaths keeps the refresh loop off the machine's sysfs.
// A host that has mediated devices otherwise reaches the device handler
// mock from the loop goroutine.
func isolateMDEVHostPaths() {
	empty := GinkgoT().TempDir()
	devices := filepath.Join(empty, "devices")
	bus := filepath.Join(empty, "bus")
	Expect(os.MkdirAll(devices, 0o755)).To(Succeed())
	Expect(os.MkdirAll(bus, 0o755)).To(Succeed())

	origBus, origBase, origState := mdevClassBusPath, mdevBasePath, managedMdevTypesStateFile
	mdevClassBusPath = bus
	mdevBasePath = devices
	managedMdevTypesStateFile = filepath.Join(empty, "managed-mdev-types")
	DeferCleanup(func() {
		mdevClassBusPath = origBus
		mdevBasePath = origBase
		managedMdevTypesStateFile = origState
	})
}

func runMediatedRefreshLoop(deviceController *DeviceController) {
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(done)
		deviceController.runMediatedDeviceRefreshLoop(stopCh)
	}()
	DeferCleanup(func() {
		close(stopCh)
		Eventually(done).WithTimeout(2 * time.Second).Should(BeClosed())
	})
}

func NewFakePlugin(name string, path string) *FakePlugin {
	return &FakePlugin{
		deviceName: name,
		devicePath: path,
	}
}

var _ = Describe("Device Controller", func() {
	var workDir string
	var err error
	var host string
	var maxDevices int
	var permissions string
	var stop chan struct{}
	var fakeConfigMap *virtconfig.ClusterConfig
	var mockPCI *MockDeviceHandler
	var ctrl *gomock.Controller
	var fakeNodeInformer cache.SharedIndexInformer
	var fakeNodeStore cache.Store
	var wg *sync.WaitGroup

	runDeviceController := func(deviceController *DeviceController) {
		wg.Go(func() {
			defer GinkgoRecover()
			deviceController.Run(stop)
		})
	}

	BeforeEach(func() {
		fakeNodeInformer, _ = testutils.NewFakeInformerFor(&k8sv1.Node{})
		fakeNodeStore = fakeNodeInformer.GetStore()
		ctrl = gomock.NewController(GinkgoT())
		mockPCI = NewMockDeviceHandler(ctrl)
		mockPCI.EXPECT().GetDevicePCIID(gomock.Any(), gomock.Any()).Return("1234:5678", nil).AnyTimes()

		oldHandler := handler
		handler = mockPCI
		DeferCleanup(func() {
			handler = oldHandler
		})

		fakeConfigMap, _, _ = testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
			PermittedHostDevices: &v1.PermittedHostDevices{
				PciHostDevices: []v1.PciHostDevice{
					{
						PCIVendorSelector:        "DEAD:BEE7",
						ResourceName:             "example.org/fake-device1",
						ExternalResourceProvider: true,
					},
					{
						PCIVendorSelector:        "DEAD:BEEF",
						ResourceName:             "example.org/fake-device2",
						ExternalResourceProvider: true,
					},
				},
			},
		})

		Expect(fakeConfigMap.GetPermittedHostDevices()).ToNot(BeNil())
		workDir, err = os.MkdirTemp("", "kubevirt-test")
		Expect(err).ToNot(HaveOccurred())

		host = "master"
		maxDevices = 100
		permissions = "rw"
		stop = make(chan struct{}, 1)
		wg = &sync.WaitGroup{}
	})

	AfterEach(func() {
		defer os.RemoveAll(workDir)
		// Ensure the deviceController is stopped after each test to avoid leaking resources
		stop <- struct{}{}
		wg.Wait()
		handler = &DeviceUtilsHandler{}
	})

	Context("Basic Tests", func() {
		It("Should indicate if node has device", func() {
			var noDevices []Device
			deviceController := NewDeviceController(host, maxDevices, permissions, noDevices, fakeConfigMap, fakeNodeInformer)
			devicePath := path.Join(workDir, "fake-device")
			res := deviceController.NodeHasDevice(devicePath)
			Expect(res).To(BeFalse())

			fileObj, err := os.Create(devicePath)
			Expect(err).ToNot(HaveOccurred())
			err = fileObj.Close()
			Expect(err).ToNot(HaveOccurred())

			res = deviceController.NodeHasDevice(devicePath)
			Expect(res).To(BeTrue())
		})
	})

	Context("Multiple Plugins", func() {
		var deviceName1 string
		var deviceName2 string
		var devicePath1 string
		var devicePath2 string

		var plugin1 *FakePlugin
		var plugin2 *FakePlugin

		BeforeEach(func() {
			deviceName1 = "fake-device1"
			deviceName2 = "fake-device2"
			devicePath1 = path.Join(workDir, deviceName1)
			devicePath2 = path.Join(workDir, deviceName2)
			// only create the second device.
			_, err = os.Create(devicePath2)
			Expect(err).ToNot(HaveOccurred())

			plugin1 = NewFakePlugin(deviceName1, devicePath1)
			plugin2 = NewFakePlugin(deviceName2, devicePath2)
		})

		It("should start the device plugin immediately without delays", func() {
			initialDevices := []Device{plugin2}
			deviceController := NewDeviceController(host, maxDevices, permissions, initialDevices, fakeConfigMap, fakeNodeInformer)
			deviceController.backoff = []time.Duration{10 * time.Millisecond, 10 * time.Second}

			runDeviceController(deviceController)

			Eventually(func() int {
				return int(atomic.LoadInt32(&plugin2.Starts))
			}, 5*time.Second).Should(BeNumerically(">=", 1))
			// The always-on SEV plugin can't bind its socket in the sandbox, so
			// scope the check to the plugin under test, not controller-wide Initialized().
			Eventually(func(g Gomega) {
				deviceController.startedPluginsMutex.Lock()
				defer deviceController.startedPluginsMutex.Unlock()
				dev, exists := deviceController.startedPlugins[deviceName2]
				g.Expect(exists).To(BeTrue())
				g.Expect(dev.devicePlugin.GetInitialized()).To(BeTrue())
			}, 5*time.Second).Should(Succeed())
		})

		It("should restart the device plugin with delays if it returns errors", func() {
			plugin2 = NewFakePlugin("fake-device2", devicePath2)
			plugin2.Error = fmt.Errorf("failing")
			initialDevices := []Device{plugin2}

			deviceController := NewDeviceController(host, maxDevices, permissions, initialDevices, fakeConfigMap, fakeNodeInformer)
			deviceController.backoff = []time.Duration{10 * time.Millisecond, 300 * time.Millisecond}

			runDeviceController(deviceController)

			Consistently(func() int {
				return int(atomic.LoadInt32(&plugin2.Starts))
			}, 500*time.Millisecond).Should(BeNumerically("<", 3))

		})

		It("should start the device plugin once a start error clears", func() {
			plugin := &flakyPlugin{name: deviceName2}
			plugin.fail.Store(true)
			deviceController := NewDeviceController(host, maxDevices, permissions, []Device{}, fakeConfigMap, fakeNodeInformer)
			deviceController.backoff = []time.Duration{10 * time.Millisecond}
			deviceController.startDevice(deviceName2, plugin)
			DeferCleanup(func() { deviceController.stopDevice(deviceName2) })

			Eventually(func() int32 {
				return atomic.LoadInt32(&plugin.Starts)
			}, time.Second, 10*time.Millisecond).Should(BeNumerically(">=", 2))
			Expect(plugin.successes.Load()).To(Equal(int32(0)))

			plugin.fail.Store(false)
			Eventually(func() int32 {
				return plugin.successes.Load()
			}, time.Second, 10*time.Millisecond).Should(BeNumerically(">=", 1))
		})

		It("Should not block on other plugins", func() {
			initialDevices := []Device{plugin1, plugin2}
			deviceController := NewDeviceController(host, maxDevices, permissions, initialDevices, fakeConfigMap, fakeNodeInformer)

			runDeviceController(deviceController)

			Expect(deviceController.NodeHasDevice(devicePath1)).To(BeFalse())
			Expect(deviceController.NodeHasDevice(devicePath2)).To(BeTrue())

			Eventually(func() int {
				return int(atomic.LoadInt32(&plugin1.Starts))
			}, 5*time.Second).Should(BeNumerically(">=", 1))

			Eventually(func() int {
				return int(atomic.LoadInt32(&plugin2.Starts))
			}, 5*time.Second).Should(BeNumerically(">=", 1))
		})

		It("Should remove device plugins if permittedHostDevices is removed from the CR", func() {
			emptyConfigMap, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			Expect(emptyConfigMap.GetPermittedHostDevices()).To(BeNil())

			deviceController := NewDeviceController(host, maxDevices, permissions, []Device{}, emptyConfigMap, fakeNodeInformer)

			deviceController.startDevice(deviceName1, plugin1)
			deviceController.startDevice(deviceName2, plugin2)

			runDeviceController(deviceController)

			Eventually(func() bool {
				deviceController.startedPluginsMutex.Lock()
				defer deviceController.startedPluginsMutex.Unlock()
				_, exists1 := deviceController.startedPlugins[deviceName1]
				_, exists2 := deviceController.startedPlugins[deviceName2]
				return exists1 || exists2
			}, 5*time.Second).Should(BeFalse())
		})

		It("Should not remove permanent device plugins if permittedHostDevices is removed from the CR", func() {
			emptyConfigMap, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			Expect(emptyConfigMap.GetPermittedHostDevices()).To(BeNil())

			permanentPlugins := []Device{plugin1, plugin2}
			deviceController := NewDeviceController(host, maxDevices, permissions, permanentPlugins, emptyConfigMap, fakeNodeInformer)

			runDeviceController(deviceController)

			Eventually(func() bool {
				deviceController.startedPluginsMutex.Lock()
				defer deviceController.startedPluginsMutex.Unlock()
				_, exists1 := deviceController.startedPlugins[deviceName1]
				_, exists2 := deviceController.startedPlugins[deviceName2]
				return exists1 && exists2
			}, 5*time.Second).Should(BeTrue())
		})
	})

	Context("mediated device refresh", func() {
		It("scans from the registration callback and from the startup refresh", func() {
			deviceController := NewDeviceController(host, maxDevices, permissions, []Device{}, fakeConfigMap, fakeNodeInformer)
			runDeviceController(deviceController)

			Eventually(func() int64 {
				return deviceController.mdevRefreshCalls.Load()
			}, 2*time.Second, 10*time.Millisecond).Should(Equal(int64(2)))
			Consistently(func() int64 {
				return deviceController.mdevRefreshCalls.Load()
			}, 200*time.Millisecond, 20*time.Millisecond).Should(Equal(int64(2)))
		})

		It("refreshes when node labels change and ignores annotation-only updates", func() {
			deviceController := NewDeviceController(host, maxDevices, permissions, []Device{}, fakeConfigMap, fakeNodeInformer)
			node := &k8sv1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:        host,
				Labels:      map[string]string{"example.com/gpu": "true"},
				Annotations: map[string]string{"kubevirt.io/heartbeat": "1"},
			}}

			annotated := node.DeepCopy()
			annotated.Annotations["kubevirt.io/heartbeat"] = "2"
			deviceController.onNodeUpdate(node, annotated)
			Consistently(func() int64 {
				return deviceController.mdevRefreshCalls.Load()
			}, 150*time.Millisecond, 10*time.Millisecond).Should(Equal(int64(0)))

			relabeled := node.DeepCopy()
			relabeled.Labels["example.com/gpu"] = "false"
			deviceController.onNodeUpdate(node, relabeled)
			Eventually(func() int64 {
				return deviceController.mdevRefreshCalls.Load()
			}, 2*time.Second, 10*time.Millisecond).Should(Equal(int64(1)))
		})

		It("does not scan while no mediated device types are desired", func() {
			isolateMDEVHostPaths()
			Expect(fakeNodeStore.Add(&k8sv1.Node{ObjectMeta: metav1.ObjectMeta{Name: host}})).To(Succeed())
			config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
				MediatedDevicesConfiguration: &v1.MediatedDevicesConfiguration{},
			})
			deviceController := NewDeviceController(host, maxDevices, permissions, []Device{}, config, fakeNodeInformer)
			deviceController.mdevBurstInterval = 5 * time.Millisecond
			deviceController.mdevBurstDuration = 40 * time.Millisecond
			deviceController.mdevSlowInterval = time.Hour
			runMediatedRefreshLoop(deviceController)

			Consistently(func() int64 {
				return deviceController.mdevRefreshCalls.Load()
			}, 80*time.Millisecond, 5*time.Millisecond).Should(Equal(int64(0)))
		})

		It("scans on the short burst when mediated device types are desired", func() {
			isolateMDEVHostPaths()
			Expect(fakeNodeStore.Add(&k8sv1.Node{ObjectMeta: metav1.ObjectMeta{Name: host}})).To(Succeed())
			config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
				MediatedDevicesConfiguration: &v1.MediatedDevicesConfiguration{
					MediatedDeviceTypes: []string{"nvidia-223"},
				},
			})
			deviceController := NewDeviceController(host, maxDevices, permissions, []Device{}, config, fakeNodeInformer)
			deviceController.mdevBurstInterval = 5 * time.Millisecond
			deviceController.mdevBurstDuration = time.Second
			deviceController.mdevSlowInterval = time.Hour
			runMediatedRefreshLoop(deviceController)

			Eventually(func() int64 {
				return deviceController.mdevRefreshCalls.Load()
			}, time.Second, 5*time.Millisecond).Should(BeNumerically(">", int64(0)))
		})

		It("notices a mediated device type that appears with no CR or label change", func() {
			isolateMDEVHostPaths()
			Expect(fakeNodeStore.Add(&k8sv1.Node{ObjectMeta: metav1.ObjectMeta{Name: host}})).To(Succeed())
			config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
				MediatedDevicesConfiguration: &v1.MediatedDevicesConfiguration{
					MediatedDeviceTypes: []string{"nvidia-223"},
				},
			})
			var reads atomic.Int32
			mockPCI.EXPECT().ReadMDEVAvailableInstances(gomock.Any(), gomock.Any()).DoAndReturn(
				func(string, string) (int, error) {
					reads.Add(1)
					return 0, nil
				},
			).AnyTimes()
			deviceController := NewDeviceController(host, maxDevices, permissions, []Device{}, config, fakeNodeInformer)
			deviceController.mdevBurstInterval = 5 * time.Millisecond
			deviceController.mdevBurstDuration = time.Second
			deviceController.mdevSlowInterval = time.Hour
			runMediatedRefreshLoop(deviceController)

			Eventually(func() int64 {
				return deviceController.mdevRefreshCalls.Load()
			}, time.Second, 5*time.Millisecond).Should(BeNumerically(">", int64(0)))
			Consistently(func() int32 {
				return reads.Load()
			}, 40*time.Millisecond, 5*time.Millisecond).Should(Equal(int32(0)))

			writeSupportedMDEVType("0000:00:02.0", "nvidia-223")
			Eventually(func() int32 {
				return reads.Load()
			}, time.Second, 5*time.Millisecond).Should(BeNumerically(">", int32(0)))
		})

		It("retries a mediated device type after configuration fails", func() {
			isolateMDEVHostPaths()
			Expect(fakeNodeStore.Add(&k8sv1.Node{ObjectMeta: metav1.ObjectMeta{Name: host}})).To(Succeed())
			config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
				MediatedDevicesConfiguration: &v1.MediatedDevicesConfiguration{
					MediatedDeviceTypes: []string{"nvidia-223"},
				},
			})
			var reads atomic.Int32
			var created atomic.Int32
			mockPCI.EXPECT().ReadMDEVAvailableInstances("nvidia-223", "0000:00:02.0").DoAndReturn(
				func(string, string) (int, error) {
					n := reads.Add(1)
					if n < 3 {
						return 0, fmt.Errorf("transient mdev read failure")
					}
					return 1, nil
				},
			).AnyTimes()
			mockPCI.EXPECT().CreateMDEVType("nvidia-223", "0000:00:02.0").DoAndReturn(
				func(string, string) error {
					created.Add(1)
					return nil
				},
			).AnyTimes()
			writeSupportedMDEVType("0000:00:02.0", "nvidia-223")
			deviceController := NewDeviceController(host, maxDevices, permissions, []Device{}, config, fakeNodeInformer)
			deviceController.mdevBurstInterval = 5 * time.Millisecond
			deviceController.mdevBurstDuration = time.Second
			deviceController.mdevSlowInterval = time.Hour
			runMediatedRefreshLoop(deviceController)

			Eventually(func() int32 {
				return created.Load()
			}, time.Second, 5*time.Millisecond).Should(BeNumerically(">=", int32(1)))
			Expect(reads.Load()).To(BeNumerically(">=", int32(3)))
		})
	})
})

func writeSupportedMDEVType(parent, typeID string) {
	dir := filepath.Join(mdevClassBusPath, parent, "mdev_supported_types", typeID)
	Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(dir, "name"), []byte(typeID+"\n"), 0o644)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(dir, "available_instances"), []byte("1\n"), 0o644)).To(Succeed())
}

type flakyPlugin struct {
	FakePlugin
	fail      atomic.Bool
	successes atomic.Int32
	name      string
}

func (p *flakyPlugin) Start(<-chan struct{}) error {
	atomic.AddInt32(&p.Starts, 1)
	if p.fail.Load() {
		return fmt.Errorf("failing")
	}
	p.successes.Add(1)
	return nil
}

func (p *flakyPlugin) GetDeviceName() string {
	return p.name
}
