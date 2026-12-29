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
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/libvmi"
	netadmitter "kubevirt.io/kubevirt/pkg/network/admitter"
	storageadmitters "kubevirt.io/kubevirt/pkg/storage/admitters"
	"kubevirt.io/kubevirt/pkg/virt-api/webhooks"
	mutatingwebhook "kubevirt.io/kubevirt/pkg/virt-api/webhooks/mutating-webhook"
	validatingwebhook "kubevirt.io/kubevirt/pkg/virt-api/webhooks/validating-webhook"
	"kubevirt.io/kubevirt/pkg/virt-api/webhooks/validating-webhook/admitters"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components"
)

const (
	webhookReadHeaderTimeout = 10 * time.Second
	webhookShutdownTimeout   = 10 * time.Second
	webhookAdmissionTimeout  = time.Minute
	webhookAdmissionInterval = 100 * time.Millisecond
)

// WithVMIWebhooks also enables production VMI create/update admission.
// It is opt-in because framework controllers share the untrusted test identity;
// existing lifecycle tests intentionally exercise controllers without VMI admission.
func WithVMIWebhooks() Option {
	return func(f *Framework) { f.vmiWebhooksEnabled = true }
}

// WithoutWebhooks disables all configured admission webhooks to isolate API server schema and CEL validation.
// VM webhooks are enabled by default.
func WithoutWebhooks() Option {
	return func(f *Framework) {
		f.webhooksEnabled = false
	}
}

func (f *Framework) configureWebhooks() {
	mutating := components.NewVirtAPIMutatingWebhookConfiguration(testNamespace)
	mutating.Webhooks = slices.DeleteFunc(mutating.Webhooks, func(wh admissionregistrationv1.MutatingWebhook) bool {
		return !f.servesAdmission(wh.Rules)
	})
	validating := components.NewVirtAPIValidatingWebhookConfiguration(testNamespace)
	for i := range validating.Webhooks {
		// The production status entry also matches resources whose handlers are
		// not exercised here. Keep only supported resources in each rule.
		for j := range validating.Webhooks[i].Rules {
			rule := &validating.Webhooks[i].Rules[j]
			rule.Resources = slices.DeleteFunc(rule.Resources, func(resource string) bool { return !f.servesResource(resource) })
		}
		validating.Webhooks[i].Rules = slices.DeleteFunc(validating.Webhooks[i].Rules,
			func(rule admissionregistrationv1.RuleWithOperations) bool { return len(rule.Resources) == 0 })
	}
	validating.Webhooks = slices.DeleteFunc(validating.Webhooks, func(wh admissionregistrationv1.ValidatingWebhook) bool {
		return len(wh.Rules) == 0
	})
	f.env.WebhookInstallOptions = envtest.WebhookInstallOptions{
		MutatingWebhooks:   []*admissionregistrationv1.MutatingWebhookConfiguration{mutating},
		ValidatingWebhooks: []*admissionregistrationv1.ValidatingWebhookConfiguration{validating},
	}
}

