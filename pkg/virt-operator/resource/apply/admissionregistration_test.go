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

package apply

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/yaml"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components"
	"kubevirt.io/kubevirt/pkg/virt-operator/util"
)

const (
	validatingWebookYaml = `
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata:
  name: test
webhooks:
- admissionReviewVersions:
  - v1
  - v1beta1
clientConfig:
  service:
    name: fake-validation-service
    namespace: kubevirt
    path: /fake-path/virtualmachineinstances.kubevirt.io
    port: 443
failurePolicy: Fail
matchPolicy: Equivalent
name: virtualmachineinstances.kubevirt.io-tmp-validator
namespaceSelector: {}
objectSelector: {}
rules:
- apiGroups:
  - kubevirt.io
  apiVersions:
  - v1alpha3
  - v1
  operations:
  - CREATE
  resources:
  - virtualmachineinstances
  scope: '*'
sideEffects: None
timeoutSeconds: 10
`
)

var _ = Describe("WebhookConfiguration types", func() {

	Context("ValidatingWebhookConfiguration", func() {
		It("conversion from v1 to v1beta should match", func() {
			webhook := &admissionregistrationv1.ValidatingWebhookConfiguration{}
			err := yaml.Unmarshal([]byte(validatingWebookYaml), &webhook)
			Expect(err).ToNot(HaveOccurred())
			binv1, err := webhook.Marshal()
			Expect(err).ToNot(HaveOccurred())
			webhookv1beta1 := &admissionregistrationv1beta1.ValidatingWebhookConfiguration{}
			err = webhookv1beta1.Unmarshal(binv1)
			Expect(err).ToNot(HaveOccurred())
			Expect(webhookv1beta1.String()).To(Equal(webhook.String()))
			binv1beta1, err := webhookv1beta1.Marshal()
			Expect(err).ToNot(HaveOccurred())
			Expect(binv1beta1).To(Equal(binv1))

			webhookv1beta1, err = convertV1ValidatingWebhookToV1beta1(webhook)
			Expect(err).ToNot(HaveOccurred())
			Expect(webhookv1beta1.String()).To(Equal(webhook.String()))
		})
	})

	Context("MutatingWebhookConfiguration", func() {
		It("conversion from v1 to v1beta should match", func() {
			webhook := &admissionregistrationv1.MutatingWebhookConfiguration{}

			webhookv1beta1, err := convertV1MutatingWebhookToV1beta1(webhook)
			Expect(err).ToNot(HaveOccurred())
			Expect(webhookv1beta1.String()).To(Equal(webhook.String()))
		})
	})
})

