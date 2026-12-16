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

package heartbeat

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	coordinationv1 "k8s.io/api/coordination/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	virtv1 "kubevirt.io/api/core/v1"

	metrics "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler"
	"kubevirt.io/kubevirt/pkg/testutils"
	virtutil "kubevirt.io/kubevirt/pkg/util"
	"kubevirt.io/kubevirt/pkg/util/heartbeatlease"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	device_manager "kubevirt.io/kubevirt/pkg/virt-handler/device-manager"
)

const (
	cpu_manager_static_path = "testdata/cpu_manager_state_static"
	cpu_manager_none_path   = "testdata/cpu_manager_state_none"
	heartbeatNamespace      = "kubevirt"
)

func newHeartBeat(client *fake.Clientset, devices device_manager.DeviceControllerInterface, cfg *virtconfig.ClusterConfig, host, kubeletRoot string) *HeartBeat {
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	Expect(store.Add(&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: host, UID: "node-uid"}})).To(Succeed())
	return NewHeartBeat(client.CoreV1(), devices, cfg, host, kubeletRoot, client.CoordinationV1().Leases(heartbeatNamespace), heartbeatNamespace, store)
}

var _ = Describe("Heartbeat", func() {

	var node *v1.Node
	var fakeClient *fake.Clientset

	BeforeEach(func() {
		node = &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "mynode",
			},
		}
		fakeClient = fake.NewSimpleClientset(node)
	})
	Context("upon finishing", func() {
		It("should set the node to not schedulable", func() {
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(), "mynode", "/var/lib/kubelet")
			stopChan := make(chan struct{})
			done := heartbeat.Run(30*time.Second, stopChan)
			Eventually(func() map[string]string {
				node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				return node.Labels
			}).Should(And(
				HaveKeyWithValue(virtv1.NodeSchedulable, "true"),
			))
			close(stopChan)
			<-done
			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(node.Labels).To(HaveKeyWithValue(virtv1.NodeSchedulable, "false"))
		})
	})

	It("should build the cpu manager state path from the configured kubelet root", func() {
		heartbeat := newHeartBeat(fakeClient, deviceController(true), config(), "mynode", "/var/lib/k0s/kubelet")
		Expect(heartbeat.cpuManagerPaths[0]).To(Equal("/var/lib/k0s/kubelet/cpu_manager_state"))
	})

	DescribeTable("with cpumanager featuregate should set the node to", func(deviceController device_manager.DeviceControllerInterface, cpuManagerPaths []string, schedulable string, cpumanager string) {
		heartbeat := newHeartBeat(fakeClient, deviceController, config(featuregate.CPUManager), "mynode", "/var/lib/kubelet")
		heartbeat.cpuManagerPaths = cpuManagerPaths
		heartbeat.do()
		node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(node.Labels).To(HaveKeyWithValue(virtv1.NodeSchedulable, schedulable))
		Expect(node.Labels).ToNot(HaveKey("cpumanager"))
		Expect(node.Labels).To(HaveKeyWithValue(virtv1.CPUManager, cpumanager))
	},
		Entry("not schedulable and no cpu manager with no cpu manager file and device plugins are not initialized",
			deviceController(false),
			[]string{"non/existent/cpumanager/statefile"},
			"false",
			"false",
		),
		Entry("schedulable and no cpu manager with no cpu manager file and plugins are not initialized",
			deviceController(true),
			[]string{"non/existent/cpumanager/statefile"},
			"true",
			"false",
		),
		Entry("schedulable and cpu manager with static cpu manager policy configured and device plugins are not initialized",
			deviceController(true),
			[]string{"non/existent/cpumanager/statefile", cpu_manager_static_path},
			"true",
			"true",
		),
		Entry("schedulable and no cpu manager with no cpu manager policy configured and device plugins are not initialized",
			deviceController(true),
			[]string{cpu_manager_none_path, "non/existent/cpumanager/statefile"},
			"true",
			"false",
		),
	)

	DescribeTable("without cpumanager featuregate should set the node to", func(deviceController device_manager.DeviceControllerInterface, schedulable string) {
		heartbeat := newHeartBeat(fakeClient, deviceController, config(), "mynode", "/var/lib/kubelet")
		heartbeat.do()
		node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(node.Labels).To(HaveKeyWithValue(virtv1.NodeSchedulable, schedulable))
		Expect(node.Labels).ToNot(HaveKey("cpumanager"))
		Expect(node.Labels).ToNot(HaveKeyWithValue(virtv1.CPUManager, false))
	},
		Entry("not schedulable with no cpumanager label present",
			deviceController(false),
			"false",
		),
		Entry("schedulable with no cpumanger label present",
			deviceController(true),
			"true",
		),
	)

	DescribeTable("without deviceplugin and", func(deviceController device_manager.DeviceControllerInterface, initiallySchedulable string, finallySchedulable string) {
		heartbeat := newHeartBeat(fakeClient, deviceController, config(), "mynode", "/var/lib/kubelet")
		heartbeat.devicePluginWaitTimeout = 2 * time.Second
		heartbeat.devicePluginPollIntervall = 10 * time.Millisecond
		stopChan := make(chan struct{})
		done := heartbeat.Run(100*time.Second, stopChan)
		defer func() {
			close(stopChan)
			<-done
		}()
		Eventually(func() map[string]string {
			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			return node.Labels
		}).Should(And(
			HaveKeyWithValue(virtv1.NodeSchedulable, initiallySchedulable),
		))
		Consistently(func() map[string]string {
			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			return node.Labels
		}, 500*time.Millisecond, 10*time.Millisecond).Should(And(
			HaveKeyWithValue(virtv1.NodeSchedulable, initiallySchedulable),
		))
		Eventually(func() map[string]string {
			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			return node.Labels
		}).Should(And(
			HaveKeyWithValue(virtv1.NodeSchedulable, finallySchedulable),
		))
		Consistently(func() map[string]string {
			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			return node.Labels
		}, 500*time.Millisecond, 10*time.Millisecond).Should(And(
			HaveKeyWithValue(virtv1.NodeSchedulable, finallySchedulable),
		))
	},
		Entry("not becoming ready, node should be set to unschedulable immediately and stick to it",
			newProbeCountingDeviceController(probe{false, 1000}),
			"false",
			"false",
		),
		Entry("becoming ready after a few probes, node should be set to unschedulable immediately and switch earlier than one minute",
			newProbeCountingDeviceController(probe{false, 100}, probe{true, 100}),
			"false",
			"true",
		),
	)

	Context("virt-handler image fingerprint label", func() {
		const image = "registry.example.com/kubevirt/virt-handler@sha256:abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd"

		It("should label the node once VIRT_HANDLER_IMAGE is set", func() {
			GinkgoT().Setenv(virtutil.VirtHandlerImageEnvName, image)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(), "mynode", "/var/lib/kubelet")
			heartbeat.do()

			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(node.Labels).To(HaveKeyWithValue(virtv1.VirtHandlerImageHashLabel, virtutil.ImageHashLabelValue(image)))
		})

		It("should not label the node when VIRT_HANDLER_IMAGE is unset", func() {
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(), "mynode", "/var/lib/kubelet")
			heartbeat.do()

			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(node.Labels).ToNot(HaveKey(virtv1.VirtHandlerImageHashLabel))
		})

		It("should also apply the label when marking the node unschedulable", func() {
			GinkgoT().Setenv(virtutil.VirtHandlerImageEnvName, image)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(), "mynode", "/var/lib/kubelet")
			heartbeat.labelNodeUnschedulable()

			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(node.Labels).To(HaveKeyWithValue(virtv1.VirtHandlerImageHashLabel, virtutil.ImageHashLabelValue(image)))
		})
	})

	Context("heartbeat lease", func() {
		leaseName := heartbeatlease.Name("mynode")

		getLease := func() (*coordinationv1.Lease, error) {
			return fakeClient.CoordinationV1().Leases(heartbeatNamespace).Get(context.Background(), leaseName, metav1.GetOptions{})
		}
		nodeAnnotation := func() string {
			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			return node.Annotations[virtv1.VirtHandlerHeartbeat]
		}

		It("should keep the annotation and skip the lease while the gate is off", func() {
			success := heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalSuccess)
			failed := heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalError)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(), "mynode", "/var/lib/kubelet")
			heartbeat.do()

			Expect(nodeAnnotation()).NotTo(BeEmpty())
			_, err := getLease()
			Expect(err).To(HaveOccurred())
			Expect(heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalSuccess)).To(Equal(success))
			Expect(heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalError)).To(Equal(failed))
		})

		It("should renew a lease and stop writing the annotation after the first success", func() {
			success := heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalSuccess)
			failed := heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalError)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), "mynode", "/var/lib/kubelet")
			heartbeat.do()

			lease, err := getLease()
			Expect(err).ToNot(HaveOccurred())
			Expect(lease.Spec.HolderIdentity).To(Equal(new("mynode")))
			Expect(lease.Spec.LeaseDurationSeconds).To(Equal(new(heartbeatlease.DurationSeconds)))
			Expect(lease.Spec.RenewTime).NotTo(BeNil())
			Expect(lease.Labels).To(HaveKeyWithValue(heartbeatlease.ComponentLabel, heartbeatlease.ComponentValue))
			Expect(lease.Annotations).To(HaveKeyWithValue(heartbeatlease.NodeAnnotation, "mynode"))
			Expect(nodeAnnotation()).To(BeEmpty())

			firstRenew := lease.Spec.RenewTime.Time
			// MicroTime is microsecond precision. A second renew in the same
			// microsecond would not move the timestamp.
			time.Sleep(2 * time.Millisecond)
			heartbeat.do()

			lease, err = getLease()
			Expect(err).ToNot(HaveOccurred())
			Expect(lease.Spec.RenewTime.Time).To(BeTemporally(">", firstRenew))
			Expect(nodeAnnotation()).To(BeEmpty())
			Expect(heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalSuccess)).To(Equal(success + 2))
			Expect(heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalError)).To(Equal(failed))
		})

		It("should keep writing the annotation when the lease renew fails", func() {
			fakeClient.PrependReactor("patch", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, fmt.Errorf("lease patch failed")
			})
			fakeClient.PrependReactor("create", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, fmt.Errorf("lease create failed")
			})
			success := heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalSuccess)
			failed := heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalError)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), "mynode", "/var/lib/kubelet")
			heartbeat.do()

			Expect(nodeAnnotation()).NotTo(BeEmpty())
			_, err := getLease()
			Expect(err).To(HaveOccurred())
			Expect(heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalSuccess)).To(Equal(success))
			Expect(heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalError)).To(Equal(failed + 1))
		})

		It("should write a fresh annotation when the gate turns off and leave the lease", func() {
			cfg := &virtv1.KubeVirtConfiguration{
				DeveloperConfiguration: &virtv1.DeveloperConfiguration{
					FeatureGates: []string{featuregate.HeartbeatLease},
				},
			}
			clusterConfig, _, store := testutils.NewFakeClusterConfigUsingKVConfig(cfg)
			setDeploymentIDs(store, steadyDeploymentID, steadyDeploymentID)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), clusterConfig, "mynode", "/var/lib/kubelet")
			heartbeat.do()
			lease, err := getLease()
			Expect(err).ToNot(HaveOccurred())
			Expect(nodeAnnotation()).To(BeEmpty())

			kv := testutils.GetFakeKubeVirtClusterConfig(store)
			kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = nil
			testutils.UpdateFakeKubeVirtClusterConfig(store, kv)
			heartbeat.onConfigChange()

			Expect(nodeAnnotation()).NotTo(BeEmpty())
			remaining, err := getLease()
			Expect(err).ToNot(HaveOccurred())
			Expect(remaining.Name).To(Equal(lease.Name))
		})

		It("should write the annotation again when the gate returns and renew fails", func() {
			cfg := &virtv1.KubeVirtConfiguration{
				DeveloperConfiguration: &virtv1.DeveloperConfiguration{
					FeatureGates: []string{featuregate.HeartbeatLease},
				},
			}
			clusterConfig, _, store := testutils.NewFakeClusterConfigUsingKVConfig(cfg)
			setDeploymentIDs(store, steadyDeploymentID, steadyDeploymentID)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), clusterConfig, "mynode", "/var/lib/kubelet")
			heartbeat.do()
			Expect(nodeAnnotation()).To(BeEmpty())

			kv := testutils.GetFakeKubeVirtClusterConfig(store)
			kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = nil
			testutils.UpdateFakeKubeVirtClusterConfig(store, kv)
			heartbeat.onConfigChange()
			Expect(nodeAnnotation()).NotTo(BeEmpty())

			fakeClient.PrependReactor("patch", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, fmt.Errorf("lease patch failed")
			})
			fakeClient.PrependReactor("create", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, fmt.Errorf("lease create failed")
			})
			kv = testutils.GetFakeKubeVirtClusterConfig(store)
			kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{featuregate.HeartbeatLease}
			testutils.UpdateFakeKubeVirtClusterConfig(store, kv)
			heartbeat.onConfigChange()

			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			delete(node.Annotations, virtv1.VirtHandlerHeartbeat)
			_, err = fakeClient.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())

			heartbeat.do()
			Expect(nodeAnnotation()).NotTo(BeEmpty())
		})

		It("should leave the lease in place when the heartbeat loop stops", func() {
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), "mynode", "/var/lib/kubelet")
			stopChan := make(chan struct{})
			done := heartbeat.Run(time.Hour, stopChan)
			Eventually(func() error {
				_, err := getLease()
				return err
			}).Should(Succeed())
			close(stopChan)
			<-done

			_, err := getLease()
			Expect(err).ToNot(HaveOccurred())
			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(node.Labels).To(HaveKeyWithValue(virtv1.NodeSchedulable, "false"))
			Expect(node.Annotations[virtv1.VirtHandlerHeartbeat]).To(BeEmpty())
		})

		It("should create one overflow lease and reuse it when the node name does not fit", func() {
			host := strings.Repeat("n", 240)
			Expect(heartbeatlease.Fits(host)).To(BeFalse())
			_, err := fakeClient.CoreV1().Nodes().Create(context.Background(), &v1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: host},
			}, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			fakeClient.PrependReactor("create", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
				lease := action.(k8stesting.CreateAction).GetObject().(*coordinationv1.Lease)
				if lease.GenerateName != "" && lease.Name == "" {
					lease.Name = lease.GenerateName + "abc"
				}
				return false, nil, nil
			})

			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), host, "/var/lib/kubelet")
			heartbeat.do()

			list, err := fakeClient.CoordinationV1().Leases(heartbeatNamespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(list.Items).To(HaveLen(1))
			Expect(list.Items[0].Name).To(HavePrefix(heartbeatlease.LongNamePrefix))
			Expect(list.Items[0].Annotations).To(HaveKeyWithValue(heartbeatlease.NodeAnnotation, host))
			Expect(list.Items[0].OwnerReferences).To(HaveLen(1))
			Expect(list.Items[0].OwnerReferences[0].Name).To(Equal(host))
			Expect(string(list.Items[0].OwnerReferences[0].UID)).To(Equal("node-uid"))
			firstRenew := list.Items[0].Spec.RenewTime.Time
			firstName := list.Items[0].Name

			time.Sleep(2 * time.Millisecond)
			heartbeat.do()

			list, err = fakeClient.CoordinationV1().Leases(heartbeatNamespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(list.Items).To(HaveLen(1))
			Expect(list.Items[0].Name).To(Equal(firstName))
			Expect(list.Items[0].Spec.RenewTime.Time).To(BeTemporally(">", firstRenew))
		})

		It("should reuse an existing overflow lease instead of creating another", func() {
			host := strings.Repeat("n", 240)
			existingName := heartbeatlease.LongNamePrefix + "existing"
			_, err := fakeClient.CoordinationV1().Leases(heartbeatNamespace).Create(context.Background(), &coordinationv1.Lease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      existingName,
					Namespace: heartbeatNamespace,
					Labels: map[string]string{
						heartbeatlease.ComponentLabel: heartbeatlease.ComponentValue,
					},
					Annotations: map[string]string{
						heartbeatlease.NodeAnnotation: host,
					},
				},
			}, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			_, err = fakeClient.CoordinationV1().Leases(heartbeatNamespace).Create(context.Background(), &coordinationv1.Lease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      heartbeatlease.LongNamePrefix + "later",
					Namespace: heartbeatNamespace,
					Labels: map[string]string{
						heartbeatlease.ComponentLabel: heartbeatlease.ComponentValue,
					},
					Annotations: map[string]string{
						heartbeatlease.NodeAnnotation: host,
					},
				},
			}, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			creates := 0
			fakeClient.PrependReactor("create", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
				creates++
				return false, nil, nil
			})
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), host, "/var/lib/kubelet")
			heartbeat.do()

			Expect(creates).To(Equal(0))
			list, err := fakeClient.CoordinationV1().Leases(heartbeatNamespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(list.Items).To(HaveLen(2))
			lease, err := fakeClient.CoordinationV1().Leases(heartbeatNamespace).Get(context.Background(), existingName, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(lease.Spec.RenewTime).NotTo(BeNil())
			laterName := heartbeatlease.LongNamePrefix + "later"
			later, err := fakeClient.CoordinationV1().Leases(heartbeatNamespace).Get(context.Background(), laterName, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(later.Spec.RenewTime).To(BeNil())
		})

		It("should name the node as owner on create and leave it off the renew patch", func() {
			var renewPatch []byte
			fakeClient.PrependReactor("patch", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
				renewPatch = action.(k8stesting.PatchAction).GetPatch()
				return false, nil, nil
			})
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), "mynode", "/var/lib/kubelet")
			heartbeat.do()

			lease, err := getLease()
			Expect(err).ToNot(HaveOccurred())
			Expect(lease.OwnerReferences).To(HaveLen(1))
			ref := lease.OwnerReferences[0]
			Expect(ref.APIVersion).To(Equal("v1"))
			Expect(ref.Kind).To(Equal("Node"))
			Expect(ref.Name).To(Equal("mynode"))
			Expect(string(ref.UID)).To(Equal("node-uid"))
			Expect(ref.Controller).NotTo(BeNil())
			Expect(*ref.Controller).To(BeTrue())
			Expect(ref.BlockOwnerDeletion).NotTo(BeNil())
			Expect(*ref.BlockOwnerDeletion).To(BeFalse())

			time.Sleep(2 * time.Millisecond)
			heartbeat.do()
			Expect(string(renewPatch)).NotTo(ContainSubstring("ownerReferences"))
			lease, err = getLease()
			Expect(err).ToNot(HaveOccurred())
			Expect(lease.OwnerReferences).To(HaveLen(1))
		})

		It("should not create the lease until the node uid is cached", func() {
			success := heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalSuccess)
			failed := heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalError)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), "mynode", "/var/lib/kubelet")
			heartbeat.nodeStore = cache.NewStore(cache.MetaNamespaceKeyFunc)
			heartbeat.do()

			_, err := getLease()
			Expect(err).To(HaveOccurred())
			Expect(nodeAnnotation()).NotTo(BeEmpty())
			Expect(heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalSuccess)).To(Equal(success))
			Expect(heartbeatLeaseRenewalCount(metrics.HeartbeatLeaseRenewalError)).To(Equal(failed))
		})

		It("should keep the annotation while the rollout ids do not match", func() {
			cfg := &virtv1.KubeVirtConfiguration{
				DeveloperConfiguration: &virtv1.DeveloperConfiguration{
					FeatureGates: []string{featuregate.HeartbeatLease},
				},
			}
			clusterConfig, _, store := testutils.NewFakeClusterConfigUsingKVConfig(cfg)
			setDeploymentIDs(store, "old", "new")
			heartbeat := newHeartBeat(fakeClient, deviceController(true), clusterConfig, "mynode", "/var/lib/kubelet")
			heartbeat.do()

			Expect(nodeAnnotation()).NotTo(BeEmpty())
			_, err := getLease()
			Expect(err).ToNot(HaveOccurred())

			clearHeartbeatAnnotation(fakeClient)
			heartbeat.do()
			Expect(nodeAnnotation()).NotTo(BeEmpty())

			setDeploymentIDs(store, "new", "new")
			clearHeartbeatAnnotation(fakeClient)
			heartbeat.do()
			Expect(nodeAnnotation()).To(BeEmpty())

			setDeploymentIDs(store, "new", "newer")
			heartbeat.do()
			Expect(nodeAnnotation()).NotTo(BeEmpty())
		})

		It("should keep the annotation when the observed deployment id is empty", func() {
			cfg := &virtv1.KubeVirtConfiguration{
				DeveloperConfiguration: &virtv1.DeveloperConfiguration{
					FeatureGates: []string{featuregate.HeartbeatLease},
				},
			}
			clusterConfig, _, store := testutils.NewFakeClusterConfigUsingKVConfig(cfg)
			setDeploymentIDs(store, "", "new")
			heartbeat := newHeartBeat(fakeClient, deviceController(true), clusterConfig, "mynode", "/var/lib/kubelet")
			heartbeat.do()

			Expect(nodeAnnotation()).NotTo(BeEmpty())
			_, err := getLease()
			Expect(err).ToNot(HaveOccurred())

			clearHeartbeatAnnotation(fakeClient)
			heartbeat.do()
			Expect(nodeAnnotation()).NotTo(BeEmpty())
		})

		It("should refresh the annotation on stop while the gate is off", func() {
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(), "mynode", "/var/lib/kubelet")
			heartbeat.labelNodeUnschedulable()

			node, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(node.Labels).To(HaveKeyWithValue(virtv1.NodeSchedulable, "false"))
			Expect(node.Annotations[virtv1.VirtHandlerHeartbeat]).NotTo(BeEmpty())
			_, err = getLease()
			Expect(err).To(HaveOccurred())
		})
	})

	Context("when the owned node labels already match", func() {
		matchingLabels := map[string]string{
			virtv1.NodeSchedulable: "true",
			virtv1.CPUManager:      "false",
		}

		It("should skip the Node patch once the lease is renewed", func() {
			node := setNodeLabels(fakeClient, matchingLabels)
			patches := countNodePatches(fakeClient)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), "mynode", "/var/lib/kubelet")
			heartbeat.nodeStore = storeWithNode(node)

			heartbeat.do()
			heartbeat.do()

			Expect(patches()).To(Equal(0))
			_, err := fakeClient.CoordinationV1().Leases(heartbeatNamespace).Get(context.Background(), heartbeatlease.Name("mynode"), metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			current, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(current.Annotations[virtv1.VirtHandlerHeartbeat]).To(BeEmpty())
		})

		It("should patch when device plugins stop being initialized", func() {
			node := setNodeLabels(fakeClient, matchingLabels)
			devices := &fakeDeviceController{initialized: true}
			patches := countNodePatches(fakeClient)
			heartbeat := newHeartBeat(fakeClient, devices, config(featuregate.HeartbeatLease), "mynode", "/var/lib/kubelet")
			heartbeat.nodeStore = storeWithNode(node)
			heartbeat.do()
			Expect(patches()).To(Equal(0))

			devices.initialized = false
			heartbeat.do()

			Expect(patches()).To(Equal(1))
			current, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(current.Labels).To(HaveKeyWithValue(virtv1.NodeSchedulable, "false"))
		})

		It("should patch when the cpumanager label changes", func() {
			node := setNodeLabels(fakeClient, matchingLabels)
			patches := countNodePatches(fakeClient)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease, featuregate.CPUManager), "mynode", "/var/lib/kubelet")
			heartbeat.cpuManagerPaths = []string{cpu_manager_static_path}
			heartbeat.nodeStore = storeWithNode(node)

			heartbeat.do()

			Expect(patches()).To(Equal(1))
			current, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(current.Labels).To(HaveKeyWithValue(virtv1.CPUManager, "true"))
		})

		It("should still patch while the annotation has to be written", func() {
			node := setNodeLabels(fakeClient, matchingLabels)
			fakeClient.PrependReactor("patch", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, fmt.Errorf("lease patch failed")
			})
			fakeClient.PrependReactor("create", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, fmt.Errorf("lease create failed")
			})
			patches := countNodePatches(fakeClient)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), "mynode", "/var/lib/kubelet")
			heartbeat.nodeStore = storeWithNode(node)

			heartbeat.do()

			Expect(patches()).To(Equal(1))
			current, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(current.Annotations[virtv1.VirtHandlerHeartbeat]).NotTo(BeEmpty())
		})

		It("should patch while the gate is off", func() {
			node := setNodeLabels(fakeClient, matchingLabels)
			patches := countNodePatches(fakeClient)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(), "mynode", "/var/lib/kubelet")
			heartbeat.nodeStore = storeWithNode(node)

			heartbeat.do()

			Expect(patches()).To(Equal(1))
			current, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(current.Annotations[virtv1.VirtHandlerHeartbeat]).NotTo(BeEmpty())
		})

		It("should patch when the image hash label is missing", func() {
			const image = "registry.example.com/kubevirt/virt-handler@sha256:abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd"
			GinkgoT().Setenv(virtutil.VirtHandlerImageEnvName, image)
			node := setNodeLabels(fakeClient, matchingLabels)
			patches := countNodePatches(fakeClient)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), "mynode", "/var/lib/kubelet")
			heartbeat.nodeStore = storeWithNode(node)

			heartbeat.do()

			Expect(patches()).To(Equal(1))
			current, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(current.Labels).To(HaveKeyWithValue(virtv1.VirtHandlerImageHashLabel, virtutil.ImageHashLabelValue(image)))
		})

		It("should skip when the image hash label already matches", func() {
			const image = "registry.example.com/kubevirt/virt-handler@sha256:abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd"
			GinkgoT().Setenv(virtutil.VirtHandlerImageEnvName, image)
			labels := map[string]string{
				virtv1.NodeSchedulable:           "true",
				virtv1.CPUManager:                "false",
				virtv1.VirtHandlerImageHashLabel: virtutil.ImageHashLabelValue(image),
			}
			node := setNodeLabels(fakeClient, labels)
			patches := countNodePatches(fakeClient)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), "mynode", "/var/lib/kubelet")
			heartbeat.nodeStore = storeWithNode(node)

			heartbeat.do()

			Expect(patches()).To(Equal(0))
		})

		It("should patch when the node is missing from the cache", func() {
			setNodeLabels(fakeClient, matchingLabels)
			patches := countNodePatches(fakeClient)
			heartbeat := newHeartBeat(fakeClient, deviceController(true), config(featuregate.HeartbeatLease), "mynode", "/var/lib/kubelet")
			heartbeat.nodeStore = cache.NewStore(cache.MetaNamespaceKeyFunc)

			heartbeat.do()

			Expect(patches()).To(Equal(1))
		})
	})
})

