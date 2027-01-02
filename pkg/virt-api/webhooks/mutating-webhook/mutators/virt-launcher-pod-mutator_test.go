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

package mutators_test

import (
	"encoding/json"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	jsonpatch "gopkg.in/evanphx/json-patch.v4"

	admissionv1 "k8s.io/api/admission/v1"
	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/storage/virtiofs"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/util"
	"kubevirt.io/kubevirt/pkg/virt-api/webhooks/mutating-webhook/mutators"
)

var _ = Describe("VirtLauncherPodMutator", func() {
	var ctrl *gomock.Controller
	var virtClient *kubecli.MockKubevirtClient
	var vmiInterface *kubecli.MockVirtualMachineInstanceInterface

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		virtClient = kubecli.NewMockKubevirtClient(ctrl)
		vmiInterface = kubecli.NewMockVirtualMachineInstanceInterface(ctrl)
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	Context("when pod is not a virt-launcher", func() {
		It("should allow without mutation", func() {
			pod := &k8sv1.Pod{
				Name:      "regular-pod",
				Namespace: "default",
			}

			clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			mutator := mutators.NewVirtLauncherPodMutator(clusterConfig, virtClient)

			ar := createPodAdmissionReview(pod)
			response := mutator.Mutate(ar)

			Expect(response.Allowed).To(BeTrue())
			Expect(response.Patch).To(BeNil())
		})
	})

	Context("when virt-launcher pod has no containerPath volumes", func() {
		It("should allow without mutation", func() {
			vmi := newVMIWithoutContainerPath()
			pod := newVirtLauncherPod(vmi)

			virtClient.EXPECT().VirtualMachineInstance(pod.Namespace).Return(vmiInterface)
			vmiInterface.EXPECT().Get(gomock.Any(), vmi.Name, gomock.Any()).Return(vmi, nil)

			clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			mutator := mutators.NewVirtLauncherPodMutator(clusterConfig, virtClient)

			ar := createPodAdmissionReview(pod)
			response := mutator.Mutate(ar)

			Expect(response.Allowed).To(BeTrue())
			Expect(response.Patch).To(BeNil())
		})
	})

	Context("when virt-launcher pod has containerPath volumes", func() {
		DescribeTable("should handle readOnly field correctly", func(readOnly *bool, expectInjection bool) {
			vmi := newVMIWithContainerPath()
			vmi.Spec.Volumes[0].ContainerPath.ReadOnly = readOnly
			pod := newVirtLauncherPodWithVolumeMounts(vmi)

			virtClient.EXPECT().VirtualMachineInstance(pod.Namespace).Return(vmiInterface)
			vmiInterface.EXPECT().Get(gomock.Any(), vmi.Name, gomock.Any()).Return(vmi, nil)

			clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			mutator := mutators.NewVirtLauncherPodMutator(clusterConfig, virtClient)

			ar := createPodAdmissionReview(pod)
			response := mutator.Mutate(ar)

			Expect(response.Allowed).To(BeTrue())
			if expectInjection {
				Expect(response.Patch).ToNot(BeNil())
				updated := applyPodPatch(ar, response)
				Expect(updated.Spec.Containers).To(Equal(pod.Spec.Containers))
				Expect(updated.Spec.InitContainers).To(HaveLen(1))
				container := updated.Spec.InitContainers[0]
				Expect(container.Name).To(Equal(virtiofs.ContainerName("token-volume")))
				Expect(container.RestartPolicy).To(HaveValue(Equal(k8sv1.ContainerRestartPolicyAlways)))
				socketPath := virtiofs.VirtioFSSocketPath("token-volume")
				Expect(container.Command).To(Equal(virtiofs.VirtiofsdCommand(socketPath)))
			} else {
				Expect(response.Patch).To(BeNil())
			}
		},
			Entry("should inject when readOnly is true", new(true), true),
			Entry("should not inject when readOnly is false", new(false), false),
			Entry("should not inject when readOnly is nil", nil, false),
		)

		It("should set a read-only, non-root, no-privilege-escalation security context", func() {
			vmi := newVMIWithContainerPath()
			pod := newVirtLauncherPodWithVolumeMounts(vmi)

			virtClient.EXPECT().VirtualMachineInstance(pod.Namespace).Return(vmiInterface)
			vmiInterface.EXPECT().Get(gomock.Any(), vmi.Name, gomock.Any()).Return(vmi, nil)

			clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			mutator := mutators.NewVirtLauncherPodMutator(clusterConfig, virtClient)

			ar := createPodAdmissionReview(pod)
			response := mutator.Mutate(ar)

			Expect(response.Allowed).To(BeTrue())
			Expect(response.Patch).ToNot(BeNil())
			var patches []map[string]any
			Expect(json.Unmarshal(response.Patch, &patches)).To(Succeed())
			Expect(patches).To(HaveLen(1))
			container := patches[0]["value"].(map[string]any)
			securityContext := container["securityContext"].(map[string]any)

			Expect(securityContext["runAsNonRoot"]).To(BeTrue())
			Expect(securityContext["allowPrivilegeEscalation"]).To(BeFalse())
			Expect(securityContext["readOnlyRootFilesystem"]).To(BeTrue())
			Expect(securityContext["capabilities"].(map[string]any)["drop"]).To(ConsistOf("ALL"))
		})

		It("should include --translate-uid when projected volume has SA token source", func() {
			vmi := newVMIWithContainerPath()
			pod := newVirtLauncherPodWithProjectedSAToken(vmi)

			virtClient.EXPECT().VirtualMachineInstance(pod.Namespace).Return(vmiInterface)
			vmiInterface.EXPECT().Get(gomock.Any(), vmi.Name, gomock.Any()).Return(vmi, nil)

			clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			mutator := mutators.NewVirtLauncherPodMutator(clusterConfig, virtClient)

			ar := createPodAdmissionReview(pod)
			response := mutator.Mutate(ar)

			Expect(response.Allowed).To(BeTrue())
			Expect(response.Patch).ToNot(BeNil())
			updated := applyPodPatch(ar, response)
			Expect(updated.Spec.InitContainers).To(HaveLen(1))
			args := updated.Spec.InitContainers[0].Args
			expectedArg := fmt.Sprintf("--translate-uid=host:%d:0:1", util.NonRootUID)
			Expect(args).To(ContainElement(expectedArg))
		})

		It("should not include --translate-uid when projected volume has no SA token source", func() {
			vmi := newVMIWithContainerPath()
			pod := newVirtLauncherPodWithProjectedNoSAToken(vmi)

			virtClient.EXPECT().VirtualMachineInstance(pod.Namespace).Return(vmiInterface)
			vmiInterface.EXPECT().Get(gomock.Any(), vmi.Name, gomock.Any()).Return(vmi, nil)

			clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			mutator := mutators.NewVirtLauncherPodMutator(clusterConfig, virtClient)

			ar := createPodAdmissionReview(pod)
			response := mutator.Mutate(ar)

			Expect(response.Allowed).To(BeTrue())
			Expect(response.Patch).ToNot(BeNil())
			updated := applyPodPatch(ar, response)
			Expect(updated.Spec.InitContainers).To(HaveLen(1))
			args := updated.Spec.InitContainers[0].Args
			translateArg := fmt.Sprintf("--translate-uid=host:%d:0:1", util.NonRootUID)
			Expect(args).ToNot(ContainElement(translateArg))
		})

		It("should append to existing init containers and skip injected sidecars on reinvocation", func() {
			vmi := newVMIWithContainerPath()
			pod := newVirtLauncherPodWithVolumeMounts(vmi)
			pod.Spec.InitContainers = []k8sv1.Container{{Name: "existing-init", Image: "init:latest"}}

			virtClient.EXPECT().VirtualMachineInstance(pod.Namespace).Return(vmiInterface).Times(2)
			vmiInterface.EXPECT().Get(gomock.Any(), vmi.Name, gomock.Any()).Return(vmi, nil).Times(2)

			clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			mutator := mutators.NewVirtLauncherPodMutator(clusterConfig, virtClient)
			ar := createPodAdmissionReview(pod)
			updated := applyPodPatch(ar, mutator.Mutate(ar))
			Expect(updated.Spec.InitContainers).To(HaveLen(2))
			Expect(updated.Spec.InitContainers[0]).To(Equal(pod.Spec.InitContainers[0]))
			Expect(updated.Spec.InitContainers[1].Name).To(Equal(virtiofs.ContainerName("token-volume")))
			Expect(updated.Spec.InitContainers[1].RestartPolicy).To(HaveValue(Equal(k8sv1.ContainerRestartPolicyAlways)))

			response := mutator.Mutate(createPodAdmissionReview(updated))
			Expect(response.Allowed).To(BeTrue())
			Expect(response.Patch).To(BeNil())
		})

		DescribeTable("should not inject a duplicate container name", func(initContainer bool) {
			vmi := newVMIWithContainerPath()
			pod := newVirtLauncherPodWithVolumeMounts(vmi)

			existing := k8sv1.Container{Name: virtiofs.ContainerName("token-volume")}
			if initContainer {
				pod.Spec.InitContainers = append(pod.Spec.InitContainers, existing)
			} else {
				pod.Spec.Containers = append(pod.Spec.Containers, existing)
			}

			virtClient.EXPECT().VirtualMachineInstance(pod.Namespace).Return(vmiInterface)
			vmiInterface.EXPECT().Get(gomock.Any(), vmi.Name, gomock.Any()).Return(vmi, nil)

			clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
			mutator := mutators.NewVirtLauncherPodMutator(clusterConfig, virtClient)

			ar := createPodAdmissionReview(pod)
			response := mutator.Mutate(ar)

			Expect(response.Allowed).To(BeTrue())
			Expect(response.Patch).To(BeNil())
		},
			Entry("used by a regular container", false),
			Entry("used by a one-shot init container", true),
		)
	})
})