func (f *Framework) startWebhookServer(clusterConfig *virtconfig.ClusterConfig, factory controller.KubeInformerFactory) {
	GinkgoHelper()
	opts := f.env.WebhookInstallOptions
	cert, err := tls.LoadX509KeyPair(
		filepath.Join(opts.LocalServingCertDir, "tls.crt"),
		filepath.Join(opts.LocalServingCertDir, "tls.key"),
	)
	Expect(err).NotTo(HaveOccurred(), "failed to load webhook TLS certs")

	webhookInformers := &webhooks.Informers{
		VMIPresetInformer:  factory.VirtualMachinePreset(),
		DataSourceInformer: factory.DummyDataSource(),
		NamespaceInformer:  factory.Namespace(),
	}
	mux := http.NewServeMux()
	mux.HandleFunc(components.VMMutatePath, func(w http.ResponseWriter, r *http.Request) {
		mutatingwebhook.ServeVMs(w, r, clusterConfig, f.virtClient)
	})
	mux.HandleFunc(components.VMValidatePath, func(w http.ResponseWriter, r *http.Request) {
		// Controllers and tests share the envtest admin identity. Keep it subject to
		// regular-user validation; trusting it would also exempt test requests.
		validatingwebhook.ServeVMs(w, r, clusterConfig, f.virtClient, webhookInformers, nil)
	})

	if f.vmiWebhooksEnabled {
		mux.HandleFunc(components.VMIMutatePath, func(w http.ResponseWriter, r *http.Request) {
			mutatingwebhook.ServeVMIs(w, r, clusterConfig, webhookInformers, nil)
		})
		mux.HandleFunc(components.VMICreateValidatePath, func(w http.ResponseWriter, r *http.Request) {
			validators := []admitters.SpecValidator{
				func(path *field.Path, spec *v1.VirtualMachineInstanceSpec, config *virtconfig.ClusterConfig) []metav1.StatusCause {
					return netadmitter.Validate(path, spec, config)
				},
				storageadmitters.Validate,
			}

			validatingwebhook.ServeVMICreate(w, r, clusterConfig, nil, validators...)
		})
		mux.HandleFunc(components.VMIUpdateValidatePath, func(w http.ResponseWriter, r *http.Request) {
			validatingwebhook.ServeVMIUpdate(w, r, clusterConfig, nil)
		})
	}

	f.registerAdditionalWebhooks(mux, clusterConfig, webhookInformers)

	var listenConfig net.ListenConfig
	address := net.JoinHostPort(opts.LocalServingHost, strconv.Itoa(opts.LocalServingPort))
	listener, err := listenConfig.Listen(f.ctx, "tcp", address)
	Expect(err).NotTo(HaveOccurred(), "failed to listen for webhook requests")
	f.webhookServer = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: webhookReadHeaderTimeout,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		},
	}
	f.webhookDone = make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(f.webhookDone)
		err := f.webhookServer.Serve(tls.NewListener(listener, f.webhookServer.TLSConfig))
		if !errors.Is(err, http.ErrServerClosed) {
			Expect(err).NotTo(HaveOccurred(), fmt.Sprintf("webhook server failed on %s", listener.Addr()))
		}
	}()
}

// Configuration discovery alone does not guarantee the API server has observed
// the webhooks. Probe both handlers through admission without persisting a VM.
// Leave detailed defaulting and validation assertions to the admission specs.
func (f *Framework) waitForWebhookAdmission() {
	GinkgoHelper()
	ctx, cancel := context.WithTimeout(f.ctx, webhookAdmissionTimeout)
	defer cancel()
	vm := libvmi.NewVirtualMachine(libvmi.New(libvmi.WithMemoryRequest("128Mi")))
	invalid := vm.DeepCopy()
	invalid.Spec.Template.Spec.Domain.Devices.Disks = []v1.Disk{{
		Name: "missing-volume",
		Disk: &v1.DiskTarget{Bus: v1.DiskBusVirtio},
	}}
	opts := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	Eventually(ctx, func(g Gomega) {
		mutated, err := f.virtClient.VirtualMachine(testNamespace).Create(ctx, vm, opts)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(mutated.Spec.Template.Spec.Domain.Firmware).NotTo(BeNil())
		g.Expect(mutated.Spec.Template.Spec.Domain.Firmware.UUID).NotTo(BeEmpty())

		_, err = f.virtClient.VirtualMachine(testNamespace).Create(ctx, invalid, opts)
		g.Expect(err).To(MatchError(ContainSubstring("virtualmachine-validator.kubevirt.io")))
	}).WithPolling(webhookAdmissionInterval).Should(Succeed(), "VM admission webhooks did not become effective")
	if f.vmiWebhooksEnabled {
		f.waitForVMIWebhookAdmission(ctx)
	}
	if f.templateWebhooksEnabled {
		f.waitForTemplateWebhookAdmission(ctx)
	}
	if f.vmStatusWebhookEnabled {
		f.waitForVMStatusWebhookAdmission(ctx)
	}
}

