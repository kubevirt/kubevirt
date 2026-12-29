/*
This file is part of the KubeVirt project

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

Copyright The KubeVirt Authors.
*/

package framework

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"
	poolv1 "kubevirt.io/api/pool/v1beta1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/virt-api/webhooks"
	validatingwebhook "kubevirt.io/kubevirt/pkg/virt-api/webhooks/validating-webhook"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components"
)

// WithTemplateWebhooks enables production replica-set and pool validation.
// Their embedded templates are not defaulted by a VM or VMI mutating webhook.
func WithTemplateWebhooks() Option {
	return func(f *Framework) { f.templateWebhooksEnabled = true }
}

// WithVMStatusWebhook enables the production VM/status validator, including
// volume-request validation. Replica-set and migration status are not registered.
func WithVMStatusWebhook() Option {
	return func(f *Framework) { f.vmStatusWebhookEnabled = true }
}

func (f *Framework) registerAdditionalWebhooks(mux *http.ServeMux, config *virtconfig.ClusterConfig, informers *webhooks.Informers) {
	if f.templateWebhooksEnabled {
		mux.HandleFunc(components.VMIRSValidatePath, func(w http.ResponseWriter, r *http.Request) {
			validatingwebhook.ServeVMIRS(w, r, config)
		})
		mux.HandleFunc(components.VMPoolValidatePath, func(w http.ResponseWriter, r *http.Request) {
			validatingwebhook.ServeVMPool(w, r, config, nil)
		})
	}
	if f.vmStatusWebhookEnabled {
		mux.HandleFunc(components.StatusValidatePath, func(w http.ResponseWriter, r *http.Request) {
			validatingwebhook.ServeStatusValidation(w, r, config, f.virtClient, informers, nil)
		})
	}
}

func (f *Framework) waitForTemplateWebhookAdmission(ctx context.Context) {
	GinkgoHelper()
	vmi := libvmi.New(libvmi.WithMemoryRequest("128Mi"))
	vm := libvmi.NewVirtualMachine(vmi)
	replicaSet := &v1.VirtualMachineInstanceReplicaSet{
		Name: vmi.Name,
		Spec: v1.VirtualMachineInstanceReplicaSetSpec{
			Selector: &metav1.LabelSelector{},
			Template: vm.Spec.Template.DeepCopy(),
		},
	}
	pool := &poolv1.VirtualMachinePool{
		Name: vmi.Name,
		Spec: poolv1.VirtualMachinePoolSpec{
			Selector:               &metav1.LabelSelector{},
			VirtualMachineTemplate: &poolv1.VirtualMachineTemplateSpec{Spec: *vm.Spec.DeepCopy()},
		},
	}
	invalidReplicaSet := replicaSet.DeepCopy()
	invalidReplicaSet.Spec.Selector.MatchLabels = map[string]string{"example.com/selector": "unmatched"}
	invalidPool := pool.DeepCopy()
	invalidPool.Spec.Selector.MatchLabels = map[string]string{"example.com/selector": "unmatched"}
	opts := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	Eventually(ctx, func(g Gomega) {
		_, err := f.virtClient.ReplicaSet(testNamespace).Create(ctx, replicaSet, opts)
		g.Expect(err).NotTo(HaveOccurred())
		_, err = f.virtClient.ReplicaSet(testNamespace).Create(ctx, invalidReplicaSet, opts)
		g.Expect(err).To(MatchError(ContainSubstring("virtualmachinereplicaset-validator.kubevirt.io")))
		_, err = f.virtClient.VirtualMachinePool(testNamespace).Create(ctx, pool, opts)
		g.Expect(err).NotTo(HaveOccurred())
		_, err = f.virtClient.VirtualMachinePool(testNamespace).Create(ctx, invalidPool, opts)
		g.Expect(err).To(MatchError(ContainSubstring("virtualmachinepool-validator.kubevirt.io")))
	}).WithPolling(webhookAdmissionInterval).Should(Succeed(), "template admission webhooks did not become effective")
}

func (f *Framework) waitForVMStatusWebhookAdmission(ctx context.Context) {
	GinkgoHelper()
	vm := libvmi.NewVirtualMachine(libvmi.New(libvmi.WithMemoryRequest("128Mi")), libvmi.WithRunStrategy(v1.RunStrategyHalted))
	created, err := f.virtClient.VirtualMachine(testNamespace).Create(ctx, vm, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	defer func() {
		Expect(f.virtClient.VirtualMachine(testNamespace).Delete(ctx, created.Name, metav1.DeleteOptions{})).To(Succeed())
	}()
	// No controllers start until these probes finish. An empty request list must
	// be accepted, while a malformed request must be rejected by this handler.
	opts := metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}}
	Eventually(ctx, func(g Gomega) {
		_, err := f.virtClient.VirtualMachine(testNamespace).Patch(ctx, created.Name, types.MergePatchType,
			[]byte(`{"status":{"volumeRequests":[]}}`), opts, "status")
		g.Expect(err).NotTo(HaveOccurred())
		_, err = f.virtClient.VirtualMachine(testNamespace).Patch(ctx, created.Name, types.MergePatchType,
			[]byte(`{"status":{"volumeRequests":[{}]}}`), opts, "status")
		g.Expect(err).To(MatchError(ContainSubstring("kubevirt-crd-status-validator.kubevirt.io")))
	}).WithPolling(webhookAdmissionInterval).Should(Succeed(), "VM status admission webhook did not become effective")
}