func applyPodPatch(ar *admissionv1.AdmissionReview, response *admissionv1.AdmissionResponse) *k8sv1.Pod {
	GinkgoHelper()
	Expect(response.Allowed).To(BeTrue())
	Expect(response.PatchType).To(HaveValue(Equal(admissionv1.PatchTypeJSONPatch)))
	patch, err := jsonpatch.DecodePatch(response.Patch)
	Expect(err).NotTo(HaveOccurred())
	patched, err := patch.Apply(ar.Request.Object.Raw)
	Expect(err).NotTo(HaveOccurred())
	pod := &k8sv1.Pod{}
	Expect(json.Unmarshal(patched, pod)).To(Succeed())
	return pod
}

func createPodAdmissionReview(pod *k8sv1.Pod) *admissionv1.AdmissionReview {
	podBytes, err := json.Marshal(pod)
	Expect(err).ToNot(HaveOccurred())

	return &admissionv1.AdmissionReview{
		Request: &admissionv1.AdmissionRequest{
			Resource: metav1.GroupVersionResource{
				Group:    "",
				Version:  "v1",
				Resource: "pods",
			},
			Object: runtime.RawExtension{
				Raw: podBytes,
			},
		},
	}
}

func newVMIWithoutContainerPath() *v1.VirtualMachineInstance {
	return &v1.VirtualMachineInstance{
		Name:      "test-vmi",
		Namespace: "default",
		UID:       "test-uid",
		Spec: v1.VirtualMachineInstanceSpec{
			Domain: v1.DomainSpec{
				Devices: v1.Devices{},
			},
		},
	}
}

