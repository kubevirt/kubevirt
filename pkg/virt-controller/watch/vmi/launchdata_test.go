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

package vmi

import (
	"encoding/base64"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	virtv1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/testutils"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
)

var _ = Describe("LaunchData resolution", func() {
	const (
		namespace     = "default"
		vmName        = "my-cvm"
		launchDataRef = "my-cvm-launchdata"
		// vmUID is the UID of the VM that owns the VMI under test.
		vmUID types.UID = "6f1c2a3e-8b4d-4e5f-9a0b-1c2d3e4f5a6b"
		// recreatedVMUID is the UID of a different VM that had the same name,
		// i.e. one that was deleted and recreated.
		recreatedVMUID types.UID = "2b7e9d41-0c3f-4a6e-b8d2-5f1a7c9e3d0b"
	)

	vmOwnerRef := func(uid types.UID) metav1.OwnerReference {
		return metav1.OwnerReference{
			Kind:       virtv1.VirtualMachineGroupVersionKind.Kind,
			APIVersion: virtv1.VirtualMachineGroupVersionKind.GroupVersion().String(),
			Name:       vmName,
			UID:        uid,
			Controller: pointer.P(true),
		}
	}

	var (
		config            *virtconfig.ClusterConfig
		kvStore           cache.Store
		launchDataIndexer cache.Indexer
	)

	mrConfigId := base64.StdEncoding.EncodeToString(make([]byte, 48))
	hostData := base64.StdEncoding.EncodeToString(make([]byte, 32))

	setFeatureGate := func(enabled bool) {
		kv := &virtv1.KubeVirt{
			Spec: virtv1.KubeVirtSpec{
				Configuration: virtv1.KubeVirtConfiguration{
					DeveloperConfiguration: &virtv1.DeveloperConfiguration{},
				},
			},
		}
		if enabled {
			kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{featuregate.InjectLaunchData}
		} else {
			kv.Spec.Configuration.DeveloperConfiguration.DisabledFeatureGates = []string{featuregate.InjectLaunchData}
		}
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)
	}

	// newVMI builds a VMI owned by the VirtualMachine vmName with UID vmUID, as
	// the VEP requires for a VMI that references a LaunchData.
	newVMI := func(launchSecurity *virtv1.LaunchSecurity) *virtv1.VirtualMachineInstance {
		return &virtv1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:            vmName,
				Namespace:       namespace,
				OwnerReferences: []metav1.OwnerReference{vmOwnerRef(vmUID)},
			},
			Spec: virtv1.VirtualMachineInstanceSpec{
				Domain: virtv1.DomainSpec{LaunchSecurity: launchSecurity},
			},
		}
	}

	newTDXVMI := func() *virtv1.VirtualMachineInstance {
		return newVMI(&virtv1.LaunchSecurity{
			LaunchDataRef: launchDataRef,
			TDX:           &virtv1.TDX{},
		})
	}

	newSNPVMI := func() *virtv1.VirtualMachineInstance {
		return newVMI(&virtv1.LaunchSecurity{
			LaunchDataRef: launchDataRef,
			SNP:           &virtv1.SEVSNP{},
		})
	}

	// newLaunchData builds a LaunchData owned by the same VM as newVMI.
	newLaunchData := func(initData virtv1.InitDataSpec) *virtv1.LaunchData {
		return &virtv1.LaunchData{
			ObjectMeta: metav1.ObjectMeta{
				Name:            launchDataRef,
				Namespace:       namespace,
				OwnerReferences: []metav1.OwnerReference{vmOwnerRef(vmUID)},
			},
			Spec: virtv1.LaunchDataSpec{InitData: initData},
		}
	}

	addLaunchData := func(launchData *virtv1.LaunchData) {
		ExpectWithOffset(1, launchDataIndexer.Add(launchData)).To(Succeed())
	}

	resolve := func(vmi *virtv1.VirtualMachineInstance) launchDataResolution {
		c := &Controller{clusterConfig: config, launchDataIndexer: launchDataIndexer}
		return c.resolveLaunchData(vmi)
	}

	BeforeEach(func() {
		config, _, kvStore = testutils.NewFakeClusterConfigUsingKVConfig(&virtv1.KubeVirtConfiguration{})
		setFeatureGate(true)
		launchDataIndexer = cache.NewIndexer(cache.DeletionHandlingMetaNamespaceKeyFunc, cache.Indexers{})
	})

	It("should not require a LaunchData when the VMI does not reference one", func() {
		resolution := resolve(newVMI(&virtv1.LaunchSecurity{TDX: &virtv1.TDX{}}))

		Expect(resolution.state).To(Equal(launchDataNotRequired))
		Expect(resolution.canCreatePod()).To(BeTrue())
		Expect(resolution.launchData).To(BeNil())
	})

	It("should block pod creation while the referenced LaunchData does not exist", func() {
		resolution := resolve(newTDXVMI())

		Expect(resolution.state).To(Equal(launchDataNotFound))
		Expect(resolution.canCreatePod()).To(BeFalse())
	})

	It("should allow pod creation once the LaunchData exists and matches", func() {
		addLaunchData(newLaunchData(virtv1.InitDataSpec{
			MRConfigId: mrConfigId,
			OEMStrings: []string{"kbs:///default/uuid/root"},
		}))

		resolution := resolve(newTDXVMI())

		Expect(resolution.state).To(Equal(launchDataReady))
		Expect(resolution.canCreatePod()).To(BeTrue())
		Expect(resolution.launchData).ToNot(BeNil())
	})

	It("should block pod creation when the LaunchData belongs to a deleted VM with the same name", func() {
		// The LaunchData was provisioned for a VM that was deleted and
		// recreated with the same name: the name matches, the UID does not.
		launchData := newLaunchData(virtv1.InitDataSpec{
			MRConfigId: mrConfigId,
			OEMStrings: []string{"kbs:///default/uuid/root"},
		})
		launchData.OwnerReferences = []metav1.OwnerReference{vmOwnerRef(recreatedVMUID)}
		addLaunchData(launchData)

		resolution := resolve(newTDXVMI())

		Expect(resolution.state).To(Equal(launchDataInvalid))
		Expect(resolution.canCreatePod()).To(BeFalse())
		Expect(resolution.message).To(ContainSubstring("not by the VMI's owning VirtualMachine"))
	})

	DescribeTable("should block pod creation when the LaunchData is not owned by a VirtualMachine",
		func(ownerReferences []metav1.OwnerReference) {
			launchData := newLaunchData(virtv1.InitDataSpec{
				MRConfigId: mrConfigId,
				OEMStrings: []string{"kbs:///default/uuid/root"},
			})
			launchData.OwnerReferences = ownerReferences
			addLaunchData(launchData)

			resolution := resolve(newTDXVMI())

			Expect(resolution.state).To(Equal(launchDataInvalid))
			Expect(resolution.canCreatePod()).To(BeFalse())
			Expect(resolution.message).To(ContainSubstring("is not owned by a VirtualMachine"))
		},
		Entry("without ownerReferences", nil),
		Entry("when the reference to the VM is not the controller one", func() []metav1.OwnerReference {
			ref := vmOwnerRef(vmUID)
			ref.Controller = nil
			return []metav1.OwnerReference{ref}
		}()),
		Entry("when the controller reference is not a VirtualMachine", func() []metav1.OwnerReference {
			ref := vmOwnerRef(vmUID)
			ref.Kind = virtv1.VirtualMachineInstanceGroupVersionKind.Kind
			return []metav1.OwnerReference{ref}
		}()),
	)

	It("should block pod creation when the VMI has no owning VirtualMachine", func() {
		addLaunchData(newLaunchData(virtv1.InitDataSpec{
			MRConfigId: mrConfigId,
			OEMStrings: []string{"kbs:///default/uuid/root"},
		}))

		vmi := newTDXVMI()
		vmi.OwnerReferences = nil

		resolution := resolve(vmi)

		Expect(resolution.state).To(Equal(launchDataInvalid))
		Expect(resolution.canCreatePod()).To(BeFalse())
	})

	It("should block pod creation when a TDX VMI only has hostData", func() {
		addLaunchData(newLaunchData(virtv1.InitDataSpec{
			HostData:   hostData,
			OEMStrings: []string{"kbs:///default/uuid/root"},
		}))

		resolution := resolve(newTDXVMI())

		Expect(resolution.state).To(Equal(launchDataInvalid))
		Expect(resolution.canCreatePod()).To(BeFalse())
		Expect(resolution.message).To(ContainSubstring("does not set initData mrConfigId"))
	})

	It("should block pod creation when a SEV-SNP VMI only has mrConfigId", func() {
		addLaunchData(newLaunchData(virtv1.InitDataSpec{
			MRConfigId: mrConfigId,
			OEMStrings: []string{"kbs:///default/uuid/root"},
		}))

		resolution := resolve(newSNPVMI())

		Expect(resolution.state).To(Equal(launchDataInvalid))
		Expect(resolution.canCreatePod()).To(BeFalse())
		Expect(resolution.message).To(ContainSubstring("does not set initData hostData"))
	})

	It("should allow pod creation for a SEV-SNP VMI carrying hostData", func() {
		addLaunchData(newLaunchData(virtv1.InitDataSpec{
			HostData:   hostData,
			OEMStrings: []string{"kbs:///default/uuid/root"},
		}))

		Expect(resolve(newSNPVMI()).state).To(Equal(launchDataReady))
	})

	It("should block pod creation when the feature gate is disabled", func() {
		setFeatureGate(false)
		addLaunchData(newLaunchData(virtv1.InitDataSpec{
			MRConfigId: mrConfigId,
			OEMStrings: []string{"kbs:///default/uuid/root"},
		}))

		resolution := resolve(newTDXVMI())

		Expect(resolution.canCreatePod()).To(BeFalse())
		Expect(resolution.message).To(ContainSubstring("InjectLaunchData"))
	})

	Context("env var injection", func() {
		var pod *k8sv1.Pod

		BeforeEach(func() {
			pod = &k8sv1.Pod{Spec: k8sv1.PodSpec{Containers: []k8sv1.Container{{Name: "compute"}}}}
		})

		It("should place the TDX digest and OEM strings on the compute container", func() {
			injectLaunchDataEnvVars(pod, newLaunchData(virtv1.InitDataSpec{
				MRConfigId: mrConfigId,
				OEMStrings: []string{"kbs:///default/uuid/root"},
			}))

			Expect(pod.Spec.Containers[0].Env).To(ContainElements(
				k8sv1.EnvVar{Name: virtv1.LaunchDataMRConfigIdEnvVar, Value: mrConfigId},
				k8sv1.EnvVar{Name: virtv1.LaunchDataOEMStringsEnvVar, Value: `["kbs:///default/uuid/root"]`},
			))
			Expect(pod.Spec.Containers[0].Env).ToNot(ContainElement(
				HaveField("Name", virtv1.LaunchDataHostDataEnvVar)))
		})

		It("should place the SEV-SNP digest on the compute container", func() {
			injectLaunchDataEnvVars(pod, newLaunchData(virtv1.InitDataSpec{
				HostData:   hostData,
				OEMStrings: []string{"kbs:///default/uuid/root"},
			}))

			Expect(pod.Spec.Containers[0].Env).To(ContainElement(
				k8sv1.EnvVar{Name: virtv1.LaunchDataHostDataEnvVar, Value: hostData}))
		})

		It("should leave the pod untouched when there is no LaunchData", func() {
			injectLaunchDataEnvVars(pod, nil)

			Expect(pod.Spec.Containers[0].Env).To(BeEmpty())
		})
	})

	Context("LaunchDataReady condition", func() {
		It("should not be set on a VMI that does not reference a LaunchData", func() {
			vmi := newVMI(&virtv1.LaunchSecurity{TDX: &virtv1.TDX{}})

			updateLaunchDataCondition(vmi, launchDataResolution{state: launchDataNotRequired})

			Expect(vmi.Status.Conditions).To(BeEmpty())
		})

		It("should report False with LaunchDataNotFound while the CR is missing", func() {
			vmi := newTDXVMI()

			updateLaunchDataCondition(vmi, resolve(vmi))

			Expect(vmi.Status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", virtv1.VirtualMachineInstanceLaunchDataReady),
				HaveField("Status", k8sv1.ConditionFalse),
				HaveField("Reason", virtv1.VirtualMachineInstanceReasonLaunchDataNotFound),
			)))
		})

		It("should report False with LaunchDataInvalid when the owner UID does not match", func() {
			launchData := newLaunchData(virtv1.InitDataSpec{
				MRConfigId: mrConfigId,
				OEMStrings: []string{"kbs:///default/uuid/root"},
			})
			launchData.OwnerReferences = []metav1.OwnerReference{vmOwnerRef(recreatedVMUID)}
			addLaunchData(launchData)

			vmi := newTDXVMI()
			updateLaunchDataCondition(vmi, resolve(vmi))

			Expect(vmi.Status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", virtv1.VirtualMachineInstanceLaunchDataReady),
				HaveField("Status", k8sv1.ConditionFalse),
				HaveField("Reason", virtv1.VirtualMachineInstanceReasonLaunchDataInvalid),
			)))
		})

		It("should report True once the LaunchData is usable", func() {
			addLaunchData(newLaunchData(virtv1.InitDataSpec{
				MRConfigId: mrConfigId,
				OEMStrings: []string{"kbs:///default/uuid/root"},
			}))

			vmi := newTDXVMI()
			updateLaunchDataCondition(vmi, resolve(vmi))

			Expect(vmi.Status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", virtv1.VirtualMachineInstanceLaunchDataReady),
				HaveField("Status", k8sv1.ConditionTrue),
				HaveField("Reason", virtv1.VirtualMachineInstanceReasonLaunchDataReady),
			)))
		})
	})
})
