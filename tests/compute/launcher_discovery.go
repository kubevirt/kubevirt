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

package compute

import (
	"context"
	"fmt"
	"io"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	"kubevirt.io/kubevirt/tests/exec"
	"kubevirt.io/kubevirt/tests/framework/kubevirt"
	"kubevirt.io/kubevirt/tests/framework/matcher"
	"kubevirt.io/kubevirt/tests/libkubevirt/config"
	"kubevirt.io/kubevirt/tests/libnode"
	"kubevirt.io/kubevirt/tests/libvmifact"
	"kubevirt.io/kubevirt/tests/testsuite"
)

// ghostRecordDir is where virt-handler persists its ghost record
// checkpoints, mounted into the virt-handler pod at the same path.
const ghostRecordDir = "/var/run/kubevirt-private/ghost-records"

var _ = Describe(SIG("VMI-based launcher discovery", func() {
	It("should rediscover a running launcher after a virt-handler restart", Serial, func() {
		virtClient := kubevirt.Client()
		namespace := testsuite.GetTestNamespace(nil)

		By("Enabling the VMIBasedLauncherDiscovery feature gate")
		config.EnableFeatureGate(featuregate.VMIBasedLauncherDiscovery)

		// Registered before anything can fail, so the gate cannot leak into
		// later tests. virt-handler only reads it at startup, so the node
		// that observed it has to be restarted again, once it is known.
		var nodeName string
		DeferCleanup(func() {
			config.DisableFeatureGate(featuregate.VMIBasedLauncherDiscovery)
			if nodeName != "" {
				restartVirtHandler(virtClient, nodeName)
			}
		})

		By("Starting a VMI")
		vmi := libvmifact.NewAlpine()
		vmi, err := virtClient.VirtualMachineInstance(namespace).Create(context.Background(), vmi, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Eventually(matcher.ThisVMI(vmi)).WithTimeout(120 * time.Second).WithPolling(time.Second).
			Should(matcher.HaveConditionTrue(v1.VirtualMachineInstanceReady))
		vmi, err = virtClient.VirtualMachineInstance(namespace).Get(context.Background(), vmi.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		nodeName = vmi.Status.NodeName

		// With the records gone, ActivePods is the only thing left that can
		// tell the restarted virt-handler this launcher exists. Without the
		// gate in effect the domain informer would come back empty and the
		// pause below would never take.
		By("Deleting this node's ghost records, so only ActivePods is left")
		handler, err := libnode.GetVirtHandlerPod(virtClient, nodeName)
		Expect(err).ToNot(HaveOccurred())
		_, err = exec.ExecuteCommandOnPod(handler, "virt-handler",
			[]string{"sh", "-c", fmt.Sprintf("rm -rf %s/*", ghostRecordDir)})
		Expect(err).ToNot(HaveOccurred())

		// virt-handler resolves the gate once, after its KubeVirt informer
		// syncs, so a handler that was already running when the gate was
		// flipped is still finding launchers through ghost records.
		// Restarting it is what puts discovery into effect.
		By("Restarting virt-handler so it picks up the feature gate")
		restartVirtHandler(virtClient, nodeName)

		// Nothing else distinguishes a gate that is enabled from one that is
		// enabled and actually observed: both paths keep VMs running and
		// report no error. An earlier revision read the gate before the
		// KubeVirt informer had synced, so it always resolved false and the
		// whole feature was dead while every test still passed.
		By("Checking that virt-handler observed the feature gate")
		Eventually(func() (string, error) {
			return virtHandlerLog(virtClient, nodeName)
		}).WithTimeout(60 * time.Second).WithPolling(5 * time.Second).
			Should(ContainSubstring("VMI-based launcher discovery enabled: true"))

		By("Checking that the VMI survived the restart")
		Eventually(matcher.ThisVMI(vmi)).WithTimeout(60 * time.Second).WithPolling(time.Second).
			Should(matcher.BeRunning())

		// BeRunning alone would also hold if discovery silently found
		// nothing, since the phase would simply never change. Pausing
		// forces a round trip the domain informer has to observe: the
		// Paused condition is derived from domain state, so it only
		// appears if the launcher was discovered and its domain read.
		By("Checking that domain state still round-trips through discovery")
		Expect(virtClient.VirtualMachineInstance(namespace).
			Pause(context.Background(), vmi.Name, &v1.PauseOptions{})).To(Succeed())
		Eventually(matcher.ThisVMI(vmi)).WithTimeout(60 * time.Second).WithPolling(2 * time.Second).
			Should(matcher.HaveConditionTrue(v1.VirtualMachineInstancePaused))

		Expect(virtClient.VirtualMachineInstance(namespace).
			Unpause(context.Background(), vmi.Name, &v1.UnpauseOptions{})).To(Succeed())
		Eventually(matcher.ThisVMI(vmi)).WithTimeout(60 * time.Second).WithPolling(2 * time.Second).
			Should(matcher.HaveConditionMissingOrFalse(v1.VirtualMachineInstancePaused))

		// Rolling back is the path an administrator takes if the gate
		// misbehaves, and it has to be as uneventful as turning it on. The
		// records virt-handler wrote while the gate was on are what it
		// falls back to.
		By("Disabling the feature gate again and restarting virt-handler")
		config.DisableFeatureGate(featuregate.VMIBasedLauncherDiscovery)
		restartVirtHandler(virtClient, nodeName)

		Eventually(matcher.ThisVMI(vmi)).WithTimeout(60 * time.Second).WithPolling(time.Second).
			Should(matcher.BeRunning())
		Expect(virtClient.VirtualMachineInstance(namespace).
			Pause(context.Background(), vmi.Name, &v1.PauseOptions{})).To(Succeed())
		Eventually(matcher.ThisVMI(vmi)).WithTimeout(60 * time.Second).WithPolling(2 * time.Second).
			Should(matcher.HaveConditionTrue(v1.VirtualMachineInstancePaused))
	})
}))

// virtHandlerLog returns the log of the virt-handler pod on the given node.
func virtHandlerLog(virtClient kubecli.KubevirtClient, nodeName string) (string, error) {
	pod, err := libnode.GetVirtHandlerPod(virtClient, nodeName)
	if err != nil {
		return "", err
	}
	stream, err := virtClient.CoreV1().Pods(pod.Namespace).
		GetLogs(pod.Name, &k8sv1.PodLogOptions{Container: "virt-handler"}).Stream(context.Background())
	if err != nil {
		return "", err
	}
	defer stream.Close()
	log, err := io.ReadAll(stream)
	return string(log), err
}

// restartVirtHandler deletes the virt-handler pod on the given node and
// waits for a different one to become ready. virt-handler reads the
// feature gate once at startup, so a gate change only takes effect after
// this.
func restartVirtHandler(virtClient kubecli.KubevirtClient, nodeName string) {
	pod, err := libnode.GetVirtHandlerPod(virtClient, nodeName)
	Expect(err).ToNot(HaveOccurred())
	oldPodName := pod.Name
	Expect(virtClient.CoreV1().Pods(pod.Namespace).
		Delete(context.Background(), oldPodName, metav1.DeleteOptions{})).To(Succeed())

	Eventually(func() (*k8sv1.Pod, error) {
		current, err := libnode.GetVirtHandlerPod(virtClient, nodeName)
		if err != nil {
			return nil, err
		}
		if current.Name == oldPodName {
			return nil, fmt.Errorf("virt-handler pod %s has not been replaced yet", oldPodName)
		}
		return current, nil
	}).WithTimeout(180 * time.Second).WithPolling(2 * time.Second).Should(matcher.HaveConditionTrue(k8sv1.PodReady))
}