// Probe admission rather than configuration existence: the API server caches
// webhook configurations. The persisted fixture is needed for UPDATE probes.
func (f *Framework) waitForVMIWebhookAdmission(ctx context.Context) {
	GinkgoHelper()
	vmi := libvmi.New(libvmi.WithMemoryRequest("128Mi"))
	invalid := vmi.DeepCopy()
	if invalid.Labels == nil {
		invalid.Labels = map[string]string{}
	}
	invalid.Labels[v1.CreatedByLabel] = "reserved"
	createOpts := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	Eventually(ctx, func(g Gomega) {
		mutated, err := f.virtClient.VirtualMachineInstance(testNamespace).Create(ctx, vmi, createOpts)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(mutated.Finalizers).To(ContainElement(v1.VirtualMachineInstanceFinalizer))
		g.Expect(mutated.Status.Phase).To(Equal(v1.Pending))
		_, err = f.virtClient.VirtualMachineInstance(testNamespace).Create(ctx, invalid, createOpts)
		g.Expect(err).To(MatchError(ContainSubstring("creation of the following reserved")))
	}).WithPolling(webhookAdmissionInterval).Should(Succeed(), "VMI create admission did not become effective")

	created, err := f.virtClient.VirtualMachineInstance(testNamespace).Create(ctx, vmi, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	defer func() {
		Expect(f.virtClient.VirtualMachineInstance(testNamespace).Delete(ctx, created.Name, metav1.DeleteOptions{})).To(Succeed())
		// envtest has no garbage collector or running virt-handler to finish deletion.
		_, err := f.virtClient.VirtualMachineInstance(testNamespace).Patch(ctx, created.Name, types.MergePatchType,
			[]byte(`{"metadata":{"finalizers":[]}}`), metav1.PatchOptions{})
		Expect(err).NotTo(HaveOccurred())
	}()
	Eventually(ctx, func(g Gomega) {
		current, err := f.virtClient.VirtualMachineInstance(testNamespace).Get(ctx, created.Name, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		opts := metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}}
		statusPatch := []byte(fmt.Sprintf(`{"metadata":{"resourceVersion":%q},"status":{"phase":"Failed"}}`, current.ResourceVersion))
		mutated, err := f.virtClient.VirtualMachineInstance(testNamespace).Patch(ctx, current.Name, types.MergePatchType, statusPatch, opts)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(mutated.Status).To(Equal(current.Status))
		specPatch := []byte(fmt.Sprintf(`{"metadata":{"resourceVersion":%q},"spec":{"hostname":"updated-hostname"}}`, current.ResourceVersion))
		_, err = f.virtClient.VirtualMachineInstance(testNamespace).Patch(ctx, current.Name, types.MergePatchType, specPatch, opts)
		g.Expect(err).To(MatchError(ContainSubstring("update of VMI object is restricted")))
	}).WithPolling(webhookAdmissionInterval).Should(Succeed(), "VMI update admission did not become effective")
}

func (f *Framework) stopWebhookServer() error {
	// The framework context is already canceled; allow active requests a fresh
	// deadline to finish while the API server is still available.
	ctx, cancel := context.WithTimeout(context.Background(), webhookShutdownTimeout)
	defer cancel()
	err := f.webhookServer.Shutdown(ctx)
	if err != nil {
		err = errors.Join(err, f.webhookServer.Close())
	}
	<-f.webhookDone
	return err
}

// servesAdmission selects only resources with production handlers wired here.
func (f *Framework) servesAdmission(rules []admissionregistrationv1.RuleWithOperations) bool {
	return slices.ContainsFunc(rules, func(rule admissionregistrationv1.RuleWithOperations) bool {
		return slices.ContainsFunc(rule.Resources, f.servesResource)
	})
}

func (f *Framework) servesResource(resource string) bool {
	switch resource {
	case "virtualmachines":
		return true
	case "virtualmachineinstances":
		return f.vmiWebhooksEnabled
	case "virtualmachineinstancereplicasets", "virtualmachinepools":
		return f.templateWebhooksEnabled
	case "virtualmachines/status":
		return f.vmStatusWebhookEnabled
	default:
		return false
	}
}