var _ = Describe("Pod eviction webhook targets", func() {
	var (
		k8sClient  *fake.Clientset
		stores     util.Stores
		kv         *v1.KubeVirt
		reconciler *Reconciler
		caBundle   = []byte("ca-bundle")
	)

	legacyTarget := func() *admissionregistrationv1.ServiceReference {
		path := components.LegacyPodEvictionValidatePath
		return &admissionregistrationv1.ServiceReference{
			Namespace: Namespace,
			Name:      components.VirtApiServiceName,
			Path:      &path,
		}
	}

	expectPodEvictionTargets := func(config *admissionregistrationv1.ValidatingWebhookConfiguration, namespace, name, path string) {
		found := 0
		for _, wh := range config.Webhooks {
			if !components.IsPodEvictionWebhook(wh.Name) {
				continue
			}
			found++
			Expect(wh.ClientConfig.Service).ToNot(BeNil())
			Expect(wh.ClientConfig.Service.Namespace).To(Equal(namespace))
			Expect(wh.ClientConfig.Service.Name).To(Equal(name))
			Expect(wh.ClientConfig.Service.Path).ToNot(BeNil())
			Expect(*wh.ClientConfig.Service.Path).To(Equal(path))
		}
		Expect(found).To(Equal(2))
	}

	// addCurrent stores config as the configuration that currently exists in the cluster.
	addCurrent := func(config *admissionregistrationv1.ValidatingWebhookConfiguration) {
		_, err := k8sClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(context.Background(), config, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(stores.ValidationWebhookCache.Add(config)).To(Succeed())
		k8sClient.ClearActions()
	}

	// upToDateWithLegacyTargets returns a configuration that only differs from the desired
	// one by the target of the pod eviction webhooks.
	upToDateWithLegacyTargets := func() *admissionregistrationv1.ValidatingWebhookConfiguration {
		config := components.NewVirtAPIValidatingWebhookConfiguration(Namespace)
		version, registry, id := getTargetVersionRegistryID(kv)
		injectOperatorMetadata(kv, &config.ObjectMeta, version, registry, id, true)
		config.Generation = 1
		for i := range config.Webhooks {
			config.Webhooks[i].ClientConfig.CABundle = caBundle
			if components.IsPodEvictionWebhook(config.Webhooks[i].Name) {
				config.Webhooks[i].ClientConfig.Service = legacyTarget()
			}
		}
		SetGeneration(&kv.Status.Generations, config)
		return config
	}

	patchActions := func() int {
		count := 0
		for _, action := range k8sClient.Actions() {
			if action.GetVerb() == "patch" {
				count++
			}
		}
		return count
	}

	getCurrent := func() *admissionregistrationv1.ValidatingWebhookConfiguration {
		config, err := k8sClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(context.Background(), components.VirtAPIValidatingWebhookName, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		return config
	}

	BeforeEach(func() {
		k8sClient = fake.NewSimpleClientset()
		stores = util.Stores{
			ValidationWebhookCache: cache.NewStore(cache.DeletionHandlingMetaNamespaceKeyFunc),
		}
		kv = &v1.KubeVirt{}
		kv.Status.TargetKubeVirtRegistry = Registry
		kv.Status.TargetKubeVirtVersion = Version
		kv.Status.TargetDeploymentID = Id
		reconciler = &Reconciler{
			kv:        kv,
			stores:    stores,
			k8sClient: k8sClient,
		}
	})

	It("should keep the current target until virt-api is rolled over", func() {
		// The configuration of the previous version, without the operator metadata of
		// the target version, so that it needs to be updated.
		current := components.NewVirtAPIValidatingWebhookConfiguration(Namespace)
		current.Generation = 1
		for i := range current.Webhooks {
			if components.IsPodEvictionWebhook(current.Webhooks[i].Name) {
				current.Webhooks[i].ClientConfig.Service = legacyTarget()
			}
		}
		addCurrent(current)

		desired := components.NewVirtAPIValidatingWebhookConfiguration(Namespace)
		Expect(reconciler.createOrUpdateValidatingWebhookConfiguration(desired, caBundle, false)).To(Succeed())

		Expect(patchActions()).To(Equal(1))
		updated := getCurrent()
		expectPodEvictionTargets(updated, Namespace, components.VirtApiServiceName, components.LegacyPodEvictionValidatePath)
		for _, wh := range updated.Webhooks {
			Expect(wh.ClientConfig.CABundle).To(Equal(caBundle))
		}
	})

	It("should switch to the aggregated API target once virt-api is rolled over", func() {
		addCurrent(upToDateWithLegacyTargets())

		desired := components.NewVirtAPIValidatingWebhookConfiguration(Namespace)
		Expect(reconciler.createOrUpdateValidatingWebhookConfiguration(desired, caBundle, true)).To(Succeed())

		Expect(patchActions()).To(Equal(1))
		expectPodEvictionTargets(getCurrent(), components.KubernetesServiceNamespace, components.KubernetesServiceName, components.PodEvictionValidatePath)
	})

	It("should not switch the target before virt-api is rolled over when the configuration is otherwise up to date", func() {
		addCurrent(upToDateWithLegacyTargets())

		desired := components.NewVirtAPIValidatingWebhookConfiguration(Namespace)
		Expect(reconciler.createOrUpdateValidatingWebhookConfiguration(desired, caBundle, false)).To(Succeed())

		Expect(patchActions()).To(BeZero())
		expectPodEvictionTargets(getCurrent(), Namespace, components.VirtApiServiceName, components.LegacyPodEvictionValidatePath)
	})

	It("should not patch when the targets only differ by the defaulted port", func() {
		current := upToDateWithLegacyTargets()
		port := int32(443)
		for i := range current.Webhooks {
			if components.IsPodEvictionWebhook(current.Webhooks[i].Name) {
				path := components.PodEvictionValidatePath
				current.Webhooks[i].ClientConfig.Service = &admissionregistrationv1.ServiceReference{
					Namespace: components.KubernetesServiceNamespace,
					Name:      components.KubernetesServiceName,
					Path:      &path,
					Port:      &port,
				}
			}
		}
		addCurrent(current)

		desired := components.NewVirtAPIValidatingWebhookConfiguration(Namespace)
		Expect(reconciler.createOrUpdateValidatingWebhookConfiguration(desired, caBundle, true)).To(Succeed())

		Expect(patchActions()).To(BeZero())
	})
})
