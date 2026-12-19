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
 */

package compute_test

import (
	"context"
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/tests/integration/framework"
)

type specValidationEmbedding struct {
	name     string
	resource schema.GroupVersionResource
	kind     string
	path     []string
}

type specValidationCause struct {
	field   string
	message string
}

type specValidationCase struct {
	name      string
	configure func(*v1.VirtualMachineInstanceSpec)
	causes    []specValidationCause
}

// This corpus is intentionally established against unchanged production
// admission. Keep it unchanged when core and backend validation are separated.
var _ = Describe("VMI spec validation baseline", Ordered, ContinueOnFailure, func() {
	var (
		f  *framework.Framework
		ns string
	)
	BeforeAll(func(ctx SpecContext) {
		f = framework.New(framework.WithVMIWebhooks(), framework.WithTemplateWebhooks())
		f.Start(context.Background())
		ns = f.CreateNamespace(ctx)
	})

	for _, embedding := range []specValidationEmbedding{
		{
			name: "VMI", resource: schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"},
			kind: "VirtualMachineInstance", path: []string{"spec"},
		},
		{
			name: "VM", resource: schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"},
			kind: "VirtualMachine", path: []string{"spec", "template", "spec"},
		},
		{
			name:     "replica set",
			resource: schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstancereplicasets"},
			kind:     "VirtualMachineInstanceReplicaSet", path: []string{"spec", "template", "spec"},
		},
		{
			name: "pool", resource: schema.GroupVersionResource{Group: "pool.kubevirt.io", Version: "v1beta1", Resource: "virtualmachinepools"},
			kind: "VirtualMachinePool", path: []string{"spec", "virtualMachineTemplate", "spec", "template", "spec"},
		},
	} {
		Context(embedding.name, Ordered, func() {
			BeforeAll(func(ctx SpecContext) {
				if embedding.kind == "VirtualMachineInstance" {
					return
				}
				_, err := f.VirtClient().DynamicClient().Resource(embedding.resource).Namespace(ns).Create(ctx,
					validationSpecObject(embedding, ns, "validation-baseline", validationBaseSpec()), metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred(), "the persisted UPDATE baseline must pass production admission")
			})

			for _, tc := range validationSpecCases() {
				It(tc.name, func(ctx SpecContext) {
					spec := validationBaseSpec()
					if tc.configure != nil {
						tc.configure(spec)
					}
					client := f.VirtClient().DynamicClient().Resource(embedding.resource).Namespace(ns)
					candidate := validationSpecObject(embedding, ns, "validation-probe", spec)
					By("checking CREATE through the production admission chain")
					_, err := client.Create(ctx, candidate, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
					expectSpecValidation(err, embedding, tc.causes)

					// Regular users cannot change VMI specs. VM and template updates
					// reach spec validation and therefore exercise the same rule corpus.
					if embedding.kind != "VirtualMachineInstance" {
						By("checking UPDATE through the production admission chain")
						specMap := validationSpecMap(spec)
						patch := map[string]any{}
						Expect(unstructured.SetNestedMap(patch, specMap, embedding.path...)).To(Succeed())
						payload, err := json.Marshal(patch)
						Expect(err).NotTo(HaveOccurred())
						_, err = client.Patch(ctx, "validation-baseline", types.MergePatchType, payload,
							metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
						expectSpecValidation(err, embedding, tc.causes)
					}
				})
			}
		})
	}
})

func validationBaseSpec() *v1.VirtualMachineInstanceSpec {
	vmi := libvmi.New(libvmi.WithMemoryRequest("128Mi"), libvmi.WithArchitecture("amd64"))
	vmi.Spec.Domain.Machine = &v1.Machine{Type: "q35"}
	vmi.Spec.Domain.CPU = &v1.CPU{Cores: 1, Sockets: 1, Threads: 1}
	return &vmi.Spec
}

func validationSpecObject(
	embedding specValidationEmbedding, ns, name string, spec *v1.VirtualMachineInstanceSpec,
) *unstructured.Unstructured {
	GinkgoHelper()
	specMap := validationSpecMap(spec)
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": embedding.resource.GroupVersion().String(), "kind": embedding.kind,
		"metadata": map[string]any{"name": name, "namespace": ns},
	}}
	Expect(unstructured.SetNestedMap(object.Object, specMap, embedding.path...)).To(Succeed())
	switch embedding.kind {
	case "VirtualMachine":
		Expect(unstructured.SetNestedField(object.Object, "Halted", "spec", "runStrategy")).To(Succeed())
	case "VirtualMachineInstanceReplicaSet", "VirtualMachinePool":
		Expect(unstructured.SetNestedMap(object.Object, map[string]any{}, "spec", "selector")).To(Succeed())
		Expect(unstructured.SetNestedField(object.Object, int64(0), "spec", "replicas")).To(Succeed())
		if embedding.kind == "VirtualMachinePool" {
			Expect(unstructured.SetNestedField(object.Object, "Halted", "spec", "virtualMachineTemplate", "spec", "runStrategy")).To(Succeed())
		}
	}
	return object
}

