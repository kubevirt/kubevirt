package storage_test

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"kubevirt.io/kubevirt/pkg/libvmi"
)

type containerPathEmbedding struct {
	resource schema.GroupVersionResource
	kind     string
	// specPath locates the embedded VMI spec, including its volumes list.
	specPath []string
}

// Exercise the generated production CRDs through the API server. No KubeVirt
// webhook runs in this suite, so an error must come from schema/CEL validation.
// Keep the request corpus when the read-only restriction moves into stack
// admission: path safety remains core, while readOnly is backend-specific.
var _ = Describe("ContainerPathVolumeSource admission", func() {
	DescribeTable("should preserve CREATE and UPDATE validation in every embedding",
		func(ctx SpecContext, embedding containerPathEmbedding) {
			ns := f.CreateNamespace(ctx)
			client := f.VirtClient().DynamicClient().Resource(embedding.resource).Namespace(ns)
			valid := containerPathObject(embedding, ns, "/data", new(true))
			_, err := client.Create(ctx, valid, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred(), "baseline resource must be valid")

			cases := []struct {
				name     string
				path     string
				readOnly *bool
				message  string
			}{
				{name: "explicit read-only", path: "/data", readOnly: new(true)},
				{name: "omitted readOnly", path: "/data"},
				{name: "write access", path: "/data", readOnly: new(false), message: "readOnly must be true"},
				{name: "relative path", path: "data", readOnly: new(true), message: "path must be absolute"},
				{name: "parent traversal", path: "/data/../etc", readOnly: new(true), message: "path must not contain '..'"},
			}
			for _, tc := range cases {
				By("checking CREATE with " + tc.name)
				candidate := containerPathObject(embedding, ns, tc.path, tc.readOnly)
				candidate.SetName("create-probe")
				created, createErr := client.Create(ctx, candidate, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
				expectContainerPathAdmission(created, createErr, embedding, tc.message)

				By("checking UPDATE with " + tc.name)
				// A merge patch exercises UPDATE admission without racing controller
				// writes to the resource version of the persisted baseline object.
				volumes, found, err := unstructured.NestedSlice(candidate.Object, append(embedding.specPath, "volumes")...)
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())
				patch := map[string]any{}
				Expect(unstructured.SetNestedSlice(patch, volumes, append(embedding.specPath, "volumes")...)).To(Succeed())
				payload, err := json.Marshal(patch)
				Expect(err).NotTo(HaveOccurred())
				updated, updateErr := client.Patch(ctx, valid.GetName(), types.MergePatchType, payload,
					metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
				expectContainerPathAdmission(updated, updateErr, embedding, tc.message)
			}
		},
		Entry("VMI", containerPathEmbedding{
			resource: schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"},
			kind:     "VirtualMachineInstance", specPath: []string{"spec"},
		}),
		Entry("VM template", containerPathEmbedding{
			resource: schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"},
			kind:     "VirtualMachine", specPath: []string{"spec", "template", "spec"},
		}),
		Entry("replica-set template", containerPathEmbedding{
			resource: schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstancereplicasets"},
			kind:     "VirtualMachineInstanceReplicaSet", specPath: []string{"spec", "template", "spec"},
		}),
		Entry("pool template", containerPathEmbedding{
			resource: schema.GroupVersionResource{Group: "pool.kubevirt.io", Version: "v1beta1", Resource: "virtualmachinepools"},
			kind:     "VirtualMachinePool", specPath: []string{"spec", "virtualMachineTemplate", "spec", "template", "spec"},
		}),
		Entry("snapshot-content source", containerPathEmbedding{
			resource: schema.GroupVersionResource{Group: "snapshot.kubevirt.io", Version: "v1beta1", Resource: "virtualmachinesnapshotcontents"},
			kind:     "VirtualMachineSnapshotContent", specPath: []string{"spec", "source", "virtualMachine", "spec", "template", "spec"},
		}),
	)
})

func containerPathObject(embedding containerPathEmbedding, ns, path string, readOnly *bool) *unstructured.Unstructured {
	GinkgoHelper()
	vmi := libvmi.New(libvmi.WithMemoryRequest("128Mi"), libvmi.WithFilesystemContainerPath("share", path))
	vmi.Spec.Volumes[0].ContainerPath.ReadOnly = readOnly
	spec, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&vmi.Spec)
	Expect(err).NotTo(HaveOccurred())
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": embedding.resource.GroupVersion().String(),
		"kind":       embedding.kind,
		"metadata":   map[string]any{"name": "containerpath-validation", "namespace": ns},
	}}
	Expect(unstructured.SetNestedMap(object.Object, spec, embedding.specPath...)).To(Succeed())
	if embedding.kind == "VirtualMachineInstanceReplicaSet" || embedding.kind == "VirtualMachinePool" {
		Expect(unstructured.SetNestedMap(object.Object, map[string]any{}, "spec", "selector")).To(Succeed())
		Expect(unstructured.SetNestedField(object.Object, int64(0), "spec", "replicas")).To(Succeed())
	}
	// Prevent the VM controller from starting the baseline VM. Other embedded
	// resources have no active controllers in this framework.
	if embedding.kind == "VirtualMachine" {
		Expect(unstructured.SetNestedField(object.Object, "Halted", "spec", "runStrategy")).To(Succeed())
	}
	return object
}

func expectContainerPathAdmission(object *unstructured.Unstructured, err error, embedding containerPathEmbedding, message string) {
	GinkgoHelper()
	if message != "" {
		Expect(err).To(MatchError(errors.IsInvalid, "IsInvalid"))
		Expect(err).To(MatchError(ContainSubstring(message)))
		return
	}
	Expect(err).NotTo(HaveOccurred())
	volumes, found, err := unstructured.NestedSlice(object.Object, append(embedding.specPath, "volumes")...)
	Expect(err).NotTo(HaveOccurred())
	Expect(found).To(BeTrue())
	Expect(volumes).To(HaveLen(1))
	containerPath, found, err := unstructured.NestedMap(volumes[0].(map[string]any), "containerPath")
	Expect(err).NotTo(HaveOccurred())
	Expect(found).To(BeTrue())
	// The generated CRD defaults omission to true independently of webhooks.
	Expect(containerPath).To(HaveKeyWithValue("readOnly", true))
}