func setNodeLabels(client *fake.Clientset, labels map[string]string) *v1.Node {
	node, err := client.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
	Expect(err).ToNot(HaveOccurred())
	node.Labels = labels
	updated, err := client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
	Expect(err).ToNot(HaveOccurred())
	return updated
}

func storeWithNode(node *v1.Node) cache.Store {
	copied := node.DeepCopy()
	if copied.UID == "" {
		copied.UID = "node-uid"
	}
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	Expect(store.Add(copied)).To(Succeed())
	return store
}

func clearHeartbeatAnnotation(client *fake.Clientset) {
	node, err := client.CoreV1().Nodes().Get(context.Background(), "mynode", metav1.GetOptions{})
	Expect(err).ToNot(HaveOccurred())
	delete(node.Annotations, virtv1.VirtHandlerHeartbeat)
	_, err = client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
	Expect(err).ToNot(HaveOccurred())
}

const steadyDeploymentID = "deploy-1"

func setDeploymentIDs(store cache.Store, observed, target string) {
	kv := testutils.GetFakeKubeVirtClusterConfig(store)
	kv.Status.ObservedDeploymentID = observed
	kv.Status.TargetDeploymentID = target
	testutils.UpdateFakeKubeVirtClusterConfig(store, kv)
}

func countNodePatches(client *fake.Clientset) func() int {
	patches := 0
	client.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patches++
		return false, nil, nil
	})
	return func() int { return patches }
}