// Round-trip through JSON to normalize unsigned fields (including CPU topology)
// before passing them to unstructured helpers, whose deep copy rejects uint64.
func validationSpecMap(spec *v1.VirtualMachineInstanceSpec) map[string]any {
	GinkgoHelper()
	payload, err := json.Marshal(spec)
	Expect(err).NotTo(HaveOccurred())
	var object map[string]any
	Expect(json.Unmarshal(payload, &object)).To(Succeed())
	return object
}

func expectSpecValidation(err error, embedding specValidationEmbedding, expected []specValidationCause) {
	GinkgoHelper()
	if len(expected) == 0 {
		Expect(err).NotTo(HaveOccurred())
		return
	}
	Expect(err).To(MatchError(errors.IsInvalid, "IsInvalid"))
	status, ok := err.(errors.APIStatus)
	Expect(ok).To(BeTrue(), "admission must return a structured API error")
	Expect(status.Status().Details).NotTo(BeNil())
	causes := status.Status().Details.Causes
	Expect(causes).To(HaveLen(len(expected)), "each fixture must fail only for its intended validation rules")
	for idx, cause := range expected {
		Expect(causes[idx].Field).To(Equal(strings.Join(embedding.path, ".") + "." + cause.field))
		Expect(causes[idx].Message).To(ContainSubstring(cause.message))
	}
}

func validationSpecCases() []specValidationCase {
	cases := []specValidationCase{
		{name: "accepts the supported baseline"},
		{
			name: "rejects a core-invalid hostname", configure: func(spec *v1.VirtualMachineInstanceSpec) { spec.Hostname = "INVALID_HOST" },
			causes: []specValidationCause{{"hostname", "DNS_LABEL"}},
		},
		{
			name: "rejects an unsupported machine", configure: func(spec *v1.VirtualMachineInstanceSpec) {
				spec.Domain.Machine.Type = "alternative-vmm"
			},
			causes: []specValidationCause{{"domain.machine.type", "is not supported"}},
		},
		{name: "rejects an unsupported CPU feature policy", configure: func(spec *v1.VirtualMachineInstanceSpec) {
			spec.Domain.CPU.Features = []v1.CPUFeature{{Name: "aes", Policy: "custom-policy"}}
		}, causes: []specValidationCause{{"domain.cpu.features[0].policy", "not supported"}}},
		{name: "rejects emulator isolation without dedicated CPUs", configure: func(spec *v1.VirtualMachineInstanceSpec) {
			spec.Domain.CPU.IsolateEmulatorThread = true
		}, causes: []specValidationCause{{"domain.cpu.isolateEmulatorThread", "DedicatedCPUPlacement"}}},
		{name: "accepts emulator isolation with dedicated CPUs", configure: func(spec *v1.VirtualMachineInstanceSpec) {
			spec.Domain.CPU.IsolateEmulatorThread = true
			spec.Domain.CPU.DedicatedCPUPlacement = true
			spec.Domain.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("1")
			spec.Domain.Resources.Limits = corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("128Mi"),
			}
		}},
		{name: "rejects an unsupported input bus", configure: func(spec *v1.VirtualMachineInstanceSpec) {
			spec.Domain.Devices.Inputs = []v1.Input{{Name: "tablet", Type: v1.InputTypeTablet, Bus: "custom-bus"}}
		}, causes: []specValidationCause{{"domain.devices.inputs[0].bus", "virtio or usb"}}},
		{name: "rejects an unsupported input type", configure: func(spec *v1.VirtualMachineInstanceSpec) {
			spec.Domain.Devices.Inputs = []v1.Input{{Name: "keyboard", Type: "keyboard", Bus: v1.InputBusUSB}}
		}, causes: []specValidationCause{{"domain.devices.inputs[0].type", "tablet type"}}},
		{name: "accepts one RAMFB display", configure: func(spec *v1.VirtualMachineInstanceSpec) {
			spec.Domain.Devices.GPUs = validationRAMFBGPUs(1)
		}},
		{
			name: "rejects two RAMFB displays", configure: func(spec *v1.VirtualMachineInstanceSpec) {
				spec.Domain.Devices.GPUs = validationRAMFBGPUs(2)
			},
			causes: []specValidationCause{{"GPUs", "multiple displays with ramfb"}},
		},
		{name: "accepts two displays with the second RAMFB disabled", configure: func(spec *v1.VirtualMachineInstanceSpec) {
			spec.Domain.Devices.GPUs = validationRAMFBGPUs(2)
			spec.Domain.Devices.GPUs[1].VirtualGPUOptions.Display.RamFB = &v1.FeatureState{Enabled: new(false)}
		}},
		{
			name: "rejects an unsupported I/O thread policy", configure: func(spec *v1.VirtualMachineInstanceSpec) {
				spec.Domain.IOThreadsPolicy = new(v1.IOThreadsPolicy("custom-policy"))
			},
			causes: []specValidationCause{{"domain.ioThreadsPolicy", "Invalid IOThreadsPolicy"}},
		},
		{
			name: "rejects a supplemental pool without a count", configure: func(spec *v1.VirtualMachineInstanceSpec) {
				spec.Domain.IOThreadsPolicy = new(v1.IOThreadsPolicySupplementalPool)
			},
			causes: []specValidationCause{{"domain.ioThreads.count", "set and positive"}},
		},
		{name: "rejects a supplemental pool with zero threads", configure: func(spec *v1.VirtualMachineInstanceSpec) {
			spec.Domain.IOThreadsPolicy = new(v1.IOThreadsPolicySupplementalPool)
			spec.Domain.IOThreads = &v1.DiskIOThreads{SupplementalPoolThreadCount: new(uint32(0))}
		}, causes: []specValidationCause{{"domain.ioThreads.count", "set and positive"}}},
		{name: "accepts a supplemental pool with a positive thread count", configure: func(spec *v1.VirtualMachineInstanceSpec) {
			spec.Domain.IOThreadsPolicy = new(v1.IOThreadsPolicySupplementalPool)
			spec.Domain.IOThreads = &v1.DiskIOThreads{SupplementalPoolThreadCount: new(uint32(1))}
		}},
		{
			name: "rejects an unsupported sound model", configure: func(spec *v1.VirtualMachineInstanceSpec) {
				spec.Domain.Devices.Sound = &v1.SoundDevice{Name: "sound", Model: "custom-model"}
			},
			causes: []specValidationCause{{"Sound", "type is not supported"}},
		},
		{
			name: "rejects a sound device without a name", configure: func(spec *v1.VirtualMachineInstanceSpec) {
				spec.Domain.Devices.Sound = &v1.SoundDevice{Model: "ich9"}
			},
			causes: []specValidationCause{{"Sound", "requires a name"}},
		},
		{name: "preserves core/backend error ordering including mixed sound checks", configure: func(spec *v1.VirtualMachineInstanceSpec) {
			spec.Hostname = "INVALID_HOST"
			spec.Domain.Machine.Type = "alternative-vmm"
			spec.Domain.CPU.Features = []v1.CPUFeature{{Name: "aes", Policy: "custom-policy"}}
			spec.Domain.Devices.Sound = &v1.SoundDevice{Model: "custom-model"}
		}, causes: []specValidationCause{
			{"hostname", "DNS_LABEL"},
			{"domain.machine.type", "is not supported"},
			{"domain.cpu.features[0].policy", "not supported"},
			{"Sound", "type is not supported"},
			{"Sound", "requires a name"},
		}},
	}
	return append(cases, validationAcceptedSpecCases()...)
}