func newVMIWithContainerPath() *v1.VirtualMachineInstance {
	return &v1.VirtualMachineInstance{
		Name:      "test-vmi",
		Namespace: "default",
		UID:       "test-uid",
		Spec: v1.VirtualMachineInstanceSpec{
			Domain: v1.DomainSpec{
				Devices: v1.Devices{
					Filesystems: []v1.Filesystem{
						{
							Name:     "token-volume",
							Virtiofs: &v1.FilesystemVirtiofs{},
						},
					},
				},
			},
			Volumes: []v1.Volume{
				{
					Name: "token-volume",
					ContainerPath: &v1.ContainerPathVolumeSource{
						Path:     "/var/run/secrets/token",
						ReadOnly: new(true),
					},
				},
			},
		},
	}
}

func newVirtLauncherPod(vmi *v1.VirtualMachineInstance) *k8sv1.Pod {
	return &k8sv1.Pod{
		Name:      "virt-launcher-" + vmi.Name,
		Namespace: vmi.Namespace,
		Labels: map[string]string{
			v1.AppLabel: "virt-launcher",
		},
		OwnerReferences: []metav1.OwnerReference{
			{
				APIVersion: v1.VirtualMachineInstanceGroupVersionKind.GroupVersion().String(),
				Kind:       v1.VirtualMachineInstanceGroupVersionKind.Kind,
				Name:       vmi.Name,
				UID:        vmi.UID,
			},
		},
		Spec: k8sv1.PodSpec{
			Containers: []k8sv1.Container{
				{
					Name:  "compute",
					Image: "virt-launcher:latest",
				},
			},
		},
	}
}

