package components

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/admissionregistration/v1"
)

var podEvictionWebhooks = map[string]struct{}{
	"virt-launcher-eviction-interceptor.kubevirt.io": {},
	"hotplug-pod-eviction-interceptor.kubevirt.io":   {},
}

var _ = Describe("Webhooks", func() {
	It("should set the right namespace on the operator webhook service", func() {
		service := NewOperatorWebhookService("testnamespace")
		Expect(service.Namespace).To(Equal("testnamespace"))
	})

	It("should set the right namespace on the operator webhook configuration", func() {
		configuration := NewOpertorValidatingWebhookConfiguration("testnamespace")
		for _, webhook := range configuration.Webhooks {
			Expect(webhook.ClientConfig.Service.Namespace).To(Equal("testnamespace"))
		}
	})

	It("should set the right namespace on the virt-api mutating webhook configurations", func() {
		configuration := NewVirtAPIMutatingWebhookConfiguration("testnamespace")
		for _, webhook := range configuration.Webhooks {
			Expect(webhook.ClientConfig.Service.Namespace).To(Equal("testnamespace"))
		}
	})

	It("should set the right namespace on the virt-api validating webhook configurations", func() {
		configuration := NewVirtAPIValidatingWebhookConfiguration("testnamespace")
		for _, webhook := range configuration.Webhooks {
			if _, isEviction := podEvictionWebhooks[webhook.Name]; isEviction {
				continue
			}
			Expect(webhook.ClientConfig.Service.Namespace).To(Equal("testnamespace"))
		}
	})

	It("should route the pod eviction webhooks through the kube-apiserver aggregation layer", func() {
		configuration := NewVirtAPIValidatingWebhookConfiguration("testnamespace")
		found := 0
		for _, webhook := range configuration.Webhooks {
			if _, isEviction := podEvictionWebhooks[webhook.Name]; !isEviction {
				continue
			}
			found++
			service := webhook.ClientConfig.Service
			Expect(service).ToNot(BeNil())
			Expect(service.Namespace).To(Equal("default"))
			Expect(service.Name).To(Equal("kubernetes"))
			Expect(service.Path).ToNot(BeNil())
			Expect(*service.Path).To(Equal("/apis/subresources.kubevirt.io/v1/pod-eviction-validate"))
		}
		Expect(found).To(Equal(len(podEvictionWebhooks)))
	})

	It("should make all virt-api mutating webhook required", func() {
		configuration := NewVirtAPIMutatingWebhookConfiguration("testnamespace")
		for _, webhook := range configuration.Webhooks {
			Expect(*webhook.FailurePolicy).To(Equal(v1.Fail))
		}
	})

	It("should make all virt-api validating webhook required", func() {
		configuration := NewVirtAPIValidatingWebhookConfiguration("testnamespace")
		for _, webhook := range configuration.Webhooks {
			Expect(*webhook.FailurePolicy).To(Equal(v1.Fail))
		}
	})
})