func validationAcceptedSpecCases() []specValidationCase {
	var cases []specValidationCase
	for _, policy := range []string{"", "force", "require", "optional", "disable", "forbid"} {
		cases = append(cases, specValidationCase{
			name: "accepts CPU feature policy " + policy,
			configure: func(spec *v1.VirtualMachineInstanceSpec) {
				spec.Domain.CPU.Features = []v1.CPUFeature{{Name: "aes", Policy: policy}}
			},
		})
	}
	for _, bus := range []v1.InputBus{"", v1.InputBusUSB, v1.InputBusVirtio} {
		cases = append(cases, specValidationCase{
			name: "accepts tablet input bus " + string(bus),
			configure: func(spec *v1.VirtualMachineInstanceSpec) {
				spec.Domain.Devices.Inputs = []v1.Input{{Name: "tablet", Type: v1.InputTypeTablet, Bus: bus}}
			},
		})
	}
	for _, policy := range []v1.IOThreadsPolicy{v1.IOThreadsPolicyShared, v1.IOThreadsPolicyAuto} {
		cases = append(cases, specValidationCase{
			name:      "accepts I/O thread policy " + string(policy),
			configure: func(spec *v1.VirtualMachineInstanceSpec) { spec.Domain.IOThreadsPolicy = new(policy) },
		})
	}
	for _, model := range []string{"", "ich9", "ac97"} {
		cases = append(cases, specValidationCase{name: "accepts sound model " + model, configure: func(spec *v1.VirtualMachineInstanceSpec) {
			spec.Domain.Devices.Sound = &v1.SoundDevice{Name: "sound", Model: model}
		}})
	}
	return cases
}

func validationRAMFBGPUs(count int) []v1.GPU {
	devices := []v1.GPU{{Name: "gpu0", DeviceName: "example.com/gpu0", VirtualGPUOptions: &v1.VGPUOptions{Display: &v1.VGPUDisplayOptions{}}}}
	if count > 1 {
		devices = append(devices, v1.GPU{
			Name: "gpu1", DeviceName: "example.com/gpu1",
			VirtualGPUOptions: &v1.VGPUOptions{Display: &v1.VGPUDisplayOptions{}},
		})
	}
	return devices
}