type fakeDeviceController struct {
	initialized bool
}

func (f *fakeDeviceController) Initialized() bool {
	return f.initialized
}

func (f *fakeDeviceController) RefreshMediatedDeviceTypes() {
	return
}

func heartbeatLeaseRenewalCount(result string) float64 {
	count, err := metrics.GetHeartbeatLeaseRenewalCount(result)
	Expect(err).NotTo(HaveOccurred())
	return count
}

func config(featuregates ...string) *virtconfig.ClusterConfig {
	cfg := &virtv1.KubeVirtConfiguration{
		DeveloperConfiguration: &virtv1.DeveloperConfiguration{
			FeatureGates: featuregates,
		},
	}
	clusterConfig, _, store := testutils.NewFakeClusterConfigUsingKVConfig(cfg)
	setDeploymentIDs(store, steadyDeploymentID, steadyDeploymentID)
	return clusterConfig
}

func deviceController(initialized bool) device_manager.DeviceControllerInterface {
	return &fakeDeviceController{initialized: initialized}
}

type probeCountingDeviceController struct {
	probes []bool
	probed int
	lock   *sync.Mutex
}

func (f *probeCountingDeviceController) Initialized() bool {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.probed++
	return f.probes[f.probed-1]
}

func (f *probeCountingDeviceController) RefreshMediatedDeviceTypes() {
	return
}

func newProbeCountingDeviceController(probes ...probe) device_manager.DeviceControllerInterface {
	var probeArray []bool
	for _, p := range probes {
		for x := 0; x < p.repetitions; x++ {
			probeArray = append(probeArray, p.value)
		}
	}
	return &probeCountingDeviceController{probes: probeArray, lock: &sync.Mutex{}}
}

type probe struct {
	value       bool
	repetitions int
}