func newVirtLauncherPodWithVolumeMounts(vmi *v1.VirtualMachineInstance) *k8sv1.Pod {
	pod := newVirtLauncherPod(vmi)

	// Add the virtiofs socket volume
	pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
		Name:     virtiofs.VirtioFSContainers,
		EmptyDir: &k8sv1.EmptyDirVolumeSource{},
	})

	// Add the token volume that would be injected by an external mutator
	pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
		Name:      "aws-iam-token",
		Projected: &k8sv1.ProjectedVolumeSource{},
	})

	// Add volume mount to compute container
	pod.Spec.Containers[0].VolumeMounts = []k8sv1.VolumeMount{
		{
			Name:      virtiofs.VirtioFSContainers,
			MountPath: virtiofs.VirtioFSContainersMountBaseDir,
		},
		{
			Name:      "aws-iam-token",
			MountPath: "/var/run/secrets/token",
			ReadOnly:  true,
		},
	}

	return pod
}

func newVirtLauncherPodWithProjectedSAToken(vmi *v1.VirtualMachineInstance) *k8sv1.Pod {
	pod := newVirtLauncherPod(vmi)

	pod.Spec.Volumes = append(pod.Spec.Volumes,
		k8sv1.Volume{
			Name:     virtiofs.VirtioFSContainers,
			EmptyDir: &k8sv1.EmptyDirVolumeSource{},
		},
		k8sv1.Volume{
			Name: "aws-iam-token",
			Projected: &k8sv1.ProjectedVolumeSource{
				Sources: []k8sv1.VolumeProjection{
					{ServiceAccountToken: &k8sv1.ServiceAccountTokenProjection{
						Audience:          "sts.amazonaws.com",
						ExpirationSeconds: new(int64(3600)),
						Path:              "token",
					}},
				},
			},
		},
	)

	pod.Spec.Containers[0].VolumeMounts = []k8sv1.VolumeMount{
		{
			Name:      virtiofs.VirtioFSContainers,
			MountPath: virtiofs.VirtioFSContainersMountBaseDir,
		},
		{
			Name:      "aws-iam-token",
			MountPath: "/var/run/secrets/token",
			ReadOnly:  true,
		},
	}

	return pod
}

func newVirtLauncherPodWithProjectedNoSAToken(vmi *v1.VirtualMachineInstance) *k8sv1.Pod {
	pod := newVirtLauncherPod(vmi)

	pod.Spec.Volumes = append(pod.Spec.Volumes,
		k8sv1.Volume{
			Name:     virtiofs.VirtioFSContainers,
			EmptyDir: &k8sv1.EmptyDirVolumeSource{},
		},
		k8sv1.Volume{
			Name: "config-projected",
			Projected: &k8sv1.ProjectedVolumeSource{
				Sources: []k8sv1.VolumeProjection{
					{ConfigMap: &k8sv1.ConfigMapProjection{
						Name: "my-config",
					}},
				},
			},
		},
	)

	pod.Spec.Containers[0].VolumeMounts = []k8sv1.VolumeMount{
		{
			Name:      virtiofs.VirtioFSContainers,
			MountPath: virtiofs.VirtioFSContainersMountBaseDir,
		},
		{
			Name:      "config-projected",
			MountPath: "/var/run/secrets/token",
			ReadOnly:  true,
		},
	}

	return pod
}
